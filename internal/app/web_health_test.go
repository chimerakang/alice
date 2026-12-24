package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHandleHealthIncludesStorageAndJobs(t *testing.T) {
	s := newTestSQLiteStorage(t)
	oldStorage := globalStorage
	oldTracker := globalJobTracker
	globalStorage = s
	globalJobTracker = NewBackgroundJobTracker(5)
	t.Cleanup(func() {
		globalStorage = oldStorage
		globalJobTracker = oldTracker
	})

	if err := s.UpsertUnifiedTask(UnifiedTask{
		ID:        "task-health-active",
		Goal:      "health",
		Engine:    "test",
		Backend:   "test",
		Status:    "executing",
		StartedAt: time.Now(),
	}); err != nil {
		t.Fatalf("UpsertUnifiedTask: %v", err)
	}
	if err := s.UpsertUnifiedTask(UnifiedTask{
		ID:        "task-health-validating",
		Goal:      "health validating",
		Engine:    "test",
		Backend:   "test",
		Status:    "validating",
		StartedAt: time.Now(),
	}); err != nil {
		t.Fatalf("UpsertUnifiedTask(validating): %v", err)
	}
	done := globalJobTracker.Start("test.job")
	defer done(nil)

	wi := &WebInterface{}
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	w := httptest.NewRecorder()
	wi.handleHealth(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var body map[string]any
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	storage, ok := body["storage"].(map[string]any)
	if !ok {
		t.Fatalf("missing storage health: %+v", body)
	}
	if storage["healthy"] != true || storage["backend"] != "sqlite" {
		t.Fatalf("storage health = %+v", storage)
	}
	if got := storage["active_tasks"]; got != float64(2) {
		t.Fatalf("active_tasks = %v, want 2", got)
	}
	jobs, ok := body["jobs"].(map[string]any)
	if !ok {
		t.Fatalf("missing jobs summary: %+v", body)
	}
	if got := jobs["active_count"]; got != float64(1) {
		t.Fatalf("active_count = %v, want 1", got)
	}
}

// The liveness probe must give the polling verdict without touching storage:
// a supervisor restarts the service when this endpoint is slow.
func TestHealthLiveReflectsPollingWithoutStorage(t *testing.T) {
	oldStorage := globalStorage
	globalStorage = nil
	t.Cleanup(func() { globalStorage = oldStorage })

	bot := &TelegramBot{}
	wi := &WebInterface{bot: bot}
	for _, tc := range []struct {
		err  error
		want int
	}{{errors.New("offline"), http.StatusServiceUnavailable}, {nil, http.StatusOK}} {
		bot.pollHealth.record(tc.err)
		w := httptest.NewRecorder()
		wi.handleHealthLive(w, httptest.NewRequest(http.MethodGet, "/api/health/live", nil))
		if w.Code != tc.want {
			t.Fatalf("HTTP %d; want %d", w.Code, tc.want)
		}
		var body map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for _, key := range []string{"storage", "jobs", "hermes"} {
			if _, ok := body[key]; ok {
				t.Fatalf("liveness reply includes %q", key)
			}
		}
		if body["telegram"] == nil || body["status"] == nil {
			t.Fatalf("liveness reply = %v", body)
		}
	}
}

// Telegram answers 502 for a minute or two most mornings. The probe must ride
// that out, and still report an outage that lasts.
func TestLivenessRidesOutShortTelegramOutage(t *testing.T) {
	bot := &TelegramBot{}
	wi := &WebInterface{bot: bot}
	bot.pollHealth.record(nil)
	_, start := bot.pollHealth.snapshot(time.Now())
	for i := 0; i < 4; i++ {
		bot.pollHealth.record(&telegramAPIError{Code: http.StatusBadGateway})
	}
	for _, tc := range []struct {
		after            time.Duration
		health, telegram string
	}{
		{10 * time.Second, "healthy", "degraded"},
		{telegramPollStaleAfter - time.Second, "healthy", "degraded"},
		{telegramPollStaleAfter + time.Second, "unhealthy", "stale"},
	} {
		if health, telegram, _ := wi.liveness(start.Add(tc.after)); health != tc.health || telegram != tc.telegram {
			t.Errorf("after %v: %s/%s, want %s/%s", tc.after, health, telegram, tc.health, tc.telegram)
		}
	}
	bot.pollHealth.record(nil)
	if health, telegram, _ := wi.liveness(time.Now()); health != "healthy" || telegram != "active" {
		t.Errorf("after recovery: %s/%s", health, telegram)
	}
	bot.pollHealth.stop()
	if health, _, _ := wi.liveness(time.Now()); health != "unhealthy" {
		t.Error("a stopped poller must be unhealthy")
	}
}
