package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/chimerakang/alice-core/fleet"
)

// ghAutoForge is the autoDeliveryForge backed by the gh CLI. Its CI check
// stands in until alice-core#75 gives fleet.Forge its own; it is kept behind
// the interface so it can be swapped.
type ghAutoForge struct{}

type ghAutoPRJSON struct {
	Number      int    `json:"number"`
	URL         string `json:"url"`
	State       string `json:"state"`
	BaseRefName string `json:"baseRefName"`
	HeadRefName string `json:"headRefName"`
	HeadRefOid  string `json:"headRefOid"`
	MergeCommit *struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
}

const ghAutoPRFields = "number,url,state,baseRefName,headRefName,headRefOid,mergeCommit"

func (p ghAutoPRJSON) pr() autoPR {
	out := autoPR{Number: p.Number, URL: p.URL, State: p.State, BaseBranch: p.BaseRefName, HeadBranch: p.HeadRefName, HeadSHA: p.HeadRefOid}
	if p.MergeCommit != nil {
		out.MergeCommit = p.MergeCommit.OID
	}
	return out
}

func (ghAutoForge) FindPullRequest(ctx context.Context, dir, branch, base string) (autoPR, bool, error) {
	out, err := ghFleetRun(ctx, dir, "gh", "pr", "list", "--head", branch, "--base", base, "--state", "all", "--json", ghAutoPRFields)
	if err != nil {
		return autoPR{}, false, err
	}
	var list []ghAutoPRJSON
	if err := json.Unmarshal(out, &list); err != nil {
		return autoPR{}, false, fmt.Errorf("parse pr list: %w", err)
	}
	for _, p := range list {
		if p.HeadRefName == branch && p.BaseRefName == base {
			return p.pr(), true, nil
		}
	}
	return autoPR{}, false, nil
}

func (ghAutoForge) OpenPullRequest(ctx context.Context, dir string, pr fleet.PullRequest) (string, int, error) {
	return fleet.GitHub{}.OpenPullRequest(ctx, dir, pr)
}

func (ghAutoForge) PullRequest(ctx context.Context, dir string, number int) (autoPR, error) {
	out, err := ghFleetRun(ctx, dir, "gh", "pr", "view", strconv.Itoa(number), "--json", ghAutoPRFields)
	if err != nil {
		return autoPR{}, err
	}
	var p ghAutoPRJSON
	if err := json.Unmarshal(out, &p); err != nil {
		return autoPR{}, fmt.Errorf("parse pr view: %w", err)
	}
	return p.pr(), nil
}

type ghAutoCheck struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Bucket string `json:"bucket"` // pass, fail, pending, skipping, cancel
}

// Checks reads `gh pr checks`. gh exits non-zero while checks are pending or
// failed, so the output is read whatever the exit status; an answer that
// cannot be read is an error, which stops delivery.
func (ghAutoForge) Checks(ctx context.Context, dir string, number int, headSHA string, required []string) (autoCIResult, error) {
	args := []string{"pr", "checks", strconv.Itoa(number), "--json", "name,state,bucket"}
	if len(required) == 0 {
		args = append(args, "--required")
	}
	out, runErr := ghFleetRun(ctx, dir, "gh", args...)
	text := string(out)
	start, end := strings.Index(text, "["), strings.LastIndex(text, "]")
	if start < 0 || end < start {
		if runErr != nil && strings.Contains(strings.ToLower(text), "no checks") {
			return autoCIResult{State: autoCIUnknown}, nil
		}
		if runErr == nil {
			runErr = errors.New("no check list in gh output")
		}
		return autoCIResult{}, runErr
	}
	var checks []ghAutoCheck
	if err := json.Unmarshal([]byte(text[start:end+1]), &checks); err != nil {
		return autoCIResult{}, fmt.Errorf("parse pr checks: %w", err)
	}
	return summarizeAutoChecks(checks, required), nil
}

