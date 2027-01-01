package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// fakeReviewer answers review sessions from a script of replies.
type fakeReviewer struct {
	mu      sync.Mutex
	calls   []fleetReviewRequest
	replies []func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error)
}

// fleetReviewBinding is the snapshot a prompt asks the reviewer to bind to.
type fleetReviewBinding struct{ Task, Base, Head, Tree string }

var fleetReviewBindingRE = regexp.MustCompile(`\{"task_id": "([^"]+)", "base_sha": "([0-9a-f]+)", "head_sha": "([0-9a-f]+)", "tree_sha": "([0-9a-f]+)"`)

func (r *fakeReviewer) Review(ctx context.Context, req fleetReviewRequest) (fleetReviewerResult, error) {
	r.mu.Lock()
	n := len(r.calls)
	r.calls = append(r.calls, req)
	var reply func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error)
	if n < len(r.replies) {
		reply = r.replies[n]
	} else if len(r.replies) > 0 {
		reply = r.replies[len(r.replies)-1]
	}
	r.mu.Unlock()
	if reply == nil {
		return fleetReviewerResult{}, errors.New("no reply scripted")
	}
	m := fleetReviewBindingRE.FindStringSubmatch(req.Prompt)
	if m == nil {
		return fleetReviewerResult{}, errors.New("prompt carries no binding")
	}
	return reply(req, fleetReviewBinding{m[1], m[2], m[3], m[4]})
}

func (r *fakeReviewer) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// verdictReply answers with a verdict bound to the snapshot given.
func verdictReply(verdict string, cost float64, findings ...fleetReviewFinding) func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error) {
	return func(_ fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
		result := fleetCheckMet
		if verdict != fleetVerdictPass {
			result = fleetCheckNotMet
		}
		v := fleetReviewVerdict{TaskID: b.Task, BaseSHA: b.Base, HeadSHA: b.Head, TreeSHA: b.Tree, Verdict: verdict,
			Summary: "reviewed", Findings: findings,
			Checks: []fleetReviewCheck{{Item: fleetReviewGoalItem, Result: result, Evidence: "work.txt is written"}}}
		if v.Findings == nil {
			v.Findings = []fleetReviewFinding{}
		}
		raw, _ := json.Marshal(v)
		return fleetReviewerResult{Text: "Review done.\n```fleet-review\n" + string(raw) + "\n```\n", CostUSD: cost, Model: "fake"}, nil
	}
}

var blockingFinding = fleetReviewFinding{ID: "F1", Severity: fleetSeverityBlocker, File: "work.txt", Line: 1,
	Reason: "the file lacks a second line", RequiredFix: "append a second line", Evidence: "diff shows one line"}

type reviewEnv struct {
	t        *testing.T
	svc      *FleetService
	project  fleet.Project
	reviewer *fakeReviewer
	runs     string // file the agent appends to on every run
	args     string // file the agent writes its arguments to
}

