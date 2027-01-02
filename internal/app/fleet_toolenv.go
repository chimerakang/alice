package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/client"
	"github.com/chimerakang/alice-core/fleet"
)

// Per-project tool environment and pre-dispatch tool checks (issue #300).
//
// A background service does not load ~/.zshrc, so a tool that is only on an
// interactive shell's PATH looks "not installed" to an agent. A project can
// therefore declare, in config.json under fleet.project_tools.<project id>:
//
//	path_prepend  directories put in front of PATH
//	env           extra variables ("${NAME}" is read from the service's own
//	              environment, so a secret stays out of the config file)
//	tools         the tools the project needs: command name, required or
//	              optional, known executable paths, a version query and a
//	              minimum version
//
// Precedence of the environment a project's tools run with, lowest first:
//
//  1. the alice process environment (never a login or interactive shell's)
//  2. the standard tool directories, appended to PATH when missing
//  3. the project's env
//  4. the project's path_prepend, at the front of PATH
//  5. the directory of every tool found only at a known path, at the very
//     front, so the agent and the verify commands find it by name as well
//
// The settings are read when the fleet starts and again on every check, and a
// check is made before each dispatch; a change to config.json takes effect at
// the next alice restart, since the file itself is never rewritten here.

// Tool statuses. Every probe ends in exactly one.
const (
	toolStatusOK              = "ok"               // found on the search PATH
	toolStatusKnownPathOnly   = "known_path_only"  // not on PATH; a declared path works
	toolStatusNotFound        = "not_found"        // nowhere in the search scope
	toolStatusNotExecutable   = "not_executable"   // the file exists, this user may not run it
	toolStatusVersionMismatch = "version_mismatch" // older than required, or unreadable
	toolStatusTimeout         = "timeout"          // the version query did not finish
)

const (
	defaultToolProbeTimeout = 10 * time.Second
	maxToolProbeTimeout     = 2 * time.Minute
	maxToolVersionChars     = 120
	maxToolFieldChars       = 300
)

// FleetToolSpec declares one tool a project needs.
type FleetToolSpec struct {
	// Name labels the tool in reports. Command defaults to it.
	Name string `json:"name"`
	// Command is the executable name looked up on PATH.
	Command string `json:"command"`
	// Required tools stop a dispatch when unusable; optional ones only warn.
	Required bool `json:"required"`
	// KnownPaths are absolute executable paths tried when Command is not on PATH.
	KnownPaths []string `json:"known_paths"`
	// VersionArgs is the version query; empty means ["--version"].
	VersionArgs []string `json:"version_args"`
	// VersionPattern is a regular expression whose first group is the
	// version; empty takes the first dotted number in the output.
	VersionPattern string `json:"version_pattern"`
	// MinVersion, when set, is the oldest acceptable version (dotted numbers).
	MinVersion string `json:"min_version"`
}

// FleetProjectToolsConfig is one project's tool environment.
type FleetProjectToolsConfig struct {
	PathPrepend         []string          `json:"path_prepend"`
	Env                 map[string]string `json:"env"`
	Tools               []FleetToolSpec   `json:"tools"`
	ProbeTimeoutSeconds int               `json:"probe_timeout_seconds"`
}

func (c FleetProjectToolsConfig) configured() bool {
	return len(c.PathPrepend) > 0 || len(c.Env) > 0 || len(c.Tools) > 0
}

// FleetToolStatus is the outcome of checking one tool. It carries no
// environment values.
type FleetToolStatus struct {
	Name     string `json:"name"`
	Command  string `json:"command"`
	Required bool   `json:"required"`
	Status   string `json:"status"`
	// Path is where the tool was found; Source is "path" or "known_path".
	Path    string `json:"path,omitempty"`
	Source  string `json:"source,omitempty"`
	Version string `json:"version,omitempty"`
	// MinVersion echoes the requirement, for display.
	MinVersion string `json:"min_version,omitempty"`
	// Detail says what was wrong; Guidance says how to fix it.
	Detail   string `json:"detail,omitempty"`
	Guidance string `json:"guidance,omitempty"`
}

