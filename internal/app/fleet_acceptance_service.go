package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

// acceptStore is the append-only log of per-item acceptance, in the fleet's
// database. It is alice's own table: the fleet package knows nothing of it.
type acceptStore struct{ db *sql.DB }

func newAcceptStore(db *sql.DB) (*acceptStore, error) {
	if db == nil {
		return nil, errors.New("acceptance log needs a database")
	}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS fleet_acceptance_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL,
			kind TEXT NOT NULL,
			run_no INTEGER NOT NULL DEFAULT 0,
			actor TEXT NOT NULL DEFAULT '',
			payload TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_fleet_acceptance_task ON fleet_acceptance_log(task_id, id)`,
		// One agent report per run, however often the log is read.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fleet_acceptance_run ON fleet_acceptance_log(task_id, run_no) WHERE kind = 'report' AND actor = 'agent'`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return nil, fmt.Errorf("fleet acceptance schema: %w", err)
		}
	}
	return &acceptStore{db: db}, nil
}

// append stores one entry. A duplicate agent report for a run is ignored.
func (s *acceptStore) append(ctx context.Context, taskID, kind string, runNo int, actor string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO fleet_acceptance_log (task_id, kind, run_no, actor, payload, created_at) VALUES (?,?,?,?,?,?)`,
		taskID, kind, runNo, actor, string(raw), time.Now().UnixMilli())
	return err
}

// seed stores a task's first criteria, unless it has criteria already.
func (s *acceptStore) seed(ctx context.Context, taskID string, payload json.RawMessage, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO fleet_acceptance_log (task_id, kind, run_no, actor, payload, created_at)
		SELECT ?, ?, 0, 'system', ?, ? WHERE NOT EXISTS (SELECT 1 FROM fleet_acceptance_log WHERE task_id = ? AND kind = ?)`,
		taskID, acceptKindCriteria, string(payload), at.UnixMilli(), taskID, acceptKindCriteria)
	return err
}

func (s *acceptStore) list(ctx context.Context, taskID string) ([]acceptLogEntry, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, kind, run_no, actor, payload, created_at FROM fleet_acceptance_log WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []acceptLogEntry
	for rows.Next() {
		var e acceptLogEntry
		var payload string
		var ms int64
		if err := rows.Scan(&e.ID, &e.TaskID, &e.Kind, &e.RunNo, &e.Actor, &payload, &ms); err != nil {
			return nil, err
		}
		e.Payload, e.CreatedAt = json.RawMessage(payload), time.UnixMilli(ms)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Errors the web layer maps onto statuses.
var (
	errAcceptInvalid  = errors.New("acceptance: invalid")
	errAcceptConflict = errors.New("acceptance: conflict")
)

func acceptInvalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errAcceptInvalid, fmt.Sprintf(format, a...))
}

// acceptGateError is returned when closing is refused.
type acceptGateError struct{ Gate acceptGate }

func (e *acceptGateError) Error() string   { return "acceptance gate: " + e.Gate.Message }
func (e *acceptGateError) Is(t error) bool { return t == errAcceptConflict }

// Acceptance returns the folded state, after taking in any run's report not
// yet recorded.
func (f *FleetService) Acceptance(ctx context.Context, taskID string) (acceptState, error) {
	return f.acceptanceFrom(ctx, taskID, func() ([]fleet.Event, error) { return f.taskEvents(ctx, taskID) })
}

// acceptanceFrom is Acceptance for a caller that may already hold the
// task's events.
func (f *FleetService) acceptanceFrom(ctx context.Context, taskID string, taskEvents func() ([]fleet.Event, error)) (acceptState, error) {
	if f.Accept == nil {
		return acceptState{ReportedRuns: map[int]bool{}}, nil
	}
	entries, err := f.Accept.list(ctx, taskID)
	if err != nil {
		return acceptState{}, err
	}
	st := foldAcceptance(entries)
	if !st.Structured {
		// A task released from a wait has its items in its history first.
		if err := f.recordReleasedCriteria(ctx, taskID); err != nil {
			return st, err
		}
		if entries, err = f.Accept.list(ctx, taskID); err != nil {
			return st, err
		}
		if st = foldAcceptance(entries); !st.Structured {
			return st, nil
		}
	}
	events, err := taskEvents()
	if err != nil {
		return st, err
	}
	fresh := false
	for i, run := range deliveryRuns(events, nil) {
		n := i + 1
		if st.ReportedRuns[n] || strings.TrimSpace(run.final) == "" {
			continue
		}
		items, errs, found := parseAcceptanceReport(run.final, func(id string) bool { _, ok := st.item(id); return ok })
		if !found {
			continue
		}
		rep := acceptReport{Run: n, Source: "agent", Items: items, Errors: errs}
		if err := f.Accept.append(ctx, taskID, acceptKindReport, n, "agent", rep); err != nil {
			return st, err
		}
		// Later runs are validated against the criteria as the earlier
		// reports left them, so refold between runs.
		entries, err = f.Accept.list(ctx, taskID)
		if err != nil {
			return st, err
		}
		st, fresh = foldAcceptance(entries), true
	}
	_ = fresh
	return f.markExternal(ctx, taskID, st)
}

