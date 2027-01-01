package fleetmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

type prop struct {
	Name     string
	Type     string // string | integer | number | boolean | array
	Desc     string
	Required bool
	Enum     []string
}

type request struct {
	Method  string
	Path    string
	Body    any
	Timeout time.Duration
}

// tool is one MCP tool. Writes are refused unless the server allows them;
// NeedsConfirm marks calls that also need confirm=true.
type tool struct {
	Name         string
	Title        string
	Desc         string
	Props        []prop
	Write        bool
	NeedsConfirm func(args map[string]any) bool
	// Action, when set, is the task action the call performs. The task must
	// allow it now, as its own "actions" list says, or the call is refused.
	Action string
	// Precheck may refuse a call after reading Fleet's current state; it
	// returns nil to go ahead. Nothing has been sent when it refuses.
	Precheck func(ctx context.Context, s *Server, args map[string]any) map[string]any
	// Pick narrows a read's reply to the part of it this tool is about.
	Pick  func(body any) any
	Build func(s *Server, args map[string]any) (request, error)
}

func (t *tool) schema() map[string]any {
	props := map[string]any{}
	var required []string
	for _, p := range t.Props {
		def := map[string]any{"type": p.Type, "description": p.Desc}
		if p.Type == "array" {
			def["items"] = map[string]any{"type": "string"}
		}
		if len(p.Enum) > 0 {
			def["enum"] = p.Enum
		}
		props[p.Name] = def
		if p.Required {
			required = append(required, p.Name)
		}
	}
	if t.NeedsConfirm != nil {
		props["confirm"] = map[string]any{"type": "boolean", "description": "Must be true to carry out this outward-facing or irreversible step. Ask the user first."}
	}
	out := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		out["required"] = required
	}
	return out
}

func (t *tool) describe() map[string]any {
	desc := t.Desc
	if t.Write {
		desc += " [Changes state: needs the server started with ALICE_MCP_ALLOW_WRITE=1."
		if t.NeedsConfirm != nil {
			desc += " Requires confirm=true where stated."
		}
		desc += "]"
	} else {
		desc += " [Read-only.]"
	}
	return map[string]any{
		"name":        t.Name,
		"title":       t.Title,
		"description": desc,
		"inputSchema": t.schema(),
		"annotations": map[string]any{
			"readOnlyHint":    !t.Write,
			"destructiveHint": t.Write && t.Action != "" && t.Action != "retry",
			"idempotentHint":  !t.Write,
			"openWorldHint":   false,
		},
	}
}

// validate checks args against the declared properties and returns them
// cleaned. Unknown names are refused so a typo is never silently dropped.
func (t *tool) validate(raw json.RawMessage) (map[string]any, error) {
	args := map[string]any{}
	if len(strings.TrimSpace(string(raw))) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return nil, fmt.Errorf("arguments must be a JSON object")
		}
	}
	known := map[string]prop{}
	for _, p := range t.Props {
		known[p.Name] = p
	}
	if t.NeedsConfirm != nil {
		known["confirm"] = prop{Name: "confirm", Type: "boolean"}
	}
	for name, v := range args {
		p, ok := known[name]
		if !ok {
			names := make([]string, 0, len(known))
			for n := range known {
				names = append(names, n)
			}
			sort.Strings(names)
			return nil, fmt.Errorf("unknown argument %q (accepted: %s)", name, strings.Join(names, ", "))
		}
		if err := checkType(p, v); err != nil {
			return nil, err
		}
	}
	for _, p := range t.Props {
		if p.Required {
			if v, ok := args[p.Name]; !ok || v == "" {
				return nil, fmt.Errorf("%s is required", p.Name)
			}
		}
	}
	return args, nil
}

