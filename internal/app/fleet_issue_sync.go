package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

// Fleet → GitHub issue sync.
//
// alice-core's IssueTracker posts its own "Alice 完成" comment as soon as a
// task reaches review_ready, which is before anything is merged. The fleet
// turns that comment off (IssueTracker.NoComments) and this file owns what an
// issue is told instead: one comment per task, found again by a hidden marker
// and edited in place as the task moves from running to review to merged, so
// a retry or a second sync never adds a duplicate. The issue's body and its
// checklist are never written here; ticking items stays with the tracker.
//
// An issue is closed only when every condition in decideClose holds.

const (
	// FleetProjectBindingIssueAutoClose is the project binding that lets the
	// fleet close an issue once its work is merged. Anything but "true"
	// leaves closing to people.
	FleetProjectBindingIssueAutoClose = "issue_auto_close"
	// FleetProjectBindingIssueLanguage is the project binding that names the
	// language of the comments left on the project's issues. Unset, or a
	// language with no bundle, falls back to the fleet's issue_language.
	FleetProjectBindingIssueLanguage = "issue_language"
	// defaultFleetIssueLanguage is the language the comments were written
	// in before they could be translated, kept so they do not change.
	defaultFleetIssueLanguage = "zh-TW"

	// Event types recorded on the task by the sync.
	fleetEventIssueSyncResult = "issue_sync.result"
	fleetEventIssueSyncError  = "issue_sync.error"
	fleetEventPRLanded        = "issue_sync.pr_landed"
	fleetEventIssueClosed     = "issue_sync.closed"
	// An operator's go-ahead to close, kept until a sync gets an answer.
	fleetEventIssueCloseAuthorized = "issue_sync.close_authorized"

	fleetIssueSyncTimeout  = 2 * time.Minute
	fleetIssueSyncInterval = 2 * time.Minute
	// fleetIssueSyncLookback bounds how old a finished task may be and still
	// be re-checked, e.g. for a pull request merged on the forge later.
	fleetIssueSyncLookback = 14 * 24 * time.Hour
	fleetIssueFilesShown   = 10
)

// fleetIssueMarkerPrefix opens the hidden marker that ties a comment to a task.
const fleetIssueMarkerPrefix = "<!-- alice-fleet:task="

func fleetIssueMarker(taskID string) string {
	return fleetIssueMarkerPrefix + taskID + " -->"
}

// FleetPullRequest is what the forge says about a pull request.
type FleetPullRequest struct {
	State       string // OPEN, MERGED or CLOSED
	Title       string
	URL         string
	BaseBranch  string
	MergeCommit string
	Files       []string
}

// Merged reports whether the pull request has been merged.
func (p FleetPullRequest) Merged() bool { return strings.EqualFold(p.State, "MERGED") }

// FleetIssueHost is the part of GitHub and git the sync talks to. Tests
// replace it, so no test ever writes to a real repository.
type FleetIssueHost interface {
	Fetch(ctx context.Context, dir string, number int) (*ghissue.IssueContext, error)
	// UpsertComment makes the comment holding marker say body: it creates
	// it, edits it, or does nothing when it already matches.
	UpsertComment(ctx context.Context, dir string, number int, marker, body string) error
	CloseIssue(ctx context.Context, dir string, number int) error
	PullRequest(ctx context.Context, dir string, number int) (FleetPullRequest, error)
	// LocalCommit describes the commit a local revision names.
	LocalCommit(ctx context.Context, dir, rev string) (sha, subject string, err error)
	// RemoteContains fetches a branch from a remote and reports whether it
	// holds commit, at its tip or anywhere in its history. An error means
	// the question could not be answered.
	RemoteContains(ctx context.Context, dir, remote, branch, commit string) (bool, error)
}

// FleetIssueSync keeps GitHub issues informed of their fleet tasks.
type FleetIssueSync struct {
	Store      *fleet.Store
	Host       FleetIssueHost
	Acceptance func(context.Context, string) (acceptState, error)
	// Interval is how often unsettled tasks are re-checked. Zero uses the
	// default.
	Interval time.Duration
	// Messages holds the comment texts. Nil uses the bundled locales.
	Messages *I18nManager
	// DefaultLanguage is used for a project that names no language of its
	// own. Empty uses defaultFleetIssueLanguage.
	DefaultLanguage string
	// PushRecheckInterval and PushRecheckWindow say how often, and for how
	// long after it finished, a task landed on a local branch is checked
	// against the remote. Zero uses the defaults; a negative window turns
	// the re-checks off.
	PushRecheckInterval time.Duration
	PushRecheckWindow   time.Duration

	mu sync.Mutex
	// remoteChecked is when each local-only task was last compared with its
	// remote. Losing it on a restart only costs one early check.
	remoteChecked map[string]time.Time
	// issueChecked is when each task was last synced, and refresh holds the
	// tasks whose issue was since closed through another task. Losing them
	// on a restart only costs one early check.
	issueChecked map[string]time.Time
	refresh      map[string]bool
}

// issueLocalizer returns a comment text by key, in one language.
type issueLocalizer func(key string, vars map[string]string) string

var issueBundledMessages = sync.OnceValue(func() *I18nManager {
	m, err := newBundledI18nManager(defaultFleetIssueLanguage)
	if err != nil {
		return nil
	}
	return m
})

// issueLocalizerFor builds a localizer for lang. Values are substituted in a
// single pass, so a value that looks like a placeholder is left as it is and
// the same input always renders the same comment.
func issueLocalizerFor(m *I18nManager, lang string) issueLocalizer {
	if m == nil {
		m = issueBundledMessages()
	}
	if m == nil {
		return func(key string, _ map[string]string) string { return key }
	}
	if !m.IsLanguageSupported(lang) {
		lang = defaultFleetIssueLanguage
	}
	return func(key string, vars map[string]string) string {
		text := m.GetMessage(lang, key, nil)
		if len(vars) == 0 {
			return text
		}
		names := make([]string, 0, len(vars))
		for name := range vars {
			names = append(names, name)
		}
		sort.Strings(names)
		pairs := make([]string, 0, 2*len(names))
		for _, name := range names {
			pairs = append(pairs, "{"+name+"}", vars[name])
		}
		return strings.NewReplacer(pairs...).Replace(text)
	}
}

