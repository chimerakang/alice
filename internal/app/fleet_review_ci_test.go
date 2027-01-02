package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// fakeCIHost is GitHub as the CI wait sees it. The pull request's head is the
// checkout's HEAD at the last push.
type fakeCIHost struct {
	mu            sync.Mutex
	pr            *autoPR
	pushes, opens int
	conclusion    string // of the "ubuntu" run; "" is still running, "-" is absent
	runSHA        string // overrides the head the run belongs to
	log           string
	err           error
	follow        bool         // the pull request's head is always the checkout's
	runs          []fleetCIRun // replaces the "ubuntu" run when set; HeadSHA defaults to the head
	workflows     []fleetCIRun
	updated       time.Time // the pull request's last change
	required      []string  // what GitHub requires on the target branch
}

func (h *fakeCIHost) head(dir string) string {
	out, _ := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	return strings.TrimSpace(string(out))
}

func (h *fakeCIHost) set(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f()
}

func (h *fakeCIHost) Repository(context.Context, string, string) (string, error) { return "o/r", nil }

func (h *fakeCIHost) FindPullRequest(context.Context, string, string, string) (autoPR, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pr == nil {
		return autoPR{}, false, nil
	}
	return *h.pr, true, nil
}

func (h *fakeCIHost) PullRequest(_ context.Context, dir string, _ int) (autoPR, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pr == nil {
		return autoPR{}, errors.New("no such pull request")
	}
	if h.follow {
		h.pr.HeadSHA = h.head(dir)
	}
	return *h.pr, nil
}

func (h *fakeCIHost) OpenPullRequest(_ context.Context, dir string, pr fleet.PullRequest) (string, int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opens++
	h.pr = &autoPR{Number: 7, URL: "https://github.com/o/r/pull/7", State: "OPEN", HeadBranch: pr.Branch, HeadSHA: h.head(dir)}
	return h.pr.URL, h.pr.Number, nil
}

func (h *fakeCIHost) Push(_ context.Context, dir, _, _ string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pushes++
	if h.pr != nil {
		h.pr.HeadSHA = h.head(dir)
	}
	return nil
}

func (h *fakeCIHost) CheckRuns(_ context.Context, _, _, sha string) ([]fleetCIRun, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil || h.conclusion == "-" {
		return nil, h.err
	}
	if h.runSHA != "" {
		sha = h.runSHA
	}
	if h.runs != nil {
		return fakeRunsAt(h.runs, sha), nil
	}
	start := time.Now().Add(-time.Hour)
	run := fleetCIRun{Name: "ubuntu", Status: "in_progress", HeadSHA: sha, JobID: 1, URL: "https://github.com/o/r/actions/runs/1", StartedAt: start}
	if h.conclusion != "" {
		run.Status, run.Conclusion, run.CompletedAt = "completed", h.conclusion, start.Add(90*time.Second)
	}
	return []fleetCIRun{run}, nil
}

func (h *fakeCIHost) Activity(context.Context, string, int) (fleetPRActivity, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return fleetPRActivity{Open: true, UpdatedAt: h.updated}, nil
}

func (h *fakeCIHost) WorkflowRuns(_ context.Context, _, _, sha string) ([]fleetCIRun, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return fakeRunsAt(h.workflows, sha), nil
}

func (h *fakeCIHost) RequiredChecks(context.Context, string, string, string) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.required, nil
}

func fakeRunsAt(runs []fleetCIRun, sha string) []fleetCIRun {
	out := append([]fleetCIRun{}, runs...)
	for i := range out {
		if out[i].HeadSHA == "" {
			out[i].HeadSHA = sha
		}
	}
	return out
}

func (h *fakeCIHost) Job(context.Context, string, string, int64) ([]fleetCIStep, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return []fleetCIStep{{Name: "go test", Conclusion: h.conclusion}}, h.log, nil
}

func ciReply(findings ...fleetReviewFinding) func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error) {
	return func(_ fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
		v := fleetReviewVerdict{TaskID: b.Task, BaseSHA: b.Base, HeadSHA: b.Head, TreeSHA: b.Tree, Verdict: fleetVerdictAwaitingCI,
			Summary: "needs the Ubuntu runner", Findings: append([]fleetReviewFinding{}, findings...),
			Checks:     []fleetReviewCheck{{Item: fleetReviewGoalItem, Result: fleetCheckUnclear, Evidence: "only CI can show it"}},
			CIRequired: []fleetReviewCIRequirement{{Check: "ubuntu", Tests: []string{"TestRender"}}}}
		raw, _ := json.Marshal(v)
		return fleetReviewerResult{Text: "```fleet-review\n" + string(raw) + "\n```\n", CostUSD: 0.1}, nil
	}
}

