// Fleet types. They mirror proto/alice/v1/fleet.proto, which is what
// /api/fleet/* and the fleet.* WebSocket messages carry.

export type FleetStatus =
  | "queued"
  | "running"
  | "verifying"
  | "review_ready"
  | "needs_decision"
  | "done"
  | "failed"
  | "cancelled";

export type FleetLiveness = "unknown" | "busy" | "idle" | "dead";
export type FleetShape = "ship" | "scout";
export type FleetTrustMode = "local-only" | "direct-pr" | "no-mistakes";
export type FleetNotifyMode = "normal" | "quiet" | "afk";

export interface FleetTopic {
  chat_id: number;
  thread_id: number;
}

export interface FleetProjectBudget {
  task_cost_usd: number;
  daily_cost_usd: number;
}

export interface FleetProject {
  id: string;
  name: string;
  repo_path: string;
  remote: string;
  default_branch: string;
  trust_mode: FleetTrustMode;
  verify_commands: string[];
  max_concurrent: number;
  /** Ship tasks of the project wait while one of them is in review or needs a decision. */
  serial?: boolean;
  /** Pull requests are merged without waiting for their checks. */
  skip_merge_checks?: boolean;
  /** An issue is closed once its task is merged and every other condition for closing holds. */
  issue_auto_close?: boolean;
  /** Language of the comments left on the project's GitHub issues; empty is the fleet's default. */
  issue_language?: string;
  branch_prefix: string;
  budget: FleetProjectBudget | null;
  topics: FleetTopic[];
  /** Variable names a ship task is given, as NAME or NAME=HOST_NAME. */
  task_env?: string[];
  created_at: string | null;
  updated_at: string | null;
  github_available: boolean;
}

export interface FleetBlockedAction {
 action: FleetTaskAction;
 reason: string;
 items: string[];
}

/** Why one issue holds a task back; also why the task as a whole waits. */
export type FleetDependencyState =
  | "open"
  | "close_pending"
  | "not_completed"
  | "cycle"
  | "self"
  | "not_landed"
  | "issue_busy"
  /** Nothing holds the issue back, but ship tasks cannot run yet. */
  | "containment_not_ready"
  | "unknown";

export interface FleetDependencyBlocker {
  issue: number;
  state: FleetDependencyState;
  detail: string;
  /** The issue's address on GitHub, or "" when it is not known. */
  url: string;
  /** With "close_pending": the finished task whose issue is to be closed. */
  task_id?: string;
  /** With "close_pending": why that issue is open; null once it is closed. */
  issue_open?: FleetIssueOpen | null;
}

/** Why the issue of a merged task is still open. */
export interface FleetIssueOpen {
  /** "not_authorized" when only the owner's go-ahead is missing, else the condition that is not met. */
  reason: string;
  /** What the reason is about: a count, item IDs or a task ID. */
  detail: string;
}

export interface FleetDependencyWait {
  state: FleetDependencyState;
  blockers: FleetDependencyBlocker[];
  detail: string;
  since: string | null;
  checked_at: string | null;
}

export interface FleetQuestionOption {
  label: string;
  description: string;
  recommended: boolean;
}

/** A question an agent asked with options. Its text is the agent's: render it as plain text only. */
export interface FleetQuestion {
  id: string;
  /** What the agent wrote around the options; all of it when they cannot be offered. */
  intro: string;
  /** Empty when fallback_reason is set. */
  items: { question: string; options: FleetQuestionOption[] }[];
  fallback_reason:
    | ""
    | "invalid_format"
    | "too_many_questions"
    | "too_many_options"
    | "text_too_long"
    | "reserved_label"
    | "contains_link";
}

export interface FleetAnswer {
  /** The chosen option, counted from 1; 0 when none was chosen. */
  option: number;
  text: string;
}

