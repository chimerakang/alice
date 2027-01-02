package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// The owner waving a task through (issue #319).
//
// A task the AI review handed over can be sent to review by its owner with
// "pass". That decision is stored before the task moves, bound to what the
// owner was looking at: the head commit, the tree of the checkout and the
// evidence. While the task still holds exactly that, the review neither runs
// again nor hands the task back. Once any of it changes the decision is
// marked superseded, for good, and the task is reviewed under the usual
// limits as if nobody had decided.
//
// A waiver is not a pass: no round is changed, FleetReviewPassed stays false
// and no acceptance item is approved. Landing a waived task additionally
// needs its pull request to be open, to go to the task's target branch and to
// be at the waived head; the merge is pinned to that head, and CI must
// have passed on it even in a project that skips merge checks.

// EventFleetReviewWaived is the task event of the owner's decision.
const EventFleetReviewWaived = "review.waived"

// fleetReviewWaiver is one stored decision.
type fleetReviewWaiver struct {
	ID          int64     `json:"-"`
	Actor       string    `json:"actor"`
	Via         string    `json:"via,omitempty"`
	At          time.Time `json:"at"`
	BaseSHA     string    `json:"base_sha"`
	HeadSHA     string    `json:"head_sha"`
	TreeSHA     string    `json:"tree_sha"`
	EvidenceSHA string    `json:"evidence_sha256"`
	// Dirty: TreeSHA was not committed yet. The delivery commits it.
	Dirty bool `json:"dirty"`
	// Round is the latest review round when the owner decided, 0 for none.
	Round int `json:"round"`
	// SupersededAt is when the task was seen to hold something else.
	SupersededAt *time.Time `json:"superseded_at,omitempty"`
	// Newest is the task's latest round now.
	Newest int `json:"-"`
}

// latest reports whether no review round was started after the decision.
func (w *fleetReviewWaiver) latest() bool { return w != nil && w.Newest <= w.Round }

// stands reports whether the decision is the last word on the task, as far
// as is recorded. Whether the task still holds what it is bound to is
// waiverCovers' to say.
func (w *fleetReviewWaiver) stands() bool { return w.latest() && w.SupersededAt == nil }

const fleetReviewWaiverSchema = `CREATE TABLE IF NOT EXISTS fleet_review_waivers (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id TEXT NOT NULL,
	actor TEXT NOT NULL,
	via TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	base_sha TEXT NOT NULL,
	head_sha TEXT NOT NULL,
	tree_sha TEXT NOT NULL,
	evidence_sha TEXT NOT NULL,
	dirty INTEGER NOT NULL DEFAULT 0,
	round INTEGER NOT NULL DEFAULT 0,
	superseded_at INTEGER
)`

const fleetReviewWaiverIndex = `CREATE INDEX IF NOT EXISTS idx_fleet_review_waivers_task ON fleet_review_waivers(task_id, id)`

func (s *fleetReviewStore) addWaiver(ctx context.Context, actor fleet.Actor, snap fleetReviewSnapshot) (int64, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO fleet_review_waivers
		(task_id, actor, via, created_at, base_sha, head_sha, tree_sha, evidence_sha, dirty, round)
		VALUES (?,?,?,?,?,?,?,?,?, (SELECT COALESCE(MAX(round), 0) FROM fleet_reviews WHERE task_id = ?))`,
		snap.TaskID, actor.ID, actor.Via, s.now().UnixMilli(), snap.BaseSHA, snap.HeadSHA, snap.TreeSHA, snap.EvidenceSHA, snap.Dirty, snap.TaskID)
	if err != nil {
		return 0, fmt.Errorf("fleet review: record the owner's decision: %w", err)
	}
	return res.LastInsertId()
}

// dropWaiver removes a decision that was never carried out.
func (s *fleetReviewStore) dropWaiver(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM fleet_review_waivers WHERE id = ?`, id)
	return err
}

// waiver returns a task's most recent decision, or nil.
func (s *fleetReviewStore) waiver(ctx context.Context, taskID string) (*fleetReviewWaiver, error) {
	var (
		w          fleetReviewWaiver
		at         int64
		superseded sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx, `SELECT id, actor, via, created_at, base_sha, head_sha, tree_sha, evidence_sha, dirty, round, superseded_at,
		(SELECT COALESCE(MAX(round), 0) FROM fleet_reviews r WHERE r.task_id = w.task_id)
		FROM fleet_review_waivers w WHERE task_id = ? ORDER BY id DESC LIMIT 1`, taskID).
		Scan(&w.ID, &w.Actor, &w.Via, &at, &w.BaseSHA, &w.HeadSHA, &w.TreeSHA, &w.EvidenceSHA, &w.Dirty, &w.Round, &superseded, &w.Newest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("fleet review: read the owner's decision: %w", err)
	}
	w.At = time.UnixMilli(at)
	if superseded.Valid {
		t := time.UnixMilli(superseded.Int64)
		w.SupersededAt = &t
	}
	return &w, nil
}

