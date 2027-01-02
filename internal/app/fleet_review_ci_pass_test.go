package app

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

func ciRun(name, conclusion string) fleetCIRun {
	r := fleetCIRun{Name: name, Status: "completed", Conclusion: conclusion, URL: "https://github.com/o/r/actions/runs/" + name}
	if conclusion == "" {
		r.Status = "in_progress"
	}
	return r
}

// newPassEnv is an environment whose reviewer always passes, without a word
// about CI, a task that has a pull request with the given checks.
func newPassEnv(t *testing.T, cfg fleetReviewConfig, runs ...fleetCIRun) *ciEnv {
	t.Helper()
	var e *ciEnv
	e = newCIEnv(t, true, cfg, func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
		branch, err := exec.Command("git", "-C", req.Dir, "branch", "--show-current").Output()
		if err != nil {
			return fleetReviewerResult{}, err
		}
		pr := &autoPR{Number: 7, URL: "https://github.com/o/r/pull/7", State: "OPEN", HeadBranch: strings.TrimSpace(string(branch))}
		e.host.set(func() { e.host.pr = pr })
		if err := e.svc.Store.SetPullRequest(context.Background(), b.Task, pr.URL, pr.Number); err != nil {
			return fleetReviewerResult{}, err
		}
		return verdictReply(fleetVerdictPass, 0.1)(req, b)
	})
	e.host.follow, e.host.runs = true, append([]fleetCIRun{}, runs...)
	return e
}

func (e *ciEnv) setRuns(runs ...fleetCIRun) {
	e.host.set(func() { e.host.runs = append([]fleetCIRun{}, runs...) })
}

func (e *ciEnv) gate(id string) bool {
	e.t.Helper()
	r := e.view(id).Rounds
	last := r[len(r)-1]
	return e.passed(id, last.BaseSHA, last.HeadSHA)
}

func (e *ciEnv) reviewEvents(id string) int {
	e.t.Helper()
	events, err := e.svc.taskEvents(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == EventFleetReview {
			n++
		}
	}
	return n
}

// A pass waits for the checks that exist, whatever the reviewer said, through
// a restart, and then counts without a second review.
func TestFleetReviewPassWaitsForChecks(t *testing.T) {
	e := newPassEnv(t, fleetReviewConfig{MaxRounds: 1}, ciRun("lint", "success"), ciRun("webgl", ""))
	id := e.dispatch()
	e.waitingRound(id)

	v := e.view(id)
	ci := v.Rounds[0].CI
	if e.task(id).Status != fleet.StatusReviewReady || !ci.AfterPass || len(ci.Checks) != 2 || ci.Checks[1].Name != "webgl" ||
		ci.Checks[1].State != fleetCICheckPending || ci.Checks[1].URL == "" || v.Rounds[0].Verdict != fleetVerdictPass {
		t.Fatalf("task %s, round %+v, ci %+v", e.task(id).Status, v.Rounds[0], ci)
	}
	if e.gate(id) {
		t.Fatal("gate passed while a check was running")
	}
	// A restart carries on with the wait. A late result of another commit is
	// not this one's.
	e.svc.Review.recoverInterrupted(context.Background())
	e.svc.Review.scan(context.Background())
	e.svc.Review.Wait()
	old := ciRun("webgl", "failure")
	old.HeadSHA = strings.Repeat("0", 40)
	e.setRuns(ciRun("lint", "success"), ciRun("webgl", ""), old)
	e.poll()
	if got := e.view(id); got.Result != fleetReviewAwaitingCI || e.reviewer.count() != 1 || e.agentRuns() != 1 ||
		!got.Rounds[0].CI.Deadline.Equal(ci.Deadline) {
		t.Fatalf("after restart: %+v, reviews %d", got, e.reviewer.count())
	}

	// All listed checks are over, but the workflow still has jobs to start.
	e.setRuns(ciRun("lint", "success"), ciRun("webgl", "success"))
	e.host.set(func() { e.host.workflows = []fleetCIRun{ciRun("CI", "")} })
	e.poll()
	if got := e.view(id); got.Result != fleetReviewAwaitingCI || got.Rounds[0].CI.Checks[2].Name != "CI (workflow)" {
		t.Fatalf("unfinished workflow: %+v", got.Rounds[0].CI)
	}

	e.host.set(func() { e.host.workflows = []fleetCIRun{ciRun("CI", "success")} })
	e.poll()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	events := e.reviewEvents(id)
	// Later events change nothing, a failing rerun included: that is the merge
	// check's business.
	e.setRuns(ciRun("webgl", "failure"))
	e.poll()
	e.svc.Review.Trigger(context.Background(), id)
	e.svc.Review.Wait()
	v = e.view(id)
	if e.reviewer.count() != 1 || e.agentRuns() != 1 || len(v.Rounds) != 1 || v.RoundsUsed != 1 || events != 2 || e.reviewEvents(id) != events ||
		v.Rounds[0].Outcome != "passed" || v.Rounds[0].CI.State != fleetCIPassed || e.host.pushes+e.host.opens != 0 || !e.gate(id) {
		t.Fatalf("reviews %d, events %d, view %+v", e.reviewer.count(), events, v)
	}
}

