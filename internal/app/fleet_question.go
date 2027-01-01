package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/chimerakang/alice-core/fleet"
)

// Questions with options (issue #313).
//
// An agent that needs the owner to choose may add a fleet-question block to
// its final message. The block is parsed here, once, and both Telegram and
// the dashboard draw the result, so they offer the same options. Choosing an
// option only ever produces reply text for the agent: it reaches no other
// command. What the block says comes from the agent and is not trusted; a
// block that breaks the rules is shown as plain text, with the reason.

// fleetReasonAgentWaiting is the status reason alice-core gives a task whose
// agent stopped to ask something.
const fleetReasonAgentWaiting = "agent is waiting for an answer"

// fleetEventQuestionAnswered records what was asked and what was answered.
const fleetEventQuestionAnswered = "question.answered"

// fleetQuestionFence opens a question block. alice-core decides from the
// wording of the final message whether the agent is waiting for an answer;
// "which option" is wording it recognises, so a message with this line always
// stops the task, whatever language the question is in.
const fleetQuestionFence = "```fleet-question which option"

// Why a question block is shown as plain text instead of as options. Each is
// also the end of an i18n key, here and in the dashboard.
const (
	fleetQuestionBadFormat        = "invalid_format"
	fleetQuestionTooManyQuestions = "too_many_questions"
	fleetQuestionTooManyOptions   = "too_many_options"
	fleetQuestionTextTooLong      = "text_too_long"
	fleetQuestionReservedLabel    = "reserved_label"
	fleetQuestionHasLink          = "contains_link"
)

// fleetQuestionConfig limits what an agent may put in a question block.
// Zero uses the default.
type fleetQuestionConfig struct {
	MaxQuestions int `json:"max_questions"`
	// MaxOptions is per question.
	MaxOptions int `json:"max_options"`
	// The length limits count characters.
	MaxQuestionChars    int `json:"max_question_chars"`
	MaxLabelChars       int `json:"max_label_chars"`
	MaxDescriptionChars int `json:"max_description_chars"`
}

const (
	defaultFleetQuestionMaxQuestions        = 4
	defaultFleetQuestionMaxOptions          = 5
	defaultFleetQuestionMaxQuestionChars    = 200
	defaultFleetQuestionMaxLabelChars       = 40
	defaultFleetQuestionMaxDescriptionChars = 100

	// What one Telegram message can carry, whatever the configuration says:
	// its text holds 4096 characters, and a row of buttons eight.
	fleetQuestionHardQuestions = 10
	fleetQuestionHardOptions   = 8
	fleetQuestionTotalChars    = 2200
)

// withDefaults fills in the limits that are not set.
func (c fleetQuestionConfig) withDefaults() fleetQuestionConfig {
	set := func(v *int, fallback, hard int) {
		if *v <= 0 {
			*v = fallback
		}
		*v = min(*v, hard)
	}
	set(&c.MaxQuestions, defaultFleetQuestionMaxQuestions, fleetQuestionHardQuestions)
	set(&c.MaxOptions, defaultFleetQuestionMaxOptions, fleetQuestionHardOptions)
	set(&c.MaxQuestionChars, defaultFleetQuestionMaxQuestionChars, fleetQuestionTotalChars)
	set(&c.MaxLabelChars, defaultFleetQuestionMaxLabelChars, fleetQuestionTotalChars)
	set(&c.MaxDescriptionChars, defaultFleetQuestionMaxDescriptionChars, fleetQuestionTotalChars)
	return c
}

// instructions tells a ship agent when and how to ask with options.
func (c fleetQuestionConfig) instructions() string {
	c = c.withDefaults()
	return "Asking the owner:\n" +
		"If you cannot go on without a decision only the owner can make, stop and ask in your final message. Do not ask about what you can settle yourself. " +
		"When the answer is a choice between a few alternatives you can already name, add one fenced block after your explanation, so the owner can pick instead of typing:\n\n" +
		fleetQuestionFence + "\n" +
		"{\"questions\": [\n" +
		"  {\"question\": \"<one decision, in one sentence>\", \"options\": [\n" +
		"    {\"label\": \"<short answer>\", \"description\": \"<what choosing it means>\", \"recommended\": true},\n" +
		"    {\"label\": \"<another answer>\", \"description\": \"<what choosing it means>\"}]}\n" +
		"]}\n```\n\n" +
		fmt.Sprintf("Copy the opening line exactly. At most %d questions; each has 2 to %d options that exclude one another, or an empty options list if only that one is open-ended. "+
			"Mark at most one option per question as recommended. Limits in characters: question %d, label %d, description %d, all together %d. ",
			c.MaxQuestions, c.MaxOptions, c.MaxQuestionChars, c.MaxLabelChars, c.MaxDescriptionChars, fleetQuestionTotalChars) +
		"Plain text only: no links, and no label that reads like a Fleet command (approve, merge, discard, retry, cancel). A block that breaks these rules is shown as plain text. " +
		"The owner can always answer in their own words or add a note, so do not add an \"other\" option. " +
		"When the question is open-ended (you need a name, a value, an explanation), ask in plain text without the block."
}

