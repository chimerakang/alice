package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

// A ship task asked for while its issue still depends on others is kept, and
// started once they are done (#312).
//
// It is a row of fleet_tasks with a status of alice's own. alice-core's
// scheduler only picks up tasks that are "queued", so a waiting task runs no
// agent, takes no slot and holds nothing else back. Becoming queued is one
// guarded UPDATE: however many passes, events or batches see the
// dependencies met, one of them moves the task. From there on the scheduler
// applies the usual limits.

// fleetStatusWaiting is the status of a task waiting on its issue's
// dependencies. alice-core does not know it; the API shows it as "queued"
// with dependency_wait set (see fleetWireStatus).
const fleetStatusWaiting fleet.Status = "waiting_dependency"

// Events of a waiting task, beside its status events.
const (
	// fleetEventDependencyWaiting records what the task waits on, when the
	// wait begins and each time that changes.
	fleetEventDependencyWaiting = "dependency.waiting"
	// fleetEventDependencyReady records that nothing is left to wait on.
	fleetEventDependencyReady = "dependency.ready"
)

// fleetLifecycleEvents are the events clients follow: alice-core's and the
// dependency ones.
var fleetLifecycleEvents = append(slices.Clone(fleet.LifecycleEvents), fleetEventDependencyWaiting, fleetEventDependencyReady)

// fleetWireStatus is the status clients are shown.
func fleetWireStatus(s fleet.Status) string {
	if s == fleetStatusWaiting {
		return string(fleet.StatusQueued)
	}
	return string(s)
}

// dependencyWait is why a task is waiting.
type dependencyWait struct {
	TaskID    string            `json:"-"`
	State     string            `json:"state"`
	Blockers  []issueDependency `json:"blockers"`
	Detail    string            `json:"detail,omitempty"`
	CreatedAt time.Time         `json:"-"`
	CheckedAt time.Time         `json:"-"`
}

func newDependencyWait(unmet []issueDependency) dependencyWait {
	w := dependencyWait{State: dependencyState(unmet), Blockers: unmet}
	for _, d := range unmet {
		if d.State == w.State && d.Detail != "" {
			w.Detail = d.Detail
			break
		}
	}
	return w
}

// reason is the task's status reason while it waits.
func (w dependencyWait) reason() string {
	refs := issueRefs(dependencyIssues(w.Blockers))
	if refs == "" {
		return "waiting on dependencies: " + w.State
	}
	return fmt.Sprintf("waiting on %s: %s", refs, w.State)
}

// same reports whether two checks came to the same answer. The wording of an
// error may differ from one try to the next, so details do not count.
func (w dependencyWait) same(o dependencyWait) bool {
	return w.State == o.State && slices.EqualFunc(w.Blockers, o.Blockers, func(a, b issueDependency) bool {
		return a.Issue == b.Issue && a.State == b.State
	})
}

// dependencyWaits stores the waiting tasks. Its writes go straight to
// alice-core's tables, which the two share: alice-core has no way to create
// a task in another status or to change one's goal.
type dependencyWaits struct{ db *sql.DB }

func newDependencyWaits(db *sql.DB) (*dependencyWaits, error) {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS fleet_dependency_waits (
			task_id TEXT PRIMARY KEY,
			state TEXT NOT NULL,
			blockers TEXT NOT NULL DEFAULT '[]',
			detail TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			checked_at INTEGER NOT NULL
		)`,
		// The same work asked for twice is one task, whoever asks.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_fleet_tasks_waiting_issue
			ON fleet_tasks (project_id, issue_number) WHERE status = '` + string(fleetStatusWaiting) + `'`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return nil, fmt.Errorf("fleet dependency wait schema: %w", err)
		}
	}
	return &dependencyWaits{db: db}, nil
}

