package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

// No test here reads or needs a real credential: whether one is set comes
// from a fake environment, and its value must never show up in a report.

const fakeCredential = "FAKE-credential-value"

// readyInput is an upgrade with an unchanged configuration on a machine whose
// sandbox works. env is the whole environment of the service.
func readyInput(t *testing.T, cfg FleetContainmentConfig, env map[string]string, projects ...fleet.Project) readinessInput {
	t.Helper()
	box, err := cfg.build(t.TempDir(), filepath.Join(t.TempDir(), fleetStateDirName), "data/alice.db", "8082")
	if box != nil {
		box.LookupEnv = func(name string) (string, bool) { v, ok := env[name]; return v, ok }
		box.Home = "/Users/someone"
	}
	return readinessInput{Config: cfg, Box: box, BuildErr: err, Projects: projects,
		Sandbox: func(context.Context) (string, error) { return "", nil }}
}

func findingCodes(r FleetReadiness, project string) []string {
	out := []string{}
	for _, f := range r.Findings {
		if f.Project == project {
			out = append(out, f.Severity+":"+f.Code)
		}
	}
	return out
}

func TestReadinessOfUnchangedConfiguration(t *testing.T) {
	ctx := context.Background()
	app := fleet.Project{ID: "app", VerifyCommands: []string{"go vet ./...", "go test ./..."}}

	r := checkFleetReadiness(ctx, readyInput(t, FleetContainmentConfig{}, nil, app))
	if r.Ready || r.Mode != fleetContainmentSandbox || !slices.Equal(findingCodes(r, ""), []string{"blocker:agent_credential", "info:default_mode", "info:github_read_token"}) {
		t.Fatalf("nothing set: %+v", r)
	}
	if got := r.Findings[0].Names; !slices.Equal(got, fleet.DefaultAgentEnv) {
		t.Fatalf("names = %v", got)
	}

	// An empty value is as good as none.
	if r = checkFleetReadiness(ctx, readyInput(t, FleetContainmentConfig{}, map[string]string{"ANTHROPIC_API_KEY": ""}, app)); r.Ready {
		t.Fatal("an empty credential was accepted")
	}

	r = checkFleetReadiness(ctx, readyInput(t, FleetContainmentConfig{}, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": fakeCredential}, app))
	if raw, _ := json.Marshal(r); !r.Ready || len(findingCodes(r, "app")) != 0 || bytes.Contains(raw, []byte(fakeCredential)) {
		t.Fatalf("with a credential: %s", raw)
	}

	// A renamed credential is looked up, and reported, by its host name.
	renamed := FleetContainmentConfig{AgentEnv: []string{"ANTHROPIC_API_KEY=ALICE_AGENT_KEY"}}
	if r = checkFleetReadiness(ctx, readyInput(t, renamed, map[string]string{"ANTHROPIC_API_KEY": fakeCredential}, app)); r.Ready || r.Findings[0].Names[0] != "ALICE_AGENT_KEY" {
		t.Fatalf("renamed: %+v", r)
	}
}

func TestReadinessGlobalProblems(t *testing.T) {
	ctx := context.Background()
	with := map[string]string{"ANTHROPIC_API_KEY": fakeCredential}

	in := readyInput(t, FleetContainmentConfig{}, with)
	in.Sandbox = func(context.Context) (string, error) { return readyCodeSandbox, errors.New("Operation not permitted") }
	if r := checkFleetReadiness(ctx, in); r.Ready || r.Findings[0].Code != readyCodeSandbox {
		t.Errorf("sandbox: %+v", r)
	}
	for name, cfg := range map[string]FleetContainmentConfig{
		"mode": {Mode: "sandbx"}, "env": {TaskEnv: []string{"not valid"}},
		"rule": {VerifyRules: []FleetVerifyRule{{ID: "x", Pattern: "("}}},
	} {
		if r := checkFleetReadiness(ctx, readyInput(t, cfg, with)); r.Ready || r.Findings[0].Code != readyCodeInvalidConfig || r.Findings[0].Detail == "" {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// Turned off by the owner: said, not judged, and not called contained.
	r := checkFleetReadiness(ctx, readyInput(t, FleetContainmentConfig{Mode: "off"}, nil, fleet.Project{ID: "app", TaskEnv: []string{"X"}}))
	if !r.Ready || r.Mode != fleetContainmentOff || !slices.Equal(findingCodes(r, ""), []string{"info:mode_off"}) {
		t.Errorf("off: %+v", r)
	}
}

func TestReadinessPerProjectCredentials(t *testing.T) {
	plain := fleet.Project{ID: "plain"}
	own := fleet.Project{ID: "own"}
	needs := fleet.Project{ID: "needs", TaskEnv: []string{"API_KEY=APP_TEST_KEY", "SET_KEY"}}
	in := readyInput(t, FleetContainmentConfig{}, map[string]string{"SET_KEY": fakeCredential}, plain, own, needs)
	in.Tools = map[string]FleetProjectToolsConfig{"own": {Env: map[string]string{"ANTHROPIC_API_KEY": fakeCredential}}}
	r := checkFleetReadiness(context.Background(), in)
	if got := findingCodes(r, "plain"); !slices.Equal(got, []string{"blocker:agent_credential"}) {
		t.Errorf("plain: %v", got)
	}
	if got := findingCodes(r, "own"); len(got) != 0 {
		t.Errorf("a project with its own credential: %v", got)
	}
	if got := findingCodes(r, "needs"); !slices.Equal(got, []string{"blocker:agent_credential", "blocker:task_env"}) {
		t.Errorf("needs: %v", got)
	}
	for _, f := range r.Findings {
		if f.Code == readyCodeTaskEnv && !slices.Equal(f.Names, []string{"APP_TEST_KEY"}) {
			t.Errorf("task_env names = %v", f.Names)
		}
	}
}

func TestReadinessVerifyCommands(t *testing.T) {
	repo := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		file := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("tools/test.sh", "#!/bin/sh\n# godot --headless is what this runs\n\"$GODOT\" --headless --path . -s t.gd\n")
	write("tools/comment.sh", "#!/bin/sh\n# docker run x\ngo test ./...\n")
	write("tools/home.sh", "#!/bin/sh\nexport HOME=\"$TMPDIR\"\ngodot --headless --path .\n")
	outside := filepath.Join(t.TempDir(), "outside.sh")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\ndocker run x\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "tools/link.sh")); err != nil {
		t.Fatal(err)
	}

	const mac = "/Applications/Godot.app/Contents/MacOS/Godot"
	for _, c := range []struct {
		command string
		want    []string
	}{
		{"go build ./... && go test ./...", nil},
		{"npm ci && npm test", nil},
		{"uv sync && uv run pytest", nil},
		{"npx playwright test", nil},
		{"npx playwright install chromium && npx playwright test", []string{"playwright_install"}},
		{mac + " --headless --path . --script t.gd", []string{"godot_user_dir"}},
		{"godot --headless --path .", []string{"godot_user_dir"}},
		{`HOME="$TMPDIR" ` + mac + " --headless --path . --script t.gd", nil},
		{"godot --version", nil},
		{"cd games/godot && make test", nil},
		{`HOME="$TMPDIR" godot --headless --export-release Web out/index.html`, []string{"godot_export"}},
		{"./tools/test.sh", []string{"godot_user_dir"}},
		{`HOME="$TMPDIR" ./tools/test.sh`, nil},
		{"sh tools/home.sh", nil},
		{"./tools/comment.sh", nil},
		{"./tools/link.sh", nil}, // not opened
		{"docker compose run test", []string{"docker"}},
		{"go test ./... && pgrep -f server", []string{"host_process"}},
		{"gh pr view 1", []string{"remote_write"}},
		{"curl -fsS http://localhost:8082/api/health/live", []string{readyCodeDeniedPort}},
		{"curl -fsS http://localhost:18082/", nil},
		{`cat "$HOME/.ssh/known_hosts"`, []string{readyCodeDeniedPath}},
		{`ls /Users/someone/Library/Application\ Support/Godot`, []string{readyCodeDeniedPath}},
		{"cat ~/.config/git/ignore ~/.sshx", nil},
	} {
		p := fleet.Project{ID: "p", RepoPath: repo, VerifyCommands: []string{c.command}}
		r := checkFleetReadiness(context.Background(), readyInput(t, FleetContainmentConfig{}, map[string]string{"ANTHROPIC_API_KEY": fakeCredential}, p))
		var got []string
		for _, f := range r.Findings {
			if f.Project == "p" {
				got = append(got, f.Code)
				if f.Severity != readinessWarning {
					t.Errorf("%s: a prediction must not be a %s", c.command, f.Severity)
				}
			}
		}
		if !slices.Equal(got, c.want) || !r.Ready {
			t.Errorf("%s: %v, want %v", c.command, got, c.want)
		}
	}

	// A Godot project that hides how it starts the engine.
	write("project.godot", "")
	p := fleet.Project{ID: "p", RepoPath: repo, VerifyCommands: []string{"make test TOKEN=abcdef"}}
	r := checkFleetReadiness(context.Background(), readyInput(t, FleetContainmentConfig{}, nil, p))
	if got := findingCodes(r, "p"); !slices.Equal(got, []string{"warning:godot_indirect"}) {
		t.Errorf("indirect: %v", got)
	}
	if raw, _ := json.Marshal(r); strings.Contains(string(raw), "abcdef") {
		t.Errorf("a secret in a verify command was repeated: %s", raw)
	}

	// The patterns are the owner's to replace.
	cfg := FleetContainmentConfig{VerifyRules: []FleetVerifyRule{{ID: "house_rule", Pattern: `\bmake\b`}}}
	r = checkFleetReadiness(context.Background(), readyInput(t, cfg, nil, fleet.Project{ID: "p", VerifyCommands: []string{"make", "godot --headless"}}))
	if got := findingCodes(r, "p"); !slices.Equal(got, []string{"warning:house_rule"}) {
		t.Errorf("configured rules: %v", got)
	}
}

func TestReadinessWords(t *testing.T) {
	messages, err := newBundledI18nManager("zh-TW")
	if err != nil {
		t.Fatal(err)
	}
	codes := []string{readyCodeOff, readyCodeDefault, readyCodeInvalidConfig, readyCodePlatform, readyCodeSandbox, readyCodeAgent, readyCodeTaskEnv,
		readyCodeReadToken, readyCodeGodotIndirect, readyCodeDeniedPath, readyCodeDeniedPort, readyCodeNoDatabase}
	for _, lang := range []string{"zh-TW", "en"} {
		bundle := messages.languages[lang].Messages
		for _, code := range codes {
			if bundle["fleet_readiness_"+code] == "" {
				t.Errorf("%s: no text for %s", lang, code)
			}
		}
		for _, rule := range defaultFleetVerifyRules {
			if bundle["fleet_readiness_rule_"+rule.ID] == "" {
				t.Errorf("%s: no text for rule %s", lang, rule.ID)
			}
		}
		for _, key := range []string{"fleet_batch_reason_" + reasonNotReady, "fleet_card_wait_" + dependencyNotReady} {
			if bundle[key] == "" {
				t.Errorf("%s: no text for %s", lang, key)
			}
		}
		loc := func(key string) string { return messages.GetMessage(lang, key, nil) }
		p := fleet.Project{ID: "game", VerifyCommands: []string{"godot --headless", "make"}, TaskEnv: []string{"APP_KEY"}}
		in := readyInput(t, FleetContainmentConfig{VerifyRules: append([]FleetVerifyRule{{ID: "house_rule", Pattern: "make"}}, defaultFleetVerifyRules...)}, nil, p)
		in.Tasks = FleetReadinessTasks{Queued: 3}
		r := checkFleetReadiness(context.Background(), in)
		text := r.text(loc, 0)
		for _, want := range []string{"CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY", "APP_KEY", "[game]", "godot --headless", "house_rule", "3"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: %q is missing from\n%s", lang, want, text)
			}
		}
		if strings.Contains(text, "fleet_readiness_") || strings.ContainsAny(text, "{}") {
			t.Errorf("%s: unfinished text:\n%s", lang, text)
		}
		if short := r.text(loc, 600); len([]rune(short)) > 700 {
			t.Errorf("%s: %d characters", lang, len([]rune(short)))
		}
	}
}

// The command runs beside the version being replaced: an old database without
// the new column, a configuration without the new block, nothing written.
func TestReadinessCommandBeforeUpgrade(t *testing.T) {
	ctx := context.Background()
	for _, name := range append([]string{defaultFleetReadTokenEnv, "DATABASE_PATH", "WEB_PORT"}, fleet.DefaultAgentEnv...) {
		t.Setenv(name, "")
	}
	t.Setenv("ALICE_WEB_PASSWORD_HASH", "SECRET-hash")
	t.Chdir(t.TempDir())
	const config = `{"telegram_token":"SECRET-telegram","anthropic_key":"SECRET-key","database_path":"./data/alice.db","web_port":"8082","fleet":{"enabled":true}}`
	if err := os.WriteFile("config.json", []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("data", 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (int, string) {
		t.Helper()
		var out, errs bytes.Buffer
		code := fleetReadinessCLI(args, &out, &errs)
		if strings.Contains(out.String()+errs.String(), "SECRET") || strings.Contains(out.String()+errs.String(), fakeCredential) {
			t.Fatalf("a secret was printed:\n%s%s", out.String(), errs.String())
		}
		return code, out.String() + errs.String()
	}
	if code, out := run("--json"); code != readinessExitBlocked || !strings.Contains(out, readyCodeNoDatabase) {
		t.Fatalf("no database: %d\n%s", code, out)
	}
	if _, ok := os.LookupEnv("ALICE_WEB_PASSWORD_HASH"); ok {
		t.Fatal("the dashboard login is left for child processes")
	}
	if _, err := os.Stat("data/alice.db"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the check made a database: %v", err)
	}

	db, err := sql.Open("sqlite", "data/alice.db")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fleet.NewStore(db); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE fleet_projects DROP COLUMN task_env`,
		`INSERT INTO fleet_projects (id, name, repo_path, default_branch, trust_mode, verify_commands, max_concurrent, branch_prefix, created_at, updated_at)
			VALUES ('game', 'Game', '/nowhere', 'main', 'local-only', '["godot --headless --path ."]', 1, '', 0, 0)`,
		`INSERT INTO fleet_tasks (id, project_id, shape, goal, source_kind, trust_mode, status, created_at, updated_at) VALUES
			('a', 'game', 'ship', 'g', 'manual', 'local-only', 'queued', 0, 0), ('b', 'game', 'ship', 'g', 'manual', 'local-only', 'queued', 0, 0),
			('c', 'game', 'scout', 'g', 'manual', 'local-only', 'queued', 0, 0), ('d', 'game', 'ship', 'g', 'manual', 'local-only', 'held', 0, 0)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	sum := func() [32]byte {
		t.Helper()
		body, err := os.ReadFile("data/alice.db")
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(body)
	}
	before := sum()

	code, out := run("--json")
	var r FleetReadiness
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if code != readinessExitBlocked || r.Ready || r.Tasks != (FleetReadinessTasks{Queued: 2, Held: 1}) ||
		!slices.Contains(findingCodes(r, ""), "blocker:agent_credential") || !slices.Equal(findingCodes(r, "game"), []string{"warning:godot_user_dir"}) {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if _, out = run(); !strings.Contains(out, "Ship 任務沙箱尚未就緒") || !strings.Contains(out, "launchd") {
		t.Fatalf("text:\n%s", out)
	}

	if _, err := checkFleetSandbox(ctx); err == nil {
		t.Setenv("ANTHROPIC_API_KEY", fakeCredential)
		if code, out = run("--lang", "en"); code != readinessExitWarnings || !strings.Contains(out, "tasks can start") {
			t.Fatalf("exit %d\n%s", code, out)
		}
	}
	if code, _ = run("--fix"); code != readinessExitError {
		t.Fatalf("unknown argument: exit %d", code)
	}
	if entries, err := os.ReadDir("data"); sum() != before || err != nil || len(entries) != 1 {
		t.Fatalf("the check wrote to the data directory: %v, %v", entries, err)
	}
	if body, _ := os.ReadFile("config.json"); string(body) != config {
		t.Fatal("the check changed config.json")
	}
}

func TestReadinessOnDashboard(t *testing.T) {
	e := newWebFleetEnv(t)
	useContainment(t, e.svc, FleetContainmentConfig{}, false)
	code, out := e.call(http.MethodGet, "/api/fleet/readiness?lang=en", "", false)
	findings, _ := out["findings"].([]any)
	if code != http.StatusOK || out["ready"] != false || out["mode"] != fleetContainmentSandbox || len(findings) == 0 {
		t.Fatalf("%d %v", code, out)
	}
	if first := findings[0].(map[string]any); first["code"] != readyCodeAgent || !strings.Contains(first["message"].(string), "No agent credential") {
		t.Fatalf("first finding = %v", first)
	}
	useContainment(t, e.svc, FleetContainmentConfig{}, true)
	if _, out = e.call(http.MethodGet, "/api/fleet/readiness", "", false); out["ready"] != true {
		t.Fatalf("with a credential: %v", out)
	}
}

// A batch does not turn into a row of stopped tasks: nothing is queued while
// ship tasks cannot run, and it goes on by itself once they can.
func TestBatchWaitsUntilShipTasksCanRun(t *testing.T) {
	e := newMilestoneEnv(t, 2)
	e.auto()
	for n := 1; n <= 3; n++ {
		e.issue(n, "")
	}
	useContainment(t, e.svc, FleetContainmentConfig{}, false)
	if !e.ship(1) {
		t.Fatal("the batch was not handled")
	}
	if got := e.dispatched(); len(got) != 0 {
		t.Fatalf("queued without a credential: %v", got)
	}
	for n, it := range e.items() {
		if it.State != itemReady || it.Reason != reasonNotReady || !strings.Contains(it.Detail, "CLAUDE_CODE_OAUTH_TOKEN") {
			t.Errorf("#%d = %+v", n, it)
		}
	}
	useContainment(t, e.svc, FleetContainmentConfig{}, true)
	e.reconcile()
	if got := e.dispatched(); len(got) != 2 {
		t.Fatalf("queued once ready: %v", got)
	}
	for n, it := range e.items() {
		if it.State == itemActive && it.Reason != "" {
			t.Errorf("#%d kept its old reason: %+v", n, it)
		}
	}
}

func TestWaitingTaskIsNotReleasedUntilShipTasksCanRun(t *testing.T) {
	e := newDependencyEnv(t)
	useContainment(t, e.svc, FleetContainmentConfig{}, false)
	e.issue(1, "open", "")
	e.issue(2, "open", "Depends on #1")
	id := e.ship(2)["id"].(string)
	recheck := func() map[string]any {
		t.Helper()
		code, got := e.call(http.MethodPost, "/api/fleet/tasks/"+id+"/recheck", "", true)
		if code != http.StatusOK {
			t.Fatalf("recheck: %d %v", code, got)
		}
		return got
	}
	e.issue(1, "completed", "")
	wantWait(t, recheck(), dependencyNotReady)
	if got := e.status(id); got != fleet.StatusHeld {
		t.Fatalf("status = %s", got)
	}
	useContainment(t, e.svc, FleetContainmentConfig{}, true)
	recheck()
	if got := e.status(id); got == fleet.StatusHeld || e.released(id) != 1 {
		t.Fatalf("not released once ready: %s", got)
	}
}

func TestReadinessNoticeGoesToTheOwnerOnce(t *testing.T) {
	bot, msgr := newCardEnv(t).bot, &fakeMessenger{}
	quiet := FleetReadiness{Ready: true, Findings: []FleetReadinessFinding{{Code: readyCodeDefault, Severity: readinessInfo}}}
	bad := FleetReadiness{Findings: []FleetReadinessFinding{{Code: readyCodeAgent, Severity: readinessBlocker, Names: []string{"X"}}}}
	bot.fleetReadinessNotice(bad) // no owner known
	bot.fleetNotices = &fleetNotices{Owner: 42, Messenger: msgr, Localize: testLocalize}
	bot.fleetReadinessNotice(quiet)
	if got := msgr.sent; len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
	bot.fleetReadinessNotice(bad)
	if got := msgr.sent; len(got) != 1 {
		t.Fatalf("sent %d messages: %v", len(got), got)
	}
}