// Usable reports whether the tool can be run by the agent and the verifier.
func (s FleetToolStatus) Usable() bool {
	return s.Status == toolStatusOK || s.Status == toolStatusKnownPathOnly
}

// FleetToolReport is the result of checking a project.
type FleetToolReport struct {
	ProjectID string    `json:"project_id"`
	CheckedAt time.Time `json:"checked_at"`
	// RunAs is the identity the checks ran under; it is the agent's too.
	RunAs string `json:"run_as"`
	// Configured is false for a project with no tool settings.
	Configured bool              `json:"configured"`
	Tools      []FleetToolStatus `json:"tools"`
	// SearchPath is the directories searched, in order.
	SearchPath []string `json:"search_path"`
	// EnvKeys names the variables the project sets; values are never shown.
	EnvKeys []string `json:"env_keys"`
	// Blocking lists required tools that are unusable; Warnings the optional ones.
	Blocking []string `json:"blocking"`
	Warnings []string `json:"warnings"`
}

// OK reports whether a dispatch may go ahead.
func (r FleetToolReport) OK() bool { return len(r.Blocking) == 0 }

// fleetToolsError is the refusal of a dispatch for lack of a required tool.
type fleetToolsError struct {
	Report FleetToolReport
}

func (e *fleetToolsError) Error() string {
	var parts []string
	for _, t := range e.Report.Tools {
		if t.Required && !t.Usable() {
			msg := t.Name + ": " + t.Status
			if t.Guidance != "" {
				msg += " — " + t.Guidance
			}
			parts = append(parts, msg)
		}
	}
	return "required tools are not usable for project " + e.Report.ProjectID + ": " + strings.Join(parts, "; ") +
		" (fix it, then re-check from the project page or dispatch again)"
}

var errFleetToolsUnavailable = errors.New("fleet: required tools unavailable")

func (e *fleetToolsError) Is(target error) bool { return target == errFleetToolsUnavailable }

