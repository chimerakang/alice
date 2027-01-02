package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/chimerakang/alice-core/fleet"
)

// Keeping ship tasks inside their checkout until the owner approves
// (issue #208). The barrier itself is fleet.Containment; this is what Alice
// tells it to protect, and what the owner can do with the actions a task
// declared instead of performing.

// FleetContainmentConfig is fleet.containment in config.json. The zero value
// contains ship tasks with the defaults below.
type FleetContainmentConfig struct {
	// Mode is "sandbox" (default when empty) or "off".
	Mode string `json:"mode"`
	// AgentEnv names the agent's own credential, as NAME or NAME=HOST_NAME.
	// Empty means CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY.
	AgentEnv []string `json:"agent_env"`
	// InheritEnv replaces the host variables every task gets.
	InheritEnv []string `json:"inherit_env"`
	// TaskEnv is delivered to every ship task. Per-project lists are set in
	// the project's settings.
	TaskEnv []string `json:"task_env"`
	// GitHubReadTokenEnv names the host variable holding a read-only GitHub
	// token, handed to tasks as GH_TOKEN. Empty means
	// ALICE_GITHUB_READ_TOKEN; unset on the host means no token.
	GitHubReadTokenEnv string `json:"github_read_token_env"`
	// DenyRead adds paths tasks must not read.
	DenyRead []string `json:"deny_read"`
	// ExtraWrite adds directories tasks may write.
	ExtraWrite []string `json:"extra_write"`
	// DenyLocalPorts adds loopback ports tasks may not connect to.
	DenyLocalPorts []int `json:"deny_local_ports"`
	// SeedFiles are copied into the agent's private config directory. Nil
	// means the owner's global CLAUDE.md.
	SeedFiles []string `json:"seed_files"`
	// SuspectRules replaces the patterns that flag a task's tool calls.
	SuspectRules []fleet.SuspectRule `json:"suspect_rules"`
	// VerifyRules replaces the patterns of verify commands the readiness
	// check warns about; see fleet_readiness.go.
	VerifyRules []FleetVerifyRule `json:"verify_rules"`
	// ExternalItemPatterns replaces the patterns that mark an acceptance
	// item as an external write, done only after approval.
	ExternalItemPatterns []string `json:"external_item_patterns"`
}

const (
	fleetContainmentSandbox = "sandbox"
	fleetContainmentOff     = "off"

	defaultFleetReadTokenEnv = "ALICE_GITHUB_READ_TOKEN"
	// defaultDashboardPort proxies to Alice's API (docker-compose.yml).
	defaultDashboardPort = 3939
)

// fleetStateDirName holds the contained tasks' own directories, beside the
// database.
const fleetStateDirName = "fleet-state"

// fleetAliceSecrets are Alice's own files no task may read, besides the
// configured database: relative to its working directory unless they start
// with "~". The logs are where the documented start command and the macOS
// service write them, and a launch agent may carry credentials.
var fleetAliceSecrets = []string{
	"config.json*", ".env*", "alice.log*", "alice.db*", "hermes.db*",
	"~/Library/Logs/Alice", "~/Library/LaunchAgents",
}

var defaultFleetSeedFiles = []string{"~/.claude/CLAUDE.md"}

// off reports whether ship tasks run with Alice's own access.
func (c FleetContainmentConfig) off() bool {
	return strings.EqualFold(strings.TrimSpace(c.Mode), fleetContainmentOff)
}

// readTokenEnv names the host variable of the read-only GitHub token.
func (c FleetContainmentConfig) readTokenEnv() string {
	if name := strings.TrimSpace(c.GitHubReadTokenEnv); name != "" {
		return name
	}
	return defaultFleetReadTokenEnv
}