// newReviewEnv starts a fleet whose agent appends a line to work.txt on
// every run, and whose verify command needs that file.
func newReviewEnv(t *testing.T, enabled bool, verify []string, cfg fleetReviewConfig) *reviewEnv {
	t.Helper()
	for _, kv := range [][2]string{{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.test"},
		{"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.test"}} {
		t.Setenv(kv[0], kv[1])
	}
	svc, _ := newFleetTestService(t, FleetConfig{Review: cfg})
	e := &reviewEnv{t: t, svc: svc, reviewer: &fakeReviewer{}}
	svc.Review.reviewer = e.reviewer
	svc.Review.settleFor = 200 * time.Millisecond
	dir := t.TempDir()
	e.runs, e.args = filepath.Join(dir, "runs"), filepath.Join(dir, "args")
	agent := filepath.Join(dir, "agent")
	script := fmt.Sprintf(`#!/bin/sh
printf 'run\n' >> work.txt
printf 'run\n' >> %q
printf '%%s\n' "$@" >> %q
printf '%%s\n' '{"type":"assistant","message":{"content":[{"type":"text","text":"Wrote work.txt."}]}}'
printf '%%s\n' '{"type":"result","subtype":"success","is_error":false,"num_turns":1,"session_id":"review-test"}'
`, e.runs, e.args)
	if err := os.WriteFile(agent, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	svc.Runner.Binary = agent
	p := fleet.Project{RepoPath: newFleetTestRepo(t), VerifyCommands: verify}
	if enabled {
		p.Bindings = map[string]string{FleetProjectBindingAIReview: fleetAIReviewOn}
	}
	var err error
	if e.project, err = svc.Commander.RegisterProject(context.Background(), fleet.Actor{ID: "42", Via: "test"}, p); err != nil {
		t.Fatalf("RegisterProject: %v", err)
	}
	if fleetReviewEnabled(e.project) != enabled {
		t.Fatalf("project bindings = %v", e.project.Bindings)
	}
	return e
}

func (e *reviewEnv) dispatch() string {
	e.t.Helper()
	task, err := e.svc.DispatchIssue(context.Background(), fleet.Actor{ID: "42", Via: "test"},
		fleet.DispatchRequest{ProjectID: e.project.ID, Goal: "write work.txt"})
	if err != nil {
		e.t.Fatalf("dispatch: %v", err)
	}
	e.svc.Scheduler.Kick()
	return task.ID
}

func (e *reviewEnv) agentRuns() int {
	raw, _ := os.ReadFile(e.runs)
	return strings.Count(string(raw), "run\n")
}

func (e *reviewEnv) task(id string) fleet.Task {
	e.t.Helper()
	task, err := e.svc.Store.GetTask(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return task
}

func (e *reviewEnv) view(id string) fleetReviewView {
	e.t.Helper()
	v, err := e.svc.ReviewView(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return v
}

// waitFor polls until cond holds, with the fleet's workers idle.
func (e *reviewEnv) waitFor(what string, cond func() bool) {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
	e.svc.Scheduler.Wait()
	e.svc.Review.Wait()
}

func (e *reviewEnv) waitStatus(id string, status fleet.Status, result string) {
	e.t.Helper()
	e.waitFor(fmt.Sprintf("task %s to be %s with review %s", id, status, result), func() bool {
		v := e.view(id)
		return e.task(id).Status == status && v.Result == result && !e.svc.Scheduler.Runner.Running(id) &&
			(len(v.Rounds) == 0 || v.Rounds[len(v.Rounds)-1].Outcome != "")
	})
}

func (e *reviewEnv) git(dir string, args ...string) string {
	e.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (e *reviewEnv) passed(id, base, head string) bool {
	e.t.Helper()
	ok, err := e.svc.FleetReviewPassed(context.Background(), id, base, head)
	if err != nil {
		e.t.Fatalf("FleetReviewPassed: %v", err)
	}
	return ok
}

// A project that has not opted in is untouched: no review, no reviewer
// session, the task waits as before, and the gate says no.
func TestFleetReviewOffByDefault(t *testing.T) {
	if (FleetConfig{}).Review.maxRounds() != defaultFleetReviewMaxRounds || (fleetReviewConfig{}).budgetUSD() != defaultFleetReviewBudgetUSD {
		t.Fatal("zero config must use the defaults")
	}
	e := newReviewEnv(t, false, []string{"test -f work.txt"}, fleetReviewConfig{})
	id := e.dispatch()
	e.waitStatus(id, fleet.StatusReviewReady, "none")
	time.Sleep(500 * time.Millisecond)
	e.svc.Review.Wait()
	if n := e.reviewer.count(); n != 0 {
		t.Fatalf("reviewer ran %d times for a project that did not opt in", n)
	}
	task := e.task(id)
	head := e.git(task.WorktreePath, "rev-parse", "HEAD")
	base := e.git(task.WorktreePath, "rev-parse", "HEAD^")
	if e.passed(id, base, head) {
		t.Fatal("gate passed a task that was never reviewed")
	}
	if v := e.view(id); v.Enabled || len(v.Rounds) != 0 {
		t.Fatalf("view = %+v", v)
	}
}

// A clean pass binds exactly the snapshot reviewed; any later change to the
// checkout, committed or not, voids it.
func TestFleetReviewPassBindsSnapshot(t *testing.T) {
	e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{})
	e.reviewer.replies = append(e.reviewer.replies, verdictReply(fleetVerdictPass, 0.4))
	id := e.dispatch()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)

	v := e.view(id)
	if len(v.Rounds) != 1 || v.CostUSD != 0.4 || v.Rounds[0].Dirty || v.Rounds[0].Outcome != "passed" {
		t.Fatalf("view = %+v", v)
	}
	req := e.reviewer.calls[0]
	task := e.task(id)
	if req.Dir != task.WorktreePath || !strings.Contains(req.Prompt, "write work.txt") ||
		!strings.Contains(req.Prompt, "PASSED: `test -f work.txt`") || !strings.Contains(req.Prompt, "+run") {
		t.Fatalf("review request lacks the goal, verify results or diff:\n%s", req.Prompt)
	}
	r := v.Rounds[0]
	head := e.git(task.WorktreePath, "rev-parse", "HEAD")
	if r.HeadSHA != head {
		t.Fatalf("round head %s, checkout head %s", r.HeadSHA, head)
	}
	if !e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate refused the reviewed snapshot")
	}
	if e.passed(id, r.BaseSHA, r.BaseSHA) || e.passed(id, r.HeadSHA, r.HeadSHA) || e.passed(id, "", r.HeadSHA) {
		t.Fatal("gate passed another base/head")
	}

	// An untracked file is part of the snapshot.
	extra := filepath.Join(task.WorktreePath, "extra.txt")
	if err := os.WriteFile(extra, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate passed a checkout with uncommitted changes")
	}
	os.Remove(extra)
	if !e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate refused the reviewed snapshot once restored")
	}
	// An edit to a tracked file, not committed.
	work := filepath.Join(task.WorktreePath, "work.txt")
	orig, _ := os.ReadFile(work)
	os.WriteFile(work, append(orig, "edited\n"...), 0o644)
	if e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate passed a modified checkout")
	}
	// Committed: the head moves on, so the review is stale.
	e.git(task.WorktreePath, "commit", "-qam", "later")
	newHead := e.git(task.WorktreePath, "rev-parse", "HEAD")
	if e.passed(id, r.BaseSHA, newHead) || e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate passed a commit that was not reviewed")
	}
	e.git(task.WorktreePath, "reset", "-q", "--hard", r.HeadSHA)
	if !e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate refused after reset to the reviewed commit")
	}

	// Expired.
	e.svc.Review.store.now = func() time.Time { return time.Now().Add(defaultFleetReviewMaxAge + time.Hour) }
	if e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate passed an expired review")
	}
	e.svc.Review.store.now = time.Now

	// Handed to the owner: no longer review_ready, so no pass.
	if _, err := e.svc.Store.Transition(context.Background(), id, fleet.StatusNeedsDecision, "owner"); err != nil {
		t.Fatal(err)
	}
	if e.passed(id, r.BaseSHA, r.HeadSHA) {
		t.Fatal("gate passed a task that is not review_ready")
	}
}