// markExternal flags the items of a ship task that are external writes.
func (f *FleetService) markExternal(ctx context.Context, taskID string, st acceptState) (acceptState, error) {
	task, err := f.Store.GetTask(ctx, taskID)
	if errors.Is(err, fleet.ErrTaskNotFound) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if task.Shape != fleet.ShapeShip {
		return st, nil
	}
	for i := range st.Items {
		st.Items[i].External = f.ExternalItems.External(st.Items[i].Text)
	}
	return st, nil
}

func (f *FleetService) taskEvents(ctx context.Context, taskID string) ([]fleet.Event, error) {
	var all []fleet.Event
	var after int64
	for page := 0; page < 100; page++ {
		events, next, more, err := f.Commander.TaskEvents(ctx, taskID, after, 1000)
		if err != nil {
			return nil, err
		}
		all = append(all, events...)
		after = next
		if !more {
			break
		}
	}
	return all, nil
}

// openCriteria is the issue's open acceptance items, as the fleet dispatches
// them: unchecked and under an acceptance heading.
func openCriteria(issue *ghissue.IssueContext) []acceptCriterion {
	items := []acceptCriterion{}
	for _, c := range issue.Checklist {
		if c.Checked || !ghissue.IsAcceptanceSection(c.Section) {
			continue
		}
		items = append(items, acceptCriterion{ID: c.ID, Text: c.Text})
	}
	return items
}

// SeedCriteria records version 1 of a task's criteria.
func (f *FleetService) SeedCriteria(ctx context.Context, taskID, source string, items []acceptCriterion) error {
	if f.Accept == nil || len(items) == 0 {
		return nil
	}
	return f.Accept.append(ctx, taskID, acceptKindCriteria, 0, "system",
		acceptCriteriaEntry{Version: 1, Source: source, Items: items})
}

// DispatchIssue queues a ship or scout task for an issue like the fleet's
// own dispatcher, and also keeps the criteria with their IDs and tells the
// agent how to report on them. Anything but an issue goes to the Commander.
//
// A ship task for a project with no verify commands is refused with
// fleet.ErrNoVerifyCommands when fleet.require_verify_commands is set.
// Otherwise it is let through, as it always was.
//
// A ship task for a research issue (see FleetConfig.ResearchLabels) is
// queued as a scout task instead: such an issue has nothing to deliver, so a
// ship task for it ends with no change. The returned task's Shape says what
// was queued, and the task records fleetEventDispatchRerouted.
//
// A ship task for an issue whose last ship task delivered nothing is refused
// with errIssueRepeatNoOutput: the same task again is likely to end the same
// way. DispatchIssueWith and ConfirmRepeat let it through.
//
// A ship task for an issue that depends on unfinished ones is stored with
// status fleet.StatusHeld and starts by itself once they are done (see
// fleet_dependency_wait.go). Asking again returns the same task.
func (f *FleetService) DispatchIssue(ctx context.Context, actor fleet.Actor, req fleet.DispatchRequest) (fleet.Task, error) {
	return f.DispatchIssueWith(ctx, actor, req, fleetDispatchOptions{})
}

// fleetDispatchOptions are the owner's answers to what a dispatch would
// otherwise stop to ask.
type fleetDispatchOptions struct {
	// ConfirmRepeat dispatches a ship task for an issue even though the last
	// one for it delivered nothing.
	ConfirmRepeat bool
	// NoWait refuses a ship task whose issue depends on unfinished ones with
	// an issueDependencyError, instead of keeping it until they are done. A
	// milestone batch does its own waiting.
	NoWait bool
}

