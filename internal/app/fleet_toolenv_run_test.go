package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

// useProjectTools sets tools for the test project on both the agent and the
// verifier, through the same function NewFleetService wires.
func useProjectTools(e *webFleetEnv, tools map[string]FleetProjectToolsConfig) {
	envs := fleet.NewEnvironments(func(ctx context.Context, p fleet.Project, t fleet.Task, base []string) ([]string, error) {
		return projectEnvironment(tools, ctx, p, t, base)
	})
	e.svc.Runner.Environments = envs
	e.svc.Scheduler.Verifier.Environments = envs
}

func runToolTask(t *testing.T, e *webFleetEnv, agentScript string, verify string) fleet.Task {
	t.Helper()
	ctx := context.Background()
	for _, pair := range [][2]string{
		{"GIT_AUTHOR_NAME", "Fleet Test"}, {"GIT_AUTHOR_EMAIL", "fleet@example.test"},
		{"GIT_COMMITTER_NAME", "Fleet Test"}, {"GIT_COMMITTER_EMAIL", "fleet@example.test"},
	} {
		t.Setenv(pair[0], pair[1])
	}
	body, _ := json.Marshal(map[string]any{"verify_commands": []string{verify}, "trust_mode": "local-only", "max_concurrent": 1,
		"default_branch": gitDefaultBranch(t, e.project.RepoPath), "branch_prefix": "alice/"})
	if code, out := e.call(http.MethodPut, "/api/fleet/projects/"+e.project.ID, string(body), true); code != http.StatusOK {
		t.Fatalf("update project: %d %v", code, out)
	}
	agent := filepath.Join(t.TempDir(), "agent")
	script := "#!/bin/sh\nset -u\n" + agentScript + "\n" +
		`printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}'` + "\n" +
		`printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"tools"}'` + "\n"
	if err := os.WriteFile(agent, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	e.svc.Runner.Binary = agent
	code, dispatched := e.call(http.MethodPost, "/api/fleet/tasks", `{"project_id":"`+e.project.ID+`","goal":"use the tool","shape":"ship"}`, true)
	if code != http.StatusOK {
		t.Fatalf("dispatch: %d %v", code, dispatched)
	}
	if _, err := e.svc.Scheduler.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.svc.Scheduler.Wait()
	task, err := e.svc.Store.GetTask(ctx, dispatched["id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func gitDefaultBranch(t *testing.T, repo string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestFleetWiresOneEnvironmentsValueOnAgentAndVerifier(t *testing.T) {
	e := newWebFleetEnv(t)
	if e.svc.Runner.Environments == nil || e.svc.Scheduler.Verifier.Environments != e.svc.Runner.Environments {
		t.Fatal("the runner and the verifier must share one Environments value")
	}
}

// A tool reachable only through the configured path is run by the agent and
// by the verify command, though the service PATH lacks it.
func TestFleetAgentAndVerifySeeToolOnlyAtConfiguredPath(t *testing.T) {
	e := newWebFleetEnv(t)
	app := filepath.Join(t.TempDir(), "Godot.app", "Contents", "MacOS")
	fakeTool(t, app, "godot", `echo "4.6.1.stable.official.fake"`, 0o755)
	t.Setenv("PATH", "/usr/bin:/bin")
	if _, err := exec.LookPath("godot"); err == nil {
		t.Fatal("godot must not be on PATH for this test")
	}
	tools := map[string]FleetProjectToolsConfig{e.project.ID: {
		Env:   map[string]string{"GODOT_SECRET_TOKEN": "tok-9f8e7d6c5b4a"},
		Tools: []FleetToolSpec{{Name: "godot", Required: true, KnownPaths: []string{filepath.Join(app, "godot")}, MinVersion: "4.6"}},
	}}
	e.svc.Config.ProjectTools = tools
	useProjectTools(e, tools)

	task := runToolTask(t, e,
		`godot --version > agent_saw_godot.txt`,
		`test "$(godot --version)" = "4.6.1.stable.official.fake" && test "$(cat agent_saw_godot.txt)" = "4.6.1.stable.official.fake"`)
	if task.Status != fleet.StatusReviewReady {
		t.Fatalf("task = %s (%s); agent or verify could not run the tool", task.Status, task.StatusReason)
	}
	events, err := e.svc.Store.ListEvents(context.Background(), task.ID, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	var purposes []string
	for _, ev := range events {
		if ev.Type == fleet.EventEnvironment {
			var p map[string]any
			_ = json.Unmarshal(ev.Payload, &p)
			if p["applied"] != true {
				t.Errorf("environment event not applied: %s", ev.Payload)
			}
			if strings.Contains(string(ev.Payload), app) {
				t.Errorf("event holds a value: %s", ev.Payload)
			}
			purposes = append(purposes, p["for"].(string))
		}
	}
	if strings.Join(purposes, ",") != "agent,verify" {
		t.Fatalf("environment events = %v", purposes)
	}

	// The task page shows what was true at dispatch and what the run got,
	// apart from the tools as they are now, and never a value.
	code, reply := e.call(http.MethodGet, "/api/fleet/tasks/"+task.ID+"/tools", "", false)
	if code != http.StatusOK {
		t.Fatalf("task tools: %d %v", code, reply)
	}
	snap, _ := reply["snapshot"].(map[string]any)
	if snap == nil || len(snap["tools"].([]any)) != 1 || snap["tools"].([]any)[0].(map[string]any)["status"] != "known_path_only" {
		t.Fatalf("snapshot = %v", reply["snapshot"])
	}
	if envs, _ := reply["environments"].([]any); len(envs) != 2 {
		t.Fatalf("environments = %v", reply["environments"])
	}
	if reply["verification_source"] != "fleet" {
		t.Fatalf("verification_source = %v", reply["verification_source"])
	}
	raw, _ := json.Marshal(reply)
	if strings.Contains(string(raw), "tok-9f8e7d6c5b4a") {
		t.Fatalf("reply leaks an env value: %s", raw)
	}
}

// Without the settings the tool is invisible to both, as before.
func TestFleetWithoutToolSettingsBehavesAsBefore(t *testing.T) {
	e := newWebFleetEnv(t)
	app := t.TempDir()
	fakeTool(t, app, "godot", `echo 1.0`, 0o755)
	t.Setenv("PATH", "/usr/bin:/bin")
	useProjectTools(e, nil)
	task := runToolTask(t, e, `godot --version > /dev/null 2>&1 || echo missing > agent_missing.txt`, `! command -v godot`)
	if task.Status != fleet.StatusReviewReady {
		t.Fatalf("task = %s (%s)", task.Status, task.StatusReason)
	}
}

// A required tool that vanished stops the task, and the reason names the
// tool but carries no variable value.
func TestFleetRunFailsWithoutLeakingValuesWhenRequiredToolIsGone(t *testing.T) {
	e := newWebFleetEnv(t)
	const secret = "hunter2-very-secret"
	t.Setenv("MY_SECRET", secret)
	useProjectTools(e, map[string]FleetProjectToolsConfig{e.project.ID: {
		Env:   map[string]string{"API_TOKEN": "${MY_SECRET}"},
		Tools: []FleetToolSpec{{Name: "vanished-tool", Required: true, KnownPaths: []string{"/nonexistent/vanished-tool"}}},
	}})
	task := runToolTask(t, e, `touch agent_ran.txt`, `true`)
	if task.Status == fleet.StatusReviewReady || task.Status == fleet.StatusDone {
		t.Fatalf("task = %s, want it stopped", task.Status)
	}
	if !strings.Contains(task.StatusReason, "vanished-tool") || strings.Contains(task.StatusReason, secret) {
		t.Fatalf("reason = %q", task.StatusReason)
	}
	if _, err := os.Stat(filepath.Join(task.WorktreePath, "agent_ran.txt")); err == nil {
		t.Fatal("the agent started without its environment")
	}
}

// The base is alice's own environment: the function adds only what the
// project declares, and never a variable the project did not name.
func TestProjectEnvironmentDoesNotWidenBase(t *testing.T) {
	base := []string{"PATH=/usr/bin:/bin", "HOME=/h", "ONLY_HOST=1"}
	tools := map[string]FleetProjectToolsConfig{"p": {PathPrepend: []string{"/opt/x"}, Env: map[string]string{"GODOT_DIR": "/g"}}}
	got, err := projectEnvironment(tools, context.Background(), fleet.Project{ID: "p"}, fleet.Task{}, append([]string{}, base...))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	if m["ONLY_HOST"] != "1" || m["GODOT_DIR"] != "/g" || !strings.HasPrefix(m["PATH"], "/opt/x:") || len(m) != 4 {
		t.Fatalf("env = %v", m)
	}
	same, err := projectEnvironment(tools, context.Background(), fleet.Project{ID: "other"}, fleet.Task{}, base)
	if err != nil || strings.Join(same, ",") != strings.Join(base, ",") {
		t.Fatalf("unconfigured project must get base unchanged: %v %v", same, err)
	}
	if _, err := projectEnvironment(map[string]FleetProjectToolsConfig{"p": {Env: map[string]string{"PATH": "/x"}}}, context.Background(), fleet.Project{ID: "p"}, fleet.Task{}, base); err == nil {
		t.Fatal("PATH override accepted")
	}
}