// Blocking findings go back to the same agent session, whose rework is
// verified and reviewed afresh.
func TestFleetReviewReworkThenPass(t *testing.T) {
	e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{})
	e.reviewer.replies = append(e.reviewer.replies,
		verdictReply(fleetVerdictChanges, 0.3, blockingFinding),
		verdictReply(fleetVerdictPass, 0.2))
	id := e.dispatch()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)

	v := e.view(id)
	if len(v.Rounds) != 2 || v.Rounds[0].Status != fleetReviewChanges || v.Rounds[0].ReworkAt == nil ||
		v.Rounds[0].Outcome != "rework_dispatched" || v.Rounds[1].Status != fleetReviewPassed {
		t.Fatalf("rounds = %+v", v.Rounds)
	}
	if v.CostUSD < 0.49 || v.CostUSD > 0.51 {
		t.Fatalf("review cost = %v, want 0.5", v.CostUSD)
	}
	if n := e.agentRuns(); n != 2 {
		t.Fatalf("agent ran %d times, want 2 (one rework)", n)
	}
	args, _ := os.ReadFile(e.args)
	if !strings.Contains(string(args), "append a second line") || !strings.Contains(string(args), "review-test") {
		t.Fatalf("rework did not resume the implementer with the findings: %s", args)
	}
	first, second := v.Rounds[0], v.Rounds[1]
	if first.HeadSHA == second.HeadSHA {
		t.Fatal("the second round reviewed the same commit")
	}
	if e.passed(id, first.BaseSHA, first.HeadSHA) {
		t.Fatal("gate passed the commit that was sent back")
	}
	if !e.passed(id, second.BaseSHA, second.HeadSHA) {
		t.Fatal("gate refused the reviewed rework")
	}
	// The timeline shows each round.
	events, err := e.svc.taskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == EventFleetReview {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d review events, want 2", n)
	}
}