// DispatchIssueWith is DispatchIssue with the owner's confirmations.
func (f *FleetService) DispatchIssueWith(ctx context.Context, actor fleet.Actor, req fleet.DispatchRequest, opts fleetDispatchOptions) (fleet.Task, error) {
	if !f.Config.RequireVerifyCommands {
		req.AllowUnverified = true
	}
	if req.Issue <= 0 || f.Accept == nil {
		req.Goal = f.Config.Questions.shipGoal(req.Shape, req.Goal)
		return f.Commander.Dispatch(ctx, actor, req)
	}
	if strings.TrimSpace(actor.ID) == "" {
		return fleet.Task{}, fleet.ErrNoActor
	}
	if task, ok, err := f.reuseWaiting(ctx, req, opts); ok || err != nil {
		return task, err
	}
	project, err := f.Store.GetProject(ctx, req.ProjectID)
	if err != nil {
		return fleet.Task{}, err
	}
	if (req.Shape == "" || req.Shape == fleet.ShapeShip) && !req.AllowUnverified && len(project.VerifyCommands) == 0 {
		return fleet.Task{}, fmt.Errorf("%w: %s", fleet.ErrNoVerifyCommands, project.ID)
	}
	issue, err := f.issueFetcher().Fetch(ctx, project.RepoPath, req.Issue)
	if err != nil {
		return fleet.Task{}, fmt.Errorf("fleet: load issue #%d: %w", req.Issue, err)
	}
	if strings.EqualFold(strings.TrimSpace(issue.State), "closed") {
		return fleet.Task{}, fmt.Errorf("%w: #%d", fleet.ErrIssueClosed, req.Issue)
	}
	rerouted := ""
	if req.Shape == "" || req.Shape == fleet.ShapeShip {
		if rerouted = f.Config.researchIssueMatch(issue); rerouted != "" {
			req.Shape = fleet.ShapeScout
			if strings.EqualFold(strings.TrimSpace(f.Config.ScoutBackend), fleetBackendCodex) {
				// A model picked for a ship task is not one the scout
				// backend runs; let the scout use its own.
				req.Model = ""
			}
		}
	}
	var unmet []issueDependency
	if req.Shape == "" || req.Shape == fleet.ShapeShip {
		unmet = f.newDependencyPass(project).unmet(ctx, req.Issue, issue.Body, !opts.NoWait)
		if ctx.Err() != nil {
			return fleet.Task{}, ctx.Err()
		}
		if len(unmet) > 0 && opts.NoWait {
			if err := dependencyError(req.Issue, unmet); err != nil {
				return fleet.Task{}, err
			}
			return fleet.Task{}, &issueDependencyError{Issue: req.Issue, Waiting: dependencyIssues(unmet)}
		}
	}
	// From here to the stored task, no other dispatch may take the issue.
	f.dispatchMu.Lock()
	defer f.dispatchMu.Unlock()
	o, taken, err := f.busyTask(ctx, req.ProjectID, req.Issue, "")
	if err != nil {
		return fleet.Task{}, err
	}
	if taken {
		if isWaitingShip(o) && req.Shape != fleet.ShapeScout && !opts.NoWait {
			// The same request arrived twice at once.
			return o, nil
		}
		return fleet.Task{}, issueBusyError(req.Issue, o)
	}
	if (req.Shape == "" || req.Shape == fleet.ShapeShip) && !opts.ConfirmRepeat {
		last, empty, err := f.lastShipDeliveredNothing(ctx, req.ProjectID, req.Issue)
		if err != nil {
			return fleet.Task{}, err
		}
		if empty {
			return fleet.Task{}, &issueRepeatError{Issue: req.Issue, TaskID: last.ID}
		}
	}
	criteria := openCriteria(issue)
	in := fleet.NewTask{
		ProjectID: req.ProjectID, Shape: req.Shape, Model: req.Model, Priority: req.Priority, Budget: req.Budget,
		Goal:   f.Config.Questions.shipGoal(req.Shape, fleetDispatchGoal(req.Shape, acceptanceGoal(req.Issue, issue, criteria, f.externalMatcher(req.Shape)))),
		Source: fleet.Source{Kind: fleet.SourceIssue, IssueNumber: req.Issue},
	}
	if len(unmet) > 0 {
		// Its acceptance items are recorded when it is released: the issue
		// may be edited until then.
		return f.waitOnDependencies(ctx, actor, project, fleet.HoldRequest{Task: in, AllowUnverified: req.AllowUnverified}, unmet)
	}
	task, err := f.Store.CreateTask(ctx, in)
	if err != nil {
		return fleet.Task{}, err
	}
	_, _ = f.Store.AppendEvent(ctx, task.ID, fleet.EventIssueLinked, issueLinkPayload(req.Issue, issue, criteria, f.externalMatcher(req.Shape)))
	if rerouted != "" {
		_, _ = f.Store.AppendEvent(ctx, task.ID, fleetEventDispatchRerouted, map[string]any{
			"from": fleet.ShapeShip, "to": fleet.ShapeScout, "reason": issueGateReasonResearch, "matched": rerouted,
		})
	}
	if err := f.SeedCriteria(ctx, task.ID, "dispatch", criteria); err != nil {
		return task, err
	}
	f.Scheduler.Kick()
	return task, nil
}

