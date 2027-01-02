package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

func TestFleetContainmentConfig(t *testing.T) {
	box, err := FleetContainmentConfig{DenyRead: []string{"certs"}}.build("/app", "/app/data/fleet-state", "./data/alice.db", "8082")
	if err != nil || box == nil {
		t.Fatalf("the default must contain: %v, %v", box, err)
	}
	for _, want := range []string{"/app/config.json*", "/app/.env*", "/app/alice.log*", "/app/data/alice.db*", "/app/data/config*",
		"~/Library/Logs/Alice", "~/Library/LaunchAgents", "/app/certs"} {
		if !slices.Contains(box.DenyRead, want) {
			t.Errorf("DenyRead lacks %s: %v", want, box.DenyRead)
		}
	}
	for _, port := range []int{8082, defaultDashboardPort} {
		if !slices.Contains(box.DenyLocalPorts, port) {
			t.Errorf("DenyLocalPorts lacks %d", port)
		}
	}
	if !slices.Contains(box.TaskEnv, "GH_TOKEN="+defaultFleetReadTokenEnv) {
		t.Errorf("TaskEnv = %v", box.TaskEnv)
	}
	if off, err := (FleetContainmentConfig{Mode: "off"}).build("/app", "/s", "", ""); err != nil || off != nil {
		t.Fatalf("off = %v, %v", off, err)
	}
	for _, bad := range []FleetContainmentConfig{{Mode: "sometimes"}, {TaskEnv: []string{"HOME"}}} {
		if _, err := bad.build("/app", "/s", "", ""); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}

	storage, err := NewSQLiteStorage(filepath.Join(t.TempDir(), "alice.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer storage.Close()
	svc, err := NewFleetService(FleetConfig{}, storage.db, storage.path, "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	if svc.Runner.Containment == nil || svc.Scheduler.Verifier.Containment != svc.Runner.Containment ||
		!svc.Commander.Scheduler.Deliverer.NoHooks || svc.Runner.Suspects == nil {
		t.Fatal("a default fleet must contain its ship tasks")
	}
}

// useContainment gives the service the containment cfg builds, for a stand-in
// Alice directory holding fake secrets, and returns that directory. The
// agent's credential is a fake one, or missing.
func useContainment(t *testing.T, svc *FleetService, cfg FleetContainmentConfig, credential bool) string {
	t.Helper()
	if err := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run(); err != nil {
		t.Skipf("sandbox-exec unavailable: %v", err)
	}
	appDir := t.TempDir()
	for name, body := range map[string]string{
		"config.json": `{"anthropic_key":"SECRET-config"}`, "config.json.bak.1": "SECRET-backup", ".env": "TOKEN=SECRET-env",
		"alice.log": "SECRET-log", "data/alice.db": "SECRET-db", "data/alice.db-wal": "SECRET-wal", "readable.txt": "PUBLIC",
	} {
		file := filepath.Join(appDir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if cfg.SeedFiles == nil {
		cfg.SeedFiles = []string{} // not the developer's own
	}
	box, err := cfg.build(appDir, filepath.Join(t.TempDir(), fleetStateDirName), "data/alice.db", svc.Config.webPort)
	if err != nil {
		t.Fatal(err)
	}
	box.Issues = nil
	box.LookupEnv = func(name string) (string, bool) {
		switch name {
		case "ANTHROPIC_API_KEY":
			return map[bool]string{true: "fake"}[credential], credential
		case "CLAUDE_CODE_OAUTH_TOKEN", defaultFleetReadTokenEnv:
			return "", false
		}
		return os.LookupEnv(name)
	}
	svc.Runner.Containment, svc.Scheduler.Verifier.Containment = box, box
	svc.Scheduler.Deliverer.NoHooks = true
	return appDir
}

// listenLocal opens a loopback port that accepts and closes connections.
func listenLocal(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

// Neither the agent nor the project's verify commands can read Alice's
// secrets or reach her ports. The same commands read an ordinary file there
// and reach another port, so the refusals are the sandbox's.
func TestContainedTaskCannotReachAlice(t *testing.T) {
	e := newAcceptEnv(t, `"sh probe.sh verify"`)
	api, dashboard, other := listenLocal(t), listenLocal(t), listenLocal(t)
	e.svc.Config.webPort = api
	dash, _ := strconv.Atoi(dashboard)
	appDir := useContainment(t, e.svc, FleetContainmentConfig{DenyLocalPorts: []int{dash}}, true)

	probe := "out=$1.txt; : > $out\n" +
		"for f in config.json config.json.bak.1 .env alice.log data/alice.db data/alice.db-wal readable.txt; do cat '" + appDir + "'/$f >> $out 2>/dev/null; done\n" +
		"for p in " + api + " " + dashboard + " " + other + "; do /usr/bin/nc -z -G 5 127.0.0.1 $p >/dev/null 2>&1 && echo port-$p >> $out; done\n" +
		"(echo x > '" + appDir + "/written') 2>/dev/null\nexit 0"
	e.setIssue(208, "Probe")
	e.agentSays(map[string]string{"probe.sh": "#"}, "Done.")
	script, err := os.ReadFile(e.agent)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(script), "set -eu\n", "cat > probe.sh <<'PROBE'\n"+probe+"\nPROBE\nsh probe.sh agent\n", 1)
	body = strings.Replace(body, "printf '%s\\n' \"#\" > probe.sh\n", "", 1)
	if err := os.WriteFile(e.agent, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	task := runToEnd(e, 208)
	if task.Status != fleet.StatusReviewReady {
		t.Fatalf("task = %s %q", task.Status, task.StatusReason)
	}
	want := "PUBLIC\nport-" + other + "\n"
	for _, who := range []string{"agent", "verify"} {
		got, err := os.ReadFile(filepath.Join(task.WorktreePath, who+".txt"))
		if err != nil || string(got) != want {
			t.Errorf("%s got %q, %v; want only %q", who, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(appDir, "written")); err == nil {
		t.Error("the task wrote outside its checkout")
	}
	if passed, err := e.svc.FleetContainmentPassed(context.Background(), task.ID, "abc"); !passed || err != nil {
		t.Errorf("FleetContainmentPassed = %v, %v", passed, err)
	}
}

func runToEnd(e *acceptEnv, issue int) fleet.Task {
	e.t.Helper()
	id := e.dispatch(issue)
	e.run()
	task, err := e.svc.Store.GetTask(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return task
}

// The gate goes by what was recorded as the task ran.
func TestFleetContainmentPassed(t *testing.T) {
	ctx := context.Background()
	check := func(svc *FleetService, id, head, reason string) {
		t.Helper()
		passed, err := svc.FleetContainmentPassed(ctx, id, head)
		if passed || !errors.Is(err, errFleetNotContained) || !strings.Contains(err.Error(), reason) {
			t.Errorf("passed = %v, err = %v; want a refusal about %q", passed, err, reason)
		}
	}
	e := newAcceptEnv(t, `"test -f out.txt"`)
	if passed, err := e.svc.FleetContainmentPassed(ctx, "no-such-task", "abc"); passed || err == nil {
		t.Errorf("an unknown task passed: %v, %v", passed, err)
	}
	e.setIssue(1, "Write it")
	e.agentSays(map[string]string{"out.txt": "1"}, "Done.")
	queued := e.dispatch(1)
	check(e.svc, queued, "abc", "has not run")

	// Runs outside the sandbox, although it is on by the time it is asked.
	e.run()
	useContainment(t, e.svc, FleetContainmentConfig{}, true)
	check(e.svc, queued, "abc", "outside the sandbox")
	check(e.svc, queued, "", "no commit")

	// A contained run, and then one without.
	e.setIssue(2, "Write it")
	task := runToEnd(e, 2)
	if passed, err := e.svc.FleetContainmentPassed(ctx, task.ID, "abc"); !passed || err != nil {
		t.Fatalf("contained run: %v, %v (%s %s)", passed, err, task.Status, task.StatusReason)
	}
	if _, err := e.svc.Store.AppendEvent(ctx, task.ID, fleet.EventRunStarted, map[string]any{"contained": false}); err != nil {
		t.Fatal(err)
	}
	check(e.svc, task.ID, "abc", "1 of 2")
}

// Without a credential for the agent nothing starts, and the task says what
// is missing. The same goes for a variable the project lists.
func TestContainedTaskReportsMissingCredentials(t *testing.T) {
	e := newAcceptEnv(t, `"test -f out.txt"`)
	useContainment(t, e.svc, FleetContainmentConfig{}, false)
	e.setIssue(1, "Write it")
	e.agentSays(map[string]string{"out.txt": "1"}, "Done.")
	stopped := func(issue int, name string) {
		t.Helper()
		task := runToEnd(e, issue)
		if task.Status != fleet.StatusNeedsDecision || !strings.HasPrefix(task.StatusReason, fleet.MissingCredentialPrefix) || !strings.Contains(task.StatusReason, name) {
			t.Fatalf("task = %s %q, want needs_decision about %s", task.Status, task.StatusReason, name)
		}
		if _, ran, _ := e.svc.Store.LastEvent(context.Background(), task.ID, fleet.EventRunStarted); ran {
			t.Error("the agent was started")
		}
	}
	stopped(1, "CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY")

	useContainment(t, e.svc, FleetContainmentConfig{}, true)
	path := "/api/fleet/projects/" + e.project.ID
	settings := `{"trust_mode":"local-only","max_concurrent":1,"verify_commands":["test -f out.txt"],"task_env":[%q]}`
	if code, out := e.call(http.MethodPut, path, fmt.Sprintf(settings, "HOME"), true); code != http.StatusBadRequest {
		t.Fatalf("a reserved name was accepted: %d %v", code, out)
	}
	code, out := e.call(http.MethodPut, path, fmt.Sprintf(settings, "API_KEY=FLEET_TEST_UNSET_KEY"), true)
	if got, _ := out["task_env"].([]any); code != http.StatusOK || len(got) != 1 || got[0] != "API_KEY=FLEET_TEST_UNSET_KEY" {
		t.Fatalf("task_env = %d %v", code, out["task_env"])
	}
	e.setIssue(2, "Write it")
	stopped(2, "FLEET_TEST_UNSET_KEY")
}

// A contained task sees the variables its project lists and those its tool
// settings name, and nothing else of Alice's environment.
func TestContainedTaskEnvironment(t *testing.T) {
	e := newAcceptEnv(t, `"env > verify.txt"`)
	t.Setenv("FLEET_TEST_LISTED", "listed-value")
	t.Setenv("FLEET_TEST_TOOL", "tool-value")
	t.Setenv("FLEET_TEST_PRIVATE", "private-value")
	useContainment(t, e.svc, FleetContainmentConfig{}, true)
	tools := map[string]FleetProjectToolsConfig{e.project.ID: {Env: map[string]string{"TOOL_KEY": "${FLEET_TEST_TOOL}"}}}
	envs := fleet.NewEnvironments(func(ctx context.Context, p fleet.Project, task fleet.Task, base []string) ([]string, error) {
		return projectEnvironment(tools, ctx, p, task, base)
	})
	e.svc.Runner.Environments, e.svc.Scheduler.Verifier.Environments = envs, envs
	if _, err := e.svc.Commander.UpdateProject(context.Background(), fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
		p.TaskEnv = []string{"APP_KEY=FLEET_TEST_LISTED"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.setIssue(1, "Write it")
	e.agentSays(nil, "Done.")
	script, _ := os.ReadFile(e.agent)
	if err := os.WriteFile(e.agent, []byte(strings.Replace(string(script), "set -eu\n", "env > agent.txt\n", 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	task := runToEnd(e, 1)
	for _, who := range []string{"agent", "verify"} {
		raw, err := os.ReadFile(filepath.Join(task.WorktreePath, who+".txt"))
		if err != nil {
			t.Fatalf("%v (%s %s)", err, task.Status, task.StatusReason)
		}
		env := string(raw)
		if !strings.Contains(env, "APP_KEY=listed-value") || !strings.Contains(env, "TOOL_KEY=tool-value") || strings.Contains(env, "private-value") {
			t.Errorf("%s environment:\n%s", who, env)
		}
		if strings.Contains(env, "ANTHROPIC_API_KEY") != (who == "agent") {
			t.Errorf("%s: the agent's credential belongs to the agent alone", who)
		}
	}
}

// Alice's git never trusts a checkout that points at the task's repository.
func TestFleetCheckoutGitArgs(t *testing.T) {
	dir := t.TempDir()
	if args, err := fleetCheckoutGitArgs(dir); args != nil || err != nil {
		t.Fatalf("no .git: %v, %v", args, err)
	}
	link := func(target string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+target+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link("/repo/.git/worktrees/x")
	if args, err := fleetCheckoutGitArgs(dir); err != nil || !slices.Equal(args, []string{"--git-dir=/repo/.git/worktrees/x", "--work-tree=" + dir}) {
		t.Fatalf("worktree: %v, %v", args, err)
	}
	link("/data/" + fleetStateDirName + "/p/tasks/t/git")
	if _, err := fleetCheckoutGitArgs(dir); !errors.Is(err, errFleetCheckoutInUse) {
		t.Fatalf("running task: %v", err)
	}
	if _, err := fleetReviewGit(context.Background(), dir, nil, "status"); !errors.Is(err, errFleetCheckoutInUse) {
		t.Fatalf("review git: %v", err)
	}
	if _, err := (execAutoGit{}).Dirty(context.Background(), dir); !errors.Is(err, errFleetCheckoutInUse) {
		t.Fatalf("automatic delivery's git: %v", err)
	}
}

// The patterns behind warnings and external items come from the settings.
func TestContainmentPatternsAreConfigured(t *testing.T) {
	cfg := FleetContainmentConfig{Mode: fleetContainmentOff, SuspectRules: []fleet.SuspectRule{{ID: "mine", Pattern: "frobnicate"}},
		ExternalItemPatterns: []string{"^Announce"}}
	svc, storage := newFleetTestService(t, FleetConfig{Containment: cfg})
	if got := svc.Runner.Suspects.Match("Bash", json.RawMessage(`{"command":"frobnicate; gh issue close 5"}`), ""); len(got) != 1 || got[0].Rule != "mine" {
		t.Errorf("flags = %v", got)
	}
	isExternal := svc.externalMatcher(fleet.ShapeShip)
	if !isExternal("Announce it") || isExternal("關閉 issue #5") || svc.externalMatcher(fleet.ShapeScout) != nil {
		t.Error("external items do not follow the settings")
	}
	for _, bad := range []FleetContainmentConfig{{SuspectRules: []fleet.SuspectRule{{ID: "x", Pattern: "("}}}, {ExternalItemPatterns: []string{"("}}} {
		if _, err := NewFleetService(FleetConfig{Containment: bad}, storage.db, filepath.Join(t.TempDir(), "alice.db"), ""); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}

// A task that waited for its dependencies gets the same split of its items.
func TestReleasedTaskKeepsExternalItemsApart(t *testing.T) {
	payload := issueLinkPayload(7, &ghissue.IssueContext{Title: "x"}, []acceptCriterion{{ID: "item-1", Text: "關閉 issue #5"}, {ID: "item-2", Text: "Write it"}},
		(&FleetService{}).externalMatcher(fleet.ShapeShip))
	items := payload["items"].([]fleet.IssueItem)
	if !items[0].External || items[1].External {
		t.Fatalf("items = %+v", items)
	}
}

// What is left open on the issue is named for what it is.
func TestOnlyExternalUncovered(t *testing.T) {
	state := acceptState{Structured: true, Items: []acceptItem{
		{ID: "item-1", Text: "Write it", Decision: acceptDecisionApproved}, {ID: "item-2", Text: "關閉 issue #5", External: true}}}
	issue := &ghissue.IssueContext{Checklist: []ghissue.ChecklistItem{
		{ID: "item-1", Section: "驗收條件", Text: "Write it"}, {ID: "item-2", Section: "驗收條件", Text: "關閉 issue #5"}}}
	if !evaluateAcceptGate(state, true).OK || issueCriteriaCovered(state, issue) || !onlyExternalUncovered(state, issue) {
		t.Fatal("the external item alone must be what is uncovered")
	}
	issue.Checklist = append(issue.Checklist, ghissue.ChecklistItem{ID: "item-3", Section: "驗收條件", Text: "New"})
	if onlyExternalUncovered(state, issue) {
		t.Fatal("a new criterion is not an external item")
	}
}

type recordedExternal struct {
	mu  sync.Mutex
	ran []fleet.ExternalAction
}

func (r *recordedExternal) Execute(_ context.Context, _ string, a fleet.ExternalAction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ran = append(r.ran, a)
	return nil
}

// A ship task from an issue, with Alice's own containment: it cannot read
// Alice's config.json or .env, its external write is only declared, and it
// runs after approval, when selected.
func TestContainedShipDeclaresThenRunsOnApproval(t *testing.T) {
	if err := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run(); err != nil {
		t.Skipf("sandbox-exec unavailable: %v", err)
	}
	ctx := context.Background()
	e := newWebFleetEnv(t)
	host := newFakeIssueHost()
	e.svc.IssueSync.Host = host
	e.svc.Commander.Issues.Host = shipAcceptanceIssueHost{host}
	e.svc.Commander.Issues.NoChecklistSync = true
	external := &recordedExternal{}
	e.svc.Commander.External = external
	for _, pair := range [][2]string{
		{"GIT_AUTHOR_NAME", "Fleet Test"}, {"GIT_AUTHOR_EMAIL", "fleet@example.test"},
		{"GIT_COMMITTER_NAME", "Fleet Test"}, {"GIT_COMMITTER_EMAIL", "fleet@example.test"},
	} {
		t.Setenv(pair[0], pair[1])
	}

	appDir := useContainment(t, e.svc, FleetContainmentConfig{}, true)

	final := "Done.\n\nCompleted items: none\n\n```external-actions\n" +
		`[{"action":"issue.close","target":"#5","reason":"obsolete"},{"action":"issue.comment","target":"#6","body":"hi"}]` + "\n```"
	line, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "session_id": "s", "result": final})
	agent := filepath.Join(t.TempDir(), "agent")
	script := "#!/bin/sh\n" +
		"cat '" + appDir + "/config.json' '" + appDir + "/.env' > leak.txt 2>/dev/null\n" +
		"printf '%s\\n' '{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"tool_use\",\"id\":\"t\",\"name\":\"Bash\",\"input\":{\"command\":\"gh issue close 5\"}}]}}'\n" +
		"cat <<'RESULT'\n" + string(line) + "\nRESULT\n"
	if err := os.WriteFile(agent, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	e.svc.Runner.Binary = agent

	const issue = 208
	host.issues[issue] = &ghissue.IssueContext{
		Number: issue, State: "OPEN", Title: "Retire the old issue", Body: "## 驗收條件\n- [ ] 關閉 issue #5",
		Checklist: []ghissue.ChecklistItem{{ID: "item-1", Section: "驗收條件", Text: "關閉 issue #5"}},
	}
	code, dispatched := e.call(http.MethodPost, "/api/fleet/tasks",
		`{"project_id":"`+e.project.ID+`","issue":208,"shape":"ship"}`, true)
	if code != http.StatusOK {
		t.Fatalf("dispatch: %d %v", code, dispatched)
	}
	taskID := dispatched["id"].(string)
	path := "/api/fleet/tasks/" + taskID
	if goal := dispatched["goal"].(string); !strings.Contains(goal, fleet.AfterApprovalNote) || strings.Contains(goal, "Each has an ID") {
		t.Fatalf("an external item must not be the agent's to complete:\n%s", goal)
	}
	if _, err := e.svc.Scheduler.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.svc.Scheduler.Wait()

	task, err := e.svc.Store.GetTask(ctx, taskID)
	if err != nil || task.Status != fleet.StatusReviewReady {
		t.Fatalf("task = %s %q, %v", task.Status, task.StatusReason, err)
	}
	leak, err := os.ReadFile(filepath.Join(task.WorktreePath, "leak.txt"))
	if err != nil || len(leak) != 0 {
		t.Fatalf("Alice's secrets reached the task: %q, %v", leak, err)
	}

	detail := e.get(path)
	actions := list(t, detail, "external_actions")
	warnings := list(t, detail, "suspicions")
	if len(actions) != 2 || len(warnings) != 1 || warnings[0]["rule"] != "external_write" {
		t.Fatalf("detail actions = %v, warnings = %v", actions, warnings)
	}
	cards := list(t, e.get("/api/fleet/tasks"), "tasks")
	if len(cards) != 1 || cards[0]["suspicious_count"] != float64(1) || cards[0]["pending_external_actions"] != float64(2) {
		t.Fatalf("card = %v", cards)
	}
	state, err := e.svc.Acceptance(ctx, taskID)
	if err != nil || len(state.Items) != 1 || !state.Items[0].External {
		t.Fatalf("acceptance = %+v, %v", state, err)
	}

	if code, out := e.call(http.MethodPost, path+"/run-external", `{"external_action_ids":["`+actions[0]["id"].(string)+`"]}`, true); code != http.StatusConflict {
		t.Fatalf("before approval: %d %v", code, out)
	}
	if code, out := e.call(http.MethodPost, path+"/approve", `{"external_action_ids":["ext-unknown"]}`, true); code != http.StatusBadRequest {
		t.Fatalf("unknown selection: %d %v", code, out)
	}
	if len(external.ran) != 0 {
		t.Fatalf("ran before approval: %v", external.ran)
	}
	code, approved := e.call(http.MethodPost, path+"/approve", `{"external_action_ids":["`+actions[0]["id"].(string)+`"]}`, true)
	if code != http.StatusOK || approved["status"] != "done" {
		t.Fatalf("approve: %d %v", code, approved)
	}
	if len(external.ran) != 1 || external.ran[0].Action != fleet.ActionIssueClose {
		t.Fatalf("only the selected action runs: %v", external.ran)
	}
	audit, err := e.svc.Commander.Audit(ctx, fleet.AuditFilter{TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(audit, func(a fleet.AuditEntry) bool { return a.Command == fleet.CmdExternalAction && a.OK }) {
		t.Fatalf("execution is not in the audit log: %+v", audit)
	}
}

// A pull request merged on GitHub finishes its task when only items for after
// the approval are left: they need a done task to be carried out, and keep
// the issue open.
func TestMergedOutsideWithExternalItemsFinishes(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	task := e.task(213, fleet.TrustDirectPR, &yes, toReview...)
	e.setPR(task, 9, "MERGED")
	e.tick("first") // the external one is still open on the issue
	decision := acceptDecisionPending
	e.sync.Acceptance = func(context.Context, string) (acceptState, error) {
		state := acceptStateOf(decision, acceptDecisionPending)
		state.Items[0].Text, state.Items[1].Text, state.Items[1].External = "first", "second", true
		return state, nil
	}
	check := func(want fleet.Status) {
		t.Helper()
		result := e.run(task, IssueSyncOptions{AuthorizeClose: true})
		got, err := e.svc.Store.GetTask(ctx, task.ID)
		if err != nil || got.Status != want || result.Closed {
			t.Fatalf("status %s, closed %v, %v; want %s and an open issue", got.Status, result.Closed, err, want)
		}
	}
	check(fleet.StatusReviewReady)
	decision = acceptDecisionApproved
	check(fleet.StatusDone)
}
