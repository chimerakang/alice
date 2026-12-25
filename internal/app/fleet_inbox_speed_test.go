package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// A task list asks git about every task waiting for review each time it
// loads; the answer is reused while the task has not changed.
func TestFleetListRemembersWhetherBranchHasChanges(t *testing.T) {
	svc := &FleetService{}
	reads := 0
	read := func(context.Context, fleet.Task) bool { reads++; return true }
	task := fleet.Task{ID: "t1", UpdatedAt: time.Unix(100, 0)}

	for i := 0; i < 3; i++ {
		if !svc.rememberNoChanges(context.Background(), task, read) {
			t.Fatalf("read %d: want the remembered answer true", i)
		}
	}
	if reads != 1 {
		t.Fatalf("git was asked %d times for an unchanged task, want 1", reads)
	}

	// The task moved on: what was learned about it no longer holds.
	task.UpdatedAt = time.Unix(200, 0)
	svc.rememberNoChanges(context.Background(), task, read)
	if reads != 2 {
		t.Fatalf("git was asked %d times after the task changed, want 2", reads)
	}

	// An answer past its time is read again.
	svc.noChangesMu.Lock()
	e := svc.noChangesSeen[task.ID]
	e.read = time.Now().Add(-2 * fleetNoChangesTTL)
	svc.noChangesSeen[task.ID] = e
	svc.noChangesMu.Unlock()
	svc.rememberNoChanges(context.Background(), task, read)
	if reads != 3 {
		t.Fatalf("git was asked %d times after the answer expired, want 3", reads)
	}
}

// A read cut short says nothing about the branch and must not be kept.
func TestFleetListDoesNotRememberCancelledRead(t *testing.T) {
	svc := &FleetService{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reads := 0
	read := func(context.Context, fleet.Task) bool { reads++; return false }
	task := fleet.Task{ID: "t1", UpdatedAt: time.Unix(100, 0)}
	svc.rememberNoChanges(ctx, task, read)
	svc.rememberNoChanges(context.Background(), task, read)
	if reads != 2 {
		t.Fatalf("reads = %d, want 2: the cancelled read was remembered", reads)
	}
}

func TestFleetAuthStatus(t *testing.T) {
	cases := []struct {
		name, token, header string
		required, valid     bool
	}{
		{"no token configured", "", "", false, true},
		{"token configured, none sent", "secret", "", true, false},
		{"token configured, wrong one sent", "secret", "Bearer nope", true, false},
		{"token configured, right one sent", "secret", "Bearer secret", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wi := &WebInterface{apiToken: c.token}
			req := httptest.NewRequest(http.MethodGet, "/api/fleet/auth", nil)
			if c.header != "" {
				req.Header.Set("Authorization", c.header)
			}
			rec := httptest.NewRecorder()
			wi.fleetAuthStatus(rec, req)
			var got map[string]bool
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("reply %q: %v", rec.Body.String(), err)
			}
			if got["token_required"] != c.required || got["token_valid"] != c.valid {
				t.Fatalf("got %v, want required=%v valid=%v", got, c.required, c.valid)
			}
		})
	}
}
