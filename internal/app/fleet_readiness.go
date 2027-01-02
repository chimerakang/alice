package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// Is this installation ready to run ship tasks in the sandbox? (issue #318)
//
// Isolation is on unless config.json turns it off, so an upgrade with an
// unchanged configuration is enough to stop every ship task. This check says
// so beforehand, from `alice check-fleet-readiness`, and again in the service
// itself: in its log, to the owner and on the dashboard. It changes nothing
// and never relaxes the sandbox. Credentials are only asked whether they are
// set; a report holds their names, never a value.
//
// Verify commands are read, not run, so what is said about them is a
// prediction: a project without findings is not thereby shown to work.

// Severities, worst first.
const (
	readinessBlocker = "blocker" // ship tasks stop before the agent starts
	readinessWarning = "warning" // they start, but something will likely fail
	readinessInfo    = "info"
)

// Codes of the findings that are not verify rules.
const (
	readyCodeOff            = "mode_off"
	readyCodeDefault        = "default_mode" // no fleet.containment in config.json
	readyCodeInvalidConfig  = "invalid_config"
	readyCodePlatform       = "sandbox_platform"
	readyCodeSandbox        = "sandbox_unavailable"
	readyCodeAgent          = "agent_credential"
	readyCodeTaskEnv        = "task_env"
	readyCodeReadToken      = "github_read_token"
	readyCodeGodotIndirect  = "godot_indirect"
	readyCodeDeniedPath     = "denied_path"
	readyCodeDeniedPort     = "denied_port"
	readyCodeNoDatabase     = "no_database"
	readyCodeCustomRule     = "custom_rule"
	fleetReadinessTimeout   = 20 * time.Second
	fleetReadinessFileLimit = 256 << 10
	fleetReadinessTextLimit = 3500 // a Telegram message holds 4096 characters
)

