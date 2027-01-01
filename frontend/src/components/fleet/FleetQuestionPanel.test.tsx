// @vitest-environment jsdom

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import en from "@/i18n/en.json";
import zh from "@/i18n/zh-TW.json";
import { describeEvent } from "@/lib/fleet";
import { FleetApiError, fleetApi } from "@/lib/fleetApi";
import type { FleetEvent, FleetQuestion, FleetTask } from "@/types/fleet";
import FleetActions from "./FleetActions";

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const option = (label: string, recommended = false) => ({ label, description: `${label} 的說明`, recommended });
const two: FleetQuestion = {
  id: "17",
  intro: "",
  fallback_reason: "",
  items: [
    { question: "要不要支援？", options: [option("不支援", true), option("支援")] },
    { question: "做捷徑嗎？", options: [option("不做"), option("要做")] },
  ],
};
const one: FleetQuestion = { ...two, items: [two.items[0]] };
const task = (question: FleetQuestion | null) =>
  ({ id: "t1", status: "needs_decision", session_id: "", actions: ["reply", "retry", "discard"], question }) as unknown as FleetTask;

let container: HTMLDivElement;
let root: Root;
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
});

const render = (q: FleetQuestion | null) => act(async () => root.render(<FleetActions task={task(q)} />));
const pick = (at: string) => act(async () => container.querySelector<HTMLButtonElement>(`[data-option="${at}"]`)!.click());
const sendButton = () => container.querySelector<HTMLButtonElement>('[data-testid="fleet-question-send"]')!;
async function type(index: number, value: string) {
  const area = container.querySelectorAll<HTMLTextAreaElement>('[data-testid="fleet-question"] textarea')[index];
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")!.set!.call(area, value);
    area.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

describe("FleetQuestionPanel", () => {
  it("sends several answers together, once every question has one", async () => {
    const answer = vi.spyOn(fleetApi, "answerQuestion").mockResolvedValue(task(null));
    const other = vi.spyOn(fleetApi, "act");
    await render(two);
    expect(container.textContent).toContain("建議");
    expect(sendButton().disabled).toBe(true);
    await pick("1.1");
    expect(answer).not.toHaveBeenCalled();
    expect(container.querySelector('[data-option="1.1"]')!.getAttribute("aria-pressed")).toBe("true");
    expect(container.textContent).toContain("第 2 題還沒有回答");
    await type(1, "先不要，之後再說");
    await act(async () => sendButton().click());
    expect(answer).toHaveBeenCalledExactlyOnceWith("t1", "17", [{ option: 1, text: "" }, { option: 0, text: "先不要，之後再說" }], "");
    expect(other).not.toHaveBeenCalled();
  });

  it("lets a note on all of it stand in for the answers", async () => {
    const answer = vi.spyOn(fleetApi, "answerQuestion").mockResolvedValue(task(null));
    await render(two);
    await type(2, "兩個都照你的建議");
    await act(async () => sendButton().click());
    expect(answer.mock.calls[0][3]).toBe("兩個都照你的建議");
  });

  it("sends a single question on the press, with the note written before it", async () => {
    const answer = vi.spyOn(fleetApi, "answerQuestion").mockResolvedValue(task(null));
    await render(one);
    await type(0, "但要附連結");
    await pick("1.2");
    expect(answer).toHaveBeenCalledExactlyOnceWith("t1", "17", [{ option: 2, text: "但要附連結" }], "");
  });

  it("says so when the question is no longer open, and reads the task again", async () => {
    vi.spyOn(fleetApi, "answerQuestion").mockRejectedValue(new FleetApiError(409, "question_stale", "raw"));
    const reload = vi.spyOn(fleetApi, "getTask").mockResolvedValue(task(null));
    await render(one);
    await pick("1.1");
    expect(container.textContent).toContain("沒有送出");
    expect(container.textContent).not.toContain("raw");
    expect(reload).toHaveBeenCalledWith("t1");
  });

  it("shows agent text as text", async () => {
    await render({ ...one, items: [{ question: "<b>x</b>", options: [option("<a href='x'>y</a>"), option("z")] }] });
    expect(container.querySelector('[data-testid="fleet-question"] b, [data-testid="fleet-question"] a')).toBeNull();
  });

  it("leaves a plain question as it was, and explains refused options", async () => {
    await render(null);
    expect(container.querySelector('[data-testid="fleet-question"]')).toBeNull();
    expect(container.querySelector('[data-action="reply"]')).not.toBeNull();
    await render({ id: "18", intro: "1. x", items: [], fallback_reason: "too_many_options" });
    expect(container.querySelector('[data-testid="fleet-question"]')).toBeNull();
    expect(container.querySelector('[data-testid="fleet-question-fallback"]')!.textContent).toContain("選項數超過上限");
  });

  it("describes the recorded answer and has the same texts in both languages", () => {
    const payload = { items: [{ question: "要不要支援？", selected: "不支援", text: "附連結" }, { question: "做捷徑嗎？" }], note: "先這樣" };
    const event = { id: 1, type: "question.answered", payload_json: JSON.stringify(payload) } as FleetEvent;
    expect(describeEvent(event)).toBe("要不要支援？ → 不支援 — 附連結 · 做捷徑嗎？ → … · 先這樣");
    expect(Object.keys(en.fleet.question)).toEqual(Object.keys(zh.fleet.question));
  });
});