// shipGoal adds the instructions to a ship task's goal. A scout reports and
// does not ask.
func (c fleetQuestionConfig) shipGoal(shape fleet.Shape, goal string) string {
	if (shape == "" || shape == fleet.ShapeShip) && strings.TrimSpace(goal) != "" {
		return goal + "\n\n" + c.instructions()
	}
	return goal
}

type fleetQuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Recommended bool   `json:"recommended,omitempty"`
}

type fleetQuestionItem struct {
	Question string                `json:"question"`
	Options  []fleetQuestionOption `json:"options"`
}

// fleetQuestion is one message in which an agent asked with a question block.
type fleetQuestion struct {
	// ID is the event in which the agent asked. A later question of the same
	// task has another ID, which is how an outdated answer is told apart.
	ID string
	// Intro is what the agent wrote around the block. When the block was
	// refused it also holds the block's content as readable text.
	Intro string
	// Items is empty when the block was refused.
	Items []fleetQuestionItem
	// Fallback is why the block was refused, or "".
	Fallback string
}

var (
	// An unclosed block (a message cut short) still counts as a block, so it
	// is reported rather than passed over.
	fleetQuestionBlockRe = regexp.MustCompile("(?s)```fleet-question[^\\n]*(?:\\n(.*?))?(?:```|\\z)")
	fleetQuestionLinkRe  = regexp.MustCompile(`(?i)[a-z][a-z0-9+.\-]*://|\bwww\.|\b(?:mailto|tel|javascript):|\]\(|<a\s|\bt\.me/`)
)

// parseFleetQuestion reads the question block of an agent's message. ok is
// false when the message has none, which is a question asked in plain text.
func parseFleetQuestion(text string, limits fleetQuestionConfig) (q fleetQuestion, ok bool) {
	blocks := fleetQuestionBlockRe.FindAllStringSubmatch(text, -1)
	if len(blocks) == 0 {
		return fleetQuestion{}, false
	}
	var body struct {
		Questions []fleetQuestionItem `json:"questions"`
	}
	readable := len(blocks) == 1 && json.Unmarshal([]byte(blocks[0][1]), &body) == nil && len(body.Questions) > 0
	if !readable {
		return fleetQuestion{Intro: strings.TrimSpace(text), Fallback: fleetQuestionBadFormat}, true
	}
	for i := range body.Questions {
		item := &body.Questions[i]
		item.Question = fleetQuestionClean(item.Question)
		for j := range item.Options {
			item.Options[j].Label = fleetQuestionClean(item.Options[j].Label)
			item.Options[j].Description = fleetQuestionClean(item.Options[j].Description)
		}
	}
	around := fleetQuestionBlockRe.ReplaceAllLiteralString(text, "")
	if why := checkFleetQuestion(body.Questions, limits.withDefaults()); why != "" {
		return fleetQuestion{
			Intro:    strings.TrimSpace(strings.TrimSpace(around) + "\n\n" + fleetQuestionPlain(body.Questions)),
			Fallback: why,
		}, true
	}
	return fleetQuestion{Intro: strings.TrimSpace(around), Items: body.Questions}, true
}

