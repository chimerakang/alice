// @vitest-environment jsdom

import { act, useState } from "react";
import { createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { fleetApi } from "@/lib/fleetApi";
import { runnableSelection } from "@/lib/fleetContainment";
import type { FleetExternalAction, FleetTask } from "@/types/fleet";
import FleetActions from "./FleetActions";
import FleetContainmentPanel from "./FleetContainmentPanel";
import FleetTaskCard from "./FleetTaskCard";

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});
afterEach(() => vi.restoreAllMocks());

const action = (id: string, over: Partial<FleetExternalAction> = {}): FleetExternalAction => ({
  id, action: "issue.close", target: "#1", body: "", close_reason: "", reason: "",
  executable: true, executed: false, ok: false, error: "", ...over,
});

describe("runnableSelection", () => {
  const actions = [
    action("new"),
    action("failed", { executed: true }),
    action("done", { executed: true, ok: true }),
    action("manual", { executable: false }),
    action("unticked"),
  ];

  it("sends only ticked actions that can still run", () => {
    expect(runnableSelection(actions, new Set(["new", "failed", "done", "manual", "gone"]))).toEqual(["new", "failed"]);
  });

  it("selects nothing by default", () => {
    expect(runnableSelection(actions, new Set())).toEqual([]);
  });
});

/** The panel and the buttons, sharing the selection as the task page does. */
function Page({ task }: { task: FleetTask }) {
  const [selected, setSelected] = useState<Set<string>>(new Set());
  return (
    <>
      <FleetContainmentPanel task={task} selected={selected} onSelect={setSelected} />
      <FleetActions task={task} externalActionIds={runnableSelection(task.external_actions ?? [], selected)} />
    </>
  );
}

async function mount(node: React.ReactNode) {
  const container = document.createElement("div");
  const root = createRoot(container);
  await act(async () => root.render(node));
  return { container, done: () => act(async () => root.unmount()) };
}

describe("external actions", () => {
  const actions = [action("close", { target: "#5" }), action("comment", { action: "issue.comment", target: "#6", body: "hi" }), action("byhand", { action: "manual", executable: false })];

  it("runs with the approval only what was ticked", async () => {
    const task = { id: "t1", status: "review_ready", actions: ["approve"], external_actions: actions } as FleetTask;
    const act1 = vi.spyOn(fleetApi, "act").mockResolvedValue(task);
    const { container, done } = await mount(<Page task={task} />);
    const box = (id: string) => container.querySelector<HTMLInputElement>(`[data-action-id="${id}"] input`)!;
    expect(box("close").checked).toBe(false);
    expect(box("byhand").disabled).toBe(true);
    const approve = container.querySelector<HTMLButtonElement>('[data-action="approve"]')!;

    await act(async () => approve.click());
    expect(act1).toHaveBeenLastCalledWith("t1", "approve", undefined);

    await act(async () => box("comment").click());
    expect(container.querySelector('[data-testid="fleet-external-selected"]')?.textContent).toContain("1");
    await act(async () => approve.click());
    expect(act1).toHaveBeenLastCalledWith("t1", "approve", { external_action_ids: ["comment"] });
    await done();
  });

  it("can be retried once the task is done", async () => {
    const task = { id: "t1", status: "done", external_actions: [action("close", { executed: true, error: "boom" })] } as FleetTask;
    const run = vi.spyOn(fleetApi, "runExternalActions").mockResolvedValue(task);
    const { container, done } = await mount(<Page task={task} />);
    expect(container.textContent).toContain("boom");
    await act(async () => container.querySelector<HTMLInputElement>('[data-action-id="close"] input')!.click());
    await act(async () => container.querySelector<HTMLButtonElement>('[data-testid="fleet-external-actions"] button')!.click());
    expect(run).toHaveBeenCalledWith("t1", ["close"]);
    await done();
  });
});

describe("warnings", () => {
  const task = {
    id: "t1", project_id: "p", project_name: "p", shape: "ship", status: "review_ready", goal: "g", suspicious_count: 1,
    suspicions: [{ rule: "external_write", tool: "Bash", excerpt: "gh issue close 5" }, { rule: "my_rule", tool: "Bash", excerpt: "x" }],
  } as unknown as FleetTask;

  it("are listed on the task page, a configured rule by its own name", async () => {
    const { container, done } = await mount(<Page task={task} />);
    const text = container.querySelector('[data-testid="fleet-suspicions"]')?.textContent;
    expect(text).toContain("對外寫入指令");
    expect(text).toContain("gh issue close 5");
    expect(text).toContain("my_rule");
    await done();
  });

  it("mark the task's card", async () => {
    const { container, done } = await mount(<MemoryRouter><FleetTaskCard task={task} /></MemoryRouter>);
    expect(container.querySelector('[data-testid="fleet-card-suspicious"]')?.textContent).toContain("1");
    await done();
  });
});