// errIssueRepeatNoOutput is what a refused dispatch matches when the last ship
// task for the issue delivered nothing and the owner has not confirmed
// another.
var errIssueRepeatNoOutput = errors.New("fleet: the last task for this issue delivered nothing")

// issueRepeatError names the earlier task that delivered nothing.
type issueRepeatError struct {
	Issue  int
	TaskID string
}

func (e *issueRepeatError) Error() string {
	return fmt.Sprintf("the last task for #%d (%s) delivered nothing", e.Issue, e.TaskID)
}

func (e *issueRepeatError) Is(target error) bool { return target == errIssueRepeatNoOutput }

// fleetNothingDeliveredReason starts the status reason alice-core's Deliverer
// gives a ship task whose branch holds no change.
const fleetNothingDeliveredReason = "nothing to deliver"

// lastShipDeliveredNothing finds the most recent finished ship task for the
// issue and reports whether it stopped with nothing to deliver. A task that
// later delivered something is done, not cancelled or failed, and does not
// count; nor does an earlier empty task once a later one has run.
func (f *FleetService) lastShipDeliveredNothing(ctx context.Context, projectID string, issue int) (fleet.Task, bool, error) {
	finished, err := f.Store.ListTasks(ctx, fleet.TaskFilter{ProjectID: projectID, Statuses: []fleet.Status{
		fleet.StatusCancelled, fleet.StatusFailed, fleet.StatusDone,
	}})
	if err != nil {
		return fleet.Task{}, false, err
	}
	var last fleet.Task
	for _, t := range finished {
		if t.Shape != fleet.ShapeShip || t.Source.Kind != fleet.SourceIssue || t.Source.IssueNumber != issue {
			continue
		}
		if last.ID == "" || t.CreatedAt.After(last.CreatedAt) {
			last = t
		}
	}
	if last.ID == "" || last.Status == fleet.StatusDone {
		return last, false, nil
	}
	events, err := f.Store.ListEvents(ctx, last.ID, 0, 0)
	if err != nil {
		return last, false, err
	}
	for _, ev := range events {
		if ev.Type != fleet.EventStatus {
			continue
		}
		var body struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(ev.Payload, &body) == nil && strings.HasPrefix(body.Reason, fleetNothingDeliveredReason) {
			return last, true, nil
		}
	}
	return last, false, nil
}

// issueDependencyError refuses a dispatch whose issue depends on unfinished
// ones when the caller does its own waiting (fleetDispatchOptions.NoWait).
type issueDependencyError struct {
	Issue   int
	Waiting []int
}

func (e *issueDependencyError) Error() string {
	return fmt.Sprintf("#%d waits on %s", e.Issue, issueRefs(e.Waiting))
}

// issueRefs writes issue numbers as "#1, #2".
func issueRefs(numbers []int) string {
	refs := make([]string, len(numbers))
	for i, n := range numbers {
		refs[i] = "#" + strconv.Itoa(n)
	}
	return strings.Join(refs, ", ")
}

// fleetEventDispatchRerouted records a task queued in another shape than the
// one asked for, and why.
const fleetEventDispatchRerouted = "dispatch.rerouted"

const fleetShipDeliveryInstructions = `Fleet delivery rules:
Keep all changes in this task's worktree. Do not push commits, open or merge pull requests, or write to issues or other remote services. Fleet handles repository delivery. If the task requires any other remote write, declare it in the external-actions block at the end of your final message, with its target and reason, and leave it for the owner to choose. Read-only remote queries are allowed. If you need an unavailable credential, report the blocker without searching for credentials outside the worktree.`

func fleetDispatchGoal(shape fleet.Shape, goal string) string {
	if (shape == "" || shape == fleet.ShapeShip) && strings.TrimSpace(goal) != "" {
		return goal + "\n\n" + fleetShipDeliveryInstructions
	}
	return goal
}