// issueLanguage is the language of a project's issue comments.
func (s *FleetIssueSync) issueLanguage(project fleet.Project) string {
	return strings.TrimSpace(issueFirstNonEmpty(project.Bindings[FleetProjectBindingIssueLanguage], s.DefaultLanguage, defaultFleetIssueLanguage))
}

// IssueSyncOptions adjusts one sync.
type IssueSyncOptions struct {
	// AuthorizeClose is the operator's go-ahead to close this issue, on top
	// of the project's own setting. The other conditions still apply.
	AuthorizeClose bool
}

// IssueSyncResult is what one sync did.
type IssueSyncResult struct {
	TaskID      string `json:"task_id"`
	Issue       int    `json:"issue"`
	Stage       string `json:"stage"`
	Closed      bool   `json:"closed"`
	KeptOpen    string `json:"kept_open,omitempty"`
	Settled     bool   `json:"settled"`
	CommentHash string `json:"comment_hash"`

	// inconclusive: the forge could not be read, so nothing was decided.
	inconclusive bool
	status       fleet.Status
	commit       string
	issueState   string
	// What keeps the issue open besides the missing go-ahead, if anything
	// does; otherwise that the go-ahead is missing.
	keptCode, keptDetail string
	unauthorized         bool
}

// Stages of a task as its issue is told about them.
const (
	issueStageWorking          = "working"
	issueStageReview           = "review"
	issueStagePRReady          = "pr_ready"
	issueStageEvidenceComplete = "evidence_complete"
	issueStageMerged           = "merged"
	issueStageLocalMerged      = "local_merged"
	// issueStagePushed is a local-only task whose commit has since reached
	// the remote's target branch.
	issueStagePushed      = "pushed"
	issueStageUnconfirmed = "unconfirmed"
	issueStagePRClosed    = "pr_closed"
	issueStageProblem     = "problem"
	issueStageCancelled   = "cancelled"
	// issueStageReport is a finished scout task: it leaves a report and no
	// change, so nothing about merging applies to it.
	issueStageReport = "report"
)

func (s *FleetIssueSync) interval() time.Duration {
	if s.Interval > 0 {
		return s.Interval
	}
	return fleetIssueSyncInterval
}

// issueSyncEventTypes are the events that may change what an issue should say.
var issueSyncEventTypes = []string{
	fleet.EventStatus, fleet.EventIssueSynced, fleet.EventDeliveryPROpened, fleet.EventDeliveryApproved,
}

// Run syncs on task events and re-checks unsettled tasks on a timer, until
// ctx ends. The timer is what retries a failed GitHub call and notices a pull
// request merged on the forge.
func (s *FleetIssueSync) Run(ctx context.Context, bus *fleet.Bus) error {
	events, err := bus.Subscribe(ctx, fleet.EventFilter{Types: issueSyncEventTypes})
	if err != nil {
		return err
	}
	tick := time.NewTicker(s.interval())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if _, err := s.Sync(ctx, ev.TaskID, IssueSyncOptions{}); err != nil {
				log.Printf("[fleet] issue sync for task %s: %v", ev.TaskID, err)
			}
		case <-tick.C:
			s.Reconcile(ctx)
		}
	}
}

// Reconcile retries every tracked task whose last sync did not settle.
func (s *FleetIssueSync) Reconcile(ctx context.Context) {
	tasks, err := s.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{
		fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady, fleet.StatusNeedsDecision, fleet.StatusFailed, fleet.StatusDone,
		fleet.StatusCancelled,
	}})
	if err != nil {
		log.Printf("[fleet] issue sync: list tasks: %v", err)
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		if !isIssueTask(task) || !s.needsRecheck(ctx, task) {
			continue
		}
		if _, err := s.Sync(ctx, task.ID, IssueSyncOptions{}); err != nil {
			log.Printf("[fleet] issue sync retry for task %s: %v", task.ID, err)
		}
	}
}

func isIssueTask(t fleet.Task) bool {
	return t.Source.Kind == fleet.SourceIssue && t.Source.IssueNumber > 0
}

type issueSyncRecord struct {
	Stage   string `json:"stage"`
	Hash    string `json:"hash"`
	Settled bool   `json:"settled"`
	Status  string `json:"status"`
	// Commit is the task's commit, for one landed on a local branch. It is
	// kept so the task can still be checked once its branch is gone.
	Commit string `json:"commit,omitempty"`
	// Issue is the issue's state after the sync, or empty when it could not
	// be read. Results from before #317 never have it.
	Issue string `json:"issue,omitempty"`
	// KeptCode and KeptDetail say why an open issue was not closed: see
	// closeDecision.Code.
	KeptCode   string `json:"kept_code,omitempty"`
	KeptDetail string `json:"kept_detail,omitempty"`
	// Unauthorized is true when the change had landed but neither the project
	// nor an operator had allowed closing.
	Unauthorized bool `json:"unauthorized,omitempty"`
	// Inconclusive is true when GitHub could not be read.
	Inconclusive bool `json:"inconclusive,omitempty"`
}

// closeAuthorizationPending reports whether an operator's go-ahead is still
// waiting for a sync that got an answer.
func (s *FleetIssueSync) closeAuthorizationPending(ctx context.Context, taskID string) bool {
	auth, ok, _ := s.Store.LastEvent(ctx, taskID, fleetEventIssueCloseAuthorized)
	if !ok {
		return false
	}
	res, answered, _ := s.Store.LastEvent(ctx, taskID, fleetEventIssueSyncResult)
	return !answered || auth.ID > res.ID
}

// settled reports whether the last sync of a task is final for its present
// status, so there is nothing to re-check.
func (s *FleetIssueSync) settled(ctx context.Context, task fleet.Task) bool {
	if s.closeAuthorizationPending(ctx, task.ID) {
		return false
	}
	// A later error means the last attempt failed.
	rec, id, ok := s.lastRecord(ctx, task.ID)
	if !ok || s.errorAfter(ctx, task.ID, id) {
		return false
	}
	return rec.Settled && rec.Status == string(task.Status)
}

