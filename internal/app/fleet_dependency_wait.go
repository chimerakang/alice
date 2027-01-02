package app

import (
	"context"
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
// It is an alice-core task with status fleet.StatusHeld: it runs no agent,
// takes no slot and holds nothing else back. What it waits on is in the
// hold's data. alice decides when the wait is over; alice-core makes sure
// only one of however many passes, events or batches that see it releases
// the task. From there on the scheduler applies the usual limits.

// fleetEventCriteriaSeeded carries the acceptance items a task was released
// with. alice-core stores it together with the release; the acceptance log,
// which is alice's own, takes them from it (see recordReleasedCriteria).
const fleetEventCriteriaSeeded = "acceptance.seeded"

// Events of tasks that waited before alice-core had held tasks. They are
// only read, for the history of those tasks.
const (
	legacyEventDependencyWaiting = "dependency.waiting"
	legacyEventDependencyReady   = "dependency.ready"
)

// fleetLifecycleEvents are the events clients follow.
var fleetLifecycleEvents = append(slices.Clone(fleet.LifecycleEvents), legacyEventDependencyWaiting, legacyEventDependencyReady,
	fleetEventIssueSyncResult)

// fleetDependencyActor releases and cancels waiting tasks on nobody's request.
var fleetDependencyActor = fleet.Actor{ID: "alice", Via: "dependencies"}

// fleetWireStatus is the status clients are shown: a held task is a queued
// one with dependency_wait set.
func fleetWireStatus(s fleet.Status) string {
	if s == fleet.StatusHeld {
		return string(fleet.StatusQueued)
	}
	return string(s)
}

// dependencyWait is why a task is waiting. Its JSON is the hold's data.
type dependencyWait struct {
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

// same reports whether two checks came to the same answer. The wording of a
// read error may differ from one try to the next, so it does not count.
func (w dependencyWait) same(o dependencyWait) bool {
	return w.State == o.State && (w.State == dependencyUnknown || w.Detail == o.Detail) &&
		slices.EqualFunc(w.Blockers, o.Blockers, func(a, b issueDependency) bool {
			return a.Issue == b.Issue && a.State == b.State && a.Task == b.Task && (a.State == dependencyUnknown || a.Detail == b.Detail)
		})
}

func (w dependencyWait) hold() (fleet.Hold, error) {
	if w.Blockers == nil {
		w.Blockers = []issueDependency{}
	}
	data, err := json.Marshal(w)
	return fleet.Hold{Reason: w.reason(), Data: data}, err
}

// waitOf returns why a task is waiting; ok is false for any other task.
func waitOf(task fleet.Task) (w dependencyWait, ok bool) {
	if task.Status != fleet.StatusHeld || task.Hold == nil {
		return dependencyWait{}, false
	}
	if err := json.Unmarshal(task.Hold.Data, &w); err != nil || w.State == "" {
		w = dependencyWait{State: dependencyUnknown}
	}
	w.CreatedAt, w.CheckedAt = task.CreatedAt, task.Hold.CheckedAt
	return w, true
}

func issueLinkPayload(number int, issue *ghissue.IssueContext, criteria []acceptCriterion, isExternal func(string) bool) map[string]any {
	items := make([]fleet.IssueItem, 0, len(criteria))
	for _, c := range criteria {
		items = append(items, fleet.IssueItem{ID: c.ID, Text: c.Text, External: isExternal != nil && isExternal(c.Text)})
	}
	return map[string]any{"number": number, "title": issue.Title, "items": items}
}

// ── service ──────────────────────────────────────────────────────────────────

// waitingTask returns the issue's waiting task, if it has one.
func (f *FleetService) waitingTask(ctx context.Context, projectID string, issue int) (fleet.Task, bool, error) {
	tasks, err := f.Store.ListTasks(ctx, fleet.TaskFilter{ProjectID: projectID, Statuses: []fleet.Status{fleet.StatusHeld}})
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
	if req.Issue <= 0 || (req.Shape != "" && req.Shape != fleet.ShapeShip) {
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
	case task.Status == fleet.StatusHeld && opts.NoWait:
		w, _ := waitOf(task)
		return fleet.Task{}, true, &issueDependencyError{Issue: req.Issue, Waiting: dependencyIssues(w.Blockers)}
	}
	return task, true, nil
}

// waitOnDependencies stores the task a dispatch asked for, to be started
// when what holds its issue back is done. Callers hold dispatchMu.
func (f *FleetService) waitOnDependencies(ctx context.Context, actor fleet.Actor, project fleet.Project, req fleet.HoldRequest, unmet []issueDependency) (fleet.Task, error) {
	f.linkBlockers(ctx, project, unmet)
	hold, err := newDependencyWait(unmet).hold()
	if err != nil {
		return fleet.Task{}, err
	}
	req.Hold = hold
	task, created, err := f.Commander.Hold(ctx, actor, req)
	if err != nil {
		return fleet.Task{}, fmt.Errorf("fleet: keep the task for #%d: %w", req.Task.Source.IssueNumber, err)
	}
	if !created && !isWaitingShip(task) {
		// The issue was taken in the meantime, by a retry say. That task may
		// be running already; it is not the one asked for.
		return fleet.Task{}, issueBusyError(req.Task.Source.IssueNumber, task)
	}
	return task, nil
}

func isWaitingShip(t fleet.Task) bool {
	return t.Status == fleet.StatusHeld && t.Shape == fleet.ShapeShip
}

func issueBusyError(issue int, by fleet.Task) error {
	return fmt.Errorf("%w: #%d is being handled by task %s (%s)", fleet.ErrIssueBusy, issue, by.ID, fleetWireStatus(by.Status))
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
	if err != nil || task.Status != fleet.StatusHeld {
		return task, err
	}
	before, _ := waitOf(task)
	if pass == nil {
		project, err := f.Store.GetProject(ctx, task.ProjectID)
		if err != nil {
			return task, err
		}
		pass = f.newDependencyPass(project)
	}
	number := task.Source.IssueNumber
	keep := func(w dependencyWait) (fleet.Task, error) {
		if w.same(before) {
			w = before
		}
		hold, err := w.hold()
		if err != nil {
			return task, err
		}
		updated, err := f.Store.UpdateHold(ctx, taskID, hold)
		if errors.Is(err, fleet.ErrNotHeld) {
			// Released or cancelled while this check was reading.
			return f.Store.GetTask(ctx, taskID)
		} else if err != nil {
			return task, err
		}
		return updated, nil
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
		return f.cancelClosed(ctx, taskID, fmt.Sprintf("issue #%d was closed before the task started", number))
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
	var notReady *fleetNotReadyError
	if err := f.shipReady(ctx, pass.project); errors.As(err, &notReady) {
		return keep(dependencyWait{State: dependencyNotReady, Detail: fleetClip(notReady.Reason, 300)})
	}

	f.dispatchMu.Lock()
	defer f.dispatchMu.Unlock()
	if task, err = f.Store.GetTask(ctx, taskID); err != nil || task.Status != fleet.StatusHeld {
		return task, err
	}
	criteria := openCriteria(issue)
	goal := f.Config.Questions.shipGoal(fleet.ShapeShip, fleetDispatchGoal(fleet.ShapeShip, acceptanceGoal(number, issue, criteria, f.externalMatcher(fleet.ShapeShip))))
	release := fleet.Release{Reason: "dependencies met", Goal: &goal, Events: []fleet.NewEvent{
		{Type: fleet.EventIssueLinked, Payload: issueLinkPayload(number, issue, criteria, f.externalMatcher(fleet.ShapeShip))},
	}}
	if len(criteria) > 0 {
		release.Events = append(release.Events, fleet.NewEvent{Type: fleetEventCriteriaSeeded,
			Payload: acceptCriteriaEntry{Version: 1, Source: "dispatch", Items: criteria}})
	}
	// An earlier task for the issue may have been retried meanwhile. Asking
	// first keeps refused releases out of the audit log; alice-core has the
	// last word.
	other, busy, err := f.busyTask(ctx, task.ProjectID, number, taskID)
	if err != nil {
		return task, err
	}
	if !busy {
		released, err := f.Commander.Release(ctx, fleetDependencyActor, taskID, release)
		switch {
		case err == nil:
			if err := f.recordReleasedCriteria(ctx, taskID); err != nil {
				// Whoever reads the acceptance state next tries again.
				log.Printf("[fleet] record acceptance items of task %s: %v", taskID, err)
			}
			return released, nil
		case errors.Is(err, fleet.ErrNotHeld):
			return f.Store.GetTask(ctx, taskID)
		case !errors.Is(err, fleet.ErrSourceBusy):
			return task, err
		}
		if other, _, err = f.busyTask(ctx, task.ProjectID, number, taskID); err != nil {
			return task, err
		}
	}
	return keep(newDependencyWait([]issueDependency{{Issue: number, State: dependencyIssueBusy, Detail: other.ID,
		URL: fleetIssueURL(ctx, pass.project, number)}}))
}

// cancelClosed ends a waiting task whose issue was closed, the way
// alice-core's Reconciler ends the tasks it looks after.
func (f *FleetService) cancelClosed(ctx context.Context, taskID, reason string) (fleet.Task, error) {
	f.dispatchMu.Lock()
	defer f.dispatchMu.Unlock()
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil || task.Status != fleet.StatusHeld {
		return task, err
	}
	updated, err := f.Store.Transition(ctx, taskID, fleet.StatusCancelled, reason)
	if err != nil {
		return task, err
	}
	if _, err := f.Store.AppendEvent(context.WithoutCancel(ctx), taskID, fleet.EventReconciled, map[string]any{
		"from": task.Status, "to": updated.Status, "reason": reason, "issue": task.Source.IssueNumber,
	}); err != nil {
		log.Printf("[fleet] record why task %s was cancelled: %v", taskID, err)
	}
	return updated, nil
}

// recordReleasedCriteria writes the acceptance items a task was released
// with to the acceptance log, unless it has some. The release and its event
// are one transaction and the insert is one statement, so they are recorded
// once however often this runs, and not lost if alice stops in between.
func (f *FleetService) recordReleasedCriteria(ctx context.Context, taskID string) error {
	if f.Accept == nil {
		return nil
	}
	ev, ok, err := f.Store.LastEvent(ctx, taskID, fleetEventCriteriaSeeded)
	if err != nil || !ok {
		return err
	}
	return f.Accept.seed(context.WithoutCancel(ctx), taskID, ev.Payload, ev.CreatedAt)
}

// busyTask returns an unfinished task handling the issue, other than except.
func (f *FleetService) busyTask(ctx context.Context, projectID string, issue int, except string) (fleet.Task, bool, error) {
	busy, err := f.Store.ListTasks(ctx, fleet.TaskFilter{ProjectID: projectID, Statuses: []fleet.Status{
		fleet.StatusHeld, fleet.StatusQueued, fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady, fleet.StatusNeedsDecision,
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

// Digest is the fleet's digest, with waiting tasks counted as queued, which
// is what clients are told they are.
func (f *FleetService) Digest(ctx context.Context) (fleet.Digest, error) {
	d, err := f.Commander.Digest(ctx)
	if err != nil {
		return d, err
	}
	d.Totals.Queued += d.Totals.Held
	for i := range d.Projects {
		d.Projects[i].Counts.Queued += d.Projects[i].Counts.Held
	}
	return d, nil
}

// ── background ───────────────────────────────────────────────────────────────

// recheckAllWaiting checks every waiting task once. Tasks of one project
// share what is read.
func (f *FleetService) recheckAllWaiting(ctx context.Context) {
	tasks, err := f.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleet.StatusHeld}, Order: fleet.QueueOrder})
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

// endsDependency reports whether an event may have finished a dependency, or
// changed what the owner has to do about it.
func endsDependency(ev fleet.Event) bool {
	if ev.Type == fleetEventIssueSyncResult {
		var rec issueSyncRecord
		return json.Unmarshal(ev.Payload, &rec) == nil && landedStage(rec.Stage)
	}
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
	events, err := f.Bus.Subscribe(ctx, fleet.EventFilter{Types: []string{fleet.EventStatus, fleetEventIssueClosed, fleetEventPRLanded, fleetEventIssueSyncResult}})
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