func checkType(p prop, v any) error {
	bad := func(want string) error { return fmt.Errorf("%s must be %s", p.Name, want) }
	switch p.Type {
	case "string":
		s, ok := v.(string)
		if !ok {
			return bad("a string")
		}
		if len(p.Enum) > 0 && s != "" {
			for _, e := range p.Enum {
				if e == s {
					return nil
				}
			}
			return fmt.Errorf("%s must be one of: %s", p.Name, strings.Join(p.Enum, ", "))
		}
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return bad("an integer")
		}
		if i, err := n.Int64(); err != nil || i < 0 {
			return bad("a non-negative integer")
		}
	case "number":
		n, ok := v.(json.Number)
		if !ok {
			return bad("a number")
		}
		if f, err := n.Float64(); err != nil || f < 0 {
			return bad("a non-negative number")
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return bad("true or false")
		}
	case "array":
		list, ok := v.([]any)
		if !ok {
			return bad("an array of strings")
		}
		for _, e := range list {
			if _, ok := e.(string); !ok {
				return bad("an array of strings")
			}
		}
	}
	return nil
}

func str(args map[string]any, k string) string { s, _ := args[k].(string); return strings.TrimSpace(s) }
func flag(args map[string]any, k string) bool  { b, _ := args[k].(bool); return b }
func num(args map[string]any, k string) (json.Number, bool) {
	n, ok := args[k].(json.Number)
	return n, ok
}

func seg(s string) string { return url.PathEscape(s) }

// call runs one tools/call.
func (s *Server) call(ctx context.Context, t *tool, raw json.RawMessage) map[string]any {
	args, err := t.validate(raw)
	if err != nil {
		return s.failure("invalid_arguments", err.Error(), nil)
	}
	if t.Write {
		if !s.cfg.AllowWrite {
			return s.failure("read_only", "this MCP server is read-only. Restart it with ALICE_MCP_ALLOW_WRITE=1 to allow "+t.Name+".", nil)
		}
		if t.NeedsConfirm != nil && t.NeedsConfirm(args) && !flag(args, "confirm") {
			return s.failure("confirmation_required", t.Name+" needs explicit confirmation: ask the user, then call again with confirm=true.", nil)
		}
	}
	req, err := t.Build(s, args)
	if err != nil {
		return s.failure("invalid_arguments", err.Error(), nil)
	}
	if req.Timeout <= 0 {
		req.Timeout = s.cfg.Timeout
	}
	if t.Action != "" {
		if refusal := s.checkAction(ctx, t, args); refusal != nil {
			return refusal
		}
	}
	if t.Precheck != nil {
		if refusal := t.Precheck(ctx, s, args); refusal != nil {
			return refusal
		}
	}
	s.logf("tool=%s %s %s", t.Name, req.Method, req.Path)
	res, aerr := s.doAPI(ctx, req.Method, req.Path, req.Body, t.Write, req.Timeout)
	if aerr != nil {
		s.logf("tool=%s failed code=%s", t.Name, aerr.Code)
		return s.failure(aerr.Code, aerr.Message, aerr.Extra)
	}
	data := res.Body
	if t.Pick != nil {
		data = t.Pick(data)
	}
	return s.toolResult(map[string]any{"ok": true, "data": data}, false)
}

// checkAction refuses an action the task does not allow now, with the
// reasons Fleet itself gives.
func (s *Server) checkAction(ctx context.Context, t *tool, args map[string]any) map[string]any {
	res, aerr := s.doAPI(ctx, "GET", "/api/fleet/tasks/"+seg(str(args, "task_id")), nil, false, s.cfg.Timeout)
	if aerr != nil {
		return s.failure(aerr.Code, aerr.Message, aerr.Extra)
	}
	task, _ := res.Body.(map[string]any)
	allowed, _ := task["actions"].([]any)
	for _, a := range allowed {
		if a == t.Action {
			return nil
		}
	}
	extra := map[string]any{"status": task["status"], "allowed_actions": allowed}
	msg := fmt.Sprintf("the task is %v and does not allow %q now.", task["status"], t.Action)
	if blocked, ok := task["blocked_actions"].([]any); ok {
		for _, b := range blocked {
			if m, ok := b.(map[string]any); ok && m["action"] == t.Action {
				extra["blocked"] = m
				if r, ok := m["reason"].(string); ok && r != "" {
					msg += " " + r
					if r == reasonItemsOpen {
						msg += openItemsHint(m["items"])
					}
				}
			}
		}
	}
	return s.failure("action_unavailable", msg, extra)
}

// reasonItemsOpen is the reason code Fleet gives while acceptance items
// still wait for the owner's decision.
const reasonItemsOpen = "items_not_approved"

