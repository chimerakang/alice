package app

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

// The next step named must be one the task takes now.
func TestDeliveryNextWithItems(t *testing.T) {
	ship := func(status fleet.Status, mode fleet.TrustMode, pr int) fleet.Task {
		return fleet.Task{Status: status, Shape: fleet.ShapeShip, TrustMode: mode, PRNumber: pr, PRURL: map[bool]string{true: "https://example.test/pull/1"}[pr > 0]}
	}
	open := acceptStateOf(acceptDecisionApproved, acceptDecisionPending)
	approved := acceptStateOf(acceptDecisionApproved, acceptDecisionApproved)
	for _, tc := range []struct {
		name string
		in   fleetActionInput
		want string
	}{
		{"local open", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustLocalOnly, 0), Accept: open}, deliveryNextDecideItems},
		{"local approved", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustLocalOnly, 0), Accept: approved}, deliveryNextApprove},
		{"no-mistakes open", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustNoMistakes, 4), Accept: open}, deliveryNextDecideItems},
		{"no-mistakes without a PR", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustNoMistakes, 0), Accept: approved}, deliveryNextAwaitDelivery},
		{"evidence open", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustNoMistakes, 0), Accept: open, EvidenceOnly: true}, deliveryNextDecideItems},
		{"evidence approved", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustNoMistakes, 0), Accept: approved, EvidenceOnly: true}, deliveryNextFinishEvidence},
		{"direct-pr open", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustDirectPR, 4), Accept: open}, deliveryNextDecideItems},
		{"direct-pr approved", fleetActionInput{Task: ship(fleet.StatusReviewReady, fleet.TrustDirectPR, 4), Accept: approved}, deliveryNextMerge},
		{"done direct-pr open", fleetActionInput{Task: ship(fleet.StatusDone, fleet.TrustDirectPR, 4), Accept: open}, deliveryNextDecideItems},
		{"done direct-pr landed", fleetActionInput{Task: ship(fleet.StatusDone, fleet.TrustDirectPR, 4), Accept: approved, Landed: true}, deliveryNextNone},
		{"done local", fleetActionInput{Task: ship(fleet.StatusDone, fleet.TrustLocalOnly, 0), Accept: approved}, deliveryNextNone},
		{"running", fleetActionInput{Task: ship(fleet.StatusRunning, fleet.TrustLocalOnly, 0), Accept: open}, deliveryNextWait},
		{"needs decision", fleetActionInput{Task: ship(fleet.StatusNeedsDecision, fleet.TrustLocalOnly, 0), Accept: open}, deliveryNextDecide},
	} {
		if got := deliveryNextWithItems(deliveryNext(tc.in.Task), fleetTaskActions(tc.in)); got != tc.want {
			t.Errorf("%s: next = %q, want %q", tc.name, got, tc.want)
		}
	}
	// A merge seen outside the fleet keeps its own next step.
	if got := deliveryNextWithItems(deliveryNextReviewMerge, fleetActionSet{Allowed: []string{fleetOpMerge}}); got != deliveryNextReviewMerge {
		t.Errorf("external merge: next = %q", got)
	}
}

func TestFleetDeliveryMessageWithAcceptanceItems(t *testing.T) {
	e := newNotifyTestEnv(t)
	ctx := context.Background()
	e.notices.DashboardURL = "http://dash.example/"
	e.cards.DashboardURL = "http://dash.example/"
	task := e.dispatch("/ship add the feature")
	if err := e.svc.Accept.append(ctx, task.ID, acceptKindCriteria, 0, "system", acceptCriteriaEntry{
		Version: 1, Source: "dispatch", Items: []acceptCriterion{{ID: "item-1", Text: "one"}, {ID: "item-2", Text: "two"}},
	}); err != nil {
		t.Fatal(err)
	}
	approve := func(id string) {
		t.Helper()
		if err := e.svc.Accept.append(ctx, task.ID, acceptKindDecision, 0, "42", acceptDecision{ItemID: id, Decision: acceptDecisionApproved}); err != nil {
			t.Fatal(err)
		}
	}
	approve("item-1")
	ready := e.walk(task.ID, "", fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady)

	sent := e.notify()
	if len(sent) != 1 {
		t.Fatalf("sent %d message(s), want the result", len(sent))
	}
	loc := func(k string, v map[string]string) string { return testLocalize(0, k, v) }
	cardText := func() (string, []string) {
		text, buttons := e.cards.render(ctx, e.key.chatID, ready, fleetCard{}, "", "")
		return text, buttonData(buttons)
	}
	card, _ := cardText()
	for name, text := range map[string]string{"delivery message": sent[0].Text, "task card": card} {
		for _, want := range []string{
			loc("fleet_dv_items_progress", map[string]string{"{approved}": "1", "{total}": "2"}),
			loc("fleet_dv_next_decide_items", map[string]string{"{open}": "1"}),
			loc("fleet_dv_items_link", map[string]string{"{url}": "http://dash.example/fleet/tasks/" + task.ID}),
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s misses %q:\n%s", name, want, text)
			}
		}
		if strings.Contains(text, "fleet_dv_next_approve") {
			t.Errorf("%s still says to approve:\n%s", name, text)
		}
	}
	if got := buttonData(sent[0].Buttons); len(got) != 1 || got[0] != "fleet:pdiscard:"+task.ID {
		t.Errorf("buttons with open items = %v", got)
	}

	// With no dashboard address the task to open is named instead.
	d, err := e.svc.Delivery(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Approvable {
		t.Error("a task with open items is not approvable")
	}
	if out := renderFleetDelivery(loc, d, ""); !strings.Contains(out, loc("fleet_dv_items_where", map[string]string{"{id}": task.ID})) || strings.Contains(out, "fleet_dv_items_link") {
		t.Errorf("without a dashboard address:\n%s", out)
	}

	// Once every item is approved, approving is the next step again.
	approve("item-2")
	if d, err = e.svc.Delivery(ctx, task.ID); err != nil || d.Next != deliveryNextApprove || !d.Approvable {
		t.Fatalf("all approved: next=%q approvable=%v err=%v", d.Next, d.Approvable, err)
	}
	card, buttons := cardText()
	if strings.Contains(card, "fleet_dv_next_decide_items") || !strings.Contains(strings.Join(buttons, " "), "fleet:approve:"+task.ID) {
		t.Errorf("all approved: buttons=%v\n%s", buttons, card)
	}
}

