package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// A task list asks git about every task waiting for review each time it
// loads. Only the first question about a task waits for git.
func TestFleetListRemembersWhetherBranchHasChanges(t *testing.T) {
	svc := &FleetService{}
	var reads atomic.Int32
	read := func(context.Context, fleet.Task) bool { reads.Add(1); return true }
	task := fleet.Task{ID: "t1", UpdatedAt: time.Unix(100, 0)}

	for i := 0; i < 3; i++ {
		if !svc.rememberNoChanges(context.Background(), task, read) {
			t.Fatalf("read %d: want the remembered answer true", i)
		}
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("git was asked %d times for an unchanged task, want 1", got)
	}

	// The task moved on: what was learned about it no longer holds, and
	// the list waits for the new answer.
	task.UpdatedAt = time.Unix(200, 0)
	svc.rememberNoChanges(context.Background(), task, read)
	if got := reads.Load(); got != 2 {
		t.Fatalf("git was asked %d times after the task changed, want 2", got)
	}
}

// An answer past its time is still given at once; git is asked again in the
// background, once, and the next list gets what it found.
func TestFleetListRefreshesAnOldAnswerWithoutWaiting(t *testing.T) {
	svc := &FleetService{}
	task := fleet.Task{ID: "t1", UpdatedAt: time.Unix(100, 0)}
	svc.rememberNoChanges(context.Background(), task, func(context.Context, fleet.Task) bool { return true })

	svc.noChangesMu.Lock()
	e := svc.noChangesSeen[task.ID]
	e.read = time.Now().Add(-2 * fleetNoChangesTTL)
	svc.noChangesSeen[task.ID] = e
	svc.noChangesMu.Unlock()

	release := make(chan struct{})
	var reads atomic.Int32
	slow := func(context.Context, fleet.Task) bool { reads.Add(1); <-release; return false }

	done := make(chan bool, 2)
	go func() {
		done <- svc.rememberNoChanges(context.Background(), task, slow)
		done <- svc.rememberNoChanges(context.Background(), task, slow)
	}()
	for i := 0; i < 2; i++ {
		select {
		case got := <-done:
			if !got {
				t.Fatal("want the last known answer while git is being asked again")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the list waited for git although it had an answer")
		}
	}
	close(release)
	svc.noChangesReads.Wait()
	if got := reads.Load(); got != 1 {
		t.Fatalf("git was asked %d times in the background, want 1", got)
	}
	if svc.rememberNoChanges(context.Background(), task, slow) {
		t.Fatal("the next list did not get the refreshed answer")
	}
	if got := reads.Load(); got != 1 {
		t.Fatalf("a fresh answer was read again: %d reads", got)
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
