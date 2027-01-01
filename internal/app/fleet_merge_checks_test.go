package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// checksForge is a code host with one pull request whose checks the test sets.
type checksForge struct {
	checks []fleet.Check
	err    error
	merged int
}

func (f *checksForge) OpenPullRequest(context.Context, string, fleet.PullRequest) (string, int, error) {
	return "", 0, errors.New("not used")
}
func (f *checksForge) MergePullRequest(context.Context, string, int) error { f.merged++; return nil }
func (f *checksForge) PullRequestChecks(context.Context, string, int) ([]fleet.Check, error) {
	return f.checks, f.err
}

// holdEnv is a web environment with a task waiting on pull request #12.
type holdEnv struct {
	*webFleetEnv
	forge   *checksForge
	guard   *fleetMergeForge
	updated time.Time
	task    fleet.Task
}

func newHoldEnv(t *testing.T, mode fleet.TrustMode) *holdEnv {
	t.Helper()
	e := &holdEnv{webFleetEnv: newWebFleetEnv(t), forge: &checksForge{}, updated: time.Now().Add(-time.Hour)}
	guard, ok := e.svc.Commander.Deliverer.Forge.(*fleetMergeForge)
	if !ok {
		t.Fatalf("the deliverer's forge is a %T, want the one that waits for checks", e.svc.Commander.Deliverer.Forge)
	}
	if guard.Grace != defaultFleetMergeChecksGrace {
		t.Fatalf("grace = %s, want the default", guard.Grace)
	}
	guard.Forge = e.forge
	guard.Activity = func(context.Context, string, int) (fleetPRActivity, error) {
		return fleetPRActivity{Open: true, UpdatedAt: e.updated}, nil
	}
	e.guard = guard

	ctx := context.Background()
	task := e.dispatch("/ship fix it")
	if _, err := e.storage.db.Exec(`UPDATE fleet_tasks SET trust_mode = ? WHERE id = ?`, string(mode), task.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Store.SetPullRequest(ctx, task.ID, "https://example.test/pull/12", 12); err != nil {
		t.Fatal(err)
	}
	e.walk(task.ID, "ready", fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady)
	e.task, _ = e.svc.Store.GetTask(ctx, task.ID)
	i18n, err := newBundledI18nManager("zh-TW")
	if err != nil {
		t.Fatal(err)
	}
	e.bot.i18n = i18n
	return e
}

// sentAfterPress presses a button and returns the answer and the messages
// sent to the topic.
func (e *holdEnv) sentAfterPress(action string) (answer string, sent []string) {
	e.t.Helper()
	e.bot.handleFleetCallback(e.key, 42, "q1", fleetCallbackData(action, e.task.ID))
	for {
		select {
		case msg := <-e.bot.messageQueue:
			text, _ := msg.Params["text"].(string)
			if msg.Method == "answerCallbackQuery" {
				return text, sent
			}
			sent = append(sent, text)
		case <-time.After(2 * time.Second):
			e.t.Fatal("timed out waiting for a callback answer")
		}
	}
}

func TestFleetMergeHeldByChecks(t *testing.T) {
	check := func(name string, s fleet.CheckState) fleet.Check { return fleet.Check{Name: name, State: s} }
	const secret = "gh: raw stderr"
	cases := []struct {
		name    string
		checks  []fleet.Check
		err     error
		fresh   bool
		code    string
		want    string   // the message in Telegram
		names   []string // in both the API reply and the message
		notName string
	}{
		{name: "pending", checks: []fleet.Check{check("unit", fleet.CheckPending), check("lint", fleet.CheckPassed)},
			code: "checks_pending", want: "還有檢查在跑（unit）", names: []string{"unit"}, notName: "lint"},
		{name: "failed", checks: []fleet.Check{check("unit", fleet.CheckFailed), check("lint", fleet.CheckPassed)},
			code: "checks_failed", want: "有檢查失敗（unit）", names: []string{"unit"}, notName: "lint"},
		{name: "failed and pending", checks: []fleet.Check{check("unit", fleet.CheckFailed), check("e2e", fleet.CheckPending)},
			code: "checks_failed", want: "有檢查失敗（unit），另有檢查還在跑（e2e）", names: []string{"unit", "e2e"}},
		{name: "unreadable", err: errors.New(secret), code: "checks_unreadable", want: "讀不到 GitHub 的檢查狀態"},
		{name: "not registered", fresh: true, code: "checks_not_registered", want: "還沒有登記任何檢查"},
	}
	for _, c := range cases {
		for mode, action := range map[fleet.TrustMode]string{fleet.TrustDirectPR: "merge", fleet.TrustNoMistakes: "approve"} {
			t.Run(c.name+"/"+action, func(t *testing.T) {
				e := newHoldEnv(t, mode)
				e.forge.checks, e.forge.err = c.checks, c.err
				if c.fresh {
					e.updated = time.Now()
				}

				status, out := e.call(http.MethodPost, "/api/fleet/tasks/"+e.task.ID+"/"+action, "{}", true)
				if status != http.StatusConflict || out["code"] != c.code {
					t.Fatalf("dashboard = %d %v, want 409 %s", status, out, c.code)
				}
				hold, _ := out["merge_hold"].(map[string]any)
				if hold["pr_number"] != float64(12) {
					t.Fatalf("merge_hold = %v", out["merge_hold"])
				}

				button := map[string]string{"merge": fleetActMerge, "approve": fleetActApprove}[action]
				answer, sent := e.sentAfterPress(button)
				if answer != e.bot.fleetMsg(7, "fleet_cb_merge_held", nil) || len(sent) != 1 || !strings.Contains(sent[0], c.want) || !strings.Contains(sent[0], "#12") || strings.Contains(sent[0], "{") {
					t.Fatalf("Telegram answer = %q, sent = %q; want %s", answer, sent, c.want)
				}
				listed, _ := json.Marshal([]any{hold["pending"], hold["failed"]})
				for _, name := range c.names {
					if !strings.Contains(string(listed), name) || !strings.Contains(sent[0], name) {
						t.Errorf("%s missing: dashboard %s, Telegram %s", name, listed, sent[0])
					}
				}
				if c.notName != "" && (strings.Contains(string(listed), c.notName) || strings.Contains(sent[0], c.notName)) {
					t.Errorf("a passed check is listed: dashboard %s, Telegram %s", listed, sent[0])
				}
				if strings.Contains(sent[0], secret) {
					t.Errorf("Telegram shows the raw error: %s", sent[0])
				}

				after, err := e.svc.Store.GetTask(context.Background(), e.task.ID)
				if err != nil || after.Status != fleet.StatusReviewReady || e.forge.merged != 0 {
					t.Fatalf("after a held merge: status %s, merges %d, err %v", after.Status, e.forge.merged, err)
				}
				if set := e.svc.TaskActions(context.Background(), after); !set.Can(action) {
					t.Errorf("%s is no longer offered: %+v", action, set)
				}

				// Once the checks pass, the same button merges.
				e.forge.checks, e.forge.err = []fleet.Check{check("unit", fleet.CheckPassed)}, nil
				if answer, _ := e.sentAfterPress(button); answer != e.bot.fleetMsg(7, "fleet_cb_"+button, nil) {
					t.Fatalf("second try: answer = %q", answer)
				}
				if after, _ := e.svc.Store.GetTask(context.Background(), e.task.ID); after.Status != fleet.StatusDone || e.forge.merged != 1 {
					t.Fatalf("second try: status %s, merges %d", after.Status, e.forge.merged)
				}
			})
		}
	}
}

func TestFleetMergeForgeGrace(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		grace    time.Duration
		pr       fleetPRActivity
		checks   []fleet.Check
		err      error
		wantWait time.Duration
		wantCode string
	}{
		{name: "just opened", grace: time.Minute, pr: fleetPRActivity{true, now.Add(-10 * time.Second)}, wantWait: 50 * time.Second, wantCode: fleetHoldNotRegistered},
		{name: "settled without checks", grace: time.Minute, pr: fleetPRActivity{true, now.Add(-time.Minute)}},
		{name: "forge clock ahead", grace: time.Minute, pr: fleetPRActivity{true, now.Add(time.Hour)}, wantWait: time.Minute, wantCode: fleetHoldNotRegistered},
		{name: "already merged", grace: time.Minute, pr: fleetPRActivity{false, now}},
		{name: "has checks", grace: time.Minute, pr: fleetPRActivity{true, now}, checks: []fleet.Check{{Name: "unit", State: fleet.CheckPassed}}},
		{name: "turned off", grace: 0, pr: fleetPRActivity{true, now}},
		{name: "activity unreadable", grace: time.Minute, err: errors.New("offline"), wantCode: fleetHoldUnreadable},
	}
	for _, c := range cases {
		f := &fleetMergeForge{Forge: &checksForge{checks: c.checks}, Grace: c.grace, Now: func() time.Time { return now },
			Activity: func(context.Context, string, int) (fleetPRActivity, error) { return c.pr, c.err }}
		_, err := f.PullRequestChecks(context.Background(), "", 12)
		hold, _ := fleetMergeHoldOf(err)
		if hold.Code != c.wantCode || hold.WaitSeconds != int(c.wantWait/time.Second) || (err != nil) != (c.wantCode != "") {
			t.Errorf("%s: hold = %+v, err = %v", c.name, hold, err)
		}
	}

	for seconds, want := range map[int]time.Duration{0: defaultFleetMergeChecksGrace, 90: 90 * time.Second, -1: 0} {
		if got := (FleetConfig{MergeChecksGraceSeconds: seconds}).mergeChecksGrace(); got != want {
			t.Errorf("merge_checks_grace_seconds %d = %s, want %s", seconds, got, want)
		}
	}
	pr, err := parsePRActivity([]byte(`{"state":"OPEN","updatedAt":"2027-01-01T12:00:00Z"}`))
	if err != nil || !pr.Open || !pr.UpdatedAt.Equal(now) {
		t.Errorf("parsePRActivity = %+v, %v", pr, err)
	}
	if _, err := parsePRActivity([]byte(`{}`)); err == nil {
		t.Error("an answer without a state must not pass for an old pull request")
	}
}