// Anything but a clean verdict is handed to the owner, never passed.
func TestFleetReviewFailuresGoToOwner(t *testing.T) {
	cases := map[string]struct {
		reply   func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error)
		timeout time.Duration
		want    string
	}{
		"garbage": {reply: func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error) {
			return fleetReviewerResult{Text: "Looks good to me!", CostUSD: 0.1}, nil
		}, want: "no fleet-review block"},
		"error": {reply: func(fleetReviewRequest, fleetReviewBinding) (fleetReviewerResult, error) {
			return fleetReviewerResult{CostUSD: 0.1}, errors.New("rate limited")
		}, want: "rate limited"},
		"timeout": {reply: func(req fleetReviewRequest, _ fleetReviewBinding) (fleetReviewerResult, error) {
			time.Sleep(2 * time.Second)
			return fleetReviewerResult{}, context.DeadlineExceeded
		}, timeout: 100 * time.Millisecond, want: "timed out"},
		"stale binding": {reply: func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
			b.Head = b.Base
			return verdictReply(fleetVerdictPass, 0.1)(req, b)
		}, want: "another snapshot"},
		"writes to checkout": {reply: func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
			os.WriteFile(filepath.Join(req.Dir, "sneaky.txt"), []byte("x"), 0o644)
			return verdictReply(fleetVerdictPass, 0.1)(req, b)
		}, want: "checkout changed"},
		"needs human": {reply: verdictReply(fleetVerdictNeedHuman, 0.1), want: "asks for the owner"},
		"human finding": {reply: verdictReply(fleetVerdictChanges, 0.1, fleetReviewFinding{ID: "F1", Severity: fleetSeverityMajor,
			File: "work.txt", Reason: "needs a product decision", RequiredFix: "owner decides", Evidence: "issue is silent", RequiresHuman: true}),
			want: "asks for the owner"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{})
			e.svc.Review.timeout = c.timeout
			e.reviewer.replies = append(e.reviewer.replies, c.reply)
			id := e.dispatch()
			e.waitFor("hand to owner", func() bool { return e.task(id).Status == fleet.StatusNeedsDecision })
			task := e.task(id)
			v := e.view(id)
			if len(v.Rounds) != 1 || v.Rounds[0].Status == fleetReviewPassed || !strings.HasPrefix(task.StatusReason, fleetReviewReasonPrefix) {
				t.Fatalf("task %s (%q), rounds %+v", task.Status, task.StatusReason, v.Rounds)
			}
			if got := v.Rounds[0].Error + " " + task.StatusReason; !strings.Contains(got, c.want) {
				t.Fatalf("reason %q lacks %q", got, c.want)
			}
			if !strings.HasPrefix(v.Rounds[0].Outcome, "escalated: ") {
				t.Fatalf("outcome = %q", v.Rounds[0].Outcome)
			}
			if e.agentRuns() != 1 {
				t.Fatalf("agent ran %d times", e.agentRuns())
			}
			if e.passed(id, v.Rounds[0].BaseSHA, v.Rounds[0].HeadSHA) {
				t.Fatal("gate passed a failed review")
			}
		})
	}
}