// summarizeAutoChecks decides the CI state from the checks the forge
// reported. With required names, each must be present and pass; a missing
// one is pending. Skipped or cancelled checks never count as passed.
func summarizeAutoChecks(checks []ghAutoCheck, required []string) autoCIResult {
	var res autoCIResult
	byName := map[string]ghAutoCheck{}
	for _, c := range checks {
		byName[c.Name] = c
	}
	consider := checks
	if len(required) > 0 {
		consider = nil
		for _, name := range required {
			c, ok := byName[name]
			if !ok {
				c = ghAutoCheck{Name: name, Bucket: "pending"}
			}
			consider = append(consider, c)
		}
	}
	if len(consider) == 0 {
		res.State = autoCIUnknown
		return res
	}
	for _, c := range consider {
		switch strings.ToLower(c.Bucket) {
		case "pass":
			res.Passed = append(res.Passed, c.Name)
		case "pending":
			res.Pending = append(res.Pending, c.Name)
		default: // fail, cancel, skipping, or anything unknown
			res.Failed = append(res.Failed, c.Name)
		}
	}
	switch {
	case len(res.Failed) > 0:
		res.State = autoCIFailed
	case len(res.Pending) > 0:
		res.State = autoCIPending
	default:
		res.State = autoCIPassed
	}
	return res
}

// Merge merges with a merge commit, pinned to headSHA. It never passes
// --admin or --auto: branch protection decides.
func (ghAutoForge) Merge(ctx context.Context, dir string, number int, headSHA string) error {
	if strings.TrimSpace(headSHA) == "" {
		return errors.New("merge needs the pinned head commit")
	}
	_, err := ghFleetRun(ctx, dir, "gh", "pr", "merge", strconv.Itoa(number), "--merge", "--match-head-commit", headSHA)
	return err
}

// execAutoGit is autoDeliveryGit backed by the git CLI.
type execAutoGit struct{}

func (execAutoGit) git(ctx context.Context, dir string, args ...string) (string, error) {
	pin, err := fleetCheckoutGitArgs(dir)
	if err != nil {
		return "", err
	}
	out, err := ghFleetRun(ctx, dir, "git", append(pin, args...)...)
	return strings.TrimSpace(string(out)), err
}

func (g execAutoGit) Fetch(ctx context.Context, dir, remote, branch string) error {
	_, err := g.git(ctx, dir, "fetch", "--no-tags", remote, "+refs/heads/"+branch+":refs/remotes/"+remote+"/"+branch)
	return err
}

func (g execAutoGit) ResolveRef(ctx context.Context, dir, ref string) (string, error) {
	return g.git(ctx, dir, "rev-parse", "--verify", "--quiet", ref)
}

func (g execAutoGit) MergeBase(ctx context.Context, dir, a, b string) (string, error) {
	return g.git(ctx, dir, "merge-base", a, b)
}

func (g execAutoGit) Dirty(ctx context.Context, dir string) (bool, error) {
	out, err := g.git(ctx, dir, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=dirty")
	return out != "", err
}

func (g execAutoGit) ChangedFiles(ctx context.Context, dir, base, head string) ([]string, error) {
	out, err := g.git(ctx, dir, "diff", "--name-only", "--no-renames", base, head)
	if err != nil {
		return nil, err
	}
	return splitLines(out), nil
}

func (g execAutoGit) IsAncestor(ctx context.Context, dir, ancestor, rev string) (bool, error) {
	_, err := g.git(ctx, dir, "merge-base", "--is-ancestor", ancestor, rev)
	return err == nil, nil
}

func (g execAutoGit) HasFile(ctx context.Context, dir, rev, path string) bool {
	path = strings.TrimPrefix(strings.TrimSpace(path), "./")
	if path == "" || strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return false
	}
	_, err := g.git(ctx, dir, "cat-file", "-e", rev+":"+path)
	return err == nil
}

// Push is a plain push: it fails rather than overwrite the remote.
func (g execAutoGit) Push(ctx context.Context, dir, remote, branch string) error {
	_, err := g.git(ctx, dir, "push", remote, "refs/heads/"+branch+":refs/heads/"+branch)
	return err
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}
