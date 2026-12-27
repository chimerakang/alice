package app

import (
	"path/filepath"
	"testing"
	"time"
)

// The checkout and fetch settings reach the runner; unset or negative values
// leave alice-core's defaults in charge.
func TestFleetWorkspaceSettingsComeFromConfig(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "alice.db")
	storage, err := NewSQLiteStorage(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { storage.Close() })

	svc, err := NewFleetService(FleetConfig{Enabled: true, WorktreeAddTimeoutMinutes: 15, NoBaseFetch: true, BaseFetchTimeoutSeconds: 45}, storage.db, dbPath, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	r := svc.Runner
	if r.Worktrees.AddTimeout != 15*time.Minute || !r.NoBaseFetch || r.BaseFetchTimeout != 45*time.Second {
		t.Fatalf("runner = add %s, no fetch %v, fetch %s", r.Worktrees.AddTimeout, r.NoBaseFetch, r.BaseFetchTimeout)
	}

	svc, err = NewFleetService(FleetConfig{Enabled: true, WorktreeAddTimeoutMinutes: -1, BaseFetchTimeoutSeconds: -1}, storage.db, dbPath, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	r = svc.Runner
	if r.Worktrees.AddTimeout != 0 || r.NoBaseFetch || r.BaseFetchTimeout != 0 {
		t.Fatalf("defaults = add %s, no fetch %v, fetch %s", r.Worktrees.AddTimeout, r.NoBaseFetch, r.BaseFetchTimeout)
	}
}