// waiverCovers reports whether the decision is about what snap holds.
// committed is true when that is the commit the delivery made of a checkout
// waived with uncommitted changes: the same tree, right on top of its head.
func (f *FleetService) waiverCovers(ctx context.Context, w *fleetReviewWaiver, task fleet.Task, snap fleetReviewSnapshot) (covers, committed bool) {
	if w.TreeSHA != snap.TreeSHA || w.EvidenceSHA != snap.EvidenceSHA {
		return false, false
	}
	if w.HeadSHA == snap.HeadSHA {
		return true, false
	}
	if !w.Dirty || snap.Dirty || task.WorktreePath == "" {
		return false, false
	}
	parents, err := fleetReviewGit(ctx, task.WorktreePath, nil, "rev-list", "--parents", "-n", "1", snap.HeadSHA)
	return err == nil && strings.TrimSpace(parents) == snap.HeadSHA+" "+w.HeadSHA, true
}

// standingWaiver returns the decision that covers snap, or nil. One that no
// longer covers the task is marked superseded; moved is then true, and stays
// so until another round or decision follows.
func (f *FleetService) standingWaiver(ctx context.Context, task fleet.Task, snap fleetReviewSnapshot) (w *fleetReviewWaiver, moved bool, err error) {
	store := f.Review.store
	if w, err = store.waiver(ctx, task.ID); err != nil || !w.latest() {
		return nil, false, err
	}
	if w.SupersededAt != nil {
		return nil, true, nil
	}
	covers, committed := f.waiverCovers(ctx, w, task, snap)
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if !covers {
		_, err = store.db.ExecContext(ctx, `UPDATE fleet_review_waivers SET superseded_at = ? WHERE id = ? AND superseded_at IS NULL`, store.now().UnixMilli(), w.ID)
		return nil, err == nil, err
	}
	if committed {
		if _, err := store.db.ExecContext(ctx, `UPDATE fleet_review_waivers SET head_sha = ?, dirty = 0 WHERE id = ?`, snap.HeadSHA, w.ID); err != nil {
			return nil, false, err
		}
		w.HeadSHA, w.Dirty = snap.HeadSHA, false
	}
	return w, false, nil
}

// waiveReview stores the owner's decision to send a task on, before the task
// moves, so that whoever sees it at review_ready finds the decision too. It
// returns 0 when the task is not one the AI review looks at.
func (f *FleetService) waiveReview(ctx context.Context, actor fleet.Actor, task fleet.Task) (int64, error) {
	if f.Review == nil || task.Shape != fleet.ShapeShip || task.Status != fleet.StatusNeedsDecision || strings.TrimSpace(actor.ID) == "" {
		return 0, nil
	}
	project, err := f.Store.GetProject(ctx, task.ProjectID)
	if err != nil || !fleetReviewEnabled(project) {
		return 0, err
	}
	snap, err := f.reviewSnapshot(ctx, task, 1)
	if err != nil {
		return 0, fmt.Errorf("cannot read what would be sent to review: %w", err)
	}
	return f.Review.store.addWaiver(ctx, actor, snap)
}

// settleWaiver follows a decision up once the task was, or was not, moved.
func (f *FleetService) settleWaiver(ctx context.Context, id int64, actor fleet.Actor, taskID string, cause error) {
	if id == 0 {
		return
	}
	ctx = context.WithoutCancel(ctx)
	var refused *fleet.TransitionError
	if errors.As(cause, &refused) && refused.To == fleet.StatusReviewReady {
		if err := f.Review.store.dropWaiver(ctx, id); err != nil {
			log.Printf("[fleet] review of task %s: drop the decision: %v", taskID, err)
		}
		return
	}
	if task, err := f.Store.GetTask(ctx, taskID); cause != nil && (err != nil || task.Status == fleet.StatusNeedsDecision) {
		return // it may never have moved; do not claim it did
	}
	w, err := f.Review.store.waiver(ctx, taskID)
	if err != nil || w == nil || w.ID != id {
		return
	}
	if _, err := f.Store.AppendEvent(ctx, taskID, EventFleetReviewWaived, map[string]any{
		"actor": actor.ID, "via": actor.Via, "round": w.Round, "base_sha": w.BaseSHA, "head_sha": w.HeadSHA, "tree_sha": w.TreeSHA, "evidence_sha256": w.EvidenceSHA,
	}); err != nil {
		log.Printf("[fleet] review of task %s: record the decision: %v", taskID, err)
	}
}

