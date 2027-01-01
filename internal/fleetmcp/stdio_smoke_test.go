package fleetmcp

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestStdioSmoke builds the real alice-mcp binary and talks to it over
// stdin/stdout against a fake Fleet, so no real project is ever touched.
// Run it with: make mcp-smoke
func TestStdioSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a binary")
	}
	h := newHarness(t, nil)
	bin := filepath.Join(t.TempDir(), "alice-mcp")
	build := exec.Command("go", "build", "-o", bin, "claude-tg-agent/cmd/alice-mcp")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "ALICE_URL="+h.srv.cfg.BaseURL, "ALICE_API_TOKEN="+testToken, "ALICE_MCP_ALLOW_WRITE=")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	reader := bufio.NewReader(stdout)
	ask := func(line string) map[string]any {
		t.Helper()
		if _, err := stdin.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
		done := make(chan string, 1)
		go func() { s, _ := reader.ReadString('\n'); done <- s }()
		select {
		case s := <-done:
			var m map[string]any
			if err := json.Unmarshal([]byte(s), &m); err != nil {
				t.Fatalf("reply %q: %v", s, err)
			}
			return m
		case <-time.After(20 * time.Second):
			t.Fatal("no reply")
			return nil
		}
	}
	if r := ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`); r["result"] == nil {
		t.Fatalf("initialize: %v", r)
	}
	if _, err := stdin.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if r := ask(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); len(r["result"].(map[string]any)["tools"].([]any)) < 10 {
		t.Fatalf("tools/list: %v", r)
	}
	r := ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"fleet_list_projects","arguments":{}}}`)
	if isErr(r["result"].(map[string]any)) {
		t.Fatalf("list projects: %v", r)
	}
	r = ask(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"fleet_dispatch_task","arguments":{"project_id":"p1","goal":"x"}}}`)
	if code(r["result"].(map[string]any)) != "read_only" {
		t.Fatalf("default mode must be read-only: %v", r)
	}
	if h.fake.calls("POST") != 0 {
		t.Error("smoke test dispatched work")
	}
	// Stop the child so its stderr copy has finished before it is read.
	_ = stdin.Close()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if strings.Contains(stderr.String(), testToken) {
		t.Error("token on stderr")
	}
}