func openItemsHint(items any) string {
	var ids []string
	if l, ok := items.([]any); ok {
		for _, e := range l {
			if id, ok := e.(string); ok {
				ids = append(ids, id)
			}
		}
	}
	hint := " Acceptance items still open"
	if len(ids) > 0 {
		hint += ": " + strings.Join(ids, ", ")
	}
	return hint + ". Review them with fleet_task_acceptance, then decide each one with fleet_decide_acceptance_item (the owner must confirm; use fleet_request_evidence for items that need more work)."
}

func get(path string, q url.Values) request {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	return request{Method: "GET", Path: path}
}

func taskID() prop {
	return prop{Name: "task_id", Type: "string", Desc: "Task id, from fleet_list_tasks.", Required: true}
}
func projectID() prop {
	return prop{Name: "project_id", Type: "string", Desc: "Project id, from fleet_list_projects.", Required: true}
}

func buildTools() []tool {
	always := func(map[string]any) bool { return true }
	costScope := "Spend recorded by Fleet tasks only: the cost each task's agent backend reported, summed per project and day for the last N days (whole days, ending today, in Fleet's day boundary). It does not include Telegram chat usage or anything outside Fleet tasks, and a task whose backend reported no cost counts as $0 here (Fleet caps such tasks by tokens instead)."
	return []tool{
		{Name: "fleet_digest", Title: "Fleet digest", Desc: "Counts of queued, running, review-ready, failed and done tasks per project, with today's usage.",
			Build: func(*Server, map[string]any) (request, error) { return get("/api/fleet/digest", nil), nil }},
		{Name: "fleet_list_projects", Title: "List projects", Desc: "Registered projects with trust mode, verify commands and budgets.",
			Build: func(*Server, map[string]any) (request, error) { return get("/api/fleet/projects", nil), nil }},
		{Name: "fleet_get_project", Title: "Get project", Desc: "One registered project.", Props: []prop{projectID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/projects/"+seg(str(a, "project_id")), nil), nil
			}},
		{Name: "fleet_list_tasks", Title: "List tasks", Desc: "Tasks, newest first, each with the actions it allows now.",
			Props: []prop{
				{Name: "project_id", Type: "string", Desc: "Only this project."},
				{Name: "status", Type: "array", Desc: "Only these statuses, e.g. running, review_ready, failed."},
				{Name: "limit", Type: "integer", Desc: "At most this many (default 200, max 1000)."},
			},
			Build: func(_ *Server, a map[string]any) (request, error) {
				q := url.Values{}
				if v := str(a, "project_id"); v != "" {
					q.Set("project", v)
				}
				if l, ok := a["status"].([]any); ok && len(l) > 0 {
					parts := make([]string, 0, len(l))
					for _, e := range l {
						parts = append(parts, e.(string))
					}
					q.Set("status", strings.Join(parts, ","))
				}
				if n, ok := num(a, "limit"); ok {
					q.Set("limit", n.String())
				}
				return get("/api/fleet/tasks", q), nil
			}},
		{Name: "fleet_get_task", Title: "Get task", Desc: "One task's detail: status, branch, PR, cost, acceptance state and allowed actions.", Props: []prop{taskID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/tasks/"+seg(str(a, "task_id")), nil), nil
			}},
		{Name: "fleet_task_events", Title: "Task events", Desc: "A task's event log, oldest first. Page with after_id (the previous reply's next_after_id).",
			Props: []prop{taskID(),
				{Name: "after_id", Type: "integer", Desc: "Only events after this id."},
				{Name: "limit", Type: "integer", Desc: "Page size (default 200, max 1000)."},
				{Name: "types", Type: "array", Desc: "Only these event types."},
				{Name: "last_of", Type: "string", Desc: "Return only the latest event of this type."}},
			Build: func(_ *Server, a map[string]any) (request, error) {
				q := url.Values{}
				for _, k := range []string{"after_id", "limit"} {
					if n, ok := num(a, k); ok {
						q.Set(k, n.String())
					}
				}
				if l, ok := a["types"].([]any); ok && len(l) > 0 {
					parts := make([]string, 0, len(l))
					for _, e := range l {
						parts = append(parts, e.(string))
					}
					q.Set("types", strings.Join(parts, ","))
				}
				if v := str(a, "last_of"); v != "" {
					q.Set("last_of", v)
				}
				return get("/api/fleet/tasks/"+seg(str(a, "task_id"))+"/events", q), nil
			}},
		{Name: "fleet_task_diff", Title: "Task diff", Desc: "The change a task made, against the project's target branch.", Props: []prop{taskID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/tasks/"+seg(str(a, "task_id"))+"/diff", nil), nil
			}},
		{Name: "fleet_task_verifications", Title: "Task verification results", Desc: "Verification runs for a task: each step's command, pass or fail, exit code and output tail.", Props: []prop{taskID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/tasks/"+seg(str(a, "task_id"))+"/verifications", nil), nil
			}},
		{Name: "fleet_task_delivery", Title: "Task delivery", Desc: "Where a task's work stands for landing: branch, pull request and merge state.", Props: []prop{taskID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/tasks/"+seg(str(a, "task_id"))+"/delivery", nil), nil
			}},
		{Name: "fleet_costs", Title: "Fleet costs", Desc: "Spending by project and by task, the limits applied, and tasks stopped by a budget. " + costScope,
			Props: []prop{{Name: "days", Type: "integer", Desc: "Period in days (default 7, max 90)."}},
			Build: func(_ *Server, a map[string]any) (request, error) {
				q := url.Values{}
				if n, ok := num(a, "days"); ok {
					q.Set("days", n.String())
				}
				return get("/api/fleet/costs", q), nil
			}},
		{Name: "fleet_milestones", Title: "GitHub milestones", Desc: "The project's GitHub milestones (reads GitHub through Alice's own gh login).", Props: []prop{projectID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/projects/"+seg(str(a, "project_id"))+"/milestones", nil), nil
			}},
		{Name: "fleet_project_issues", Title: "GitHub issues", Desc: "The project's open GitHub issues, as Fleet sees them for dispatching.", Props: []prop{projectID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/projects/"+seg(str(a, "project_id"))+"/issues", nil), nil
			}},

		{Name: "fleet_task_acceptance", Title: "Task acceptance items", Desc: "A task's acceptance items and their state: what the agent reported (report, evidence, blocker), the owner's decision so far (pending, approved, needs_evidence, awaiting_external), history, and the gate that says whether approval or merge is allowed and which items are open. Read this before deciding items.", Props: []prop{taskID()},
			Pick: func(body any) any {
				m, _ := body.(map[string]any)
				return map[string]any{"acceptance": m["acceptance"], "acceptance_items": m["acceptance_items"]}
			},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return get("/api/fleet/tasks/"+seg(str(a, "task_id"))+"/delivery", nil), nil
			}},

		// ── writes ──
		{Name: "fleet_register_project", Title: "Register project", Write: true, NeedsConfirm: always,
			Desc: "Register a git repository as a Fleet project. Trust mode and budgets govern what its agents may do, so confirm with the user.",
			Props: []prop{
				{Name: "repo_path", Type: "string", Desc: "Absolute path of the git repository on Alice's machine.", Required: true},
				{Name: "name", Type: "string", Desc: "Project name (default: the folder name)."},
				{Name: "trust_mode", Type: "string", Desc: "Trust mode as Alice defines it; empty uses Alice's default."},
				{Name: "verify_commands", Type: "array", Desc: "Shell commands that verify a task's work."},
				{Name: "max_concurrent", Type: "integer", Desc: "Tasks that may run at once."},
				{Name: "default_branch", Type: "string", Desc: "Target branch."},
				{Name: "task_budget_usd", Type: "number", Desc: "Per-task cost cap in USD."},
				{Name: "daily_budget_usd", Type: "number", Desc: "Per-day cost cap in USD."},
			},
			Build: func(_ *Server, a map[string]any) (request, error) {
				body := map[string]any{"repo_path": str(a, "repo_path")}
				for _, k := range []string{"name", "trust_mode", "default_branch"} {
					if v := str(a, k); v != "" {
						body[k] = v
					}
				}
				if v, ok := a["verify_commands"]; ok {
					body["verify_commands"] = v
				}
				if v, ok := num(a, "max_concurrent"); ok {
					body["max_concurrent"] = v
				}
				budget := map[string]any{}
				if v, ok := num(a, "task_budget_usd"); ok {
					budget["task_cost_usd"] = v
				}
				if v, ok := num(a, "daily_budget_usd"); ok {
					budget["daily_cost_usd"] = v
				}
				if len(budget) > 0 {
					body["budget"] = budget
				}
				return request{Method: "POST", Path: "/api/fleet/projects", Body: body}, nil
			}},
		{Name: "fleet_dispatch_task", Title: "Dispatch task", Write: true,
			NeedsConfirm: func(a map[string]any) bool { return flag(a, "create_issue") || flag(a, "confirm_repeat") },
			Desc:         "Start a task from a goal (e.g. write a planning document) or from an existing GitHub issue number. Give one of goal or issue. Never retried automatically: a timeout leaves the outcome unknown, so check fleet_list_tasks before dispatching again. Confirmation rule: a ship dispatch needs confirm=true unless the project's trust_mode (read from Fleet first; refused if unreadable) is local-only, because other modes push a branch and open a pull request when the task finishes. Scout dispatches change nothing and need no confirmation. create_issue (writes a GitHub issue) and confirm_repeat (re-dispatch an issue whose last run delivered nothing) always need confirm=true.",
			Precheck:     precheckDispatch,
			Props: []prop{projectID(),
				{Name: "goal", Type: "string", Desc: "What to do. Leave empty when dispatching from an issue."},
				{Name: "issue", Type: "integer", Desc: "GitHub issue number to dispatch from."},
				{Name: "shape", Type: "string", Desc: "ship (changes code, default) or scout (read-only investigation).", Enum: []string{"ship", "scout"}},
				{Name: "model", Type: "string", Desc: "Model override."},
				{Name: "budget_usd", Type: "number", Desc: "Cap on this task's cost in USD."},
				{Name: "priority", Type: "integer", Desc: "Priority."},
				{Name: "create_issue", Type: "boolean", Desc: "Create a GitHub issue from goal first (outward write)."},
				{Name: "milestone", Type: "string", Desc: "Milestone for the created issue."},
				{Name: "epic_issue", Type: "integer", Desc: "Epic issue number to attach the created issue to."},
				{Name: "confirm_repeat", Type: "boolean", Desc: "Dispatch an issue again although the last ship run delivered nothing."}},
			Build: func(_ *Server, a map[string]any) (request, error) {
				goal, hasIssue := str(a, "goal"), false
				if n, ok := num(a, "issue"); ok {
					if i, _ := n.Int64(); i > 0 {
						hasIssue = true
					}
				}
				if goal == "" && !hasIssue {
					return request{}, fmt.Errorf("give a goal or an issue number")
				}
				if goal != "" && hasIssue {
					return request{}, fmt.Errorf("give either goal or issue, not both")
				}
				if flag(a, "create_issue") && goal == "" {
					return request{}, fmt.Errorf("create_issue needs a goal")
				}
				body := map[string]any{"project_id": str(a, "project_id")}
				for k, v := range a {
					if k != "confirm" && k != "project_id" {
						body[k] = v
					}
				}
				return request{Method: "POST", Path: "/api/fleet/tasks", Body: body}, nil
			}},
		{Name: "fleet_create_epic", Title: "Create epic", Write: true, NeedsConfirm: always,
			Desc: "Create an epic issue on GitHub (an outward write); no task is dispatched.",
			Props: []prop{projectID(),
				{Name: "description", Type: "string", Desc: "Epic description; the first non-blank line is the title.", Required: true},
				{Name: "milestone", Type: "string", Desc: "Milestone name (created if missing)."}},
			Build: func(_ *Server, a map[string]any) (request, error) {
				body := map[string]any{"project_id": str(a, "project_id"), "description": str(a, "description")}
				if v := str(a, "milestone"); v != "" {
					body["milestone"] = v
				}
				return request{Method: "POST", Path: "/api/fleet/epics", Body: body}, nil
			}},
		{Name: "fleet_verify_project", Title: "Run project verification", Write: true,
			Desc:  "Run the project's verify commands in its repository now and return each step's result. This executes the project's configured commands.",
			Props: []prop{projectID()},
			Build: func(s *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/projects/" + seg(str(a, "project_id")) + "/verify", Timeout: s.cfg.VerifyTime}, nil
			}},
		{Name: "fleet_retry_task", Title: "Retry task", Write: true, Action: "retry", Props: []prop{taskID()},
			Desc: "Retry a failed task, only if the task allows retry now. Not repeated automatically.",
			Build: func(_ *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/retry"}, nil
			}},
		{Name: "fleet_cancel_task", Title: "Cancel task", Write: true, Action: "cancel",
			Desc:  "Cancel a queued or running task, only if it allows cancel now.",
			Props: []prop{taskID(), {Name: "reason", Type: "string", Desc: "Why."}},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/cancel", Body: map[string]any{"reason": str(a, "reason")}}, nil
			}},
		{Name: "fleet_decide_acceptance_item", Title: "Decide acceptance item", Write: true, NeedsConfirm: always,
			Desc: "Record the owner's decision on one acceptance item of a task that awaits review. This is the owner's decision: call it only after the user has seen the evidence, with confirm=true. approved needs submitted evidence on the item; needs_evidence and awaiting_external need a note. Refused unless the task is awaiting the owner.",
			Props: []prop{taskID(),
				{Name: "item_id", Type: "string", Desc: "Item id, from fleet_task_acceptance.", Required: true},
				{Name: "decision", Type: "string", Desc: "The decision.", Required: true, Enum: []string{"approved", "needs_evidence", "awaiting_external", "pending"}},
				{Name: "note", Type: "string", Desc: "Required for needs_evidence and awaiting_external: what is missing."}},
			Precheck: precheckDecide,
			Build: func(_ *Server, a map[string]any) (request, error) {
				body := map[string]any{"item_id": str(a, "item_id"), "decision": str(a, "decision"), "note": str(a, "note")}
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/acceptance/decide", Body: body}, nil
			}},
		{Name: "fleet_request_evidence", Title: "Request more evidence", Write: true,
			Desc:  "Send the items marked needs_evidence back to the task's agent, which continues the same task (this runs the agent again and costs money). Refused unless the task allows reply now and at least one item is marked needs_evidence.",
			Props: []prop{taskID()}, Action: "reply", Precheck: precheckRequestEvidence,
			Build: func(_ *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/acceptance/request-evidence", Body: map[string]any{}}, nil
			}},
		{Name: "fleet_reply_task", Title: "Reply to task", Write: true, Action: "reply",
			Desc:  "Send the task's agent a message, which continues the task (runs the agent again and costs money). Refused unless the task allows reply now.",
			Props: []prop{taskID(), {Name: "text", Type: "string", Desc: "The message.", Required: true}},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/reply", Body: map[string]any{"text": str(a, "text")}}, nil
			}},
		{Name: "fleet_discard_task", Title: "Discard task", Write: true, NeedsConfirm: always, Action: "discard",
			Desc:  "Discard a task and clean up its work, only if the task allows discard now. This is the owner's decision and the work is lost: needs confirm=true.",
			Props: []prop{taskID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/discard"}, nil
			}},
		{Name: "fleet_approve_task", Title: "Approve task", Write: true, NeedsConfirm: always, Action: "approve",
			Desc:  "Approve a review-ready task, only if it allows approve now (acceptance gates included). This is the owner's decision: call it only after the user has reviewed the diff and verification results, with confirm=true.",
			Props: []prop{taskID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/approve"}, nil
			}},
		{Name: "fleet_merge_task", Title: "Approve and merge task", Write: true, NeedsConfirm: always, Action: "merge",
			Desc:  "Approve and merge a task's pull request on GitHub (an outward write), only if it allows merge now. Needs confirm=true after the user has reviewed the result.",
			Props: []prop{taskID()},
			Build: func(_ *Server, a map[string]any) (request, error) {
				return request{Method: "POST", Path: "/api/fleet/tasks/" + seg(str(a, "task_id")) + "/merge"}, nil
			}},
	}
}