// FleetReadinessFinding is one thing the owner should know before ship tasks
// run. Message is filled in when the report is shown to someone.
type FleetReadinessFinding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	// Project is empty for a finding about the whole installation.
	Project string `json:"project,omitempty"`
	// Names are variables, never their values.
	Names   []string `json:"names,omitempty"`
	Command string   `json:"command,omitempty"`
	// File is the script of the project the command runs, when it is there.
	File    string `json:"file,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Message string `json:"message,omitempty"`
}

// FleetReadinessTasks counts the unfinished ship tasks an upgrade meets.
type FleetReadinessTasks struct {
	Queued int `json:"queued"`
	Active int `json:"active"`
	Held   int `json:"held"`
}

// FleetReadiness is the outcome of the check.
type FleetReadiness struct {
	CheckedAt time.Time `json:"checked_at"`
	// RunAs and the environment the check ran in decide what it can see.
	RunAs    string                  `json:"run_as"`
	Mode     string                  `json:"mode"`
	Ready    bool                    `json:"ready"` // no blocker
	Projects int                     `json:"projects"`
	Tasks    FleetReadinessTasks     `json:"tasks"`
	Findings []FleetReadinessFinding `json:"findings"`
}

func (r FleetReadiness) count(severity string) int {
	n := 0
	for _, f := range r.Findings {
		if f.Severity == severity {
			n++
		}
	}
	return n
}

// FleetVerifyRule recognizes a verify command the sandbox is known to get in
// the way of. fleet.containment.verify_rules replaces the defaults.
type FleetVerifyRule struct {
	// ID selects the explanation, fleet_readiness_rule_<id> in the locales.
	ID string `json:"id"`
	// Pattern is matched against the command and the script it runs.
	Pattern string `json:"pattern"`
	// Unless, when it matches too, says the command already deals with it.
	Unless string `json:"unless"`
}

// defaultFleetVerifyRules follow docs/FLEET_CONTAINMENT.md, which says what
// was tried and what is only inferred.
var defaultFleetVerifyRules = []FleetVerifyRule{
	{ID: "godot_user_dir", Pattern: `(?im)(?:^|[\s;&|(/"'${=])godot[^\s]*\s+(?:--?(?:headless|path|script|s|import|export[\w-]*|editor|e|quit[\w-]*|check-only|debug|d)\b|res://)`, Unless: `\bHOME=`},
	{ID: "godot_export", Pattern: `(?i)godot[^\n]*\s--export`},
	{ID: "playwright_install", Pattern: `(?m)\bplaywright\s+install\b`},
	{ID: "docker", Pattern: `(?m)(?:^|[;&|(]\s*)(?:sudo\s+)?(?:docker|docker-compose|podman)\s`},
	{ID: "host_process", Pattern: `(?m)(?:^|[;&|(]\s*)(?:sudo\s+)?(?:ps|pgrep|pkill|killall|launchctl|osascript|open|pbcopy|pbpaste|security)(?:\s|$)`},
	{ID: "remote_write", Pattern: `(?m)(?:^|[;&|(]\s*)(?:gh\s|git\s+push\b)`},
}

type compiledVerifyRule struct {
	id              string
	pattern, unless *regexp.Regexp
}

func (c FleetContainmentConfig) verifyRules() ([]compiledVerifyRule, error) {
	rules := c.VerifyRules
	if len(rules) == 0 {
		rules = defaultFleetVerifyRules
	}
	out := make([]compiledVerifyRule, 0, len(rules))
	for i, r := range rules {
		if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Pattern) == "" {
			return nil, fmt.Errorf("fleet.containment.verify_rules[%d]: id and pattern are required", i)
		}
		rule := compiledVerifyRule{id: r.ID}
		var err error
		if rule.pattern, err = regexp.Compile(r.Pattern); err == nil && r.Unless != "" {
			rule.unless, err = regexp.Compile(r.Unless)
		}
		if err != nil {
			return nil, fmt.Errorf("fleet.containment.verify_rules %q: %w", r.ID, err)
		}
		out = append(out, rule)
	}
	return out, nil
}

// readinessInput is what the check looks at, for the service and for the
// command that runs beside an older one.
type readinessInput struct {
	Config FleetContainmentConfig
	// Box is the containment ship tasks get, nil when it is off or BuildErr
	// says why there is none.
	Box      *fleet.Containment
	BuildErr error
	Tools    map[string]FleetProjectToolsConfig
	Projects []fleet.Project
	Tasks    FleetReadinessTasks
	// Sandbox reports why the sandbox cannot start here. Nil means
	// checkFleetSandbox.
	Sandbox func(context.Context) (code string, err error)
}

// checkFleetSandbox starts the sandbox once around a command that does
// nothing. Fleet still checks that it holds before every run.
func checkFleetSandbox(ctx context.Context) (string, error) {
	if runtime.GOOS != "darwin" {
		return readyCodePlatform, errors.New(runtime.GOOS)
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true")
	cmd.Env = []string{} // it needs nothing of Alice's
	out, err := cmd.CombinedOutput()
	if err != nil {
		return readyCodeSandbox, errors.New(fleetClip(strings.TrimSpace(err.Error()+" "+string(out)), 200))
	}
	return "", nil
}

func checkFleetReadiness(ctx context.Context, in readinessInput) FleetReadiness {
	ctx, cancel := context.WithTimeout(ctx, fleetReadinessTimeout)
	defer cancel()
	r := FleetReadiness{CheckedAt: time.Now(), RunAs: toolIdentity(), Mode: fleetContainmentSandbox, Projects: len(in.Projects), Tasks: in.Tasks}
	add := func(f FleetReadinessFinding) { r.Findings = append(r.Findings, f) }
	finish := func() FleetReadiness {
		rank := []string{readinessBlocker, readinessWarning, readinessInfo}
		slices.SortStableFunc(r.Findings, func(a, b FleetReadinessFinding) int {
			return slices.Index(rank, a.Severity) - slices.Index(rank, b.Severity)
		})
		r.Ready = r.count(readinessBlocker) == 0
		if r.Findings == nil {
			r.Findings = []FleetReadinessFinding{}
		}
		return r
	}

	if in.Config.off() {
		r.Mode = fleetContainmentOff
		add(FleetReadinessFinding{Code: readyCodeOff, Severity: readinessInfo})
		return finish()
	}
	if reflect.ValueOf(in.Config).IsZero() {
		add(FleetReadinessFinding{Code: readyCodeDefault, Severity: readinessInfo})
	}
	rules, rulesErr := in.Config.verifyRules()
	if err := errors.Join(in.BuildErr, rulesErr); err != nil || in.Box == nil {
		f := FleetReadinessFinding{Code: readyCodeInvalidConfig, Severity: readinessBlocker}
		if err != nil {
			f.Detail = fleetClip(err.Error(), 300)
		}
		add(f)
		return finish()
	}
	sandbox := in.Sandbox
	if sandbox == nil {
		sandbox = checkFleetSandbox
	}
	if code, err := sandbox(ctx); err != nil {
		add(FleetReadinessFinding{Code: code, Severity: readinessBlocker, Detail: err.Error()})
	}

	// Without the credential nothing runs at all, so it is said once when no
	// project brings its own.
	var lacking []string
	for _, p := range in.Projects {
		if !agentCredentialSet(in.Box, p, in.Tools[p.ID]) {
			lacking = append(lacking, p.ID)
		}
	}
	if len(lacking) == len(in.Projects) {
		lacking = nil
		if !agentCredentialSet(in.Box, fleet.Project{}, FleetProjectToolsConfig{}) {
			lacking = []string{""}
		}
	}
	for _, id := range lacking {
		add(FleetReadinessFinding{Code: readyCodeAgent, Severity: readinessBlocker, Project: id, Names: agentCredentialNames(in.Box)})
	}

	if token := in.Config.readTokenEnv(); !hostEnvSet(in.Box, token) {
		add(FleetReadinessFinding{Code: readyCodeReadToken, Severity: readinessInfo, Names: []string{token}})
	}
	for _, p := range in.Projects {
		if ctx.Err() != nil {
			break
		}
		if missing := missingTaskEnv(in.Box, p); len(missing) > 0 {
			add(FleetReadinessFinding{Code: readyCodeTaskEnv, Severity: readinessBlocker, Project: p.ID, Names: missing})
		}
		r.Findings = append(r.Findings, verifyCommandFindings(in.Box, rules, p, in.Tools[p.ID])...)
	}
	return finish()
}

// ── credentials: whether they are set, never what they are ───────────────────

func hostEnvSet(box *fleet.Containment, name string) bool {
	lookup := box.LookupEnv
	if lookup == nil {
		lookup = os.LookupEnv
	}
	v, _ := lookup(name)
	return v != ""
}

func envSpecNames(spec string) (name, host string) {
	name, host, renamed := strings.Cut(spec, "=")
	if !renamed {
		host = name
	}
	return name, host
}

func agentCredentialSpecs(box *fleet.Containment) []string {
	if len(box.AgentEnv) > 0 {
		return box.AgentEnv
	}
	return fleet.DefaultAgentEnv
}

func agentCredentialNames(box *fleet.Containment) []string {
	var names []string
	for _, spec := range agentCredentialSpecs(box) {
		_, host := envSpecNames(spec)
		names = append(names, host)
	}
	return names
}

// agentCredentialSet reports whether the agent of a project's ship task gets
// a credential: from the host, or from what the project is handed.
func agentCredentialSet(box *fleet.Containment, p fleet.Project, tools FleetProjectToolsConfig) bool {
	given := map[string]bool{}
	for _, spec := range slices.Concat(box.TaskEnv, p.TaskEnv) {
		name, host := envSpecNames(spec)
		given[name] = given[name] || hostEnvSet(box, host)
	}
	env := toolEnvironmentFrom(nil, toolBaseEnv(), tools, nil)
	for _, spec := range agentCredentialSpecs(box) {
		name, host := envSpecNames(spec)
		if given[name] || hostEnvSet(box, host) || envValue(env, name) != "" {
			return true
		}
	}
	return false
}

func missingTaskEnv(box *fleet.Containment, p fleet.Project) []string {
	var missing []string
	for _, spec := range p.TaskEnv {
		if _, host := envSpecNames(spec); !hostEnvSet(box, host) {
			missing = append(missing, host)
		}
	}
	return missing
}

// ── verify commands ──────────────────────────────────────────────────────────

// verifyCommandFindings looks for what the sandbox is known to refuse in a
// project's verify commands and, one level down, the scripts they name.
func verifyCommandFindings(box *fleet.Containment, rules []compiledVerifyRule, p fleet.Project, tools FleetProjectToolsConfig) []FleetReadinessFinding {
	var out []FleetReadinessFinding
	seen := map[string]bool{}
	add := func(f FleetReadinessFinding, command string) {
		f.Project, f.Severity = p.ID, readinessWarning
		f.Command = redactToolText(command, tools, toolBaseEnv(), 200)
		if key := f.Code + "\x00" + f.Detail + "\x00" + command; !seen[key] {
			seen[key] = true
			out = append(out, f)
		}
	}
	godot, home := false, false
	for _, command := range p.VerifyCommands {
		type source struct{ file, text string }
		sources := []source{{"", command}}
		for file, text := range verifyScripts(p.RepoPath, command) {
			sources = append(sources, source{file, text})
		}
		slices.SortFunc(sources, func(a, b source) int { return strings.Compare(a.file, b.file) })
		for _, src := range sources {
			whole := command + "\n" + src.text
			home = home || strings.Contains(whole, "HOME=")
			godot = godot || strings.Contains(strings.ToLower(src.text), "godot")
			for _, rule := range rules {
				if rule.pattern.MatchString(src.text) && (rule.unless == nil || !rule.unless.MatchString(whole)) {
					add(FleetReadinessFinding{Code: rule.id, File: src.file}, command)
				}
			}
			for _, path := range deniedPaths(box, whole, src.text) {
				add(FleetReadinessFinding{Code: readyCodeDeniedPath, File: src.file, Detail: path}, command)
			}
			for _, port := range box.DenyLocalPorts {
				n := strconv.Itoa(port)
				if regexp.MustCompile(`(?:localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1\]):` + n + `\b`).MatchString(src.text) {
					add(FleetReadinessFinding{Code: readyCodeDeniedPort, File: src.file, Detail: n}, command)
				}
			}
		}
	}
	// A Godot project whose commands do not show how they run it.
	if !godot && !home && len(p.VerifyCommands) > 0 && p.RepoPath != "" {
		if _, err := os.Stat(filepath.Join(p.RepoPath, "project.godot")); err == nil {
			add(FleetReadinessFinding{Code: readyCodeGodotIndirect}, strings.Join(p.VerifyCommands, "; "))
		}
	}
	return out
}

// verifyScripts returns the shell scripts of the repository a command names,
// without their comment lines. Nothing outside the repository is opened.
func verifyScripts(repo, command string) map[string]string {
	if repo == "" {
		return nil
	}
	root, err := os.OpenRoot(repo)
	if err != nil {
		return nil
	}
	defer root.Close()
	found := map[string]string{}
	for _, word := range strings.FieldsFunc(command, func(r rune) bool { return strings.ContainsRune(" \t\n;&|()\"'", r) }) {
		name := filepath.Clean(word)
		if !filepath.IsLocal(name) || found[name] != "" {
			continue
		}
		info, err := root.Stat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() > fleetReadinessFileLimit {
			continue
		}
		f, err := root.Open(name)
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(f, fleetReadinessFileLimit))
		f.Close()
		first, _, _ := strings.Cut(string(body), "\n")
		shell := strings.HasSuffix(name, ".sh") || (strings.HasPrefix(first, "#!") && strings.Contains(first, "sh"))
		if err != nil || !shell {
			continue
		}
		var lines []string
		for _, line := range strings.Split(string(body), "\n") {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
				lines = append(lines, line)
			}
		}
		found[name] = strings.Join(lines, "\n")
	}
	return found
}

