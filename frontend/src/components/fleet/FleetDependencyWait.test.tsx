// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import en from "@/i18n/en.json";
import zh from "@/i18n/zh-TW.json";
import type { FleetDependencyState, FleetDependencyWait, FleetTask } from "@/types/fleet";

const api = vi.hoisted(() => ({ act: vi.fn(), closeIssue: vi.fn(), getTask: vi.fn(), getDigest: vi.fn() }));
vi.mock("@/lib/fleetApi", async (original) => ({ ...(await original<typeof import("@/lib/fleetApi")>()), fleetApi: api }));

import FleetTaskCard from "./FleetTaskCard";
import { describeEvent, groupByColumn, statusLabelKey } from "@/lib/fleet";
import { useFleetStore } from "@/stores/fleetStore";

const STATES: FleetDependencyState[] = ["open", "close_pending", "not_completed", "cycle", "self", "not_landed", "issue_busy", "containment_not_ready", "unknown"];

const wait = (over: Partial<FleetDependencyWait> = {}): FleetDependencyWait => ({
  state: "open",
  blockers: [
    { issue: 309, state: "open", detail: "", url: "https://github.com/acme/app/issues/309" },
    { issue: 308, state: "not_completed", detail: "not_planned", url: "" },
  ],
  detail: "", since: "2026-01-01T10:00:00Z", checked_at: "2026-01-01T10:05:00Z", ...over,
});

function task(over: Partial<FleetTask> = {}): FleetTask {
  return {
    id: "w1", project_id: "app", project_name: "My App", shape: "ship", goal: "接上第二段", source_kind: "issue", issue_number: 310,
    trust_mode: "local-only", model: "", priority: 0, status: "queued", status_reason: "waiting on #309: open", actions: ["recheck", "cancel"],
    liveness: "unknown", branch: "", worktree_path: "", session_id: "", pr_url: "", pr_number: 0, input_tokens: 0, output_tokens: 0,
    cost_usd: 0, budget_cost_usd: 0, created_at: "2026-01-01T10:00:00Z", updated_at: "2026-01-01T10:00:00Z", started_at: null,
    finished_at: null, last_activity_at: null, dependency_wait: wait(), ...over,
  };
}

let container: HTMLDivElement;
let root: Root;

/** Draws the card from the store, as the board does. */
function StoreCard() {
  const current = useFleetStore((s) => s.tasks.w1);
  return current ? <FleetTaskCard task={current} /> : null;
}

const button = (action: string) => container.querySelector<HTMLButtonElement>(`[data-action="${action}"]`);

beforeEach(async () => {
  (globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }).IS_REACT_ACT_ENVIRONMENT = true;
  await i18n.changeLanguage("zh-TW");
  for (const fn of Object.values(api)) fn.mockReset();
  api.getDigest.mockResolvedValue(null);
  useFleetStore.setState({ tasks: { w1: task() }, lastEventId: 0 });
  container = document.body.appendChild(document.createElement("div"));
  root = createRoot(container);
  await act(async () => root.render(<MemoryRouter><StoreCard /></MemoryRouter>));
});

afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
});