// Sync brings the issue behind a task up to date. It does nothing for a task
// with no issue. Failures are recorded on the task and returned; calling Sync
// again is always safe.
func (s *FleetIssueSync) Sync(ctx context.Context, taskID string, opts IssueSyncOptions) (*IssueSyncResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fleetIssueSyncTimeout)
	defer cancel()

	task, err := s.Store.GetTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if !isIssueTask(task) {
		return nil, nil
	}
	switch task.Status {
	case fleet.StatusQueued, fleet.StatusHeld:
		return nil, nil
	case fleet.StatusCancelled:
		// Correct what the issue was told; a task cancelled before it
		// started never commented, so there is nothing to correct.
		if synced, err := s.syncedBefore(ctx, task.ID); err != nil || !synced {
			return nil, err
		}
	}
	project, err := s.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return nil, err
	}
	if s.issueChecked == nil {
		s.issueChecked, s.refresh = map[string]time.Time{}, map[string]bool{}
	}
	s.issueChecked[task.ID] = time.Now()
	delete(s.refresh, task.ID)
	if opts.AuthorizeClose {
		if _, err := s.Store.AppendEvent(ctx, task.ID, fleetEventIssueCloseAuthorized, map[string]any{"issue": task.Source.IssueNumber}); err != nil {
			return nil, err
		}
	}
	// A retry carries the go-ahead of the attempt that GitHub failed.
	pending := s.closeAuthorizationPending(ctx, task.ID)
	opts.AuthorizeClose = opts.AuthorizeClose || pending
	res, err := s.sync(ctx, task, project, opts)
	var unread *remoteUnreadError
	if (err != nil && !errors.As(err, &unread)) || (res != nil && res.inconclusive) {
		// GitHub failed, not the remote check: retry on the next tick.
		delete(s.remoteChecked, task.ID)
	}
	if err != nil && (unread == nil || res == nil || pending) {
		s.recordError(ctx, task, err)
		return res, err
	}
	if err != nil {
		// The issue was told of the local merge; only the remote is unknown.
		defer s.recordError(ctx, task, err)
	}
	if pending && res.inconclusive {
		// Recording a result would use up the go-ahead.
		return res, nil
	}
	payload := issueSyncRecord{Stage: res.Stage, Hash: res.CommentHash, Settled: res.Settled, Status: string(res.status), Commit: res.commit,
		Issue: res.issueState, KeptCode: res.keptCode, KeptDetail: res.keptDetail, Unauthorized: res.unauthorized, Inconclusive: res.inconclusive}
	// Record a result only when something changed: a quiet re-check must
	// not grow the task's history.
	if last, ok, _ := s.Store.LastEvent(ctx, task.ID, fleetEventIssueSyncResult); !ok || pending || !sameSyncRecord(last.Payload, payload) || s.errorAfter(ctx, task.ID, last.ID) {
		_, _ = s.Store.AppendEvent(ctx, task.ID, fleetEventIssueSyncResult, payload)
	}
	return res, err
}

