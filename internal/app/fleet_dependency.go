package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// The dependency rules. A milestone batch and a single dispatch both read an
// issue's dependencies through judgeDependencies, so they agree on what
// holds an issue back.

// Why one dependency holds an issue back.
const (
	dependencyOpen         = "open"                  // still open: its work is to come
	dependencyClosePending = "close_pending"         // still open, but the task that handled it is done and merged
	dependencyNotCompleted = "not_completed"         // closed without being done: the work is not coming
	dependencyCycle        = "cycle"                 // it depends, in turn, on the issue itself
	dependencySelf         = "self"                  // the issue names itself
	dependencyNotLanded    = "not_landed"            // closed as done, but its work is not in the target branch yet
	dependencyIssueBusy    = "issue_busy"            // another task is handling the waiting issue itself
	dependencyNotReady     = "containment_not_ready" // nothing holds it back, but ship tasks cannot run; see shipReady
	dependencyUnknown      = "unknown"               // it could not be read, so nothing may be assumed
)

// dependencySeverity orders the reasons: with several, the first one here
// names the wait. Those only the owner can clear come first.
var dependencySeverity = []string{
	dependencySelf, dependencyCycle, dependencyNotCompleted, dependencyIssueBusy, dependencyClosePending,
	dependencyOpen, dependencyNotLanded, dependencyUnknown,
}

