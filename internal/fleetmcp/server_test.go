package fleetmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "s3cr3t-token-value-123"

// fakeFleet stands in for Alice's /api/fleet API and records every request.
type fakeFleet struct {
	mu       sync.Mutex
	requests []string
	tasks    map[string]map[string]any
	delay    time.Duration
	failPost int // status to answer POSTs with, when set
}

func (f *fakeFleet) calls(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeFleet) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	f.mu.Unlock()
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	if r.Method != http.MethodGet && r.Header.Get("Authorization") != "Bearer "+testToken {
		reply(401, map[string]any{"error": "a valid API token is required", "code": "unauthorized"})
		return
	}
	if f.failPost != 0 && r.Method == http.MethodPost {
		// A careless server that echoes the credential it was sent.
		reply(f.failPost, map[string]any{"error": "boom, saw " + r.Header.Get("Authorization"), "code": "internal"})
		return
	}
	switch {
	case r.URL.Path == "/api/fleet/projects" && r.Method == "GET":
		reply(200, map[string]any{"projects": []any{map[string]any{"id": "p1", "name": "puffer"}}})
	case r.URL.Path == "/api/fleet/costs":
		reply(200, map[string]any{"period": map[string]any{"cost_usd": 1.5}})
	case r.URL.Path == "/api/fleet/tasks" && r.Method == "POST":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply(200, map[string]any{"id": "t-new", "goal": body["goal"], "project_id": body["project_id"]})
	case strings.HasPrefix(r.URL.Path, "/api/fleet/tasks/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/fleet/tasks/"), "/")
		task, ok := f.tasks[parts[0]]
		if !ok {
			reply(404, map[string]any{"error": "task not found", "code": "not_found"})
			return
		}
		if len(parts) == 1 {
			reply(200, task)
			return
		}
		reply(200, map[string]any{"id": parts[0], "action": parts[1]})
	default:
		reply(404, map[string]any{"error": "no route", "code": "not_found"})
	}
}

type harness struct {
	t    *testing.T
	fake *fakeFleet
	srv  *Server
	logs *bytes.Buffer
	id   int
}

func newHarness(t *testing.T, mutate func(*Config, *fakeFleet)) *harness {
	fake := &fakeFleet{tasks: map[string]map[string]any{
		"t-review": {"id": "t-review", "status": "review_ready", "actions": []any{"approve", "merge"}},
		"t-run":    {"id": "t-run", "status": "running", "actions": []any{"cancel"}, "blocked_actions": []any{map[string]any{"action": "approve", "reason": "the task is still running"}}},
		"t-failed": {"id": "t-failed", "status": "failed", "actions": []any{"retry"}},
	}}
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	logs := &bytes.Buffer{}
	cfg := Config{BaseURL: ts.URL, Token: testToken, AllowWrite: true, Timeout: 5 * time.Second, Log: log.New(logs, "", 0)}
	if mutate != nil {
		mutate(&cfg, fake)
	}
	return &harness{t: t, fake: fake, srv: New(cfg), logs: logs}
}

// rpc sends one request through the stdio loop and returns the decoded reply.
func (h *harness) rpc(method string, params any) map[string]any {
	h.id++
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": h.id, "method": method, "params": params})
	var out bytes.Buffer
	if err := h.srv.Serve(context.Background(), bytes.NewReader(append(req, '\n')), &out); err != nil {
		h.t.Fatal(err)
	}
	var resp map[string]any
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		h.t.Fatalf("bad reply %q: %v", out.String(), err)
	}
	return resp
}