// overruled reports whether the owner waved the task through while round was
// still under way. Its result is then only kept for the record.
func (s *fleetReviewService) overruled(ctx context.Context, round fleetReviewRound) bool {
	w, err := s.store.waiver(ctx, round.TaskID)
	if err != nil {
		log.Printf("[fleet] review of task %s: %v", round.TaskID, err)
		return false
	}
	return w.stands() && w.Round == round.Round && !w.At.Before(round.StartedAt)
}

// pollWaivers looks for waived tasks that no longer hold what was waived, and
// has them reviewed again. An unchanged task costs two git reads that hash no
// file content.
func (s *fleetReviewService) pollWaivers(ctx context.Context) {
	tasks, err := s.fleet.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleet.StatusReviewReady}})
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[fleet] review waiver poll: %v", err)
		}
		return
	}
	for _, task := range tasks {
		if task.Shape != fleet.ShapeShip || ctx.Err() != nil {
			continue
		}
		w, err := s.store.waiver(ctx, task.ID)
		if err != nil || !w.latest() {
			continue
		}
		if w.SupersededAt != nil || s.waiverMoved(ctx, w, task) {
			s.Trigger(ctx, task.ID)
		}
	}
}

// waiverMoved is the cheap question before a full snapshot. What cannot be
// read counts as unchanged: a passing git error is no reason to ask again.
func (s *fleetReviewService) waiverMoved(ctx context.Context, w *fleetReviewWaiver, task fleet.Task) bool {
	snap := fleetReviewSnapshot{TaskID: task.ID}
	if err := s.fleet.reviewEvidence(ctx, task, &snap); err != nil {
		return false
	}
	if snap.EvidenceSHA != w.EvidenceSHA {
		return true
	}
	if task.WorktreePath == "" {
		return false
	}
	head, err := fleetReviewGit(ctx, task.WorktreePath, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return false
	}
	if strings.TrimSpace(head) != w.HeadSHA {
		return true
	}
	status, err := fleetReviewGit(ctx, task.WorktreePath, nil, "status", "--porcelain", "--untracked-files=all")
	return err == nil && (strings.TrimSpace(status) != "" || w.Dirty)
}

// ---------------------------------------------------------------------------
// Landing a waived task

// Why a waived task was not landed. They are also error codes of the web API.
const (
	fleetHoldWaiverStale    = "waiver_stale"     // the change is not the one waved through
	fleetHoldWaiverPRState  = "waiver_pr_state"  // the pull request is not open
	fleetHoldWaiverPRTarget = "waiver_pr_target" // it goes to another branch
	fleetHoldWaiverPRHead   = "waiver_pr_head"   // it is not at the waved-through commit
)

// fleetWaiverHoldError is a landing refused because what would be merged is
// not what the owner waved through.
type fleetWaiverHoldError struct {
	Code   string
	Number int
	Got    string
	Want   string
}

func (e *fleetWaiverHoldError) Error() string {
	switch e.Code {
	case fleetHoldWaiverPRState:
		return fmt.Sprintf("pull request #%d is %s, not open", e.Number, e.Got)
	case fleetHoldWaiverPRTarget:
		return fmt.Sprintf("pull request #%d goes to %s, but the task targets %s", e.Number, e.Got, e.Want)
	case fleetHoldWaiverPRHead:
		return fmt.Sprintf("pull request #%d is at %s, not at the waved-through commit %s", e.Number, e.Got, e.Want)
	}
	return "the change, its checks or its evidence moved on after it was waved through; it goes back to review"
}

type fleetMergeHeadKey struct{}

// fleetPinnedHead is the commit a merge under ctx must find, or "".
func fleetPinnedHead(ctx context.Context) string {
	head, _ := ctx.Value(fleetMergeHeadKey{}).(string)
	return head
}

