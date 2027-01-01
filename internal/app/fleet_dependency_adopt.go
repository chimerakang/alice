package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/chimerakang/alice-core/fleet"
)

// legacyStatusWaiting is the status alice gave waiting tasks before
// alice-core had held ones (v0.4.7). Nothing but the move below may use it.
const legacyStatusWaiting fleet.Status = "waiting_dependency"

// adoptDependencyWaits turns waiting tasks stored by the first version of
// #312 into held ones and drops the index that version put on fleet_tasks.
// It runs before the scheduler does. Each task moves on its own and only
// from the old status, so an interrupted run is carried on by the next.
//
// fleet_dependency_waits, which said what those tasks waited on, is alice's
// own table. It is read here and otherwise left as it was.
func adoptDependencyWaits(ctx context.Context, store *fleet.Store, db *sql.DB) error {
	old := fleet.TaskFilter{Statuses: []fleet.Status{legacyStatusWaiting}}
	tasks, err := store.ListTasks(ctx, old)
	if err != nil {
		return fmt.Errorf("fleet: list tasks waiting in the old form: %w", err)
	}
	for _, t := range tasks {
		hold, err := legacyDependencyWait(ctx, db, t.ID).hold()
		if err != nil {
			return err
		}
		if _, err := store.AdoptHeldTask(ctx, t.ID, legacyStatusWaiting, hold); err != nil && !errors.Is(err, fleet.ErrConflict) {
			return fmt.Errorf("fleet: adopt waiting task %s: %w", t.ID, err)
		}
	}
	if len(tasks) > 0 {
		log.Printf("[fleet] %d waiting task(s) moved to alice-core's held status", len(tasks))
		if left, err := store.CountTasks(ctx, old); err != nil {
			return err
		} else if left > 0 {
			return fmt.Errorf("fleet: %d task(s) are still %s", left, legacyStatusWaiting)
		}
	}
	if _, err := db.ExecContext(ctx, `DROP INDEX IF EXISTS idx_fleet_tasks_waiting_issue`); err != nil {
		return fmt.Errorf("fleet: drop the old waiting index: %w", err)
	}
	return nil
}

// legacyDependencyWait reads what a task waited on. Without a readable
// record the reason is unknown until the first check, which follows at once.
func legacyDependencyWait(ctx context.Context, db *sql.DB, taskID string) dependencyWait {
	var w dependencyWait
	var blockers string
	err := db.QueryRowContext(ctx, `SELECT state, blockers, detail FROM fleet_dependency_waits WHERE task_id = ?`, taskID).
		Scan(&w.State, &blockers, &w.Detail)
	if err == nil {
		err = json.Unmarshal([]byte(blockers), &w.Blockers)
	}
	if err != nil || w.State == "" {
		log.Printf("[fleet] what task %s waited on is not readable: %v", taskID, err)
		return dependencyWait{State: dependencyUnknown}
	}
	return w
}