type ciEnv struct {
	*reviewEnv
	host   *fakeCIHost
	offset atomic.Int64 // added to the review's clock
}

// newCIEnv is a review environment whose reviewer first waits for CI. With
// remote, the task may write to the remote by the time it is reviewed.
func newCIEnv(t *testing.T, remote bool, cfg fleetReviewConfig, replies ...func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error)) *ciEnv {
	t.Helper()
	e := &ciEnv{reviewEnv: newReviewEnv(t, true, []string{"test -f work.txt"}, cfg), host: &fakeCIHost{log: "=== RUN TestRender\n--- PASS: TestRender (0.01s)"}}
	e.svc.Review.ci = e.host
	// A real remote, so that a direct-pr delivery after a rework can push.
	bare := t.TempDir()
	e.git(bare, "init", "-q", "--bare")
	e.git(e.project.RepoPath, "remote", "add", "origin", bare)
	e.git(e.project.RepoPath, "push", "-q", "origin", "main")
	e.svc.Review.store.now = func() time.Time { return time.Now().Add(time.Duration(e.offset.Load())) }
	first := ciReply()
	if len(replies) > 0 {
		first, replies = replies[0], replies[1:]
	}
	e.reviewer.replies = append(e.reviewer.replies, func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
		// The task is at review_ready here, so its delivery is over.
		mode := fleet.TrustLocalOnly
		if remote {
			mode = fleet.TrustDirectPR
		}
		db := fleetDatabase()
		if _, err := db.Exec(`UPDATE fleet_tasks SET trust_mode = ? WHERE id = ?`, string(mode), b.Task); err != nil {
			return fleetReviewerResult{}, err
		}
		if _, err := db.Exec(`UPDATE fleet_projects SET remote = 'origin' WHERE id = ?`, e.project.ID); err != nil {
			return fleetReviewerResult{}, err
		}
		return first(req, b)
	})
	if len(replies) == 0 {
		replies = append(replies, verdictReply(fleetVerdictPass, 0.1))
	}
	e.reviewer.replies = append(e.reviewer.replies, replies...)
	return e
}

func (e *ciEnv) waitingRound(id string) {
	e.t.Helper()
	e.waitFor("the CI wait", func() bool {
		v := e.view(id)
		return v.Result == fleetReviewAwaitingCI && v.Rounds[0].CI != nil && v.Rounds[0].CI.CheckedAt != nil
	})
}

// poll is one tick of the CI ticker.
func (e *ciEnv) poll() {
	e.svc.Review.pollWaiting(context.Background())
	e.svc.Review.Wait()
	e.svc.Scheduler.Wait()
	e.svc.Review.Wait()
}

