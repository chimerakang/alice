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

// waiverHub is a code host with one pull request, whose head is the tip of
// the task's branch in a bare repository. Nothing here reaches GitHub.
type waiverHub struct {
	*fakeCIHost
	mu           sync.Mutex
	remote       string
	branch       string
	state, base  string
	checks       []fleet.Check
	opens        int
	merges       []string // the head each merge was pinned to, "" for none
	conflict     bool
	beforeMerge  func() // runs between the checks and the merge
	extraCommits []string
	readAt       []string // the commits whose checks were read
}

const waiverPRURL = "https://github.com/o/r/pull/17"

func (h *waiverHub) tip() string {
	out, _ := exec.Command("git", "-C", h.remote, "rev-parse", "refs/heads/"+h.branch).Output()
	return strings.TrimSpace(string(out))
}

func (h *waiverHub) set(f func()) { h.mu.Lock(); defer h.mu.Unlock(); f() }

func (h *waiverHub) OpenPullRequest(_ context.Context, _ string, pr fleet.PullRequest) (string, int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opens++
	h.branch, h.base, h.state = pr.Branch, pr.Base, "OPEN"
	return waiverPRURL, 17, nil
}

func (h *waiverHub) MergePullRequest(context.Context, string, int) error {
	return h.mergeAt(context.Background(), "", 17, "")
}

func (h *waiverHub) PullRequestChecks(context.Context, string, int) ([]fleet.Check, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.checks, nil
}

// CheckRuns shows the pull request's checks as the runs of the commit asked
// about, besides what fakeCIHost has.
func (h *waiverHub) CheckRuns(ctx context.Context, dir, repo, sha string) ([]fleetCIRun, error) {
	runs, err := h.fakeCIHost.CheckRuns(ctx, dir, repo, sha)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.readAt = append(h.readAt, sha)
	for _, c := range h.checks {
		run := fleetCIRun{Name: c.Name, Status: "completed", Conclusion: "success", HeadSHA: sha}
		switch c.State {
		case fleet.CheckPending:
			run.Status, run.Conclusion = "in_progress", ""
		case fleet.CheckFailed:
			run.Conclusion = "failure"
		}
		runs = append(runs, run)
	}
	return runs, err
}

func (h *waiverHub) mergeAt(_ context.Context, _ string, _ int, head string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.beforeMerge != nil {
		h.beforeMerge()
	}
	switch {
	case h.conflict:
		return errors.New("gh pr merge: Pull request is not mergeable: the merge commit cannot be cleanly created")
	case head != "" && head != h.tip():
		return errors.New("gh pr merge: head branch was modified")
	}
	h.merges, h.state = append(h.merges, head), "MERGED"
	return nil
}

func (h *waiverHub) PullRequest(context.Context, string, int) (autoPR, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return autoPR{Number: 17, URL: waiverPRURL, State: h.state, BaseBranch: h.base, HeadBranch: h.branch, HeadSHA: h.tip()}, nil
}

// waiverIssueHost is the issue side of the same host.
type waiverIssueHost struct {
	*fakeIssueHost
	hub *waiverHub
}

func (h waiverIssueHost) PullRequest(context.Context, string, int) (FleetPullRequest, error) {
	h.hub.mu.Lock()
	defer h.hub.mu.Unlock()
	return FleetPullRequest{State: h.hub.state, URL: waiverPRURL, BaseBranch: h.hub.base, HeadBranch: h.hub.branch, HeadSHA: h.hub.tip(),
		MergeCommit: "c3a988b8", Commits: append([]string{h.hub.tip()}, h.hub.extraCommits...)}, nil
}

func (h waiverIssueHost) LocalCommit(_ context.Context, dir, rev string) (string, string, error) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", rev).Output()
	return strings.TrimSpace(string(out)), "", err
}

type waiverEnv struct {
	*acceptEnv
	hub      *waiverHub
	reviewer *fakeReviewer
	stop     func()
	id       string
}

// waiverItems are the IDs setIssue's two criteria get.
var waiverItems = []string{"item-4", "item-5"}