var (
	toolEnvKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	toolVersionNumber = regexp.MustCompile(`\d+(?:\.\d+)+|\d+`)
	toolEnvRef        = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	toolSecretShape   = regexp.MustCompile(`(?i)\b(gh[pousr]_[A-Za-z0-9]{20,}|sk-[A-Za-z0-9_-]{16,}|xox[abprs]-[A-Za-z0-9-]{10,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})`)
	toolSecretAssign  = regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(token|secret|passw(or)?d|api[_-]?key|credential|authorization)[A-Za-z0-9_]*)\s*[=:]\s*\S+`)
)

// toolEnvForbidden are variables a project may not set: they change what any
// program loads or how a shell starts, which is a way to run code that is not
// the project's tool.
func toolEnvForbidden(key string) bool {
	u := strings.ToUpper(key)
	switch {
	case u == "PATH":
		return true // use path_prepend, so precedence stays defined
	case strings.HasPrefix(u, "LD_"), strings.HasPrefix(u, "DYLD_"):
		return true
	}
	switch u {
	case "BASH_ENV", "ENV", "ZDOTDIR", "SHELLOPTS", "PS4", "IFS", "HOME", "SHELL", "USER", "LOGNAME":
		return true
	}
	return false
}

// validate checks a project's settings without touching the file system.
func (c FleetProjectToolsConfig) validate() error {
	for _, dir := range c.PathPrepend {
		if err := validateToolPath(dir); err != nil {
			return fmt.Errorf("path_prepend %q: %w", fleetClip(dir, 80), err)
		}
	}
	for k := range c.Env {
		switch {
		case !toolEnvKeyPattern.MatchString(k):
			return fmt.Errorf("env: %q is not a valid variable name", fleetClip(k, 40))
		case toolEnvForbidden(k):
			return fmt.Errorf("env: %s may not be set per project (use path_prepend for PATH)", k)
		}
	}
	if c.ProbeTimeoutSeconds < 0 {
		return errors.New("probe_timeout_seconds must not be negative")
	}
	seen := map[string]bool{}
	for i, t := range c.Tools {
		name := t.label()
		if name == "" {
			return fmt.Errorf("tools[%d]: name or command is required", i)
		}
		if seen[name] {
			return fmt.Errorf("tools[%d]: duplicate tool %q", i, name)
		}
		seen[name] = true
		if strings.ContainsAny(t.command(), `/\`) {
			return fmt.Errorf("tool %q: command must be a bare name; put paths in known_paths", name)
		}
		for _, p := range t.KnownPaths {
			if err := validateToolPath(p); err != nil {
				return fmt.Errorf("tool %q known_paths %q: %w", name, fleetClip(p, 80), err)
			}
		}
		if t.VersionPattern != "" {
			if _, err := regexp.Compile(t.VersionPattern); err != nil {
				return fmt.Errorf("tool %q version_pattern: %w", name, err)
			}
		}
		if t.MinVersion != "" && toolVersionNumber.FindString(t.MinVersion) == "" {
			return fmt.Errorf("tool %q min_version %q has no number", name, fleetClip(t.MinVersion, 40))
		}
	}
	return nil
}

func validateToolPath(p string) error {
	switch {
	case strings.TrimSpace(p) == "":
		return errors.New("empty path")
	case !filepath.IsAbs(p):
		return errors.New("must be absolute (no ~ or relative paths; no shell is involved)")
	case strings.Contains(p, ".."):
		return errors.New("must not contain ..")
	case strings.ContainsRune(p, 0), strings.ContainsRune(p, os.PathListSeparator):
		return errors.New("contains an invalid character")
	}
	return nil
}

func (t FleetToolSpec) command() string {
	if c := strings.TrimSpace(t.Command); c != "" {
		return c
	}
	return strings.TrimSpace(t.Name)
}

func (t FleetToolSpec) label() string {
	if n := strings.TrimSpace(t.Name); n != "" {
		return n
	}
	return t.command()
}

func (c FleetProjectToolsConfig) probeTimeout() time.Duration {
	if c.ProbeTimeoutSeconds <= 0 {
		return defaultToolProbeTimeout
	}
	return min(time.Duration(c.ProbeTimeoutSeconds)*time.Second, maxToolProbeTimeout)
}

// toolStandardDirs are appended to PATH when a service started by launchd or
// systemd has only a minimal one.
func toolStandardDirs() []string {
	return []string{"/usr/local/bin", "/opt/homebrew/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
}

// toolEnvironment builds the environment for a project's tools from base
// ("KEY=value" entries, normally os.Environ()) by the precedence documented
// at the top of this file. extraDirs are put first in PATH. Nothing is read
// from a shell startup file, and base is not modified. A project that sets
// nothing gets base with the standard directories on PATH.
func toolEnvironment(base []string, cfg FleetProjectToolsConfig, extraDirs []string) []string {
	return toolEnvironmentFrom(base, base, cfg, extraDirs)
}

// toolEnvironmentFrom is toolEnvironment with "${NAME}" read from host. They
// differ for a contained ship task, whose base holds next to nothing: a
// variable the project names is handed to it, the rest of host is not.
func toolEnvironmentFrom(base, host []string, cfg FleetProjectToolsConfig, extraDirs []string) []string {
	env := map[string]string{}
	var order []string
	set := func(k, v string) {
		if _, ok := env[k]; !ok {
			order = append(order, k)
		}
		env[k] = v
	}
	for _, kv := range base {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			set(k, v)
		}
	}
	hostLookup := func(name string) string {
		for _, kv := range host {
			if k, v, ok := strings.Cut(kv, "="); ok && k == name {
				return v
			}
		}
		return ""
	}
	dirs := splitPathList(env["PATH"])
	for _, d := range toolStandardDirs() {
		if !toolListHas(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	for k, v := range cfg.Env {
		if !toolEnvKeyPattern.MatchString(k) || toolEnvForbidden(k) {
			continue
		}
		set(k, toolEnvRef.ReplaceAllStringFunc(v, func(m string) string {
			return hostLookup(m[2 : len(m)-1])
		}))
	}
	front := append(append([]string{}, extraDirs...), cfg.PathPrepend...)
	merged := make([]string, 0, len(front)+len(dirs))
	for _, d := range front {
		if d != "" && !toolListHas(merged, d) {
			merged = append(merged, d)
		}
	}
	for _, d := range dirs {
		if d != "" && !toolListHas(merged, d) {
			merged = append(merged, d)
		}
	}
	set("PATH", strings.Join(merged, string(os.PathListSeparator)))

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+env[k])
	}
	return out
}

func splitPathList(p string) []string {
	var out []string
	for _, d := range strings.Split(p, string(os.PathListSeparator)) {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

func toolListHas(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}

// redactToolText removes from text anything that looks like a credential and
// every value the project's env sets, so a probe's output or an error cannot
// leak what the configuration holds. It also clips the text.
func redactToolText(text string, cfg FleetProjectToolsConfig, env []string, limit int) string {
	for k, raw := range cfg.Env {
		for _, v := range []string{raw, envValue(env, k)} {
			if len(v) >= 4 {
				text = strings.ReplaceAll(text, v, "[redacted]")
			}
		}
	}
	text = toolSecretShape.ReplaceAllString(text, "[redacted]")
	text = toolSecretAssign.ReplaceAllString(text, "$1=[redacted]")
	return fleetClip(strings.TrimSpace(text), limit)
}

// resolveTool looks for cmd in dirs, then in known, as the agent's exec
// would, without a shell. It returns the path, where it came from, and a
// status when nothing usable was found.
func resolveTool(cmd string, dirs, known []string) (path, source, status, detail string) {
	var denied string
	try := func(p string) (ok bool, exists bool) {
		info, err := os.Stat(p)
		if err != nil || info.IsDir() {
			return false, false
		}
		if info.Mode().Perm()&0o111 == 0 {
			if denied == "" {
				denied = p
			}
			return false, true
		}
		return true, true
	}
	for _, d := range dirs {
		p := filepath.Join(d, cmd)
		if ok, _ := try(p); ok {
			return p, "path", "", ""
		}
	}
	pathDenied := denied
	for _, p := range known {
		if ok, _ := try(p); ok {
			return p, "known_path", "", ""
		}
	}
	switch {
	case pathDenied != "":
		return "", "", toolStatusNotExecutable, "found at " + pathDenied + " but it is not executable by this user"
	case denied != "":
		return "", "", toolStatusNotExecutable, "known path " + denied + " exists but is not executable by this user"
	}
	return "", "", toolStatusNotFound, fmt.Sprintf("not in the %d searched PATH directories or %d known paths", len(dirs), len(known))
}

// compareVersions orders dotted numbers; missing parts count as zero.
func compareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func versionParts(v string) []int {
	var out []int
	for _, s := range strings.Split(toolVersionNumber.FindString(v), ".") {
		n, _ := strconv.Atoi(s)
		out = append(out, n)
	}
	return out
}

// probeTool runs one tool's version query with env and classifies the result.
func probeTool(ctx context.Context, spec FleetToolSpec, cfg FleetProjectToolsConfig, env []string, dirs []string) FleetToolStatus {
	st := FleetToolStatus{Name: spec.label(), Command: spec.command(), Required: spec.Required, MinVersion: spec.MinVersion}
	path, source, status, detail := resolveTool(spec.command(), dirs, spec.KnownPaths)
	if status != "" {
		st.Status, st.Detail = status, detail
		st.Guidance = toolGuidance(st, spec)
		return st
	}
	st.Path, st.Source, st.Status = path, source, toolStatusOK
	if source == "known_path" {
		st.Status = toolStatusKnownPathOnly
		st.Detail = "not on the service PATH; its directory is added to the agent and verify environment"
	}

	args := spec.VersionArgs
	if len(args) == 0 {
		args = []string{"--version"}
	}
	pctx, cancel := context.WithTimeout(ctx, cfg.probeTimeout())
	defer cancel()
	cmd := exec.CommandContext(pctx, path, args...)
	cmd.Env = env
	cmd.Stdin = nil
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &limitedBuffer{buf: &out, max: 4096}, &limitedBuffer{buf: &out, max: 4096}
	err := cmd.Run()
	text := out.String()

	switch {
	case errors.Is(pctx.Err(), context.DeadlineExceeded):
		st.Status = toolStatusTimeout
		st.Detail = "the version query did not finish within " + cfg.probeTimeout().String()
		st.Guidance = toolGuidance(st, spec)
		return st
	case err != nil && isPermissionError(err):
		st.Status, st.Detail = toolStatusNotExecutable, "running it was refused: "+redactToolText(err.Error(), cfg, env, maxToolFieldChars)
		st.Guidance = toolGuidance(st, spec)
		return st
	}
	version := parseToolVersion(text, spec.VersionPattern)
	st.Version = redactToolText(version, cfg, env, maxToolVersionChars)
	if err != nil && version == "" {
		st.Detail = joinDetail(st.Detail, "the version query exited with an error")
	}
	if spec.MinVersion != "" {
		if version == "" || compareVersions(version, spec.MinVersion) < 0 {
			st.Status = toolStatusVersionMismatch
			if version == "" {
				st.Detail = "no version could be read; " + spec.MinVersion + " or newer is required"
			} else {
				st.Detail = "version " + st.Version + " is older than required " + spec.MinVersion
			}
			st.Guidance = toolGuidance(st, spec)
		}
	}
	return st
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		l.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func isPermissionError(err error) bool {
	return errors.Is(err, os.ErrPermission)
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

func parseToolVersion(output, pattern string) string {
	output = strings.TrimSpace(output)
	if pattern != "" {
		if re, err := regexp.Compile(pattern); err == nil {
			if m := re.FindStringSubmatch(output); len(m) > 1 {
				return strings.TrimSpace(m[1])
			} else if len(m) == 1 {
				return strings.TrimSpace(m[0])
			}
		}
		return ""
	}
	return toolVersionNumber.FindString(firstLineWithDigit(output))
}

func firstLineWithDigit(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if toolVersionNumber.MatchString(line) {
			return line
		}
	}
	return ""
}

func toolGuidance(st FleetToolStatus, spec FleetToolSpec) string {
	switch st.Status {
	case toolStatusNotFound:
		return "install " + st.Command + ", or add its directory to path_prepend / its full path to known_paths under fleet.project_tools for this project in config.json, then restart alice and re-check"
	case toolStatusNotExecutable:
		return "give the user alice runs as execute permission on the file (chmod +x) or correct known_paths, then re-check"
	case toolStatusVersionMismatch:
		return "install " + st.Command + " " + spec.MinVersion + " or newer, or point known_paths at a newer copy, then re-check"
	case toolStatusTimeout:
		return "run `" + st.Command + " " + strings.Join(append([]string{}, firstOr(spec.VersionArgs, []string{"--version"})...), " ") + "` as the alice user to see why it hangs, or raise probe_timeout_seconds, then re-check"
	}
	return ""
}

func firstOr(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

// checkProjectTools checks every declared tool of a project, as the current
// process's user, with the environment a project's agent and verifier get.
// baseEnv is normally os.Environ().
func checkProjectTools(ctx context.Context, projectID string, cfg FleetProjectToolsConfig, baseEnv []string) (FleetToolReport, error) {
	report := FleetToolReport{ProjectID: projectID, CheckedAt: time.Now().UTC(), Configured: cfg.configured(), RunAs: toolIdentity()}
	if err := cfg.validate(); err != nil {
		return report, fmt.Errorf("fleet.project_tools.%s: %w", projectID, err)
	}
	for k := range cfg.Env {
		report.EnvKeys = append(report.EnvKeys, k)
	}
	sort.Strings(report.EnvKeys)

	env := toolEnvironment(baseEnv, cfg, nil)
	dirs := splitPathList(envValue(env, "PATH"))
	report.SearchPath = dirs
	for _, spec := range cfg.Tools {
		st := probeTool(ctx, spec, cfg, env, dirs)
		report.Tools = append(report.Tools, st)
		switch {
		case st.Usable():
		case spec.Required:
			report.Blocking = append(report.Blocking, st.Name)
		default:
			report.Warnings = append(report.Warnings, st.Name)
		}
	}
	return report, nil
}

// effectiveToolEnv is the environment for a project's agent and verify
// commands: base with the project's settings applied, and the directory of
// every tool found only at a known path put in front of PATH. It resolves
// tools without running them, so it is quick enough for every run. missing
// names the required tools that cannot be found at all. A project with no
// settings gets base back unchanged.
func effectiveToolEnv(base []string, cfg FleetProjectToolsConfig) (env []string, missing []string) {
	return effectiveToolEnvFrom(base, base, cfg)
}

func effectiveToolEnvFrom(base, host []string, cfg FleetProjectToolsConfig) (env []string, missing []string) {
	if !cfg.configured() {
		return base, nil
	}
	checked := toolEnvironmentFrom(base, host, cfg, nil)
	dirs := splitPathList(envValue(checked, "PATH"))
	var extra []string
	for _, spec := range cfg.Tools {
		path, source, _, _ := resolveTool(spec.command(), dirs, spec.KnownPaths)
		switch {
		case path == "":
			if spec.Required {
				missing = append(missing, spec.label())
			}
		case source == "known_path":
			if d := filepath.Dir(path); !toolListHas(extra, d) {
				extra = append(extra, d)
			}
		}
	}
	return toolEnvironmentFrom(base, host, cfg, extra), missing
}

// environmentFor is the fleet's EnvFunc: it gives a task's agent and its
// verify commands the project's environment. base is the host environment
// already cleaned for an agent, or for a contained ship task the little it is
// given; only what the project declares is added to it. Errors name tools
// and settings, never values.
func (f *FleetService) environmentFor(ctx context.Context, project fleet.Project, task fleet.Task, base []string) ([]string, error) {
	return projectEnvironment(f.Config.ProjectTools, ctx, project, task, base)
}

func projectEnvironment(tools map[string]FleetProjectToolsConfig, _ context.Context, project fleet.Project, _ fleet.Task, base []string) ([]string, error) {
	cfg := tools[project.ID]
	if !cfg.configured() {
		return base, nil
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("fleet.project_tools.%s is invalid: %w", project.ID, err)
	}
	env, missing := effectiveToolEnvFrom(base, toolBaseEnv(), cfg)
	if len(missing) > 0 {
		return nil, fmt.Errorf("required tools not found for project %s: %s", project.ID, strings.Join(missing, ", "))
	}
	return env, nil
}

func toolIdentity() string {
	if u, err := user.Current(); err == nil {
		return u.Username + " (uid " + u.Uid + ")"
	}
	return "uid " + strconv.Itoa(os.Getuid())
}

// toolConfigFileProblem reports a config file other users can write, which
// would let them change what a project's tools resolve to. An empty string
// means it is fine or cannot be judged.
func toolConfigFileProblem(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Sprintf("%s is writable by group or others (mode %04o); tighten it (chmod 600) since it decides the PATH and environment tools run with", filepath.Base(path), info.Mode().Perm())
	}
	return ""
}

// ---- the fleet's use of it ----

// projectTools returns a project's settings (zero when it has none).
func (f *FleetService) projectTools(projectID string) FleetProjectToolsConfig {
	return f.Config.ProjectTools[projectID]
}

// CheckProjectTools runs the tool check for a project now.
func (f *FleetService) CheckProjectTools(ctx context.Context, projectID string) (FleetToolReport, error) {
	return checkProjectTools(ctx, projectID, f.projectTools(projectID), toolBaseEnv())
}

// toolsGate refuses a dispatch when a required tool of the project is not
// usable. A project with no tool settings is never held up, and neither is
// one whose tools are all optional. The check is made afresh each time, so
// fixing a tool and dispatching again is the retry.
func (f *FleetService) toolsGate(ctx context.Context, projectID string) (*FleetToolReport, error) {
	cfg := f.projectTools(projectID)
	if !cfg.configured() {
		return nil, nil
	}
	report, err := checkProjectTools(ctx, projectID, cfg, toolBaseEnv())
	if err != nil {
		return nil, fleetBadRequest(err.Error())
	}
	if !report.OK() {
		return nil, &fleetToolsError{Report: report}
	}
	return &report, nil
}

// fleetEventToolsChecked is the event recording what the tool check found
// when a task was dispatched: names, paths, versions and statuses, no values.
const fleetEventToolsChecked = "tools.checked"

// toolBaseEnv is the environment a check starts from: the one an agent would
// get without the project's settings.
func toolBaseEnv() []string { return client.CLIEnv() }
