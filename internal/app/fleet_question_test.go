package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/chat"
	"github.com/chimerakang/alice-core/fleet"
)

const twoQuestions = "做完了，有兩件事要確認。\n\n" + fleetQuestionFence + `
{"questions": [
  {"question": "Telegram 要不要直接決定項目？", "options": [
    {"label": "不支援", "description": "附上 dashboard 連結", "recommended": true},
    {"label": "支援", "description": "每項一個按鈕"}]},
  {"question": "要做「全部核准」捷徑嗎？", "options": [
    {"label": "這次不做"}, {"label": "要做，加二次確認"}]}
]}
` + "```\n"

const oneQuestion = fleetQuestionFence + `
{"questions": [{"question": "用哪個？", "options": [{"label": "方案一"}, {"label": "方案二"}]}]}
` + "```"

func questionBlock(t *testing.T, items ...fleetQuestionItem) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"questions": items})
	if err != nil {
		t.Fatal(err)
	}
	return "說明\n" + fleetQuestionFence + "\n" + string(raw) + "\n```"
}

func TestFleetQuestionBlockStopsTheTask(t *testing.T) {
	// alice-core decides from the message's wording whether to wait. The
	// opening line alone must be enough, whatever the rest says.
	for _, text := range []string{twoQuestions, oneQuestion, "Done.\n" + fleetQuestionFence + "\n{}\n```"} {
		if !chat.AssistantAwaitsInput(text) {
			t.Errorf("the task would not wait for an answer to:\n%s", text)
		}
	}
	if !strings.Contains((fleetQuestionConfig{}).instructions(), fleetQuestionFence+"\n") {
		t.Error("the instructions do not show the opening line")
	}
}

func TestParseFleetQuestion(t *testing.T) {
	q, ok := parseFleetQuestion(twoQuestions, fleetQuestionConfig{})
	if !ok || q.Fallback != "" || len(q.Items) != 2 || q.Intro != "做完了，有兩件事要確認。" {
		t.Fatalf("question = %+v, %v", q, ok)
	}
	if o := q.Items[0].Options[0]; o.Label != "不支援" || !o.Recommended || o.Description != "附上 dashboard 連結" {
		t.Fatalf("option = %+v", o)
	}
	if _, ok := parseFleetQuestion("要用方案 A 還是 B？", fleetQuestionConfig{}); ok {
		t.Fatal("a plain question was taken for a block")
	}

	opts := func(labels ...string) []fleetQuestionOption {
		var out []fleetQuestionOption
		for _, l := range labels {
			out = append(out, fleetQuestionOption{Label: l})
		}
		return out
	}
	ask := func(labels ...string) fleetQuestionItem {
		return fleetQuestionItem{Question: "選哪個？", Options: opts(labels...)}
	}
	long := strings.Repeat("字", 300)
	cases := []struct {
		name, text, want string
	}{
		{"questions at the limit", questionBlock(t, ask("甲", "乙"), ask("甲", "乙"), ask("甲", "乙"), ask("甲", "乙")), ""},
		{"too many questions", questionBlock(t, ask("甲", "乙"), ask("甲", "乙"), ask("甲", "乙"), ask("甲", "乙"), ask("甲", "乙")), fleetQuestionTooManyQuestions},
		{"options at the limit", questionBlock(t, ask("1", "2", "3", "4", "5")), ""},
		{"too many options", questionBlock(t, ask("1", "2", "3", "4", "5", "6")), fleetQuestionTooManyOptions},
		{"long question", questionBlock(t, fleetQuestionItem{Question: long, Options: opts("甲", "乙")}), fleetQuestionTextTooLong},
		{"long label", questionBlock(t, ask(long, "乙")), fleetQuestionTextTooLong},
		{"long description", questionBlock(t, fleetQuestionItem{Question: "?", Options: []fleetQuestionOption{{Label: "甲", Description: long}, {Label: "乙"}}}), fleetQuestionTextTooLong},
		{"one option", questionBlock(t, ask("甲")), fleetQuestionBadFormat},
		{"open question beside others", questionBlock(t, ask("甲", "乙"), ask()), ""},
		{"same label twice", questionBlock(t, ask("甲", "甲")), fleetQuestionBadFormat},
		{"no label", questionBlock(t, ask("甲", " ")), fleetQuestionBadFormat},
		{"not JSON", fleetQuestionFence + "\nA or B\n```", fleetQuestionBadFormat},
		{"cut short", twoQuestions[:len(twoQuestions)-40], fleetQuestionBadFormat},
		{"two blocks", oneQuestion + "\n" + oneQuestion, fleetQuestionBadFormat},
		{"link in a label", questionBlock(t, ask("https://evil.example", "乙")), fleetQuestionHasLink},
		{"markdown link", questionBlock(t, fleetQuestionItem{Question: "看 [這裡](evil)", Options: opts("甲", "乙")}), fleetQuestionHasLink},
		{"named like approve", questionBlock(t, ask("✅ 核准", "乙")), fleetQuestionReservedLabel},
		{"named like merge", questionBlock(t, ask("Merge now!", "乙")), fleetQuestionReservedLabel},
		{"hidden characters", questionBlock(t, ask("核\u200b准", "乙")), fleetQuestionReservedLabel},
		{"two commands", questionBlock(t, ask("核准並合併", "乙")), fleetQuestionReservedLabel},
		{"mentions a command", questionBlock(t, ask("合併兩個輔助函式", "Retry with a longer timeout")), ""},
	}
	for _, c := range cases {
		q, ok := parseFleetQuestion(c.text, fleetQuestionConfig{})
		if !ok || q.Fallback != c.want {
			t.Errorf("%s: fallback = %q (block %v), want %q", c.name, q.Fallback, ok, c.want)
		}
		if c.want != "" && (len(q.Items) != 0 || q.Intro == "") {
			t.Errorf("%s: a refused block must be all text: %+v", c.name, q)
		}
	}
	// A refused block still says what was asked, in words.
	q, _ = parseFleetQuestion(questionBlock(t, ask("1", "2", "3", "4", "5", "第六個")), fleetQuestionConfig{})
	if !strings.Contains(q.Intro, "說明") || !strings.Contains(q.Intro, "- 第六個") || strings.Contains(q.Intro, "{") {
		t.Errorf("fallback text = %q", q.Intro)
	}
	if q, _ := parseFleetQuestion(questionBlock(t, ask("1", "2", "3")), fleetQuestionConfig{MaxOptions: 2}); q.Fallback != fleetQuestionTooManyOptions {
		t.Errorf("configured limit: fallback = %q", q.Fallback)
	}
}

