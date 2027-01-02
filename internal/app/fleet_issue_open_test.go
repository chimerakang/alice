package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

func (e *issueSyncEnv) autoClose(on bool) {
	e.t.Helper()
	if _, err := e.svc.Commander.UpdateProject(context.Background(), fleetActor(42), e.project.ID, "test", func(p *fleet.Project) error {
		setFleetIssueAutoClose(p, on)
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
}

// merged is a done task whose pull request is merged, synced once without
// anyone having allowed its issue to be closed.
func (e *issueSyncEnv) merged(ticked ...string) fleet.Task {
	e.t.Helper()
	e.tick(ticked...)
	task := e.task(213, fleet.TrustNoMistakes, &yes, append(toReview, fleet.StatusDone)...)
	e.setPR(task, 9, "MERGED")
	if res := e.run(task, IssueSyncOptions{}); res.Closed || !res.Settled {
		e.t.Fatalf("merging is not a go-ahead to close: %+v", res)
	}
	got, _ := e.svc.Store.GetTask(context.Background(), task.ID)
	return got
}

func (e *issueSyncEnv) wantOpen(task fleet.Task, code, detail string) {
	e.t.Helper()
	open, ok := e.sync.IssueOpen(context.Background(), task)
	if code == "" {
		if ok {
			e.t.Fatalf("issue shown as open: %+v", open)
		}
		return
	}
	if !ok || open.Code != code || open.Detail != detail {
		e.t.Fatalf("issue open = %+v, %v; want %s %q", open, ok, code, detail)
	}
}

func TestIssueAutoCloseTurnedOnClosesEarlierMerges(t *testing.T) {
	for _, age := range []time.Duration{0, 60 * 24 * time.Hour} {
		t.Run(age.String(), func(t *testing.T) {
			e := newIssueSyncEnv(t)
			ctx := context.Background()
			task := e.merged("first", "second")
			e.finishedAgo(task, age)
			e.wantOpen(task, issueKeptNotAuthorized, "")
			e.sync.Reconcile(ctx)
			if len(e.host.closed) != 0 {
				t.Fatal("closed while the setting is off")
			}

			e.autoClose(true)
			e.sync.Reconcile(ctx)
			if len(e.host.closed) != 1 {
				t.Fatalf("closed = %v, want one close", e.host.closed)
			}
			e.wantOpen(task, "", "")

			// Turning it off leaves the issue closed, and one reopened by hand
			// is not closed again.
			e.autoClose(false)
			e.sync.Reconcile(ctx)
			if e.host.issues[213].State != "CLOSED" {
				t.Fatal("turning the setting off reopened the issue")
			}
			e.host.issues[213].State = "OPEN"
			e.autoClose(true)
			e.sync.Reconcile(ctx)
			if len(e.host.closed) != 1 {
				t.Fatal("an issue reopened by its owner was closed again")
			}
		})
	}
}

func TestIssueAutoCloseTurnedOnKeepsTheOtherRules(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	task := e.merged("first")
	// The owner sees what is really missing, not only the go-ahead.
	e.wantOpen(task, "items_open", "1")
	e.finishedAgo(task, 60*24*time.Hour)
	e.autoClose(true)
	e.sync.Reconcile(ctx)
	if len(e.host.closed) != 0 {
		t.Fatal("closed with an item open")
	}
	// It had its one check; an old task is not polled for good.
	before := e.host.writes
	e.tick("second")
	e.sync.Reconcile(ctx)
	if e.host.writes != before || len(e.host.closed) != 0 {
		t.Fatal("an old task is still being synced")
	}
}

func TestIssueAutoCloseRetriesAnOldTaskAfterAFailure(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	task := e.merged("first", "second")
	e.finishedAgo(task, 60*24*time.Hour)
	e.autoClose(true)
	for _, breakIt := range []func(error){
		func(err error) { e.host.failClose = err },
		func(err error) { e.host.failPR = err },
	} {
		breakIt(errors.New("gh: 500"))
		e.sync.issueChecked = nil
		e.sync.Reconcile(ctx)
		breakIt(nil)
		e.sync.Reconcile(ctx) // too soon
		if len(e.host.closed) != 0 {
			t.Fatal("retried at once")
		}
	}
	e.sync.issueChecked = nil
	e.sync.Reconcile(ctx)
	if len(e.host.closed) != 1 {
		t.Fatalf("closed = %v, want one close", e.host.closed)
	}
}

// Results written before #317 do not say whether the issue was left open.
func TestIssueAutoCloseCoversOlderResults(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	task := e.merged("first", "second")
	if _, err := e.svc.Store.AppendEvent(ctx, task.ID, fleetEventIssueSyncResult, map[string]any{"stage": "merged", "hash": "x", "settled": true, "status": "done"}); err != nil {
		t.Fatal(err)
	}
	e.wantOpen(task, "", "")
	e.finishedAgo(task, 60*24*time.Hour)
	e.autoClose(true)
	e.sync.Reconcile(ctx)
	if len(e.host.closed) != 1 {
		t.Fatalf("closed = %v, want one close", e.host.closed)
	}
}

func TestIssueOpenFollowsWhatHappensElsewhere(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	first := e.merged("first", "second")
	second := e.task(213, fleet.TrustNoMistakes, &yes, append(toReview, fleet.StatusDone)...)
	e.setPR(second, 10, "MERGED")
	e.run(second, IssueSyncOptions{})
	e.wantOpen(first, issueKeptNotAuthorized, "")
	// Closed through one task: the other one hears of it.
	if res := e.run(second, IssueSyncOptions{AuthorizeClose: true}); !res.Closed {
		t.Fatalf("not closed: %+v", res)
	}
	e.sync.Reconcile(ctx)
	e.wantOpen(first, "", "")

	// Closed by hand: noticed at the next slow check.
	e = newIssueSyncEnv(t)
	task := e.merged("first", "second")
	e.host.issues[213].State = "CLOSED"
	e.sync.Reconcile(ctx)
	e.wantOpen(task, issueKeptNotAuthorized, "")
	e.sync.issueChecked[task.ID] = time.Now().Add(-time.Hour)
	e.sync.Reconcile(ctx)
	e.wantOpen(task, "", "")
}

func TestIssueOpenForLocalOnlyWork(t *testing.T) {
	e := newIssueSyncEnv(t)
	e.tick("first", "second")
	task := e.localTask()
	e.run(task, IssueSyncOptions{AuthorizeClose: true})
	e.wantOpen(task, "local_only", "")
	if open, _ := e.sync.IssueOpen(context.Background(), task); open.Landed || len(e.host.closed) != 0 {
		t.Fatalf("unpushed work counts as merged: %+v, closed %v", open, e.host.closed)
	}
}

func TestFleetProjectIssueAutoClose(t *testing.T) {
	e := newWebFleetEnv(t)
	path := "/api/fleet/projects/" + e.project.ID
	if out := e.get(path); out["issue_auto_close"] != false {
		t.Fatalf("issue_auto_close = %v, want false by default", out["issue_auto_close"])
	}
	audit := func() string {
		t.Helper()
		entry := list(t, e.get("/api/fleet/audit?project="+e.project.ID), "entries")[0]
		return fmt.Sprintf("%v %v", entry["command"], entry["detail"])
	}
	for _, step := range []struct {
		field string
		want  bool
		note  string
	}{
		{`,"issue_auto_close":true`, true, "issue_auto_close set to true"},
		{`,"issue_auto_close":true`, true, ""},
		{``, false, "issue_auto_close set to false"},
	} {
		code, out := e.call(http.MethodPut, path, `{"trust_mode":"local-only","max_concurrent":1`+step.field+`}`, true)
		if code != http.StatusOK || out["issue_auto_close"] != step.want || e.get(path)["issue_auto_close"] != step.want {
			t.Fatalf("PUT %q = %d %v", step.field, code, out)
		}
		if got := audit(); !strings.HasPrefix(got, "update_project") || !strings.Contains(got, step.note) || (step.note == "" && strings.Contains(got, "issue_auto_close")) {
			t.Errorf("audit after %q = %q", step.field, got)
		}
		if p := mustProject(t, e.svc, e.project.ID); fleetIssueAutoClose(p) != step.want {
			t.Errorf("binding = %v", p.Bindings)
		}
	}
	if code, _ := e.call(http.MethodPut, path, `{"trust_mode":"local-only","max_concurrent":1,"issue_auto_close":"maybe"}`, true); code != http.StatusBadRequest {
		t.Errorf("a value that is not a boolean: %d", code)
	}
	if code, _ := e.call(http.MethodPut, path, `{"trust_mode":"local-only","max_concurrent":1,"issue_auto_close":true}`, false); code != http.StatusUnauthorized {
		t.Errorf("without the token: %d", code)
	}
}

// The case #317 was opened for: the work is merged into a branch that is not
// the default one, and the next issue waits only for the first to be closed.
func TestFleetWaitingTaskNamesTheIssueToClose(t *testing.T) {
	ctx := context.Background()
	e := newDependencyEnv(t)
	e.issue(10, "open", "")
	first := e.ship(10)["id"].(string)
	e.issue(12, "open", "Depends on #10")
	id := e.ship(12)["id"].(string)
	wantWait(t, e.get("/api/fleet/tasks/"+id), dependencyOpen, "10:open")

	e.walk(first, "work", fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady)
	checks := []fleet.Verification{{Name: "t", Command: "go test", Passed: true}}
	attempt, err := e.svc.Store.RecordVerification(ctx, first, checks)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Store.AppendEvent(ctx, first, fleet.EventVerification, map[string]any{"attempt": attempt, "passed": true, "checks": checks}); err != nil {
		t.Fatal(err)
	}
	e.walk(first, "approved", fleet.StatusDone)
	if err := e.svc.Store.SetPullRequest(ctx, first, "https://github.com/acme/app/pull/5", 5); err != nil {
		t.Fatal(err)
	}
	// Merged on the forge by hand; the repository here is only local.
	e.host.prs[5] = FleetPullRequest{State: "MERGED", BaseBranch: "main"}
	e.svc.IssueSync.Acceptance = nil

	blocker := func() map[string]any {
		t.Helper()
		e.svc.recheckAllWaiting(ctx)
		return list(t, e.get("/api/fleet/tasks/" + id)["dependency_wait"].(map[string]any), "blockers")[0]
	}
	if _, err := e.svc.IssueSync.Sync(ctx, first, IssueSyncOptions{}); err != nil {
		t.Fatal(err)
	}
	got := blocker()
	open, _ := got["issue_open"].(map[string]any)
	if got["state"] != dependencyClosePending || got["task_id"] != first || open["reason"] != "items_open" || open["detail"] != "1" {
		t.Fatalf("blocker = %v", got)
	}

	// An item is open: asking to close says so, and nothing is closed.
	closeIt := func() map[string]any {
		t.Helper()
		code, out := e.call(http.MethodPost, "/api/fleet/tasks/"+first+"/sync-issue?close=true", "{}", true)
		if code != http.StatusOK {
			t.Fatalf("close = %d %v", code, out)
		}
		return out
	}
	if open, _ := closeIt()["issue_open"].(map[string]any); open["reason"] != "items_open" || len(e.host.closed) != 0 {
		t.Fatalf("issue open = %v, closed %v", open, e.host.closed)
	}
	e.svc.recheckAllWaiting(ctx)
	if e.status(id) != fleet.StatusHeld {
		t.Fatal("started although the issue is open")
	}

	e.host.issues[10].Checklist[0].Checked = true
	if out := closeIt(); out["issue_open"] != nil || len(e.host.closed) != 1 {
		t.Fatalf("issue open = %v, closed %v", out["issue_open"], e.host.closed)
	}
	entries := list(t, e.get("/api/fleet/audit?task="+first), "entries")
	if entries[0]["command"] != fleetAuditCloseIssue || entries[0]["detail"] != "issue #10" || !strings.Contains(fmt.Sprint(entries[1]["detail"]), "kept open") {
		t.Errorf("audit = %v", entries)
	}
	// Before the next check the wait still names the task, but offers nothing.
	if b := list(t, e.get("/api/fleet/tasks/" + id)["dependency_wait"].(map[string]any), "blockers")[0]; b["issue_open"] != nil {
		t.Errorf("blocker of a closed issue = %v", b)
	}

	e.issue(10, "completed", "")
	e.svc.recheckAllWaiting(ctx)
	if e.status(id) != fleet.StatusQueued {
		t.Fatalf("status = %s: %v", e.status(id), e.get("/api/fleet/tasks/" + id)["dependency_wait"])
	}
}

func TestSyncResultsWakeWaitingTasks(t *testing.T) {
	for stage, want := range map[string]bool{issueStageMerged: true, issueStagePushed: true, issueStageWorking: false, issueStageLocalMerged: false} {
		raw, _ := json.Marshal(issueSyncRecord{Stage: stage})
		if got := endsDependency(fleet.Event{Type: fleetEventIssueSyncResult, Payload: raw}); got != want {
			t.Errorf("%s: %v, want %v", stage, got, want)
		}
	}
}

// Every reason the API can give has words on the dashboard.
func TestIssueOpenReasonsHaveDashboardTexts(t *testing.T) {
	codes := []string{"not_authorized", "local_only", "remote_unread", "no_checks", "checks_failed", "no_item_record", "no_criteria", "items_open",
		"issue_unreadable", "sibling", "acceptance_unreadable", "acceptance_criteria_changed", "acceptance_external_pending", "acceptance_" + acceptGateItemsOpen}
	for _, lang := range []string{"zh-TW", "en"} {
		raw, err := os.ReadFile("../../frontend/src/i18n/" + lang + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var texts struct {
			Fleet struct {
				IssueOpen map[string]string `json:"issue_open"`
			} `json:"fleet"`
		}
		if err := json.Unmarshal(raw, &texts); err != nil {
			t.Fatal(err)
		}
		for _, code := range codes {
			if texts.Fleet.IssueOpen["reason_"+code] == "" {
				t.Errorf("%s has no text for %s", lang, code)
			}
		}
	}
}
