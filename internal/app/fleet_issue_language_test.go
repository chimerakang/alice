package app

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

var (
	hanText          = regexp.MustCompile(`\p{Han}`)
	issuePlaceholder = regexp.MustCompile(`\{[a-z_]+\}`)
)

// A project's issue comments are written in the language it names, and
// changing the language rewrites the same comment instead of adding one.
func TestIssueSyncCommentFollowsProjectLanguage(t *testing.T) {
	e := newIssueSyncEnv(t)
	ctx := context.Background()
	task := e.task(213, fleet.TrustLocalOnly, &yes, toReview...)

	e.run(task, IssueSyncOptions{})
	contains(t, e.host.commentFor(task.ID), "Alice 待審查", "Issue 狀態", "仍未完成的項目")

	if err := e.svc.Store.SetBinding(ctx, e.project.ID, FleetProjectBindingIssueLanguage, "en"); err != nil {
		t.Fatal(err)
	}
	e.run(task, IssueSyncOptions{})
	body := e.host.commentFor(task.ID)
	contains(t, body, fleetIssueMarker(task.ID), "Alice is waiting for review", "(task `"+task.ID+"`)", "Issue status", "Items still open", "- first")
	if hanText.MatchString(body) {
		t.Errorf("an English comment still has Chinese text:\n%s", body)
	}
	if len(e.host.comments) != 1 {
		t.Errorf("the language change left %d comments, want the one comment rewritten", len(e.host.comments))
	}

	// A language with no bundle falls back instead of printing keys.
	if err := e.svc.Store.SetBinding(ctx, e.project.ID, FleetProjectBindingIssueLanguage, "xx"); err != nil {
		t.Fatal(err)
	}
	e.run(task, IssueSyncOptions{})
	contains(t, e.host.commentFor(task.ID), "Alice 待審查")
}

// A project that names no language uses the fleet's setting.
func TestIssueSyncCommentUsesFleetLanguageByDefault(t *testing.T) {
	e := newIssueSyncEnv(t)
	e.sync.DefaultLanguage = "en"
	task := e.task(213, fleet.TrustLocalOnly, &yes, toReview...)
	e.run(task, IssueSyncOptions{})
	contains(t, e.host.commentFor(task.ID), "Alice is waiting for review")
}