func TestFleetNoLinks(t *testing.T) {
	got := fleetNoLinks("跑 /merge 或看 evil.com、@bot")
	if strings.Contains(got, "/merge") || strings.Contains(got, "evil.com") || strings.Contains(got, "@bot") {
		t.Errorf("still pressable: %q", got)
	}
	if strings.ReplaceAll(got, "\u2060", "") != "跑 /merge 或看 evil.com、@bot" {
		t.Errorf("text changed: %q", got)
	}
}

// ask runs a task up to the point where its agent asked text, and returns
// the prompt sent about it.
func (e *notifyEnv) ask(text string) (fleet.Task, fakeCardMessage) {
	e.t.Helper()
	task := e.dispatch("/ship pick an approach")
	e.walk(task.ID, "", fleet.StatusRunning)
	if _, err := e.svc.Store.AppendEvent(context.Background(), task.ID, fleet.EventAgentText, map[string]string{"text": text}); err != nil {
		e.t.Fatal(err)
	}
	task = e.walk(task.ID, reasonAgentWaiting, fleet.StatusNeedsDecision)
	sent := e.notify()
	if len(sent) != 1 {
		e.t.Fatalf("sent %d message(s), want one prompt", len(sent))
	}
	return task, sent[0]
}

func (e *notifyEnv) question(task fleet.Task) fleetQuestion {
	e.t.Helper()
	q, ok, err := e.svc.PendingQuestion(context.Background(), task)
	if err != nil || !ok {
		e.t.Fatalf("PendingQuestion = %v, %v", ok, err)
	}
	return q
}

// replies returns the texts the task's agent was successfully sent.
func (e *notifyEnv) replies(taskID string) int {
	e.t.Helper()
	audit, err := e.svc.Commander.Audit(context.Background(), fleet.AuditFilter{TaskID: taskID})
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, entry := range audit {
		if entry.Command == fleet.CmdReply && entry.OK {
			n++
		}
	}
	return n
}

type recordedAnswer struct {
	QuestionID string              `json:"question_id"`
	Actor      string              `json:"actor"`
	Via        string              `json:"via"`
	Items      []fleetAnsweredItem `json:"items"`
	Note       string              `json:"note"`
}

