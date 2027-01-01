package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

const fakePushed = "origin/develop abcdef1234567890"

// localTask is an approved local-only task of a project with a remote.
func (e *issueSyncEnv) localTask() fleet.Task {
	e.t.Helper()
	if _, err := e.storage.db.Exec("UPDATE fleet_projects SET remote = 'origin' WHERE id = ?", e.project.ID); err != nil {
		e.t.Fatal(err)
	}
	task := e.task(213, fleet.TrustLocalOnly, &yes, append(toReview, fleet.StatusDone)...)
	if _, err := e.storage.db.Exec("UPDATE fleet_tasks SET target_branch = 'develop' WHERE id = ?", task.ID); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.svc.Store.AppendEvent(context.Background(), task.ID, fleet.EventDeliveryApproved, map[string]any{"landed": "fast-forwarded develop"}); err != nil {
		e.t.Fatal(err)
	}
	return task
}

// finishedAgo dates the task's finish and forgets its last check.
func (e *issueSyncEnv) finishedAgo(task fleet.Task, ago time.Duration) {
	e.t.Helper()
	at := time.Now().Add(-ago).UnixMilli()
	if _, err := e.storage.db.Exec("UPDATE fleet_tasks SET updated_at = ?, finished_at = ? WHERE id = ?", at, at, task.ID); err != nil {
		e.t.Fatal(err)
	}
	got, _ := e.svc.Store.GetTask(context.Background(), task.ID)
	if d := time.Since(*got.FinishedAt); d < ago || d > ago+time.Hour {
		e.t.Fatalf("finished %s ago, want about %s", d, ago)
	}
	e.sync.remoteChecked = nil
}

