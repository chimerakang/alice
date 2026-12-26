package app

import (
	"context"
	"net/http"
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
