package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

// dependencyEnv is a fleet whose GitHub is two fakes kept in step: the one
// dispatch reads an issue from and the one its dependencies are read from.
type dependencyEnv struct {
	*webFleetEnv
	host *fakeIssueHost
	deps *fakeMilestones
}

const dependencyText = "Add the page and link it from the footer, with a test that the link resolves."

func newDependencyEnv(t *testing.T) *dependencyEnv {
	t.Helper()
	e := &dependencyEnv{webFleetEnv: newWebFleetEnv(t), host: newFakeIssueHost(), deps: &fakeMilestones{issues: map[int]milestoneIssue{}}}
	e.use(e.svc)
	return e
}

func (e *dependencyEnv) use(svc *FleetService) {
	svc.IssueSync.Host = e.host
	svc.Milestones.Host = e.deps
	svc.Commander.Issues.Host = shipAcceptanceIssueHost{e.host}
	svc.Commander.Issues.NoChecklistSync = true
}

// issue writes an issue; state is "open", "completed" or "not_planned".
func (e *dependencyEnv) issue(n int, state, body string) {
	e.t.Helper()
	full := dependencyText + "\n\n" + body
	gh := milestoneIssue{Number: n, Title: fmt.Sprintf("issue %d", n), Body: full, State: "open", URL: fmt.Sprintf("https://github.com/acme/app/issues/%d", n)}
	plain := &ghissue.IssueContext{Number: n, State: "OPEN", Title: gh.Title, Body: full, Checklist: []ghissue.ChecklistItem{
		{ID: "item-1", Text: fmt.Sprintf("done %d", n), Section: "驗收條件"},
	}}
	if state != "open" {
		gh.State, gh.StateReason, plain.State = "closed", state, "CLOSED"
	}
	e.host.mu.Lock()
	e.host.issues[n] = plain
	e.host.mu.Unlock()
	e.deps.mu.Lock()
	e.deps.issues[n] = gh
	e.deps.mu.Unlock()
}

func (e *dependencyEnv) fail(err error) {
	e.deps.mu.Lock()
	e.deps.err = err
	e.deps.mu.Unlock()
}

// ship dispatches over the API, as the dashboard does.
func (e *dependencyEnv) ship(n int) map[string]any {
	e.t.Helper()
	code, got := e.call(http.MethodPost, "/api/fleet/tasks", fmt.Sprintf(`{"project_id":%q,"issue":%d,"shape":"ship"}`, e.project.ID, n), true)
	if code != http.StatusOK {
		e.t.Fatalf("ship #%d: %d %v", n, code, got)
	}
	return got
}