describe("a task waiting on dependencies", () => {
  it("sits in the queued column under its own label", () => {
    expect(groupByColumn([task()]).queued).toHaveLength(1);
    expect(statusLabelKey(task())).toBe("fleet.wait.label");
    expect(statusLabelKey(task({ dependency_wait: null }))).toBe("fleet.status.queued");
    expect(container.textContent).toContain("等待相依");
    expect(container.textContent).not.toContain("waiting on #309");
  });

  it("links each blocking issue, outside the link to the task", () => {
    const link = container.querySelector<HTMLAnchorElement>('[data-blocker="309"] a')!;
    expect(link.href).toBe("https://github.com/acme/app/issues/309");
    expect(link.parentElement!.closest("a")).toBeNull();
    expect(container.querySelector('[data-blocker="308"]')?.textContent).toContain("未完成就關單");
    expect(container.querySelector('[data-blocker="308"] a')).toBeNull();
  });

  it("checks again and shows the answer", async () => {
    api.act.mockResolvedValue(task({ dependency_wait: wait({ state: "unknown", detail: "HTTP 502", blockers: [{ issue: 309, state: "unknown", detail: "HTTP 502", url: "" }] }) }));
    await act(async () => button("recheck")!.click());
    expect(api.act).toHaveBeenCalledWith("w1", "recheck", undefined);
    expect(container.querySelector('[data-testid="dependency-wait"]')?.getAttribute("data-state")).toBe("unknown");
    expect(container.textContent).toContain("HTTP 502");
  });

  const pending = () =>
    wait({
      state: "close_pending",
      blockers: [{ issue: 309, state: "close_pending", detail: "", url: "", task_id: "t9", issue_open: { reason: "not_authorized", detail: "" } }],
    });
  const merged = (issue_open: FleetTask["issue_open"]) => task({ id: "t9", issue_number: 309, status: "done", dependency_wait: null, actions: [], issue_open });
  const show = (w: FleetDependencyWait) => act(async () => useFleetStore.setState({ tasks: { w1: task({ dependency_wait: w }) } }));

  it("names the finished task and closes its issue from here", async () => {
    await show(pending());
    const blocker = container.querySelector('[data-blocker="309"]')!;
    expect(blocker.textContent).toContain("只差關閉 issue");
    expect(blocker.querySelector('a[href="/fleet/tasks/t9"]')).not.toBeNull();
    api.closeIssue.mockResolvedValue(merged(null));
    await act(async () => button("close-issue")!.click());
    expect(api.closeIssue).toHaveBeenCalledWith("t9");
    expect(container.querySelector('[data-testid="issue-closed"]')?.textContent).toContain("#309");
    expect(button("close-issue")).toBeNull();
  });

  it("explains the manual push and rechecks the remote before closing", async () => {
    const local = merged({ reason: "local_only", detail: "" });
    await act(async () => useFleetStore.setState({ tasks: { w1: local } }));
    expect(container.textContent).toContain("請先用 Git 將目標分支推送到遠端");
    expect(button("close-issue")?.textContent).toBe("重新檢查並關閉 #309");
    api.closeIssue.mockResolvedValueOnce(local).mockResolvedValueOnce(merged(null));
    await act(async () => button("close-issue")!.click());
    expect(api.closeIssue).toHaveBeenCalledWith("t9");
    expect(container.textContent).toContain("沒有關閉 issue #309");
    expect(container.textContent).toContain("不會推送程式碼");
    await act(async () => button("close-issue")!.click());
    expect(button("close-issue")).toBeNull();
    expect(container.textContent).not.toContain("不會推送程式碼");
  });

  it("says why the issue was not closed", async () => {
    await show(pending());
    api.closeIssue.mockResolvedValue(merged({ reason: "items_open", detail: "2" }));
    await act(async () => button("close-issue")!.click());
    expect(container.querySelector('[data-testid="issue-open"]')?.textContent).toContain("沒有關閉 issue #309：仍有 2 項驗收條件未完成");
    api.closeIssue.mockRejectedValue(new Error("gh: 502"));
    await act(async () => button("close-issue")!.click());
    expect(container.textContent).toContain("gh: 502");
    // Something else changed since: the old answer no longer stands.
    const later = pending();
    later.blockers[0].issue_open = { reason: "checks_failed", detail: "" };
    await show(later);
    expect(container.querySelector('[data-testid="issue-open"]')?.textContent).toContain("仍開著：驗收未通過");
    expect(button("close-issue")).not.toBeNull();
  });

  it("shows on a merged task's own card why its issue is open", async () => {
    await act(async () => useFleetStore.setState({ tasks: { w1: merged({ reason: "not_authorized", detail: "" }) } }));
    expect(container.textContent).toContain("issue #309 仍開著：專案沒有開啟自動關閉");
    expect(button("close-issue")!.closest("a")).toBeNull();
    await act(async () => useFleetStore.setState({ tasks: { w1: merged(null) } }));
    expect(container.querySelector('[data-testid="issue-open"]')).toBeNull();
  });

  it("asks before it cancels", async () => {
    await act(async () => button("cancel")!.click());
    expect(api.act).not.toHaveBeenCalled();
    expect(document.body.textContent).toContain("取消這個任務？");
  });

  it("turns into an ordinary queued task when the release event arrives", async () => {
    api.getTask.mockResolvedValue(task({ dependency_wait: null, status_reason: "dependencies met", actions: ["cancel"] }));
    await act(async () => {
      useFleetStore.getState().handleWsEvent({
        type: "fleet.status", timestamp: "", data: { id: 5, task_id: "w1", type: "status" },
      } as unknown as Parameters<ReturnType<typeof useFleetStore.getState>["handleWsEvent"]>[0]);
    });
    expect(container.querySelector('[data-testid="dependency-wait"]')).toBeNull();
    expect(container.textContent).toContain("排隊中");
  });

  it("describes the wait in the task's history", () => {
    const data = { state: "open", blockers: [{ issue: 309, state: "open" }, { issue: 308, state: "open" }] };
    const event = (type: string, payload: unknown) => ({ id: 1, task_id: "w1", project_id: "app", type, created_at: null, payload_json: JSON.stringify(payload) });
    expect(describeEvent(event("hold", { reason: "waiting on #309, #308: open", data }))).toBe("#309, #308 · open");
    expect(describeEvent(event("hold", { reason: "waiting on #309" }))).toBe("waiting on #309");
    // Written before alice-core had holds.
    expect(describeEvent(event("dependency.waiting", data))).toBe("#309, #308 · open");
  });

  it("has words for every state in both languages", () => {
    for (const words of [zh.fleet.wait, en.fleet.wait] as Record<string, string>[]) {
      for (const state of STATES) {
        expect(words[`state_${state}`]).toBeTruthy();
        expect(words[`blocker_${state}`]).toBeTruthy();
      }
    }
    expect(Object.keys(zh.fleet.wait).sort()).toEqual(Object.keys(en.fleet.wait).sort());
    expect(Object.keys(zh.fleet.issue_open).sort()).toEqual(Object.keys(en.fleet.issue_open).sort());
  });
});