// readObject fetches a query and returns it as an object, or a refusal.
func (s *Server) readObject(ctx context.Context, path string) (map[string]any, map[string]any) {
	res, aerr := s.doAPI(ctx, "GET", path, nil, false, s.cfg.Timeout)
	if aerr != nil {
		return nil, s.failure(aerr.Code, aerr.Message, aerr.Extra)
	}
	m, ok := res.Body.(map[string]any)
	if !ok {
		return nil, s.failure("bad_response", "Alice answered with something unexpected for "+path, nil)
	}
	return m, nil
}

// trustLocalOnly is the one trust mode that keeps work on a local branch.
const trustLocalOnly = "local-only"

func precheckDispatch(ctx context.Context, s *Server, a map[string]any) map[string]any {
	if str(a, "shape") == "scout" {
		return nil // a scout changes nothing
	}
	project, refusal := s.readObject(ctx, "/api/fleet/projects/"+seg(str(a, "project_id")))
	if refusal != nil {
		refusal["structuredContent"].(map[string]any)["error"] = "the project could not be read, so nothing was dispatched: " + fmt.Sprint(refusal["structuredContent"].(map[string]any)["error"])
		return refusal
	}
	mode, _ := project["trust_mode"].(string)
	if mode == "" {
		return s.failure("project_unreadable", "the project's trust mode is missing from Alice's answer, so nothing was dispatched.", nil)
	}
	if mode != trustLocalOnly && !flag(a, "confirm") {
		return s.failure("confirmation_required", fmt.Sprintf("the project's trust mode is %q: when this ship task finishes it pushes a branch and opens a pull request. Ask the user, then call again with confirm=true (or use shape=scout).", mode), map[string]any{"trust_mode": mode})
	}
	return nil
}