// With no verify results there is nothing to review against: the owner
// decides, and no reviewer session is spent.
func TestFleetReviewNeedsVerifyEvidence(t *testing.T) {
	e := newReviewEnv(t, true, nil, fleetReviewConfig{})
	id := e.dispatch()
	e.waitFor("hand to owner", func() bool { return e.task(id).Status == fleet.StatusNeedsDecision })
	v := e.view(id)
	if e.reviewer.count() != 0 || len(v.Rounds) != 1 || v.Rounds[0].Status != fleetReviewNeedHuman ||
		!strings.Contains(v.Rounds[0].Error, "evidence") {
		t.Fatalf("reviewer calls %d, rounds %+v", e.reviewer.count(), v.Rounds)
	}
}

// Spent review budget stops the loop before any rework.
func TestFleetReviewBudgetExhausted(t *testing.T) {
	e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{BudgetUSD: 1})
	e.reviewer.replies = append(e.reviewer.replies, verdictReply(fleetVerdictChanges, 1.5, blockingFinding))
	id := e.dispatch()
	e.waitFor("hand to owner", func() bool { return e.task(id).Status == fleet.StatusNeedsDecision })
	task := e.task(id)
	if !strings.Contains(task.StatusReason, "budget") || e.agentRuns() != 1 || e.reviewer.count() != 1 {
		t.Fatalf("reason %q, agent runs %d, reviews %d", task.StatusReason, e.agentRuns(), e.reviewer.count())
	}
	if v := e.view(id); v.Rounds[0].ReworkAt != nil || v.CostUSD != 1.5 {
		t.Fatalf("rounds %+v", v.Rounds)
	}
	// The owner waves it through: their call stands, nothing is redone.
	if _, err := e.svc.Store.Transition(context.Background(), id, fleet.StatusReviewReady, "owner accepts"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	e.svc.Review.Wait()
	if err := e.svc.Review.Process(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if st := e.task(id).Status; st != fleet.StatusReviewReady || e.agentRuns() != 1 || e.reviewer.count() != 1 {
		t.Fatalf("after the owner's wave-through: status %s, agent runs %d, reviews %d", st, e.agentRuns(), e.reviewer.count())
	}
}

// Rounds are capped, and the same blocking problems twice are no progress.
func TestFleetReviewRoundsAndNoProgress(t *testing.T) {
	t.Run("rounds", func(t *testing.T) {
		e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{MaxRounds: 2})
		other := blockingFinding
		other.Reason = "a different problem"
		e.reviewer.replies = append(e.reviewer.replies,
			verdictReply(fleetVerdictChanges, 0.1, blockingFinding), verdictReply(fleetVerdictChanges, 0.1, other))
		id := e.dispatch()
		e.waitFor("hand to owner", func() bool { return e.task(id).Status == fleet.StatusNeedsDecision })
		if reason := e.task(id).StatusReason; !strings.Contains(reason, "2 of 2") || e.agentRuns() != 2 {
			t.Fatalf("reason %q, agent runs %d", reason, e.agentRuns())
		}
	})
	t.Run("no progress", func(t *testing.T) {
		e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{MaxRounds: 5})
		e.reviewer.replies = append(e.reviewer.replies, verdictReply(fleetVerdictChanges, 0.1, blockingFinding))
		id := e.dispatch()
		e.waitFor("hand to owner", func() bool { return e.task(id).Status == fleet.StatusNeedsDecision })
		if reason := e.task(id).StatusReason; !strings.Contains(reason, "no progress") || e.agentRuns() != 2 || e.reviewer.count() != 2 {
			t.Fatalf("reason %q, agent runs %d, reviews %d", reason, e.agentRuns(), e.reviewer.count())
		}
	})
}

