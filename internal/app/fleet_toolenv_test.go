package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeTool writes an executable shell script that prints out for any args.
func fakeTool(t *testing.T, dir, name, body string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// A service PATH with none of the test's directories, as a launchd job has.
func bareEnv() []string { return []string{"PATH=/usr/bin:/bin", "HOME=/nonexistent"} }

func statusOf(t *testing.T, r FleetToolReport, name string) FleetToolStatus {
	t.Helper()
	for _, s := range r.Tools {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no tool %q in %+v", name, r.Tools)
	return FleetToolStatus{}
}

func TestToolsKnownPathRecoversWhenPathLacksIt(t *testing.T) {
	app := filepath.Join(t.TempDir(), "Godot.app", "Contents", "MacOS")
	godot := fakeTool(t, app, "godot", `echo "4.6.1.stable.official.abc"`, 0o755)
	cfg := FleetProjectToolsConfig{Tools: []FleetToolSpec{{Name: "godot", Required: true}}}

	// Without the declared path the tool is missing, and the gate says so.
	r, err := checkProjectTools(context.Background(), "p", cfg, bareEnv())
	if err != nil {
		t.Fatal(err)
	}
	if st := statusOf(t, r, "godot"); st.Status != toolStatusNotFound || st.Guidance == "" || r.OK() {
		t.Fatalf("status = %+v, ok = %v", st, r.OK())
	}

	cfg.Tools[0].KnownPaths = []string{godot}
	r, _ = checkProjectTools(context.Background(), "p", cfg, bareEnv())
	st := statusOf(t, r, "godot")
	if st.Status != toolStatusKnownPathOnly || st.Path != godot || st.Version != "4.6.1" || !r.OK() {
		t.Fatalf("status = %+v", st)
	}
	// The agent and the verify commands get the directory on PATH.
	env, _ := effectiveToolEnv(bareEnv(), cfg)
	if !strings.HasPrefix(envValue(env, "PATH"), app+string(os.PathListSeparator)) {
		t.Fatalf("PATH = %s", envValue(env, "PATH"))
	}
}

func TestToolsOnPathAndPrependPrecedence(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	fakeTool(t, a, "tool", `echo "tool 1.0.0"`, 0o755)
	fakeTool(t, b, "tool", `echo "tool 2.0.0"`, 0o755)
	base := append(bareEnv(), "PATH="+a+":/usr/bin:/bin")
	cfg := FleetProjectToolsConfig{PathPrepend: []string{b}, Tools: []FleetToolSpec{{Name: "tool", Required: true}}}
	r, _ := checkProjectTools(context.Background(), "p", cfg, base)
	if st := statusOf(t, r, "tool"); st.Status != toolStatusOK || st.Version != "2.0.0" || st.Path != filepath.Join(b, "tool") {
		t.Fatalf("path_prepend must win over the service PATH: %+v", st)
	}
	if r.SearchPath[0] != b {
		t.Fatalf("search path = %v", r.SearchPath)
	}
}

func TestToolsHelperMissingIsNamedSeparately(t *testing.T) {
	dir := t.TempDir()
	godot := fakeTool(t, dir, "godot", `echo "Godot 4.6.1"`, 0o755)
	cfg := FleetProjectToolsConfig{Tools: []FleetToolSpec{
		{Name: "godot", Required: true, KnownPaths: []string{godot}},
		{Name: "timeout-helper", Command: "no-such-timeout", Required: false},
		{Name: "gtimeout", Command: "no-such-gtimeout", Required: true},
	}}
	r, _ := checkProjectTools(context.Background(), "p", cfg, bareEnv())
	if !statusOf(t, r, "godot").Usable() {
		t.Fatal("godot should be usable")
	}
	if len(r.Warnings) != 1 || r.Warnings[0] != "timeout-helper" {
		t.Fatalf("warnings = %v", r.Warnings)
	}
	if len(r.Blocking) != 1 || r.Blocking[0] != "gtimeout" {
		t.Fatalf("blocking = %v", r.Blocking)
	}
}

func TestToolsVersionMismatchAndUnreadable(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "old", `echo "old 3.9.2"`, 0o755)
	fakeTool(t, dir, "mute", `exit 0`, 0o755)
	cfg := FleetProjectToolsConfig{PathPrepend: []string{dir}, Tools: []FleetToolSpec{
		{Name: "old", Required: true, MinVersion: "4.2"},
		{Name: "mute", Required: true, MinVersion: "1"},
		{Name: "fine", Command: "old", MinVersion: "3.9"},
	}}
	r, _ := checkProjectTools(context.Background(), "p", cfg, bareEnv())
	if st := statusOf(t, r, "old"); st.Status != toolStatusVersionMismatch || !strings.Contains(st.Detail, "3.9.2") {
		t.Fatalf("old = %+v", st)
	}
	if st := statusOf(t, r, "mute"); st.Status != toolStatusVersionMismatch {
		t.Fatalf("mute = %+v", st)
	}
	if st := statusOf(t, r, "fine"); st.Status != toolStatusOK {
		t.Fatalf("fine = %+v", st)
	}
}

func TestToolsNotExecutableAndTimeout(t *testing.T) {
	dir := t.TempDir()
	fakeTool(t, dir, "locked", `echo 1.0`, 0o644)
	fakeTool(t, dir, "slow", `sleep 5`, 0o755)
	cfg := FleetProjectToolsConfig{PathPrepend: []string{dir}, ProbeTimeoutSeconds: 1, Tools: []FleetToolSpec{
		{Name: "locked", Required: true}, {Name: "slow", Required: true},
	}}
	start := time.Now()
	r, _ := checkProjectTools(context.Background(), "p", cfg, bareEnv())
	if st := statusOf(t, r, "locked"); st.Status != toolStatusNotExecutable || st.Guidance == "" {
		t.Fatalf("locked = %+v", st)
	}
	if st := statusOf(t, r, "slow"); st.Status != toolStatusTimeout {
		t.Fatalf("slow = %+v", st)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("probe was not bounded: %s", time.Since(start))
	}
}

func TestToolsProjectsAreIsolated(t *testing.T) {
	dirA, dirB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	fakeTool(t, dirA, "only-a", `echo 1.0`, 0o755)
	cfgA := FleetProjectToolsConfig{PathPrepend: []string{dirA}, Env: map[string]string{"A_ONLY": "one"}}
	cfgB := FleetProjectToolsConfig{PathPrepend: []string{dirB}, Tools: []FleetToolSpec{{Name: "only-a", Required: true}}}
	base := bareEnv()
	envA := toolEnvironment(base, cfgA, nil)
	envB := toolEnvironment(base, cfgB, nil)
	if strings.Contains(envValue(envB, "PATH"), dirA) || envValue(envB, "A_ONLY") != "" {
		t.Fatalf("project B sees project A: %v", envB)
	}
	if !strings.Contains(envValue(envA, "PATH"), dirA) || envValue(envA, "A_ONLY") != "one" {
		t.Fatalf("project A lost its settings: %v", envA)
	}
	if r, _ := checkProjectTools(context.Background(), "b", cfgB, base); r.OK() {
		t.Fatal("B must not find A's tool")
	}
	// The process environment is untouched.
	if strings.Contains(os.Getenv("PATH"), dirA) {
		t.Fatal("process PATH was modified")
	}
	if len(base) != 2 {
		t.Fatal("base slice modified")
	}
}

func TestToolsSecretsAreRedacted(t *testing.T) {
	dir := t.TempDir()
	const secret = "s3cr3t-value-123456"
	fakeTool(t, dir, "leaky", `echo "leaky 1.2.3 API_TOKEN=$API_TOKEN ghp_abcdefghijklmnopqrstuvwxyz0123456789"`, 0o755)
	cfg := FleetProjectToolsConfig{
		PathPrepend: []string{dir},
		Env:         map[string]string{"API_TOKEN": "${MY_SECRET}"},
		Tools:       []FleetToolSpec{{Name: "leaky", Required: true, VersionPattern: `(leaky .*)`}},
	}
	base := append(bareEnv(), "MY_SECRET="+secret)
	r, err := checkProjectTools(context.Background(), "p", cfg, base)
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := json.Marshal(r)
	for _, bad := range []string{secret, "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "MY_SECRET"} {
		if strings.Contains(string(blob), bad) {
			t.Fatalf("report leaks %q: %s", bad, blob)
		}
	}
	if len(r.EnvKeys) != 1 || r.EnvKeys[0] != "API_TOKEN" {
		t.Fatalf("env keys = %v", r.EnvKeys)
	}
	// "${NAME}" was resolved for the tool itself.
	if got := envValue(toolEnvironment(base, cfg, nil), "API_TOKEN"); got != secret {
		t.Fatalf("API_TOKEN = %q", got)
	}
}

func TestToolsConfigValidation(t *testing.T) {
	bad := []FleetProjectToolsConfig{
		{PathPrepend: []string{"relative/bin"}},
		{PathPrepend: []string{"~/bin"}},
		{PathPrepend: []string{"/a/../b"}},
		{Env: map[string]string{"PATH": "/x"}},
		{Env: map[string]string{"LD_PRELOAD": "/x"}},
		{Env: map[string]string{"DYLD_INSERT_LIBRARIES": "/x"}},
		{Env: map[string]string{"BASH_ENV": "/x"}},
		{Env: map[string]string{"1bad": "x"}},
		{Tools: []FleetToolSpec{{Name: "x", Command: "/usr/bin/x"}}},
		{Tools: []FleetToolSpec{{Name: "x", KnownPaths: []string{"bin/x"}}}},
		{Tools: []FleetToolSpec{{Name: "x", VersionPattern: "("}}},
		{Tools: []FleetToolSpec{{Name: "x"}, {Name: "x"}}},
		{Tools: []FleetToolSpec{{}}},
	}
	for i, c := range bad {
		if c.validate() == nil {
			t.Errorf("case %d accepted: %+v", i, c)
		}
	}
	good := FleetProjectToolsConfig{PathPrepend: []string{"/Applications/Godot.app/Contents/MacOS"}, Env: map[string]string{"GODOT_DIR": "/x"},
		Tools: []FleetToolSpec{{Name: "godot", MinVersion: "4.6"}}}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestToolsGateLeavesUnconfiguredProjectsAlone(t *testing.T) {
	svc := &FleetService{Config: FleetConfig{ProjectTools: map[string]FleetProjectToolsConfig{
		"game": {Tools: []FleetToolSpec{{Name: "nonexistent-tool-xyz", Required: true}}},
		"opt":  {Tools: []FleetToolSpec{{Name: "nonexistent-tool-xyz"}}},
	}}}
	ctx := context.Background()
	if _, err := svc.toolsGate(ctx, "other"); err != nil {
		t.Fatalf("unconfigured project refused: %v", err)
	}
	if _, err := svc.toolsGate(ctx, "opt"); err != nil {
		t.Fatalf("optional tool blocked dispatch: %v", err)
	}
	_, err := svc.toolsGate(ctx, "game")
	var te *fleetToolsError
	if !errors.As(err, &te) || !errors.Is(err, errFleetToolsUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent-tool-xyz") || !strings.Contains(err.Error(), "re-check") {
		t.Fatalf("message lacks tool or repair hint: %v", err)
	}
	if status, code := fleetErrorStatus(err); status != 409 || code != "tools_unavailable" {
		t.Fatalf("status = %d %s", status, code)
	}
}

func TestToolConfigFileProblem(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(p, []byte("{}"), 0o600)
	if toolConfigFileProblem(p) != "" {
		t.Fatal("0600 flagged")
	}
	os.Chmod(p, 0o666)
	if toolConfigFileProblem(p) == "" {
		t.Fatal("0666 not flagged")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"4.6.1", "4.6", 1}, {"4.6", "4.6.0", 0}, {"3.9.2", "4.2", -1}, {"10.0", "9.9", 1}} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s = %d", c.a, c.b, got)
		}
	}
}