func precheckDecide(ctx context.Context, s *Server, a map[string]any) map[string]any {
	id := seg(str(a, "task_id"))
	task, refusal := s.readObject(ctx, "/api/fleet/tasks/"+id)
	if refusal != nil {
		return refusal
	}
	delivery, refusal := s.readObject(ctx, "/api/fleet/tasks/"+id+"/delivery")
	if refusal != nil {
		return refusal
	}
	status, _ := task["status"].(string)
	done := status == "done" && task["trust_mode"] == "direct-pr"
	if status != "review_ready" && status != "needs_decision" && !done {
		return s.failure("action_unavailable", fmt.Sprintf("the task is %s; items can be decided only while it awaits the owner (review_ready or needs_decision).", status), map[string]any{"status": status})
	}
	items, _ := delivery["acceptance_items"].([]any)
	if len(items) == 0 {
		return s.failure("action_unavailable", "the task has no acceptance items on record.", nil)
	}
	want := strings.ToLower(str(a, "item_id"))
	var item map[string]any
	var ids []string
	for _, e := range items {
		if m, ok := e.(map[string]any); ok {
			ids = append(ids, fmt.Sprint(m["id"]))
			if fmt.Sprint(m["id"]) == want {
				item = m
			}
		}
	}
	if item == nil {
		return s.failure("invalid_arguments", fmt.Sprintf("unknown item %q (items: %s).", want, strings.Join(ids, ", ")), nil)
	}
	decision := str(a, "decision")
	if decision == "approved" && item["report"] != "evidence_submitted" {
		return s.failure("action_unavailable", fmt.Sprintf("item %s has no submitted evidence to approve (report: %v). Use needs_evidence with a note, or awaiting_external.", want, item["report"]), map[string]any{"report": item["report"]})
	}
	if (decision == "needs_evidence" || decision == "awaiting_external") && str(a, "note") == "" {
		return s.failure("invalid_arguments", "a note is required: say what is missing.", nil)
	}
	return nil
}

func precheckRequestEvidence(ctx context.Context, s *Server, a map[string]any) map[string]any {
	delivery, refusal := s.readObject(ctx, "/api/fleet/tasks/"+seg(str(a, "task_id"))+"/delivery")
	if refusal != nil {
		return refusal
	}
	items, _ := delivery["acceptance_items"].([]any)
	for _, e := range items {
		if m, ok := e.(map[string]any); ok && m["decision"] == "needs_evidence" {
			return nil
		}
	}
	return s.failure("action_unavailable", "no acceptance item is marked needs_evidence; decide the items first with fleet_decide_acceptance_item.", nil)
}