// deniedPaths are the unreadable places text names. They say nothing once the
// command moves HOME, which is what most of them hang on.
func deniedPaths(box *fleet.Containment, whole, text string) []string {
	if strings.Contains(whole, "HOME=") {
		return nil
	}
	home := box.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	short := func(s string) string {
		if home != "" {
			s = strings.ReplaceAll(s, home+"/", "~/")
		}
		return s
	}
	text = short(strings.NewReplacer(`\`, "", `"`, "", "'", "", "${HOME}", "~", "$HOME", "~").Replace(text))
	allowed := []string{"~/.config/git"}
	for _, p := range box.ExtraWrite {
		allowed = append(allowed, short(p))
	}
	for _, p := range allowed {
		text = strings.ReplaceAll(text, strings.TrimSuffix(p, "/"), "")
	}
	var out []string
	for _, p := range slices.Concat(fleet.DefaultDenyRead, box.DenyRead) {
		p, wild := strings.CutSuffix(short(p), "*")
		if len(p) < 3 {
			continue
		}
		for rest := text; ; {
			_, after, ok := strings.Cut(rest, p)
			if !ok {
				break
			}
			if wild || after == "" || !regexp.MustCompile(`^[\w.-]`).MatchString(after) {
				out = append(out, p)
				break
			}
			rest = after
		}
	}
	return out
}

// ── in the service ───────────────────────────────────────────────────────────

// Readiness runs the check with the service's own environment, which is the
// one its tasks get.
func (f *FleetService) Readiness(ctx context.Context) (FleetReadiness, error) {
	projects, err := f.Store.ListProjects(ctx)
	if err != nil {
		return FleetReadiness{}, err
	}
	tasks, err := f.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{
		fleet.StatusHeld, fleet.StatusQueued, fleet.StatusRunning, fleet.StatusVerifying,
	}})
	if err != nil {
		return FleetReadiness{}, err
	}
	in := readinessInput{Config: f.Config.Containment, Box: f.Runner.Containment, Tools: f.Config.ProjectTools, Projects: projects}
	if in.Box != nil && in.Config.off() {
		in.Config.Mode = "" // what the runner does counts
	}
	for _, t := range tasks {
		if t.Shape == fleet.ShapeShip {
			in.Tasks.add(string(t.Status), 1)
		}
	}
	return checkFleetReadiness(ctx, in), nil
}