func (e *dependencyEnv) status(id string) fleet.Status {
	e.t.Helper()
	task, err := e.svc.Store.GetTask(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return task.Status
}

func (e *dependencyEnv) tasksFor(issue int) []fleet.Task {
	e.t.Helper()
	all, err := e.svc.Store.ListTasks(context.Background(), fleet.TaskFilter{})
	if err != nil {
		e.t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(t fleet.Task) bool { return t.Source.IssueNumber != issue })
}

// released counts how often the task became queued.
func (e *dependencyEnv) released(id string) int {
	e.t.Helper()
	events, err := e.svc.Store.ListEvents(context.Background(), id, 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		var change fleet.StatusChange
		if ev.Type == fleet.EventStatus && json.Unmarshal(ev.Payload, &change) == nil && change.From == fleet.StatusHeld && change.To == fleet.StatusQueued {
			n++
		}
	}
	return n
}

// criteria counts how often the task's acceptance items were recorded.
func (e *dependencyEnv) criteria(id string) int {
	e.t.Helper()
	entries, err := e.svc.Accept.list(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(slices.DeleteFunc(entries, func(en acceptLogEntry) bool { return en.Kind != acceptKindCriteria }))
}

// replyWait reads a reply's dependency_wait as its state and "issue:state" list.
func replyWait(t *testing.T, task map[string]any) (string, []string) {
	t.Helper()
	w, ok := task["dependency_wait"].(map[string]any)
	if !ok {
		return "", nil
	}
	var blockers []string
	for _, b := range list(t, w, "blockers") {
		blockers = append(blockers, fmt.Sprintf("%v:%v", b["issue"], b["state"]))
	}
	return w["state"].(string), blockers
}

func wantWait(t *testing.T, task map[string]any, state string, blockers ...string) {
	t.Helper()
	gotState, got := replyWait(t, task)
	if task["status"] != "queued" || gotState != state || !slices.Equal(got, blockers) {
		t.Fatalf("status %v, wait %q %v; want queued, %q %v", task["status"], gotState, got, state, blockers)
	}
}

func TestFleetDispatchKeepsTaskForOpenDependencies(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(9, "open", "")
	e.issue(10, "open", "")
	e.issue(11, "completed", "")
	e.issue(12, "open", "Depends on: #10, #11\n相依：#9")
	e.issue(13, "open", "Depends on #11\n\nSee also #10 for background.")

	got := e.ship(12)
	id, _ := got["id"].(string)
	if id == "" {
		t.Fatalf("no task ID: %v", got)
	}
	wantWait(t, got, dependencyOpen, "10:open", "9:open")
	if url := list(t, got["dependency_wait"].(map[string]any), "blockers")[0]["url"]; url != "https://github.com/acme/app/issues/10" {
		t.Errorf("blocker url = %v", url)
	}
	if a := fmt.Sprint(got["actions"]); a != "[recheck cancel]" {
		t.Errorf("actions = %s", a)
	}

	// Asking again, one after another or at once, is the same task.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := e.svc.DispatchIssue(ctx, fleet.Actor{ID: "42", Via: "test"}, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 12})
			if err != nil || task.ID != id {
				t.Errorf("repeat = %s, %v; want %s", task.ID, err, id)
			}
		}()
	}
	wg.Wait()
	if tasks := e.tasksFor(12); len(tasks) != 1 {
		t.Fatalf("#12 has %d tasks", len(tasks))
	}

	// The scheduler never sees it, and it holds nothing else back.
	other := e.ship(13)
	if state, _ := replyWait(t, other); state != "" || other["dependency_wait"] != nil {
		t.Fatalf("#13 depends only on finished work: %v", other["dependency_wait"])
	}
	started, err := e.svc.Scheduler.Tick(ctx)
	if err != nil || !slices.Equal(started, []string{other["id"].(string)}) {
		t.Fatalf("started %v, %v; want only #13", started, err)
	}
	e.svc.Scheduler.Wait()

	// List, detail, counts and events tell the two kinds of queued apart.
	queued := list(t, e.get("/api/fleet/tasks?status=queued"), "tasks")
	if len(queued) != 1 || queued[0]["id"] != id {
		t.Fatalf("queued = %v", queued)
	}
	wantWait(t, queued[0], dependencyOpen, "10:open", "9:open")
	wantWait(t, e.get("/api/fleet/tasks/"+id), dependencyOpen, "10:open", "9:open")
	if n := e.get("/api/fleet/digest")["totals"].(map[string]any)["queued"]; n != float64(1) {
		t.Errorf("queued count = %v", n)
	}
	events := list(t, e.get("/api/fleet/tasks/"+id+"/events?types=lifecycle"), "events")
	if len(events) != 2 || !strings.Contains(fmt.Sprint(events[0]["payload_json"]), string(fleet.StatusHeld)) || events[1]["type"] != fleet.EventHold {
		t.Errorf("events = %v", events)
	}
	if d := e.get("/api/fleet/tasks/" + id + "/delivery"); d["status"] != "queued" {
		t.Errorf("delivery status = %v", d["status"])
	}
	// A second kind of task for the same issue is refused as for any other.
	if _, err := e.svc.DispatchIssue(ctx, fleet.Actor{ID: "42"}, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 12, Shape: fleet.ShapeScout}); !errors.Is(err, fleet.ErrIssueBusy) {
		t.Errorf("scout beside a waiting task: %v", err)
	}
}

func TestFleetScoutDoesNotWait(t *testing.T) {
	e := newDependencyEnv(t)
	e.issue(10, "open", "")
	e.issue(12, "open", "Depends on #10")
	task, err := e.svc.DispatchIssue(context.Background(), fleet.Actor{ID: "42"}, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 12, Shape: fleet.ShapeScout})
	if err != nil || task.Shape != fleet.ShapeScout || task.Status != fleet.StatusQueued {
		t.Fatalf("scout = %+v, %v", task, err)
	}
}

