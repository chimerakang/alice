package app

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

// A single dispatch reads the issue's dependency lines as a milestone batch
// does: a ship task does not start while an issue it depends on is open.
func TestFleetDispatchWaitsOnOpenDependencies(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	host := newFakeIssueHost()
	e.svc.IssueSync.Host = host
	e.svc.Commander.Issues.Host = shipAcceptanceIssueHost{host}
	e.svc.Commander.Issues.NoChecklistSync = true
	me := fleet.Actor{ID: "42", Via: "test"}
	text := "Add the page and link it from the footer, with a test that the link resolves."
	host.issues[10] = &ghissue.IssueContext{Number: 10, State: "OPEN", Title: "Schema", Body: text}
	host.issues[11] = &ghissue.IssueContext{Number: 11, State: "CLOSED", Title: "Old plan", Body: text}
	host.issues[12] = &ghissue.IssueContext{Number: 12, State: "OPEN", Title: "API", Body: text + "\n\nDepends on: #10, #11"}
	host.issues[13] = &ghissue.IssueContext{Number: 13, State: "OPEN", Title: "UI", Body: text + "\n\n相依：#11\n\nSee also #10 for background."}
	host.issues[14] = &ghissue.IssueContext{Number: 14, State: "OPEN", Title: "Docs", Body: text + "\n\nBlocked by #99"}
	host.issues[15] = &ghissue.IssueContext{Number: 15, State: "OPEN", Title: "Self", Body: text + "\n\nDepends on #15"}

	ship := func(n int) (fleet.Task, error) {
		return e.svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: n, Shape: fleet.ShapeShip})
	}

	_, err := ship(12)
	var dep *issueDependencyError
	if !errors.As(err, &dep) || !errors.Is(err, errIssueDependencyOpen) {
		t.Fatalf("#12 depends on open #10: err = %v", err)
	}
	if dep.Issue != 12 || len(dep.Waiting) != 1 || dep.Waiting[0] != 10 {
		t.Fatalf("waiting = %+v, want #12 waiting on #10 alone: #11 is closed", dep)
	}
	if got := err.Error(); got != "#12 waits on #10" {
		t.Errorf("message = %q", got)
	}
	if status, code := fleetErrorStatus(err); status != http.StatusConflict || code != "dependency_open" {
		t.Errorf("API answer = %d %q", status, code)
	}
	if tasks, _ := e.svc.Store.ListTasks(ctx, fleet.TaskFilter{}); len(tasks) != 0 {
		t.Fatalf("a refused dispatch left %d tasks", len(tasks))
	}

	// A dependency that is closed, and a mention that is not a dependency
	// line, hold nothing.
	if _, err := ship(13); err != nil {
		t.Errorf("#13 depends only on closed #11: %v", err)
	}
	// An issue naming itself is not waiting on anything.
	if _, err := ship(15); err != nil {
		t.Errorf("#15 names itself: %v", err)
	}
	// A dependency that cannot be read is not taken for done.
	if _, err := ship(14); err == nil || errors.Is(err, errIssueDependencyOpen) || !strings.Contains(err.Error(), "#99") {
		t.Errorf("#14 depends on an unreadable issue: err = %v", err)
	}
	// A scout changes nothing, so it does not wait.
	if task, err := e.svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 12, Shape: fleet.ShapeScout}); err != nil || task.Shape != fleet.ShapeScout {
		t.Errorf("scout for #12: shape %q, err %v", task.Shape, err)
	}

	// Once the dependency closes, the same dispatch goes through.
	host.mu.Lock()
	host.issues[10].State = "CLOSED"
	host.mu.Unlock()
	if _, err := ship(12); !errors.Is(err, fleet.ErrIssueBusy) {
		// The scout above still holds #12; that, not the dependency, is
		// what refuses it now.
		t.Errorf("#12 after #10 closed: err = %v, want only the busy refusal", err)
	}

	// The markers are the batch's: configured ones replace the defaults.
	e.svc.Config.Milestone.DependencyMarkers = []string{"Needs"}
	host.issues[16] = &ghissue.IssueContext{Number: 16, State: "OPEN", Title: "Later", Body: text + "\n\nDepends on #14\nNeeds #13"}
	_, err = ship(16)
	if !errors.As(err, &dep) || len(dep.Waiting) != 1 || dep.Waiting[0] != 13 {
		t.Errorf("configured marker: err = %v", err)
	}
}

// A refused /ship names the issues it waits on instead of the raw error.
func TestFleetShipRefusalNamesOpenDependencies(t *testing.T) {
	e := newCardEnv(t)
	err := error(&issueDependencyError{Issue: 12, Waiting: []int{10, 11}})
	got := e.bot.fleetDispatchError(e.key, e.project, err)
	if !strings.HasPrefix(got, "fleet_dependency_open") || strings.Contains(got, "fleet_error") {
		t.Fatalf("refusal = %q, want fleet_dependency_open", got)
	}
	if issueRefs([]int{10, 11}) != "#10, #11" {
		t.Errorf("issueRefs = %q", issueRefs([]int{10, 11}))
	}
}