func TestFleetReviewCIDelayedPass(t *testing.T) {
	e := newCIEnv(t, true, fleetReviewConfig{MaxRounds: 1})
	id := e.dispatch()
	e.waitingRound(id)

	// No pull request yet: it was pushed and opened once, and the task waits.
	v := e.view(id)
	ci := v.Rounds[0].CI
	if e.task(id).Status != fleet.StatusReviewReady || e.task(id).PRNumber != 7 || ci.State != fleetCIWaiting ||
		ci.PRURL == "" || len(ci.Checks) != 1 || ci.Checks[0].State != fleetCICheckPending || ci.Checks[0].URL == "" || v.RoundsUsed != 0 {
		t.Fatalf("task %s, view %+v, ci %+v", e.task(id).Status, v, ci)
	}
	// Results of an earlier commit arriving late, and results that are not a
	// pass, change nothing.
	for _, c := range []struct{ conclusion, sha, state string }{
		{"success", "0000000000000000000000000000000000000000", fleetCICheckMissing},
		{"skipped", "", fleetCICheckNotPassed}, {"cancelled", "", fleetCICheckNotPassed},
		{"stale", "", fleetCICheckNotPassed}, {"-", "", fleetCICheckMissing},
	} {
		e.host.set(func() { e.host.conclusion, e.host.runSHA = c.conclusion, c.sha })
		e.poll()
		if got := e.view(id).Rounds[0].CI.Checks[0].State; got != c.state || e.reviewer.count() != 1 {
			t.Fatalf("%q: state %s, reviews %d", c.conclusion, got, e.reviewer.count())
		}
	}
	// Green, but the named test was skipped.
	e.host.set(func() {
		e.host.conclusion, e.host.runSHA, e.host.log = "success", "", "=== RUN TestRender\n--- SKIP: TestRender (0.00s)"
	})
	e.poll()
	if got := e.view(id).Rounds[0].CI.Checks[0]; got.State != fleetCICheckTestMissing || e.reviewer.count() != 1 {
		t.Fatalf("skipped test: %+v", got)
	}
	// A restart in the middle of the wait neither dispatches nor reviews.
	e.svc.Review.recoverInterrupted(context.Background())
	e.svc.Review.scan(context.Background())
	e.svc.Review.Wait()
	if e.reviewer.count() != 1 || e.agentRuns() != 1 || e.host.opens != 1 {
		t.Fatalf("after restart: reviews %d, runs %d, opens %d", e.reviewer.count(), e.agentRuns(), e.host.opens)
	}

	e.host.set(func() { e.host.log = "--- PASS: TestRender (1s)" })
	e.poll()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	e.poll() // a duplicate event
	v = e.view(id)
	first := v.Rounds[0]
	if e.reviewer.count() != 2 || e.host.opens != 1 || v.RoundsUsed != 1 || len(v.Rounds) != 2 ||
		first.Outcome != fleetCIOutcomePassed || first.CI.State != fleetCIPassed || first.CI.Checks[0].DurationSeconds != 90 {
		t.Fatalf("reviews %d, opens %d, view %+v", e.reviewer.count(), e.host.opens, v)
	}
	prompt := e.reviewer.calls[1].Prompt
	for _, want := range []string{"## CI results", "actions/runs/1", "1m30s", "TestRender"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("re-review prompt lacks %q", want)
		}
	}
	task := e.task(id)
	if !e.passed(id, v.Rounds[1].BaseSHA, e.git(task.WorktreePath, "rev-parse", "HEAD")) {
		t.Fatal("gate refused the passed review")
	}
}

func TestFleetReviewCIFailureGoesBack(t *testing.T) {
	var e *ciEnv
	e = newCIEnv(t, true, fleetReviewConfig{}, ciReply(), func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
		e.host.set(func() { e.host.conclusion = "success" }) // the rework fixed it
		return verdictReply(fleetVerdictPass, 0.1)(req, b)
	})
	e.host.conclusion, e.host.log, e.host.follow = "failure", "boom: assertion failed", true
	id := e.dispatch()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	v := e.view(id)
	first := v.Rounds[0]
	if e.agentRuns() != 2 || e.reviewer.count() != 2 || first.Status != fleetReviewChanges || first.ReworkAt == nil ||
		first.CI.State != fleetCIFailed || v.RoundsUsed != 2 {
		t.Fatalf("runs %d, reviews %d, view %+v", e.agentRuns(), e.reviewer.count(), v)
	}
	if f := first.Findings[len(first.Findings)-1]; !strings.Contains(f.Evidence, "boom") || !strings.Contains(f.Reason, "go test") {
		t.Fatalf("finding = %+v", f)
	}
}

func TestFleetReviewCIFailureKeepsRoundLimit(t *testing.T) {
	e := newCIEnv(t, true, fleetReviewConfig{MaxRounds: 1})
	e.host.conclusion = "failure"
	id := e.dispatch()
	e.waitStatus(id, fleet.StatusNeedsDecision, fleetReviewChanges)
	if e.agentRuns() != 1 {
		t.Fatalf("runs = %d", e.agentRuns())
	}
}