func TestFleetWaitingTaskIsReleasedOnce(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(9, "open", "")
	e.issue(10, "open", "")
	e.issue(12, "open", "Depends on #9, #10")
	id := e.ship(12)["id"].(string)

	e.issue(9, "completed", "")
	e.svc.recheckAllWaiting(ctx)
	wantWait(t, e.get("/api/fleet/tasks/"+id), dependencyOpen, "10:open")

	// The issue is edited while it waits; the task starts from what it says now.
	e.issue(10, "completed", "")
	e.issue(12, "open", "Depends on #9, #10\n\nAlso cover the empty state.")
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(3)
		go func() { defer wg.Done(); e.svc.recheckAllWaiting(ctx) }()
		go func() { defer wg.Done(); _, _ = e.svc.recheckWaiting(ctx, id, nil) }()
		go func() {
			defer wg.Done()
			_, _ = e.svc.DispatchIssueWith(ctx, fleet.Actor{ID: "42"}, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 12}, fleetDispatchOptions{NoWait: true})
		}()
	}
	wg.Wait()
	if e.status(id) != fleet.StatusQueued || e.released(id) != 1 || len(e.tasksFor(12)) != 1 {
		t.Fatalf("status %s, released %d times, %d tasks", e.status(id), e.released(id), len(e.tasksFor(12)))
	}
	task := e.get("/api/fleet/tasks/" + id)
	if task["dependency_wait"] != nil || !strings.Contains(task["goal"].(string), "Also cover the empty state.") {
		t.Errorf("released task = %v", task)
	}
	st, err := e.svc.Acceptance(ctx, id)
	if err != nil || !st.Structured || len(st.Items) != 1 {
		t.Errorf("acceptance = %+v, %v", st, err)
	}
	if n := e.criteria(id); n != 1 {
		t.Errorf("criteria recorded %d times", n)
	}
}

func TestFleetWaitingTaskCancelIsFinal(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(10, "open", "")
	e.issue(12, "open", "Depends on #10")
	id := e.ship(12)["id"].(string)
	code, got := e.call(http.MethodPost, "/api/fleet/tasks/"+id+"/cancel", `{"reason":"not now"}`, true)
	if code != http.StatusOK || got["status"] != "cancelled" || got["status_reason"] != "not now" || got["finished_at"] == nil || got["dependency_wait"] != nil {
		t.Fatalf("cancel: %d %v", code, got)
	}
	audit := list(t, e.get("/api/fleet/audit?task="+id), "entries")
	if len(audit) != 2 || audit[0]["command"] != fleet.CmdCancel || audit[0]["ok"] != true || audit[1]["command"] != fleet.CmdHold || audit[1]["actor"] != audit[0]["actor"] {
		t.Errorf("audit = %v", audit)
	}
	e.issue(10, "completed", "")
	e.svc.recheckAllWaiting(ctx)
	if _, err := e.svc.recheckWaiting(ctx, id, nil); err != nil {
		t.Fatal(err)
	}
	if e.status(id) != fleet.StatusCancelled || e.released(id) != 0 {
		t.Fatalf("a cancelled task came back: %s", e.status(id))
	}
	if code, _ := e.call(http.MethodPost, "/api/fleet/tasks/"+id+"/recheck", "", true); code != http.StatusConflict {
		t.Errorf("recheck of a cancelled task: %d", code)
	}
}

