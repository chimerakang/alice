package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// Automatic delivery (#241) is tested against a simulated remote: a bare git
// repository stands in for GitHub's copy, and fakeAutoForge plays the pull
// request API on top of it, merging for real into the bare repository so the
// landing can be checked. Nothing here reaches GitHub.

type fakeAutoPR struct {
	number      int
	branch      string
	base        string
	state       string
	mergeCommit string
}

type fakeAutoForge struct {
	t      *testing.T
	remote string // bare repository

	mu       sync.Mutex
	prs      map[int]*fakeAutoPR
	next     int
	opens    int
	merges   int
	ci       autoCIResult
	ciErr    error
	mergeErr error
	// mergeThenErr merges and then reports failure, like a lost answer.
	mergeThenErr bool
	// mergedInto overrides the base reported once merged.
	mergedInto string
}

func newFakeAutoForge(t *testing.T, remote string) *fakeAutoForge {
	return &fakeAutoForge{t: t, remote: remote, prs: map[int]*fakeAutoPR{}, next: 1,
		ci: autoCIResult{State: autoCIPassed, Passed: []string{"ci"}}}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fakeAutoForge) remoteSHA(ref string) string {
	out, err := exec.Command("git", "-C", f.remote, "rev-parse", "--verify", "--quiet", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (f *fakeAutoForge) view(p *fakeAutoPR) autoPR {
	out := autoPR{Number: p.number, URL: fmt.Sprintf("https://example.test/pull/%d", p.number), State: p.state,
		BaseBranch: p.base, HeadBranch: p.branch, HeadSHA: f.remoteSHA("refs/heads/" + p.branch), MergeCommit: p.mergeCommit}
	if p.state == "MERGED" && f.mergedInto != "" {
		out.BaseBranch = f.mergedInto
	}
	return out
}

func (f *fakeAutoForge) FindPullRequest(_ context.Context, _, branch, base string) (autoPR, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.prs {
		if p.branch == branch && p.base == base {
			return f.view(p), true, nil
		}
	}
	return autoPR{}, false, nil
}

func (f *fakeAutoForge) OpenPullRequest(_ context.Context, _ string, pr fleet.PullRequest) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.remoteSHA("refs/heads/"+pr.Branch) == "" {
		return "", 0, fmt.Errorf("branch %s was not pushed", pr.Branch)
	}
	n := f.next
	f.next++
	f.opens++
	f.prs[n] = &fakeAutoPR{number: n, branch: pr.Branch, base: pr.Base, state: "OPEN"}
	return fmt.Sprintf("https://example.test/pull/%d", n), n, nil
}

func (f *fakeAutoForge) PullRequest(_ context.Context, _ string, number int) (autoPR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.prs[number]
	if !ok {
		return autoPR{}, fmt.Errorf("no pull request %d", number)
	}
	return f.view(p), nil
}

func (f *fakeAutoForge) Checks(context.Context, string, int, string, []string) (autoCIResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ci, f.ciErr
}

func (f *fakeAutoForge) Merge(_ context.Context, _ string, number int, headSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mergeErr != nil && !f.mergeThenErr {
		return f.mergeErr
	}
	p := f.prs[number]
	if got := f.remoteSHA("refs/heads/" + p.branch); got != headSHA {
		return fmt.Errorf("head moved: %s != %s", got, headSHA)
	}
	if p.state != "MERGED" {
		f.mergeInRemote(p)
		f.merges++
	}
	return f.mergeErr
}

// mergeInRemote makes a merge commit of the branch on the base, in the bare
// repository, through a scratch clone.
func (f *fakeAutoForge) mergeInRemote(p *fakeAutoPR) {
	dir := f.t.TempDir()
	gitOut(f.t, dir, "clone", "-q", "-b", p.base, f.remote, "c")
	clone := filepath.Join(dir, "c")
	gitOut(f.t, clone, "fetch", "-q", "origin", p.branch)
	gitOut(f.t, clone, "merge", "-q", "--no-ff", "-m", "merge", "FETCH_HEAD")
	gitOut(f.t, clone, "push", "-q", "origin", p.base)
	p.state, p.mergeCommit = "MERGED", gitOut(f.t, clone, "rev-parse", "HEAD")
}

// fakeCoreForge is the same forge for alice-core's Deliverer.
type fakeCoreForge struct{ *fakeAutoForge }

func (f fakeCoreForge) MergePullRequest(ctx context.Context, dir string, number int) error {
	pr, err := f.PullRequest(ctx, dir, number)
	if err != nil {
		return err
	}
	return f.Merge(ctx, dir, number, pr.HeadSHA)
}

func (fakeCoreForge) PullRequestChecks(context.Context, string, int) ([]fleet.Check, error) {
	return nil, nil
}

// autoIssueHost reads pull requests from the fake forge.
type autoIssueHost struct {
	*fakeIssueHost
	forge *fakeAutoForge
}

func (h autoIssueHost) PullRequest(ctx context.Context, dir string, number int) (FleetPullRequest, error) {
	pr, err := h.forge.PullRequest(ctx, dir, number)
	if err != nil {
		return FleetPullRequest{}, err
	}
	return FleetPullRequest{State: pr.State, URL: pr.URL, BaseBranch: pr.BaseBranch, MergeCommit: pr.MergeCommit}, nil
}

// fakeAutoGates answers for #304 (review) and #208 (containment).
type fakeAutoGates struct {
	mu        sync.Mutex
	review    func(taskID, base, head string) (bool, error)
	contained bool
	calls     int
}

func (g *fakeAutoGates) FleetReviewPassed(_ context.Context, taskID, base, head string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	if g.review == nil {
		return true, nil
	}
	return g.review(taskID, base, head)
}

func (g *fakeAutoGates) FleetContainmentPassed(context.Context, string, string) (bool, error) {
	return g.contained, nil
}

type autoEnv struct {
	*acceptEnv
	remote string
	forge  *fakeAutoForge
	gates  *fakeAutoGates
	ad     *fleetAutoDeliverer
}

// newAutoEnv builds a direct-pr project whose target is develop on a
// simulated remote, opted in to automatic delivery.
func newAutoEnv(t *testing.T, verify string) *autoEnv {
	t.Helper()
	e := newAcceptEnv(t, verify)
	ctx := context.Background()
	repo := e.project.RepoPath
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitOut(t, repo, "init", "-q", "--bare", "-b", "main", remote)
	gitOut(t, repo, "remote", "add", "origin", remote)
	gitOut(t, repo, "branch", "develop")
	gitOut(t, repo, "push", "-q", "origin", "main", "develop")
	gitOut(t, repo, "fetch", "-q", "origin")

	forge := newFakeAutoForge(t, remote)
	e.svc.Scheduler.Deliverer.Forge = fakeCoreForge{forge}
	e.svc.IssueSync.Host = autoIssueHost{e.host, forge}
	e.svc.Commander.Issues.Host = shipAcceptanceIssueHost{e.host}

	project, err := e.svc.Commander.UpdateProject(ctx, fleetActor(42), e.project.ID, "test remote", func(p *fleet.Project) error {
		p.Remote, p.DefaultBranch, p.TrustMode = "origin", "develop", fleet.TrustDirectPR
		if p.Bindings == nil {
			p.Bindings = map[string]string{}
		}
		p.Bindings[FleetProjectBindingAutoDelivery] = autoDeliveryModeAuto
		p.Bindings[FleetProjectBindingAutoDeliveryBranch] = "develop"
		p.Bindings[FleetProjectBindingIssueAutoClose] = "true"
		return nil
	})
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	e.project = project
	e.svc.Config.AutoDelivery = fleetAutoDeliveryConfig{Enabled: true}
	gates := &fakeAutoGates{contained: true}
	ad := e.svc.AutoDelivery
	ad.Forge, ad.Gates = forge, gates
	return &autoEnv{acceptEnv: e, remote: remote, forge: forge, gates: gates, ad: ad}
}

func (e *autoEnv) setBinding(key, value string) {
	e.t.Helper()
	_, err := e.svc.Commander.UpdateProject(context.Background(), fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
		if value == "" {
			delete(p.Bindings, key)
		} else {
			p.Bindings[key] = value
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

const autoItem = "Write the output file"

// shipTask dispatches an issue whose single item is machine-checkable and
// runs it to review with its pull request open.
func (e *autoEnv) shipTask(issue int, items ...string) string {
	e.t.Helper()
	if len(items) == 0 {
		items = []string{autoItem}
	}
	e.setIssue(issue, items...)
	var reports []string
	for _, it := range e.host.issues[issue].Checklist {
		reports = append(reports, fmt.Sprintf(`{"id":%q,"status":"evidence_submitted","evidence":[{"type":"file","ref":"out.txt","paths":["out.txt"]},{"type":"test","ref":"test -f out.txt","note":"ok"}]}`, it.ID))
	}
	e.agentSays(map[string]string{"out.txt": fmt.Sprintf("issue %d", issue)}, reportBlock(`{"items":[`+strings.Join(reports, ",")+`]}`))
	id := e.dispatch(issue)
	e.run()
	task := e.task(id)
	if task.Status != fleet.StatusReviewReady || task.PRNumber == 0 {
		e.t.Fatalf("task %s = %s (%s), pr %d; want review_ready with a PR", id, task.Status, task.StatusReason, task.PRNumber)
	}
	return id
}

func (e *autoEnv) task(id string) fleet.Task {
	e.t.Helper()
	task, err := e.svc.Store.GetTask(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return task
}

func (e *autoEnv) step(id string) autoDeliveryRecord {
	e.t.Helper()
	rec, err := e.ad.Step(context.Background(), id, e.ad.entryFor(context.Background(), id))
	if err != nil {
		e.t.Fatalf("step: %v", err)
	}
	return rec
}

func (e *autoEnv) remoteDevelopHas(sha string) bool {
	return exec.Command("git", "-C", e.remote, "merge-base", "--is-ancestor", sha, "refs/heads/develop").Run() == nil
}

func (e *autoEnv) approvedBy(id string) map[string]string {
	st, err := e.svc.Acceptance(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, it := range st.active() {
		out[it.ID] = it.Decision + "/" + it.DecidedBy
	}
	return out
}

func wantStop(t *testing.T, rec autoDeliveryRecord, stage, code string) {
	t.Helper()
	if rec.Stage != stage || rec.Code != code {
		t.Fatalf("record = %s/%s (%s); want %s/%s", rec.Stage, rec.Code, rec.Detail, stage, code)
	}
}

// ── single task, end to end ─────────────────────────────────────────────────

func TestAutoDeliverySingleTaskMergesAfterCIAndWritesBack(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(400)
	task := e.task(id)
	head := e.forge.remoteSHA("refs/heads/" + task.Branch)

	// CI still running: nothing merges, the task stays in review.
	e.forge.ci = autoCIResult{State: autoCIPending, Pending: []string{"unit"}}
	rec := e.step(id)
	wantStop(t, rec, autoStageWaiting, autoWaitCI)
	if rec.Review != autoReviewPassed || rec.HeadSHA != head || rec.PRNumber != task.PRNumber || rec.CIDetail != "unit" {
		t.Fatalf("record = %+v", rec)
	}
	if e.forge.merges != 0 || e.task(id).Status != fleet.StatusReviewReady {
		t.Fatal("must not merge while CI is pending")
	}
	for item, d := range e.approvedBy(id) {
		if d != acceptDecisionApproved+"/"+autoDeliveryActor {
			t.Fatalf("item %s = %s; machine-checkable items are approved by auto delivery", item, d)
		}
	}

	// CI green: merged on the remote, confirmed, done, written back, closed.
	e.forge.ci = autoCIResult{State: autoCIPassed, Passed: []string{"unit"}}
	rec = e.step(id)
	if rec.Stage != autoStageClosed || !rec.IssueClosed || rec.MergeSHA == "" {
		t.Fatalf("record = %+v", rec)
	}
	if !e.remoteDevelopHas(head) {
		t.Fatal("the pinned head must have landed on develop in the remote")
	}
	if got := e.task(id); got.Status != fleet.StatusDone || !strings.Contains(got.StatusReason, "auto-delivered") {
		t.Fatalf("task = %s %q", got.Status, got.StatusReason)
	}
	if len(e.host.closed) != 1 || e.host.closed[0] != 400 {
		t.Fatalf("closed = %v", e.host.closed)
	}
	comment := e.host.comments[fleetIssueMarker(id)]
	if !strings.Contains(comment, "develop") || !strings.Contains(comment, rec.PRURL) {
		t.Fatalf("issue comment lacks target or PR:\n%s", comment)
	}

	// Sent again, and again after a restart: nothing is repeated.
	e.step(id)
	again, err := newFleetAutoDeliverer(e.svc, e.storage.db)
	if err != nil {
		t.Fatal(err)
	}
	again.Forge, again.Gates = e.forge, e.gates
	rec, err = again.Step(context.Background(), id, autoEntry{})
	if err != nil || rec.Stage != autoStageClosed {
		t.Fatalf("after restart: %+v %v", rec, err)
	}
	if e.forge.merges != 1 || e.forge.opens != 1 || len(e.host.closed) != 1 {
		t.Fatalf("merges %d, opens %d, closes %d; want one each", e.forge.merges, e.forge.opens, len(e.host.closed))
	}

	// The dashboard shows where it stands.
	d := e.get("/api/fleet/tasks/" + id + "/auto-delivery")
	if r := d["record"].(map[string]any); r["stage"] != autoStageClosed || r["merge_sha"] != rec.MergeSHA {
		t.Fatalf("api = %v", d)
	}
}

// ── nothing merges or closes when a condition fails ────────────────────────

func TestAutoDeliveryRefusals(t *testing.T) {
	cases := []struct {
		name  string
		items []string
		setup func(e *autoEnv, id string)
		stage string
		code  string
	}{
		{name: "fleet switch off", setup: func(e *autoEnv, _ string) { e.svc.Config.AutoDelivery.Enabled = false },
			stage: autoStageBlocked, code: autoBlockDisabled},
		{name: "project not opted in", setup: func(e *autoEnv, _ string) { e.setBinding(FleetProjectBindingAutoDelivery, "") },
			stage: autoStageBlocked, code: autoBlockProjectOff},
		{name: "branch not chosen", setup: func(e *autoEnv, _ string) { e.setBinding(FleetProjectBindingAutoDeliveryBranch, "") },
			stage: autoStageBlocked, code: autoBlockNoBranch},
		{name: "another branch chosen", setup: func(e *autoEnv, _ string) { e.setBinding(FleetProjectBindingAutoDeliveryBranch, "main") },
			stage: autoStageBlocked, code: autoBlockTargetMismatch},
		{name: "manual approval mode", setup: func(e *autoEnv, _ string) { e.setBinding(FleetProjectBindingAutoDelivery, autoDeliveryModeManual) },
			stage: autoStageManual, code: autoBlockManualMode},
		{name: "review interface missing", setup: func(e *autoEnv, _ string) { e.ad.Gates = struct{ fleetContainmentGate }{e.gates} },
			stage: autoStageBlocked, code: autoBlockReview},
		{name: "review errors", setup: func(e *autoEnv, _ string) {
			e.gates.review = func(string, string, string) (bool, error) { return false, errors.New("reviewer timed out") }
		}, stage: autoStageBlocked, code: autoBlockReview},
		{name: "review rejects", setup: func(e *autoEnv, _ string) {
			e.gates.review = func(string, string, string) (bool, error) { return false, nil }
		}, stage: autoStageBlocked, code: autoBlockReview},
		{name: "containment unproven", setup: func(e *autoEnv, _ string) { e.gates.contained = false },
			stage: autoStageBlocked, code: autoBlockContainment},
		{name: "containment interface missing", setup: func(e *autoEnv, _ string) { e.ad.Gates = struct{ FleetReviewGate }{e.gates} },
			stage: autoStageBlocked, code: autoBlockContainment},
		{name: "CI failed", setup: func(e *autoEnv, _ string) { e.forge.ci = autoCIResult{State: autoCIFailed, Failed: []string{"lint"}} },
			stage: autoStageBlocked, code: autoBlockCIFailed},
		{name: "no reliable CI", setup: func(e *autoEnv, _ string) { e.forge.ci = autoCIResult{State: autoCIUnknown} },
			stage: autoStageBlocked, code: autoBlockCIUnknown},
		{name: "CI unreadable", setup: func(e *autoEnv, _ string) { e.forge.ciErr = errors.New("rate limited") },
			stage: autoStageBlocked, code: autoBlockCIUnknown},
		{name: "human grading item", items: []string{autoItem, "人工評分作文品質"},
			stage: autoStageBlocked, code: autoBlockItemManual},
		{name: "out of scope path", setup: func(e *autoEnv, _ string) {
			e.setBinding(FleetProjectBindingAutoDeliveryBlockedPaths, "out.txt")
		}, stage: autoStageBlocked, code: autoBlockScope},
		{name: "local-only kept", setup: func(e *autoEnv, id string) {
			if _, err := e.storage.db.Exec(`UPDATE fleet_tasks SET trust_mode = ? WHERE id = ?`, string(fleet.TrustLocalOnly), id); err != nil {
				e.t.Fatal(err)
			}
		}, stage: autoStageBlocked, code: autoBlockLocalOnly},
		{name: "merge lands elsewhere", setup: func(e *autoEnv, _ string) { e.forge.mergedInto = "main" },
			stage: autoStageBlocked, code: autoBlockMergeUnconfirmed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newAutoEnv(t, `"test -f out.txt"`)
			id := e.shipTask(410, c.items...)
			if c.setup != nil {
				c.setup(e, id)
			}
			rec := e.step(id)
			wantStop(t, rec, c.stage, c.code)
			if c.code != autoBlockMergeUnconfirmed && e.forge.merges != 0 {
				t.Fatalf("merged %d time(s)", e.forge.merges)
			}
			if got := e.task(id); got.Status != fleet.StatusReviewReady {
				t.Fatalf("task = %s (%s); must stay in review", got.Status, got.StatusReason)
			}
			if len(e.host.closed) != 0 {
				t.Fatalf("closed %v", e.host.closed)
			}
			d := e.get("/api/fleet/tasks/" + id + "/auto-delivery")
			msg, _ := d["message"].(map[string]any)
			handoff, _ := d["handoff"].(map[string]any)
			for _, lang := range []string{"zh-TW", "en"} {
				if s, _ := msg[lang].(string); s == "" || strings.HasPrefix(s, "fleet_auto_") {
					t.Fatalf("no %s reason for %s: %v", lang, c.code, d)
				}
				if s, _ := handoff[lang].(string); s == "" || strings.HasPrefix(s, "fleet_auto_") {
					t.Fatalf("no %s handoff for %s: %v", lang, c.code, d)
				}
			}
		})
	}
}

// Items waiting on someone outside, or evidence a person must read, are
// never approved by the machine.
func TestAutoDeliveryNeverApprovesJudgementOrMissingEvidence(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	e.setIssue(420, autoItem, "Confirm the partner's terms", "Explain the design")
	cl := e.host.issues[420].Checklist
	e.agentSays(map[string]string{"out.txt": "x"}, reportBlock(fmt.Sprintf(`{"items":[
	 {"id":%q,"status":"evidence_submitted","evidence":[{"type":"test","ref":"test -f out.txt"}]},
	 {"id":%q,"status":"awaiting_external","blocker":{"missing":"signed terms","owner":"partner"}},
	 {"id":%q,"status":"evidence_submitted","evidence":[{"type":"report","ref":"design.md"}]}]}`, cl[0].ID, cl[1].ID, cl[2].ID)))
	id := e.dispatch(420)
	e.run()
	wantStop(t, e.step(id), autoStageBlocked, autoBlockItemExternal)

	// The outside answer arrives as a report: still a person's to read.
	e.post("/api/fleet/tasks/"+id+"/acceptance/entry", fmt.Sprintf(`{"items":[{"id":%q,"status":"evidence_submitted","evidence":[{"type":"report","ref":"terms.pdf"}]}]}`, cl[1].ID), http.StatusOK)
	wantStop(t, e.step(id), autoStageBlocked, autoBlockEvidenceUnchecked)
	for item, d := range e.approvedBy(id) {
		if strings.HasPrefix(d, acceptDecisionApproved) {
			t.Fatalf("item %s approved (%s) while others need a person", item, d)
		}
	}

	// A person approves those two; the rest is machine-checked and merges.
	for _, it := range []string{cl[1].ID, cl[2].ID} {
		e.post("/api/fleet/tasks/"+id+"/acceptance/decide", fmt.Sprintf(`{"item_id":%q,"decision":"approved"}`, it), http.StatusOK)
	}
	if rec := e.step(id); rec.Stage != autoStageClosed {
		t.Fatalf("record = %+v", rec)
	}
}

// ── stale versions, retries, restarts ───────────────────────────────────────

func TestAutoDeliveryStaleReviewAndMovedHead(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(430)
	task := e.task(id)
	pinned := e.forge.remoteSHA("refs/heads/" + task.Branch)
	// The review passed this exact version only.
	e.gates.review = func(_, _, head string) (bool, error) { return head == pinned, nil }
	e.forge.ci = autoCIResult{State: autoCIPending, Pending: []string{"unit"}}
	wantStop(t, e.step(id), autoStageWaiting, autoWaitCI)

	// A new commit lands on the task branch after the PR was opened.
	if err := os.WriteFile(filepath.Join(task.WorktreePath, "out.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, task.WorktreePath, "commit", "-qam", "later change")
	gitOut(t, task.WorktreePath, "push", "-q", "origin", task.Branch)
	e.forge.ci = autoCIResult{State: autoCIPassed, Passed: []string{"unit"}}
	rec := e.step(id)
	wantStop(t, rec, autoStageBlocked, autoBlockHeadChanged)
	if e.forge.merges != 0 || e.task(id).Status != fleet.StatusReviewReady {
		t.Fatal("a version that was not reviewed must not merge")
	}
}

func TestAutoDeliveryForgeFailuresRetryThenHandOver(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(440)
	e.forge.mergeErr = errors.New("502 from GitHub")
	for i := 1; i < defaultAutoForgeAttempts; i++ {
		rec := e.step(id)
		wantStop(t, rec, autoStageMerging, autoBlockForge)
	}
	rec := e.step(id)
	wantStop(t, rec, autoStageBlocked, autoBlockForge)
	// Handed over: further steps do nothing until a person resets.
	e.forge.mergeErr = nil
	if rec := e.step(id); rec.Stage != autoStageBlocked || e.forge.merges != 0 {
		t.Fatalf("an exhausted delivery must wait for a person: %+v", rec)
	}
	e.post("/api/fleet/tasks/"+id+"/auto-delivery/reset", "{}", http.StatusOK)
	if rec := e.step(id); rec.Stage != autoStageClosed || e.forge.merges != 1 {
		t.Fatalf("after reset: %+v, merges %d", rec, e.forge.merges)
	}
}

// The merge went through but its answer was lost: the next step finds it
// merged and does not merge again.
func TestAutoDeliveryLostMergeAnswerIsNotRepeated(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(450)
	e.forge.mergeErr, e.forge.mergeThenErr = errors.New("connection reset"), true
	rec := e.step(id)
	wantStop(t, rec, autoStageMerging, autoBlockForge)
	if e.task(id).Status != fleet.StatusReviewReady {
		t.Fatal("not done until the merge is confirmed")
	}
	e.forge.mergeErr, e.forge.mergeThenErr = nil, false
	if rec := e.step(id); rec.Stage != autoStageClosed || e.forge.merges != 1 {
		t.Fatalf("record = %+v, merges %d", rec, e.forge.merges)
	}
}

// A restart between asking for the pull request and recording it: the one
// already open is adopted, never a second.
func TestAutoDeliveryOpensPullRequestOnceAcrossRestart(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(460)
	ctx := context.Background()
	prBefore := e.task(id).PRNumber
	// The task lost its PR record (as after a crash right after opening).
	if err := e.svc.Store.SetPullRequest(ctx, id, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := e.ad.store.put(ctx, autoDeliveryRecord{TaskID: id, ProjectID: e.project.ID, Stage: autoStageOpeningPR}); err != nil {
		t.Fatal(err)
	}
	rec := e.step(id)
	if rec.Stage != autoStageClosed || rec.PRNumber != prBefore || e.forge.opens != 1 {
		t.Fatalf("record = %+v, opens %d", rec, e.forge.opens)
	}

	// With no pull request anywhere, one is opened after every check, once.
	e2 := newAutoEnv(t, `"test -f out.txt"`)
	id2 := e2.shipTask(461)
	e2.forge.mu.Lock()
	e2.forge.prs = map[int]*fakeAutoPR{}
	e2.forge.mu.Unlock()
	if err := e2.svc.Store.SetPullRequest(ctx, id2, "", 0); err != nil {
		t.Fatal(err)
	}
	e2.forge.ci = autoCIResult{State: autoCIPending, Pending: []string{"unit"}}
	rec = e2.step(id2)
	wantStop(t, rec, autoStageWaiting, autoWaitCI)
	if e2.forge.opens != 2 || rec.PRNumber == 0 || e2.task(id2).PRNumber != rec.PRNumber {
		t.Fatalf("opens %d, record %+v", e2.forge.opens, rec)
	}
	e2.step(id2)
	if e2.forge.opens != 2 {
		t.Fatal("a second step must not open another pull request")
	}
}

// ── zero-change evidence close ──────────────────────────────────────────────

func TestAutoDeliveryZeroChangeClosesOnEvidenceWithoutPR(t *testing.T) {
	e := newAutoEnv(t, `"test -f README.md"`)
	e.setIssue(470, "Confirm the README exists")
	a := e.host.issues[470].Checklist[0].ID
	e.agentSays(nil, reportBlock(fmt.Sprintf(`{"items":[{"id":%q,"status":"evidence_submitted","evidence":[{"type":"test","ref":"test -f README.md"},{"type":"file","ref":"README.md"}]}]}`, a)))
	id := e.dispatch(470)
	e.run()
	if task := e.task(id); task.Status != fleet.StatusNeedsDecision {
		t.Fatalf("task = %s (%s)", task.Status, task.StatusReason)
	}
	before := e.forge.remoteSHA("refs/heads/develop")
	rec := e.step(id)
	if rec.Stage != autoStageClosed || !rec.EvidenceOnly || !rec.IssueClosed {
		t.Fatalf("record = %+v", rec)
	}
	if e.forge.opens != 0 || e.forge.merges != 0 || e.forge.remoteSHA("refs/heads/develop") != before {
		t.Fatal("evidence close must not open a pull request or change the target")
	}
	if task := e.task(id); task.Status != fleet.StatusDone || !strings.HasPrefix(task.StatusReason, fleetEvidenceFinishedPrefix) {
		t.Fatalf("task = %s %q", task.Status, task.StatusReason)
	}
}

// ── milestone entry ─────────────────────────────────────────────────────────

func TestAutoDeliveryMilestoneBatchPinsTargetAndKeepsPartialOpen(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	ctx := context.Background()
	good := e.shipTask(480)
	bad := e.shipTask(481)
	batch, err := e.svc.Milestones.Create(ctx, milestoneBatch{ProjectID: e.project.ID, Milestone: 9, MilestoneTitle: "M9",
		TargetBranch: "develop", Status: batchActive, EntryIssue: 480, CreatedBy: "42"})
	if err != nil {
		t.Fatal(err)
	}
	for issue, task := range map[int]string{480: good, 481: bad} {
		if err := e.svc.Milestones.saveItem(ctx, batch.ID, milestoneItem{Issue: issue, Title: "x", State: itemAttention, TaskID: task}); err != nil {
			t.Fatal(err)
		}
	}
	// Only the good task's review passes: a partial delivery.
	e.gates.review = func(taskID, _, _ string) (bool, error) { return taskID == good, nil }
	code, out := e.call(http.MethodPost, "/api/fleet/batches/"+batch.ID+"/auto-delivery", "{}", true)
	if code != http.StatusOK {
		t.Fatalf("batch run: %d %v", code, out)
	}
	byTask := map[string]string{}
	for _, raw := range out["tasks"].([]any) {
		r := raw.(map[string]any)["record"].(map[string]any)
		if r["batch_id"] != batch.ID || r["target_branch"] != "develop" {
			t.Fatalf("record not pinned to the batch: %v", r)
		}
		byTask[r["task_id"].(string)] = r["stage"].(string)
	}
	if byTask[good] != autoStageClosed || byTask[bad] != autoStageBlocked {
		t.Fatalf("stages = %v", byTask)
	}
	if e.task(bad).Status != fleet.StatusReviewReady || len(e.host.closed) != 1 || e.host.closed[0] != 480 {
		t.Fatalf("only the delivered issue closes: closed %v", e.host.closed)
	}

	// A batch pinned to another branch never delivers to develop.
	other := e.shipTask(482)
	b2, err := e.svc.Milestones.Create(ctx, milestoneBatch{ProjectID: e.project.ID, Milestone: 10, MilestoneTitle: "M10",
		TargetBranch: "main", Status: batchActive, EntryIssue: 482, CreatedBy: "42"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Milestones.saveItem(ctx, b2.ID, milestoneItem{Issue: 482, Title: "x", State: itemAttention, TaskID: other}); err != nil {
		t.Fatal(err)
	}
	recs, err := e.ad.StepBatch(ctx, b2.ID)
	if err != nil || len(recs) != 1 {
		t.Fatalf("StepBatch: %v %v", recs, err)
	}
	wantStop(t, recs[0], autoStageBlocked, autoBlockTargetMismatch)
}

// ── project opt-in API ──────────────────────────────────────────────────────

func TestAutoDeliveryProjectOptIn(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	path := "/api/fleet/projects/" + e.project.ID + "/auto-delivery"
	if code, out := e.call(http.MethodPut, path, `{"mode":"auto"}`, true); code != http.StatusBadRequest {
		t.Fatalf("no branch: %d %v", code, out)
	}
	if code, out := e.call(http.MethodPut, path, `{"mode":"auto","branch":"nope"}`, true); code != http.StatusBadRequest {
		t.Fatalf("missing branch: %d %v", code, out)
	}
	if code, _ := e.call(http.MethodPut, path, `{"mode":"auto","branch":"develop"}`, false); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	code, out := e.call(http.MethodPut, path, `{"mode":"manual","branch":"develop","required_checks":"unit, lint"}`, true)
	if code != http.StatusOK || out["mode"] != "manual" || out["required_checks"] != "unit, lint" {
		t.Fatalf("set: %d %v", code, out)
	}
	code, out = e.call(http.MethodPut, path, `{"mode":"off"}`, true)
	if code != http.StatusOK || out["mode"] != "off" || out["branch"] != "" {
		t.Fatalf("off: %d %v", code, out)
	}
}

func TestSummarizeAutoChecks(t *testing.T) {
	checks := []ghAutoCheck{{Name: "unit", Bucket: "pass"}, {Name: "lint", Bucket: "pending"}, {Name: "docs", Bucket: "skipping"}}
	if got := summarizeAutoChecks(nil, nil); got.State != autoCIUnknown {
		t.Fatalf("no checks = %s", got.State)
	}
	if got := summarizeAutoChecks(checks[:1], nil); got.State != autoCIPassed {
		t.Fatalf("one pass = %s", got.State)
	}
	if got := summarizeAutoChecks(checks[:2], nil); got.State != autoCIPending {
		t.Fatalf("pending = %s", got.State)
	}
	if got := summarizeAutoChecks(checks, nil); got.State != autoCIFailed || got.Failed[0] != "docs" {
		t.Fatalf("skipped counts as not passed: %+v", got)
	}
	if got := summarizeAutoChecks(checks, []string{"unit"}); got.State != autoCIPassed {
		t.Fatalf("required unit = %+v", got)
	}
	if got := summarizeAutoChecks(checks, []string{"unit", "e2e"}); got.State != autoCIPending || got.Pending[0] != "e2e" {
		t.Fatalf("a missing required check is pending: %+v", got)
	}
}

// The background sweep delivers opted-in projects and leaves others alone.
func TestAutoDeliverySweep(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(490)
	e.setBinding(FleetProjectBindingAutoDelivery, "")
	e.ad.Sweep(context.Background())
	if _, found, _ := e.ad.Record(context.Background(), id); found {
		t.Fatal("a project that did not opt in gets no record")
	}
	e.setBinding(FleetProjectBindingAutoDelivery, autoDeliveryModeAuto)
	e.ad.Sweep(context.Background())
	if rec, _, _ := e.ad.Record(context.Background(), id); rec.Stage != autoStageClosed || e.task(id).Status != fleet.StatusDone {
		t.Fatalf("record = %+v", rec)
	}
}

// ── the real review gate (#304) ─────────────────────────────────────────────

// realReviewGates is the fleet itself, so FleetReviewPassed is #304's own,
// with only the containment answer stood in: these agents are not sandboxed.
// TestAutoDeliveryRealContainmentGate uses the real one.
type realReviewGates struct{ *FleetService }

func (realReviewGates) FleetContainmentPassed(context.Context, string, string) (bool, error) {
	return true, nil
}

// autoReviewCIHost shows the review the forge's own pull requests, with one
// passing check.
type autoReviewCIHost struct {
	*fakeCIHost
	forge *fakeAutoForge
}

func (h autoReviewCIHost) PullRequest(ctx context.Context, dir string, number int) (autoPR, error) {
	pr, err := h.forge.PullRequest(ctx, dir, number)
	pr.URL = fmt.Sprintf("https://github.com/o/r/pull/%d", number)
	return pr, err
}

// useRealReview turns the project's review on and lets the reviewer model
// (not the gate) answer pass for every acceptance item of issue.
func (e *autoEnv) useRealReview(issue int, verdict string) *fakeReviewer {
	e.t.Helper()
	if _, err := e.svc.SetProjectReview(context.Background(), fleetActor(42), e.project.ID, true, nil); err != nil {
		e.t.Fatal(err)
	}
	var ids []string
	for _, it := range e.host.issues[issue].Checklist {
		ids = append(ids, it.ID)
	}
	reviewer := &fakeReviewer{replies: []func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error){
		func(_ fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
			v := fleetReviewVerdict{TaskID: b.Task, BaseSHA: b.Base, HeadSHA: b.Head, TreeSHA: b.Tree, Verdict: verdict,
				Summary: "reviewed", Findings: []fleetReviewFinding{}}
			result := fleetCheckMet
			if verdict != fleetVerdictPass {
				result = fleetCheckNotMet
				v.Findings = []fleetReviewFinding{blockingFinding}
			}
			for _, id := range ids {
				v.Checks = append(v.Checks, fleetReviewCheck{Item: id, Result: result, Evidence: "out.txt is written"})
			}
			raw, _ := json.Marshal(v)
			return fleetReviewerResult{Text: "```fleet-review\n" + string(raw) + "\n```\n", Model: "fake"}, nil
		}}}
	e.svc.Review.reviewer = reviewer
	e.svc.Review.ci = autoReviewCIHost{&fakeCIHost{conclusion: "success"}, e.forge}
	e.svc.Review.settleFor = 50 * time.Millisecond
	e.svc.Review.rework = func(context.Context, string, string) error { return nil }
	e.ad.Gates = realReviewGates{e.svc}
	return reviewer
}

func (e *autoEnv) reviewOnce(id string) {
	e.t.Helper()
	if err := e.svc.Review.Process(context.Background(), id); err != nil {
		e.t.Fatalf("review: %v", err)
	}
}

// A passed round from #304's own store lets the task through; before it,
// the task waits for the review with a clear reason; a commit after it
// makes the review stale and stops delivery.
func TestAutoDeliveryRealReviewGate(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(500)
	reviewer := e.useRealReview(500, fleetVerdictPass)

	rec := e.step(id)
	wantStop(t, rec, autoStageWaiting, autoWaitReview)
	if rec.Review != autoReviewPending || e.forge.merges != 0 {
		t.Fatalf("before any round: %+v", rec)
	}

	e.reviewOnce(id)
	if reviewer.count() != 1 {
		t.Fatalf("reviewer sessions = %d", reviewer.count())
	}
	rounds, _ := e.svc.Review.store.list(context.Background(), id)
	if len(rounds) != 1 || rounds[0].Status != fleetReviewPassed {
		t.Fatalf("rounds = %+v", rounds)
	}
	if passed, err := e.svc.FleetReviewPassed(context.Background(), id, rounds[0].BaseSHA, rounds[0].HeadSHA); !passed || err != nil {
		t.Fatalf("FleetReviewPassed = %v, %v", passed, err)
	}
	rec = e.step(id)
	if rec.Stage != autoStageClosed || rec.Review != autoReviewPassed || rec.BaseSHA != rounds[0].BaseSHA || rec.HeadSHA != rounds[0].HeadSHA {
		t.Fatalf("record = %+v; round base %s head %s", rec, rounds[0].BaseSHA, rounds[0].HeadSHA)
	}
	if e.forge.merges != 1 || !e.remoteDevelopHas(rec.HeadSHA) {
		t.Fatal("the reviewed head must land on develop")
	}
}

func TestAutoDeliveryRealReviewStaleMissingAndRejected(t *testing.T) {
	t.Run("stale after a later commit", func(t *testing.T) {
		e := newAutoEnv(t, `"test -f out.txt"`)
		id := e.shipTask(510)
		e.useRealReview(510, fleetVerdictPass)
		e.reviewOnce(id)
		task := e.task(id)
		if err := os.WriteFile(filepath.Join(task.WorktreePath, "out.txt"), []byte("changed after review\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitOut(t, task.WorktreePath, "commit", "-qam", "after review")
		gitOut(t, task.WorktreePath, "push", "-q", "origin", task.Branch)
		rec := e.step(id)
		wantStop(t, rec, autoStageBlocked, autoBlockReviewStale)
		if e.forge.merges != 0 || e.task(id).Status != fleet.StatusReviewReady {
			t.Fatal("an unreviewed version must not merge")
		}
	})
	t.Run("review turned off", func(t *testing.T) {
		e := newAutoEnv(t, `"test -f out.txt"`)
		id := e.shipTask(511)
		e.useRealReview(511, fleetVerdictPass)
		e.reviewOnce(id)
		if _, err := e.svc.SetProjectReview(context.Background(), fleetActor(42), e.project.ID, false, nil); err != nil {
			t.Fatal(err)
		}
		rec := e.step(id)
		wantStop(t, rec, autoStageBlocked, autoBlockReviewOff)
		if e.forge.merges != 0 {
			t.Fatal("merged without the review")
		}
	})
	t.Run("changes requested", func(t *testing.T) {
		e := newAutoEnv(t, `"test -f out.txt"`)
		id := e.shipTask(512)
		e.useRealReview(512, fleetVerdictChanges)
		e.reviewOnce(id)
		rec := e.step(id)
		if rec.Code != autoBlockReview && rec.Code != autoBlockNotReady {
			t.Fatalf("record = %+v", rec)
		}
		if e.forge.merges != 0 || len(e.host.closed) != 0 {
			t.Fatal("a rejected review must not merge or close")
		}
	})
	t.Run("missing review service", func(t *testing.T) {
		e := newAutoEnv(t, `"test -f out.txt"`)
		id := e.shipTask(513)
		e.useRealReview(513, fleetVerdictPass)
		e.svc.Review = nil
		rec := e.step(id)
		wantStop(t, rec, autoStageBlocked, autoBlockReview)
		if rec.Review != autoReviewUnavailable {
			t.Fatalf("review = %q", rec.Review)
		}
	})
}

// The task's target is not the project's default branch: a batch pinned to
// develop after the project default moved to main. The review and the
// delivery still agree on the base, because both read the task's own
// target.
func TestAutoDeliveryRealReviewTargetIsNotProjectDefault(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	ctx := context.Background()
	id := e.shipTask(520)
	if got := e.task(id).TargetBranch; got != "develop" {
		t.Fatalf("task target = %q", got)
	}
	if _, err := e.svc.Commander.UpdateProject(ctx, fleetActor(42), e.project.ID, "default to main", func(p *fleet.Project) error {
		p.DefaultBranch = "main"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// main moves on, so a base read from main would differ.
	repo := e.project.RepoPath
	gitOut(t, repo, "checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(repo, "main-only.txt"), []byte("m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", "main-only.txt")
	gitOut(t, repo, "commit", "-qm", "main moves")
	gitOut(t, repo, "push", "-q", "origin", "main")

	batch, err := e.svc.Milestones.Create(ctx, milestoneBatch{ProjectID: e.project.ID, Milestone: 11, MilestoneTitle: "M11",
		TargetBranch: "develop", Status: batchActive, EntryIssue: 520, CreatedBy: "42"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Milestones.saveItem(ctx, batch.ID, milestoneItem{Issue: 520, Title: "x", State: itemAttention, TaskID: id}); err != nil {
		t.Fatal(err)
	}
	e.useRealReview(520, fleetVerdictPass)
	e.reviewOnce(id)
	recs, err := e.ad.StepBatch(ctx, batch.ID)
	if err != nil || len(recs) != 1 {
		t.Fatalf("StepBatch: %v %v", recs, err)
	}
	if recs[0].Stage != autoStageClosed || recs[0].Review != autoReviewPassed {
		t.Fatalf("record = %+v", recs[0])
	}
	if !e.remoteDevelopHas(recs[0].HeadSHA) {
		t.Fatal("must land on the batch's develop, not main")
	}
}

// The local target branch is ahead of the remote one: the task forks from
// the owner's unpushed commit, the review diffs against it, but the pull
// request would carry that commit too. Delivery stops and says why.
func TestAutoDeliveryRealReviewBaseMismatchIsExplained(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	repo := e.project.RepoPath
	gitOut(t, repo, "checkout", "-q", "develop")
	if err := os.WriteFile(filepath.Join(repo, "unpushed.txt"), []byte("u\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOut(t, repo, "add", "unpushed.txt")
	gitOut(t, repo, "commit", "-qm", "owner's unpushed commit")
	gitOut(t, repo, "checkout", "-q", "main")
	id := e.shipTask(530)
	e.useRealReview(530, fleetVerdictPass)
	e.reviewOnce(id)
	rounds, _ := e.svc.Review.store.list(context.Background(), id)
	if len(rounds) != 1 || rounds[0].Status != fleetReviewPassed {
		t.Fatalf("rounds = %+v", rounds)
	}
	rec := e.step(id)
	wantStop(t, rec, autoStageBlocked, autoBlockReviewBase)
	if rec.Review != autoReviewBaseDiffers || rec.BaseSHA == rounds[0].BaseSHA || !strings.Contains(rec.Detail, "origin/develop") {
		t.Fatalf("record = %+v, round base %s", rec, rounds[0].BaseSHA)
	}
	if e.forge.merges != 0 {
		t.Fatal("must not merge commits the review never saw")
	}
	d := e.get("/api/fleet/tasks/" + id + "/auto-delivery")
	if h, _ := d["handoff"].(map[string]any)["en"].(string); !strings.Contains(h, "Push the local target branch") {
		t.Fatalf("handoff = %v", d["handoff"])
	}

	// Pushing the local target makes both read the same base: the passed
	// round now holds, without another review.
	gitOut(t, repo, "push", "-q", "origin", "develop")
	if rec := e.step(id); rec.Stage != autoStageClosed {
		t.Fatalf("after push: %+v", rec)
	}
}

// With nothing stood in for #208, a task that ran outside the sandbox is not
// delivered, and one that ran in it is, with no other setting changed.
func TestAutoDeliveryRealContainmentGate(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	outside := e.shipTask(600)
	e.useRealReview(600, fleetVerdictPass)
	e.ad.Gates = nil // the fleet itself
	rec := e.step(outside)
	wantStop(t, rec, autoStageBlocked, autoBlockContainment)
	if !strings.Contains(rec.Detail, "outside the sandbox") || e.forge.merges != 0 {
		t.Fatalf("record = %+v", rec)
	}

	useContainment(t, e.svc, FleetContainmentConfig{}, true)
	inside := e.shipTask(601)
	e.useRealReview(601, fleetVerdictPass)
	e.ad.Gates = nil
	wantStop(t, e.step(inside), autoStageWaiting, autoWaitReview)
	e.reviewOnce(inside)
	if rec := e.step(inside); rec.Stage != autoStageClosed || e.forge.merges != 1 || !e.remoteDevelopHas(rec.HeadSHA) {
		t.Fatalf("record = %+v", rec)
	}
}

// What to do outside the repository is the owner's choice, so a task with an
// external item or a declared action is left to them.
func TestAutoDeliveryLeavesExternalActionsToTheOwner(t *testing.T) {
	e := newAutoEnv(t, `"test -f out.txt"`)
	id := e.shipTask(610, autoItem)
	if _, err := e.svc.Store.AppendEvent(context.Background(), id, fleet.EventExternalDeclared, map[string]any{
		"actions": []fleet.ExternalAction{{ID: "ext-1", Action: fleet.ActionIssueClose, Target: "#5"}}}); err != nil {
		t.Fatal(err)
	}
	wantStop(t, e.step(id), autoStageBlocked, autoBlockItemManual)

	withItem := e.shipTask(611, autoItem, "關閉 issue #5")
	wantStop(t, e.step(withItem), autoStageBlocked, autoBlockItemManual)
	if e.forge.merges != 0 {
		t.Fatal("merged")
	}
}