func (c *FleetReadinessTasks) add(status string, n int) {
	switch fleet.Status(status) {
	case fleet.StatusQueued:
		c.Queued += n
	case fleet.StatusHeld:
		c.Held += n
	case fleet.StatusRunning, fleet.StatusVerifying:
		c.Active += n
	}
}

// fleetNotReadyError keeps work that Alice would start by itself waiting,
// instead of turning all of it into tasks that stop at once.
type fleetNotReadyError struct{ Reason string }

func (e *fleetNotReadyError) Error() string {
	return "ship tasks cannot run in the sandbox: " + e.Reason
}

// shipReady returns a *fleetNotReadyError when a ship task of the project is
// certain to stop before its agent starts. A batch and a task waiting on
// dependencies then stay as they are and go on by themselves once it is
// fixed. A task the owner sends by hand is not refused: it stops at
// needs_decision and says what is missing.
func (f *FleetService) shipReady(ctx context.Context, p fleet.Project) error {
	box := f.Runner.Containment
	if box == nil {
		return nil
	}
	if !agentCredentialSet(box, p, f.Config.ProjectTools[p.ID]) {
		return &fleetNotReadyError{fleet.MissingCredentialPrefix + strings.Join(agentCredentialNames(box), " / ")}
	}
	if missing := missingTaskEnv(box, p); len(missing) > 0 {
		return &fleetNotReadyError{fleet.MissingCredentialPrefix + strings.Join(missing, ", ")}
	}
	if _, err := checkFleetSandbox(ctx); err != nil && ctx.Err() == nil {
		return &fleetNotReadyError{"sandbox-exec: " + err.Error()}
	}
	return nil
}