func TestFleetWaitingStates(t *testing.T) {
	e := newDependencyEnv(t)
	recheck := func(id string) map[string]any {
		t.Helper()
		code, got := e.call(http.MethodPost, "/api/fleet/tasks/"+id+"/recheck", "", true)
		if code != http.StatusOK {
			t.Fatalf("recheck: %d %v", code, got)
		}
		return got
	}

	e.issue(20, "open", "Depends on #20")
	wantWait(t, e.ship(20), dependencySelf, "20:self")

	e.issue(21, "open", "Depends on #22")
	e.issue(22, "open", "Depends on #23")
	e.issue(23, "open", "Depends on #21")
	cycle := e.ship(21)
	wantWait(t, cycle, dependencyCycle, "22:cycle")
	// Fixing the issue text clears it.
	e.issue(23, "open", "")
	wantWait(t, recheck(cycle["id"].(string)), dependencyOpen, "22:open")

	e.issue(31, "not_planned", "")
	e.issue(32, "open", "")
	e.issue(30, "open", "Depends on #31, #32")
	dropped := e.ship(30)
	wantWait(t, dropped, dependencyNotCompleted, "31:not_completed", "32:open")
	e.issue(32, "completed", "")
	wantWait(t, recheck(dropped["id"].(string)), dependencyNotCompleted, "31:not_completed")
	e.issue(30, "open", "")
	if got := recheck(dropped["id"].(string)); got["dependency_wait"] != nil || got["status"] != "queued" {
		t.Errorf("after the line was removed: %v", got)
	}

	// An issue that cannot be read is not taken for done, whenever that happens.
	e.issue(41, "completed", "")
	e.issue(40, "open", "Depends on #41")
	e.fail(errors.New("HTTP 502"))
	unread := e.ship(40)
	wantWait(t, unread, dependencyUnknown, "41:unknown")
	id := unread["id"].(string)
	before := len(list(t, e.get("/api/fleet/tasks/"+id+"/events"), "events"))
	wantWait(t, recheck(id), dependencyUnknown, "41:unknown")
	if after := len(list(t, e.get("/api/fleet/tasks/"+id+"/events"), "events")); after != before {
		t.Errorf("an unchanged answer added events: %d -> %d", before, after)
	}
	e.fail(nil)
	if got := recheck(id); got["dependency_wait"] != nil {
		t.Errorf("once GitHub answers: %v", got["dependency_wait"])
	}

	// The waiting issue itself unreadable: what was known is kept.
	e.issue(51, "open", "")
	e.issue(50, "open", "Depends on #51")
	id = e.ship(50)["id"].(string)
	e.host.mu.Lock()
	kept := e.host.issues[50]
	delete(e.host.issues, 50)
	e.host.mu.Unlock()
	wantWait(t, recheck(id), dependencyUnknown, "51:open")
	// Closed before it started: there is nothing left to do.
	kept.State = "CLOSED"
	e.host.mu.Lock()
	e.host.issues[50] = kept
	e.host.mu.Unlock()
	if got := recheck(id); got["status"] != "cancelled" || got["ended_outside"] != fleetEndedIssueClosed {
		t.Errorf("closed issue: %v / %v", got["status"], got["ended_outside"])
	}
}

// The markers are the batch's: configured ones replace the defaults.
func TestFleetWaitingUsesConfiguredMarkers(t *testing.T) {
	e := newDependencyEnv(t)
	e.svc.Config.Milestone.DependencyMarkers = []string{"Needs"}
	e.issue(10, "open", "")
	e.issue(11, "open", "")
	e.issue(12, "open", "Depends on #10\nNeeds #11")
	wantWait(t, e.ship(12), dependencyOpen, "11:open")
}

// An earlier task for the issue, retried while the new one waited, goes first.
func TestFleetWaitingTaskYieldsToAnotherTaskOfTheIssue(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(10, "completed", "")
	e.issue(12, "open", "Depends on #10")
	first := e.ship(12)["id"].(string)
	e.walk(first, "broke", fleet.StatusRunning, fleet.StatusFailed)
	e.issue(10, "open", "")
	second := e.ship(12)["id"].(string)
	e.walk(first, "retry", fleet.StatusQueued)
	e.issue(10, "completed", "")
	e.svc.recheckAllWaiting(ctx)
	wantWait(t, e.get("/api/fleet/tasks/"+second), dependencyIssueBusy, "12:issue_busy")
	e.walk(first, "stop", fleet.StatusCancelled)
	e.svc.recheckAllWaiting(ctx)
	if e.status(second) != fleet.StatusQueued {
		t.Errorf("second = %s", e.status(second))
	}
}

// alice-core counts every task that has not ended, whatever its status, so it
// can refuse a release alice saw no reason against. The task stays held and
// says why.
func TestFleetWaitingTaskStaysHeldWhenReleaseIsRefused(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(10, "completed", "")
	e.issue(12, "open", "Depends on #10")
	first := e.ship(12)["id"].(string)
	e.walk(first, "broke", fleet.StatusRunning, fleet.StatusFailed)
	e.issue(10, "open", "")
	second := e.ship(12)["id"].(string)
	set := func(status string) {
		t.Helper()
		if _, err := e.storage.db.Exec(`UPDATE fleet_tasks SET status = ? WHERE id = ?`, status, first); err != nil {
			t.Fatal(err)
		}
	}
	set("from_a_later_version")
	e.issue(10, "completed", "")
	e.svc.recheckAllWaiting(ctx)
	wantWait(t, e.get("/api/fleet/tasks/"+second), dependencyIssueBusy, "12:issue_busy")
	if e.released(second) != 0 || e.criteria(second) != 0 {
		t.Errorf("released %d times, criteria %d", e.released(second), e.criteria(second))
	}
	set("failed")
	e.svc.recheckAllWaiting(ctx)
	if e.status(second) != fleet.StatusQueued || e.criteria(second) != 1 {
		t.Errorf("second = %s, criteria %d", e.status(second), e.criteria(second))
	}
}

