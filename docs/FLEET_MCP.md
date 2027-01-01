# Fleet MCP Server (`alice-mcp`)

A local **stdio** MCP server that lets MCP clients (Codex, Claude Code, …) use the Fleet projects registered in Alice: look at projects and tasks, dispatch work, follow progress, read diffs and verification results, and leave the final accept/reject to you.

It is a thin client of the running bot's REST API (`/api/fleet/*`). It has no scheduler and no database access, so the dashboard and MCP always show the same Fleet state, and project trust mode, budgets, verification and the audit log apply exactly as they do for the dashboard (MCP commands appear in the audit log as the web actor).

## Build

```bash
make mcp-build          # go build -o alice-mcp ./cmd/alice-mcp (git-ignored)
```

## Configuration (environment only)

| Variable | Default | Meaning |
|---|---|---|
| `ALICE_URL` | `http://127.0.0.1:8082` | Address of the running Alice bot |
| `ALICE_API_TOKEN` | – | The bot's `web_api_token`, sent as a Bearer header. Needed for commands, and for queries too once the [dashboard login](DASHBOARD_LOGIN.md) is on. Never a tool argument |
| `ALICE_MCP_ALLOW_WRITE` | unset | Set to `1` to allow mutating tools. **Default is read-only** |
| `ALICE_MCP_TIMEOUT` | `100s` | Per-request timeout (project verification uses 11 min) |

### Codex (`~/.codex/config.toml`)

```toml
[mcp_servers.alice-fleet]
command = "/path/to/alice/alice-mcp"
# read-only by default; add ALICE_MCP_ALLOW_WRITE = "1" to dispatch
env = { ALICE_URL = "http://127.0.0.1:8082" }
env_vars = ["ALICE_API_TOKEN"]   # forwarded from your shell, not written to the file
```

Other clients: register the command with the same environment, e.g. `claude mcp add alice-fleet -e ALICE_URL=http://127.0.0.1:8082 -- /path/to/alice-mcp`.

## Permission boundaries

1. **Read-only by default.** Without `ALICE_MCP_ALLOW_WRITE=1` every mutating tool answers `read_only` and no request is sent to Alice.
2. **Confirmation.** These also need `confirm=true` in the call; a client should ask you first:
   - always: `fleet_approve_task`, `fleet_merge_task`, `fleet_discard_task`, `fleet_decide_acceptance_item`, `fleet_register_project`, `fleet_create_epic`;
   - `fleet_dispatch_task` with `create_issue` or `confirm_repeat`;
   - **`fleet_dispatch_task` with a ship task, unless the project's trust mode is `local-only`.** Other modes (`direct-pr`, `no-mistakes`) push a branch and open a pull request when the task finishes, which is an outward write. The server reads the project first and takes the mode from Alice's answer; if the project cannot be read, or has no trust mode, nothing is sent. Scout tasks change nothing and need no confirmation.
3. **Only allowed actions.** Retry, cancel, reply, discard, approve and merge first read the task and are refused (`action_unavailable`, with Fleet's reason) unless the task's own `actions` list includes them. Alice re-checks on its side, including acceptance gates. When approve or merge is blocked by `items_not_approved`, the refusal lists the open items and points to `fleet_task_acceptance` and `fleet_decide_acceptance_item`. Deciding an item is refused unless the task awaits the owner, the item exists, `approved` has submitted evidence, and `needs_evidence` / `awaiting_external` carry a note.
4. **No automatic resends.** Commands are sent once. On timeout or connection loss the error says `outcome_unknown`; check `fleet_list_tasks` before dispatching again.
5. **Token handling.** The token comes from the environment, is sent on every request, and is removed (`[REDACTED]`) from every output, error and log line. Tools reject unknown arguments, so a `token` argument is refused. Logs go to stderr.
6. Queries need no token unless the [dashboard login](DASHBOARD_LOGIN.md) is on. The server only talks to the `ALICE_URL` you configure; keep it on localhost.

## Tools

Read-only: `fleet_digest`, `fleet_list_projects`, `fleet_get_project`, `fleet_list_tasks`, `fleet_get_task`, `fleet_task_events`, `fleet_task_diff`, `fleet_task_verifications`, `fleet_task_delivery`, `fleet_task_acceptance` (acceptance items, the owner's decisions and the approval gate), `fleet_costs`, `fleet_milestones`, `fleet_project_issues`.

Mutating: `fleet_register_project`, `fleet_dispatch_task` (goal **or** issue), `fleet_create_epic`, `fleet_verify_project`, `fleet_retry_task`, `fleet_cancel_task`, `fleet_reply_task`, `fleet_discard_task`, `fleet_decide_acceptance_item`, `fleet_request_evidence`, `fleet_approve_task`, `fleet_merge_task`.

Every tool has a JSON input schema (`tools/list`) and returns `structuredContent` `{ "ok": true, "data": … }`, or `isError` with `{ "ok": false, "code", "error", … }`. Codes: `invalid_arguments`, `read_only`, `confirmation_required`, `action_unavailable`, `unauthorized`, `not_found`, `conflict`, `over_budget`, `timeout`, `unreachable`, plus Fleet's own codes.

### What `fleet_costs` counts

Only spend recorded by Fleet tasks: the cost each task's agent backend reported, summed per project for the last N whole days (default 7, max 90, Fleet's day boundary), plus the largest tasks and budget overruns. It excludes Telegram chat usage and anything outside Fleet; a task with no reported cost counts as $0 here (Fleet caps it by tokens).

## Example: puffer, from question to acceptance

1. `fleet_list_projects` → find puffer's `id` and its `trust_mode`; `fleet_milestones` / `fleet_project_issues` to see what is planned.
2. `fleet_dispatch_task {project_id, goal: "Write the planning document for …"}` (or `issue: 42`). If puffer's trust mode is not `local-only`, the call needs `confirm=true`: the client asks you first. Note the returned task `id`.
3. `fleet_get_task` / `fleet_task_events {after_id}` to follow progress; `fleet_costs` for spend.
4. When the task is `review_ready`: `fleet_task_diff`, `fleet_task_verifications` (and `fleet_verify_project` to re-run the project's checks).
5. **A task from an issue with a checklist has acceptance items.** `fleet_task_acceptance` shows each item with the agent's report, evidence and your decision so far. Until every item is approved, `fleet_approve_task` is refused with `items_not_approved`, naming the open items.
6. For each item, you decide; the client then calls `fleet_decide_acceptance_item {task_id, item_id, decision, note}` with `confirm=true`:
   - `approved` when the evidence satisfies you;
   - `needs_evidence` with a note saying what is missing, then `fleet_request_evidence` sends those items back to the same task (runs the agent again);
   - `awaiting_external` with a note when the item waits on someone outside.
7. Other steering: `fleet_reply_task` to talk to the agent, `fleet_retry_task` for a failed task, `fleet_discard_task` (confirm) to throw the work away.
8. Once the gate is open, **you** decide: `fleet_approve_task {task_id, confirm: true}` (or `fleet_merge_task` to merge the PR). `fleet_task_acceptance` shows the gate state at any time.

## Testing without touching a real project

```bash
make mcp-smoke     # unit tests + a stdio smoke test of the built binary against a fake Fleet
```

The tests use a local fake Fleet service and cover every acceptance, reply, discard and dispatch-confirmation path (allowed, refused without confirm, refused by task or project state, nothing sent on refusal), plus success, unauthorized, read-only, invalid input, server errors, timeout without resend, and token redaction. Manual check:

```bash
printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' | ./alice-mcp
```

The dashboard is unchanged: this adds a new binary and package only.