// logReadiness writes the check to the log as the service starts.
func (f *FleetService) logReadiness(ctx context.Context) (FleetReadiness, error) {
	r, err := f.Readiness(ctx)
	if err != nil {
		log.Printf("⚠️ Warning: fleet readiness check: %v", err)
		return r, err
	}
	messages, err := newBundledI18nManager("en")
	if err != nil {
		return r, err
	}
	r.localize(func(key string) string { return messages.GetMessage("en", key, nil) })
	for _, line := range r.Findings {
		if line.Severity != readinessInfo {
			log.Printf("⚠️ Warning: fleet readiness: %s", line.Message)
		}
	}
	return r, nil
}

// fleetReadinessNotice tells the owner, once per start, what will keep ship
// tasks from working. Silence means nothing was found.
func (t *TelegramBot) fleetReadinessNotice(r FleetReadiness) {
	if t.fleetNotices == nil || t.fleetNotices.Owner == 0 || r.count(readinessBlocker)+r.count(readinessWarning) == 0 {
		return
	}
	owner := t.fleetNotices.Owner
	text := r.text(func(key string) string { return t.fleetNotices.Localize(owner, key, nil) }, fleetReadinessTextLimit)
	if _, err := t.fleetNotices.Messenger.SendCard(chatKey{chatID: owner}, text, nil); err != nil {
		log.Printf("[fleet] send the readiness notice: %v", err)
	}
}

// ── words ────────────────────────────────────────────────────────────────────