// pinWaivedLanding checks, for a task its owner waved through, that what is
// about to land is what they saw, and returns a context that pins the merge
// to it. The pull request's checks must have passed on that very commit,
// whatever the project's SkipMergeChecks says; see waivedChecks. Other tasks
// are left as they are.
func (f *FleetService) pinWaivedLanding(ctx context.Context, task fleet.Task) (context.Context, error) {
	if f.Review == nil || task.Shape != fleet.ShapeShip || task.Status != fleet.StatusReviewReady {
		return ctx, nil
	}
	w, err := f.Review.store.waiver(ctx, task.ID)
	if err != nil || !w.latest() {
		return ctx, err
	}
	project, err := f.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return ctx, err
	}
	snap, err := f.reviewSnapshot(ctx, task, 1)
	if err != nil {
		return ctx, err
	}
	if w, _, err = f.standingWaiver(ctx, task, snap); err != nil {
		return ctx, err
	}
	if w == nil && !fleetReviewEnabled(project) {
		// The review was turned off since, and the decision is void: an
		// ordinary task. One that stands still asks for CI.
		return ctx, nil
	}
	if w == nil {
		// The next poll sends it back to review, unless the review itself
		// passed this very change.
		passed, err := f.FleetReviewPassed(ctx, task.ID, snap.BaseSHA, snap.HeadSHA)
		if err != nil || passed {
			return ctx, err
		}
		return ctx, &fleetWaiverHoldError{Code: fleetHoldWaiverStale}
	}
	if task.PRNumber == 0 {
		return ctx, nil
	}
	host, dir, n := f.Review.ci, task.WorktreePath, task.PRNumber
	unreadable := func(err error) error { return &fleetChecksUnreadableError{Number: n, Err: err} }
	pr, err := host.PullRequest(ctx, dir, n)
	if err != nil {
		return ctx, unreadable(err)
	}
	target := issueTargetBranch(task, project)
	switch {
	case !strings.EqualFold(pr.State, "OPEN"):
		return ctx, &fleetWaiverHoldError{Code: fleetHoldWaiverPRState, Number: n, Got: pr.State}
	case target == "" || pr.BaseBranch != target:
		return ctx, &fleetWaiverHoldError{Code: fleetHoldWaiverPRTarget, Number: n, Got: pr.BaseBranch, Want: target}
	case pr.HeadSHA != w.HeadSHA:
		return ctx, &fleetWaiverHoldError{Code: fleetHoldWaiverPRHead, Number: n, Got: shortSHA(pr.HeadSHA), Want: shortSHA(w.HeadSHA)}
	}
	if err := f.waivedChecks(ctx, task, project, pr.URL, target, w.HeadSHA); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, fleetMergeHeadKey{}, w.HeadSHA), nil
}

// waivedChecks returns nil only when CI passed on head, the commit that was
// waved through. Waving a task through answers the AI review, not CI, so the
// project's SkipMergeChecks has no say here: a check that is running, failed
// or cannot be read holds the merge, and so does one the project names or
// GitHub requires on the target branch that never ran.
func (f *FleetService) waivedChecks(ctx context.Context, task fleet.Task, project fleet.Project, prURL, target, head string) error {
	host, dir, n := f.Review.ci, task.WorktreePath, task.PRNumber
	unreadable := func(err error) error { return &fleetChecksUnreadableError{Number: n, Err: err} }
	repo, err := host.Repository(ctx, dir, project.Remote)
	if err != nil {
		return unreadable(err)
	}
	protected, err := host.RequiredChecks(ctx, dir, repo, target)
	if err != nil {
		return unreadable(err)
	}
	runs, err := host.CheckRuns(ctx, dir, repo, head)
	if err != nil {
		return unreadable(err)
	}
	workflows, err := host.WorkflowRuns(ctx, dir, repo, head)
	if err != nil {
		return unreadable(err)
	}

	named := fleetCIRequirements(project, nil)
	var checks []fleetReviewCICheck
	seen := map[string]bool{}
	for _, req := range named {
		c, err := evaluateCI(ctx, host, dir, repo, head, req, runs)
		if err != nil {
			return unreadable(err)
		}
		checks = append(checks, c)
	}
	others, err := evaluateOtherCI(ctx, host, dir, repo, head, named, runs, workflows)
	if err != nil {
		return unreadable(err)
	}
	checks = append(checks, others...)
	for _, c := range checks {
		seen[c.Name] = true
	}
	for _, name := range protected {
		if !seen[name] {
			seen[name] = true
			checks = append(checks, fleetReviewCICheck{Name: name, State: fleetCICheckMissing})
		}
	}

	held := &fleet.PullRequestChecksError{Number: n, URL: prURL}
	for _, c := range checks {
		switch c.State {
		case fleetCICheckPassed, fleetCICheckSkipped:
		case fleetCICheckPending, fleetCICheckMissing:
			held.Pending = append(held.Pending, c.Name)
		default:
			held.Failed = append(held.Failed, c.Name)
		}
	}
	if len(held.Pending)+len(held.Failed) > 0 {
		return held
	}
	// Nothing is required and nothing ran: the project has no CI, unless
	// GitHub has just not registered it yet.
	if grace := f.Config.mergeChecksGrace(); len(checks) == 0 && grace > 0 {
		act, err := host.Activity(ctx, dir, n)
		if err != nil {
			return unreadable(err)
		}
		if wait := min(grace-f.Review.store.now().Sub(act.UpdatedAt), grace); wait > 0 {
			return &fleetChecksNotRegisteredError{Number: n, Wait: wait}
		}
	}
	return nil
}
