import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeAll, describe, expect, it, vi } from "vitest";

vi.mock("react-router-dom", () => ({
  Link: ({ to, children }: { to: string; children: ReactNode }) => <a href={to}>{children}</a>,
}));

import i18n from "@/i18n";
import type { FleetReadiness } from "@/lib/fleetApi";
import { FleetReadinessView } from "./FleetReadinessPanel";

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});

const report = (findings: FleetReadiness["findings"]): FleetReadiness => ({
  checked_at: "2027-01-02T00:00:00Z",
  run_as: "alice",
  mode: "sandbox",
  ready: !findings.some((f) => f.severity === "blocker"),
  projects: 1,
  tasks: { queued: 0, active: 0, held: 0 },
  findings,
});
const blocker = { code: "agent_credential", severity: "blocker" as const, message: "缺少 agent 憑證" };
const warning = { code: "godot_user_dir", severity: "warning" as const, project: "game", message: "[game] Godot" };
const info = { code: "default_mode", severity: "info" as const, message: "隔離預設開啟" };
const render = (r: FleetReadiness | null, compact = false, error = "") =>
  renderToStaticMarkup(<FleetReadinessView report={r} error={error} busy={false} compact={compact} onRecheck={() => {}} />);

describe("FleetReadinessView", () => {
  it("lists every finding with its severity", () => {
    const html = render(report([blocker, warning, info]));
    for (const text of ["缺少 agent 憑證", "[game] Godot", "隔離預設開啟", "1 項問題"]) expect(html).toContain(text);
    expect(html).toContain('data-severity="blocker"');
    expect(html).not.toContain("fleet.readiness");
  });

  it("warns on the board only when something is wrong", () => {
    expect(render(report([info]), true)).toBe("");
    expect(render(null, true, "offline")).toBe("");
    expect(render(report([warning]), true)).toContain('href="/fleet/projects"');
  });

  it("shows a failed check instead of passing it off as clear", () => {
    const html = render(null, false, "offline");
    expect(html).toContain("offline");
    expect(html).not.toContain("沒有發現問題");
  });
});
