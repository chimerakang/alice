package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

// A ship task for an issue whose last ship task delivered nothing is held
// until the owner confirms it.
func TestFleetDispatchAsksBeforeRepeatingAnEmptyTask(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	host := newFakeIssueHost()
	e.svc.IssueSync.Host = host
	e.svc.Commander.Issues.Host = shipAcceptanceIssueHost{host}
	e.svc.Commander.Issues.NoChecklistSync = true
	me := fleet.Actor{ID: "42", Via: "test"}
	text := "Add the page and link it from the footer, with a test that the link resolves."
	for _, n := range []int{20, 21, 22} {
		host.issues[n] = &ghissue.IssueContext{Number: n, State: "OPEN", Title: "Page", Body: text}
	}
	ship := func(n int, opts fleetDispatchOptions) (fleet.Task, error) {
		return e.svc.DispatchIssueWith(ctx, me, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: n, Shape: fleet.ShapeShip}, opts)
	}
	walk := func(task fleet.Task, steps ...[2]string) {
		t.Helper()
		for _, step := range steps {
			if _, err := e.svc.Store.Transition(ctx, task.ID, fleet.Status(step[0]), step[1]); err != nil {
				t.Fatalf("%s -> %s: %v", task.ID, step[0], err)
			}
		}
	}
	empty := [2]string{string(fleet.StatusNeedsDecision), "nothing to deliver: the task changed nothing"}
	running, verifying := [2]string{string(fleet.StatusRunning), "started"}, [2]string{string(fleet.StatusVerifying), "checks"}

	// #20: the first task ends with nothing and is discarded.
	first, err := ship(20, fleetDispatchOptions{})
	if err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	walk(first, running, verifying, empty, [2]string{string(fleet.StatusCancelled), "discarded by 42"})

	_, err = ship(20, fleetDispatchOptions{})
	var repeat *issueRepeatError
	if !errors.As(err, &repeat) || !errors.Is(err, errIssueRepeatNoOutput) || repeat.Issue != 20 || repeat.TaskID != first.ID {
		t.Fatalf("second dispatch: err = %v", err)
	}
	if status, code := fleetErrorStatus(err); status != http.StatusConflict || code != "repeat_no_output" {
		t.Errorf("API answer = %d %q", status, code)
	}
	// A scout is not a repeat of the ship task.
	scout, err := e.svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 20, Shape: fleet.ShapeScout})
	if err != nil {
		t.Fatalf("scout: %v", err)
	}
	walk(scout, running, [2]string{string(fleet.StatusCancelled), "stopped"})

	// Confirmed, it goes through; and once a later task has run without
	// ending empty, the old one no longer counts.
	second, err := ship(20, fleetDispatchOptions{ConfirmRepeat: true})
	if err != nil {
		t.Fatalf("confirmed dispatch: %v", err)
	}
	walk(second, running, [2]string{string(fleet.StatusCancelled), "cancelled by owner"})
	third, err := ship(20, fleetDispatchOptions{})
	if err != nil {
		t.Fatalf("dispatch after a later task that was not empty: %v", err)
	}
	walk(third, running, [2]string{string(fleet.StatusCancelled), "cancelled by owner"})

	// #21: cancelled for another reason. #22: never dispatched.
	other, err := ship(21, fleetDispatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	walk(other, running, [2]string{string(fleet.StatusCancelled), "cancelled by owner"})
	if _, err := ship(21, fleetDispatchOptions{}); err != nil {
		t.Errorf("#21 was cancelled, not empty: %v", err)
	}
	if _, err := ship(22, fleetDispatchOptions{}); err != nil {
		t.Errorf("#22 has no earlier task: %v", err)
	}
}

func TestFleetRepeatRefusalIsWordedInBothLanguages(t *testing.T) {
	for _, lang := range []string{"zh-TW", "en"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "locales", lang+".json"))
		if err != nil {
			t.Fatal(err)
		}
		line := ""
		for _, l := range strings.Split(string(raw), "\n") {
			if strings.Contains(l, `"fleet_repeat_no_output"`) {
				line = l
			}
		}
		for _, want := range []string{"{number}", "{task}", "--again"} {
			if !strings.Contains(line, want) {
				t.Errorf("%s: fleet_repeat_no_output lacks %q", lang, want)
			}
		}
	}
}
