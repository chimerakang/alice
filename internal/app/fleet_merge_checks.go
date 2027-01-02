package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	alicev1 "claude-tg-agent/gen/go/alice/v1"

	"github.com/chimerakang/alice-core/fleet"
)

// alice-core merges a pull request only once its checks have passed. This
// file covers what it leaves to the application: a pull request so new that
// GitHub has not registered its checks yet, and saying why a merge was held
// back the same way on the dashboard and in Telegram.

// defaultFleetMergeChecksGrace is how long a pull request without checks is
// taken to be waiting for them when fleet.merge_checks_grace_seconds is unset.
const defaultFleetMergeChecksGrace = time.Minute

func (c FleetConfig) mergeChecksGrace() time.Duration {
	if c.MergeChecksGraceSeconds == 0 {
		return defaultFleetMergeChecksGrace
	}
	return time.Duration(max(c.MergeChecksGraceSeconds, 0)) * time.Second
}

// fleetChecksUnreadableError is a merge refused because the forge did not say
// how the pull request's checks stand.
type fleetChecksUnreadableError struct {
	Number int
	Err    error
}

func (e *fleetChecksUnreadableError) Error() string {
	return fmt.Sprintf("the checks of pull request #%d cannot be read: %v", e.Number, e.Err)
}

func (e *fleetChecksUnreadableError) Unwrap() error { return e.Err }

// fleetChecksNotRegisteredError is a merge refused because the pull request
// changed a moment ago and has no checks yet.
type fleetChecksNotRegisteredError struct {
	Number int
	Wait   time.Duration
}

func (e *fleetChecksNotRegisteredError) Error() string {
	return fmt.Sprintf("pull request #%d has just changed and has no checks yet; try again in %s", e.Number, e.Wait.Round(time.Second))
}

// fleetPRActivity is what the grace period looks at.
type fleetPRActivity struct {
	Open bool
	// UpdatedAt moves when the pull request is opened and on every push.
	UpdatedAt time.Time
}

// fleetMergeForge is a fleet.Forge whose PullRequestChecks tells "has no
// checks" from "has no checks yet", and marks a failure to read them.
type fleetMergeForge struct {
	fleet.Forge
	// Grace is how long after the pull request's last change no checks means
	// not yet. Zero or less takes "no checks" at its word.
	Grace    time.Duration
	Activity func(ctx context.Context, dir string, number int) (fleetPRActivity, error)
	Now      func() time.Time // nil uses time.Now
	// MergeAt merges only while the pull request is at head. It is used when
	// the landing is pinned to a commit; see pinWaivedLanding.
	MergeAt func(ctx context.Context, dir string, number int, head string) error
}

func (f *fleetMergeForge) MergePullRequest(ctx context.Context, dir string, number int) error {
	if head := fleetPinnedHead(ctx); head != "" {
		if f.MergeAt == nil {
			return errors.New("this forge cannot merge a pinned commit")
		}
		return f.MergeAt(ctx, dir, number, head)
	}
	return f.Forge.MergePullRequest(ctx, dir, number)
}

func (f *fleetMergeForge) PullRequestChecks(ctx context.Context, dir string, number int) ([]fleet.Check, error) {
	checks, err := f.Forge.PullRequestChecks(ctx, dir, number)
	if err != nil {
		return nil, &fleetChecksUnreadableError{Number: number, Err: err}
	}
	if len(checks) > 0 || f.Grace <= 0 {
		return checks, nil
	}
	pr, err := f.Activity(ctx, dir, number)
	if err != nil {
		return nil, &fleetChecksUnreadableError{Number: number, Err: err}
	}
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	// A pull request already merged on the forge has nothing to wait for. A
	// change that seems to lie ahead is a clock that differs: it is recent,
	// and the wait never exceeds the grace period.
	if wait := min(f.Grace-now().Sub(pr.UpdatedAt), f.Grace); pr.Open && wait > 0 {
		return nil, &fleetChecksNotRegisteredError{Number: number, Wait: wait}
	}
	return checks, nil
}

// ghPRActivity reads a pull request's state and last change with gh.
func ghPRActivity(ctx context.Context, dir string, number int) (fleetPRActivity, error) {
	out, err := ghFleetRun(ctx, dir, "gh", "pr", "view", strconv.Itoa(number), "--json", "state,updatedAt")
	if err != nil {
		return fleetPRActivity{}, err
	}
	return parsePRActivity(out)
}