// build returns the containment for ship tasks, or nil when it is off.
// appDir is Alice's working directory, where its secrets live.
func (c FleetContainmentConfig) build(appDir, stateRoot, databasePath, webPort string) (*fleet.Containment, error) {
	switch strings.ToLower(strings.TrimSpace(c.Mode)) {
	case fleetContainmentOff:
		return nil, nil
	case "", fleetContainmentSandbox:
	default:
		return nil, fmt.Errorf("fleet.containment.mode %q: must be %q or %q", c.Mode, fleetContainmentSandbox, fleetContainmentOff)
	}
	abs := func(p string) string {
		if filepath.IsAbs(p) || strings.HasPrefix(p, "~") {
			return p
		}
		return filepath.Join(appDir, p)
	}
	// A trailing "*" covers backups and SQLite's side files.
	deny := []string{}
	for _, p := range fleetAliceSecrets {
		deny = append(deny, abs(p))
	}
	if databasePath != "" {
		deny = append(deny, abs(databasePath)+"*", filepath.Join(filepath.Dir(abs(databasePath)), "config")+"*")
	}
	for _, p := range c.DenyRead {
		deny = append(deny, abs(p))
	}
	ports := append([]int{defaultDashboardPort}, c.DenyLocalPorts...)
	if n, err := strconv.Atoi(strings.TrimSpace(webPort)); err == nil {
		ports = append(ports, n)
	}
	taskEnv := append([]string{"GH_TOKEN=" + c.readTokenEnv()}, c.TaskEnv...)
	for _, spec := range append(append([]string{}, taskEnv...), c.AgentEnv...) {
		if err := fleet.ValidateEnvSpec(spec); err != nil {
			return nil, fmt.Errorf("fleet.containment: %w", err)
		}
	}
	seed := c.SeedFiles
	if seed == nil {
		seed = defaultFleetSeedFiles
	}
	return &fleet.Containment{
		StateRoot: stateRoot, AgentEnv: c.AgentEnv, InheritEnv: c.InheritEnv, TaskEnv: taskEnv,
		DenyRead: deny, ExtraWrite: c.ExtraWrite, DenyLocalPorts: ports, SeedFiles: seed,
		Issues: fleet.GitHubIssues{},
	}, nil
}

// ── Alice's own git in a task's checkout ─────────────────────────────────────

// errFleetCheckoutInUse is returned for git in a checkout whose contained
// agent or checks are running.
var errFleetCheckoutInUse = errors.New("the task is running in its checkout")

// fleetCheckoutGitArgs pins git, run by Alice in a task's checkout, to the
// git directory of the owner's repository. While a contained task runs, the
// checkout's .git file points to a repository the task can write, and git
// there, outside the sandbox, would trust what it finds. So that case is
// refused, and what was read here is what git uses even if the file changes
// before git starts. A directory that is not a linked worktree needs nothing.
func fleetCheckoutGitArgs(dir string) ([]string, error) {
	link := filepath.Join(dir, ".git")
	info, err := os.Lstat(link)
	if err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	body, err := os.ReadFile(link)
	if err != nil {
		return nil, err
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(body)), "gitdir: ")
	if !ok {
		return nil, fmt.Errorf("%s is not the file git makes for a worktree", link)
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	if slices.Contains(strings.Split(filepath.ToSlash(filepath.Clean(gitDir)), "/"), fleetStateDirName) {
		return nil, errFleetCheckoutInUse
	}
	return []string{"--git-dir=" + gitDir, "--work-tree=" + dir}, nil
}