// Every stage and every reason to keep an issue open has English text: no
// Chinese is left behind and no message key leaks into the comment.
func TestIssueCommentEnglishCoversEveryStage(t *testing.T) {
	en := issueLocalizerFor(nil, "en")
	checks := []fleet.Verification{{Command: "go test", Passed: true}}
	base := func(stage string) issueSyncInput {
		return issueSyncInput{
			Loc: en, Stage: stage, Checks: checks,
			Task:    fleet.Task{ID: "abc123", Branch: "alice/abc123", TrustMode: fleet.TrustDirectPR, PRURL: "https://example.test/pull/9", Goal: "ship it"},
			Project: fleet.Project{DefaultBranch: "main", Remote: "origin"},
			Items:   []fleet.IssueItem{{ID: "item-1", Text: "first"}, {ID: "item-2", Text: "second"}},
			Ticked:  []string{"first"},
			PR:      &FleetPullRequest{State: "MERGED", Title: "the change", BaseBranch: "main", MergeCommit: "0123456789abcdef", Files: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"}},
			PRError: en("fleet_issue_pr_none", nil), LocalSHA: "0123456789abcdef", LocalSubject: "subject",
			Reported: []acceptItem{
				{Text: "a", Report: acceptReportEvidence},
				{Text: "b", Report: acceptReportExternal},
				{Text: "c", Report: acceptReportExternal, Blocker: &acceptBlocker{Missing: "a licence"}},
				{Text: "d", Report: acceptReportExternal, Blocker: &acceptBlocker{Missing: "a licence", Owner: "legal"}},
				{Text: "e", Report: acceptReportNeeds},
				{Text: "f", Report: acceptReportNone},
			},
		}
	}
	check := func(name, text string) {
		t.Helper()
		if hanText.MatchString(text) || strings.Contains(text, "fleet_issue_") || issuePlaceholder.MatchString(text) {
			t.Errorf("%s is not fully in English:\n%s", name, text)
		}
	}
	for _, stage := range []string{issueStageWorking, issueStageReview, issueStagePRReady, issueStageEvidenceComplete, issueStageMerged,
		issueStageLocalMerged, issueStagePushed, issueStageUnconfirmed, issueStagePRClosed, issueStageProblem, issueStageCancelled, issueStageReport} {
		in := base(stage)
		d := decideClose(in)
		check(stage, renderIssueComment(in, d))
		in.Checks = nil
		in.Task.Status = fleet.StatusFailed
		check(stage+" without checks", renderIssueComment(in, closeDecision{}))
		check(stage+" closed", renderIssueComment(in, closeDecision{AlreadyClosed: true}))
	}
	unread := base(issueStageLocalMerged)
	unread.RemoteError = errors.New("no answer")
	check("remote unread", renderIssueComment(unread, decideClose(unread)))
	// The reasons decideClose can give for a merged change.
	merged := base(issueStageMerged)
	merged.Authorized = true
	variants := map[string]func(*issueSyncInput){
		"not authorized": func(in *issueSyncInput) { in.Authorized = false },
		"no checks":      func(in *issueSyncInput) { in.Checks = nil },
		"failed checks":  func(in *issueSyncInput) { in.Checks = []fleet.Verification{{Command: "x"}} },
		"no issue":       func(in *issueSyncInput) {},
		"no item record": func(in *issueSyncInput) { in.Stage = issueStageEvidenceComplete },
		"sibling": func(in *issueSyncInput) {
			in.Siblings = []siblingState{{Task: fleet.Task{ID: "other", Status: fleet.StatusRunning}}}
		},
	}
	for name, change := range variants {
		in := merged
		change(&in)
		d := decideClose(in)
		if d.Close || d.Reason == "" {
			t.Errorf("%s: expected a reason to stay open, got %+v", name, d)
		}
		check(name, d.Reason)
	}
}

// The two bundles hold the same issue-comment keys with the same placeholders.
func TestIssueCommentBundlesMatch(t *testing.T) {
	m := issueBundledMessages()
	if m == nil {
		t.Fatal("bundled locales did not load")
	}
	zh, en := m.languages["zh-TW"], m.languages["en"]
	if zh == nil || en == nil {
		t.Fatal("a bundle is missing")
	}
	placeholders := func(text string) string {
		found := issuePlaceholder.FindAllString(text, -1)
		sort.Strings(found)
		return strings.Join(found, ",")
	}
	seen := 0
	for key, text := range zh.Messages {
		if !strings.HasPrefix(key, "fleet_issue_") {
			continue
		}
		seen++
		other, ok := en.Messages[key]
		if !ok {
			t.Errorf("%s has no English text", key)
			continue
		}
		if placeholders(text) != placeholders(other) {
			t.Errorf("%s placeholders differ: %q and %q", key, text, other)
		}
	}
	for key := range en.Messages {
		if _, ok := zh.Messages[key]; strings.HasPrefix(key, "fleet_issue_") && !ok {
			t.Errorf("%s has no zh-TW text", key)
		}
	}
	if seen == 0 {
		t.Fatal("no issue-comment keys found")
	}
}

// The dashboard sets, reads and clears a project's issue-comment language.
func TestFleetProjectIssueLanguageOverTheAPI(t *testing.T) {
	e := newWebFleetEnv(t)
	path := "/api/fleet/projects/" + e.project.ID
	body := func(lang string) string {
		return `{"trust_mode":"` + string(e.project.TrustMode) + `","max_concurrent":1,"verify_commands":["true"],"issue_language":"` + lang + `"}`
	}
	stored := func() string {
		t.Helper()
		p, err := e.svc.Store.GetProject(context.Background(), e.project.ID)
		if err != nil {
			t.Fatal(err)
		}
		return p.Bindings[FleetProjectBindingIssueLanguage]
	}
	if status, out := e.call(http.MethodPut, path, body("en"), true); status != http.StatusOK || out["issue_language"] != "en" {
		t.Fatalf("setting the language: status %d, reply %v", status, out)
	}
	if got := stored(); got != "en" {
		t.Fatalf("stored language %q, want en", got)
	}
	if status, _ := e.call(http.MethodPut, path, body("xx"), true); status != http.StatusBadRequest {
		t.Fatalf("an unknown language: status %d, want 400", status)
	}
	if got := stored(); got != "en" {
		t.Fatalf("a refused request changed the language to %q", got)
	}
	if status, out := e.call(http.MethodPut, path, body(""), true); status != http.StatusOK || (out["issue_language"] != nil && out["issue_language"] != "") {
		t.Fatalf("clearing the language: status %d, reply %v", status, out)
	}
	if got := stored(); got != "" {
		t.Fatalf("the language was not cleared: %q", got)
	}
}