// Hold answers with whatever unfinished task the issue has. One that is
// queued already is not a waiting task, so the dispatch is refused as busy.
func TestFleetHoldDoesNotPassOffAnotherTask(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(12, "open", "")
	queued := e.ship(12)["id"].(string)
	_, err := e.svc.waitOnDependencies(ctx, fleetActor(42), e.project, fleet.HoldRequest{AllowUnverified: true, Task: fleet.NewTask{
		ProjectID: e.project.ID, Shape: fleet.ShapeShip, Goal: "x", Source: fleet.Source{Kind: fleet.SourceIssue, IssueNumber: 12},
	}}, []issueDependency{{Issue: 10, State: dependencyOpen}})
	if !errors.Is(err, fleet.ErrIssueBusy) || !strings.Contains(err.Error(), queued) {
		t.Fatalf("err = %v, want busy with %s", err, queued)
	}
	if len(e.tasksFor(12)) != 1 {
		t.Errorf("#12 has %d tasks", len(e.tasksFor(12)))
	}
}

// alice may stop between the release and the acceptance log. The items are
// in the task's history, and are taken from there once.
func TestFleetReleasedCriteriaSurviveACrash(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(10, "open", "")
	e.issue(12, "open", "Depends on #10")
	id := e.ship(12)["id"].(string)
	if _, err := e.svc.Store.ReleaseTask(ctx, id, fleet.Release{Events: []fleet.NewEvent{{Type: fleetEventCriteriaSeeded,
		Payload: acceptCriteriaEntry{Version: 1, Source: "dispatch", Items: []acceptCriterion{{ID: "item-1", Text: "done 12"}}}}}}); err != nil {
		t.Fatal(err)
	}
	if e.criteria(id) != 0 {
		t.Fatal("recorded already")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if st, err := e.svc.Acceptance(ctx, id); err != nil || len(st.Items) != 1 || st.Items[0].ID != "item-1" {
				t.Errorf("acceptance = %+v, %v", st, err)
			}
		}()
	}
	wg.Wait()
	if n := e.criteria(id); n != 1 {
		t.Errorf("criteria recorded %d times", n)
	}
}

