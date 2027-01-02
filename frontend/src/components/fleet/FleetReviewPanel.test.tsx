// @vitest-environment jsdom

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { fleetApi } from "@/lib/fleetApi";
import type { FleetDelivery, FleetReviewRound, FleetTask, FleetTaskReviews } from "@/types/fleet";
import FleetReviewPanel from "./FleetReviewPanel";

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const round = (over: Partial<FleetReviewRound>): FleetReviewRound => ({
  id: 1, round: 1, status: "changes_requested", base_sha: "aaaaaaaaaa", head_sha: "bbbbbbbbbb", dirty: false, verify_attempt: 1,
  findings: [], checks: [], cost_usd: 0.4, input_tokens: 1000, output_tokens: 200, started_at: "2026-01-01T00:00:00Z", ...over,
});
const view = (rounds: FleetReviewRound[], over: Partial<FleetTaskReviews> = {}): FleetTaskReviews => ({
  task_id: "t1", enabled: true, rounds, cost_usd: rounds.reduce((n, r) => n + r.cost_usd, 0), max_rounds: 3, budget_usd: 5,
  result: rounds.at(-1)?.status ?? "none", ...over,
});
const task = (over: Partial<FleetTask> = {}) => ({ id: "t1", status: "review_ready", status_reason: "", updated_at: "1", ...over }) as FleetTask;
const delivery = { acceptance: { structured: true, approved: 1, total: 2 }, acceptance_items: [{ id: "item-1", text: "登入可用" }] } as unknown as FleetDelivery;