// issueDependency is one dependency that holds an issue back.
type issueDependency struct {
	Issue  int    `json:"issue"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	URL    string `json:"url,omitempty"`
	// Task is the finished task whose issue is to be closed, when State is
	// dependencyClosePending.
	Task string `json:"task,omitempty"`
	err  error
}

// dependencyFollowLimit bounds how many issues a single dispatch reads to
// look for a cycle.
const dependencyFollowLimit = 50

// judgeDependencies returns the dependencies in body that hold issue number
// back, in the order given. A dependency is finished only when its issue is
// closed as completed. One that cannot be read is held against the issue
// with its error. lookup reads an issue; follow says whether an issue's own
// dependencies may be read to look for a cycle.
func judgeDependencies(number int, body string, markers []string, lookup func(int) (milestoneIssue, error), follow func(int) bool) []issueDependency {
	var leadsBack func(n int, seen map[int]bool) bool
	leadsBack = func(n int, seen map[int]bool) bool {
		if seen[n] || !follow(n) {
			return false
		}
		seen[n] = true
		issue, err := lookup(n)
		if err != nil || issue.closed() {
			return false
		}
		for _, dep := range parseDependencies(issue.Body, markers) {
			if dep == number || leadsBack(dep, seen) {
				return true
			}
		}
		return false
	}

	var unmet []issueDependency
	for _, n := range parseDependencies(body, markers) {
		dep := issueDependency{Issue: n}
		if n == number {
			dep.State = dependencySelf
			unmet = append(unmet, dep)
			continue
		}
		issue, err := lookup(n)
		dep.URL = issue.URL
		switch {
		case err != nil:
			dep.State, dep.Detail, dep.err = dependencyUnknown, fleetClip(firstLineOf(err.Error()), 300), err
		case issue.completed():
			continue
		case issue.closed():
			dep.State, dep.Detail = dependencyNotCompleted, issue.StateReason
		case leadsBack(n, map[int]bool{}):
			dep.State = dependencyCycle
		default:
			dep.State = dependencyOpen
		}
		unmet = append(unmet, dep)
	}
	return unmet
}

// dependencyState is the reason that names a wait with these blockers.
func dependencyState(unmet []issueDependency) string {
	for _, state := range dependencySeverity {
		if slices.ContainsFunc(unmet, func(d issueDependency) bool { return d.State == state }) {
			return state
		}
	}
	return ""
}

func dependencyIssues(unmet []issueDependency) []int {
	out := make([]int, 0, len(unmet))
	for _, d := range unmet {
		out = append(out, d.Issue)
	}
	return out
}

// dependencyPass is one look at GitHub, the task list and git. Issues read
// during it are remembered, so several waiting tasks share the reads.
type dependencyPass struct {
	f       *FleetService
	project fleet.Project
	issues  map[int]milestoneIssue
	errs    map[int]error
	tasks   []fleet.Task
	listed  bool
}

func (f *FleetService) newDependencyPass(project fleet.Project) *dependencyPass {
	return &dependencyPass{f: f, project: project, issues: map[int]milestoneIssue{}, errs: map[int]error{}}
}

func (p *dependencyPass) lookup(ctx context.Context, n int) (milestoneIssue, error) {
	if issue, ok := p.issues[n]; ok {
		return issue, nil
	}
	if err, ok := p.errs[n]; ok {
		return milestoneIssue{}, err
	}
	issue, err := p.f.Milestones.Host.Issue(ctx, p.project.RepoPath, n)
	if err != nil {
		p.errs[n] = err
		return milestoneIssue{}, err
	}
	p.issues[n] = issue
	return issue, nil
}

// unmet returns what holds an issue back. With landed set, dependencies that
// are closed as done must also be in the branch a task would start from.
func (p *dependencyPass) unmet(ctx context.Context, number int, body string, landed bool) []issueDependency {
	markers := p.f.Config.Milestone.withDefaults().DependencyMarkers
	lookup := func(n int) (milestoneIssue, error) { return p.lookup(ctx, n) }
	follow := func(int) bool { return len(p.issues)+len(p.errs) < dependencyFollowLimit }
	found := judgeDependencies(number, body, markers, lookup, follow)
	if len(found) > 0 || !landed {
		p.markClosePending(ctx, found)
		return found
	}
	return p.notLanded(ctx, number, parseDependencies(body, markers))
}

// listTasks reads the project's tasks, newest first, once per pass.
func (p *dependencyPass) listTasks(ctx context.Context) error {
	if p.listed {
		return nil
	}
	tasks, err := p.f.Store.ListTasks(ctx, fleet.TaskFilter{ProjectID: p.project.ID, Order: fleet.NewestFirst})
	if err != nil {
		return err
	}
	p.tasks, p.listed = tasks, true
	return nil
}

// markClosePending tells open dependencies whose work is merged, and which
// only need their issue closed, from those still to be done.
func (p *dependencyPass) markClosePending(ctx context.Context, unmet []issueDependency) {
	for i := range unmet {
		if unmet[i].State != dependencyOpen {
			continue
		}
		if err := p.listTasks(ctx); err != nil {
			return // "open" is still true
		}
		task, ok := newestShipTask(p.tasks, unmet[i].Issue)
		if !ok {
			continue
		}
		if open, ok := p.f.IssueSync.IssueOpen(ctx, task); ok && open.Landed {
			unmet[i].State, unmet[i].Task = dependencyClosePending, task.ID
		}
	}
}

// notLanded returns the finished dependencies whose work a task started now
// might not have. What a fleet task delivered is looked for in the target
// branch; work done outside the fleet is taken to be there once the remote
// has been read.
func (p *dependencyPass) notLanded(ctx context.Context, number int, deps []int) []issueDependency {
	if len(deps) == 0 {
		return nil
	}
	hold := func(n int, state, detail string, err error) issueDependency {
		if err != nil {
			detail = fleetClip(firstLineOf(err.Error()), 300)
		}
		return issueDependency{Issue: n, State: state, Detail: detail, URL: p.issues[n].URL, err: err}
	}
	if err := p.listTasks(ctx); err != nil {
		return []issueDependency{hold(deps[0], dependencyUnknown, "", err)}
	}

	var unmet []issueDependency
	commits := map[int]string{}
	byHand := false
	for _, n := range deps {
		task, ok := newestShipTask(p.tasks, n)
		switch {
		case !ok || task.Status == fleet.StatusFailed:
			byHand = true
		case task.Status != fleet.StatusDone:
			unmet = append(unmet, hold(n, dependencyNotLanded, task.ID, nil))
		case task.TrustMode.NeedsRemote() && task.PRNumber > 0:
			pr, err := p.f.Milestones.pullRequest(ctx, p.project.RepoPath, task.PRNumber)
			switch {
			case err != nil:
				unmet = append(unmet, hold(n, dependencyUnknown, "", fmt.Errorf("read PR #%d: %w", task.PRNumber, err)))
			case !pr.Merged():
				unmet = append(unmet, hold(n, dependencyNotLanded, fmt.Sprintf("PR #%d", task.PRNumber), nil))
			case pr.MergeCommit != "":
				commits[n] = pr.MergeCommit
			default:
				byHand = true
			}
		case task.Branch != "":
			// Approving a local-only task fast-forwards the target to the
			// task's branch. A branch deleted since proves nothing.
			if sha := fleetCommit(ctx, p.project.RepoPath, "refs/heads/"+task.Branch); sha != "" {
				commits[n] = sha
			} else {
				byHand = true
			}
		}
	}
	if len(unmet) > 0 {
		return unmet
	}

	missing := func() []int {
		base := fleetStartCommit(ctx, p.project)
		var out []int
		for _, n := range deps {
			if sha := commits[n]; sha != "" && !fleetContains(ctx, p.project.RepoPath, base, sha) {
				out = append(out, n)
			}
		}
		return out
	}
	lacking := missing()
	if (len(lacking) > 0 || byHand) && p.project.Remote != "" && !p.f.Config.NoBaseFetch {
		// The task's own fetch starts from old refs when it fails, so the
		// work has to be seen here first.
		if err := p.f.fetchTarget(ctx, p.project); err != nil {
			return []issueDependency{hold(deps[0], dependencyUnknown, "", err)}
		}
		lacking = missing()
	}
	for _, n := range lacking {
		unmet = append(unmet, hold(n, dependencyNotLanded, p.project.DefaultBranch, nil))
	}
	return unmet
}

// newestShipTask is the project's latest ship task for an issue that was not
// thrown away. tasks are newest first.
func newestShipTask(tasks []fleet.Task, issue int) (fleet.Task, bool) {
	for _, t := range tasks {
		if t.Shape == fleet.ShapeShip && t.Status != fleet.StatusCancelled &&
			t.Source.Kind == fleet.SourceIssue && t.Source.IssueNumber == issue {
			return t, true
		}
	}
	return fleet.Task{}, false
}

// ── git ──────────────────────────────────────────────────────────────────────

func fleetGit(ctx context.Context, dir string, timeout time.Duration, args ...string) (string, error) {
	out, err := runProcessOutput(ctx, ProcessOptions{Dir: dir, Timeout: timeout, OutputLimit: 64 << 10}, "git", args...)
	return strings.TrimSpace(string(out)), err
}

// fleetCommit is the commit a revision names, or "".
func fleetCommit(ctx context.Context, dir, rev string) string {
	sha, err := fleetGit(ctx, dir, 30*time.Second, "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return sha
}

func fleetContains(ctx context.Context, dir, descendant, ancestor string) bool {
	if descendant == "" || ancestor == "" {
		return false
	}
	_, err := fleetGit(ctx, dir, 30*time.Second, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// fleetStartCommit is the commit a new task of the project would start from.
// It follows alice-core's chooseBase.
func fleetStartCommit(ctx context.Context, p fleet.Project) string {
	local := fleetCommit(ctx, p.RepoPath, "refs/heads/"+p.DefaultBranch)
	if p.Remote == "" {
		return local
	}
	remote := fleetCommit(ctx, p.RepoPath, "refs/remotes/"+p.Remote+"/"+p.DefaultBranch)
	switch {
	case remote == "":
		return local
	case local == "", fleetContains(ctx, p.RepoPath, remote, local):
		return remote
	case fleetContains(ctx, p.RepoPath, local, remote), p.TrustMode == fleet.TrustLocalOnly:
		return local
	}
	return remote
}

const defaultDependencyFetchTimeout = 2 * time.Minute

// fetchTarget updates the remote-tracking ref of the project's target
// branch. No local branch moves.
func (f *FleetService) fetchTarget(ctx context.Context, p fleet.Project) error {
	timeout := time.Duration(f.Config.BaseFetchTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = defaultDependencyFetchTimeout
	}
	_, err := fleetGit(ctx, p.RepoPath, timeout, "fetch", "--no-tags", p.Remote,
		"+refs/heads/"+p.DefaultBranch+":refs/remotes/"+p.Remote+"/"+p.DefaultBranch)
	if err != nil {
		return fmt.Errorf("fetch %s/%s: %w", p.Remote, p.DefaultBranch, err)
	}
	return nil
}

var githubRemoteRe = regexp.MustCompile(`^(?:https://(?:[^/@]+@)?github\.com/|(?:ssh://)?git@github\.com[^:/]*[:/])([\w.-]+/[\w.-]+?)(?:\.git)?/?$`)

// fleetIssueURL is the web address of an issue in the project's GitHub
// repository, or "" when its remote is not one.
func fleetIssueURL(ctx context.Context, p fleet.Project, number int) string {
	if p.Remote == "" {
		return ""
	}
	remote, err := fleetGit(ctx, p.RepoPath, 30*time.Second, "remote", "get-url", p.Remote)
	if err != nil {
		return ""
	}
	m := githubRemoteRe.FindStringSubmatch(remote)
	if m == nil {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/issues/%d", m[1], number)
}

// dependencyError joins the errors of dependencies that could not be read.
func dependencyError(number int, unmet []issueDependency) error {
	var errs []error
	for _, d := range unmet {
		if d.err != nil {
			errs = append(errs, fmt.Errorf("fleet: read #%d, which #%d depends on: %w", d.Issue, number, d.err))
		}
	}
	return errors.Join(errs...)
}