export interface FleetTask {
  /** Set while a queued task is kept for the issues it depends on; it cannot run until then. */
  dependency_wait?: FleetDependencyWait | null;
  /** Set on a merged task whose issue is still open. */
  issue_open?: FleetIssueOpen | null;
  /** The question with options the task waits on; null when it asked in plain text or is not waiting. */
  question?: FleetQuestion | null;
  startup_recovered?: boolean;
  startup_resume_capped?: boolean;
 /** Commands permitted by the backend for the current acceptance state. */
 actions?: FleetTaskAction[];
 blocked_actions?: FleetBlockedAction[];
 /** A queued ship task of a serial project: the task it waits on, and that task's issue. */
 waiting_on_task?: string;
 waiting_on_issue?: number;
 /** Whole days the task has waited on the owner, once past the configured limit; 0 or absent otherwise. */
 stale_days?: number;
 /** Why the task ended because of something done on GitHub outside the fleet, or "". */
 ended_outside?: "" | "issue_closed" | "pr_merged";
  id: string;
  project_id: string;
  project_name: string;
  shape: FleetShape;
  goal: string;
  source_kind: "manual" | "issue";
  issue_number: number;
  trust_mode: FleetTrustMode;
  model: string;
  /** Who chose the model; empty when the default is used. */
  model_source?: "manual" | "commander" | "";
  model_tier?: string;
  model_reason?: string;
  model_reason_detail?: string;
  priority: number;
  status: FleetStatus;
  status_reason: string;
  liveness: FleetLiveness;
  branch: string;
  worktree_path: string;
  session_id: string;
  pr_url: string;
  pr_number: number;
  input_tokens: number;
  output_tokens: number;
  cost_usd: number;
  budget_cost_usd: number;
  created_at: string | null;
  updated_at: string | null;
  started_at: string | null;
  finished_at: string | null;
  last_activity_at: string | null;
  /** Set in dispatch response when a GitHub issue was just created. */
  issue_url?: string;
  /** Non-fatal warning from dispatch, e.g. epic update failed. */
  warning?: string;
  /** Tool calls flagged as suspicious. */
  suspicious_count?: number;
  /** Declared external actions not yet carried out. */
  pending_external_actions?: number;
  /** Task detail only. */
  external_actions?: FleetExternalAction[];
  suspicions?: FleetSuspicion[];
}

export interface FleetExternalAction {
  id: string;
  action: string;
  target: string;
  body: string;
  close_reason: string;
  reason: string;
  /** False for actions the fleet never runs itself. */
  executable: boolean;
  executed: boolean;
  ok: boolean;
  error: string;
}

export interface FleetSuspicion {
  rule: string;
  tool: string;
  excerpt: string;
}

export interface FleetEvent {
  id: number;
  task_id: string;
  project_id: string;
  type: string;
  /** The event's body, as JSON text. */
  payload_json: string;
  created_at: string | null;
}

export interface FleetEventList {
  events: FleetEvent[];
  next_after_id: number;
  has_more: boolean;
}

export interface FleetVerification {
  id: number;
  task_id: string;
  attempt: number;
  step_index: number;
  name: string;
  command: string;
  passed: boolean;
  exit_code: number;
  output_tail: string;
  duration_ms: number;
  timed_out: boolean;
  error: string;
  created_at: string | null;
}

export interface FleetDeliveryItem {
  code: string;
  detail: string;
}

export interface FleetDeliveryCheck {
  name: string;
  command: string;
  passed: boolean;
  exit_code: number;
  duration_ms: number;
  timed_out: boolean;
}

export interface FleetDeliveryRun {
  number: number;
  started_at: string | null;
  outcome: "running" | "passed" | "failed" | "not_verified";
  attempt: number;
  stop_reason: string;
}

/** What a reviewer needs before approving a ship task. */
export interface FleetDelivery {
  task_id: string;
  shape: string;
  status: string;
  approvable: boolean;
  verification: "not_configured" | "not_run" | "failed" | "passed";
  checks_run: number;
  checks_attempt: number;
  checks_previous: boolean;
  checks: FleetDeliveryCheck[];
  diff_known: boolean;
  files: number;
  insertions: number;
  deletions: number;
  untracked: number;
  note: string;
  note_missing: boolean;
  stop_reason: string;
  runs: FleetDeliveryRun[];
  completed: FleetDeliveryItem[];
  pending: FleetDeliveryItem[];
  limits: FleetDeliveryItem[];
  next:
    | "approve"
    | "decide"
    | "decide_items"
    | "finish_evidence"
    | "merge"
    | "await_delivery"
    | "review_merge"
    | "rerun"
    | "wait"
    | "none";
  pr_url: string;
  pr_number: number;
  /** Per-item acceptance; empty when the task has no criteria on record. */
  acceptance_items: FleetAcceptanceItem[];
  acceptance: FleetAcceptanceSummary;
}

export type FleetAcceptanceReport = "evidence_submitted" | "needs_evidence" | "awaiting_external" | "not_reported";
export type FleetAcceptanceDecision = "pending" | "approved" | "needs_evidence" | "awaiting_external";

export interface FleetAcceptanceEvidence {
  type: "commit" | "pr" | "report" | "test" | "file";
  ref: string;
  paths: string[];
  note: string;
}

export interface FleetAcceptanceHistory {
  at: string | null;
  actor: string;
  kind: "report" | "decision" | "reopened";
  status: string;
  note: string;
  run: number;
  round: number;
}