let root: Root;
let container: HTMLDivElement;
const q = (id: string) => container.querySelector<HTMLElement>(`[data-testid="${id}"]`);
const render = (t = task(), d: FleetDelivery | null = null, attempt = 1) =>
  act(async () => root.render(<MemoryRouter><FleetReviewPanel task={t} delivery={d} latestAttempt={attempt} /></MemoryRouter>));

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});
beforeEach(() => {
  container = document.createElement("div");
  root = createRoot(container);
});
afterEach(async () => {
  await act(async () => root.unmount());
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe("task AI review", () => {
  it("keeps a passed review apart from the owner's approval, with use against the limits", async () => {
    vi.spyOn(fleetApi, "getTaskReviews").mockResolvedValue(view([round({}), round({ id: 2, round: 2, status: "passed", outcome: "passed" })]));
    await render(task(), delivery);
    expect(q("review-result")!.textContent).toBe("通過");
    expect(q("review-human")!.textContent).toBe("驗收項目尚未全部核准（1/2）");
    expect(container.textContent).toContain("AI 審查通過不代表人工核准");
    expect(q("review-rounds-used")!.textContent).toBe("2 / 3");
    expect(q("review-cost")!.textContent).toBe("$0.80 / $5.00");
    expect(container.textContent).toContain("專案已開啟");
  });

  it("opens a round to its findings and evidence", async () => {
    vi.spyOn(fleetApi, "getTaskReviews").mockResolvedValue(
      view([round({
        outcome: "rework_dispatched",
        findings: [{ id: "f1", severity: "blocker", file: "auth.go", line: 42, reason: "密碼未檢查", required_fix: "加上檢查", evidence: "diff 第 3 段" }],
        checks: [{ item: "item-1", result: "not_met", evidence: "沒有測試" }],
      })]),
    );
    await render(task({ status: "running" }), delivery);
    expect(q("review-result")!.textContent).toBe("退修");
    expect(q("review-finding")).toBeNull();
    await act(async () => [...container.querySelectorAll("button")].find((b) => b.textContent?.includes("第 1 輪審查"))!.click());
    for (const s of ["阻擋", "auth.go:42", "密碼未檢查", "加上檢查", "diff 第 3 段"]) expect(q("review-finding")!.textContent).toContain(s);
    for (const s of ["不符合", "登入可用", "沒有測試"]) expect(q("review-check")!.textContent).toContain(s);
  });

  it("names every state, and why the owner is asked", async () => {
    const get = vi.spyOn(fleetApi, "getTaskReviews");
    const cases: [FleetTaskReviews, string][] = [
      [view([]), "未審查"],
      [view([round({ status: "running" })]), "審查中"],
      [view([round({ status: "needs_human", outcome: "escalated: the reviewer asks for the owner" })]), "需人工處理"],
      [view([round({ status: "error", error: "reviewer timed out" })]), "錯誤"],
    ];
    for (const [i, [v, label]] of cases.entries()) {
      get.mockResolvedValue(v);
      await render(task({ updated_at: String(i + 10) }));
      expect(q("review-result")!.textContent).toBe(label);
    }
    get.mockResolvedValue(view([], { enabled: false }));
    await render(task({ updated_at: "99" }));
    expect(container.textContent).toContain("專案已關閉");
    expect(container.textContent).toContain("這個專案沒有開啟獨立 AI 審查");
  });

  it("shows the owner's decision without calling it a pass", async () => {
    const waiver = { actor: "42", at: "2027-01-02T13:26:56Z", base_sha: "a", head_sha: "f5ad0b5cb83a", tree_sha: "t", evidence_sha256: "e", dirty: false, round: 1 };
    const rounds = [round({ outcome: "escalated: review rounds used up (3 of 3) without a pass" })];
    const get = vi.spyOn(fleetApi, "getTaskReviews").mockResolvedValue(view(rounds, { waiver }));
    await render(task(), delivery);
    expect(q("review-result")!.textContent).toBe("需人工處理");
    expect(q("review-waiver")!.textContent).toContain("f5ad0b5c");
    expect(q("review-waiver")!.textContent).toContain("AI 審查沒有通過這個版本");
    expect(q("review-human")!.textContent).toBe("驗收項目尚未全部核准（1/2）");
    get.mockResolvedValue(view(rounds, { waiver: { ...waiver, superseded_at: "2027-01-02T14:00:00Z" } }));
    await render(task({ updated_at: "2" }), delivery);
    expect(q("review-waiver")!.textContent).toContain("不再適用");
  });

  it("drops a known pass when it can no longer be read, and retries", async () => {
    const get = vi.spyOn(fleetApi, "getTaskReviews").mockResolvedValue(view([round({ status: "passed" })]));
    await render();
    get.mockRejectedValue(new Error("boom"));
    await render(task({ updated_at: "2" }));
    expect(q("review-result")).toBeNull();
    expect(q("review-failed")!.textContent).toContain("狀態未知：boom");
    expect(q("review-human")!.textContent).toContain("尚未核准");
    get.mockResolvedValue(view([], { task_id: "t2" }));
    await act(async () => q("review-failed")!.querySelector("button")!.click());
    expect(q("review-result")).toBeNull();
    get.mockResolvedValue(view([]));
    await act(async () => q("review-failed")!.querySelector("button")!.click());
    expect(q("review-result")!.textContent).toBe("未審查");
  });

  it("notices a round that starts and ends while the task waits", async () => {
    vi.useFakeTimers();
    const get = vi.spyOn(fleetApi, "getTaskReviews").mockResolvedValue(view([]));
    await render();
    get.mockResolvedValue(view([round({ status: "running" })]));
    await act(async () => void (await vi.advanceTimersByTimeAsync(10_000)));
    expect(q("review-result")!.textContent).toBe("審查中");
    get.mockResolvedValue(view([round({ status: "passed" })]));
    await act(async () => void (await vi.advanceTimersByTimeAsync(10_000)));
    expect(q("review-result")!.textContent).toBe("通過");
  });

  it("says when the result does not cover the latest verification", async () => {
    vi.spyOn(fleetApi, "getTaskReviews").mockResolvedValue(view([round({ status: "passed", verify_attempt: 1 })]));
    await render(task(), null, 2);
    expect(q("review-outdated")).not.toBeNull();
  });
});