func (e *notifyEnv) recorded(taskID string) []recordedAnswer {
	e.t.Helper()
	events, err := e.svc.Store.ListEvents(context.Background(), taskID, 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []recordedAnswer
	for _, ev := range events {
		if ev.Type == fleetEventQuestionAnswered {
			var a recordedAnswer
			if err := json.Unmarshal(ev.Payload, &a); err != nil {
				e.t.Fatal(err)
			}
			out = append(out, a)
		}
	}
	return out
}

func TestFleetQuestionOnTelegram(t *testing.T) {
	e := newNotifyTestEnv(t)
	task, prompt := e.ask(twoQuestions)
	q := e.question(task)
	act := func(kind string, question, option int) string {
		action, _, _ := parseFleetCallback(fleetQuestionAction{kind, q.ID, question, option}.data(task.ID))
		return action
	}
	for _, want := range []string{"做完了，有兩件事要確認。", "1A. 不支援", "附上 dashboard 連結", "2B. 要做，加二次確認", "fleet_question_recommended"} {
		if !strings.Contains(prompt.Text, want) {
			t.Errorf("prompt misses %q:\n%s", want, prompt.Text)
		}
	}
	if strings.Contains(prompt.Text, "{\"questions\"") {
		t.Errorf("prompt shows the raw block:\n%s", prompt.Text)
	}
	// The options lead to question actions only; the one command offered is
	// the same way out as for any question.
	for _, data := range buttonData(prompt.Buttons) {
		if len(data) > telegramCallbackDataLimit {
			t.Errorf("callback data %q is too long", data)
		}
		action, _, _ := parseFleetCallback(data)
		if _, ok := parseFleetQuestionAction(action); !ok && action != fleetActPromptDiscard {
			t.Errorf("unexpected button %q", data)
		}
	}

	if got := e.press(act(fleetActQuestionSend, 0, 0), task.ID); got != "fleet_question_cb_incomplete" || e.replies(task.ID) != 0 {
		t.Fatalf("sending nothing: %q, %d replies", got, e.replies(task.ID))
	}
	e.press(act(fleetActQuestionPick, 1, 2), task.ID)
	e.press(act(fleetActQuestionPick, 1, 1), task.ID) // changed my mind
	if got := e.msgr.lastEdit(t).Text; !strings.Contains(got, "☑️ 1A") || strings.Contains(got, "☑️ 1B") {
		t.Errorf("the choice is not shown:\n%s", got)
	}
	// The second question is answered in words.
	e.press(act(fleetActQuestionText, 2, 0), task.ID)
	if !e.bot.fleetHandleReply(e.key, 42, prompt.MessageID, "之後再說") {
		t.Fatal("the typed answer was not taken")
	}
	if e.replies(task.ID) != 0 {
		t.Fatal("a typed answer to one question must not send the rest")
	}
	e.press(act(fleetActQuestionSend, 0, 0), task.ID)
	if n := e.replies(task.ID); n != 1 {
		t.Fatalf("%d replies, want 1", n)
	}
	if last := e.msgr.lastEdit(t); len(last.Buttons) != 0 || !strings.Contains(last.Text, "fleet_question_state_sent") {
		t.Errorf("the sent message = %+v", last)
	}

	got := e.recorded(task.ID)
	if len(got) != 1 || got[0].QuestionID != q.ID || got[0].Actor != "42" || got[0].Via != "telegram" || len(got[0].Items) != 2 {
		t.Fatalf("recorded = %+v", got)
	}
	if a, b := got[0].Items[0], got[0].Items[1]; a.Question != "Telegram 要不要直接決定項目？" || a.Selected != "不支援" || len(a.Options) != 2 || b.Selected != "" || b.Text != "之後再說" {
		t.Errorf("recorded items = %+v", got[0].Items)
	}

	// Pressing again, or replying to the message again, sends nothing.
	e.press(act(fleetActQuestionSend, 0, 0), task.ID)
	e.press(act(fleetActQuestionPick, 1, 2), task.ID)
	e.bot.fleetHandleReply(e.key, 42, prompt.MessageID, "再送一次")
	if n := e.replies(task.ID); n != 1 || len(e.recorded(task.ID)) != 1 {
		t.Fatalf("after repeats: %d replies, %d records", n, len(e.recorded(task.ID)))
	}
}

func TestFleetSingleQuestionSendsOnPress(t *testing.T) {
	e := newNotifyTestEnv(t)
	task, prompt := e.ask(oneQuestion)
	q := e.question(task)
	e.press("qt."+q.ID+".1", task.ID)
	e.bot.fleetHandleReply(e.key, 42, prompt.MessageID, "但要保留舊介面")
	e.press("qa."+q.ID+".1.2", task.ID)
	got := e.recorded(task.ID)
	if e.replies(task.ID) != 1 || len(got) != 1 || got[0].Items[0].Selected != "方案二" || got[0].Items[0].Text != "但要保留舊介面" {
		t.Fatalf("replies %d, recorded %+v", e.replies(task.ID), got)
	}
}

func TestFleetQuestionAnsweredByPlainReply(t *testing.T) {
	e := newNotifyTestEnv(t)
	task, prompt := e.ask(twoQuestions)
	if !e.bot.fleetHandleReply(e.key, 42, prompt.MessageID, "兩個都接受") {
		t.Fatal("the reply was not taken")
	}
	got := e.recorded(task.ID)
	if e.replies(task.ID) != 1 || len(got) != 1 || got[0].Note != "兩個都接受" {
		t.Fatalf("replies %d, recorded %+v", e.replies(task.ID), got)
	}
	audit, _ := e.svc.Commander.Audit(context.Background(), fleet.AuditFilter{TaskID: task.ID})
	if audit[0].Detail != "兩個都接受" {
		t.Errorf("the agent should get the text as typed, got %q", audit[0].Detail)
	}
}

func TestFleetQuestionExpires(t *testing.T) {
	e := newNotifyTestEnv(t)
	ctx := context.Background()
	task, prompt := e.ask(oneQuestion)
	old := e.question(task)
	// The task went on and asked something else.
	e.walk(task.ID, "", fleet.StatusRunning)
	if _, err := e.svc.Store.AppendEvent(ctx, task.ID, fleet.EventAgentText, map[string]string{"text": twoQuestions}); err != nil {
		t.Fatal(err)
	}
	e.walk(task.ID, reasonAgentWaiting, fleet.StatusNeedsDecision)

	e.press("qa."+old.ID+".1.1", task.ID)
	e.bot.fleetHandleReply(e.key, 42, prompt.MessageID, "方案一")
	if n := e.replies(task.ID); n != 0 {
		t.Fatalf("an outdated message sent %d replies", n)
	}
	if last := e.msgr.lastEdit(t); last.MessageID != prompt.MessageID || len(last.Buttons) != 0 || !strings.Contains(last.Text, "fleet_question_state_closed") {
		t.Errorf("the outdated message = %+v", last)
	}
	// Nor does the service take it from anywhere else, or once the task no
	// longer waits.
	set := fleetAnswerSet{QuestionID: old.ID, Answers: []fleetAnswer{{Option: 1}}}
	if _, err := e.svc.AnswerQuestion(ctx, fleetActor(42), task.ID, set); !errors.Is(err, errFleetQuestionStale) {
		t.Errorf("outdated question: %v", err)
	}
	current := e.question(mustTask(t, e, task.ID))
	e.walk(task.ID, "", fleet.StatusReviewReady)
	set = fleetAnswerSet{QuestionID: current.ID, Note: "ok"}
	if _, err := e.svc.AnswerQuestion(ctx, fleetActor(42), task.ID, set); !errors.Is(err, errFleetQuestionStale) {
		t.Errorf("task not waiting: %v", err)
	}
}

func mustTask(t *testing.T, e *notifyEnv, id string) fleet.Task {
	t.Helper()
	task, err := e.svc.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestFleetQuestionFallsBackToText(t *testing.T) {
	e := newNotifyTestEnv(t)
	task, prompt := e.ask(questionBlock(t, fleetQuestionItem{Question: "要合併嗎？", Options: []fleetQuestionOption{{Label: "合併"}, {Label: "先等等"}}}))
	if got := buttonData(prompt.Buttons); len(got) != 1 || got[0] != "fleet:pdiscard:"+task.ID {
		t.Errorf("buttons = %v", got)
	}
	for _, want := range []string{"要合併嗎？", "- 先等等", "fleet_question_why_reserved_label"} {
		if !strings.Contains(prompt.Text, want) {
			t.Errorf("prompt misses %q:\n%s", want, prompt.Text)
		}
	}
	e.bot.fleetHandleReply(e.key, 42, prompt.MessageID, "先等等")
	if e.replies(task.ID) != 1 {
		t.Error("a refused block must still be answerable in words")
	}
}

func TestFleetQuestionMessageFitsTelegram(t *testing.T) {
	e := newNotifyTestEnv(t)
	var items []fleetQuestionItem
	for range 4 {
		item := fleetQuestionItem{Question: strings.Repeat("問", 100)}
		for _, l := range []string{"一", "二", "三", "四", "五"} {
			item.Options = append(item.Options, fleetQuestionOption{Label: l + strings.Repeat("標", 29), Description: strings.Repeat("說", 50)})
		}
		items = append(items, item)
	}
	_, prompt := e.ask(strings.Repeat("🙂前言", 2000) + questionBlock(t, items...))
	if n := telegramTextLen(prompt.Text); n > telegramTextLimit {
		t.Errorf("message is %d units long", n)
	}
	if !strings.Contains(prompt.Text, "4E. 五") {
		t.Error("the last option is missing from the text")
	}
	if first := prompt.Buttons[0]; len(first) != 5 || first[0].Text != "1A" {
		t.Errorf("many options should get short buttons, got %+v", first)
	}
}

func TestFleetQuestionInShipGoalsOnly(t *testing.T) {
	e := newNotifyTestEnv(t)
	if task := e.dispatch("/ship fix it"); !strings.Contains(task.Goal, fleetQuestionFence) {
		t.Errorf("ship goal = %q", task.Goal)
	}
	if got := (fleetQuestionConfig{}).shipGoal(fleet.ShapeScout, "look"); got != "look" {
		t.Errorf("scout goal = %q", got)
	}
}

func decodeInto(t *testing.T, from map[string]any, to any) {
	t.Helper()
	raw, err := json.Marshal(from)
	if err == nil {
		err = json.Unmarshal(raw, to)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestFleetQuestionOverHTTP(t *testing.T) {
	e := newWebFleetEnv(t)
	task, _ := e.ask(twoQuestions)
	q := e.question(task)
	path := "/api/fleet/tasks/" + task.ID

	var got struct {
		Question struct {
			ID    string `json:"id"`
			Intro string `json:"intro"`
			Items []struct {
				Options []struct {
					Label       string `json:"label"`
					Recommended bool   `json:"recommended"`
				} `json:"options"`
			} `json:"items"`
		} `json:"question"`
	}
	post := func(body string, want int, out any) {
		t.Helper()
		status, reply := e.call(http.MethodPost, path+"/reply", body, true)
		if status != want {
			t.Fatalf("reply %s: status %d, want %d: %v", body, status, want, reply)
		}
		decodeInto(t, reply, out)
	}
	decodeInto(t, e.get(path), &got)
	if got.Question.ID != q.ID || len(got.Question.Items) != 2 || got.Question.Items[0].Options[0].Label != "不支援" || !got.Question.Items[0].Options[0].Recommended {
		t.Fatalf("question over HTTP = %+v", got.Question)
	}

	var refused struct {
		Code string `json:"code"`
	}
	body := func(id, answers string) string {
		return `{"question_id": "` + id + `", "answers": [` + answers + `]}`
	}
	post(body(q.ID, `{"option": 1}`), http.StatusBadRequest, &refused)
	if refused.Code != "answer_incomplete" {
		t.Errorf("incomplete: code %q", refused.Code)
	}
	post(body(q.ID, `{"option": 3}, {"option": 1}`), http.StatusBadRequest, &refused)
	post(body("1", `{"option": 1}, {"option": 1}`), http.StatusConflict, &refused)
	if refused.Code != "question_stale" {
		t.Errorf("stale: code %q", refused.Code)
	}
	if e.replies(task.ID) != 0 {
		t.Fatal("a refused answer was sent")
	}
	post(body(q.ID, `{"option": 1}, {"option": 2, "text": "要有確認"}`), http.StatusOK, &struct{}{})
	rec := e.recorded(task.ID)
	if e.replies(task.ID) != 1 || len(rec) != 1 || rec[0].Via != "web" || rec[0].Items[1].Selected != "要做，加二次確認" || rec[0].Items[1].Text != "要有確認" {
		t.Fatalf("recorded = %+v", rec)
	}
}

func TestFleetQuestionTextsInBothLanguages(t *testing.T) {
	m := issueBundledMessages()
	for _, why := range []string{fleetQuestionBadFormat, fleetQuestionTooManyQuestions, fleetQuestionTooManyOptions, fleetQuestionTextTooLong, fleetQuestionReservedLabel, fleetQuestionHasLink} {
		for lang := range m.GetAvailableLanguages() {
			if key := "fleet_question_why_" + why; m.GetMessage(lang, key, nil) == key {
				t.Errorf("%s has no %s", lang, key)
			}
		}
	}
	for key := range m.languages["en"].Messages {
		if _, ok := m.languages["zh-TW"].Messages[key]; strings.HasPrefix(key, "fleet_question_") && !ok {
			t.Errorf("zh-TW has no %s", key)
		}
	}
}