// After a restart, a rework already sent is not sent again, and a round cut
// off while running is closed and handed to the owner, not rerun.
func TestFleetReviewRestartDoesNotRedispatch(t *testing.T) {
	ctx := context.Background()
	t.Run("claimed rework", func(t *testing.T) {
		e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{})
		var mu sync.Mutex
		reworks := 0
		// The rework is claimed, then the process "stops" before it runs.
		e.svc.Review.rework = func(context.Context, string, string) error {
			mu.Lock()
			reworks++
			mu.Unlock()
			return nil
		}
		e.reviewer.replies = append(e.reviewer.replies, verdictReply(fleetVerdictChanges, 0.1, blockingFinding))
		id := e.dispatch()
		e.waitFor("rework claim", func() bool {
			v := e.view(id)
			return len(v.Rounds) == 1 && v.Rounds[0].ReworkAt != nil
		})
		// What a restart does: look at every review_ready task again.
		if err := e.svc.Review.Process(ctx, id); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if reworks != 1 || e.reviewer.count() != 1 || e.task(id).Status != fleet.StatusNeedsDecision {
			t.Fatalf("reworks %d, reviews %d, status %s", reworks, e.reviewer.count(), e.task(id).Status)
		}
		if claimed, err := e.svc.Review.store.claimRework(ctx, e.view(id).Rounds[0].ID); err != nil || claimed {
			t.Fatalf("second claim = %v, %v", claimed, err)
		}
	})
	t.Run("interrupted round", func(t *testing.T) {
		e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{})
		e.reviewer.replies = append(e.reviewer.replies, verdictReply(fleetVerdictPass, 0.1))
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
		snap, err := e.svc.reviewSnapshot(ctx, e.task(id), 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Review.store.start(ctx, snap); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.Review.store.start(ctx, snap); err == nil {
			t.Fatal("a second running round was allowed")
		}
		e.svc.Review.recoverInterrupted(ctx)
		v := e.view(id)
		if len(v.Rounds) != 2 || v.Rounds[1].Status != fleetReviewError || !strings.Contains(v.Rounds[1].Error, "interrupted") ||
			e.task(id).Status != fleet.StatusNeedsDecision || e.reviewer.count() != 1 {
			t.Fatalf("rounds %+v, status %s, reviews %d", v.Rounds, e.task(id).Status, e.reviewer.count())
		}
	})
}