// acceptanceGoal writes a dispatched issue's goal. Items isExternal accepts
// are listed apart, as external writes to declare rather than perform.
func acceptanceGoal(number int, issue *ghissue.IssueContext, all []acceptCriterion, isExternal func(string) bool) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Work on GitHub issue #%d: %s\n", number, strings.TrimSpace(issue.Title))
	if body := strings.TrimSpace(issue.Body); body != "" {
		sb.WriteString("\n" + body + "\n")
	}
	var items, external []acceptCriterion
	for _, it := range all {
		if isExternal != nil && isExternal(it.Text) {
			external = append(external, it)
		} else {
			items = append(items, it)
		}
	}
	if len(external) > 0 {
		sb.WriteString("\n" + fleet.AfterApprovalNote + "\n\n")
		for _, it := range external {
			fmt.Fprintf(&sb, "- %s\n", it.Text)
		}
	}
	if len(items) == 0 {
		sb.WriteString("\nDo not edit the issue yourself.")
		return sb.String()
	}
	sb.WriteString("\nAcceptance items still open. Each has an ID:\n\n")
	ids := []string{}
	for i, it := range items {
		fmt.Fprintf(&sb, "- [%s] %s\n", it.ID, it.Text)
		if i < 2 {
			ids = append(ids, it.ID)
		}
	}
	sb.WriteString("\nComplete these. Items already checked in the issue are done; do not redo them.\n\n")
	sb.WriteString("End your final message with one line naming the items you fully completed, in exactly this form:\n\n")
	fmt.Fprintf(&sb, "Completed items: %s\n\n", strings.Join(ids, ", "))
	sb.WriteString("List an item only if it is completely done. If you completed none, write \"Completed items: none\". ")
	sb.WriteString("Do not edit the issue yourself; its checklist is updated for you once your work has been verified.\n\n")
	sb.WriteString(acceptReportInstructions)
	return sb.String()
}

// RefreshCriteria reads the issue again. When its acceptance items differ
// from the ones on record it files a proposal; nothing changes until a
// reviewer applies it.
func (f *FleetService) RefreshCriteria(ctx context.Context, actor fleet.Actor, taskID string) (acceptState, error) {
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil {
		return acceptState{}, err
	}
	st, err := f.Acceptance(ctx, taskID)
	if err != nil {
		return st, err
	}
	if !st.Structured {
		return st, acceptInvalid("task has no criteria on record")
	}
	if task.Source.Kind != fleet.SourceIssue {
		return st, acceptInvalid("task is not from an issue")
	}
	project, err := f.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return st, err
	}
	issue, err := f.issueFetcher().Fetch(ctx, project.RepoPath, task.Source.IssueNumber)
	if err != nil {
		return st, fmt.Errorf("read issue #%d: %w", task.Source.IssueNumber, err)
	}
	var current []acceptCriterion
	for _, it := range st.active() {
		current = append(current, acceptCriterion{ID: it.ID, Text: it.Text})
	}
	merged, diff := reconcileCriteria(current, openCriteria(issue))
	if diff.empty() {
		if st.Proposal != nil {
			_ = f.Accept.append(ctx, taskID, acceptKindDismissed, 0, actor.ID, map[string]string{"reason": "issue matches the criteria again"})
		}
		return f.Acceptance(ctx, taskID)
	}
	if err := f.Accept.append(ctx, taskID, acceptKindProposal, 0, actor.ID,
		acceptProposal{Version: st.Version + 1, Items: merged, Diff: diff}); err != nil {
		return st, err
	}
	return f.Acceptance(ctx, taskID)
}

// ResolveCriteria applies or dismisses the pending proposal.
func (f *FleetService) ResolveCriteria(ctx context.Context, actor fleet.Actor, taskID string, apply bool) (acceptState, error) {
	st, err := f.Acceptance(ctx, taskID)
	if err != nil {
		return st, err
	}
	if st.Proposal == nil {
		return st, fmt.Errorf("%w: no criteria update is waiting", errAcceptConflict)
	}
	if apply {
		err = f.Accept.append(ctx, taskID, acceptKindCriteria, 0, actor.ID,
			acceptCriteriaEntry{Version: st.Proposal.Version, Source: "issue", Items: st.Proposal.Items})
	} else {
		err = f.Accept.append(ctx, taskID, acceptKindDismissed, 0, actor.ID, map[string]string{})
	}
	if err != nil {
		return st, err
	}
	return f.Acceptance(ctx, taskID)
}

var acceptDecisions = map[string]bool{
	acceptDecisionPending: true, acceptDecisionApproved: true, acceptDecisionNeeds: true, acceptDecisionExternal: true,
}