func parsePRActivity(out []byte) (fleetPRActivity, error) {
	var pr struct {
		State     string    `json:"state"`
		UpdatedAt time.Time `json:"updatedAt"`
	}
	if err := json.Unmarshal(out, &pr); err != nil {
		return fleetPRActivity{}, fmt.Errorf("parse pr view: %w", err)
	}
	if pr.State == "" || pr.UpdatedAt.IsZero() {
		return fleetPRActivity{}, errors.New("parse pr view: no state or update time")
	}
	return fleetPRActivity{Open: strings.EqualFold(pr.State, "OPEN"), UpdatedAt: pr.UpdatedAt}, nil
}

// Why the checks kept a pull request from being merged. They are also the
// error codes of the web API.
const (
	fleetHoldPending       = "checks_pending"
	fleetHoldFailed        = "checks_failed" // some may still be running as well
	fleetHoldNotRegistered = "checks_not_registered"
	fleetHoldUnreadable    = "checks_unreadable"
)

// fleetMergeHold is a merge that did not happen because of the pull request's
// checks. The task is as it was.
type fleetMergeHold struct {
	Code        string
	Number      int
	URL         string
	Pending     []string
	Failed      []string
	WaitSeconds int
	// Got and Want say what differs, for a task that was waved through.
	Got, Want string
}

// fleetMergeHoldOf reads the hold out of an approve or merge error. ok is
// false for any other error, and for nil.
func fleetMergeHoldOf(err error) (hold fleetMergeHold, ok bool) {
	var checks *fleet.PullRequestChecksError
	if errors.As(err, &checks) {
		hold = fleetMergeHold{Code: fleetHoldPending, Number: checks.Number, URL: checks.URL, Pending: checks.Pending, Failed: checks.Failed}
		if len(checks.Failed) > 0 {
			hold.Code = fleetHoldFailed
		}
		return hold, true
	}
	var fresh *fleetChecksNotRegisteredError
	if errors.As(err, &fresh) {
		seconds := int((fresh.Wait + time.Second - 1) / time.Second)
		return fleetMergeHold{Code: fleetHoldNotRegistered, Number: fresh.Number, WaitSeconds: seconds}, true
	}
	var unreadable *fleetChecksUnreadableError
	if errors.As(err, &unreadable) {
		return fleetMergeHold{Code: fleetHoldUnreadable, Number: unreadable.Number}, true
	}
	var waived *fleetWaiverHoldError
	if errors.As(err, &waived) {
		return fleetMergeHold{Code: waived.Code, Number: waived.Number, Got: waived.Got, Want: waived.Want}, true
	}
	return fleetMergeHold{}, false
}

// fleetMergeHoldNamesMax keeps a Telegram message with many checks within
// what one message may hold.
const fleetMergeHoldNamesMax = 1500

// message is the i18n key and variables that explain the hold. The dashboard
// words it from the same texts, under fleet.merge_checks in its own locales.
func (h fleetMergeHold) message() (string, map[string]string) {
	vars := map[string]string{"{number}": strconv.Itoa(h.Number)}
	pending := fleetClip(strings.Join(h.Pending, ", "), fleetMergeHoldNamesMax)
	failed := fleetClip(strings.Join(h.Failed, ", "), fleetMergeHoldNamesMax)
	switch h.Code {
	case fleetHoldPending:
		vars["{pending}"] = pending
		return "fleet_merge_checks_pending", vars
	case fleetHoldFailed:
		vars["{failed}"] = failed
		if pending == "" {
			return "fleet_merge_checks_failed", vars
		}
		vars["{pending}"] = pending
		return "fleet_merge_checks_failed_and_pending", vars
	case fleetHoldNotRegistered:
		vars["{seconds}"] = strconv.Itoa(h.WaitSeconds)
		return "fleet_merge_checks_not_registered", vars
	case fleetHoldWaiverStale, fleetHoldWaiverPRState, fleetHoldWaiverPRTarget, fleetHoldWaiverPRHead:
		vars["{got}"], vars["{want}"] = h.Got, h.Want
		return "fleet_merge_" + h.Code, vars
	}
	return "fleet_merge_checks_unreadable", vars
}

func (h fleetMergeHold) proto() *alicev1.FleetMergeHold {
	return &alicev1.FleetMergeHold{
		PrNumber: int32(h.Number), PrUrl: h.URL,
		Pending: h.Pending, Failed: h.Failed, WaitSeconds: int32(h.WaitSeconds),
		Got: h.Got, Want: h.Want,
	}
}