func TestFleetReviewPassThenCheckFails(t *testing.T) {
	t.Run("goes back once and passes", func(t *testing.T) {
		e := newPassEnv(t, fleetReviewConfig{}, ciRun("webgl", ""))
		id := e.dispatch()
		e.waitingRound(id)
		failed := ciRun("webgl", "failure")
		failed.JobID = 1
		e.setRuns(failed, ciRun("lint", ""))
		e.host.set(func() { e.host.conclusion, e.host.log = "failure", "boom: shader error" })
		e.reviewer.mu.Lock()
		e.reviewer.replies[1] = func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
			e.setRuns(ciRun("webgl", "success"))
			return verdictReply(fleetVerdictPass, 0.1)(req, b)
		}
		e.reviewer.mu.Unlock()
		e.poll()
		e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
		e.poll()
		v := e.view(id)
		first := v.Rounds[0]
		if e.agentRuns() != 2 || e.reviewer.count() != 2 || len(v.Rounds) != 2 || v.RoundsUsed != 2 ||
			first.Status != fleetReviewChanges || first.ReworkAt == nil || first.CI.State != fleetCIFailed {
			t.Fatalf("runs %d, reviews %d, view %+v", e.agentRuns(), e.reviewer.count(), v)
		}
		if f := first.Findings[len(first.Findings)-1]; !strings.Contains(f.Evidence, "boom") || !strings.Contains(f.Reason, "go test") {
			t.Fatalf("finding = %+v", f)
		}
		if e.passed(id, first.BaseSHA, first.HeadSHA) || !e.gate(id) {
			t.Fatal("the gate must hold for the fixed commit only")
		}
	})
	t.Run("the same failure twice is no progress", func(t *testing.T) {
		e := newPassEnv(t, fleetReviewConfig{MaxRounds: 5}, ciRun("webgl", "failure"))
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusNeedsDecision, fleetReviewChanges)
		if e.agentRuns() != 2 || !strings.Contains(e.task(id).StatusReason, "no progress") {
			t.Fatalf("runs %d, reason %s", e.agentRuns(), e.task(id).StatusReason)
		}
	})
	t.Run("the round limit holds", func(t *testing.T) {
		e := newPassEnv(t, fleetReviewConfig{MaxRounds: 1}, ciRun("webgl", "failure"))
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusNeedsDecision, fleetReviewChanges)
		if e.agentRuns() != 1 {
			t.Fatalf("runs = %d", e.agentRuns())
		}
	})
}

// Without a pull request a pass is a pass: nothing is pushed or opened.
func TestFleetReviewPassWithoutPullRequest(t *testing.T) {
	for name, remote := range map[string]bool{"local-only": false, "direct-pr": true} {
		t.Run(name, func(t *testing.T) {
			e := newCIEnv(t, remote, fleetReviewConfig{}, verdictReply(fleetVerdictPass, 0.1))
			id := e.dispatch()
			e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
			if e.host.pushes != 0 || e.host.opens != 0 || e.reviewer.count() != 1 || !e.gate(id) {
				t.Fatalf("pushes %d, opens %d, view %+v", e.host.pushes, e.host.opens, e.view(id))
			}
		})
	}
}

func TestFleetReviewPassWithoutChecks(t *testing.T) {
	e := newPassEnv(t, fleetReviewConfig{})
	e.host.updated = time.Now()
	id := e.dispatch()
	e.waitingRound(id)
	if e.gate(id) {
		t.Fatal("gate passed before the checks could register")
	}
	e.offset.Store(int64(defaultFleetMergeChecksGrace + time.Second))
	e.poll()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	if !e.gate(id) || e.reviewer.count() != 1 {
		t.Fatalf("view %+v", e.view(id))
	}
}