func (f FleetReadinessFinding) message(loc func(string) string) string {
	key := "fleet_readiness_" + f.Code
	text := loc(key)
	if text == key {
		key = "fleet_readiness_rule_" + f.Code
		if text = loc(key); text == key {
			text = strings.ReplaceAll(loc("fleet_readiness_"+readyCodeCustomRule), "{rule}", f.Code)
		}
	}
	text = strings.NewReplacer("{names}", strings.Join(f.Names, " / "), "{detail}", f.Detail).Replace(text)
	if f.Command != "" {
		text += "\n" + strings.ReplaceAll(loc("fleet_readiness_command"), "{command}", f.Command)
	}
	if f.File != "" {
		text += strings.ReplaceAll(loc("fleet_readiness_file"), "{file}", f.File)
	}
	if f.Project != "" {
		text = "[" + f.Project + "] " + text
	}
	return text
}

func (r *FleetReadiness) localize(loc func(string) string) {
	findings := slices.Clone(r.Findings)
	for i := range findings {
		findings[i].Message = findings[i].message(loc)
	}
	r.Findings = findings
}

// text is the whole report for a person. limit 0 means no limit.
func (r FleetReadiness) text(loc func(string) string, limit int) string {
	head := "fleet_readiness_head_ready"
	switch {
	case !r.Ready:
		head = "fleet_readiness_head_blocked"
	case r.count(readinessWarning) > 0:
		head = "fleet_readiness_head_warnings"
	}
	count := strings.NewReplacer("{blockers}", strconv.Itoa(r.count(readinessBlocker)), "{warnings}", strconv.Itoa(r.count(readinessWarning)),
		"{projects}", strconv.Itoa(r.Projects), "{queued}", strconv.Itoa(r.Tasks.Queued), "{active}", strconv.Itoa(r.Tasks.Active),
		"{held}", strconv.Itoa(r.Tasks.Held), "{run_as}", r.RunAs)
	var b strings.Builder
	b.WriteString(count.Replace(loc(head)))
	if r.Tasks != (FleetReadinessTasks{}) && r.Mode != fleetContainmentOff {
		b.WriteString("\n" + count.Replace(loc("fleet_readiness_tasks")))
	}
	foot := "\n\n" + count.Replace(loc("fleet_readiness_foot"))
	icon := map[string]string{readinessBlocker: "⛔", readinessWarning: "⚠️", readinessInfo: "ℹ️"}
	for i, f := range r.Findings {
		line := "\n\n" + icon[f.Severity] + " " + f.message(loc)
		if limit > 0 && len([]rune(b.String()+line+foot)) > limit {
			b.WriteString("\n\n" + strings.ReplaceAll(loc("fleet_readiness_more"), "{count}", strconv.Itoa(len(r.Findings)-i)))
			break
		}
		b.WriteString(line)
	}
	return b.String() + foot
}

// ── before the upgrade ───────────────────────────────────────────────────────

const fleetReadinessCommand = "check-fleet-readiness"

// Exit codes of the command.
const (
	readinessExitReady    = 0
	readinessExitBlocked  = 1
	readinessExitError    = 2
	readinessExitWarnings = 3
)

// fleetReadinessCLI runs `alice check-fleet-readiness [--lang zh-TW|en] [--json]`
// in Alice's working directory. It is meant for the new binary while the old
// one is still serving: the database is opened read-only, so it is not
// migrated, no lock is taken and nothing is written.
func fleetReadinessCLI(args []string, stdout, stderr io.Writer) int {
	lang, asJSON := "zh-TW", false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--lang" && i+1 < len(args):
			i++
			lang = args[i]
		default:
			fmt.Fprintf(stderr, "usage: alice %s [--lang zh-TW|en] [--json]\n", fleetReadinessCommand)
			return readinessExitError
		}
	}
	messages, err := newBundledI18nManager("zh-TW")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return readinessExitError
	}
	loc := func(key string) string { return messages.GetMessage(lang, key, nil) }
	r, err := readinessFromFiles(context.Background())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return readinessExitError
	}
	if asJSON {
		r.localize(loc)
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(r)
	} else {
		_, err = fmt.Fprintln(stdout, r.text(loc, 0)+"\n"+loc("fleet_readiness_cli_note"))
	}
	switch {
	case err != nil:
		fmt.Fprintln(stderr, err)
		return readinessExitError
	case !r.Ready:
		return readinessExitBlocked
	case r.count(readinessWarning) > 0:
		return readinessExitWarnings
	}
	return readinessExitReady
}