// fleetQuestionClean puts text on one line and drops the characters that
// show nothing or change the direction of what follows.
func fleetQuestionClean(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// checkFleetQuestion returns why the questions cannot be offered as options,
// or "". The limits have their defaults filled in.
func checkFleetQuestion(items []fleetQuestionItem, limits fleetQuestionConfig) string {
	if len(items) > limits.MaxQuestions {
		return fleetQuestionTooManyQuestions
	}
	total := 0
	tooLong := func(s string, limit int) bool {
		n := len([]rune(s))
		total += n
		return n > limit
	}
	for _, item := range items {
		switch {
		case item.Question == "" || len(item.Options) == 1:
			return fleetQuestionBadFormat
		case len(item.Options) > limits.MaxOptions:
			return fleetQuestionTooManyOptions
		case tooLong(item.Question, limits.MaxQuestionChars):
			return fleetQuestionTextTooLong
		case fleetQuestionLinkRe.MatchString(item.Question):
			return fleetQuestionHasLink
		}
		seen := map[string]bool{}
		recommended := 0
		for _, o := range item.Options {
			key := strings.ToLower(o.Label)
			if o.Recommended {
				recommended++
			}
			switch {
			case o.Label == "" || seen[key] || recommended > 1:
				return fleetQuestionBadFormat
			case tooLong(o.Label, limits.MaxLabelChars), tooLong(o.Description, limits.MaxDescriptionChars):
				return fleetQuestionTextTooLong
			case fleetQuestionLinkRe.MatchString(o.Label), fleetQuestionLinkRe.MatchString(o.Description):
				return fleetQuestionHasLink
			case fleetLabelIsCommand(o.Label):
				return fleetQuestionReservedLabel
			}
			seen[key] = true
		}
	}
	if total > fleetQuestionTotalChars {
		return fleetQuestionTextTooLong
	}
	return ""
}

// fleetQuestionPlain writes questions out as text.
func fleetQuestionPlain(items []fleetQuestionItem) string {
	var b strings.Builder
	for i, item := range items {
		fmt.Fprintf(&b, "%d. %s\n", i+1, item.Question)
		for _, o := range item.Options {
			b.WriteString("   - " + o.Label)
			if o.Description != "" {
				b.WriteString(": " + o.Description)
			}
			b.WriteString("\n")
		}
	}
	return strings.TrimSpace(b.String())
}

// fleetReservedWords are the names of the fleet's own commands, in every
// bundled language and as they appear on buttons, longest first.
var fleetReservedWords = sync.OnceValue(func() []string {
	m := issueBundledMessages()
	if m == nil {
		return nil
	}
	keys := []string{"fleet_btn_approve_merge", "fleet_btn_discard_confirm"}
	for _, op := range []string{fleetOpCancel, fleetOpRetry, fleetOpApprove, fleetOpMerge, fleetOpPass, fleetOpDiscard, fleetOpFinishEvidence} {
		keys = append(keys, "fleet_op_"+op, "fleet_btn_"+op)
	}
	seen := map[string]bool{}
	var words []string
	for lang := range m.GetAvailableLanguages() {
		for _, key := range keys {
			if word := fleetLabelLetters(m.GetMessage(lang, key, nil)); word != "" && !seen[word] {
				seen[word] = true
				words = append(words, word)
			}
		}
	}
	sort.Slice(words, func(i, j int) bool {
		if len(words[i]) != len(words[j]) {
			return len(words[i]) > len(words[j])
		}
		return words[i] < words[j]
	})
	return words
})

// fleetLabelFillers are words that, next to a command's name, leave a label
// reading as that command.
var fleetLabelFillers = []string{
	"立即", "直接", "現在", "確定", "確認", "任務", "這個", "並", "和", "與", "及", "且",
	"this", "task", "then", "now", "yes", "and", "the", "pr",
}

// fleetLabelLetters keeps what a reader takes in of a label: no emoji, no
// punctuation, no spacing, no case.
func fleetLabelLetters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// fleetLabelIsCommand reports whether a label says nothing but the name of a
// fleet command. "Merge the two helpers" is an answer; "✅ Merge now" is not.
func fleetLabelIsCommand(label string) bool {
	rest := fleetLabelLetters(label)
	if rest == "" {
		return true // only symbols: nothing to tell it from a button's icon
	}
	named := false
	for _, word := range fleetReservedWords() {
		if strings.Contains(rest, word) {
			named = true
			rest = strings.ReplaceAll(rest, word, " ")
		}
	}
	for _, word := range fleetLabelFillers {
		rest = strings.ReplaceAll(rest, word, " ")
	}
	return named && strings.TrimSpace(rest) == ""
}

// fleetVisibleText is an agent's message as a person should read it: a
// question block is replaced by its content in words.
func fleetVisibleText(text string, limits fleetQuestionConfig) string {
	q, ok := parseFleetQuestion(text, limits)
	if !ok {
		return text
	}
	return strings.TrimSpace(q.Intro + "\n\n" + fleetQuestionPlain(q.Items))
}

// ── answering ────────────────────────────────────────────────────────────────

var (
	// errFleetQuestionStale is an answer to a question that is no longer
	// open: it was answered, or the task has moved on.
	errFleetQuestionStale = errors.New("this question is no longer waiting for an answer")
	// errFleetAnswerIncomplete is an answer that leaves a question out.
	errFleetAnswerIncomplete = errors.New("incomplete answer")
	// errFleetAnswerInvalid is an answer that names something not offered.
	errFleetAnswerInvalid = errors.New("invalid answer")
)

// fleetAnswer is the owner's answer to one question.
type fleetAnswer struct {
	// Option is the chosen option, counted from 1; 0 when none was chosen.
	Option int `json:"option,omitempty"`
	// Text is an answer in words, or a note on the chosen option.
	Text string `json:"text,omitempty"`
}

func (a fleetAnswer) empty() bool { return a.Option == 0 && a.Text == "" }

// fleetAnswerSet answers a whole question message at once.
type fleetAnswerSet struct {
	QuestionID string
	// Answers are in the order of the questions; a shorter list leaves the
	// rest unanswered.
	Answers []fleetAnswer
	// Note is text about all of it. With a note, a question may be left
	// without an answer of its own.
	Note string
}

// fleetQuestionFromEvent parses what an agent said in one event.
func (f *FleetService) fleetQuestionFromEvent(ev fleet.Event) (fleetQuestion, bool) {
	var body struct {
		Text string `json:"text"`
	}
	if ev.Type != fleet.EventAgentText || json.Unmarshal(ev.Payload, &body) != nil {
		return fleetQuestion{}, false
	}
	q, ok := parseFleetQuestion(body.Text, f.Config.Questions)
	q.ID = strconv.FormatInt(ev.ID, 10)
	return q, ok
}

// PendingQuestion returns the question block a task is waiting on. ok is
// false for a task that is not waiting for an answer, and for a question
// asked in plain text.
func (f *FleetService) PendingQuestion(ctx context.Context, task fleet.Task) (q fleetQuestion, ok bool, err error) {
	if f.Store == nil || task.Status != fleet.StatusNeedsDecision || task.StatusReason != fleetReasonAgentWaiting {
		return fleetQuestion{}, false, nil
	}
	ev, found, err := f.Store.LastEvent(ctx, task.ID, fleet.EventAgentText)
	if err != nil || !found {
		return fleetQuestion{}, false, err
	}
	q, ok = f.fleetQuestionFromEvent(ev)
	return q, ok, nil
}

// questionByID returns a question a task asked earlier, open or not.
func (f *FleetService) questionByID(ctx context.Context, taskID, id string) (fleetQuestion, bool) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return fleetQuestion{}, false
	}
	events, err := f.Store.ListEvents(ctx, taskID, n-1, 1)
	if err != nil || len(events) == 0 || events[0].ID != n {
		return fleetQuestion{}, false
	}
	return f.fleetQuestionFromEvent(events[0])
}

