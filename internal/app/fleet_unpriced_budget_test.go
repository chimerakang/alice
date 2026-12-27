package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

// The two settings reach the runner's budget, beside the dollar limits and
// without turning a Codex scout away the way a dollar limit does.
func TestFleetUnpricedTokenLimitsComeFromConfig(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "alice.db")
	storage, err := NewSQLiteStorage(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.Close() })

	svc, err := NewFleetService(FleetConfig{Enabled: true, DailyBudgetUSD: 5, DailyUnpricedTokens: 2000, TaskUnpricedTokens: 500}, storage.db, dbPath, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	b := svc.Runner.Budget
	if b.Daily.UnpricedTokens != 2000 || b.Task.UnpricedTokens != 500 || b.Daily.CostUSD != 5 {
		t.Fatalf("budget = %+v", b)
	}

	svc, err = NewFleetService(FleetConfig{Enabled: true, DailyUnpricedTokens: -1, TaskUnpricedTokens: -1}, storage.db, dbPath, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	if b := svc.Runner.Budget; !b.Daily.IsZero() || !b.Task.IsZero() {
		t.Fatalf("a negative setting must mean no limit, got %+v", b)
	}
}

// Once the day's unpriced tokens reach the limit no further task starts,
// while usage that came with a cost does not count towards it.
func TestFleetDailyUnpricedTokenLimitHoldsTasksBack(t *testing.T) {
	e := newCardEnv(t)
	ctx := context.Background()
	e.svc.Runner.Budget = &fleet.Budget{Daily: fleet.Limit{UnpricedTokens: 1000}}
	newTask := func(goal string) fleet.Task {
		t.Helper()
		task, err := e.svc.Store.CreateTask(ctx, fleet.NewTask{ProjectID: e.project.ID, Goal: goal, Shape: fleet.ShapeScout})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	admitted := func(task fleet.Task) error {
		_, err := e.svc.Runner.Run(ctx, task.ID, fleet.RunOptions{})
		if errors.Is(err, fleet.ErrOverBudget) {
			return err
		}
		return nil
	}

	spent := newTask("earlier scout")
	if err := e.svc.Store.AddBackendUsage(ctx, spent.ID, "claude", "sonnet", fleet.Usage{InputTokens: 50000, OutputTokens: 100, CostUSD: 1.5}); err != nil {
		t.Fatal(err)
	}
	if err := admitted(newTask("after priced usage")); err != nil {
		t.Fatalf("priced usage must not count: %v", err)
	}

	if err := e.svc.Store.AddBackendUsage(ctx, spent.ID, "codex", "", fleet.Usage{InputTokens: 990, OutputTokens: 10}); err != nil {
		t.Fatal(err)
	}
	err := admitted(newTask("after unpriced usage"))
	var over *fleet.BudgetError
	if !errors.As(err, &over) || over.Scope != fleet.BudgetScopeFleet {
		t.Fatalf("err = %v, want the fleet's daily limit", err)
	}
	if !strings.Contains(over.Detail, "1000 unpriced tokens used of a 1000 limit") {
		t.Errorf("detail = %q", over.Detail)
	}
	if !strings.HasPrefix(over.Reason(), fleetOverBudgetPrefix) {
		t.Errorf("reason %q is not recognised as over budget", over.Reason())
	}
}