func readinessFromFiles(ctx context.Context) (FleetReadiness, error) {
	config, err := readConfig()
	// As for the service: no program started from here inherits the login.
	scrubWebAuthEnv()
	if err != nil {
		return FleetReadiness{}, err
	}
	appDir, err := os.Getwd()
	if err != nil {
		return FleetReadiness{}, err
	}
	in := readinessInput{Config: config.Fleet.Containment, Tools: config.Fleet.ProjectTools}
	in.Box, in.BuildErr = in.Config.build(appDir, filepath.Join(filepath.Dir(config.DatabasePath), fleetStateDirName), config.DatabasePath, config.WebPort)
	if in.BuildErr == nil {
		_, suspects := fleet.NewSuspectMatcher(in.Config.SuspectRules)
		_, items := fleet.NewItemMatcher(in.Config.ExternalItemPatterns)
		in.BuildErr = errors.Join(suspects, items)
	}
	for id, tools := range in.Tools {
		if err := tools.validate(); err != nil {
			in.BuildErr = errors.Join(in.BuildErr, fmt.Errorf("fleet.project_tools.%s: %w", id, err))
		}
	}
	found := true
	if in.Projects, in.Tasks, found, err = readFleetForReadiness(ctx, config.DatabasePath); err != nil {
		return FleetReadiness{}, err
	}
	r := checkFleetReadiness(ctx, in)
	if !found {
		r.Findings = append(r.Findings, FleetReadinessFinding{Code: readyCodeNoDatabase, Severity: readinessInfo, Detail: config.DatabasePath})
	}
	return r, nil
}

// readFleetForReadiness reads the projects and counts the unfinished ship
// tasks of a database that may belong to an older version. found is false
// when there is no fleet in it.
func readFleetForReadiness(ctx context.Context, path string) (projects []fleet.Project, tasks FleetReadinessTasks, found bool, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, tasks, false, err
	}
	if _, err := os.Stat(abs); errors.Is(err, os.ErrNotExist) {
		return nil, tasks, false, nil
	} else if err != nil {
		return nil, tasks, false, err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro"}).String())
	if err != nil {
		return nil, tasks, false, err
	}
	defer db.Close()
	has := func(query string, args ...any) (bool, error) {
		var n int
		err := db.QueryRowContext(ctx, query, args...).Scan(&n)
		return n > 0, err
	}
	if found, err = has(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'fleet_projects'`); err != nil || !found {
		return nil, tasks, false, err
	}
	// Added by the version that brought the sandbox.
	taskEnv := `'[]'`
	if ok, err := has(`SELECT COUNT(*) FROM pragma_table_info('fleet_projects') WHERE name = 'task_env'`); err != nil {
		return nil, tasks, true, err
	} else if ok {
		taskEnv = "task_env"
	}
	rows, err := db.QueryContext(ctx, `SELECT id, name, repo_path, verify_commands, `+taskEnv+` FROM fleet_projects ORDER BY id`)
	if err != nil {
		return nil, tasks, true, err
	}
	defer rows.Close()
	for rows.Next() {
		var p fleet.Project
		var verify, env string
		if err := rows.Scan(&p.ID, &p.Name, &p.RepoPath, &verify, &env); err != nil {
			return nil, tasks, true, err
		}
		if err := errors.Join(json.Unmarshal([]byte(verify), &p.VerifyCommands), json.Unmarshal([]byte(env), &p.TaskEnv)); err != nil {
			return nil, tasks, true, fmt.Errorf("project %s: %w", p.ID, err)
		}
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, tasks, true, err
	}
	counts, err := db.QueryContext(ctx, `SELECT status, COUNT(*) FROM fleet_tasks WHERE shape = ? GROUP BY status`, string(fleet.ShapeShip))
	if err != nil {
		return nil, tasks, true, err
	}
	defer counts.Close()
	for counts.Next() {
		var status string
		var n int
		if err := counts.Scan(&status, &n); err != nil {
			return nil, tasks, true, err
		}
		tasks.add(status, n)
	}
	return projects, tasks, true, counts.Err()
}