// syncedBefore reports whether a sync was ever tried for the task. A failed
// try counts: GitHub may have taken the comment before the call broke off.
func (s *FleetIssueSync) syncedBefore(ctx context.Context, taskID string) (bool, error) {
	for _, kind := range []string{fleetEventIssueSyncResult, fleetEventIssueSyncError} {
		if _, ok, err := s.Store.LastEvent(ctx, taskID, kind); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

func (s *FleetIssueSync) errorAfter(ctx context.Context, taskID string, id int64) bool {
	bad, ok, _ := s.Store.LastEvent(ctx, taskID, fleetEventIssueSyncError)
	return ok && bad.ID > id
}

func sameSyncRecord(raw json.RawMessage, rec issueSyncRecord) bool {
	var old issueSyncRecord
	return json.Unmarshal(raw, &old) == nil && old == rec
}

// recordError notes a failed sync once per distinct failure, so an outage
// does not fill the history while the timer keeps retrying.
func (s *FleetIssueSync) recordError(ctx context.Context, task fleet.Task, cause error) {
	msg := cause.Error()
	if last, ok, _ := s.Store.LastEvent(ctx, task.ID, fleetEventIssueSyncError); ok {
		var prev struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(last.Payload, &prev)
		if prev.Error == msg {
			if res, ok, _ := s.Store.LastEvent(ctx, task.ID, fleetEventIssueSyncResult); !ok || res.ID < last.ID {
				return
			}
		}
	}
	_, _ = s.Store.AppendEvent(ctx, task.ID, fleetEventIssueSyncError, map[string]any{"error": msg, "status": string(task.Status)})
}

// ── inputs and decisions (pure) ──────────────────────────────────────────────

// issueSyncInput is everything the comment and the close decision depend on.
type issueSyncInput struct {
	Task    fleet.Task
	Project fleet.Project
	Checks  []fleet.Verification
	// Items are the acceptance items the task was given; Ticked are those
	// the tracker ticked after verification.
	Items  []fleet.IssueItem
	Ticked []string

	Stage string
	// PR is set when the forge was asked.
	PR *FleetPullRequest
	// PRError is why the forge could not be asked or did not answer.
	PRError string
	// LocalSHA and LocalSubject describe the task's commit for a local merge.
	LocalSHA, LocalSubject string
	// RemoteError is why the remote could not be checked for that commit.
	RemoteError error
	// Rechecked is true while a local merge will be compared with the
	// remote again.
	Rechecked bool

	// Issue is the issue as it is now; nil when it could not be read.
	Issue *ghissue.IssueContext
	// Siblings are the other tasks for the same issue.
	Siblings []siblingState

	Authorized bool
	Acceptance *acceptGate
	// Reported are the acceptance items as a scout's report left them.
	Reported []acceptItem

	// Loc gives the comment's texts in the project's language. Nil uses
	// the default language.
	Loc issueLocalizer
}

// t returns a comment text, with name/value pairs filled in.
func (in issueSyncInput) t(key string, pairs ...string) string {
	loc := in.Loc
	if loc == nil {
		loc = issueLocalizerFor(nil, defaultFleetIssueLanguage)
	}
	var vars map[string]string
	if len(pairs) > 1 {
		vars = make(map[string]string, len(pairs)/2)
		for i := 0; i+1 < len(pairs); i += 2 {
			vars[pairs[i]] = pairs[i+1]
		}
	}
	return loc(key, vars)
}

type siblingState struct {
	Task   fleet.Task
	Landed bool // done and merged on the remote
}

// closeDecision says whether to close the issue, or why not.
type closeDecision struct {
	Close  bool
	Reason string // why it stays open; empty when closing or already closed
	// Code names Reason for clients, which have their own texts
	// (fleet.issue_open.reason_*), and Detail is the value it needs: a
	// count, a task ID or a list of items.
	Code, Detail string
	// AlreadyClosed is true when there is nothing left to do.
	AlreadyClosed bool
}

// issueKeptNotAuthorized is the code of an issue that nobody has allowed the
// fleet to close.
const issueKeptNotAuthorized = "not_authorized"

// keepOpen is the decision to leave the issue open. code is also the end of
// the reason's message key, and pairs fill that message in.
func (in issueSyncInput) keepOpen(code, detail string, pairs ...string) closeDecision {
	return closeDecision{Reason: in.t("fleet_issue_keep_"+code, pairs...), Code: code, Detail: detail}
}

// keptCode names the gate's refusal among the reasons an issue stays open.
func (g acceptGate) keptCode() string { return "acceptance_" + g.Code }

// decideClose applies the rules for closing an issue. Every one must hold:
// the change is merged on the remote, the project or operator allows closing,
// verification passed, every acceptance item is ticked, and no other task for
// the issue is still open.
func decideClose(in issueSyncInput) closeDecision {
	if in.Issue != nil && strings.EqualFold(strings.TrimSpace(in.Issue.State), "closed") {
		return closeDecision{AlreadyClosed: true}
	}
	switch in.Stage {
	case issueStageMerged, issueStagePushed, issueStageEvidenceComplete:
	case issueStageLocalMerged:
		if in.RemoteError != nil {
			return in.keepOpen("remote_unread", "")
		}
		return in.keepOpen("local_only", "")
	case issueStageUnconfirmed:
		return in.keepOpen("unconfirmed", "")
	case issueStagePRClosed:
		return in.keepOpen("pr_closed", "")
	case issueStageReport:
		return in.keepOpen("report", "")
	default:
		return in.keepOpen("not_merged", "")
	}
	if !in.Authorized {
		return in.keepOpen(issueKeptNotAuthorized, "", "binding", FleetProjectBindingIssueAutoClose)
	}
	if in.Acceptance != nil && !in.Acceptance.OK {
		return closeDecision{Reason: in.Acceptance.Message, Code: in.Acceptance.keptCode(), Detail: strings.Join(in.Acceptance.Open, ", ")}
	}
	if in.Stage == issueStageEvidenceComplete {
		if in.Acceptance == nil {
			return in.keepOpen("no_item_record", "")
		}
	} else {
		if len(in.Checks) == 0 {
			return in.keepOpen("no_checks", "")
		}
		for _, c := range in.Checks {
			if !c.Passed {
				return in.keepOpen("checks_failed", "")
			}
		}
	}
	if in.Issue == nil {
		return in.keepOpen("issue_unreadable", "")
	}
	if in.Acceptance == nil {
		acceptance, open := 0, []string{}
		for _, item := range in.Issue.Checklist {
			if !ghissue.IsAcceptanceSection(item.Section) {
				continue
			}
			acceptance++
			if !item.Checked {
				open = append(open, item.Text)
			}
		}
		if acceptance == 0 {
			return in.keepOpen("no_criteria", "")
		}
		if len(open) > 0 {
			return in.keepOpen("items_open", strconv.Itoa(len(open)), "count", strconv.Itoa(len(open)))
		}
	}
	for _, sib := range in.Siblings {
		if !sib.Landed {
			return in.keepOpen("sibling", sib.Task.ID, "task", sib.Task.ID, "status", string(sib.Task.Status))
		}
	}
	return closeDecision{Close: true}
}

// renderIssueComment builds the task's comment. It depends only on its input,
// so rendering twice gives the same text and a retry can tell nothing changed.
func renderIssueComment(in issueSyncInput, d closeDecision) string {
	task := in.Task
	var sb strings.Builder
	sb.WriteString(fleetIssueMarker(task.ID) + "\n")

	switch in.Stage {
	case issueStageWorking:
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_working"), "task", task.ID), in.t("fleet_issue_line_phase", "phase", in.t(workingPhaseKey(task.Status))))
		writeIssueFacts(&sb, in)
	case issueStageReview:
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_review"), "task", task.ID), in.t("fleet_issue_line_review"))
		writeIssueFacts(&sb, in)
		writeIssueAcceptance(&sb, in, true)
	case issueStagePRReady:
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_pr_ready"), "task", task.ID), in.t("fleet_issue_line_pr_ready"))
		writeIssuePR(&sb, in)
		writeIssueFacts(&sb, in)
		// A PR that is only ready makes no claim about the checklist.
		writeIssueAcceptance(&sb, in, task.TrustMode != fleet.TrustDirectPR)
	case issueStageEvidenceComplete:
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_evidence"), "task", task.ID), in.t("fleet_issue_line_evidence"))
		writeIssueFacts(&sb, in)
		writeIssueSummary(&sb, in)
	case issueStageMerged:
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_merged"), "task", task.ID), in.t("fleet_issue_line_merged"))
		target := issueTargetBranch(task, in.Project)
		if in.PR != nil && in.PR.BaseBranch != "" {
			target = in.PR.BaseBranch
		}
		fmt.Fprintf(&sb, "- %s\n", in.t("fleet_issue_line_target", "branch", target))
		writeIssuePR(&sb, in)
		if in.PR != nil && in.PR.MergeCommit != "" {
			fmt.Fprintf(&sb, "- %s\n", in.t("fleet_issue_line_commit", "sha", shortSHA(in.PR.MergeCommit)))
		}
		writeIssueFacts(&sb, in)
		writeIssueSummary(&sb, in)
		writeIssueAcceptance(&sb, in, true)
	case issueStageLocalMerged:
		line := "fleet_issue_line_local"
		if in.RemoteError != nil {
			line = "fleet_issue_line_local_unread"
		}
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_local"), "task", task.ID), in.t(line, "branch", issueTargetBranch(task, in.Project)))
		writeIssueLocalCommit(&sb, in)
		if in.Project.Remote != "" {
			fmt.Fprintf(&sb, "- %s\n", in.t("fleet_issue_line_local_rule", "branch", issueRemoteBranch(task, in.Project)))
		}
		writeIssueFacts(&sb, in)
		writeIssueSummary(&sb, in)
		writeIssueAcceptance(&sb, in, true)
	case issueStagePushed:
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_pushed"), "task", task.ID), in.t("fleet_issue_line_pushed", "branch", issueRemoteBranch(task, in.Project)))
		writeIssueLocalCommit(&sb, in)
		writeIssueFacts(&sb, in)
		writeIssueSummary(&sb, in)
		writeIssueAcceptance(&sb, in, true)
	case issueStageUnconfirmed:
		fmt.Fprintf(&sb, "%s\n\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_unconfirmed"), "task", task.ID))
		if in.PRError != "" {
			fmt.Fprintf(&sb, "- %s\n", in.t("fleet_issue_line_reason", "reason", in.PRError))
		}
		writeIssuePR(&sb, in)
		writeIssueFacts(&sb, in)
		writeIssueAcceptance(&sb, in, true)
	case issueStageReport:
		fmt.Fprintf(&sb, "%s\n\n- %s\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_report"), "task", task.ID), in.t("fleet_issue_line_report"), in.t("fleet_issue_line_report_where"))
		writeIssueReported(&sb, in)
	case issueStagePRClosed:
		fmt.Fprintf(&sb, "%s\n\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_pr_closed"), "task", task.ID))
		writeIssuePR(&sb, in)
		writeIssueFacts(&sb, in)
	case issueStageProblem:
		title := "fleet_issue_title_needs_decision"
		if task.Status == fleet.StatusFailed {
			title = "fleet_issue_title_failed"
		}
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t(title), "task", task.ID),
			in.t("fleet_issue_line_reason", "reason", issueFirstNonEmpty(task.StatusReason, in.t("fleet_issue_reason_unspecified"))))
		writeIssueFacts(&sb, in)
	case issueStageCancelled:
		// The status reason names the operator's account, so it stays out
		// of a comment others can read.
		fmt.Fprintf(&sb, "%s\n\n- %s\n", in.t("fleet_issue_heading", "title", in.t("fleet_issue_title_cancelled"), "task", task.ID), in.t("fleet_issue_line_cancelled"))
		writeIssuePR(&sb, in)
		writeIssueFacts(&sb, in)
	}

	fmt.Fprintf(&sb, "\n**%s**\n", in.t("fleet_issue_status_heading"))
	switch {
	case d.AlreadyClosed || d.Close:
		// Same words either way, so the comment is stable once closed.
		fmt.Fprintf(&sb, "- %s\n", in.t("fleet_issue_status_closed"))
	case d.Reason != "":
		fmt.Fprintf(&sb, "- %s\n", in.t("fleet_issue_status_open_reason", "reason", d.Reason))
	default:
		fmt.Fprintf(&sb, "- %s\n", in.t("fleet_issue_status_open"))
	}
	return strings.TrimRight(sb.String(), "\n")
}

