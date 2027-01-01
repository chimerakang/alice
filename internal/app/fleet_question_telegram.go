package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/chimerakang/alice-core/fleet"
)

// A question with options on Telegram. One message carries all of its
// questions; choosing redraws the message, and the answers leave together. A
// message with a single question sends as soon as an option is pressed.

// Actions of a question's buttons. In callback data the question's ID
// follows, then where it applies the question and the option, both counted
// from 1: "fleet:qa.<question ID>.<question>.<option>:<task ID>".
const (
	fleetActQuestionPick = "qa" // choose an option
	fleetActQuestionText = "qt" // answer one question in words
	fleetActQuestionSend = "qs" // send the answers
)

const (
	// telegramTextLimit is Telegram's cap on a message's text, in UTF-16
	// code units.
	telegramTextLimit = 4096
	// fleetQuestionIntroMax is the most of the agent's own text shown above
	// its questions.
	fleetQuestionIntroMax = 1200
	// fleetQuestionButtonLabel is how much of an option's label its button
	// shows; the message has all of it.
	fleetQuestionButtonLabel = 28
	// fleetQuestionFullRows is the most options that get a row each. Above
	// it, the buttons carry only the option's mark, a row per question.
	fleetQuestionFullRows = 8
	// fleetQuestionNoteShown is how much of a typed answer the message
	// repeats.
	fleetQuestionNoteShown = 80
)

type fleetQuestionAction struct {
	Kind       string
	QuestionID string
	Question   int
	Option     int
}

func (a fleetQuestionAction) data(taskID string) string {
	action := a.Kind + "." + a.QuestionID
	if a.Question > 0 {
		action += "." + strconv.Itoa(a.Question)
	}
	if a.Option > 0 {
		action += "." + strconv.Itoa(a.Option)
	}
	return fleetCallbackData(action, taskID)
}

// parseFleetQuestionAction reads the action part of callback data.
func parseFleetQuestionAction(action string) (fleetQuestionAction, bool) {
	parts := strings.Split(action, ".")
	want := map[string]int{fleetActQuestionPick: 4, fleetActQuestionText: 3, fleetActQuestionSend: 2}[parts[0]]
	if want == 0 || len(parts) != want || parts[1] == "" {
		return fleetQuestionAction{}, false
	}
	out := fleetQuestionAction{Kind: parts[0], QuestionID: parts[1]}
	for i, dst := range []*int{&out.Question, &out.Option} {
		if i+2 >= len(parts) {
			break
		}
		n, err := strconv.Atoi(parts[i+2])
		if err != nil || n < 1 {
			return fleetQuestionAction{}, false
		}
		*dst = n
	}
	return out, true
}

// fleetQuestionPrompt is a message that shows a question with options, and
// what has been chosen in it so far.
type fleetQuestionPrompt struct {
	Key        chatKey
	MessageID  int
	TaskID     string
	QuestionID string
	Answers    []fleetAnswer
	// Typing is the question, counted from 1, that the next typed reply
	// answers; 0 when a reply answers the message as a whole.
	Typing int
}

func (p *fleetQuestionPrompt) answer(question int) *fleetAnswer {
	for len(p.Answers) < question {
		p.Answers = append(p.Answers, fleetAnswer{})
	}
	return &p.Answers[question-1]
}

const fleetQuestionPromptsTable = `CREATE TABLE IF NOT EXISTS alice_fleet_question_prompts (
	chat_id     INTEGER NOT NULL,
	message_id  INTEGER NOT NULL,
	thread_id   INTEGER NOT NULL DEFAULT 0,
	task_id     TEXT NOT NULL,
	question_id TEXT NOT NULL,
	answers     TEXT NOT NULL DEFAULT '[]',
	typing      INTEGER NOT NULL DEFAULT 0,
	created_at  INTEGER NOT NULL,
	PRIMARY KEY (chat_id, message_id)
)`

