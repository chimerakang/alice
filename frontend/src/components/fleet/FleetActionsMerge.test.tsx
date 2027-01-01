// @vitest-environment jsdom

import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeAll, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { FleetApiError, fleetApi } from "@/lib/fleetApi";
import type { FleetTask } from "@/types/fleet";
import FleetActions from "./FleetActions";

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});
afterEach(() => vi.restoreAllMocks());

it("shows a held merge as a notice and keeps the button", async () => {
  vi.spyOn(fleetApi, "act").mockRejectedValue(
    new FleetApiError(409, "checks_pending", "fleet: raw error", { pr_number: 12, pr_url: "", pending: ["unit"], failed: [], wait_seconds: 0 }),
  );
  const container = document.createElement("div");
  const root = createRoot(container);
  const task = { id: "t1", status: "review_ready", actions: ["merge"] } as FleetTask;
  await act(async () => root.render(<FleetActions task={task} />));
  const button = () => container.querySelector<HTMLButtonElement>('[data-action="merge"]')!;
  await act(async () => button().click());

  const notice = container.querySelector('[data-testid="fleet-merge-held"]');
  expect(notice?.textContent).toContain("還有檢查在跑（unit）");
  expect(container.textContent).not.toContain("raw error");
  expect(container.querySelector(".text-error")).toBeNull();
  expect(button().disabled).toBe(false);
  await act(async () => root.unmount());
});