func TestFleetDeliveryMessageWithoutAcceptanceItems(t *testing.T) {
	e := newNotifyTestEnv(t)
	task := e.dispatch("/ship add the feature")
	ready := e.walk(task.ID, "", fleet.StatusRunning, fleet.StatusVerifying, fleet.StatusReviewReady)
	sent := e.notify()
	if len(sent) != 1 || !strings.Contains(sent[0].Text, "fleet_dv_next_approve") {
		t.Fatalf("result = %+v", sent)
	}
	card, _ := e.cards.render(context.Background(), e.key.chatID, ready, fleetCard{}, "", "")
	for _, text := range []string{sent[0].Text, card} {
		if strings.Contains(text, "fleet_dv_items_") || strings.Contains(text, "fleet_dv_next_decide_items") {
			t.Errorf("a task without items mentions them:\n%s", text)
		}
	}
	if got := buttonData(sent[0].Buttons); len(got) != 2 || got[0] != "fleet:approve:"+task.ID {
		t.Errorf("buttons = %v", got)
	}
}

// The dashboard is told the same next step as Telegram.
func TestFleetDeliveryAPIWithOpenItems(t *testing.T) {
	e := newAcceptEnv(t, `"true"`)
	e.setIssue(301, "first", "second")
	e.agentSays(map[string]string{"out.txt": "x"}, "Done.")
	id := e.dispatch(301)
	e.run()
	code, out := e.call(http.MethodGet, "/api/fleet/tasks/"+id+"/delivery", "", true)
	if code != http.StatusOK || out["next"] != deliveryNextDecideItems || out["approvable"] == true {
		raw, _ := json.Marshal(out)
		t.Fatalf("delivery: %d %s", code, raw)
	}
}

func TestFleetDeliveryItemMessagesAreTranslated(t *testing.T) {
	i18n, err := NewI18nManager(filepath.Join("..", "..", "locales"), "zh-TW")
	if err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh-TW", "en"} {
		bundle := i18n.languages[lang]
		if bundle == nil {
			t.Fatalf("no %s messages", lang)
		}
		for key, vars := range map[string][]string{
			"fleet_dv_next_decide_items":    {"{open}"},
			"fleet_dv_next_finish_evidence": nil,
			"fleet_dv_next_merge":           nil,
			"fleet_dv_next_await_delivery":  nil,
			"fleet_dv_items_progress":       {"{approved}", "{total}"},
			"fleet_dv_items_link":           {"{url}"},
			"fleet_dv_items_where":          {"{id}"},
			"fleet_dv_item_checks_passed":   nil,
			"fleet_dv_verify_passed":        {"{passed}", "{total}", "{run}"},
		} {
			msg := bundle.Messages[key]
			if msg == "" {
				t.Errorf("%s: %s is missing", lang, key)
			}
			for _, v := range vars {
				if !strings.Contains(msg, v) {
					t.Errorf("%s: %s lacks %s", lang, key, v)
				}
			}
		}
		// Verify commands must not read as the issue's acceptance items.
		for _, key := range []string{"fleet_dv_item_checks_passed", "fleet_dv_verify_passed"} {
			if msg := bundle.Messages[key]; strings.Contains(msg, "驗收項目") || strings.Contains(strings.ToLower(msg), "acceptance") {
				t.Errorf("%s: %s = %q", lang, key, msg)
			}
		}
	}
}