func TestParseFleetReviewVerdict(t *testing.T) {
	snap := fleetReviewSnapshot{TaskID: "t1", BaseSHA: "aa", HeadSHA: "bb", TreeSHA: "cc",
		Criteria: []acceptCriterion{{ID: "item-1"}, {ID: "item-2"}}}
	ok := func(mut func(*fleetReviewVerdict)) string {
		v := fleetReviewVerdict{TaskID: "t1", BaseSHA: "aa", HeadSHA: "bb", TreeSHA: "cc", Verdict: fleetVerdictPass,
			Findings: []fleetReviewFinding{{ID: "F1", Severity: fleetSeverityNit, Reason: "r", RequiredFix: "f", Evidence: "e"}},
			Checks:   []fleetReviewCheck{{Item: "item-1", Result: fleetCheckMet, Evidence: "e"}, {Item: "item-2", Result: fleetCheckMet, Evidence: "e"}}}
		if mut != nil {
			mut(&v)
		}
		raw, _ := json.Marshal(v)
		return "text\n```fleet-review\n" + string(raw) + "\n```"
	}
	cases := []struct {
		name, text, status string
		err                bool
	}{
		{"pass", ok(nil), fleetReviewPassed, false},
		{"bare json", strings.TrimSuffix(strings.TrimPrefix(ok(nil), "text\n```fleet-review\n"), "\n```"), fleetReviewPassed, false},
		{"no block", "fine", fleetReviewError, true},
		{"unknown field", strings.Replace(ok(nil), `"verdict"`, `"approve":true,"verdict"`, 1), fleetReviewError, true},
		{"two objects", strings.Replace(ok(nil), "\n```", "{}\n```", 2), fleetReviewError, true},
		{"other task", ok(func(v *fleetReviewVerdict) { v.TaskID = "t2" }), fleetReviewError, true},
		{"other tree", ok(func(v *fleetReviewVerdict) { v.TreeSHA = "dd" }), fleetReviewError, true},
		{"missing check", ok(func(v *fleetReviewVerdict) { v.Checks = v.Checks[:1] }), fleetReviewError, true},
		{"check without evidence", ok(func(v *fleetReviewVerdict) { v.Checks[0].Evidence = "" }), fleetReviewError, true},
		{"pass with unclear", ok(func(v *fleetReviewVerdict) { v.Checks[1].Result = fleetCheckUnclear }), fleetReviewError, true},
		{"pass with blocker", ok(func(v *fleetReviewVerdict) {
			v.Findings[0].Severity, v.Findings[0].File = fleetSeverityBlocker, "a.go"
		}), fleetReviewError, true},
		{"blocker without file", ok(func(v *fleetReviewVerdict) {
			v.Verdict, v.Findings[0].Severity = fleetVerdictChanges, fleetSeverityBlocker
		}), fleetReviewError, true},
		{"finding without evidence", ok(func(v *fleetReviewVerdict) { v.Findings[0].Evidence = " " }), fleetReviewError, true},
		{"bad severity", ok(func(v *fleetReviewVerdict) { v.Findings[0].Severity = "critical" }), fleetReviewError, true},
		{"changes without blocker", ok(func(v *fleetReviewVerdict) { v.Verdict = fleetVerdictChanges }), fleetReviewError, true},
		{"changes", ok(func(v *fleetReviewVerdict) {
			v.Verdict, v.Findings[0].Severity, v.Findings[0].File = fleetVerdictChanges, fleetSeverityMajor, "a.go"
		}), fleetReviewChanges, false},
		{"needs human", ok(func(v *fleetReviewVerdict) { v.Verdict = fleetVerdictNeedHuman }), fleetReviewNeedHuman, false},
		{"bad verdict", ok(func(v *fleetReviewVerdict) { v.Verdict = "approved" }), fleetReviewError, true},
	}
	for _, c := range cases {
		_, status, err := parseFleetReviewVerdict(c.text, snap)
		if status != c.status || (err != nil) != c.err {
			t.Errorf("%s: status %q err %v, want %q err=%v", c.name, status, err, c.status, c.err)
		}
	}
}

// The delivery side asks through an optional interface; anything that does
// not provide it is a refusal.
func TestFleetReviewGateAllows(t *testing.T) {
	ctx := context.Background()
	if ok, err := FleetReviewGateAllows(ctx, struct{}{}, "t", "a", "b"); ok || !errors.Is(err, errFleetReviewGateMissing) {
		t.Fatalf("no gate: %v %v", ok, err)
	}
	if ok, err := FleetReviewGateAllows(ctx, nil, "t", "a", "b"); ok || err == nil {
		t.Fatalf("nil: %v %v", ok, err)
	}
	var none *FleetService
	if ok, err := FleetReviewGateAllows(ctx, none, "t", "a", "b"); ok || err == nil {
		t.Fatalf("nil service: %v %v", ok, err)
	}
	if ok, err := (&FleetService{}).FleetReviewPassed(ctx, "t", "a", "b"); ok || err == nil {
		t.Fatalf("service without review: %v %v", ok, err)
	}
}

