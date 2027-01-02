import { describe, expect, it } from "vitest";
import type { FleetReviewRound, FleetReviewSettings, FleetTaskReviews } from "@/types/fleet";
import { ciChecks, humanApproval, parseReviewLimit, reviewChangeApplied, reviewDraft, reviewLimitsChange, reviewOutdated, reviewState } from "./fleetReview";

const settings = (over: Partial<FleetReviewSettings> = {}): FleetReviewSettings => ({
  project_id: "app", enabled: false, max_rounds: 3, budget_usd: 5, read_paths: [],
  defaults: { enabled: false, max_rounds: 3, budget_usd: 5 },
  overrides: { enabled: null, max_rounds: null, budget_usd: null }, ...over,
});
const round = (over: Partial<FleetReviewRound>): FleetReviewRound => ({
  id: 1, round: 1, status: "passed", base_sha: "b", head_sha: "h", dirty: false, verify_attempt: 1, findings: [], checks: [],
  cost_usd: 0, input_tokens: 0, output_tokens: 0, started_at: "2026-01-01T00:00:00Z", ...over,
});
const view = (...rounds: FleetReviewRound[]): FleetTaskReviews => ({
  task_id: "t", enabled: true, rounds, cost_usd: 0, max_rounds: 3, budget_usd: 5, result: rounds.at(-1)?.status ?? "none",
});
const at = (status: "review_ready" | "needs_decision" | "running" | "done", status_reason = "") => ({ status, status_reason }) as const;

describe("review limits", () => {
  it("accepts only what the server would", () => {
    expect(parseReviewLimit("max_rounds", " ")).toBeNull();
    expect(parseReviewLimit("max_rounds", "5")).toBe(5);
    for (const bad of ["0", "-1", "1.5", "1e2", "abc", "2147483648"]) expect(parseReviewLimit("max_rounds", bad), bad).toBeUndefined();
    expect(parseReviewLimit("budget_usd", "$2.50")).toBe(2.5);
    expect(parseReviewLimit("budget_usd", ".5")).toBe(0.5);
    for (const bad of ["0", "-1", "0x10", "1e400", "Infinity", "5 usd", ".", "$"]) expect(parseReviewLimit("budget_usd", bad), bad).toBeUndefined();
  });

  it("sends only what differs, and null to inherit again", () => {
    const s = settings({ max_rounds: 5, overrides: { enabled: null, max_rounds: 5, budget_usd: null } });
    expect(reviewLimitsChange(s, reviewDraft(s))).toEqual({ change: {}, invalid: [] });
    expect(reviewLimitsChange(s, { max_rounds: "", budget_usd: "2" }).change).toEqual({ max_rounds: null, budget_usd: 2 });
    expect(reviewLimitsChange(s, { max_rounds: "x", budget_usd: "0" }).invalid).toEqual(["max_rounds", "budget_usd"]);
  });

  it("does not take another project's reply, or an unchanged one, for success", () => {
    expect(reviewChangeApplied("app", settings({ enabled: true }), { enabled: true })).toBe(true);
    expect(reviewChangeApplied("web", settings({ enabled: true }), { enabled: true })).toBe(false);
    expect(reviewChangeApplied("app", settings(), { enabled: true })).toBe(false);
    expect(reviewChangeApplied("app", settings(), { max_rounds: 4 })).toBe(false);
  });
});

describe("review state", () => {
  it("tells every state apart", () => {
    const state = (v: FleetTaskReviews, task = at("review_ready")) => reviewState(v, task).state;
    expect(state(view())).toBe("none");
    expect(state(view(round({ status: "running" })))).toBe("running");
    expect(state(view(round({ status: "changes_requested", outcome: "rework_dispatched" })))).toBe("rework");
    expect(state(view(round({ status: "changes_requested" }), round({ id: 2, round: 2 })))).toBe("passed");
    expect(state(view(round({ status: "needs_human" })))).toBe("needs_human");
    expect(state(view(round({ status: "error", outcome: "escalated: x" })))).toBe("error");
    expect(state(view(round({ status: "something_new" })))).toBe("error");
  });

  it("shows a hand-over, with its reason, whatever the round said", () => {
    const used = "escalated: review rounds used up (1 of 1) without a pass";
    for (const status of ["changes_requested", "passed"]) {
      expect(reviewState(view(round({ status, outcome: used })), at("needs_decision"))).toEqual({
        state: "needs_human", reason: "review rounds used up (1 of 1) without a pass",
      });
    }
    // No round could start: only the task's own reason says so.
    expect(reviewState(view(), { status: "needs_decision", status_reason: "AI review: cannot read the task's snapshot" })).toEqual({
      state: "needs_human", reason: "cannot read the task's snapshot",
    });
    expect(reviewState(view(), { status: "needs_decision", status_reason: "budget" }).state).toBe("none");
  });

  it("lists the named checks first, then what else the pull request has", () => {
    const ci = { state: "waiting", head_sha: "h", deadline: "", required: [{ check: "unit" }, { check: "lint" }], after_pass: true };
    const webgl = { name: "WebGL", state: "pending", url: "u" };
    const lint = { name: "lint", state: "passed" };
    expect(ciChecks({ ...ci, checks: [webgl, lint] })).toEqual([{ name: "unit", state: "pending" }, lint, webgl]);
    expect(ciChecks({ ...ci, required: [], checks: null })).toEqual([]);
  });

  it("marks a result that later work has overtaken", () => {
    const passed = view(round({ verify_attempt: 2 }));
    expect(reviewOutdated(passed, at("review_ready"), 2)).toBe(false);
    expect(reviewOutdated(passed, at("review_ready"), 3)).toBe(true);
    expect(reviewOutdated(passed, at("running"), 2)).toBe(true);
    expect(reviewOutdated(view(round({ status: "changes_requested", verify_attempt: 2 })), at("running"), 2)).toBe(false);
  });

  it("keeps the owner's approval apart from the review", () => {
    const acceptance = (approved: number) => ({ acceptance: { structured: true, approved, total: 2 } }) as Parameters<typeof humanApproval>[1];
    expect(humanApproval(at("review_ready"), null).key).toBe("waiting");
    expect(humanApproval(at("review_ready"), acceptance(1)).key).toBe("items_open");
    expect(humanApproval(at("review_ready"), acceptance(2)).key).toBe("items_approved");
    expect(humanApproval(at("needs_decision"), null).key).toBe("deciding");
    expect(humanApproval(at("done"), null).key).toBe("done");
  });
});