func TestFleetProjectSkipMergeChecks(t *testing.T) {
	e := newHoldEnv(t, fleet.TrustDirectPR)
	e.forge.checks = []fleet.Check{{Name: "unit", State: fleet.CheckFailed}}
	path := "/api/fleet/projects/" + e.project.ID
	if out := e.get(path); out["skip_merge_checks"] != false {
		t.Fatalf("skip_merge_checks = %v, want false by default", out["skip_merge_checks"])
	}
	put := func(body string, want bool) {
		t.Helper()
		if status, out := e.call(http.MethodPut, path, body, true); status != http.StatusOK || out["skip_merge_checks"] != want {
			t.Fatalf("PUT = %d %v, want skip_merge_checks %v", status, out, want)
		}
	}
	put(`{"trust_mode":"local-only","max_concurrent":1,"skip_merge_checks":true}`, true)
	put(`{"trust_mode":"local-only","max_concurrent":1}`, false)
	put(`{"trust_mode":"local-only","max_concurrent":1,"skip_merge_checks":true}`, true)
	if status, out := e.call(http.MethodPost, "/api/fleet/tasks/"+e.task.ID+"/merge", "{}", true); status != http.StatusOK || e.forge.merged != 1 {
		t.Fatalf("merge with checks skipped = %d %v", status, out)
	}
}