func (s *dependencyWaits) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func insertFleetEvent(ctx context.Context, tx *sql.Tx, taskID, kind string, payload any, now int64) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO fleet_task_events (task_id, type, payload, created_at) VALUES (?,?,?,?)`,
		taskID, kind, string(raw), now)
	return err
}

// create stores a waiting task and returns its ID. It reports false when the
// issue already has one.
func (s *dependencyWaits) create(ctx context.Context, in fleet.NewTask, trust fleet.TrustMode, w dependencyWait) (string, bool, error) {
	if in.Budget.CostUSD < 0 || in.Budget.Tokens < 0 || in.Budget.UnpricedTokens < 0 {
		return "", false, fmt.Errorf("%w: a budget cannot be negative", fleet.ErrInvalidTask)
	}
	budget, err := json.Marshal(in.Budget)
	if err != nil {
		return "", false, err
	}
	blockers, err := json.Marshal(w.Blockers)
	if err != nil {
		return "", false, err
	}
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", false, err
	}
	id, now, created := hex.EncodeToString(raw[:]), time.Now().UnixMilli(), false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO fleet_tasks
			(id, project_id, shape, goal, source_kind, issue_number, trust_mode, model, priority,
			 status, status_reason, created_at, updated_at, budget)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (project_id, issue_number) WHERE status = '`+string(fleetStatusWaiting)+`' DO NOTHING`,
			id, in.ProjectID, string(fleet.ShapeShip), strings.TrimSpace(in.Goal), string(fleet.SourceIssue), in.Source.IssueNumber,
			string(trust), strings.TrimSpace(in.Model), in.Priority, string(fleetStatusWaiting), w.reason(), now, now, string(budget))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		created = true
		if err := insertFleetEvent(ctx, tx, id, fleet.EventStatus, fleet.StatusChange{To: fleetStatusWaiting, Reason: w.reason()}, now); err != nil {
			return err
		}
		if err := insertFleetEvent(ctx, tx, id, fleetEventDependencyWaiting, w, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO fleet_dependency_waits (task_id, state, blockers, detail, created_at, checked_at) VALUES (?,?,?,?,?,?)`,
			id, w.State, string(blockers), w.Detail, now, now)
		return err
	})
	return id, created, err
}

func (s *dependencyWaits) get(ctx context.Context, taskID string) (dependencyWait, error) {
	w := dependencyWait{TaskID: taskID}
	var blockers string
	var created, checked int64
	err := s.db.QueryRowContext(ctx, `SELECT state, blockers, detail, created_at, checked_at FROM fleet_dependency_waits WHERE task_id = ?`, taskID).
		Scan(&w.State, &blockers, &w.Detail, &created, &checked)
	if err != nil {
		return w, err
	}
	w.CreatedAt, w.CheckedAt = time.UnixMilli(created), time.UnixMilli(checked)
	return w, json.Unmarshal([]byte(blockers), &w.Blockers)
}

// update records the result of a check that leaves the task waiting. The
// task's history grows only when the answer changed.
func (s *dependencyWaits) update(ctx context.Context, taskID string, w dependencyWait, changed bool) error {
	blockers, err := json.Marshal(w.Blockers)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	return s.tx(ctx, func(tx *sql.Tx) error {
		// The guard keeps a slow check from writing over a task that was
		// released or cancelled meanwhile.
		res, err := tx.ExecContext(ctx, `UPDATE fleet_dependency_waits SET state = ?, blockers = ?, detail = ?, checked_at = ?
			WHERE task_id = ? AND EXISTS (SELECT 1 FROM fleet_tasks WHERE id = ? AND status = ?)`,
			w.State, string(blockers), w.Detail, now, taskID, taskID, string(fleetStatusWaiting))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 || !changed {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET status_reason = ?, updated_at = ? WHERE id = ?`, w.reason(), now, taskID); err != nil {
			return err
		}
		return insertFleetEvent(ctx, tx, taskID, fleetEventDependencyWaiting, w, now)
	})
}

