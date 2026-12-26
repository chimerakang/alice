package app

import (
	"context"
	"net/http"
	"testing"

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
