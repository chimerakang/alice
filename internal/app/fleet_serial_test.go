package app

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// The dashboard turns a project's serial setting on and off, and a task held
// by it says which task it waits on.
func TestFleetSerialProjectOverTheAPI(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	path := "/api/fleet/projects/" + e.project.ID

	project := func() map[string]any {
		t.Helper()
		for _, p := range list(t, e.get("/api/fleet/projects"), "projects") {
			if p["id"] == e.project.ID {
				return p
			}
		}
		t.Fatal("project is not listed")
		return nil
	}
	if on, _ := project()["serial"].(bool); on {
		t.Fatal("a project is serial only when asked")
	}
	body := `{"trust_mode":"` + string(e.project.TrustMode) + `","max_concurrent":1,"verify_commands":["true"],"serial":true}`
	if status, out := e.call(http.MethodPut, path, body, true); status != http.StatusOK || out["serial"] != true {
		t.Fatalf("turning serial on: status %d, reply %v", status, out)
	}
	if on, _ := project()["serial"].(bool); !on {
		t.Fatal("the setting was not stored")
	}

	first, err := e.svc.Store.CreateTask(ctx, fleet.NewTask{ProjectID: e.project.ID, Goal: "first",
		Source: fleet.Source{Kind: fleet.SourceIssue, IssueNumber: 70}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.svc.Store.CreateTask(ctx, fleet.NewTask{ProjectID: e.project.ID, Goal: "second"})
	if err != nil {
		t.Fatal(err)
	}
	scout, err := e.svc.Store.CreateTask(ctx, fleet.NewTask{ProjectID: e.project.ID, Goal: "look", Shape: fleet.ShapeScout})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range []fleet.Status{fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady} {
		if _, err := e.svc.Store.Transition(ctx, first.ID, st, "test"); err != nil {
			t.Fatal(err)
		}
	}

	waiting := func() map[string][2]any {
		t.Helper()
		got := map[string][2]any{}
		for _, task := range list(t, e.get("/api/fleet/tasks?limit=50"), "tasks") {
			got[task["id"].(string)] = [2]any{task["waiting_on_task"], task["waiting_on_issue"]}
		}
		return got
	}
	got := waiting()
	if w := got[second.ID]; w[0] != first.ID || w[1] != float64(70) {
		t.Fatalf("the queued ship task waits on %v, want the task for #70", w)
	}
	if w := got[scout.ID]; w[0] != "" {
		t.Errorf("a scout is not held: %v", w)
	}
	if w := got[first.ID]; w[0] != "" {
		t.Errorf("the task in review is not held: %v", w)
	}
	if one := e.get("/api/fleet/tasks/" + second.ID); one["waiting_on_task"] != first.ID {
		t.Errorf("the task's own page does not say what it waits on: %v", one["waiting_on_task"])
	}

	// Sending the form without the box ticked turns it off again.
	body = `{"trust_mode":"` + string(e.project.TrustMode) + `","max_concurrent":1,"verify_commands":["true"]}`
	if status, out := e.call(http.MethodPut, path, body, true); status != http.StatusOK || out["serial"] == true {
		t.Fatalf("turning serial off: status %d, reply %v", status, out)
	}
	if w := waiting()[second.ID]; w[0] != "" {
		t.Errorf("nothing is held once the project is not serial: %v", w)
	}
}

func TestFleetStaleDays(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	waited := func(status fleet.Status, d time.Duration) fleet.Task {
		return fleet.Task{Status: status, UpdatedAt: now.Add(-d)}
	}
	day := 24 * time.Hour
	cases := []struct {
		name string
		cfg  FleetConfig
		task fleet.Task
		want int
	}{
		{"default limit, just under", FleetConfig{}, waited(fleet.StatusReviewReady, 7*day-time.Minute), 0},
		{"default limit, reached", FleetConfig{}, waited(fleet.StatusReviewReady, 7*day), 7},
		{"needs_decision counts too", FleetConfig{}, waited(fleet.StatusNeedsDecision, 30*day+5*time.Hour), 30},
		{"configured limit", FleetConfig{StaleAfterDays: 2}, waited(fleet.StatusReviewReady, 3*day), 3},
		{"configured limit not reached", FleetConfig{StaleAfterDays: 10}, waited(fleet.StatusReviewReady, 9*day), 0},
		{"turned off", FleetConfig{StaleAfterDays: -1}, waited(fleet.StatusNeedsDecision, 90*day), 0},
		{"a running task is not waiting on the owner", FleetConfig{}, waited(fleet.StatusRunning, 30*day), 0},
		{"a queued task is not waiting on the owner", FleetConfig{}, waited(fleet.StatusQueued, 30*day), 0},
		{"a finished task is not waiting", FleetConfig{}, waited(fleet.StatusDone, 30*day), 0},
		{"no timestamp", FleetConfig{}, fleet.Task{Status: fleet.StatusReviewReady}, 0},
	}
	for _, c := range cases {
		if got := c.cfg.staleDays(c.task, now); got != c.want {
			t.Errorf("%s: staleDays = %d, want %d", c.name, got, c.want)
		}
	}
}

// A task the Reconciler ended is told apart from one the owner ended.
func TestFleetEndedOutside(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	reconciled := func(to fleet.Status, reason string, steps ...fleet.Status) fleet.Task {
		t.Helper()
		task, err := e.svc.Store.CreateTask(ctx, fleet.NewTask{ProjectID: e.project.ID, Goal: "do it", Source: fleet.Source{Kind: fleet.SourceIssue, IssueNumber: 9}})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range steps {
			if _, err := e.svc.Store.Transition(ctx, task.ID, s, "step"); err != nil {
				t.Fatalf("-> %s: %v", s, err)
			}
		}
		if to != "" {
			if _, err := e.svc.Store.AppendEvent(ctx, task.ID, fleet.EventReconciled, map[string]any{"from": steps[len(steps)-1], "to": to, "reason": reason}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := e.svc.Store.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	finish := func(task fleet.Task, to fleet.Status, reason string) fleet.Task {
		t.Helper()
		got, err := e.svc.Store.Transition(ctx, task.ID, to, reason)
		if err != nil {
			t.Fatalf("-> %s: %v", to, err)
		}
		return got
	}
	waiting := []fleet.Status{fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady}

	closed := finish(reconciled(fleet.StatusCancelled, "issue #9 was closed outside the fleet", waiting...), fleet.StatusCancelled, "issue #9 was closed outside the fleet")
	merged := finish(reconciled(fleet.StatusDone, "pull request #7 was merged outside the fleet", waiting...), fleet.StatusDone, "pull request #7 was merged outside the fleet")
	byOwner := finish(reconciled("", "", waiting...), fleet.StatusCancelled, "discarded by 42")
	// Sent to needs_decision by the Reconciler, then discarded by the owner.
	later := finish(reconciled(fleet.StatusNeedsDecision, "pull request #7 was closed without merging", append(waiting, fleet.StatusNeedsDecision)...), fleet.StatusCancelled, "discarded by 42")
	stillWaiting := reconciled("", "", waiting...)

	for _, c := range []struct {
		name string
		task fleet.Task
		want string
	}{
		{"issue closed", closed, fleetEndedIssueClosed},
		{"pull request merged", merged, fleetEndedPRMerged},
		{"cancelled by the owner", byOwner, ""},
		{"reconciled earlier, ended by the owner", later, ""},
		{"not finished", stillWaiting, ""},
	} {
		for round := 1; round <= 2; round++ { // the second answer comes from the memo
			if got := e.svc.endedOutside(ctx, c.task); got != c.want {
				t.Errorf("%s (round %d): endedOutside = %q, want %q", c.name, round, got, c.want)
			}
		}
	}
}

func TestFleetMeterLineForUnpricedUsage(t *testing.T) {
	loc := func(key string, vars map[string]string) string { return testLocalize(0, key, vars) }
	now := time.Now()
	line := func(task fleet.Task) string { return fleetMeterLine(loc, task, now) }

	priced := line(fleet.Task{InputTokens: 1000, OutputTokens: 50, CostUSD: 0.19})
	if !strings.Contains(priced, "fleet_card_meter") || strings.Contains(priced, "unpriced") || !strings.Contains(priced, "0.19") {
		t.Errorf("priced task: %q", priced)
	}
	// Tokens with no amount: a backend that reports usage only.
	unpriced := line(fleet.Task{InputTokens: 74059, OutputTokens: 1972})
	if !strings.Contains(unpriced, "fleet_card_meter_unpriced") || !strings.Contains(unpriced, "76031") {
		t.Errorf("unpriced task: %q", unpriced)
	}
	// Nothing used yet: still a plain zero amount.
	fresh := line(fleet.Task{})
	if strings.Contains(fresh, "unpriced") || !strings.Contains(fresh, "0.00") {
		t.Errorf("fresh task: %q", fresh)
	}
	for _, lang := range []string{"zh-TW", "en"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "locales", lang+".json"))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, l := range strings.Split(string(raw), "\n") {
			if strings.Contains(l, `"fleet_card_meter_unpriced"`) {
				found = strings.Contains(l, "{elapsed}") && strings.Contains(l, "{tokens}")
			}
		}
		if !found {
			t.Errorf("%s: fleet_card_meter_unpriced is missing or lacks its variables", lang)
		}
	}
}