// fleetCheckoutDirty reports whether a checkout holds work that is not
// committed. For one whose task is running it asks the fleet, which reads it
// safely; the task's own commits count as uncommitted there.
func fleetCheckoutDirty(ctx context.Context, svc *FleetService, dir, taskID string) (bool, error) {
	out, err := fleetReviewGit(ctx, dir, nil, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=dirty")
	if errors.Is(err, errFleetCheckoutInUse) && taskID != "" {
		d, err := svc.SharedDiff(ctx, taskID)
		return err == nil && !diffIsEmpty(d), err
	}
	return strings.TrimSpace(out) != "", err
}

// ── what a task declared and what it was flagged for ─────────────────────────

const fleetOpRunExternal = "run-external"

// ApproveWithActions lands a task and then carries out the external actions
// the owner selected. A selection the task did not declare refuses the whole
// approval. An action that fails does not undo the landing: its error is
// kept on the action, where it can be run again.
func (f *FleetService) ApproveWithActions(ctx context.Context, actor fleet.Actor, taskID string, merge bool, ids []string) (fleet.Task, error) {
	if len(ids) > 0 {
		if err := f.Commander.CheckExternalSelection(ctx, taskID, ids); err != nil {
			return fleet.Task{}, err
		}
	}
	task, err := f.Approve(ctx, actor, taskID, merge)
	if err != nil || len(ids) == 0 || task.Status != fleet.StatusDone {
		return task, err
	}
	if _, err := f.Commander.RunExternalActions(ctx, actor, taskID, ids); err != nil {
		fleetLogExternalFailure(taskID, err)
	}
	return task, nil
}

// RunExternalActions carries out selected actions of a task already done:
// a retry, or a task whose delivery needed no approval step.
func (f *FleetService) RunExternalActions(ctx context.Context, actor fleet.Actor, taskID string, ids []string) (fleet.Task, error) {
	states, err := f.Commander.RunExternalActions(ctx, actor, taskID, ids)
	if err != nil && states == nil {
		return fleet.Task{}, err
	}
	if err != nil {
		fleetLogExternalFailure(taskID, err)
	}
	return f.Store.GetTask(ctx, taskID)
}

// pendingExternal counts the declared actions not yet carried out.
func pendingExternal(states []fleet.ExternalActionState) int {
	n := 0
	for _, s := range states {
		if !s.OK {
			n++
		}
	}
	return n
}

// externalMatcher recognizes the acceptance items a task of this shape only
// declares. A scout has none: it changes nothing anywhere.
func (f *FleetService) externalMatcher(shape fleet.Shape) func(string) bool {
	if shape == fleet.ShapeScout {
		return nil
	}
	return f.ExternalItems.External
}

// errFleetNotContained says that a task was not shown to have run contained.
var errFleetNotContained = errors.New("the task's run was not shown to be contained")

// FleetContainmentPassed implements fleetContainmentGate for automatic
// delivery (#241). The answer comes from what was recorded as the task ran,
// never from today's settings: every agent run and every round of verify
// commands must have been in the sandbox. The isolation is that of the whole
// task, so it holds for any commit of it; when it does not hold the error
// wraps errFleetNotContained and says why.
func (f *FleetService) FleetContainmentPassed(ctx context.Context, taskID, headSHA string) (bool, error) {
	if strings.TrimSpace(headSHA) == "" {
		return false, fmt.Errorf("%w: no commit was named", errFleetNotContained)
	}
	iso, err := f.Store.Isolation(ctx, taskID)
	if err != nil {
		return false, err
	}
	if !iso.Contained {
		return false, fmt.Errorf("%w: %s", errFleetNotContained, iso.Reason)
	}
	return true, nil
}

// Suspicions are the tool calls a task was flagged for, oldest first.
func (f *FleetService) Suspicions(ctx context.Context, taskID string) ([]fleet.Suspicion, error) {
	events, err := f.taskEvents(ctx, taskID)
	if err != nil {
		return nil, err
	}
	return suspicionsOf(events), nil
}

func suspicionsOf(events []fleet.Event) []fleet.Suspicion {
	var out []fleet.Suspicion
	for _, ev := range events {
		if ev.Type != fleet.EventSuspicious {
			continue
		}
		var s fleet.Suspicion
		if json.Unmarshal(ev.Payload, &s) == nil {
			out = append(out, s)
		}
	}
	return out
}

func fleetLogExternalFailure(taskID string, err error) {
	log.Printf("[fleet] external actions of task %s: %v", taskID, err)
}