func (s *fleetCardStore) SaveQuestionPrompt(p fleetQuestionPrompt) error {
	answers, err := json.Marshal(p.Answers)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO alice_fleet_question_prompts
		(chat_id, message_id, thread_id, task_id, question_id, answers, typing, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, message_id) DO UPDATE SET answers = excluded.answers, typing = excluded.typing`,
		p.Key.chatID, p.MessageID, p.Key.threadID, p.TaskID, p.QuestionID, string(answers), p.Typing, time.Now().UnixMilli())
	return err
}

func (s *fleetCardStore) scanQuestionPrompt(where string, args ...any) (p fleetQuestionPrompt, ok bool, err error) {
	var answers string
	err = s.db.QueryRow(`SELECT chat_id, message_id, thread_id, task_id, question_id, answers, typing
		FROM alice_fleet_question_prompts WHERE `+where+` ORDER BY created_at DESC LIMIT 1`, args...).
		Scan(&p.Key.chatID, &p.MessageID, &p.Key.threadID, &p.TaskID, &p.QuestionID, &answers, &p.Typing)
	if errors.Is(err, sql.ErrNoRows) {
		return fleetQuestionPrompt{}, false, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(answers), &p.Answers)
	}
	return p, err == nil, err
}

// QuestionPromptByMessage returns the question shown in a message.
func (s *fleetCardStore) QuestionPromptByMessage(chatID int64, messageID int) (fleetQuestionPrompt, bool, error) {
	return s.scanQuestionPrompt(`chat_id = ? AND message_id = ?`, chatID, messageID)
}

// QuestionPrompt returns the message in a chat that shows a question.
func (s *fleetCardStore) QuestionPrompt(chatID int64, taskID, questionID string) (fleetQuestionPrompt, bool, error) {
	return s.scanQuestionPrompt(`chat_id = ? AND task_id = ? AND question_id = ?`, chatID, taskID, questionID)
}

// How a question's message stands.
const (
	fleetQuestionOpen   = "open"
	fleetQuestionSent   = "sent"   // answered from this message
	fleetQuestionClosed = "closed" // answered elsewhere, or the task moved on
)

// fleetOptionMark names an option in both the text and its button: "B", or
// "2B" when the message has several questions.
func fleetOptionMark(questions, question, option int) string {
	mark := string(rune('A' + option - 1))
	if questions > 1 {
		mark = strconv.Itoa(question) + mark
	}
	return mark
}

// fleetNoLinks keeps Telegram from making anything in an agent's text
// pressable. A domain, a mention, a hashtag and a bot command all need a
// letter or digit right after their ".", "@", "#", "$" or "/"; an invisible
// joiner in between leaves the text looking the same and starts nothing.
func fleetNoLinks(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		b.WriteRune(r)
		if strings.ContainsRune(".@#$/", r) && i+1 < len(runes) && (unicode.IsLetter(runes[i+1]) || unicode.IsDigit(runes[i+1])) {
			b.WriteRune('\u2060')
		}
	}
	return b.String()
}

// fleetClipMiddle shortens s by dropping its middle: an agent explains
// first and asks last, and both ends matter.
func fleetClipMiddle(s string, head, tail int) string {
	runes := []rune(s)
	if len(runes) <= head+tail {
		return s
	}
	return strings.TrimSpace(string(runes[:head])) + "\n…\n" + strings.TrimSpace(string(runes[len(runes)-tail:]))
}

func telegramTextLen(s string) int { return len(utf16.Encode([]rune(s))) }

// renderQuestion builds the message of a question with options as it stands.
func (n *fleetNotices) renderQuestion(ctx context.Context, task fleet.Task, q fleetQuestion, p fleetQuestionPrompt, state string) (string, [][]fleetButton) {
	loc := func(k string, vars map[string]string) string { return n.Localize(p.Key.chatID, k, vars) }

	var head strings.Builder
	fmt.Fprintf(&head, "%s %s · %s · %s\n", fleetWakeEmoji[fleet.WakeQuestion], loc("fleet_wake_"+string(fleet.WakeQuestion), nil),
		n.projectName(ctx, task.ProjectID), task.ID)
	head.WriteString(fleetGoalLine(task))

	var body strings.Builder
	if state == fleetQuestionOpen {
		body.WriteString("\n\n" + loc("fleet_question_from_agent", nil))
	}
	for i, item := range q.Items {
		answer := *p.answer(i + 1)
		body.WriteString("\n\n")
		if len(q.Items) > 1 {
			fmt.Fprintf(&body, "%d. ", i+1)
		}
		body.WriteString(fleetNoLinks(item.Question))
		for j, o := range item.Options {
			bullet := "▫️"
			if answer.Option == j+1 {
				bullet = "☑️"
			}
			fmt.Fprintf(&body, "\n%s %s. %s", bullet, fleetOptionMark(len(q.Items), i+1, j+1), fleetNoLinks(o.Label))
			if o.Recommended {
				body.WriteString(" ⭐ " + loc("fleet_question_recommended", nil))
			}
			if o.Description != "" {
				body.WriteString(" — " + fleetNoLinks(o.Description))
			}
		}
		if answer.Text != "" {
			body.WriteString("\n✍️ " + fleetClip(firstLineOf(answer.Text), fleetQuestionNoteShown))
		}
	}
	switch {
	case state != fleetQuestionOpen:
		body.WriteString("\n\n" + loc("fleet_question_state_"+state, nil))
	case p.Typing > 0:
		body.WriteString("\n\n" + loc("fleet_question_typing", map[string]string{"{n}": strconv.Itoa(p.Typing)}))
	case len(q.Items) == 1:
		body.WriteString("\n\n" + loc("fleet_question_hint_one", nil))
	default:
		body.WriteString("\n\n" + loc("fleet_question_hint_many", nil))
	}

	text := head.String()
	room := telegramTextLimit - telegramTextLen(text) - telegramTextLen(body.String()) - 16
	// An intro character takes up to two units.
	if room = min(room/2, fleetQuestionIntroMax); q.Intro != "" && room > 40 {
		text += "\n\n💬 " + fleetClipMiddle(q.Intro, room/2, room/2)
	}
	text += body.String()
	if state != fleetQuestionOpen {
		return text, nil
	}
	return text, n.questionButtons(loc, task.ID, q, p)
}

func (n *fleetNotices) questionButtons(loc func(string, map[string]string) string, taskID string, q fleetQuestion, p fleetQuestionPrompt) [][]fleetButton {
	act := func(kind string, question, option int) string {
		return fleetQuestionAction{Kind: kind, QuestionID: q.ID, Question: question, Option: option}.data(taskID)
	}
	options := 0
	for _, item := range q.Items {
		options += len(item.Options)
	}
	var rows [][]fleetButton
	var write []fleetButton
	typed := false
	for i, item := range q.Items {
		answer := *p.answer(i + 1)
		typed = typed || answer.Text != ""
		var marks []fleetButton
		for j, o := range item.Options {
			text := fleetOptionMark(len(q.Items), i+1, j+1)
			if options <= fleetQuestionFullRows {
				text += ". " + fleetClip(o.Label, fleetQuestionButtonLabel)
			}
			if o.Recommended {
				text += " ⭐"
			}
			if answer.Option == j+1 {
				text = "☑️ " + text
			}
			button := fleetButton{Text: text, Data: act(fleetActQuestionPick, i+1, j+1)}
			if options <= fleetQuestionFullRows {
				rows = append(rows, []fleetButton{button})
			} else {
				marks = append(marks, button)
			}
		}
		if len(marks) > 0 {
			rows = append(rows, marks)
		}
		label := loc("fleet_question_btn_text", nil)
		if len(q.Items) > 1 {
			label = loc("fleet_question_btn_text_n", map[string]string{"{n}": strconv.Itoa(i + 1)})
		}
		write = append(write, fleetButton{Text: label, Data: act(fleetActQuestionText, i+1, 0)})
	}
	for len(write) > 0 {
		k := min(len(write), 4)
		rows, write = append(rows, write[:k]), write[k:]
	}
	if len(q.Items) > 1 || typed {
		rows = append(rows, []fleetButton{{Text: loc("fleet_question_btn_send", nil), Data: act(fleetActQuestionSend, 0, 0)}})
	}
	last := []fleetButton{{Text: loc("fleet_btn_discard", nil), Data: fleetCallbackData(fleetActPromptDiscard, taskID)}}
	if url := n.detailsURL(taskID); url != "" {
		last = append(last, fleetButton{Text: loc("fleet_btn_details", nil), URL: url})
	}
	return append(rows, last)
}

// deliverQuestion sends a question with options.
func (n *fleetNotices) deliverQuestion(ctx context.Context, key chatKey, task fleet.Task, q fleetQuestion, reason string) error {
	prompt := fleetQuestionPrompt{Key: key, TaskID: task.ID, QuestionID: q.ID}
	text, buttons := n.renderQuestion(ctx, task, q, prompt, fleetQuestionOpen)
	messageID, err := n.Messenger.SendCard(key, text, buttons)
	if err != nil {
		return err
	}
	prompt.MessageID = messageID
	if err := n.Store.SaveQuestionPrompt(prompt); err != nil {
		log.Printf("[fleet] remember question of task %s: %v", task.ID, err)
	}
	if err := n.Store.SavePrompt(fleetPrompt{Key: key, MessageID: messageID, TaskID: task.ID, Reason: reason}); err != nil {
		log.Printf("[fleet] remember prompt for task %s: %v", task.ID, err)
	}
	return nil
}

// redrawQuestion brings a question's message up to date.
func (n *fleetNotices) redrawQuestion(ctx context.Context, task fleet.Task, q fleetQuestion, p fleetQuestionPrompt, state string) {
	text, buttons := n.renderQuestion(ctx, task, q, p, state)
	if err := n.Messenger.EditCard(p.Key, p.MessageID, text, buttons); err != nil {
		log.Printf("[fleet] edit question of task %s: %v", task.ID, err)
	}
}

// openQuestion returns the question a message shows if the task still waits
// on it. Otherwise it takes the message's buttons away and reports false.
func (n *fleetNotices) openQuestion(ctx context.Context, p fleetQuestionPrompt) (fleet.Task, fleetQuestion, bool, error) {
	task, err := n.Fleet.Store.GetTask(ctx, p.TaskID)
	if err != nil {
		return task, fleetQuestion{}, false, err
	}
	q, ok, err := n.Fleet.PendingQuestion(ctx, task)
	if err != nil {
		return task, q, false, err
	}
	if ok && q.ID == p.QuestionID && q.Fallback == "" {
		return task, q, true, nil
	}
	n.closeQuestion(ctx, task, p)
	return task, q, false, nil
}

func (n *fleetNotices) closeQuestion(ctx context.Context, task fleet.Task, p fleetQuestionPrompt) {
	if old, ok := n.Fleet.questionByID(ctx, p.TaskID, p.QuestionID); ok {
		n.redrawQuestion(ctx, task, old, p, fleetQuestionClosed)
	}
}

// sendAnswers sends what has been chosen in a message, with a note on all of
// it when there is one.
func (n *fleetNotices) sendAnswers(ctx context.Context, actor fleet.Actor, task fleet.Task, q fleetQuestion, p fleetQuestionPrompt, note string) error {
	_, err := n.Fleet.AnswerQuestion(ctx, actor, p.TaskID, fleetAnswerSet{QuestionID: p.QuestionID, Answers: p.Answers, Note: note})
	switch {
	case errors.Is(err, errFleetQuestionStale):
		n.closeQuestion(ctx, task, p)
		return err
	case err != nil:
		return err
	}
	p.Typing = 0
	if err := n.Store.SaveQuestionPrompt(p); err != nil {
		log.Printf("[fleet] remember answers for task %s: %v", p.TaskID, err)
	}
	n.redrawQuestion(ctx, task, q, p, fleetQuestionSent)
	return nil
}

// pressQuestion handles a press on a question's button. It returns the i18n
// key of the answer to show, with its variables.
func (n *fleetNotices) pressQuestion(ctx context.Context, chatID int64, actor fleet.Actor, taskID string, act fleetQuestionAction) (string, map[string]string, error) {
	n.questionMu.Lock()
	defer n.questionMu.Unlock()
	prompt, ok, err := n.Store.QuestionPrompt(chatID, taskID, act.QuestionID)
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return "fleet_cb_unknown", nil, nil
	}
	task, q, open, err := n.openQuestion(ctx, prompt)
	if err != nil {
		return "", nil, err
	}
	if !open {
		return "fleet_question_cb_stale", nil, nil
	}
	if act.Question > len(q.Items) || (act.Question > 0 && act.Option > len(q.Items[act.Question-1].Options)) {
		return "fleet_cb_unknown", nil, nil
	}

	send := act.Kind == fleetActQuestionSend
	reply := "fleet_question_cb_picked"
	vars := map[string]string{"{n}": strconv.Itoa(act.Question)}
	switch act.Kind {
	case fleetActQuestionPick:
		answer := prompt.answer(act.Question)
		if len(q.Items) == 1 {
			answer.Option, send = act.Option, true
			break
		}
		// The chosen option pressed again is a change of mind.
		if answer.Option == act.Option {
			answer.Option, reply = 0, "fleet_question_cb_cleared"
		} else {
			answer.Option = act.Option
		}
	case fleetActQuestionText:
		if prompt.Typing == act.Question {
			prompt.Typing, reply = 0, "fleet_question_cb_typing_off"
		} else {
			prompt.Typing, reply = act.Question, "fleet_question_typing"
		}
	}
	if send {
		for i := range q.Items {
			if prompt.answer(i + 1).empty() {
				return "fleet_question_cb_incomplete", map[string]string{"{n}": strconv.Itoa(i + 1)}, nil
			}
		}
		if err := n.sendAnswers(ctx, actor, task, q, prompt, ""); errors.Is(err, errFleetQuestionStale) {
			return "fleet_question_cb_stale", nil, nil
		} else if err != nil {
			return "", nil, err
		}
		return "fleet_question_cb_sent", nil, nil
	}
	if err := n.Store.SaveQuestionPrompt(prompt); err != nil {
		return "", nil, err
	}
	n.redrawQuestion(ctx, task, q, prompt, fleetQuestionOpen)
	return reply, vars, nil
}

// replyToQuestion handles text typed in reply to a question's message: the
// answer to the one question being typed, or else an answer to the message
// as a whole, sent with whatever has been chosen. It returns the i18n key of
// what to tell the owner; handled is false when the message shows no
// question with options.
func (n *fleetNotices) replyToQuestion(ctx context.Context, chatID int64, messageID int, actor fleet.Actor, text string) (msgKey string, vars map[string]string, handled bool, err error) {
	n.questionMu.Lock()
	defer n.questionMu.Unlock()
	prompt, ok, err := n.Store.QuestionPromptByMessage(chatID, messageID)
	if err != nil || !ok {
		return "", nil, false, err
	}
	task, q, open, err := n.openQuestion(ctx, prompt)
	if err != nil {
		return "", nil, true, err
	}
	if !open {
		return "fleet_question_cb_stale", nil, true, nil
	}
	if at := prompt.Typing; at > 0 && at <= len(q.Items) {
		prompt.answer(at).Text, prompt.Typing = text, 0
		if err := n.Store.SaveQuestionPrompt(prompt); err != nil {
			return "", nil, true, err
		}
		n.redrawQuestion(ctx, task, q, prompt, fleetQuestionOpen)
		return "fleet_question_text_saved", map[string]string{"{n}": strconv.Itoa(at)}, true, nil
	}
	if err := n.sendAnswers(ctx, actor, task, q, prompt, text); errors.Is(err, errFleetQuestionStale) {
		return "fleet_question_cb_stale", nil, true, nil
	} else if err != nil {
		return "", nil, true, err
	}
	return "fleet_reply_sent", map[string]string{"{id}": prompt.TaskID}, true, nil
}
