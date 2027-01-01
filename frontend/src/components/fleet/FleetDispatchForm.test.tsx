// @vitest-environment jsdom

import { act, type ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import type { FleetProject } from "@/types/fleet";

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const api = vi.hoisted(() => ({
  getProjectGitHub: vi.fn(),
  listProjectMilestones: vi.fn(),
  listProjectIssues: vi.fn(),
  dispatch: vi.fn(),
  createEpic: vi.fn(),
}));

vi.mock("@/lib/fleetApi", () => ({
  fleetApi: api,
  FleetApiError: class extends Error {
    code = "";
    constructor(message: string, code = "") {
      super(message);
      this.code = code;
    }
  },
  getApiToken: () => "",
  setApiToken: () => {},
}));
vi.mock("@/stores/fleetStore", () => ({ useFleetStore: () => () => {} }));
vi.mock("react-router-dom", () => ({
  Link: ({ to, children, ...rest }: { to: string; children: ReactNode }) => (
    <a href={to} {...rest}>
      {children}
    </a>
  ),
}));

import FleetDispatchForm, { dispatchRefusal } from "./FleetDispatchForm";
import { FleetApiError } from "@/lib/fleetApi";

let container: HTMLDivElement;
let root: Root;

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});

beforeEach(() => {
  vi.resetAllMocks();
  api.listProjectMilestones.mockResolvedValue([{ number: 1, title: "v1" }]);
  api.listProjectIssues.mockResolvedValue([]);
  api.dispatch.mockResolvedValue({ id: "t1" });
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(() => {
  act(() => root.unmount());
  container.remove();
});

async function render(githubAvailable = true, verify: string[] = ["go test ./..."]) {
  const project = { id: "app", name: "App", github_available: githubAvailable, verify_commands: verify } as FleetProject;
  await act(async () => root.render(<FleetDispatchForm projects={[project]} onClose={() => {}} />));
}

/** Sets a controlled field the way typing would, so React sees the change. */
async function type(el: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const set = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(el), "value")!.set!;
  await act(async () => {
    set.call(el, value);
    el.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

function expectCreateDisabled(reasonKey: string) {
  const box = container.querySelector<HTMLInputElement>('[data-testid="github-create-disabled"]')!;
  expect(box.disabled).toBe(true);
  expect(box.checked).toBe(false);
  expect(container.textContent).toContain(i18n.t(`fleet.dispatch.${reasonKey}`));
}

async function submitGoal() {
  await type(container.querySelector("textarea")!, "fix it");
  const buttons = container.querySelectorAll("button");
  await act(async () => buttons[buttons.length - 1].click());
}

describe("FleetDispatchForm GitHub section", () => {
  it.each([
    ["no remote", false, null, "github_reason_no_remote"],
    ["gh not logged in", true, { available: false, reason: "auth_required" }, "github_reason_auth_required"],
    ["check failed", true, null, "github_reason_check_failed"],
  ])("disables issue creation and dispatches as text: %s", async (_name, remote, status, reason) => {
    if (status) api.getProjectGitHub.mockResolvedValue(status);
    else api.getProjectGitHub.mockRejectedValue(new Error("boom"));
    await render(remote);
    expectCreateDisabled(reason);
    await submitGoal();
    expect(api.dispatch).toHaveBeenCalledWith({ project_id: "app", shape: "ship", goal: "fix it" });
  });

  it("offers open milestones and accepts a new name", async () => {
    api.getProjectGitHub.mockResolvedValue({ available: true, reason: "" });
    await render();
    const milestone = container.querySelector<HTMLInputElement>('input[list="fleet-milestones"]')!;
    const offered = [...container.querySelectorAll<HTMLOptionElement>("#fleet-milestones option")].map((o) => o.value);
    expect(offered).toEqual(["v1"]);
    await type(milestone, "v2 new");
    await submitGoal();
    expect(api.dispatch).toHaveBeenCalledWith({
      project_id: "app", shape: "ship", goal: "fix it", create_issue: true, milestone: "v2 new",
    });
  });
});

it("creates an epic without dispatching and selects it even if the refreshed list is stale", async () => {
  api.getProjectGitHub.mockResolvedValue({ available: true, reason: "" });
  let finish!: (reply: { number: number; title: string }) => void;
  api.createEpic.mockReturnValue(new Promise((resolve) => { finish = resolve; }));
  await render();

  const kinds = container.querySelectorAll<HTMLInputElement>('input[name="github-kind"]');
  expect(kinds[0].checked).toBe(true);
  await act(async () => kinds[1].click());
  const project = container.querySelector("select")!;
  const shape = container.querySelectorAll("select")[1];
  expect(shape.disabled).toBe(true);
  for (const field of ["model_default", "budget_default"]) {
    const placeholder = i18n.t(`fleet.dispatch.${field}`);
    expect(container.querySelector<HTMLInputElement>(`input[placeholder="${placeholder}"]`)!.disabled).toBe(true);
  }

  await type(container.querySelector('input[list="fleet-milestones"]')!, "v1");
  await submitGoal();
  expect(api.createEpic).toHaveBeenCalledWith({ project_id: "app", description: "fix it", milestone: "v1" });
  expect(api.dispatch).not.toHaveBeenCalled();
  expect(project.disabled).toBe(true);

  await act(async () => finish({ number: 62, title: "fix it" }));
  expect(project.disabled).toBe(false);
  expect(container.querySelector<HTMLInputElement>('input[name="github-kind"]')?.checked).toBe(true);
  const epic = container.querySelector<HTMLOptionElement>('option[value="62"]')!;
  expect(epic.textContent).toContain("fix it");
  expect(epic.selected).toBe(true);
});

describe("FleetDispatchForm without verify commands", () => {
  const warning = () => container.querySelector('[data-testid="dispatch-no-verify"]');

  it("warns for a ship task and links to project settings", async () => {
    await render(false, []);
    expect(warning()?.textContent).toContain("沒有設定驗收指令");
    expect(warning()?.querySelector("a")?.getAttribute("href")).toBe("/fleet/projects");
    // A scout is accepted by its report, so there is nothing to warn about.
    const shape = [...container.querySelectorAll("select")].find((s) => s.querySelector('option[value="scout"]'))!;
    await act(async () => {
      shape.value = "scout";
      shape.dispatchEvent(new Event("change", { bubbles: true }));
    });
    expect(warning()).toBeNull();
  });

  it("stays quiet when the project has verify commands", async () => {
    await render(false);
    expect(warning()).toBeNull();
  });

  it("explains a refusal in words instead of the server's error", async () => {
    const Refusal = FleetApiError as unknown as new (message: string, code: string) => Error;
    api.dispatch.mockRejectedValue(new Refusal("fleet: project has no verify commands: app", "no_verify_commands"));
    await render(false, []);
    await submitGoal();
    expect(container.textContent).toContain("沒有派工");
    expect(container.textContent).not.toContain("fleet: project has no verify commands");
  });
});

describe("FleetDispatchForm when a ship task becomes a scout", () => {
  const note = () => container.querySelector('[data-testid="dispatch-rerouted"]');

  async function renderWith(onClose: () => void) {
    const project = { id: "app", name: "App", github_available: false, verify_commands: ["go test ./..."] } as FleetProject;
    await act(async () => root.render(<FleetDispatchForm projects={[project]} onClose={onClose} />));
  }

  it("says so and stays open", async () => {
    const onClose = vi.fn();
    api.dispatch.mockResolvedValue({ id: "t1", shape: "scout", issue_number: 72 });
    await renderWith(onClose);
    await submitGoal();
    expect(note()?.textContent).toContain("#72");
    expect(note()?.textContent).toContain("已改派調查任務");
    expect(onClose).not.toHaveBeenCalled();
  });

  it("closes as usual when the task is the ship task that was asked for", async () => {
    const onClose = vi.fn();
    api.dispatch.mockResolvedValue({ id: "t1", shape: "ship", issue_number: 72 });
    await renderWith(onClose);
    await submitGoal();
    expect(note()).toBeNull();
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});

describe("FleetDispatchForm when the task is kept for its dependencies", () => {
  it("says so and stays open", async () => {
    const onClose = vi.fn();
    api.dispatch.mockResolvedValue({
      id: "t1", shape: "ship", issue_number: 310, status: "queued",
      dependency_wait: { state: "open", blockers: [{ issue: 309, state: "open", detail: "", url: "" }], detail: "", since: null, checked_at: null },
    });
    const project = { id: "app", name: "App", github_available: false, verify_commands: ["go test ./..."] } as FleetProject;
    await act(async () => root.render(<FleetDispatchForm projects={[project]} onClose={onClose} />));
    await submitGoal();
    const note = container.querySelector('[data-testid="dispatch-waiting"]');
    expect(note?.textContent).toContain("#310");
    expect(note?.textContent).toContain("自動開工");
    expect(onClose).not.toHaveBeenCalled();
  });
});

describe("FleetDispatchForm when the issue's last task delivered nothing", () => {
  const anyway = () => container.querySelector<HTMLButtonElement>('[data-testid="dispatch-repeat-anyway"]');

  it("explains the refusal and sends the same request again once confirmed", async () => {
    const Refusal = FleetApiError as unknown as new (message: string, code: string) => Error;
    api.dispatch.mockRejectedValueOnce(new Refusal("the last task for #72 (abc) delivered nothing", "repeat_no_output"));
    await render(false);
    await submitGoal();
    expect(container.textContent).toContain("沒有任何變更");
    expect(anyway()).not.toBeNull();
    expect(api.dispatch).toHaveBeenCalledTimes(1);
    expect(api.dispatch.mock.calls[0][0].confirm_repeat).toBeUndefined();

    await act(async () => anyway()!.click());
    expect(api.dispatch).toHaveBeenCalledTimes(2);
    expect(api.dispatch.mock.calls[1][0]).toEqual({ ...api.dispatch.mock.calls[0][0], confirm_repeat: true });
    expect(anyway()).toBeNull();
  });

  it("offers nothing for another kind of refusal", async () => {
    const Refusal = FleetApiError as unknown as new (message: string, code: string) => Error;
    api.dispatch.mockRejectedValueOnce(new Refusal("issue is busy", "conflict"));
    await render(false);
    await submitGoal();
    expect(anyway()).toBeNull();
  });
});

describe("dispatchRefusal", () => {
  const refuse = (message: string, code: string) =>
    new (FleetApiError as unknown as new (message: string, code: string) => Error)(message, code);

  it("keeps the server's message for a refusal it has no sentence for", () => {
    expect(dispatchRefusal(refuse("issue is busy", "conflict"), i18n.t.bind(i18n))).toBe("issue is busy");
    expect(dispatchRefusal(new Error("network down"), i18n.t.bind(i18n))).toBe("network down");
  });
});