// The dashboard and Telegram each have their own locale files; the texts that
// explain a held merge must be the same in both.
func TestFleetMergeCheckTextsMatchDashboard(t *testing.T) {
	double := regexp.MustCompile(`\{\{(\w+)\}\}`)
	for _, lang := range []string{"zh-TW", "en"} {
		raw, err := os.ReadFile("../../frontend/src/i18n/" + lang + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var web struct {
			Fleet struct {
				MergeChecks map[string]string `json:"merge_checks"`
			} `json:"fleet"`
		}
		if err := json.Unmarshal(raw, &web); err != nil {
			t.Fatal(err)
		}
		raw, err = os.ReadFile("../../locales/" + lang + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Messages map[string]string `json:"messages"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		bot := doc.Messages
		count := 0
		for key := range bot {
			if strings.HasPrefix(key, "fleet_merge_checks_") {
				count++
			}
		}
		if count != 5 || len(web.Fleet.MergeChecks) != count {
			t.Errorf("%s: %d text(s) for Telegram, %d for the dashboard, want 5 each", lang, count, len(web.Fleet.MergeChecks))
		}
		for name, text := range web.Fleet.MergeChecks {
			if got, want := bot["fleet_merge_checks_"+name], double.ReplaceAllString(text, "{$1}"); got != want {
				t.Errorf("%s %s: Telegram %q, dashboard %q", lang, name, got, want)
			}
		}
		if bot["fleet_cb_merge_held"] == "" {
			t.Errorf("%s: fleet_cb_merge_held is missing", lang)
		}
	}
}