func workingPhaseKey(s fleet.Status) string {
	if s == fleet.StatusVerifying {
		return "fleet_issue_phase_verifying"
	}
	return "fleet_issue_phase_running"
}

func writeIssuePR(sb *strings.Builder, in issueSyncInput) {
	if in.Task.PRURL != "" {
		fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_line_pr", "url", in.Task.PRURL))
	}
}

func writeIssueLocalCommit(sb *strings.Builder, in issueSyncInput) {
	if in.LocalSHA != "" {
		fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_line_commit_subject", "sha", shortSHA(in.LocalSHA), "subject", in.LocalSubject))
	}
}

func writeIssueFacts(sb *strings.Builder, in issueSyncInput) {
	task := in.Task
	if task.Branch != "" {
		fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_line_branch", "branch", task.Branch))
	}
	if task.TrustMode != "" {
		fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_line_trust", "mode", string(task.TrustMode)))
	}
}

func writeIssueSummary(sb *strings.Builder, in issueSyncInput) {
	subject := strings.TrimSpace(firstLineOf(in.Task.Goal))
	if in.PR != nil && in.PR.Title != "" {
		subject = in.PR.Title
	}
	if subject != "" {
		fmt.Fprintf(sb, "\n**%s**\n- %s\n", in.t("fleet_issue_summary_heading"), subject)
	}
	if in.PR != nil && len(in.PR.Files) > 0 {
		files := append([]string(nil), in.PR.Files...)
		sort.Strings(files)
		shown := files
		if len(shown) > fleetIssueFilesShown {
			shown = shown[:fleetIssueFilesShown]
		}
		for _, f := range shown {
			fmt.Fprintf(sb, "- `%s`\n", f)
		}
		if extra := len(files) - len(shown); extra > 0 {
			fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_more_files", "count", strconv.Itoa(extra)))
		}
	}
}

func writeIssueAcceptance(sb *strings.Builder, in issueSyncInput, withItems bool) {
	fmt.Fprintf(sb, "\n**%s**\n", in.t("fleet_issue_checks_heading"))
	if len(in.Checks) == 0 {
		fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_checks_none"))
	} else {
		for _, c := range in.Checks {
			mark := "✅"
			if !c.Passed {
				mark = "❌"
			}
			fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_check_line", "mark", mark, "command", c.Command, "code", strconv.Itoa(c.ExitCode)))
		}
	}
	if !withItems || len(in.Items) == 0 {
		return
	}
	ticked := map[string]bool{}
	for _, t := range in.Ticked {
		ticked[t] = true
	}
	var done, open []string
	for _, item := range in.Items {
		if ticked[item.Text] {
			done = append(done, item.Text)
		} else {
			open = append(open, item.Text)
		}
	}
	issueWriteList(sb, in.t("fleet_issue_items_done"), done)
	issueWriteList(sb, in.t("fleet_issue_items_open"), open)
}