export interface FleetAcceptanceItem {
  id: string;
  text: string;
  version: number;
  report: FleetAcceptanceReport;
  evidence: FleetAcceptanceEvidence[];
  blocker: { missing: string; owner: string } | null;
  round: number;
  decision: FleetAcceptanceDecision;
  /** An external write, carried out after approval; not part of the gate. */
  external?: boolean;
  note: string;
  decided_by: string;
  reopened: "" | "criteria_changed" | "evidence_changed";
  history: FleetAcceptanceHistory[];
}

export interface FleetCriteriaProposal {
  version: number;
  added: { id: string; text: string }[];
  removed: { id: string; text: string }[];
  changed: { id: string; old: string; text: string }[];
}

export interface FleetAcceptanceSummary {
  structured: boolean;
  version: number;
  approved: number;
  total: number;
  rounds: number;
  external_wait: boolean;
  gate_ok: boolean;
  gate_code: "" | "items_not_approved" | "delivery_incomplete";
  gate_open: string[];
  evidence_only: boolean;
  proposal: FleetCriteriaProposal | null;
  rejected_reports: { run: number; errors: string[] }[];
  verification_skipped: boolean;
}

export interface FleetDiff {
  base: string;
  stat: string;
  patch: string;
  untracked: string[];
  truncated: boolean;
}

export interface FleetCounts {
  queued: number;
  running: number;
  review_ready: number;
  needs_decision: number;
  failed_today: number;
  done_today: number;
}

export interface FleetUsage {
  input_tokens: number;
  output_tokens: number;
  cost_usd: number;
}

export interface FleetProjectDigest {
  project_id: string;
  name: string;
  counts: FleetCounts | null;
  today: FleetUsage | null;
}

export interface FleetDigest {
  generated_at: string | null;
  day_start: string | null;
  projects: FleetProjectDigest[];
  totals: FleetCounts | null;
  today: FleetUsage | null;
  pending_wakes: number;
  notify_mode: FleetNotifyMode;
}

export interface FleetAuditEntry {
  id: number;
  actor: string;
  via: string;
  command: string;
  project_id: string;
  task_id: string;
  detail: string;
  ok: boolean;
  error: string;
  created_at: string | null;
}

export interface FleetDispatchRequest {
  project_id: string;
  goal?: string;
  issue?: number;
  shape?: FleetShape;
  model?: string;
  budget_usd?: number;
  priority?: number;
  create_issue?: boolean;
  milestone?: string;
  epic_issue?: number;
  /** Dispatch a ship task although the last one for the issue delivered nothing. */
  confirm_repeat?: boolean;
}

/** Body of POST /api/fleet/epics. */
export interface FleetEpicRequest {
  project_id: string;
  description: string;
  milestone?: string;
}

export interface FleetEpicReply {
  number: number;
  title: string;
  url: string;
  label: string;
  label_created: boolean;
  title_pattern_mismatch: boolean;
  title_pattern: string;
}

/** Whether GitHub can be written for a project right now. */
export interface FleetGitHubStatus {
  available: boolean;
  reason: "" | "no_remote" | "auth_required" | "check_failed";
}

export interface FleetMilestone {
  number: number;
  title: string;
}

export interface FleetProjectRequest {
  repo_path?: string;
  name?: string;
  trust_mode?: FleetTrustMode;
  verify_commands?: string[];
  max_concurrent?: number;
  serial?: boolean;
  /** Pull requests are merged without waiting for their checks. */
  skip_merge_checks?: boolean;
  /** An issue is closed once its task is merged and every other condition for closing holds. */
  issue_auto_close?: boolean;
  /** Empty returns the project to the fleet's default. */
  issue_language?: string;
  budget?: FleetProjectBudget;
  /** Empty or absent leaves the target branch unchanged. */
  default_branch?: string;
  branch_prefix?: string;
  task_env?: string[];
}

export interface FleetIssue {
  number: number;
  title: string;
  labels: string[];
  milestone: string;
  url: string;
  /** The unfinished task already working on this issue, if any. */
  task_id: string;
  /** True when the issue is an epic (by label or title pattern). */
  is_epic: boolean;
}

export interface FleetWorktree {
  path: string;
  branch: string;
  task_id: string;
  task_status: string;
  dirty: boolean;
  orphan: boolean;
  missing: boolean;
}

export interface FleetProjectCost {
  project_id: string;
  name: string;
  today: FleetUsage | null;
  period: FleetUsage | null;
  daily_limit_usd: number;
  task_limit_usd: number;
}

export interface FleetCosts {
  day_start: string | null;
  period_start: string | null;
  today: FleetUsage | null;
  period: FleetUsage | null;
  daily_limit_usd: number;
  projects: FleetProjectCost[];
  tasks: FleetTask[];
  overruns: FleetTask[];
}

export type FleetTaskAction =
  | "recheck"
  | "cancel"
  | "retry"
  | "reply"
  | "approve"
  | "finish_evidence"
  | "merge"
  | "pass"
  | "discard";

