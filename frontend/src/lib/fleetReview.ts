// The independent AI review: reading its settings form and its result. Pure,
// so it can be tested without rendering anything.

import type { FleetDelivery, FleetReviewCI, FleetReviewRound, FleetReviewSettings, FleetReviewSettingsRequest, FleetTask, FleetTaskReviews } from "@/types/fleet";

/** The largest round limit the server takes. */
const MAX_ROUNDS = 2147483647;

export type ReviewLimit = "max_rounds" | "budget_usd";

/** The limits as typed. Empty inherits the global default. */
export type ReviewDraft = Record<ReviewLimit, string>;

export function reviewDraft(s: FleetReviewSettings): ReviewDraft {
  return {
    max_rounds: s.overrides.max_rounds === null ? "" : String(s.overrides.max_rounds),
    budget_usd: s.overrides.budget_usd === null ? "" : String(s.overrides.budget_usd),
  };
}

/** Reads one typed limit: a number, null for "inherit", or undefined when it is not valid. */
export function parseReviewLimit(field: ReviewLimit, raw: string): number | null | undefined {
  const text = raw.trim();
  if (text === "") return null;
  if (field === "max_rounds") {
    const n = Number(text);
    return /^\d+$/.test(text) && n >= 1 && n <= MAX_ROUNDS ? n : undefined;
  }
  const amount = text.replace(/^\$\s*/, "");
  const usd = Number(amount);
  return /^(\d+\.?\d*|\.\d+)$/.test(amount) && Number.isFinite(usd) && usd > 0 ? usd : undefined;
}

/** What saving the typed limits would send: only those that differ from what is stored. */
export function reviewLimitsChange(
  s: FleetReviewSettings,
  draft: ReviewDraft,
): { change: FleetReviewSettingsRequest; invalid: ReviewLimit[] } {
  const change: FleetReviewSettingsRequest = {};
  const invalid: ReviewLimit[] = [];
  for (const field of ["max_rounds", "budget_usd"] as const) {
    const value = parseReviewLimit(field, draft[field]);
    if (value === undefined) invalid.push(field);
    else if (value !== s.overrides[field]) change[field] = value;
  }
  return { change, invalid };
}

/**
 * Whether the settings are this project's and hold what was asked for. A
 * switched-off review is stored as no override, so only the value in force
 * is compared for it.
 */
export function reviewChangeApplied(projectId: string, s: FleetReviewSettings, change: FleetReviewSettingsRequest): boolean {
  return (
    s.project_id === projectId &&
    (change.enabled === undefined || s.enabled === change.enabled) &&
    (change.max_rounds === undefined || s.overrides.max_rounds === change.max_rounds) &&
    (change.budget_usd === undefined || s.overrides.budget_usd === change.budget_usd)
  );
}

/** Where a task's review stands. */
export type ReviewState = "none" | "running" | "awaiting_ci" | "rework" | "passed" | "needs_human" | "error";

const ESCALATED = "escalated: ";
/** How the review words a hand-over in the task's own status reason. */
const TASK_REASON = "AI review: ";

/** Why a round was handed to the owner, or "". */
export function escalationReason(round: Pick<FleetReviewRound, "outcome">): string {
  return round.outcome?.startsWith(ESCALATED) ? round.outcome.slice(ESCALATED.length) : "";
}

/**
 * The checks a CI wait is about: the named ones first, seen yet or not, then,
 * for a review that passed, whatever else the pull request has.
 */
export function ciChecks(ci: FleetReviewCI): NonNullable<FleetReviewCI["checks"]> {
  const checks = ci.checks ?? [];
  const named = (ci.required ?? []).map((r) => r.check);
  return [
    ...named.map((name) => checks.find((c) => c.name === name) ?? { name, state: "pending" }),
    ...checks.filter((c) => !named.includes(c.name)),
  ];
}

/** One round's state. Anything unknown is an error: it must never read as a pass. */
export function roundState(round: FleetReviewRound): ReviewState {
  // The owner decided without this round: nothing follows from it any more.
  if (round.outcome === "overruled") return "needs_human";
  switch (round.status) {
    case "running":
      return "running";
    case "error":
      return "error";
    case "needs_human":
      return "needs_human";
    case "awaiting_ci":
      // Handed over when the wait could not succeed.
      return escalationReason(round) ? "needs_human" : "awaiting_ci";
    case "passed":
      // Handed over afterwards: a later change could not be reviewed any more.
      return escalationReason(round) ? "needs_human" : "passed";
    case "changes_requested":
      return escalationReason(round) ? "needs_human" : "rework";
    default:
      return "error";
  }
}

/** The task's review as a whole, and why it went to the owner if it did. */
export function reviewState(view: FleetTaskReviews, task: Pick<FleetTask, "status" | "status_reason">): { state: ReviewState; reason: string } {
  const last = view.rounds.at(-1);
  const taskReason =
    task.status === "needs_decision" && task.status_reason.startsWith(TASK_REASON) ? task.status_reason.slice(TASK_REASON.length) : "";
  if (!last) return taskReason ? { state: "needs_human", reason: taskReason } : { state: "none", reason: "" };
  const state = roundState(last);
  // The snapshot of a later change could not be read: no round records it.
  if (taskReason && state !== "error" && state !== "running") return { state: "needs_human", reason: taskReason };
  return { state, reason: escalationReason(last) };
}

/** Whether the latest result is about an earlier state of the task than the present one. */
export function reviewOutdated(view: FleetTaskReviews, task: Pick<FleetTask, "status">, latestAttempt: number): boolean {
  const last = view.rounds.at(-1);
  if (!last || last.status === "running") return false;
  // A rework under way is what the result asked for; only a pass goes stale by it.
  const moving = last.status === "passed" && ["queued", "running", "verifying"].includes(task.status);
  return moving || latestAttempt > last.verify_attempt;
}

/** The owner's own approval, which no review result stands in for. */
export function humanApproval(
  task: Pick<FleetTask, "status">,
  delivery: Pick<FleetDelivery, "acceptance"> | null,
): { key: "items_approved" | "items_open" | "waiting" | "deciding" | "done" | "not_yet"; approved: number; total: number } {
  const a = delivery?.acceptance;
  const counts = { approved: a?.approved ?? 0, total: a?.total ?? 0 };
  if (a?.structured && a.total > 0) return { key: a.approved >= a.total ? "items_approved" : "items_open", ...counts };
  if (task.status === "review_ready") return { key: "waiting", ...counts };
  if (task.status === "needs_decision") return { key: "deciding", ...counts };
  return { key: task.status === "done" ? "done" : "not_yet", ...counts };
}