// writeIssueReported lists what a scout's report said about each acceptance
// item. Without a per-item report it falls back to the items the task was given.
func writeIssueReported(sb *strings.Builder, in issueSyncInput) {
	reported := false
	for _, item := range in.Reported {
		if item.Report != "" && item.Report != acceptReportNone {
			reported = true
		}
	}
	// "Not mentioned" is a claim about a report that was read. With no item
	// reported there is no such report to speak of.
	if !reported {
		var items []string
		for _, item := range in.Items {
			items = append(items, item.Text)
		}
		issueWriteList(sb, in.t("fleet_issue_items_open"), items)
		return
	}
	fmt.Fprintf(sb, "\n**%s**\n", in.t("fleet_issue_reported_heading"))
	for _, item := range in.Reported {
		switch item.Report {
		case acceptReportEvidence:
			fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_reported_evidence", "item", item.Text))
		case acceptReportExternal:
			line := in.t("fleet_issue_reported_external", "item", item.Text)
			if b := item.Blocker; b != nil && strings.TrimSpace(b.Missing) != "" {
				line = in.t("fleet_issue_reported_external_missing", "item", item.Text, "missing", strings.TrimSpace(b.Missing))
				if owner := strings.TrimSpace(b.Owner); owner != "" {
					line = in.t("fleet_issue_reported_external_owner", "item", item.Text, "missing", strings.TrimSpace(b.Missing), "owner", owner)
				}
			}
			fmt.Fprintf(sb, "- %s\n", line)
		case acceptReportNeeds:
			fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_reported_needs", "item", item.Text))
		default:
			fmt.Fprintf(sb, "- %s\n", in.t("fleet_issue_reported_none", "item", item.Text))
		}
	}
}