// waiverFinding blocks with a different problem each time, so that the review
// never stops for lack of progress.
func waiverFinding(n *int) func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error) {
	return func(_ fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
		*n++
		f := blockingFinding
		f.Reason = fmt.Sprintf("problem %d", *n)
		v := fleetReviewVerdict{TaskID: b.Task, BaseSHA: b.Base, HeadSHA: b.Head, TreeSHA: b.Tree, Verdict: fleetVerdictChanges,
			Summary: "not yet", Findings: []fleetReviewFinding{f}}
		for _, id := range waiverItems {
			v.Checks = append(v.Checks, fleetReviewCheck{Item: id, Result: fleetCheckNotMet, Evidence: "see finding"})
		}
		raw, _ := json.Marshal(v)
		return fleetReviewerResult{Text: "```fleet-review\n" + string(raw) + "\n```\n", CostUSD: 0.1}, nil
	}
}

// newWaiverEnv brings a direct-pr task to where issue #319 began: three
// rounds without a pass, then a rework whose head no round has seen.
func newWaiverEnv(t *testing.T) *waiverEnv {
	t.Helper()
	e := &waiverEnv{acceptEnv: newAcceptEnv(t, `"test -f work.txt"`), reviewer: &fakeReviewer{}}
	bare := t.TempDir()
	e.git(bare, "init", "-q", "--bare")
	e.git(e.project.RepoPath, "remote", "add", "origin", bare)
	e.git(e.project.RepoPath, "push", "-q", "origin", "main")
	e.hub = &waiverHub{fakeCIHost: &fakeCIHost{conclusion: "-"}, remote: bare, checks: []fleet.Check{{Name: "unit", State: fleet.CheckPassed}}}
	if _, err := e.svc.Commander.UpdateProject(context.Background(), fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
		p.Remote, p.TrustMode = "origin", fleet.TrustDirectPR
		p.Bindings = map[string]string{FleetProjectBindingAIReview: fleetAIReviewOn, FleetProjectBindingIssueAutoClose: "true"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	guard := e.svc.Commander.Deliverer.Forge.(*fleetMergeForge)
	guard.Forge, guard.MergeAt = e.hub, e.hub.mergeAt
	guard.Activity = func(context.Context, string, int) (fleetPRActivity, error) {
		return fleetPRActivity{Open: true, UpdatedAt: time.Now().Add(-time.Hour)}, nil
	}
	e.svc.IssueSync.Host = waiverIssueHost{e.host, e.hub}
	e.svc.IssueSync.Acceptance = e.svc.Acceptance
	n := 0
	e.reviewer.replies = append(e.reviewer.replies, waiverFinding(&n))
	e.start()

	script := `#!/bin/sh
printf 'run\n' >> work.txt
cat <<'JSONEOF'
` + func() string {
		line, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text",
			"text": reportBlock(`{"items":[{"id":"item-4","status":"evidence_submitted","evidence":[{"type":"file","ref":"work.txt","note":"done"}]},{"id":"item-5","status":"evidence_submitted","evidence":[{"type":"file","ref":"work.txt","note":"done"}]}]}`)}}}})
		return string(line)
	}() + `
JSONEOF
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"s1"}'
`
	if err := os.WriteFile(e.agent, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	e.svc.Runner.Binary = e.agent
	e.setIssue(3, "first", "second")
	e.id = e.dispatch(3)
	e.run()
	e.until("three rounds used", func() bool {
		return strings.Contains(e.now().StatusReason, "after 3 of 3 review rounds")
	})
	e.post("/api/fleet/tasks/"+e.id+"/reply", `{"text":"fix the rest"}`, http.StatusOK)
	e.until("the limit to stop the new head", func() bool {
		task := e.now()
		return task.Status == fleet.StatusNeedsDecision && strings.Contains(task.StatusReason, "review rounds used up (3 of 3) without a pass")
	})
	return e
}

// start runs the review service as alice does, polling often.
func (e *waiverEnv) start() {
	e.t.Helper()
	e.svc.Review.reviewer, e.svc.Review.ci = e.reviewer, e.hub
	e.svc.Review.settleFor, e.svc.Review.ciEvery = 2*time.Second, 50*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	review := e.svc.Review
	go func() { defer close(done); _ = review.Run(ctx, e.svc.Bus) }()
	var once sync.Once
	e.stop = func() { once.Do(func() { cancel(); <-done }) }
	e.t.Cleanup(e.stop)
}