// AnswerQuestion sends the owner's answers into the task's session as one
// reply and records them. It refuses an answer to a question that is not the
// one the task is waiting on, so a button pressed twice, or on an old
// message, sends nothing.
func (f *FleetService) AnswerQuestion(ctx context.Context, actor fleet.Actor, taskID string, set fleetAnswerSet) (fleet.Task, error) {
	f.replyMu.Lock()
	defer f.replyMu.Unlock()
	task, err := f.Store.GetTask(ctx, taskID)
	if err != nil {
		return task, err
	}
	q, ok, err := f.PendingQuestion(ctx, task)
	if err != nil {
		return task, err
	}
	if !ok || q.ID != set.QuestionID || q.Fallback != "" {
		return task, errFleetQuestionStale
	}
	set, err = checkFleetAnswers(q, set)
	if err != nil {
		return task, err
	}
	task, err = f.Commander.Reply(ctx, actor, fleet.ReplyRequest{TaskID: taskID, Text: fleetAnswerText(q, set)})
	if errors.Is(err, fleet.ErrConflict) || errors.Is(err, fleet.ErrInvalidTransition) {
		// The run that the first answer started has not changed the task's
		// status yet.
		return task, fmt.Errorf("%w: %w", errFleetQuestionStale, err)
	}
	if err != nil {
		return task, err
	}
	f.recordAnswer(ctx, actor, taskID, q, set)
	return task, nil
}