// A database written by the first version of #312, on alice-core v0.4.6: the
// tables lack the hold columns, and the waiting tasks have a status
// alice-core does not know.
func TestFleetAdoptsTasksWaitingInTheOldForm(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	db := e.storage.db
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.Exec(stmt, args...); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, col := range []string{"hold_key", "hold_data", "hold_checked_at"} {
		exec(`ALTER TABLE fleet_tasks DROP COLUMN ` + col)
	}
	exec(`CREATE TABLE fleet_dependency_waits (task_id TEXT PRIMARY KEY, state TEXT NOT NULL, blockers TEXT NOT NULL DEFAULT '[]',
		detail TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, checked_at INTEGER NOT NULL)`)
	exec(`CREATE UNIQUE INDEX idx_fleet_tasks_waiting_issue ON fleet_tasks (project_id, issue_number) WHERE status = 'waiting_dependency'`)
	created := time.Now().Add(-time.Hour).UnixMilli()
	old := func(id string, issue int, status, record string) {
		t.Helper()
		exec(`INSERT INTO fleet_tasks (id, project_id, shape, goal, source_kind, issue_number, trust_mode, model, priority,
			status, status_reason, created_at, updated_at, budget) VALUES (?,?,'ship','old goal','issue',?,'local-only','opus',3,?,'waiting on #10: open',?,?,'{"cost_usd":5}')`,
			id, e.project.ID, issue, status, created, created)
		exec(`INSERT INTO fleet_task_events (task_id, type, payload, created_at) VALUES (?,'status','{"to":"waiting_dependency","reason":"waiting on #10: open"}',?)`, id, created)
		if record != "" {
			exec(`INSERT INTO fleet_task_events (task_id, type, payload, created_at) VALUES (?,'dependency.waiting',?,?)`, id, `{"state":"open","blockers":`+record+`}`, created)
			exec(`INSERT INTO fleet_dependency_waits VALUES (?,'open',?,'',?,?)`, id, record, created, created)
		}
	}
	record := `[{"issue":10,"state":"open","url":"https://github.com/acme/app/issues/10"}]`
	old("old-open", 12, "waiting_dependency", record)
	old("old-norecord", 13, "waiting_dependency", "")
	old("old-cancelled", 14, "cancelled", record)
	e.issue(10, "open", "")
	for _, n := range []int{12, 13, 14} {
		e.issue(n, "open", "Depends on #10")
	}

	start := func() *FleetService {
		t.Helper()
		svc, err := NewFleetService(e.svc.Config, db, filepath.Join(t.TempDir(), "alice.db"), "sonnet")
		if err != nil {
			t.Fatal(err)
		}
		e.use(svc)
		e.svc, e.bot.fleet = svc, svc
		return svc
	}
	events := func(id string) []map[string]any {
		t.Helper()
		return list(t, e.get("/api/fleet/tasks/"+id+"/events?types=lifecycle"), "events")
	}
	svc := start()
	if e.status("old-open") != fleet.StatusHeld || e.status("old-norecord") != fleet.StatusHeld || e.status("old-cancelled") != fleet.StatusCancelled {
		t.Fatalf("after the move: %s, %s, %s", e.status("old-open"), e.status("old-norecord"), e.status("old-cancelled"))
	}
	got := e.get("/api/fleet/tasks/old-open")
	wantWait(t, got, dependencyOpen, "10:open")
	wantWait(t, e.get("/api/fleet/tasks/old-norecord"), dependencyUnknown)
	task, err := svc.Store.GetTask(ctx, "old-open")
	if err != nil || task.Goal != "old goal" || task.Model != "opus" || task.Priority != 3 || task.Budget.CostUSD != 5 || task.CreatedAt.UnixMilli() != created {
		t.Errorf("the task changed: %+v, %v", task, err)
	}
	history := events("old-open")
	if len(history) != 4 || history[1]["type"] != "dependency.waiting" || history[2]["type"] != fleet.EventStatus || history[3]["type"] != fleet.EventHold {
		t.Errorf("history = %v", history)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'idx_fleet_tasks_waiting_issue'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("old index: %d, %v", n, err)
	}

	// Starting again changes nothing.
	start()
	if again := events("old-open"); len(again) != len(history) {
		t.Errorf("a second start added history: %v", again)
	}

	// Adopted tasks are waiting tasks like any other.
	if id := e.ship(12)["id"]; id != "old-open" {
		t.Errorf("asking again gave %v", id)
	}
	if code, _ := e.call(http.MethodPost, "/api/fleet/tasks/old-norecord/cancel", `{}`, true); code != http.StatusOK {
		t.Errorf("cancel: %d", code)
	}
	e.issue(10, "completed", "")
	e.svc.recheckAllWaiting(ctx)
	if e.status("old-open") != fleet.StatusQueued || e.released("old-open") != 1 || e.criteria("old-open") != 1 || e.status("old-norecord") != fleet.StatusCancelled {
		t.Errorf("released: %s, %d, criteria %d; cancelled: %s", e.status("old-open"), e.released("old-open"), e.criteria("old-open"), e.status("old-norecord"))
	}
}

// A batch that has the issue in scope leaves a waiting task alone.
func TestFleetMilestoneLeavesWaitingTaskAlone(t *testing.T) {
	ctx := context.Background()
	e := newMilestoneEnv(t, 5)
	e.auto()
	e.issue(70, "a")
	e.issue(71, "b\n\nDepends on #70")
	task, err := e.svc.DispatchIssue(ctx, fleetActor(1), fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 71})
	if err != nil || task.Status != fleet.StatusHeld {
		t.Fatalf("dispatch = %+v, %v", task, err)
	}
	e.ship(70)
	wantItem(t, e.items(), 71, itemWaiting, reasonDependency)
	e.issue(70, "a", closedAs("completed"))
	e.move(e.items()[70].TaskID, fleet.StatusCancelled)
	e.reconcile()
	e.svc.recheckAllWaiting(ctx)
	wantItem(t, e.reconcile(), 71, itemActive, "")
	if got := e.dispatched(); !slices.Equal(got, []int{70, 71}) {
		t.Fatalf("dispatched %v, want each issue once", got)
	}
}