// restart throws the service away and opens its tables afresh.
func (e *waiverEnv) restart() {
	e.t.Helper()
	e.stop()
	if err := e.svc.attachReview(e.storage.db, "sonnet"); err != nil {
		e.t.Fatal(err)
	}
	e.start()
}

func (e *waiverEnv) git(dir string, args ...string) string {
	e.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *waiverEnv) now() fleet.Task {
	e.t.Helper()
	task, err := e.svc.Store.GetTask(context.Background(), e.id)
	if err != nil {
		e.t.Fatal(err)
	}
	return task
}

func (e *waiverEnv) until(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			task := e.now()
			e.t.Fatalf("timed out waiting for %s: %s: %s", what, task.Status, task.StatusReason)
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.svc.Scheduler.Wait()
	e.svc.Review.Wait()
}

// stays checks that many polls and repeated events leave the task waiting.
func (e *waiverEnv) stays(when string) {
	e.t.Helper()
	for i := 0; i < 5; i++ {
		e.svc.Review.Trigger(context.Background(), e.id)
		time.Sleep(60 * time.Millisecond)
	}
	e.svc.Review.Wait()
	if task := e.now(); task.Status != fleet.StatusReviewReady {
		e.t.Fatalf("%s: task went to %s: %s", when, task.Status, task.StatusReason)
	}
}

func (e *waiverEnv) act(action string) (int, map[string]any) {
	return e.call(http.MethodPost, "/api/fleet/tasks/"+e.id+"/"+action, "{}", true)
}

func (e *waiverEnv) pass() {
	e.t.Helper()
	if code, out := e.act("pass"); code != http.StatusOK || out["status"] != string(fleet.StatusReviewReady) {
		e.t.Fatalf("pass: %d %v", code, out)
	}
}

func (e *waiverEnv) approveItems() {
	for _, id := range waiverItems {
		e.post("/api/fleet/tasks/"+e.id+"/acceptance/decide", fmt.Sprintf(`{"item_id":%q,"decision":"approved"}`, id), http.StatusOK)
	}
}

func (e *waiverEnv) events(kind string) int {
	events, err := e.svc.taskEvents(context.Background(), e.id)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == kind {
			n++
		}
	}
	return n
}