// The reviewer session is fresh, reads only, and cannot reach secrets.
func TestFleetReviewClaudeSession(t *testing.T) {
	args := strings.Join(fleetReviewArgs("opus", []string{"/shared/format"}), " ")
	for _, want := range []string{"-p", "--restricted", "--safe-mode", "--tools Read,Grep,Glob", "--permission-mode dontAsk", "--add-dir /shared/format", "--allowedTools Read,Grep,Glob", "Bash", "Edit", "Write", "WebFetch", "Read(**/.env)", "--strict-mcp-config", "--model opus"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q: %s", want, args)
		}
	}
	if strings.Contains(args, "--resume") || strings.Contains(args, "--continue") || strings.Contains(args, "dangerously") {
		t.Errorf("reviewer must start a fresh, permissioned session: %s", args)
	}
	t.Setenv("GH_TOKEN", "x")
	t.Setenv("TELEGRAM_BOT_TOKEN", "x")
	t.Setenv("ANTHROPIC_API_KEY", "keep")
	env := strings.Join(fleetReviewEnv(), "\n")
	if strings.Contains(env, "GH_TOKEN=") || strings.Contains(env, "TELEGRAM_BOT_TOKEN=") || !strings.Contains(env, "ANTHROPIC_API_KEY=keep") {
		t.Errorf("env not scrubbed: %s", env)
	}
	for p, secret := range map[string]bool{".env": true, "a/.env.local": true, "k/server.key": true, "config.json": true, "main.go": false} {
		if fleetReviewSecretPath(p) != secret {
			t.Errorf("secret(%q) != %v", p, secret)
		}
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	os.WriteFile(bin, []byte(`#!/bin/sh
cat > /dev/null
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done","total_cost_usd":0.25,"usage":{"input_tokens":10,"output_tokens":5}}'
`), 0o700)
	r := &claudeFleetReviewer{binary: func() string { return bin }, model: "m"}
	res, err := r.Review(context.Background(), fleetReviewRequest{Dir: dir, Prompt: "p"})
	if err != nil || res.Text != "done" || res.CostUSD != 0.25 || res.InputTokens != 10 || res.Model != "m" {
		t.Fatalf("Review = %+v, %v", res, err)
	}
	os.WriteFile(bin, []byte("#!/bin/sh\necho '{\"type\":\"result\",\"is_error\":true,\"subtype\":\"error_max_turns\",\"total_cost_usd\":0.1}'\n"), 0o700)
	if res, err := r.Review(context.Background(), fleetReviewRequest{Dir: dir, Prompt: "p"}); err == nil || res.CostUSD != 0.1 {
		t.Fatalf("error session = %+v, %v", res, err)
	}
	os.WriteFile(bin, []byte("#!/bin/sh\necho not json\n"), 0o700)
	if _, err := r.Review(context.Background(), fleetReviewRequest{Dir: dir, Prompt: "p"}); err == nil {
		t.Fatal("garbage output accepted")
	}
}

// The dashboard shows the rounds and turns the review on per project.
func TestFleetReviewWebRoutes(t *testing.T) {
	e := newWebFleetEnv(t)
	code, out := e.call(http.MethodPut, "/api/fleet/projects/"+e.project.ID+"/review", `{"enabled":true}`, true)
	if code != http.StatusOK || out["enabled"] != true {
		t.Fatalf("enable: %d %v", code, out)
	}
	p, _ := e.svc.Store.GetProject(context.Background(), e.project.ID)
	if !fleetReviewEnabled(p) {
		t.Fatal("binding not set")
	}
	if code, _ := e.call(http.MethodPut, "/api/fleet/projects/"+e.project.ID+"/review", `{"enabled":"yes"}`, true); code != http.StatusBadRequest {
		t.Fatalf("bad body: %d", code)
	}
	if code, _ := e.call(http.MethodPut, "/api/fleet/projects/"+e.project.ID+"/review", `{"enabled":false}`, false); code == http.StatusOK {
		t.Fatal("command accepted without the token")
	}
	task, err := e.svc.Store.CreateTask(context.Background(), fleet.NewTask{ProjectID: e.project.ID, Goal: "g"})
	if err != nil {
		t.Fatal(err)
	}
	view := e.get("/api/fleet/tasks/" + task.ID + "/reviews")
	if view["enabled"] != true || view["result"] != "none" || view["max_rounds"] != float64(defaultFleetReviewMaxRounds) {
		t.Fatalf("view = %v", view)
	}
	code, out = e.call(http.MethodPut, "/api/fleet/projects/"+e.project.ID+"/review", `{"enabled":false}`, true)
	if code != http.StatusOK || out["enabled"] != false {
		t.Fatalf("disable: %d %v", code, out)
	}
	_ = httptest.NewRecorder
}
