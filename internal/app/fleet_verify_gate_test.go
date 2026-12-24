package app

import (
	"context"
	"errors"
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
	if status, code := fleetErrorStatus(fleet.ErrNoVerifyCommands); status != 409 || code != "conflict" {
		t.Errorf("HTTP mapping = %d %q, want 409 conflict", status, code)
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