func TestFleetReviewCITimeoutAndResume(t *testing.T) {
	e := newCIEnv(t, true, fleetReviewConfig{CITimeoutMinutes: 5})
	id := e.dispatch()
	e.waitingRound(id)
	e.offset.Store(int64(6 * time.Minute))
	e.poll()
	reason := e.task(id).StatusReason
	if e.task(id).Status != fleet.StatusNeedsDecision || !strings.Contains(reason, `"ubuntu"`) ||
		!strings.Contains(reason, "actions/runs/1") || !strings.Contains(reason, "Options:") {
		t.Fatalf("status %s: %s", e.task(id).Status, reason)
	}
	e.poll() // nothing more is said about it
	if e.task(id).StatusReason != reason {
		t.Fatalf("notified again: %s", e.task(id).StatusReason)
	}
	// The owner sends it back: the wait starts over, without a new review.
	e.host.set(func() { e.host.conclusion = "success" })
	if _, err := e.svc.Store.Transition(context.Background(), id, fleet.StatusReviewReady, "back"); err != nil {
		t.Fatal(err)
	}
	e.svc.Review.Trigger(context.Background(), id)
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	if e.reviewer.count() != 2 || e.host.opens != 1 {
		t.Fatalf("reviews %d, opens %d", e.reviewer.count(), e.host.opens)
	}
}

func TestFleetReviewCIBlockedAndMixed(t *testing.T) {
	t.Run("local-only may not push", func(t *testing.T) {
		e := newCIEnv(t, false, fleetReviewConfig{})
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusNeedsDecision, fleetReviewAwaitingCI)
		if e.host.pushes != 0 || e.host.opens != 0 || !strings.Contains(e.task(id).StatusReason, "does not allow Alice to push") {
			t.Fatalf("pushes %d, reason %s", e.host.pushes, e.task(id).StatusReason)
		}
	})
	t.Run("no permission", func(t *testing.T) {
		e := newCIEnv(t, true, fleetReviewConfig{})
		e.host.err = errors.New("gh api: HTTP 403: Resource not accessible by integration")
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusNeedsDecision, fleetReviewAwaitingCI)
		if !strings.Contains(e.task(id).StatusReason, "HTTP 403") {
			t.Fatal(e.task(id).StatusReason)
		}
	})
	t.Run("a question for the owner comes first", func(t *testing.T) {
		human := blockingFinding
		human.RequiresHuman = true
		e := newCIEnv(t, true, fleetReviewConfig{}, ciReply(human))
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusNeedsDecision, fleetReviewNeedHuman)
		if e.host.opens != 0 || e.view(id).Rounds[0].CI != nil {
			t.Fatalf("opens %d", e.host.opens)
		}
	})
	t.Run("asks again after the evidence", func(t *testing.T) {
		e := newCIEnv(t, true, fleetReviewConfig{}, ciReply(), ciReply())
		e.host.conclusion = "success"
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusNeedsDecision, fleetReviewNeedHuman)
		if e.reviewer.count() != 2 {
			t.Fatalf("reviews = %d", e.reviewer.count())
		}
	})
}

func TestFleetReviewCINewCommitSupersedes(t *testing.T) {
	e := newCIEnv(t, true, fleetReviewConfig{})
	id := e.dispatch()
	e.waitingRound(id)
	dir := e.task(id).WorktreePath
	e.git(dir, "commit", "--allow-empty", "-m", "more")
	// The pass of the new commit waits for that commit's checks.
	e.host.set(func() { e.host.conclusion, e.host.follow = "success", true })
	e.poll()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	if v := e.view(id); v.Rounds[0].Outcome != fleetCIOutcomeSuperseded || e.reviewer.count() != 2 {
		t.Fatalf("view %+v", v)
	}
}

func TestFleetReviewCIHelpers(t *testing.T) {
	for url, want := range map[string]string{
		"git@github.com:o/r.git": "o/r", "https://github.com/o/r": "o/r", "https://github.com/o/r/pull/3": "o/r",
		"ssh://git@github.com/o/r.git": "o/r", "/tmp/bare": "",
	} {
		if got := fleetRepoOf(url); got != want {
			t.Errorf("fleetRepoOf(%q) = %q, want %q", url, got, want)
		}
	}
	// One failing run of a name outweighs a passing one.
	runs := []fleetCIRun{{Name: "c", HeadSHA: "h", Status: "completed", Conclusion: "success"},
		{Name: "c", HeadSHA: "h", Status: "completed", Conclusion: "failure"}}
	c, err := evaluateCI(context.Background(), &fakeCIHost{}, "", "o/r", "h", fleetReviewCIRequirement{Check: "c"}, runs)
	if err != nil || c.State != fleetCICheckFailed {
		t.Errorf("check = %+v, %v", c, err)
	}
	if fleetCIPermissionError(fmt.Errorf("HTTP 403: API rate limit exceeded")) {
		t.Error("a rate limit is worth waiting out")
	}
}