// Decide records a reviewer's call on one item.
func (f *FleetService) Decide(ctx context.Context, actor fleet.Actor, taskID, itemID, decision, note string) (acceptState, error) {
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil {
		return acceptState{}, err
	}
	st, err := f.Acceptance(ctx, taskID)
	if err != nil {
		return st, err
	}
	itemID, note = strings.ToLower(strings.TrimSpace(itemID)), strings.TrimSpace(note)
	it, ok := st.item(itemID)
	switch {
	case !st.Structured:
		return st, acceptInvalid("task has no criteria on record; add them first")
	case !ok:
		return st, acceptInvalid("unknown item %q", itemID)
	case !acceptDecisions[decision]:
		return st, acceptInvalid("unknown decision %q", decision)
	case task.Status != fleet.StatusReviewReady && task.Status != fleet.StatusNeedsDecision &&
		!(task.Status == fleet.StatusDone && task.TrustMode == fleet.TrustDirectPR && task.PRNumber > 0):
		return st, fmt.Errorf("%w: task is %s; items can be reviewed when it awaits the owner", errAcceptConflict, task.Status)
	case decision == acceptDecisionApproved && it.Report != acceptReportEvidence:
		return st, acceptInvalid("item %s has no submitted evidence to approve", itemID)
	case (decision == acceptDecisionNeeds || decision == acceptDecisionExternal) && note == "":
		return st, acceptInvalid("a note is required: say what is missing")
	}
	if err := f.Accept.append(ctx, taskID, acceptKindDecision, 0, actor.ID,
		acceptDecision{ItemID: itemID, Decision: decision, Note: note}); err != nil {
		return st, err
	}
	return f.Acceptance(ctx, taskID)
}

// ManualEntry lets a reviewer record what the agent did not report: for a
// task with no criteria on record, the criteria themselves (Criteria); then
// the evidence, blockers or replies from outside (Items).
func (f *FleetService) ManualEntry(ctx context.Context, actor fleet.Actor, taskID string, criteria []acceptCriterion, items []acceptReportItem) (acceptState, error) {
	if _, err := f.Store.GetTask(ctx, taskID); err != nil {
		return acceptState{}, err
	}
	st, err := f.Acceptance(ctx, taskID)
	if err != nil {
		return st, err
	}
	if !st.Structured {
		seen := map[string]bool{}
		for i := range criteria {
			criteria[i].ID, criteria[i].Text = strings.ToLower(strings.TrimSpace(criteria[i].ID)), strings.TrimSpace(criteria[i].Text)
			if criteria[i].ID == "" {
				criteria[i].ID = fmt.Sprintf("item-%d", i+1)
			}
			if criteria[i].Text == "" || seen[criteria[i].ID] {
				return st, acceptInvalid("criteria need distinct IDs and text")
			}
			seen[criteria[i].ID] = true
		}
		if len(criteria) == 0 {
			return st, acceptInvalid("this task has no criteria on record; give them with the entry")
		}
		if err := f.SeedCriteria(ctx, taskID, "manual", criteria); err != nil {
			return st, err
		}
		if st, err = f.Acceptance(ctx, taskID); err != nil {
			return st, err
		}
	}
	if len(items) == 0 {
		return st, nil
	}
	clean, errs := validateReportItems(items, func(id string) bool { _, ok := st.item(id); return ok })
	if len(errs) > 0 {
		return st, acceptInvalid("%s", strings.Join(errs, "; "))
	}
	if err := f.Accept.append(ctx, taskID, acceptKindReport, 0, actor.ID, acceptReport{Source: "reviewer", Items: clean}); err != nil {
		return st, err
	}
	return f.Acceptance(ctx, taskID)
}

// RequestEvidence sends the items marked "needs evidence" back to the agent
// of the same task: only those items, with the reviewer's notes. Approved
// items stay as they are.
func (f *FleetService) RequestEvidence(ctx context.Context, actor fleet.Actor, taskID string) (fleet.Task, error) {
	st, err := f.Acceptance(ctx, taskID)
	if err != nil {
		return fleet.Task{}, err
	}
	var ids []string
	var sb strings.Builder
	for _, it := range st.active() {
		if it.Decision != acceptDecisionNeeds {
			continue
		}
		ids = append(ids, it.ID)
		fmt.Fprintf(&sb, "- [%s] %s\n  Reviewer: %s\n", it.ID, it.Text, it.Note)
	}
	if len(ids) == 0 {
		return fleet.Task{}, acceptInvalid("no item is marked as needing evidence")
	}
	instruction := "The reviewer needs more evidence for these acceptance items. Work only on them; the other items are approved and stay as they are.\n\n" +
		sb.String() + "\n" + acceptReportInstructions + "\nReport only the items above."
	task, err := f.Commander.Reply(ctx, actor, fleet.ReplyRequest{TaskID: taskID, Text: instruction})
	if err != nil {
		return task, err
	}
	_ = f.Accept.append(ctx, taskID, acceptKindRequest, 0, actor.ID, acceptRequest{Items: ids})
	return task, nil
}

// AutoRerunPaused reports whether automatic reruns must hold off: an item
// waits for an answer from outside.
func (f *FleetService) AutoRerunPaused(ctx context.Context, taskID string) bool {
	st, err := f.Acceptance(ctx, taskID)
	return err != nil || st.ExternalWait()
}