// Reply is Commander.Reply for text the owner typed. When the task is waiting
// on a question with options, the text is recorded as its answer.
func (f *FleetService) Reply(ctx context.Context, actor fleet.Actor, req fleet.ReplyRequest) (fleet.Task, error) {
	f.replyMu.Lock()
	defer f.replyMu.Unlock()
	var q fleetQuestion
	asked := false
	if task, err := f.Store.GetTask(ctx, req.TaskID); err == nil {
		q, asked, _ = f.PendingQuestion(ctx, task)
	}
	task, err := f.Commander.Reply(ctx, actor, req)
	if err == nil && asked && q.Fallback == "" {
		f.recordAnswer(ctx, actor, req.TaskID, q, fleetAnswerSet{QuestionID: q.ID, Note: strings.TrimSpace(req.Text)})
	}
	return task, err
}

// checkFleetAnswers tidies the answers, one per question, and refuses what
// was not offered or not answered.
func checkFleetAnswers(q fleetQuestion, set fleetAnswerSet) (fleetAnswerSet, error) {
	set.Note = strings.TrimSpace(set.Note)
	if len(set.Answers) > len(q.Items) {
		return set, fmt.Errorf("%w: there are %d questions", errFleetAnswerInvalid, len(q.Items))
	}
	answers := make([]fleetAnswer, len(q.Items))
	copy(answers, set.Answers)
	for i := range answers {
		a := &answers[i]
		a.Text = strings.TrimSpace(a.Text)
		if a.Option < 0 || a.Option > len(q.Items[i].Options) {
			return set, fmt.Errorf("%w: question %d has no option %d", errFleetAnswerInvalid, i+1, a.Option)
		}
		if a.empty() && set.Note == "" {
			return set, fmt.Errorf("%w: question %d has no answer", errFleetAnswerIncomplete, i+1)
		}
	}
	set.Answers = answers
	return set, nil
}

// fleetAnswerText is what the agent is told. With nothing but a note, that
// is the note as typed.
func fleetAnswerText(q fleetQuestion, set fleetAnswerSet) string {
	any := false
	for _, a := range set.Answers {
		any = any || !a.empty()
	}
	if !any {
		return set.Note
	}
	var b strings.Builder
	b.WriteString("Answers to your questions:\n")
	for i, item := range q.Items {
		a := set.Answers[i]
		fmt.Fprintf(&b, "\n%d. %s\n", i+1, item.Question)
		switch {
		case a.Option > 0:
			b.WriteString("   Chosen: " + item.Options[a.Option-1].Label + "\n")
			if a.Text != "" {
				b.WriteString("   Note: " + a.Text + "\n")
			}
		case a.Text != "":
			b.WriteString("   Answer: " + a.Text + "\n")
		default:
			b.WriteString("   No separate answer; see the note below.\n")
		}
	}
	if set.Note != "" {
		b.WriteString("\nNote on all of this: " + set.Note + "\n")
	}
	return strings.TrimSpace(b.String())
}

// fleetAnsweredItem is one question as the answer event records it: what was
// asked, what was on offer, and what was said.
type fleetAnsweredItem struct {
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
	Selected string   `json:"selected,omitempty"`
	Text     string   `json:"text,omitempty"`
}

func (f *FleetService) recordAnswer(ctx context.Context, actor fleet.Actor, taskID string, q fleetQuestion, set fleetAnswerSet) {
	items := make([]fleetAnsweredItem, 0, len(q.Items))
	for i, item := range q.Items {
		out := fleetAnsweredItem{Question: item.Question}
		for _, o := range item.Options {
			out.Options = append(out.Options, o.Label)
		}
		if i < len(set.Answers) {
			out.Text = set.Answers[i].Text
			if n := set.Answers[i].Option; n > 0 {
				out.Selected = item.Options[n-1].Label
			}
		}
		items = append(items, out)
	}
	// The reply is on its way; the record must not be lost to a caller that
	// gave up waiting.
	f.recordEvent(context.WithoutCancel(ctx), taskID, fleetEventQuestionAnswered, map[string]any{
		"question_id": q.ID, "actor": actor.ID, "via": actor.Via, "items": items, "note": set.Note,
	})
}