func (e *issueSyncEnv) events(task fleet.Task, kind string) int {
	e.t.Helper()
	all, err := e.svc.Store.ListEvents(context.Background(), task.ID, 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range all {
		if ev.Type == kind {
			n++
		}
	}
	return n
}

func TestIssueSyncLocalMergeNoticesPushAndCloses(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	task := e.localTask()
	e.tick("first", "second")
	_ = e.svc.Store.SetBinding(ctx, e.project.ID, FleetProjectBindingIssueAutoClose, "true")

	if res := e.run(task, IssueSyncOptions{}); res.Settled || res.Closed || res.Stage != issueStageLocalMerged {
		t.Fatalf("not pushed yet: %+v", res)
	}
	contains(t, e.host.commentFor(task.ID), "僅合併至本機", "`origin/develop` 包含這個 commit")

	// The timer leaves the remote alone until the interval has passed.
	e.host.pushed[fakePushed] = true
	e.sync.Reconcile(ctx)
	if e.host.remoteChecks != 1 {
		t.Fatalf("remote checks = %d, want 1 within the interval", e.host.remoteChecks)
	}
	e.sync.remoteChecked[task.ID] = time.Now().Add(-defaultFleetPushRecheckInterval)
	e.sync.Reconcile(ctx)
	body := e.host.commentFor(task.ID)
	contains(t, body, "已推送到遠端", "`origin/develop`", "abcdef12", "已關閉")
	if strings.Contains(body, "僅合併至本機") || len(e.host.closed) != 1 {
		t.Fatalf("closed %v, comment:\n%s", e.host.closed, body)
	}

	// Closed and told: nothing is left to check.
	checks := e.host.remoteChecks
	e.sync.remoteChecked = nil
	e.sync.Reconcile(ctx)
	if e.host.remoteChecks != checks {
		t.Fatal("a settled push was checked again")
	}
}

func TestIssueSyncPushedWithoutAuthorizationStillUpdatesComment(t *testing.T) {
	e := newIssueSyncEnv(t)
	task := e.localTask()
	e.tick("first", "second")
	e.host.pushed[fakePushed] = true
	res := e.run(task, IssueSyncOptions{})
	contains(t, e.host.commentFor(task.ID), "已推送到遠端", "維持開啟", "尚未授權自動關單")
	if res.Closed || !res.Settled {
		t.Fatalf("%+v", res)
	}
	// The operator may still close it.
	if res := e.run(task, IssueSyncOptions{AuthorizeClose: true}); !res.Closed {
		t.Fatalf("%+v", res)
	}
}

func TestIssueSyncUnpushedIsRecheckedUntilWindowEnds(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	e.sync.PushRecheckWindow = 30 * 24 * time.Hour
	task := e.localTask()
	// What a sync recorded before pushes were noticed.
	_, _ = e.svc.Store.AppendEvent(ctx, task.ID, fleetEventIssueSyncResult, map[string]any{"stage": "local_merged", "settled": true, "status": "done"})

	// Inside its own window, though past the general lookback.
	e.finishedAgo(task, 20*24*time.Hour)
	e.sync.Reconcile(ctx)
	if e.host.remoteChecks != 1 {
		t.Fatalf("remote checks = %d, want 1", e.host.remoteChecks)
	}
	contains(t, e.host.commentFor(task.ID), "僅合併至本機")
	// A quiet re-check leaves no trace in the task's history.
	results := e.events(task, fleetEventIssueSyncResult)
	e.sync.remoteChecked = nil
	e.sync.Reconcile(ctx)
	if got := e.events(task, fleetEventIssueSyncResult); e.host.remoteChecks != 2 || got != results {
		t.Fatalf("checks = %d, results %d -> %d", e.host.remoteChecks, results, got)
	}

	e.finishedAgo(task, 31*24*time.Hour)
	e.sync.Reconcile(ctx)
	if e.host.remoteChecks != 2 {
		t.Fatal("checked after the window ended")
	}
	// Asking by hand always looks.
	e.host.pushed[fakePushed] = true
	if res := e.run(task, IssueSyncOptions{}); res.Stage != issueStagePushed || e.host.remoteChecks != 3 {
		t.Fatalf("%+v after %d checks", res, e.host.remoteChecks)
	}
}

func TestIssueSyncNegativeWindowTurnsRechecksOff(t *testing.T) {
	e := newIssueSyncEnv(t)
	e.sync.PushRecheckWindow = -time.Hour
	task := e.localTask()
	if res := e.run(task, IssueSyncOptions{}); !res.Settled {
		t.Fatalf("%+v", res)
	}
	e.sync.remoteChecked = nil
	e.sync.Reconcile(context.Background())
	if e.host.remoteChecks != 1 {
		t.Fatalf("remote checks = %d", e.host.remoteChecks)
	}
}

func TestIssueSyncRemoteFailureLeavesStateAlone(t *testing.T) {
	for _, pushed := range []bool{false, true} {
		e := newIssueSyncEnv(t)
		ctx := context.Background()
		task := e.localTask()
		e.host.pushed[fakePushed] = pushed
		e.run(task, IssueSyncOptions{})
		before, results := e.host.commentFor(task.ID), e.events(task, fleetEventIssueSyncResult)

		e.host.failRemote = errors.New("git fetch origin develop timed out")
		for range 2 {
			_, err := e.sync.Sync(ctx, task.ID, IssueSyncOptions{})
			if err == nil || !strings.Contains(err.Error(), "origin/develop: git fetch origin develop timed out") {
				t.Fatalf("err = %v", err)
			}
		}
		if e.host.commentFor(task.ID) != before || e.events(task, fleetEventIssueSyncResult) != results {
			t.Fatal("a failed check changed the state")
		}
		if n := e.events(task, fleetEventIssueSyncError); n != 1 {
			t.Fatalf("error events = %d, want 1", n)
		}
	}
}

func TestIssueSyncFirstRemoteFailureDoesNotClaimUnpushed(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	task := e.localTask()
	e.tick("first", "second")
	e.host.failRemote = errors.New("offline")
	if _, err := e.sync.Sync(ctx, task.ID, IssueSyncOptions{AuthorizeClose: true}); err == nil {
		t.Fatal("expected the failure to be reported")
	}
	body := e.host.commentFor(task.ID)
	contains(t, body, "無法讀取遠端", "維持開啟")
	if strings.Contains(body, "沒有推送到遠端") || strings.Contains(body, "offline") {
		t.Fatalf("comment:\n%s", body)
	}
	// The go-ahead outlives the failure.
	e.host.failRemote = nil
	e.host.pushed[fakePushed] = true
	e.sync.remoteChecked = nil
	e.sync.Reconcile(ctx)
	if len(e.host.closed) != 1 {
		t.Fatalf("closed = %v", e.host.closed)
	}
}

func TestIssueSyncWithoutRemoteNeverChecksOne(t *testing.T) {
	e := newIssueSyncEnv(t)
	task := e.localTask()
	if _, err := e.storage.db.Exec("UPDATE fleet_projects SET remote = ''"); err != nil {
		t.Fatal(err)
	}
	res := e.run(task, IssueSyncOptions{AuthorizeClose: true})
	e.sync.Reconcile(context.Background())
	if !res.Settled || res.Closed || e.host.remoteChecks != 0 {
		t.Fatalf("%+v, %d checks", res, e.host.remoteChecks)
	}
	if body := e.host.commentFor(task.ID); strings.Contains(body, "判定方式") {
		t.Fatalf("comment speaks of a remote:\n%s", body)
	}
}

func TestIssueSyncUnpushedSiblingKeepsIssueOpen(t *testing.T) {
	e := newIssueSyncEnv(t)
	e.tick("first", "second")
	task, other := e.localTask(), e.localTask()
	// Only the second one is still waiting: its target is another branch.
	if _, err := e.storage.db.Exec("UPDATE fleet_tasks SET target_branch = 'next' WHERE id = ?", other.ID); err != nil {
		t.Fatal(err)
	}
	e.host.pushed[fakePushed] = true
	if res := e.run(task, IssueSyncOptions{AuthorizeClose: true}); res.Closed || !strings.Contains(res.KeptOpen, other.ID) {
		t.Fatalf("%+v", res)
	}
	e.host.pushed["origin/next abcdef1234567890"] = true
	if res := e.run(task, IssueSyncOptions{AuthorizeClose: true}); !res.Closed {
		t.Fatalf("%+v", res)
	}
}

// The real host, against a local bare repository.
func TestGHFleetIssueHostRemoteContains(t *testing.T) {
	root := t.TempDir()
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_SYSTEM": os.DevNull,
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.test", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.test"} {
		t.Setenv(k, v)
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	bare, repo, peer := filepath.Join(root, "remote.git"), filepath.Join(root, "repo"), filepath.Join(root, "peer")
	git(root, "init", "-q", "--bare", "-b", "main", bare)
	git(root, "init", "-q", "-b", "main", repo)
	git(repo, "remote", "add", "origin", bare)
	git(repo, "commit", "-q", "--allow-empty", "-m", "base")
	git(repo, "push", "-q", "origin", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "the change")
	git(repo, "branch", "alice/abc")

	host, ctx := ghFleetIssueHost{}, context.Background()
	sha, subject, err := host.LocalCommit(ctx, repo, "refs/heads/alice/abc")
	if err != nil || subject != "the change" || sha != git(repo, "rev-parse", "HEAD") {
		t.Fatalf("%q %q %v", sha, subject, err)
	}
	check := func(want bool) {
		t.Helper()
		if got, err := host.RemoteContains(ctx, repo, "origin", "main", sha); err != nil || got != want {
			t.Fatalf("contains = %v, %v; want %v", got, err, want)
		}
	}
	check(false)
	git(repo, "push", "-q", "origin", "main")
	check(true)
	// Someone else moves the branch on; only a fetch can tell.
	git(root, "clone", "-q", bare, peer)
	git(peer, "commit", "-q", "--allow-empty", "-m", "later")
	git(peer, "push", "-q", "origin", "main")
	check(true)
	if got := git(repo, "rev-parse", "origin/main"); got == sha {
		t.Fatal("the remote was not fetched")
	}

	if _, err := host.RemoteContains(ctx, repo, "origin", "gone", sha); err == nil {
		t.Fatal("a missing remote branch is not an answer")
	}
	if _, err := host.RemoteContains(ctx, repo, "origin", "main", strings.Repeat("1", 40)); err == nil {
		t.Fatal("an unknown commit is not an answer")
	}
	// A deadline is named as one, not as a killed process.
	late, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	if _, err := host.RemoteContains(late, repo, "origin", "main", sha); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
}