// The documented macOS Godot setup against a real install. It is skipped on a
// machine without Godot; it never reads or writes config.json.
func TestToolsRealMacGodotManualSteps(t *testing.T) {
	const godot = "/Applications/Godot.app/Contents/MacOS/godot"
	if _, err := os.Stat(godot); err != nil {
		t.Skip("Godot is not installed at " + godot)
	}
	ctx := context.Background()
	// Step 1: a service PATH without Godot, no settings: the tool is invisible.
	bare := []string{"PATH=/usr/bin:/bin"}
	cfg := FleetProjectToolsConfig{
		Env: map[string]string{"GODOT_SILENCE_ROOT_WARNING": "1"},
		Tools: []FleetToolSpec{
			{Name: "godot", Required: true, VersionPattern: `^(\d+\.\d+(?:\.\d+)?)`},
			{Name: "timeout", Command: "gtimeout-not-installed-xyz"},
		},
	}
	r, err := checkProjectTools(ctx, "game", cfg, bare)
	if err != nil {
		t.Fatal(err)
	}
	if st := statusOf(t, r, "godot"); st.Status != toolStatusNotFound || r.OK() {
		t.Fatalf("step 1: %+v", st)
	}
	// Step 2: the declared path works, with its version and a helper warning.
	cfg.Tools[0].KnownPaths = []string{godot}
	cfg.Tools[0].MinVersion = "4.6"
	r, _ = checkProjectTools(ctx, "game", cfg, bare)
	st := statusOf(t, r, "godot")
	if st.Status != toolStatusKnownPathOnly || st.Path != godot || !strings.HasPrefix(st.Version, "4.6") || !r.OK() {
		t.Fatalf("step 2: %+v", st)
	}
	t.Logf("godot: %s at %s, version %s", st.Status, st.Path, st.Version)
	if len(r.Warnings) != 1 || r.Warnings[0] != "timeout" {
		t.Fatalf("step 4 warnings = %v", r.Warnings)
	}
	// Step 3: a newer minimum turns it into a version mismatch that blocks.
	cfg.Tools[0].MinVersion = "9.0"
	r, _ = checkProjectTools(ctx, "game", cfg, bare)
	if st := statusOf(t, r, "godot"); st.Status != toolStatusVersionMismatch || r.OK() || st.Guidance == "" {
		t.Fatalf("step 3: %+v", st)
	}
	// Step 5: nothing in the report carries an env value.
	blob, _ := json.Marshal(r)
	if strings.Contains(string(blob), "GODOT_SILENCE_ROOT_WARNING=") {
		t.Fatalf("report shows an env entry: %s", blob)
	}
}
