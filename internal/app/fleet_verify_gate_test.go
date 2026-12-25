package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// Without fleet.require_verify_commands a project with no verify commands is
// dispatched to as it always was.
func TestFleetDispatchAllowsUnverifiedProjectsByDefault(t *testing.T) {
	svc, _ := newFleetTestService(t, FleetConfig{})
	ctx := context.Background()
	me := fleet.Actor{ID: "42", Via: "test"}
	project, err := svc.Commander.RegisterProject(ctx, me, fleet.Project{RepoPath: newFleetTestRepo(t)})
	if err != nil {
		t.Fatalf("RegisterProject: %v", err)
	}

	task, err := svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: project.ID, Goal: "do a thing"})
	if err != nil || task.ID == "" {
		t.Fatalf("DispatchIssue = %+v, %v", task, err)
	}
	if svc.Commander.Deliverer.DirectPRDoneOnMerge {
		t.Error("direct_pr_done_on_merge must be off unless configured")
	}
}

func TestFleetDispatchRequiresVerifyCommandsWhenConfigured(t *testing.T) {
	svc, _ := newFleetTestService(t, FleetConfig{RequireVerifyCommands: true, DirectPRDoneOnMerge: true})
	ctx := context.Background()
	me := fleet.Actor{ID: "42", Via: "test"}
	project, err := svc.Commander.RegisterProject(ctx, me, fleet.Project{RepoPath: newFleetTestRepo(t)})
	if err != nil {
		t.Fatalf("RegisterProject: %v", err)
	}

	requests := map[string]fleet.DispatchRequest{
		"a goal":   {ProjectID: project.ID, Goal: "do a thing"},
		"an issue": {ProjectID: project.ID, Issue: 5}, // refused before the issue is read
	}
	for name, req := range requests {
		if task, err := svc.DispatchIssue(ctx, me, req); !errors.Is(err, fleet.ErrNoVerifyCommands) || task.ID != "" {
			t.Errorf("%s for a project with no verify commands: task %q, err %v", name, task.ID, err)
		}
	}
	if status, code := fleetErrorStatus(fleet.ErrNoVerifyCommands); status != 409 || code != "no_verify_commands" {
		t.Errorf("HTTP mapping = %d %q, want 409 no_verify_commands", status, code)
	}

	// A scout is accepted by its report and needs no commands.
	if _, err := svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: project.ID, Goal: "look around", Shape: fleet.ShapeScout}); err != nil {
		t.Errorf("a scout must not need verify commands: %v", err)
	}

	if _, err := svc.Store.UpdateProject(ctx, project.ID, func(p *fleet.Project) error {
		p.VerifyCommands = []string{"true"}
		return nil
	}); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}
	if _, err := svc.DispatchIssue(ctx, me, requests["a goal"]); err != nil {
		t.Errorf("dispatch after verify commands were set: %v", err)
	}
	if !svc.Commander.Deliverer.DirectPRDoneOnMerge {
		t.Error("direct_pr_done_on_merge was configured but not passed to the deliverer")
	}
}

func TestFleetReconcilerFollowsItsConfig(t *testing.T) {
	off, _ := newFleetTestService(t, FleetConfig{ReconcileIntervalMinutes: -1})
	if off.Reconciler != nil {
		t.Error("a negative reconcile_interval_minutes must turn reconciling off")
	}
	on, _ := newFleetTestService(t, FleetConfig{ReconcileIntervalMinutes: 30})
	if on.Reconciler == nil || on.Reconciler.Interval != 30*time.Minute {
		t.Fatalf("reconciler = %+v", on.Reconciler)
	}
}

// A refused /ship says why and where to set the commands, not the raw error.
func TestFleetShipRefusalExplainsMissingVerifyCommands(t *testing.T) {
	e := newCardEnv(t)
	e.svc.Config.RequireVerifyCommands = true

	if !e.bot.handleFleetCommand(e.key, 42, "/ship fix the login test") {
		t.Fatal("/ship was not handled")
	}
	got := nextFleetMessage(t, e.bot)
	if !strings.HasPrefix(got, "fleet_no_verify_commands") || strings.Contains(got, "fleet_error") {
		t.Fatalf("refusal = %q, want fleet_no_verify_commands", got)
	}
	if tasks, _ := e.svc.Store.ListTasks(context.Background(), fleet.TaskFilter{}); len(tasks) != 0 {
		t.Fatalf("a refused dispatch left %d tasks", len(tasks))
	}

	// With a dashboard address, the message links to the settings page.
	e.svc.Config.DashboardURL = "http://dash.example/"
	wrapped := fmt.Errorf("issue #5: %w", fmt.Errorf("%w: %s", fleet.ErrNoVerifyCommands, e.project.ID))
	if got := e.bot.fleetDispatchError(e.key, e.project, wrapped); !strings.Contains(got, "fleet_no_verify_commands_link") {
		t.Errorf("message lacks the settings link: %q", got)
	}
	// Any other failure keeps the general wording.
	if got := e.bot.fleetDispatchError(e.key, e.project, fleet.ErrIssueBusy); !strings.HasPrefix(got, "fleet_error") {
		t.Errorf("other errors = %q, want fleet_error", got)
	}

	// A scout needs no commands, as the message says.
	if !e.bot.handleFleetCommand(e.key, 42, "/scout look around") {
		t.Fatal("/scout was not handled")
	}
	if tasks, _ := e.svc.Store.ListTasks(context.Background(), fleet.TaskFilter{}); len(tasks) != 1 {
		t.Fatalf("tasks after /scout = %d, want 1", len(tasks))
	}
}

func TestFleetVerifyGateMessagesAreTranslated(t *testing.T) {
	i18n, err := NewI18nManager(filepath.Join("..", "..", "locales"), "zh-TW")
	if err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh-TW", "en"} {
		bundle := i18n.languages[lang]
		for key, vars := range map[string]string{"fleet_no_verify_commands": "{project}", "fleet_no_verify_commands_link": "{url}"} {
			if bundle == nil || !strings.Contains(bundle.Messages[key], vars) {
				t.Errorf("%s: %s is missing or lacks %s", lang, key, vars)
			}
		}
	}
}