// leave moves a waiting task to another status. Only one caller gets true;
// extra runs in the same transaction.
func (s *dependencyWaits) leave(ctx context.Context, taskID string, change fleet.StatusChange, extra func(*sql.Tx, int64) error) (bool, error) {
	now, moved := time.Now().UnixMilli(), false
	var finished any
	if change.To.IsTerminal() {
		finished = now
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET status = ?, status_reason = ?, updated_at = ?, finished_at = ? WHERE id = ? AND status = ?`,
			string(change.To), change.Reason, now, finished, taskID, string(fleetStatusWaiting))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		moved = true
		if extra != nil {
			if err := extra(tx, now); err != nil {
				return err
			}
		}
		change.From = fleetStatusWaiting
		return insertFleetEvent(ctx, tx, taskID, fleet.EventStatus, change, now)
	})
	return moved && err == nil, err
}

// release makes the task an ordinary queued one, with the issue as it reads
// now: it may have been edited while the task waited.
func (s *dependencyWaits) release(ctx context.Context, task fleet.Task, goal string, issue *ghissue.IssueContext, criteria []acceptCriterion) (bool, error) {
	return s.leave(ctx, task.ID, fleet.StatusChange{To: fleet.StatusQueued, Reason: "dependencies met"}, func(tx *sql.Tx, now int64) error {
		if _, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET goal = ? WHERE id = ?`, goal, task.ID); err != nil {
			return err
		}
		if len(criteria) > 0 {
			raw, err := json.Marshal(acceptCriteriaEntry{Version: 1, Source: "dispatch", Items: criteria})
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO fleet_acceptance_log (task_id, kind, run_no, actor, payload, created_at) VALUES (?,?,?,?,?,?)`,
				task.ID, acceptKindCriteria, 0, "system", string(raw), now); err != nil {
				return err
			}
		}
		if err := insertFleetEvent(ctx, tx, task.ID, fleet.EventIssueLinked, issueLinkPayload(task.Source.IssueNumber, issue, criteria), now); err != nil {
			return err
		}
		return insertFleetEvent(ctx, tx, task.ID, fleetEventDependencyReady, map[string]any{"detail": "dependencies met"}, now)
	})
}

func issueLinkPayload(number int, issue *ghissue.IssueContext, criteria []acceptCriterion) map[string]any {
	items := make([]map[string]string, 0, len(criteria))
	for _, c := range criteria {
		items = append(items, map[string]string{"id": c.ID, "text": c.Text})
	}
	return map[string]any{"number": number, "title": issue.Title, "items": items}
}

// ── service ──────────────────────────────────────────────────────────────────

// waitingTask returns the issue's waiting task, if it has one.
func (f *FleetService) waitingTask(ctx context.Context, projectID string, issue int) (fleet.Task, bool, error) {
	tasks, err := f.Store.ListTasks(ctx, fleet.TaskFilter{ProjectID: projectID, Statuses: []fleet.Status{fleetStatusWaiting}})
	if err != nil {
		return fleet.Task{}, false, err
	}
	for _, t := range tasks {
		if t.Source.IssueNumber == issue {
			return t, true, nil
		}
	}
	return fleet.Task{}, false, nil
}

// reuseWaiting answers a ship dispatch for an issue whose task is already
// waiting with that task, after checking once more what it waits on. ok is
// false when there is no such task.
func (f *FleetService) reuseWaiting(ctx context.Context, req fleet.DispatchRequest, opts fleetDispatchOptions) (task fleet.Task, ok bool, err error) {
	if req.Issue <= 0 || f.Waits == nil || (req.Shape != "" && req.Shape != fleet.ShapeShip) {
		return fleet.Task{}, false, nil
	}
	task, ok, err = f.waitingTask(ctx, req.ProjectID, req.Issue)
	if err != nil || !ok {
		return fleet.Task{}, false, err
	}
	if task, err = f.recheckWaiting(ctx, task.ID, nil); err != nil {
		return fleet.Task{}, true, err
	}
	switch {
	case task.Status == fleet.StatusCancelled:
		return fleet.Task{}, true, fmt.Errorf("%w: #%d", fleet.ErrIssueClosed, req.Issue)
	case task.Status == fleetStatusWaiting && opts.NoWait:
		w, err := f.Waits.get(ctx, task.ID)
		if err != nil {
			return fleet.Task{}, true, err
		}
		return fleet.Task{}, true, &issueDependencyError{Issue: req.Issue, Waiting: dependencyIssues(w.Blockers)}
	}
	return task, true, nil
}

// waitOnDependencies stores the task a dispatch asked for, to be started
// when what holds its issue back is done. Callers hold dispatchMu.
func (f *FleetService) waitOnDependencies(ctx context.Context, project fleet.Project, in fleet.NewTask, unmet []issueDependency) (fleet.Task, error) {
	f.linkBlockers(ctx, project, unmet)
	id, created, err := f.Waits.create(ctx, in, project.TrustMode, newDependencyWait(unmet))
	if err != nil {
		return fleet.Task{}, fmt.Errorf("fleet: keep the task for #%d: %w", in.Source.IssueNumber, err)
	}
	if created {
		return f.Store.GetTask(ctx, id)
	}
	task, ok, err := f.waitingTask(ctx, in.ProjectID, in.Source.IssueNumber)
	if err == nil && !ok {
		err = fmt.Errorf("%w: #%d", fleet.ErrIssueBusy, in.Source.IssueNumber)
	}
	return task, err
}

// linkBlockers fills in the address of blockers GitHub did not give one for.
func (f *FleetService) linkBlockers(ctx context.Context, project fleet.Project, unmet []issueDependency) {
	for i := range unmet {
		if unmet[i].URL == "" {
			unmet[i].URL = fleetIssueURL(ctx, project, unmet[i].Issue)
		}
	}
}

// RecheckWaiting looks again at what a waiting task waits on, at the owner's
// request.
func (f *FleetService) RecheckWaiting(ctx context.Context, actor fleet.Actor, taskID string) (fleet.Task, error) {
	task, _, err := f.CheckActorAction(ctx, actor, taskID, fleetOpRecheck)
	if err != nil {
		return task, err
	}
	task, err = f.recheckWaiting(ctx, taskID, nil)
	f.auditAction(ctx, actor, fleetOpRecheck, task, taskID, "", err)
	return task, err
}

// recheckWaiting reads the task's issue and its dependencies again, and
// queues the task when none is left. Whatever cannot be confirmed leaves it
// waiting. It returns the task as it then stands.
func (f *FleetService) recheckWaiting(ctx context.Context, taskID string, pass *dependencyPass) (fleet.Task, error) {
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil || task.Status != fleetStatusWaiting {
		return task, err
	}
	before, err := f.Waits.get(ctx, taskID)
	if err != nil {
		return task, err
	}
	if pass == nil {
		project, err := f.Store.GetProject(ctx, task.ProjectID)
		if err != nil {
			return task, err
		}
		pass = f.newDependencyPass(project)
	}
	number := task.Source.IssueNumber
	keep := func(w dependencyWait) (fleet.Task, error) {
		if err := f.Waits.update(ctx, taskID, w, !w.same(before)); err != nil {
			return task, err
		}
		return f.Store.GetTask(ctx, taskID)
	}

	issue, err := f.issueFetcher().Fetch(ctx, pass.project.RepoPath, number)
	if ctx.Err() != nil {
		return task, ctx.Err()
	}
	if err != nil {
		// What held the task back is still the best that is known.
		return keep(dependencyWait{State: dependencyUnknown, Blockers: before.Blockers,
			Detail: fleetClip(firstLineOf(fmt.Sprintf("read issue #%d: %v", number, err)), 300)})
	}
	if strings.EqualFold(strings.TrimSpace(issue.State), "closed") {
		reason := fmt.Sprintf("issue #%d was closed before the task started", number)
		_, err := f.Waits.leave(ctx, taskID, fleet.StatusChange{To: fleet.StatusCancelled, Reason: reason, Requested: true}, func(tx *sql.Tx, now int64) error {
			return insertFleetEvent(ctx, tx, taskID, fleet.EventReconciled, map[string]any{"to": fleet.StatusCancelled, "reason": reason}, now)
		})
		if err != nil {
			return task, err
		}
		return f.Store.GetTask(ctx, taskID)
	}
	unmet := pass.unmet(ctx, number, issue.Body, true)
	if ctx.Err() != nil {
		// Reads cut short say nothing about the dependencies.
		return task, ctx.Err()
	}
	if len(unmet) > 0 {
		f.linkBlockers(ctx, pass.project, unmet)
		return keep(newDependencyWait(unmet))
	}

	f.dispatchMu.Lock()
	defer f.dispatchMu.Unlock()
	// An earlier task for the issue may have been retried meanwhile.
	if other, busy, err := f.busyTask(ctx, task.ProjectID, number, taskID); err != nil {
		return task, err
	} else if busy {
		return keep(newDependencyWait([]issueDependency{{Issue: number, State: dependencyIssueBusy, Detail: other.ID,
			URL: fleetIssueURL(ctx, pass.project, number)}}))
	}
	criteria := openCriteria(issue)
	goal := f.Config.Questions.shipGoal(fleet.ShapeShip, fleetDispatchGoal(fleet.ShapeShip, acceptanceGoal(number, issue, criteria)))
	released, err := f.Waits.release(ctx, task, goal, issue, criteria)
	if err != nil {
		return task, err
	}
	if released {
		f.Scheduler.Kick()
	}
	return f.Store.GetTask(ctx, taskID)
}

// busyTask returns an unfinished task handling the issue, other than except.
func (f *FleetService) busyTask(ctx context.Context, projectID string, issue int, except string) (fleet.Task, bool, error) {
	busy, err := f.Store.ListTasks(ctx, fleet.TaskFilter{ProjectID: projectID, Statuses: []fleet.Status{
		fleetStatusWaiting, fleet.StatusQueued, fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady, fleet.StatusNeedsDecision,
	}})
	if err != nil {
		return fleet.Task{}, false, err
	}
	for _, o := range busy {
		if o.ID != except && o.Source.Kind == fleet.SourceIssue && o.Source.IssueNumber == issue {
			return o, true, nil
		}
	}
	return fleet.Task{}, false, nil
}

// Cancel cancels a task. One still waiting on dependencies is not
// alice-core's to cancel; the guarded change means it can no longer start.
func (f *FleetService) Cancel(ctx context.Context, actor fleet.Actor, taskID, reason string) (fleet.Task, error) {
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil || task.Status != fleetStatusWaiting || strings.TrimSpace(actor.ID) == "" {
		return f.Commander.Cancel(ctx, actor, taskID, reason)
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		reason = "cancelled by " + actor.ID
	}
	cancelled, err := f.Waits.leave(ctx, taskID, fleet.StatusChange{To: fleet.StatusCancelled, Reason: reason, Requested: true}, nil)
	if err == nil && !cancelled {
		// It was released a moment ago; cancel it as the task it now is.
		return f.Commander.Cancel(ctx, actor, taskID, reason)
	}
	f.auditAction(ctx, actor, fleet.CmdCancel, task, taskID, reason, err)
	if err != nil {
		return task, err
	}
	return f.Store.GetTask(ctx, taskID)
}

// Digest is the fleet's digest, with waiting tasks counted as queued.
func (f *FleetService) Digest(ctx context.Context) (fleet.Digest, error) {
	d, err := f.Commander.Digest(ctx)
	if err != nil {
		return d, err
	}
	waiting, err := f.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleetStatusWaiting}})
	if err != nil {
		return d, err
	}
	for _, t := range waiting {
		for i := range d.Projects {
			if d.Projects[i].ProjectID == t.ProjectID {
				d.Projects[i].Counts.Queued++
				d.Totals.Queued++
			}
		}
	}
	return d, nil
}

// ── background ───────────────────────────────────────────────────────────────

// recheckAllWaiting checks every waiting task once. Tasks of one project
// share what is read.
func (f *FleetService) recheckAllWaiting(ctx context.Context) {
	tasks, err := f.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleetStatusWaiting}, Order: fleet.QueueOrder})
	if err != nil {
		log.Printf("[fleet] list tasks waiting on dependencies: %v", err)
		return
	}
	passes := map[string]*dependencyPass{}
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		pass := passes[task.ProjectID]
		if pass == nil {
			project, err := f.Store.GetProject(ctx, task.ProjectID)
			if err != nil {
				log.Printf("[fleet] project of waiting task %s: %v", task.ID, err)
				continue
			}
			pass = f.newDependencyPass(project)
			passes[task.ProjectID] = pass
		}
		if _, err := f.recheckWaiting(ctx, task.ID, pass); err != nil && ctx.Err() == nil {
			log.Printf("[fleet] recheck waiting task %s: %v", task.ID, err)
		}
	}
}

// endsDependency reports whether an event may have finished a dependency.
func endsDependency(ev fleet.Event) bool {
	if ev.Type != fleet.EventStatus {
		return true
	}
	var change fleet.StatusChange
	return json.Unmarshal(ev.Payload, &change) == nil && change.To.IsTerminal()
}

// runDependencyWaits checks the waiting tasks at start, when a task ends or
// its issue is closed, and at the interval milestone batches use for what
// happens on GitHub alone.
func (f *FleetService) runDependencyWaits(ctx context.Context) error {
	events, err := f.Bus.Subscribe(ctx, fleet.EventFilter{Types: []string{fleet.EventStatus, fleetEventIssueClosed, fleetEventPRLanded}})
	if err != nil {
		return err
	}
	ticker := time.NewTicker(time.Duration(f.Config.Milestone.withDefaults().ReconcileSeconds) * time.Second)
	defer ticker.Stop()
	for {
		f.recheckAllWaiting(ctx)
		for wake := false; !wake; {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				wake = true
			case ev, ok := <-events:
				if !ok {
					return nil
				}
				wake = endsDependency(ev.Event)
			}
		}
	}
}

// waitOf returns why a task is waiting; ok is false for any other task.
func (f *FleetService) waitOf(ctx context.Context, task fleet.Task) (dependencyWait, bool) {
	if task.Status != fleetStatusWaiting || f.Waits == nil {
		return dependencyWait{}, false
	}
	w, err := f.Waits.get(ctx, task.ID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("[fleet] wait of task %s: %v", task.ID, err)
		}
		return dependencyWait{State: dependencyUnknown}, true
	}
	return w, true
}