// ErrAwaitingExternal is returned for an automatic rerun held back.
var ErrAwaitingExternal = fmt.Errorf("%w: an acceptance item is awaiting external confirmation; record the reply first", errAcceptConflict)

// Retry reruns a failed or blocked task, unless it waits on an outside answer.
func (f *FleetService) Retry(ctx context.Context, actor fleet.Actor, taskID string) (fleet.Task, error) {
	if f.AutoRerunPaused(ctx, taskID) {
		return fleet.Task{}, ErrAwaitingExternal
	}
	return f.Commander.Retry(ctx, actor, taskID)
}

// noChanges reports whether a task's branch holds no work at all.
func (f *FleetService) noChanges(ctx context.Context, task fleet.Task) bool {
	if task.Shape != fleet.ShapeShip {
		return false
	}
	d, err := f.Commander.TaskDiff(ctx, task.ID)
	return err == nil && diffIsEmpty(d)
}

// noChangesShared is noChanges for a page: it shares the read with the
// other requests of the same view.
func (f *FleetService) noChangesShared(ctx context.Context, task fleet.Task) bool {
	if task.Shape != fleet.ShapeShip {
		return false
	}
	d, err := f.SharedDiff(ctx, task.ID)
	return err == nil && diffIsEmpty(d)
}

// fleetNoChangesTTL is how long a list trusts what it learned about a branch
// before reading it again.
const fleetNoChangesTTL = 30 * time.Second

type fleetNoChangesEntry struct {
	stamp      time.Time // the task's updated_at when it was read
	read       time.Time
	nothing    bool
	refreshing bool
}

// noChangesRemembered is noChanges for a list of tasks. A list must not wait
// on git: on a busy host each of the several commands behind one answer can
// take seconds. So only the first question about a task, or the first since
// the task changed, waits. After that the last answer is given at once, and
// one older than fleetNoChangesTTL is read again in the background for the
// next list. A task waiting for review has no agent running in its
// checkout, so the answer rarely moves; and it only decides which buttons a
// list shows, since every command checks afresh.
func (f *FleetService) noChangesRemembered(ctx context.Context, task fleet.Task) bool {
	return f.rememberNoChanges(ctx, task, f.noChangesShared)
}

func (f *FleetService) rememberNoChanges(ctx context.Context, task fleet.Task, read func(context.Context, fleet.Task) bool) bool {
	f.noChangesMu.Lock()
	e, known := f.noChangesSeen[task.ID]
	if known && e.stamp.Equal(task.UpdatedAt) {
		if time.Since(e.read) >= fleetNoChangesTTL && !e.refreshing {
			e.refreshing = true
			f.noChangesSeen[task.ID] = e
			f.noChangesReads.Add(1)
			go func() {
				defer f.noChangesReads.Done()
				bg, cancel := context.WithTimeout(context.Background(), fleetWebTimeout)
				defer cancel()
				f.storeNoChanges(task, read(bg, task), bg.Err() == nil)
			}()
		}
		f.noChangesMu.Unlock()
		return e.nothing
	}
	f.noChangesMu.Unlock()

	nothing := read(ctx, task)
	// A read cut short says nothing about the branch.
	f.storeNoChanges(task, nothing, ctx.Err() == nil)
	return nothing
}

// storeNoChanges keeps an answer, unless the read behind it was cut short
// or a newer state of the task has been recorded meanwhile.
func (f *FleetService) storeNoChanges(task fleet.Task, nothing, complete bool) {
	f.noChangesMu.Lock()
	defer f.noChangesMu.Unlock()
	e, known := f.noChangesSeen[task.ID]
	if known && e.stamp.After(task.UpdatedAt) {
		return
	}
	if !complete {
		if known && e.stamp.Equal(task.UpdatedAt) {
			e.refreshing = false
			f.noChangesSeen[task.ID] = e
		}
		return
	}
	if f.noChangesSeen == nil {
		f.noChangesSeen = map[string]fleetNoChangesEntry{}
	}
	f.noChangesSeen[task.ID] = fleetNoChangesEntry{stamp: task.UpdatedAt, read: time.Now(), nothing: nothing}
}