func issueWriteList(sb *strings.Builder, heading string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(sb, "\n**%s**\n", heading)
	for _, it := range items {
		fmt.Fprintf(sb, "- %s\n", it)
	}
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func issueFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ── gathering and acting ─────────────────────────────────────────────────────

func (s *FleetIssueSync) sync(ctx context.Context, task fleet.Task, project fleet.Project, opts IssueSyncOptions) (*IssueSyncResult, error) {
	in := issueSyncInput{Task: task, Project: project, Loc: issueLocalizerFor(s.Messages, s.issueLanguage(project))}
	in.Authorized = opts.AuthorizeClose || fleetIssueAutoClose(project)
	in.Checks = s.currentRunChecks(ctx, task.ID)
	in.Items, in.Ticked = s.linkedItems(ctx, task.ID)

	switch task.Status {
	case fleet.StatusRunning, fleet.StatusVerifying:
		in.Stage = issueStageWorking
	case fleet.StatusNeedsDecision, fleet.StatusFailed:
		in.Stage = issueStageProblem
	case fleet.StatusReviewReady:
		in.Stage = issueStageReview
		if task.PRNumber > 0 {
			// It may have been merged or closed on the forge.
			s.resolvePR(ctx, &in)
		}
	case fleet.StatusCancelled:
		in.Stage = issueStageCancelled
	case fleet.StatusDone:
		s.resolveDone(ctx, &in)
	default:
		return nil, nil
	}
	if in.RemoteError != nil {
		if _, told := s.landedRecord(ctx, task.ID); told {
			// What the issue says came from a check that worked; leave it.
			return nil, in.RemoteError
		}
	}

	needIssue := in.Stage == issueStageMerged || in.Stage == issueStagePushed || in.Stage == issueStageEvidenceComplete || in.Stage == issueStageLocalMerged || in.Stage == issueStageReview ||
		in.Stage == issueStagePRReady || in.Stage == issueStageUnconfirmed || in.Stage == issueStagePRClosed || in.Stage == issueStageReport
	if needIssue {
		if issue, err := s.Host.Fetch(ctx, project.RepoPath, task.Source.IssueNumber); err == nil {
			in.Issue = issue
		}
	}
	if in.Stage == issueStageCancelled {
		// A task is often cancelled because its issue was closed. This is the
		// last thing the issue is told, so rather than guess its state, fail
		// and let the timer retry.
		issue, err := s.Host.Fetch(ctx, project.RepoPath, task.Source.IssueNumber)
		if err != nil {
			return nil, fmt.Errorf("read issue #%d: %w", task.Source.IssueNumber, err)
		}
		in.Issue = issue
	}
	if in.Stage == issueStageMerged || in.Stage == issueStagePushed || in.Stage == issueStageEvidenceComplete {
		in.Siblings = s.siblings(ctx, task)
		if s.Acceptance != nil {
			state, err := s.Acceptance(ctx, task.ID)
			if err != nil {
				in.Acceptance = &acceptGate{Code: "unreadable", Message: in.t("fleet_issue_gate_unreadable")}
			} else if state.Structured {
				gate := evaluateAcceptGate(state, true)
				if gate.OK && in.Issue != nil && !issueCriteriaCovered(state, in.Issue) {
					gate = acceptGate{Code: "criteria_changed", Message: in.t("fleet_issue_gate_criteria_changed")}
					if onlyExternalUncovered(state, in.Issue) {
						gate = acceptGate{Code: "external_pending", Message: in.t("fleet_issue_gate_external_pending")}
					}
				}
				in.Acceptance = &gate
			}
		}
	}

	if in.Stage == issueStageReport && s.Acceptance != nil {
		if state, err := s.Acceptance(ctx, task.ID); err == nil && state.Structured {
			in.Reported = state.active()
		}
	}

	if in.PR != nil && in.PR.Merged() {
		observed, err := issueSyncPRLanded(ctx, s.Store, task)
		if err != nil {
			return nil, err
		}
		if !observed {
			targetVerified := in.Stage == issueStageMerged
			if _, err := s.Store.AppendEvent(ctx, task.ID, fleetEventPRLanded, issueSyncLanding{Number: task.PRNumber, TargetVerified: &targetVerified}); err != nil {
				return nil, err
			}
		}
		if in.Stage == issueStageMerged && task.Status == fleet.StatusReviewReady &&
			(in.Acceptance == nil || in.Acceptance.OK) {
			updated, err := s.Store.Transition(ctx, task.ID, fleet.StatusDone, "PR merged on GitHub")
			if err != nil {
				return nil, err
			}
			in.Task = updated
		}
	}

	d := closeDecision{}
	if in.Stage == issueStageMerged || in.Stage == issueStagePushed || in.Stage == issueStageEvidenceComplete || in.Stage == issueStageLocalMerged || in.Stage == issueStageUnconfirmed || in.Stage == issueStagePRClosed || in.Stage == issueStageReport {
		d = decideClose(in)
	} else if in.Issue != nil && strings.EqualFold(strings.TrimSpace(in.Issue.State), "closed") {
		d = closeDecision{AlreadyClosed: true}
	}
	// Close first: the comment must not say "closed" for an issue that is open.
	var closeErr error
	if d.Close {
		if closeErr = s.Host.CloseIssue(ctx, project.RepoPath, task.Source.IssueNumber); closeErr != nil {
			d = in.keepOpen("close_failed", "")
		}
	}
	body := renderIssueComment(in, d)
	sum := sha256.Sum256([]byte(body))
	res := &IssueSyncResult{TaskID: task.ID, Issue: task.Source.IssueNumber, Stage: in.Stage, CommentHash: hex.EncodeToString(sum[:8]), KeptOpen: d.Reason, status: in.Task.Status, commit: in.LocalSHA,
		keptCode: d.Code, keptDetail: d.Detail, unauthorized: d.Code == issueKeptNotAuthorized}
	if res.unauthorized {
		// Say what the owner would run into, rather than offer a go-ahead
		// that is not going to close anything.
		asked := in
		asked.Authorized = true
		if would := decideClose(asked); !would.Close {
			res.keptCode, res.keptDetail = would.Code, would.Detail
		}
	}
	switch {
	case d.Close || d.AlreadyClosed:
		res.issueState = issueStateClosed
	case in.Issue != nil:
		res.issueState = issueStateOpen
	}

	if err := s.Host.UpsertComment(ctx, project.RepoPath, task.Source.IssueNumber, fleetIssueMarker(task.ID), body); err != nil {
		return res, fmt.Errorf("update issue #%d comment: %w", task.Source.IssueNumber, err)
	}
	if closeErr != nil {
		return res, fmt.Errorf("close issue #%d: %w", task.Source.IssueNumber, closeErr)
	}
	if d.Close {
		res.Closed = true
		_, _ = s.Store.AppendEvent(ctx, task.ID, fleetEventIssueClosed, map[string]any{"issue": task.Source.IssueNumber})
		for _, sib := range in.Siblings {
			// Their last result says the issue is open.
			s.refresh[sib.Task.ID] = true
		}
	}
	res.Settled = settledStage(in, d)
	res.inconclusive = (needIssue && in.Issue == nil) || (task.PRNumber > 0 && in.Stage == issueStageUnconfirmed)
	return res, in.RemoteError
}

// issueCriteriaCovered checks the live issue for criteria added or edited
// since the reviewed snapshot. Checked legacy items are already settled.
func issueCriteriaCovered(state acceptState, issue *ghissue.IssueContext) bool {
	if state.Proposal != nil {
		return false
	}
	approved := make(map[string]int)
	for _, item := range state.active() {
		if item.Decision == acceptDecisionApproved {
			approved[strings.TrimSpace(item.Text)]++
		}
	}
	for _, item := range openCriteria(issue) {
		text := strings.TrimSpace(item.Text)
		if approved[text] == 0 {
			return false
		}
		approved[text]--
	}
	return true
}

// onlyExternalUncovered reports whether every open criterion not covered by
// an approval is one of the task's external items.
func onlyExternalUncovered(state acceptState, issue *ghissue.IssueContext) bool {
	external := map[string]bool{}
	for _, item := range state.active() {
		if item.External && item.Decision != acceptDecisionApproved {
			external[strings.TrimSpace(item.Text)] = true
		}
	}
	rest := *issue
	rest.Checklist = nil
	for _, item := range issue.Checklist {
		if !external[strings.TrimSpace(item.Text)] {
			rest.Checklist = append(rest.Checklist, item)
		}
	}
	return len(external) > 0 && issueCriteriaCovered(state, &rest)
}

// settledStage reports whether later re-checks can add nothing: the change
// has landed (or is abandoned, or is local-only and no longer compared with a
// remote) and the issue is closed or closing was not authorized. What is
// still done about an unauthorized merged task is in needsRecheck.
func settledStage(in issueSyncInput, d closeDecision) bool {
	switch in.Stage {
	case issueStageLocalMerged:
		return !in.Rechecked
	case issueStageProblem, issueStagePRClosed, issueStageCancelled, issueStageReport:
		return true
	case issueStageMerged, issueStagePushed, issueStageEvidenceComplete:
		return in.Task.Status != fleet.StatusReviewReady && (d.Close || d.AlreadyClosed || (!in.Authorized && in.Issue != nil))
	}
	return false
}

// resolveDone works out how a done task landed. A pull request's state is
// read from the forge rather than trusted from the task's history.
func (s *FleetIssueSync) resolveDone(ctx context.Context, in *issueSyncInput) {
	task := in.Task
	if task.Shape == fleet.ShapeScout {
		in.Stage = issueStageReport
		return
	}
	if task.PRNumber == 0 {
		if strings.HasPrefix(task.StatusReason, fleetEvidenceFinishedPrefix) {
			in.Stage = issueStageEvidenceComplete
			return
		}
		if task.TrustMode == fleet.TrustLocalOnly && s.approved(ctx, task.ID) {
			s.resolveLocal(ctx, in)
			return
		}
		in.Stage = issueStageUnconfirmed
		in.PRError = in.t("fleet_issue_pr_none")
		return
	}
	s.resolvePR(ctx, in)
}

type issueSyncLanding struct {
	Number         int   `json:"number"`
	TargetVerified *bool `json:"target_verified,omitempty"`
}

func issueSyncPRLanded(ctx context.Context, store *fleet.Store, task fleet.Task) (bool, error) {
	ev, ok, err := store.LastEvent(ctx, task.ID, fleetEventPRLanded)
	if err != nil || !ok {
		return false, err
	}
	var landed issueSyncLanding
	err = json.Unmarshal(ev.Payload, &landed)
	return err == nil && landed.Number == task.PRNumber, err
}

func issueTargetBranch(task fleet.Task, project fleet.Project) string {
	return strings.TrimSpace(issueFirstNonEmpty(task.TargetBranch, project.DefaultBranch))
}

// resolvePR sets the stage from what the forge says about the pull request.
func (s *FleetIssueSync) resolvePR(ctx context.Context, in *issueSyncInput) {
	task, project := in.Task, in.Project
	pr, err := s.Host.PullRequest(ctx, project.RepoPath, task.PRNumber)
	if err != nil {
		in.Stage = issueStageUnconfirmed
		in.PRError = in.t("fleet_issue_pr_lookup_failed", "error", err.Error())
		return
	}
	in.PR = &pr
	switch {
	case pr.Merged():
		target := issueTargetBranch(task, project)
		switch {
		case target == "" || pr.BaseBranch == "":
			in.Stage = issueStageUnconfirmed
			in.PRError = in.t("fleet_issue_pr_no_target")
		case pr.BaseBranch != target:
			in.Stage = issueStageUnconfirmed
			in.PRError = in.t("fleet_issue_pr_wrong_target", "merged", pr.BaseBranch, "target", target)
		default:
			in.Stage = issueStageMerged
		}
	case strings.EqualFold(pr.State, "OPEN"):
		in.Stage = issueStagePRReady
	case strings.EqualFold(pr.State, "CLOSED"):
		in.Stage = issueStagePRClosed
	default:
		in.Stage = issueStageUnconfirmed
		in.PRError = in.t("fleet_issue_pr_state_unknown", "state", pr.State)
	}
}

func (s *FleetIssueSync) approved(ctx context.Context, taskID string) bool {
	_, ok, _ := s.Store.LastEvent(ctx, taskID, fleet.EventDeliveryApproved)
	return ok
}

// currentRunChecks only uses results tied to the latest runner launch.
// An empty round records an event but leaves no check rows.
func (s *FleetIssueSync) currentRunChecks(ctx context.Context, taskID string) []fleet.Verification {
	result, ok, err := s.Store.LastEvent(ctx, taskID, fleet.EventVerification)
	if err != nil || !ok {
		return nil
	}
	start, started, err := s.Store.LastEvent(ctx, taskID, fleet.EventRunStarted)
	if err != nil || (started && result.ID <= start.ID) {
		return nil
	}
	var round struct {
		Attempt int               `json:"attempt"`
		Checks  []json.RawMessage `json:"checks"`
	}
	if err := json.Unmarshal(result.Payload, &round); err != nil || round.Attempt < 1 || len(round.Checks) == 0 {
		return nil
	}

	all, err := s.Store.ListVerifications(ctx, taskID)
	if err != nil {
		return nil
	}
	checks := make([]fleet.Verification, 0, len(round.Checks))
	for _, check := range all {
		if check.Attempt == round.Attempt {
			checks = append(checks, check)
		}
	}
	if len(checks) != len(round.Checks) {
		return nil
	}
	return checks
}

// linkedItems returns the acceptance items the task was given and the texts
// the tracker ticked for it.
func (s *FleetIssueSync) linkedItems(ctx context.Context, taskID string) ([]fleet.IssueItem, []string) {
	var items []fleet.IssueItem
	if ev, ok, _ := s.Store.LastEvent(ctx, taskID, fleet.EventIssueLinked); ok {
		var link struct {
			Items []fleet.IssueItem `json:"items"`
		}
		if json.Unmarshal(ev.Payload, &link) == nil {
			items = link.Items
		}
	}
	var ticked []string
	if ev, ok, _ := s.Store.LastEvent(ctx, taskID, fleet.EventIssueSynced); ok {
		var p struct {
			Ticked []string `json:"ticked"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil {
			ticked = p.Ticked
		}
	}
	return items, ticked
}

// siblings returns the other tasks working on the same issue, with whether
// each has landed on the remote. Cancelled and failed tasks are set aside;
// the issue's own checklist says whether their work was still needed.
func (s *FleetIssueSync) siblings(ctx context.Context, task fleet.Task) []siblingState {
	all, err := s.Store.ListTasks(ctx, fleet.TaskFilter{ProjectID: task.ProjectID})
	if err != nil {
		// Cannot rule out an unfinished sibling: say so by blocking.
		return []siblingState{{Task: fleet.Task{ID: "?", Status: "unknown"}}}
	}
	var out []siblingState
	for _, other := range all {
		if other.ID == task.ID || other.Source.Kind != fleet.SourceIssue || other.Source.IssueNumber != task.Source.IssueNumber {
			continue
		}
		switch other.Status {
		case fleet.StatusCancelled, fleet.StatusFailed:
			continue
		}
		landedByPush := false
		if s.landedLocally(ctx, other) {
			// Ask the remote: its own last sync may be out of date.
			project, perr := s.Store.GetProject(ctx, other.ProjectID)
			if perr == nil && project.Remote != "" {
				if sha, _, cerr := s.taskCommit(ctx, other, project); cerr == nil {
					pushed, rerr := s.Host.RemoteContains(ctx, project.RepoPath, project.Remote, issueTargetBranch(other, project), sha)
					landedByPush = rerr == nil && pushed
				}
			}
		}
		st := siblingState{Task: other, Landed: landedByPush || other.Status == fleet.StatusDone && other.PRNumber == 0 && strings.HasPrefix(other.StatusReason, fleetEvidenceFinishedPrefix)}
		if other.Status == fleet.StatusDone && other.PRNumber > 0 {
			if project, perr := s.Store.GetProject(ctx, other.ProjectID); perr == nil {
				if pr, perr := s.Host.PullRequest(ctx, project.RepoPath, other.PRNumber); perr == nil && pr.Merged() && pr.BaseBranch != "" && pr.BaseBranch == issueTargetBranch(other, project) {
					st.Landed = true
				}
			}
		}
		if st.Landed && s.Acceptance != nil {
			state, err := s.Acceptance(ctx, other.ID)
			st.Landed = err == nil && evaluateAcceptGate(state, true).OK
		}
		out = append(out, st)
	}
	return out
}

// ErrFleetIssueSyncDisabled is returned when no sync is running.
var ErrFleetIssueSyncDisabled = errors.New("fleet: issue sync is not running")