func (h *harness) call(tool string, args map[string]any) (map[string]any, string) {
	resp := h.rpc("tools/call", map[string]any{"name": tool, "arguments": args})
	if resp["error"] != nil {
		h.t.Fatalf("protocol error: %v", resp["error"])
	}
	res := resp["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	return res, text
}

func isErr(res map[string]any) bool { b, _ := res["isError"].(bool); return b }

func code(res map[string]any) string {
	s, _ := res["structuredContent"].(map[string]any)["code"].(string)
	return s
}

func TestInitializeListAndCall(t *testing.T) {
	h := newHarness(t, nil)
	init := h.rpc("initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}})
	result := init["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" || result["serverInfo"].(map[string]any)["name"] != "alice-fleet" {
		t.Fatalf("initialize: %v", result)
	}
	list := h.rpc("tools/list", nil)["result"].(map[string]any)["tools"].([]any)
	names := map[string]map[string]any{}
	for _, raw := range list {
		tl := raw.(map[string]any)
		names[tl["name"].(string)] = tl
		schema := tl["inputSchema"].(map[string]any)
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("%s: weak schema %v", tl["name"], schema)
		}
	}
	for _, want := range []string{"fleet_list_projects", "fleet_list_tasks", "fleet_get_task", "fleet_task_events", "fleet_task_diff",
		"fleet_task_verifications", "fleet_costs", "fleet_milestones", "fleet_register_project", "fleet_dispatch_task",
		"fleet_create_epic", "fleet_verify_project", "fleet_retry_task", "fleet_approve_task"} {
		if names[want] == nil {
			t.Errorf("missing tool %s", want)
		}
	}
	if !strings.Contains(names["fleet_costs"]["description"].(string), "Fleet tasks only") {
		t.Error("cost scope not described")
	}
	res, _ := h.call("fleet_list_projects", nil)
	if isErr(res) {
		t.Fatalf("unexpected error %v", res)
	}
	data := res["structuredContent"].(map[string]any)["data"].(map[string]any)
	if data["projects"].([]any)[0].(map[string]any)["name"] != "puffer" {
		t.Fatalf("structured content: %v", data)
	}
	if h.rpc("nope", nil)["error"] == nil {
		t.Error("unknown method should be a protocol error")
	}
}

func TestReadOnlyRefusesWritesWithoutCalling(t *testing.T) {
	h := newHarness(t, func(c *Config, _ *fakeFleet) { c.AllowWrite = false })
	for tool, args := range map[string]map[string]any{
		"fleet_dispatch_task": {"project_id": "p1", "goal": "x"},
		"fleet_retry_task":    {"task_id": "t-failed"},
		"fleet_approve_task":  {"task_id": "t-review", "confirm": true},
	} {
		res, _ := h.call(tool, args)
		if !isErr(res) || code(res) != "read_only" {
			t.Errorf("%s: want read_only, got %v", tool, res)
		}
	}
	if n := len(h.fake.requests); n != 0 {
		t.Errorf("read-only mode made %d requests", n)
	}
	if res, _ := h.call("fleet_list_projects", nil); isErr(res) {
		t.Error("reads must work read-only")
	}
}

func TestConfirmationRequired(t *testing.T) {
	h := newHarness(t, nil)
	res, _ := h.call("fleet_approve_task", map[string]any{"task_id": "t-review"})
	if code(res) != "confirmation_required" || h.fake.calls("POST") != 0 {
		t.Fatalf("approve without confirm: %v", res)
	}
	res, _ = h.call("fleet_dispatch_task", map[string]any{"project_id": "p1", "goal": "g", "create_issue": true})
	if code(res) != "confirmation_required" {
		t.Fatalf("create_issue without confirm: %v", res)
	}
	res, _ = h.call("fleet_dispatch_task", map[string]any{"project_id": "p1", "goal": "write the plan"})
	if isErr(res) {
		t.Fatalf("plain dispatch should not need confirm: %v", res)
	}
	res, _ = h.call("fleet_approve_task", map[string]any{"task_id": "t-review", "confirm": true})
	if isErr(res) || h.fake.calls("POST /api/fleet/tasks/t-review/approve") != 1 {
		t.Fatalf("confirmed approve: %v", res)
	}
}

func TestStateMappingRefusesBadActions(t *testing.T) {
	h := newHarness(t, nil)
	res, text := h.call("fleet_approve_task", map[string]any{"task_id": "t-run", "confirm": true})
	if code(res) != "action_unavailable" || !strings.Contains(text, "still running") {
		t.Fatalf("approve running task: %v", res)
	}
	res, _ = h.call("fleet_retry_task", map[string]any{"task_id": "t-review"})
	if code(res) != "action_unavailable" {
		t.Fatalf("retry review task: %v", res)
	}
	if h.fake.calls("POST") != 0 {
		t.Error("a refused action must not be posted")
	}
	if res, _ = h.call("fleet_retry_task", map[string]any{"task_id": "t-failed"}); isErr(res) {
		t.Fatalf("retry failed task: %v", res)
	}
}

func TestValidationAndErrors(t *testing.T) {
	h := newHarness(t, nil)
	cases := []struct {
		tool string
		args map[string]any
		code string
	}{
		{"fleet_get_task", map[string]any{}, "invalid_arguments"},
		{"fleet_get_task", map[string]any{"task_id": "x", "bogus": 1}, "invalid_arguments"},
		{"fleet_list_tasks", map[string]any{"limit": "ten"}, "invalid_arguments"},
		{"fleet_dispatch_task", map[string]any{"project_id": "p1"}, "invalid_arguments"},
		{"fleet_dispatch_task", map[string]any{"project_id": "p1", "goal": "g", "issue": 3}, "invalid_arguments"},
		{"fleet_get_task", map[string]any{"task_id": "missing"}, "not_found"},
	}
	for _, c := range cases {
		if res, _ := h.call(c.tool, c.args); !isErr(res) || code(res) != c.code {
			t.Errorf("%s %v: want %s, got %v", c.tool, c.args, c.code, res["structuredContent"])
		}
	}
	if resp := h.rpc("tools/call", map[string]any{"name": "nope"}); resp["error"] == nil {
		t.Error("unknown tool should be a protocol error")
	}
}

func TestUnauthorized(t *testing.T) {
	h := newHarness(t, func(c *Config, _ *fakeFleet) { c.Token = "wrong-token-000" })
	res, text := h.call("fleet_dispatch_task", map[string]any{"project_id": "p1", "goal": "g"})
	if code(res) != "unauthorized" || !strings.Contains(text, "ALICE_API_TOKEN") {
		t.Fatalf("got %v", res)
	}
	if strings.Contains(text, "wrong-token-000") {
		t.Error("token leaked")
	}
}

func TestTimeoutIsNotRetried(t *testing.T) {
	h := newHarness(t, func(c *Config, f *fakeFleet) { c.Timeout = 100 * time.Millisecond; f.delay = 400 * time.Millisecond })
	res, text := h.call("fleet_dispatch_task", map[string]any{"project_id": "p1", "goal": "g"})
	if code(res) != "timeout" || res["structuredContent"].(map[string]any)["outcome_unknown"] != true {
		t.Fatalf("got %v", res)
	}
	if !strings.Contains(text, "not retried") {
		t.Error("error should say the write was not retried")
	}
	time.Sleep(500 * time.Millisecond)
	if n := h.fake.calls("POST /api/fleet/tasks"); n != 1 {
		t.Fatalf("dispatch sent %d times", n)
	}
}

func TestServerErrorNotRetriedAndRedacted(t *testing.T) {
	h := newHarness(t, func(_ *Config, f *fakeFleet) { f.failPost = 500 })
	res, text := h.call("fleet_dispatch_task", map[string]any{"project_id": "p1", "goal": "g"})
	if !isErr(res) {
		t.Fatal("want error")
	}
	raw, _ := json.Marshal(res)
	for _, out := range []string{text, string(raw), h.logs.String()} {
		if strings.Contains(out, testToken) {
			t.Fatalf("token leaked in %q", out)
		}
	}
	if !strings.Contains(text, "[REDACTED]") {
		t.Error("expected redaction marker")
	}
	if n := h.fake.calls("POST"); n != 1 {
		t.Fatalf("posted %d times", n)
	}
}

func TestTokenNotAnArgumentAndUnreachable(t *testing.T) {
	h := newHarness(t, nil)
	if res, _ := h.call("fleet_list_projects", map[string]any{"token": testToken}); code(res) != "invalid_arguments" {
		t.Error("a token argument must be refused")
	}
	dead := New(Config{BaseURL: "http://127.0.0.1:1", Token: testToken, Timeout: time.Second})
	res := dead.call(context.Background(), dead.byName["fleet_list_projects"], nil)
	if code(res) != "unreachable" {
		t.Fatalf("got %v", res)
	}
	if !strings.Contains(fmt.Sprint(res), "ALICE_URL") {
		t.Error("error should point at ALICE_URL")
	}
}

func TestParseErrorAndNotification(t *testing.T) {
	h := newHarness(t, nil)
	var out bytes.Buffer
	in := "not json\n" + `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
	_ = h.srv.Serve(context.Background(), strings.NewReader(in), &out)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "-32700") {
		t.Fatalf("got %q", out.String())
	}
}
