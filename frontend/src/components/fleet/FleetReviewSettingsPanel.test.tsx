// @vitest-environment jsdom

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { setApiToken } from "@/lib/fleetApi";
import FleetProjects from "@/pages/FleetProjects";
import { useFleetStore } from "@/stores/fleetStore";
import type { FleetProject } from "@/types/fleet";

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

// A stand-in for the server: two projects without any task, each with its own
// review settings, behind the real API client and the real page.
type Stored = { enabled: boolean; max_rounds: number | null; budget_usd: number | null };
let stored: Record<string, Stored>;
let puts: { url: string; body: unknown; auth: string | null }[];
let onGet: (id: string) => Response | Promise<Response> | null;
let onPut: (id: string, apply: () => Response) => Response | Promise<Response>;

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const settingsOf = (id: string) => {
  const s = stored[id];
  return {
    project_id: id, enabled: s.enabled, max_rounds: s.max_rounds ?? 3, budget_usd: s.budget_usd ?? 5, read_paths: [],
    defaults: { enabled: false, max_rounds: 3, budget_usd: 5 },
    overrides: { enabled: s.enabled || null, max_rounds: s.max_rounds, budget_usd: s.budget_usd },
  };
};
const project = (id: string, updated = "2026-01-01T00:00:00Z") =>
  ({ id, name: id, repo_path: `/repos/${id}`, trust_mode: "local-only", default_branch: "main", verify_commands: ["true"], max_concurrent: 1, budget: null, topics: [], updated_at: updated }) as unknown as FleetProject;

let root: Root;
let container: HTMLDivElement;
const card = (id: string) => container.querySelector<HTMLElement>(`[data-project="${id}"]`)!;
const panel = (id: string) => card(id).querySelector<HTMLElement>('[data-testid="review-settings"]')!;
const within = <T extends HTMLElement>(id: string, sel: string) => panel(id).querySelector<T>(sel);
const toggle = (id: string) => within<HTMLButtonElement>(id, '[role="switch"]')!;
const field = (id: string, name: string) => within<HTMLInputElement>(id, `[data-limit="${name}"] input`)!;
const message = (id: string) => within(id, '[data-testid="review-message"]')?.textContent ?? "";
const click = (el: HTMLElement) => act(async () => el.click());
const type = (el: HTMLInputElement, value: string) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(el, value);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
async function open() {
  container = document.createElement("div");
  document.body.append(container);
  root = createRoot(container);
  await act(async () => root.render(<MemoryRouter><FleetProjects /></MemoryRouter>));
}
async function refreshPage() {
  await act(async () => root.unmount());
  container.remove();
  await open();
}

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});
beforeEach(async () => {
  stored = { app: { enabled: false, max_rounds: null, budget_usd: null }, web: { enabled: false, max_rounds: null, budget_usd: 2 } };
  puts = [];
  onGet = () => null;
  onPut = (_id, apply) => apply();
  // Node's own localStorage hides jsdom's.
  const kept = new Map<string, string>();
  vi.stubGlobal("localStorage", {
    getItem: (k: string) => kept.get(k) ?? null,
    setItem: (k: string, v: string) => void kept.set(k, v),
    removeItem: (k: string) => void kept.delete(k),
  });
  setApiToken("secret");
  vi.stubGlobal("fetch", async (url: string, init: RequestInit = {}) => {
    const id = /^\/api\/fleet\/projects\/([^/]+)\/review$/.exec(url)?.[1];
    if (!id) return json({ configured: false, tools: [], worktrees: [] });
    if (init.method !== "PUT") return (await onGet(id)) ?? json(settingsOf(id));
    const body = JSON.parse(String(init.body)) as Partial<Stored>;
    const auth = new Headers(init.headers).get("Authorization");
    puts.push({ url, body, auth });
    if (auth !== "Bearer secret") return json({ error: "a valid API token is required", code: "unauthorized" }, 401);
    return onPut(id, () => {
      Object.assign(stored[id], body);
      return json(settingsOf(id));
    });
  });
  useFleetStore.setState({ loaded: true, unavailable: "", tasks: {}, projects: [project("app"), project("web")], load: async () => {} });
  await open();
});
afterEach(async () => {
  await act(async () => root.unmount());
  container.remove();
  vi.unstubAllGlobals();
});