// The whole of issue #319: rounds used up, a newer head, the owner waves it
// through, and it is approved and merged in the normal way.
func TestFleetWaiverFromLimitToMerge(t *testing.T) {
	e := newWaiverEnv(t)
	before, err := e.svc.ReviewView(context.Background(), e.id)
	if err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.stays("after pass")
	e.restart()
	e.stays("after a restart")

	head := e.git(e.now().WorktreePath, "rev-parse", "HEAD")
	view := e.get("/api/fleet/tasks/" + e.id + "/reviews")
	waiver, _ := view["waiver"].(map[string]any)
	if waiver["head_sha"] != head || waiver["actor"] == "" || waiver["tree_sha"] == "" || waiver["evidence_sha256"] == "" ||
		waiver["at"] == nil || waiver["round"] != float64(3) || waiver["superseded_at"] != nil {
		t.Fatalf("waiver = %v", waiver)
	}
	// It is not a pass: no round was added or changed, and the gate says no.
	after, _ := e.svc.ReviewView(context.Background(), e.id)
	a, _ := json.Marshal(before.Rounds)
	b, _ := json.Marshal(after.Rounds)
	if string(a) != string(b) || e.reviewer.count() != 3 || after.Rounds[2].HeadSHA == head {
		t.Fatalf("rounds changed: %s\n%s", a, b)
	}
	if ok, err := e.svc.FleetReviewPassed(context.Background(), e.id, waiver["base_sha"].(string), head); ok || err != nil {
		t.Fatalf("the waiver counts as a pass: %v %v", ok, err)
	}
	if n := e.events(EventFleetReviewWaived); n != 1 {
		t.Fatalf("%d decision events", n)
	}

	// Nor does it approve an item.
	if code, out := e.act("merge"); code != http.StatusConflict || out["code"] != "action_unavailable" || !strings.Contains(fmt.Sprint(out["error"]), fleetWhyItemsOpen) {
		t.Fatalf("merge with open items: %d %v", code, out)
	}
	e.approveItems()
	e.stays("after approving the items")

	for _, c := range []struct {
		state fleet.CheckState
		code  string
	}{{fleet.CheckPending, "checks_pending"}, {fleet.CheckFailed, "checks_failed"}} {
		e.hub.set(func() { e.hub.checks = []fleet.Check{{Name: "unit", State: c.state}} })
		if code, out := e.act("merge"); code != http.StatusConflict || out["code"] != c.code {
			t.Fatalf("merge with %v CI: %d %v", c.state, code, out)
		}
		e.stays("held by CI")
	}
	e.hub.set(func() { e.hub.checks = []fleet.Check{{Name: "unit", State: fleet.CheckPassed}}; e.hub.conflict = true })
	if code, _ := e.act("merge"); code == http.StatusOK {
		t.Fatal("merged despite a conflict")
	}
	e.hub.set(func() { e.hub.conflict = false; e.hub.base = "release" })
	if code, out := e.act("merge"); code != http.StatusConflict || out["code"] != fleetHoldWaiverPRTarget {
		t.Fatalf("merge into another branch: %d %v", code, out)
	}
	e.hub.set(func() { e.hub.base = "main" })
	if len(e.hub.merges) != 0 || e.now().Status != fleet.StatusReviewReady {
		t.Fatalf("merges %v, status %s", e.hub.merges, e.now().Status)
	}

	if code, out := e.act("merge"); code != http.StatusOK || out["status"] != string(fleet.StatusDone) {
		t.Fatalf("merge: %d %v", code, out)
	}
	if len(e.hub.merges) != 1 || e.hub.merges[0] != head || e.hub.opens != 1 {
		t.Fatalf("merges %v (head %s), opens %d", e.hub.merges, head, e.hub.opens)
	}
	res, err := e.svc.IssueSync.Sync(context.Background(), e.id, IssueSyncOptions{})
	if err != nil || !res.Closed {
		t.Fatalf("issue not closed: %+v, %v", res, err)
	}
	// The flow as the timeline shows it (go test -v).
	events, err := e.svc.taskEvents(context.Background(), e.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		switch ev.Type {
		case fleet.EventStatus, EventFleetReview, EventFleetReviewWaived, fleet.EventDeliveryApproved, fleetEventIssueClosed:
			t.Logf("%s %s", ev.Type, ev.Payload)
		}
	}
}

// Without the owner's decision the limit holds, whoever moves the task.
func TestFleetWaiverNeedsTheOwner(t *testing.T) {
	e := newWaiverEnv(t)
	if _, err := e.svc.Store.Transition(context.Background(), e.id, fleet.StatusReviewReady, "moved by something else"); err != nil {
		t.Fatal(err)
	}
	e.until("the limit", func() bool { return e.now().Status == fleet.StatusNeedsDecision })
	if r := e.now().StatusReason; !strings.Contains(r, "review rounds used up") {
		t.Fatal(r)
	}
	if code, _ := e.call(http.MethodPost, "/api/fleet/tasks/"+e.id+"/pass", "{}", false); code == http.StatusOK || e.now().Status != fleet.StatusNeedsDecision {
		t.Fatal("waved through without the command token")
	}
	// A second press finds nothing to decide and leaves the first decision be.
	e.pass()
	if _, err := e.svc.Pass(context.Background(), fleetActor(42), e.id); err == nil {
		t.Fatal("a review_ready task was waved through again")
	}
	e.stays("after a second press")
}

// Telegram's button goes the same way and words a refusal itself.
func TestFleetWaiverFromTelegram(t *testing.T) {
	e := newWaiverEnv(t)
	i18n, err := newBundledI18nManager("zh-TW")
	if err != nil {
		t.Fatal(err)
	}
	e.bot.i18n = i18n
	if err := e.cards.Post(context.Background(), e.key, e.now()); err != nil {
		t.Fatal(err)
	}
	hold := &holdEnv{webFleetEnv: e.webFleetEnv, task: e.now()}
	if answer, _ := hold.sentAfterPress(fleetActPass); answer != "已放行，送審中。" {
		t.Fatalf("answer = %q", answer)
	}
	e.stays("after Telegram's pass")
	e.approveItems()
	e.hub.set(func() { e.hub.base = "release" })
	_, sent := hold.sentAfterPress(fleetActMerge)
	if len(sent) != 1 || !strings.Contains(sent[0], "#17") || !strings.Contains(sent[0], "release") || strings.Contains(sent[0], "{") {
		t.Fatalf("sent = %q", sent)
	}
	e.hub.set(func() { e.hub.base = "main" })
	hold.sentAfterPress(fleetActMerge)
	if e.now().Status != fleet.StatusDone || len(e.hub.merges) != 1 {
		t.Fatalf("status %s, merges %v", e.now().Status, e.hub.merges)
	}
}