// Pass sends a blocked task to review without its automatic verification.
// It approves no item. A task that changed nothing has nothing to deliver, so
// it goes straight to review rather than into a delivery that refuses it.
// The AI review keeps its hands off what was passed until it changes; see
// fleet_review_waiver.go. The dashboard and Telegram both come through here.
func (f *FleetService) Pass(ctx context.Context, actor fleet.Actor, taskID string) (task fleet.Task, err error) {
	task, err = f.Store.GetTask(ctx, taskID)
	if err != nil {
		return task, err
	}
	st, err := f.Acceptance(ctx, taskID)
	if err != nil {
		return task, err
	}
	waiver, err := f.waiveReview(ctx, actor, task)
	if err != nil {
		f.auditAction(ctx, actor, fleet.CmdPass, task, taskID, "", err)
		return task, err
	}
	defer func() { f.settleWaiver(ctx, waiver, actor, taskID, err) }()
	if st.Structured && task.Status == fleet.StatusNeedsDecision && f.noChanges(ctx, task) {
		task, err = f.Store.Transition(ctx, taskID, fleet.StatusReviewReady,
			"waved through by "+actor.ID+": no file changes, evidence only")
		if err == nil {
			_, _ = f.Store.AppendEvent(ctx, taskID, "acceptance.passed", map[string]any{"actor": actor.ID, "evidence_only": true})
		}
		return task, err
	}
	task, err = f.Commander.Pass(ctx, actor, taskID)
	return task, err
}

// CheckClose applies the closing rule to a task.
func (f *FleetService) CheckClose(ctx context.Context, taskID string) (acceptGate, bool, error) {
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil {
		return acceptGate{}, false, err
	}
	st, err := f.Acceptance(ctx, taskID)
	if err != nil {
		return acceptGate{}, false, err
	}
	gate, evidenceOnly := closeGate(task, st, func() bool { return f.noChanges(ctx, task) })
	return gate, evidenceOnly, nil
}

// closeGate is the closing rule itself. noChanges is asked only when the
// answer matters.
func closeGate(task fleet.Task, st acceptState, noChanges func() bool) (acceptGate, bool) {
	evidenceOnly := task.PRNumber == 0 && st.Structured && noChanges()
	done := evidenceOnly || !task.TrustMode.NeedsRemote() || (task.PRNumber > 0 && task.PRURL != "")
	return evaluateAcceptGate(st, done), evidenceOnly
}

// Approve lands a task, once every required item is approved and the
// delivery flow the project asks for is complete. A task with no file
// changes is closed on its evidence alone.
func (f *FleetService) Approve(ctx context.Context, actor fleet.Actor, taskID string, merge bool) (fleet.Task, error) {
	gate, evidenceOnly, err := f.CheckClose(ctx, taskID)
	if err != nil {
		return fleet.Task{}, err
	}
	if !gate.OK {
		return fleet.Task{}, &acceptGateError{Gate: gate}
	}
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil {
		return task, err
	}
	if ctx, err = f.pinWaivedLanding(ctx, task); err != nil {
		command := fleet.CmdApprove
		if merge {
			command = fleet.CmdMerge
		}
		f.auditAction(ctx, actor, command, task, taskID, "", err)
		return task, err
	}
	if evidenceOnly && task.Status == fleet.StatusReviewReady && !task.TrustMode.NeedsRemote() {
		_, _ = f.Store.AppendEvent(ctx, taskID, fleet.EventDeliveryApproved, map[string]any{"approver": actor.ID, "landed": "evidence only"})
		return f.Store.Transition(ctx, taskID, fleet.StatusDone, "approved by "+actor.ID+": evidence only, no file changes")
	}
	if merge {
		return f.Commander.Merge(ctx, actor, taskID)
	}
	return f.Commander.Approve(ctx, actor, taskID)
}

func (f *FleetService) checkAcceptanceBeforeLanding(ctx context.Context, taskID string) error {
	gate, _, err := f.CheckClose(ctx, taskID)
	if err != nil {
		return err
	}
	if !gate.OK {
		return &acceptGateError{Gate: gate}
	}
	return nil
}

const fleetEvidenceFinishedPrefix = "accepted evidence by "

// FinishEvidence completes review when the task has no changes to land.
func (f *FleetService) FinishEvidence(ctx context.Context, actor fleet.Actor, taskID string) (fleet.Task, error) {
	if strings.TrimSpace(actor.ID) == "" {
		return fleet.Task{}, fleet.ErrNoActor
	}
	task, _, err := f.CheckActorAction(ctx, actor, taskID, fleetOpFinishEvidence)
	if err != nil {
		return task, err
	}
	return f.Store.Transition(ctx, taskID, fleet.StatusDone, fleetEvidenceFinishedPrefix+actor.ID+": no file changes")
}

// issueFetcher is where issues are read: the host the Commander's issue
// tracker uses, so dispatch and criteria refresh see the same issue.
func (f *FleetService) issueFetcher() fleet.IssueHost {
	if f.Commander != nil && f.Commander.Issues != nil && f.Commander.Issues.Host != nil {
		return f.Commander.Issues.Host
	}
	return fleet.GitHubIssues{}
}