// The whole path with real checkouts: a task is asked for first and waits;
// the service restarts; the dependency's work lands; the task then starts by
// itself from a base that has it.
func TestFleetWaitingTaskStartsFromLandedDependencyAfterRestart(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	for _, kv := range [][2]string{{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.test"}, {"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.test"}} {
		t.Setenv(kv[0], kv[1])
	}
	if code, got := e.call(http.MethodPut, "/api/fleet/projects/"+e.project.ID, `{"trust_mode":"local-only","max_concurrent":1,"verify_commands":["true"]}`, true); code != http.StatusOK {
		t.Fatalf("update project: %d %v", code, got)
	}
	agent := filepath.Join(t.TempDir(), "agent")
	script := `#!/bin/sh
set -eu
date >> work.txt
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"Done.\n\nBT3acceptance-report\n{\"items\":[{\"id\":\"item-1\",\"status\":\"evidence_submitted\",\"evidence\":[{\"type\":\"test\",\"ref\":\"true\"}]}]}\nBT3"}]}}'
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"s"}'
`
	if err := os.WriteFile(agent, []byte(strings.ReplaceAll(script, "BT3", "```")), 0o700); err != nil {
		t.Fatal(err)
	}
	e.svc.Runner.Binary = agent
	e.issue(309, "open", "")
	e.issue(310, "open", "相依：#309")

	waiting := e.ship(310)["id"].(string)
	first := e.ship(309)["id"].(string)
	if _, err := e.svc.Scheduler.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.svc.Scheduler.Wait()
	if e.status(first) != fleet.StatusReviewReady || e.status(waiting) != fleet.StatusHeld {
		t.Fatalf("first %s, waiting %s", e.status(first), e.status(waiting))
	}
	// Closed, but the work is still in review: a start now would miss it.
	e.issue(309, "completed", "")
	e.svc.recheckAllWaiting(ctx)
	wantWait(t, e.get("/api/fleet/tasks/"+waiting), dependencyNotLanded, "309:not_landed")

	// A new service on the same database takes the wait up again.
	cfg := e.svc.Config
	cfg.ReconcileIntervalMinutes, cfg.GHTokenRefreshMinutes = -1, -1
	again, err := NewFleetService(cfg, e.storage.db, filepath.Join(t.TempDir(), "alice.db"), "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	e.use(again)
	again.Runner.Binary = agent
	e.svc, e.bot.fleet = again, again
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := again.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer again.Stop()
	if _, err := again.Decide(ctx, fleet.Actor{ID: "42"}, first, "item-1", acceptDecisionApproved, "ok"); err != nil {
		t.Fatalf("approve item: %v", err)
	}
	if code, got := e.call(http.MethodPost, "/api/fleet/tasks/"+first+"/approve", "{}", true); code != http.StatusOK {
		t.Fatalf("approve: %d %v", code, got)
	}

	// Nobody asks for it: the status event of the landed task does.
	deadline := time.Now().Add(30 * time.Second)
	for e.status(waiting) != fleet.StatusReviewReady {
		if time.Now().After(deadline) {
			t.Fatalf("waiting task is %s: %v", e.status(waiting), e.get("/api/fleet/tasks/" + waiting)["dependency_wait"])
		}
		time.Sleep(50 * time.Millisecond)
	}
	if e.released(waiting) != 1 {
		t.Errorf("released %d times", e.released(waiting))
	}
	task, _ := e.svc.Store.GetTask(ctx, waiting)
	one, _ := e.svc.Store.GetTask(ctx, first)
	if out, err := exec.Command("git", "-C", task.WorktreePath, "merge-base", "--is-ancestor", one.Branch, "HEAD").CombinedOutput(); err != nil {
		t.Errorf("the task's base lacks the dependency's work: %v %s", err, out)
	}
}

// Work merged on GitHub counts once the target branch, freshly fetched, has it.
func TestFleetWaitingTaskNeedsMergedWorkInTarget(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	// The clone below commits; a CI runner has no git identity of its own.
	for _, kv := range [][2]string{{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.test"}, {"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.test"}} {
		t.Setenv(kv[0], kv[1])
	}
	repo := e.project.RepoPath
	remote := filepath.Join(t.TempDir(), "remote.git")
	run := newGitRunner(t, repo)
	run("init", "-q", "--bare", remote)
	run("remote", "add", "origin", remote)
	run("push", "-q", "origin", "main")
	if _, err := e.svc.Commander.UpdateProject(ctx, fleetActor(42), e.project.ID, "remote", func(p *fleet.Project) error {
		p.Remote, p.TrustMode = "origin", fleet.TrustDirectPR
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.issue(10, "open", "")
	first := e.ship(10)["id"].(string)
	e.walk(first, "pr", fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusDone)
	if err := e.svc.Store.SetPullRequest(ctx, first, "https://github.com/acme/app/pull/5", 5); err != nil {
		t.Fatal(err)
	}
	e.issue(10, "completed", "")
	e.issue(12, "open", "Depends on #10")
	e.host.prs[5] = FleetPullRequest{State: "OPEN", BaseBranch: "main"}
	id := e.ship(12)["id"].(string)
	check := func(state string) {
		t.Helper()
		e.svc.recheckAllWaiting(ctx)
		wantWait(t, e.get("/api/fleet/tasks/"+id), state, "10:"+state)
	}
	check(dependencyNotLanded)

	// Merged into the remote by someone else; the local repository has not
	// heard of it.
	clone := filepath.Join(t.TempDir(), "clone")
	run("clone", "-q", "-b", "main", remote, clone)
	there := newGitRunner(t, clone)
	there("commit", "-q", "--allow-empty", "-m", "merge #5")
	sha := fleetCommit(ctx, clone, "HEAD")
	e.host.prs[5] = FleetPullRequest{State: "MERGED", BaseBranch: "main", MergeCommit: sha}
	check(dependencyNotLanded)
	// A remote that cannot be read proves nothing.
	run("remote", "set-url", "origin", remote+"-gone")
	check(dependencyUnknown)
	run("remote", "set-url", "origin", remote)
	there("push", "-q", "origin", "main")
	e.svc.recheckAllWaiting(ctx)
	if e.status(id) != fleet.StatusQueued {
		t.Fatalf("status = %s: %v", e.status(id), e.get("/api/fleet/tasks/" + id)["dependency_wait"])
	}
	if sha != fleetStartCommit(ctx, mustProject(t, e.svc, e.project.ID)) {
		t.Error("the next task would not start from the merged work")
	}
}

func mustProject(t *testing.T, svc *FleetService, id string) fleet.Project {
	t.Helper()
	p, err := svc.Store.GetProject(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFleetCardOfWaitingTask(t *testing.T) {
	e := newDependencyEnv(t)
	e.issue(10, "open", "")
	e.issue(12, "open", "Depends on #10")
	task, err := e.svc.Store.GetTask(context.Background(), e.ship(12)["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	text, buttons := e.cards.render(context.Background(), 7, task, fleetCard{}, "", "")
	if !strings.Contains(text, "fleet_status_held") || !strings.Contains(text, "fleet_card_wait_open") {
		t.Errorf("card = %q", text)
	}
	if len(buttons) == 0 || buttons[0][0].Data != fleetCallbackData(fleetActCancel, task.ID) {
		t.Errorf("buttons = %v", buttons)
	}
}

func TestFleetIssueURLFromRemote(t *testing.T) {
	repo := newFleetTestRepo(t)
	run := newGitRunner(t, repo)
	run("remote", "add", "origin", "x")
	for remote, want := range map[string]string{
		"git@github.com:acme/app.git":             "https://github.com/acme/app/issues/3",
		"git@github.com-work:acme/app.git":        "https://github.com/acme/app/issues/3",
		"https://github.com/acme/app":             "https://github.com/acme/app/issues/3",
		"https://user:tok@github.com/acme/my.app": "https://github.com/acme/my.app/issues/3",
		"git@gitlab.com:acme/app.git":             "",
		"/srv/git/app.git":                        "",
	} {
		run("remote", "set-url", "origin", remote)
		if got := fleetIssueURL(context.Background(), fleet.Project{RepoPath: repo, Remote: "origin"}, 3); got != want {
			t.Errorf("%s: %q, want %q", remote, got, want)
		}
	}
}