// The decision is about one head, tree and evidence. Any change to them ends
// it, without anyone pressing anything, and the usual limit applies again.
func TestFleetWaiverEndsWhenTheChangeMoves(t *testing.T) {
	cases := map[string]func(e *waiverEnv){
		"head": func(e *waiverEnv) { e.git(e.now().WorktreePath, "commit", "-q", "--allow-empty", "-m", "more") },
		"tree": func(e *waiverEnv) {
			if err := os.WriteFile(filepath.Join(e.now().WorktreePath, "extra.txt"), []byte("x"), 0o644); err != nil {
				e.t.Fatal(err)
			}
		},
		"evidence": func(e *waiverEnv) {
			if _, err := e.svc.Store.RecordVerification(context.Background(), e.id, []fleet.Verification{{Name: "t", Command: "test -f work.txt", Passed: true}}); err != nil {
				e.t.Fatal(err)
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			e := newWaiverEnv(t)
			e.pass()
			e.stays("before the change")
			e.approveItems()
			e.stop() // the owner is quicker than the poll
			change(e)
			if code, out := e.act("merge"); code != http.StatusConflict || out["code"] != fleetHoldWaiverStale || len(e.hub.merges) != 0 {
				t.Fatalf("merge of something else: %d %v", code, out)
			}
			e.restart()
			e.until("the limit to apply again", func() bool { return e.now().Status == fleet.StatusNeedsDecision })
			if r := e.now().StatusReason; !strings.Contains(r, "review rounds used up (3 of 3)") {
				t.Fatal(r)
			}
			v, _ := e.svc.ReviewView(context.Background(), e.id)
			if v.Waiver == nil || v.Waiver.SupersededAt == nil {
				t.Fatalf("waiver = %+v", v.Waiver)
			}
		})
	}
}

// A push to the pull request that the checkout does not have is not what the
// owner saw, even when it lands between the checks and the merge.
func TestFleetWaiverPinsTheMergedHead(t *testing.T) {
	e := newWaiverEnv(t)
	ctx := context.Background()
	e.pass()
	e.approveItems()
	// Issue #5 waits for #3.
	e.setIssue(5, "follow up")
	e.host.issues[5].Body += "\nDepends on #3\n"
	e.svc.Milestones.Host = &fakeMilestones{issues: map[int]milestoneIssue{
		3: {Number: 3, Title: "Issue", State: "open", Body: e.host.issues[3].Body},
		5: {Number: 5, Title: "Issue", State: "open", Body: e.host.issues[5].Body},
	}}
	dependent := e.dispatch(5)
	unfinished := func(when string) {
		t.Helper()
		if _, err := e.svc.IssueSync.Sync(ctx, e.id, IssueSyncOptions{}); err != nil {
			t.Fatal(err)
		}
		e.svc.recheckAllWaiting(ctx)
		waiting, err := e.svc.Store.GetTask(ctx, dependent)
		if err != nil {
			t.Fatal(err)
		}
		if s := e.now().Status; s != fleet.StatusReviewReady || len(e.hub.merges) != 0 || e.hub.state != "OPEN" ||
			len(e.host.closed) != 0 || e.host.issues[3].State != "OPEN" || waiting.Status != fleet.StatusHeld {
			t.Fatalf("%s: task %s, merges %v, pull request %s, closed %v, issue %s, dependent %s", when, s, e.hub.merges, e.hub.state,
				e.host.closed, e.host.issues[3].State, waiting.Status)
		}
	}
	unfinished("before the merge")
	push := func() {
		clone := t.TempDir()
		e.git(clone, "clone", "-q", "-b", e.hub.branch, e.hub.remote, ".")
		e.git(clone, "commit", "-q", "--allow-empty", "-m", "someone else")
		e.git(clone, "push", "-q")
	}
	e.hub.set(func() { e.hub.beforeMerge = push })
	if code, _ := e.act("merge"); code == http.StatusOK || len(e.hub.merges) != 0 {
		t.Fatalf("merged a head pushed during the merge: %v", e.hub.merges)
	}
	unfinished("pushed during the merge")
	e.hub.set(func() { e.hub.beforeMerge = nil })
	if code, out := e.act("merge"); code != http.StatusConflict || out["code"] != fleetHoldWaiverPRHead {
		t.Fatalf("merge of another head: %d %v", code, out)
	}
	unfinished("at another head")
}