func TestFleetReviewPassSkippedChecks(t *testing.T) {
	t.Run("nobody named them", func(t *testing.T) {
		e := newPassEnv(t, fleetReviewConfig{}, ciRun("deploy", "skipped"), ciRun("notes", "neutral"))
		id := e.dispatch()
		e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
		if c := e.view(id).Rounds[0].CI.Checks; len(c) != 2 || c[0].State != fleetCICheckSkipped || c[1].State != fleetCICheckSkipped {
			t.Fatalf("checks %+v", c)
		}
	})
	t.Run("cancelled is not skipped", func(t *testing.T) {
		e := newPassEnv(t, fleetReviewConfig{}, ciRun("unit", "cancelled"))
		id := e.dispatch()
		e.waitingRound(id)
		if c := e.view(id).Rounds[0].CI.Checks[0]; c.State != fleetCICheckNotPassed {
			t.Fatalf("check %+v", c)
		}
	})
	t.Run("the project requires one", func(t *testing.T) {
		e := newPassEnv(t, fleetReviewConfig{}, ciRun("deploy", "skipped"))
		if _, err := e.svc.Commander.UpdateProject(context.Background(), fleet.Actor{ID: "42", Via: "test"}, e.project.ID, "test", func(p *fleet.Project) error {
			p.Bindings[FleetProjectBindingAutoDeliveryChecks] = "deploy"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		id := e.dispatch()
		e.waitingRound(id)
		if c := e.view(id).Rounds[0].CI.Checks; len(c) != 1 || c[0].State != fleetCICheckNotPassed {
			t.Fatalf("checks %+v", c)
		}
	})
}

func TestFleetReviewPassHandsOver(t *testing.T) {
	t.Run("timeout, then resumed by the owner", func(t *testing.T) {
		e := newPassEnv(t, fleetReviewConfig{CITimeoutMinutes: 5}, ciRun("webgl", ""))
		id := e.dispatch()
		e.waitingRound(id)
		e.offset.Store(int64(6 * time.Minute))
		e.poll()
		reason := e.task(id).StatusReason
		if e.task(id).Status != fleet.StatusNeedsDecision || !strings.Contains(reason, `"webgl"`) ||
			!strings.Contains(reason, "actions/runs/webgl") || !strings.Contains(reason, "Options:") {
			t.Fatalf("status %s: %s", e.task(id).Status, reason)
		}
		e.poll()
		if e.task(id).StatusReason != reason {
			t.Fatalf("notified again: %s", e.task(id).StatusReason)
		}
		e.setRuns(ciRun("webgl", "success"))
		if _, err := e.svc.Store.Transition(context.Background(), id, fleet.StatusReviewReady, "back"); err != nil {
			t.Fatal(err)
		}
		e.svc.Review.Trigger(context.Background(), id)
		e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
		if e.reviewer.count() != 1 {
			t.Fatalf("reviews %d", e.reviewer.count())
		}
	})
	for name, c := range map[string]struct {
		change func(h *fakeCIHost)
		want   string
	}{
		"unreadable":      {func(h *fakeCIHost) { h.err = context.DeadlineExceeded }, "read the checks"},
		"action required": {func(h *fakeCIHost) { h.runs = []fleetCIRun{ciRun("webgl", "action_required")} }, "needs an action on GitHub"},
		"workflow held": {func(h *fakeCIHost) {
			h.runs, h.workflows = []fleetCIRun{}, []fleetCIRun{ciRun("CI", "action_required")}
		}, "actions/runs/CI"},
		"closed": {func(h *fakeCIHost) { h.pr.State = "CLOSED" }, "was closed"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPassEnv(t, fleetReviewConfig{CITimeoutMinutes: 5}, ciRun("webgl", ""))
			id := e.dispatch()
			e.waitingRound(id)
			e.host.set(func() { c.change(e.host) })
			if name == "unreadable" {
				e.poll() // a passing trouble is waited out first
				if e.task(id).Status != fleet.StatusReviewReady {
					t.Fatalf("handed over at the first error: %s", e.task(id).StatusReason)
				}
				e.offset.Store(int64(6 * time.Minute))
			}
			e.poll()
			reason := e.task(id).StatusReason
			if e.task(id).Status != fleet.StatusNeedsDecision || !strings.Contains(reason, c.want) ||
				!strings.Contains(reason, "https://github.com/o/r/") || !strings.Contains(reason, "Options:") || e.agentRuns() != 1 {
				t.Fatalf("status %s: %s", e.task(id).Status, reason)
			}
		})
	}
}

// A new commit voids the wait and is reviewed itself.
func TestFleetReviewPassNewCommitSupersedes(t *testing.T) {
	e := newPassEnv(t, fleetReviewConfig{}, ciRun("webgl", ""))
	id := e.dispatch()
	e.waitingRound(id)
	old := e.view(id).Rounds[0]
	e.git(e.task(id).WorktreePath, "commit", "--allow-empty", "-m", "more")
	e.setRuns(ciRun("webgl", "success"))
	e.poll()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	v := e.view(id)
	if len(v.Rounds) != 2 || v.Rounds[0].Outcome != fleetCIOutcomeSuperseded || v.Rounds[0].Status != fleetReviewAwaitingCI ||
		e.reviewer.count() != 2 || e.passed(id, old.BaseSHA, old.HeadSHA) || !e.gate(id) {
		t.Fatalf("view %+v", v)
	}
}