describe("project AI review settings", () => {
  it("turns one project's review on, without touching the other, and survives a page refresh", async () => {
    expect(toggle("app").getAttribute("aria-checked")).toBe("false");
    await click(toggle("app"));
    expect(puts).toEqual([{ url: "/api/fleet/projects/app/review", body: { enabled: true }, auth: "Bearer secret" }]);
    expect(message("app")).toContain("已儲存");
    expect(message("web")).toBe("");
    await refreshPage();
    expect(toggle("app").getAttribute("aria-checked")).toBe("true");
    expect(toggle("web").getAttribute("aria-checked")).toBe("false");
    expect(stored.web).toEqual({ enabled: false, max_rounds: null, budget_usd: 2 });
  });

  it("saves the limits, shows their source and restores the global default", async () => {
    expect(within("app", '[data-limit="max_rounds"]')!.textContent).toContain("目前生效：3 輪 · 沿用全域預設");
    await type(field("app", "max_rounds"), "5");
    await type(field("app", "budget_usd"), "2.5");
    await click(within("app", '[data-testid="review-save"]')!);
    expect(puts[0].body).toEqual({ max_rounds: 5, budget_usd: 2.5 });
    expect(within("app", '[data-limit="max_rounds"]')!.textContent).toContain("目前生效：5 輪 · 專案自訂 （全域預設 3 輪）");

    // Restoring one limit keeps what is being typed in the other.
    await type(field("app", "budget_usd"), "9");
    await click(within("app", '[data-limit="max_rounds"] [data-testid="review-restore"]')!);
    expect(puts[1].body).toEqual({ max_rounds: null });
    expect(field("app", "max_rounds").value).toBe("");
    expect(field("app", "budget_usd").value).toBe("9");
    expect(stored.app).toEqual({ enabled: false, max_rounds: null, budget_usd: 2.5 });
  });

  it("refuses invalid input before sending it", async () => {
    await type(field("app", "max_rounds"), "1.5");
    await type(field("app", "budget_usd"), "0");
    expect(within<HTMLButtonElement>("app", '[data-testid="review-save"]')!.disabled).toBe(true);
    expect(panel("app").textContent).toContain("請輸入 1 以上的整數");
    expect(panel("app").textContent).toContain("請輸入大於 0 的金額");
    await act(async () => void panel("app").querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    expect(puts).toEqual([]);
  });

  it("sends one request for a double click", async () => {
    let finish = () => {};
    onPut = (_id, apply) => new Promise((resolve) => { finish = () => resolve(apply()); });
    await act(async () => {
      toggle("app").click();
      toggle("app").click();
    });
    await click(toggle("app"));
    expect(puts).toHaveLength(1);
    // Not shown as on until the server has said so.
    expect(toggle("app").getAttribute("aria-checked")).toBe("false");
    await act(async () => finish());
    expect(toggle("app").getAttribute("aria-checked")).toBe("true");
  });

  it("asks for the token when refused, and keeps the old state", async () => {
    setApiToken("wrong");
    await click(toggle("app"));
    expect(toggle("app").getAttribute("aria-checked")).toBe("false");
    expect(message("app")).toContain("未儲存：需要有效的 API token");
    expect(stored.app.enabled).toBe(false);
    await type(within<HTMLInputElement>("app", 'input[type="password"]')!, "secret");
    await click([...panel("app").querySelectorAll("button")].find((b) => b.textContent === "儲存 token")!);
    await click(toggle("app"));
    expect(toggle("app").getAttribute("aria-checked")).toBe("true");
  });

  it("does not claim success for a failed save or another project's reply", async () => {
    onPut = () => json({ error: "disk full", code: "internal" }, 500);
    await click(toggle("app"));
    expect(message("app")).toContain("disk full");
    expect(toggle("app").getAttribute("aria-checked")).toBe("false");

    onPut = () => json({ ...settingsOf("web"), enabled: true });
    await click(toggle("app"));
    expect(message("app")).toContain("不符");
    expect(toggle("app").getAttribute("aria-checked")).toBe("false");
  });

  it("checks what is stored after a lost connection", async () => {
    onPut = (_id, apply) => {
      apply();
      throw new TypeError("connection lost");
    };
    await click(toggle("app"));
    expect(toggle("app").getAttribute("aria-checked")).toBe("true");
    expect(message("app")).toContain("重新讀取後確認已儲存");

    // Neither the save nor the read came back: unknown, not the old value.
    onGet = () => { throw new TypeError("offline"); };
    onPut = () => { throw new TypeError("offline"); };
    await click(toggle("app"));
    expect(panel("app").dataset.state).toBe("unknown");
  });

  it("shows an unreadable status as unknown, per project, and retries", async () => {
    onGet = (id) => (id === "app" ? json({ error: "boom", code: "internal" }, 500) : null);
    await refreshPage();
    expect(panel("app").textContent).toContain("狀態未知");
    expect(toggle("app")).toBeNull();
    expect(toggle("web")).not.toBeNull();
    onGet = () => null;
    await click(within("app", '[data-testid="review-reload"]')!);
    expect(toggle("app").getAttribute("aria-checked")).toBe("false");
  });

  it("keeps unsaved project fields when the review change touches the project", async () => {
    const name = card("app").querySelector<HTMLInputElement>("input")!;
    await type(name, "New name");
    await click(toggle("app"));
    await act(async () => useFleetStore.setState({ projects: [project("app", "2026-01-02T00:00:00Z"), project("web")] }));
    expect(card("app").querySelector<HTMLInputElement>("input")!.value).toBe("New name");
    expect(toggle("app").getAttribute("aria-checked")).toBe("true");
  });

  it("explains the two budgets, rework, timing and what the switch does not do, in both languages", async () => {
    const text = () => panel("app").textContent ?? "";
    for (const s of ["審查預算和開發預算分開", "自動退修與人工接手", "何時生效", "不會開啟自動合併或部署"]) expect(text()).toContain(s);
    await act(async () => void (await i18n.changeLanguage("en")));
    expect(text()).toContain("does not turn on automatic merging or deployment");
    expect(text()).not.toMatch(/fleet\.review|[\u4e00-\u9fff]/);
    await act(async () => void (await i18n.changeLanguage("zh-TW")));
  });
});