// Waving a task through is not waving CI through: a project that skips merge
// checks still has them read at the waived head, and only green ones merge.
func TestFleetWaiverIgnoresSkipMergeChecks(t *testing.T) {
	e := newWaiverEnv(t)
	ctx := context.Background()
	if _, err := e.svc.Commander.UpdateProject(ctx, fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
		p.SkipMergeChecks = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.approveItems()
	head := e.git(e.now().WorktreePath, "rev-parse", "HEAD")
	named := func(names string) {
		t.Helper()
		if _, err := e.svc.Commander.UpdateProject(ctx, fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
			p.Bindings[FleetProjectBindingAutoDeliveryChecks] = names
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	held := func(what, code string) {
		t.Helper()
		e.hub.set(func() { e.hub.readAt = nil })
		if got, out := e.act("merge"); got != http.StatusConflict || out["code"] != code {
			t.Fatalf("%s: %d %v", what, got, out)
		}
		if _, err := e.svc.IssueSync.Sync(ctx, e.id, IssueSyncOptions{}); err != nil {
			t.Fatal(err)
		}
		for _, sha := range e.hub.readAt {
			if sha != head {
				t.Fatalf("%s: read the checks of %s, not %s", what, sha, head)
			}
		}
		if s := e.now().Status; s != fleet.StatusReviewReady || len(e.hub.merges) != 0 || len(e.host.closed) != 0 || len(e.hub.readAt) == 0 {
			t.Fatalf("%s: task %s, merges %v, closed %v, read at %v", what, s, e.hub.merges, e.host.closed, e.hub.readAt)
		}
	}
	checks := func(list ...fleet.Check) { e.hub.set(func() { e.hub.checks = list }) }
	ci := e.hub.fakeCIHost

	checks(fleet.Check{Name: "unit", State: fleet.CheckPending})
	held("pending", "checks_pending")
	checks(fleet.Check{Name: "unit", State: fleet.CheckFailed})
	held("failed", "checks_failed")
	checks(fleet.Check{Name: "unit", State: fleet.CheckPassed})
	named("ubuntu")
	held("a named check is missing", "checks_pending")
	named("")
	ci.set(func() { ci.required = []string{"Godot tests"} })
	held("a check GitHub requires is missing", "checks_pending")
	// Green on another commit says nothing about this one.
	ci.set(func() {
		ci.conclusion, ci.runs, ci.runSHA = "", []fleetCIRun{{Name: "Godot tests", Status: "completed", Conclusion: "success"}}, strings.Repeat("a", 40)
	})
	held("passed on another commit only", "checks_pending")
	ci.set(func() { ci.conclusion, ci.runs, ci.runSHA, ci.required = "-", nil, "", nil })
	ci.set(func() { ci.workflows = []fleetCIRun{{Name: "CI", Status: "completed", Conclusion: "action_required"}} })
	held("a workflow waits for approval", "checks_failed")
	ci.set(func() { ci.workflows = nil })
	checks()
	ci.set(func() { ci.updated = time.Now() })
	held("not registered yet", "checks_not_registered")
	checks(fleet.Check{Name: "unit", State: fleet.CheckPassed})
	ci.set(func() { ci.err = errors.New("HTTP 502") })
	held("unreadable", "checks_unreadable")
	// Turning the review off does not turn the decision into a free pass.
	ci.set(func() { ci.err = nil })
	if _, err := e.svc.SetProjectReview(ctx, fleetActor(42), e.project.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	checks(fleet.Check{Name: "unit", State: fleet.CheckFailed})
	held("failed with the review off", "checks_failed")

	checks(fleet.Check{Name: "unit", State: fleet.CheckPassed})
	if code, out := e.act("merge"); code != http.StatusOK || out["status"] != string(fleet.StatusDone) {
		t.Fatalf("merge with green CI: %d %v", code, out)
	}
	if len(e.hub.merges) != 1 || e.hub.merges[0] != head {
		t.Fatalf("merges %v, head %s", e.hub.merges, head)
	}
	if p := mustProject(t, e.svc, e.project.ID); !p.SkipMergeChecks {
		t.Fatal("the project's own setting was changed")
	}
}

// A check the project names must have passed on the waived head, even when
// the pull request does not list it.
func TestFleetWaiverNamedChecks(t *testing.T) {
	e := newWaiverEnv(t)
	if _, err := e.svc.Commander.UpdateProject(context.Background(), fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
		p.Bindings[FleetProjectBindingAutoDeliveryChecks] = "ubuntu"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.approveItems()
	for _, c := range []struct{ conclusion, code string }{{"-", "checks_pending"}, {"", "checks_pending"}, {"failure", "checks_failed"}, {"skipped", "checks_failed"}} {
		e.hub.fakeCIHost.set(func() { e.hub.conclusion = c.conclusion })
		if code, out := e.act("merge"); code != http.StatusConflict || out["code"] != c.code {
			t.Fatalf("%q: %d %v", c.conclusion, code, out)
		}
	}
	e.hub.fakeCIHost.set(func() { e.hub.conclusion = "success" })
	if code, out := e.act("merge"); code != http.StatusOK {
		t.Fatalf("merge: %d %v", code, out)
	}
}

// What was waved through uncommitted is committed by the delivery: the same
// tree on a new head, still the same decision.
func TestFleetWaiverCoversTheDeliveryCommit(t *testing.T) {
	e := newWaiverEnv(t)
	dir := e.now().WorktreePath
	old := e.git(dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "late.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.stays("after the delivery commit")
	w, err := e.svc.Review.store.waiver(context.Background(), e.id)
	head := e.git(dir, "rev-parse", "HEAD")
	if err != nil || head == old || w.HeadSHA != head || w.Dirty || w.SupersededAt != nil {
		t.Fatalf("waiver %+v, head %s, %v", w, head, err)
	}
}

// A round still running when the owner decides is recorded, and not acted on.
func TestFleetWaiverOverrulesARunningRound(t *testing.T) {
	e := newWaiverEnv(t)
	e.stop()
	ctx := context.Background()
	snap, err := e.svc.reviewSnapshot(ctx, e.now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	round, err := e.svc.Review.store.start(ctx, snap)
	if err != nil {
		t.Fatal(err)
	}
	e.pass()
	round.Status, round.Findings = fleetReviewChanges, []fleetReviewFinding{blockingFinding}
	if err := e.svc.Review.conclude(ctx, e.now(), round, nil); err != nil {
		t.Fatal(err)
	}
	v, _ := e.svc.ReviewView(ctx, e.id)
	if last := v.Rounds[len(v.Rounds)-1]; last.Status != fleetReviewChanges || last.Outcome != fleetReviewOverruled || last.ReworkAt != nil {
		t.Fatalf("round = %+v", last)
	}
	e.restart()
	e.stays("after the late result")
}

// With no review left to give CI evidence to, a waived task stops waiting for
// it: the wait's deadline cannot hand it back either.
func TestFleetWaiverEndsAnExhaustedCIWait(t *testing.T) {
	e := newCIEnv(t, true, fleetReviewConfig{CITimeoutMinutes: 5, BudgetUSD: 0.05})
	id := e.dispatch()
	e.waitingRound(id)
	e.offset.Store(int64(6 * time.Minute))
	e.poll()
	if s := e.task(id).Status; s != fleet.StatusNeedsDecision {
		t.Fatalf("status %s", s)
	}
	if _, err := e.svc.Pass(context.Background(), fleet.Actor{ID: "42", Via: "test"}, id); err != nil {
		t.Fatal(err)
	}
	e.svc.Review.Trigger(context.Background(), id)
	e.waitFor("the wait to end", func() bool { return e.view(id).Outcome == fleetReviewOverruled })
	e.offset.Store(int64(3 * time.Hour))
	e.poll()
	if s := e.task(id).Status; s != fleet.StatusReviewReady || e.reviewer.count() != 1 {
		t.Fatalf("status %s, reviews %d", s, e.reviewer.count())
	}
}

// The pull request was merged on GitHub and the issue closed there while the
// task waited for a decision: it is finished, without a run or a new pull
// request, and its items keep what was decided on them.
func TestFleetMergedOutsideFinishesNeedsDecision(t *testing.T) {
	e := newWaiverEnv(t)
	ctx := context.Background()
	runs := e.events(fleet.EventRunStarted)
	sync := func() fleet.Task {
		t.Helper()
		if _, err := e.svc.IssueSync.Sync(ctx, e.id, IssueSyncOptions{}); err != nil {
			t.Fatal(err)
		}
		return e.now()
	}
	reader := fleetVerifiedPullRequests{e.svc.IssueSync}
	refused := func(what string) {
		t.Helper()
		if task := sync(); task.Status != fleet.StatusNeedsDecision {
			t.Fatalf("%s: task became %s", what, task.Status)
		}
		if st, err := reader.PullRequestState(ctx, e.project.RepoPath, 17); st == fleet.PullRequestMerged || (err == nil && e.hub.state == "MERGED") {
			t.Fatalf("%s: the reconciler was told %q, %v", what, st, err)
		}
	}
	refused("open")
	e.hub.set(func() { e.hub.state = "CLOSED" })
	refused("closed without merging")
	e.host.issues[3].State = "CLOSED"
	e.hub.set(func() { e.hub.state, e.hub.base = "MERGED", "release" })
	refused("merged into another branch")
	branch := e.hub.branch
	e.hub.set(func() { e.hub.base, e.hub.branch = "main", "main" })
	refused("another branch's pull request")
	e.hub.set(func() { e.hub.branch = branch })
	dir := e.now().WorktreePath
	e.git(dir, "commit", "-q", "--allow-empty", "-m", "never pushed")
	refused("without the task's head")
	e.git(dir, "reset", "-q", "--hard", "HEAD^")

	// Merged, but the issue is open and the items undecided: still waiting.
	e.host.issues[3].State = "OPEN"
	if task := sync(); task.Status != fleet.StatusNeedsDecision {
		t.Fatalf("finished with open items: %s", task.Status)
	}
	rec := &fleet.Reconciler{Store: e.svc.Store, PullRequests: reader, Issues: shipAcceptanceIssueHost{e.host}}
	if moved, err := rec.Scan(ctx); err != nil || len(moved) != 0 || e.now().Status != fleet.StatusNeedsDecision || len(e.host.closed) != 0 {
		t.Fatalf("the reconciler finished it with open items: %v, %v, closed %v", moved, err, e.host.closed)
	}
	if set := e.svc.TaskActions(ctx, e.now()); set.Can(fleetOpRetry) || set.Can(fleetOpPass) || !set.Can(fleetOpReply) {
		t.Fatalf("a merged task may be run or delivered again: %+v", set)
	}

	e.host.issues[3].State = "CLOSED"
	if st, err := reader.PullRequestState(ctx, e.project.RepoPath, 17); err != nil || st != fleet.PullRequestMerged {
		t.Fatalf("merged and closed, but the reconciler was told %q, %v", st, err)
	}
	if !e.svc.IssueSync.needsRecheck(ctx, e.now()) {
		t.Fatal("the timer would not look again")
	}
	if task := sync(); task.Status != fleet.StatusDone {
		t.Fatalf("merged and closed, but %s", task.Status)
	}
	st, err := e.svc.Acceptance(ctx, e.id)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range st.active() {
		if it.Decision == acceptDecisionApproved {
			t.Fatalf("item approved by nobody: %+v", it)
		}
	}
	if got := e.events(fleet.EventRunStarted); got != runs || e.hub.opens != 1 || len(e.hub.merges) != 0 || e.events(fleet.EventReconciled) != 1 {
		t.Fatalf("runs %d of %d, opens %d, merges %v", got, runs, e.hub.opens, e.hub.merges)
	}
	if got := e.svc.endedOutside(ctx, e.now()); got != fleetEndedPRMerged {
		t.Fatalf("ended outside = %q", got)
	}
}