/** The error body of every /api/fleet/* endpoint. */
export interface FleetErrorBody {
  error: string;
  code: string;
  merge_hold?: FleetMergeHold | null;
}

/** Why a pull request was not merged; the error code says which kind it is. */
export interface FleetMergeHold {
  pr_number: number;
  pr_url: string;
  pending: string[];
  failed: string[];
  wait_seconds: number;
  /** What the pull request has and should have, for a task that was waved through. */
  got?: string;
  want?: string;
}

/** One task's automatic delivery (#241), as GET /api/fleet/tasks/{id}/auto-delivery returns it. */
export interface FleetAutoDeliveryRecord {
  task_id: string;
  project_id: string;
  batch_id?: string;
  target_branch: string;
  base_sha?: string;
  head_sha?: string;
  stage: string;
  code?: string;
  detail?: string;
  review?: string;
  ci?: string;
  ci_detail?: string;
  pr_number?: number;
  pr_url?: string;
  merge_sha?: string;
  evidence_only?: boolean;
  issue_closed?: boolean;
  issue_kept_open?: string;
  attempts?: number;
  updated_at: string;
}

export interface FleetAutoDelivery {
  enabled: boolean;
  found: boolean;
  record: FleetAutoDeliveryRecord;
  /** Why it stopped, by language ("zh-TW", "en"). */
  message?: Record<string, string>;
  /** How a person takes over, by language. */
  handoff?: Record<string, string>;
}

/** A project's independent AI review settings (#309). */
export interface FleetReviewSettings {
  project_id: string;
  /** The values in force. */
  enabled: boolean;
  max_rounds: number;
  budget_usd: number;
  read_paths: string[];
  defaults: { enabled: boolean; max_rounds: number; budget_usd: number };
  /** What the project itself sets; null is inherited from the defaults. */
  overrides: { enabled: boolean | null; max_rounds: number | null; budget_usd: number | null };
}

/** A partial change: absent fields stay, null returns a limit to the global default. */
export interface FleetReviewSettingsRequest {
  enabled?: boolean;
  max_rounds?: number | null;
  budget_usd?: number | null;
}

export interface FleetReviewFinding {
  id: string;
  severity: string;
  file: string;
  line?: number;
  reason: string;
  required_fix: string;
  evidence: string;
  requires_human?: boolean;
}

export interface FleetReviewCheck {
  item: string;
  result: string;
  evidence: string;
}

/** One review round (#304). */
export interface FleetReviewRound {
  id: number;
  round: number;
  status: string;
  base_sha: string;
  head_sha: string;
  dirty: boolean;
  /** The verification round whose result was reviewed. */
  verify_attempt: number;
  summary?: string;
  findings: FleetReviewFinding[] | null;
  checks: FleetReviewCheck[] | null;
  error?: string;
  /** What was done with the round: "passed", "rework_dispatched" or "escalated: <reason>". */
  outcome?: string;
  refused_reads?: { tool: string; path: string; outside: boolean }[] | null;
  instruction_files?: string[] | null;
  model?: string;
  cost_usd: number;
  input_tokens: number;
  output_tokens: number;
  started_at: string;
  finished_at?: string;
  /** The wait for CI evidence, on a round that asked for it. */
  ci?: FleetReviewCI | null;
}

export interface FleetReviewCI {
  required: { check: string; tests?: string[] | null; reason?: string }[];
  /** The review passed and waits for every check on the head, named or not. */
  after_pass?: boolean;
  /** waiting, passed, failed, timed_out or blocked. */
  state: string;
  pr_url?: string;
  head_sha: string;
  deadline: string;
  checks: {
    name: string;
    state: string;
    url?: string;
    duration_seconds?: number;
    missing_tests?: string[] | null;
  }[] | null;
  note?: string;
}

/** A task's review, as GET /api/fleet/tasks/{id}/reviews returns it. */
export interface FleetTaskReviews {
  task_id: string;
  enabled: boolean;
  rounds: FleetReviewRound[];
  cost_usd: number;
  max_rounds: number;
  budget_usd: number;
  /** Rounds that count against max_rounds; waiting for CI does not. */
  rounds_used?: number;
  /** The latest round's status, or "none". */
  result: string;
  outcome?: string;
  /** The owner's latest decision to send the task on, while no round has followed it. Not a pass. */
  waiver?: FleetReviewWaiver;
}

export interface FleetReviewWaiver {
  actor: string;
  via?: string;
  at: string;
  base_sha: string;
  head_sha: string;
  tree_sha: string;
  evidence_sha256: string;
  dirty: boolean;
  round: number;
  /** Set once the change or its evidence moved on. */
  superseded_at?: string;
}
