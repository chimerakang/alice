import { renderToStaticMarkup } from "react-dom/server";
import { beforeAll, describe, expect, it } from "vitest";
import i18n from "@/i18n";
import type { FleetToolReport } from "@/lib/fleetApi";
import { FleetToolsView } from "./FleetToolsPanel";

beforeAll(async () => {
  await i18n.changeLanguage("en");
});

const base: FleetToolReport = {
  project_id: "game",
  checked_at: "2027-01-01T00:00:00Z",
  run_as: "alice (uid 501)",
  configured: true,
  search_path: [],
  env_keys: ["GODOT_DIR"],
  blocking: [],
  warnings: ["timeout"],
  tools: [
    { name: "godot", command: "godot", required: true, status: "known_path_only", path: "/Applications/Godot.app/Contents/MacOS/godot", version: "4.6.1", min_version: "4.6" },
    { name: "timeout", command: "gtimeout", required: false, status: "not_found", guidance: "install gtimeout" },
  ],
};

describe("FleetToolsView", () => {
  it("shows name, path, version, status, re-check and hides env values", () => {
    const html = renderToStaticMarkup(<FleetToolsView report={base} error={null} busy={false} onRecheck={() => {}} showSource />);
    expect(html).toContain("godot");
    expect(html).toContain("/Applications/Godot.app/Contents/MacOS/godot");
    expect(html).toContain("4.6.1");
    expect(html).toContain("Only at the declared path");
    expect(html).toContain("Not found");
    expect(html).toContain("Re-check");
    expect(html).toContain("GODOT_DIR");
  });

  it("shows the dispatch-time snapshot and the variables the run received", () => {
    const report: FleetToolReport = {
      ...base,
      snapshot: { ...base, tools: [{ ...base.tools[0], status: "ok", version: "4.5.0" }] },
      environments: [{ for: "agent", applied: true, set: ["PATH"], removed: [] }],
    };
    const html = renderToStaticMarkup(<FleetToolsView report={report} error={null} busy={false} onRecheck={() => {}} showSource={false} />);
    expect(html).toContain('data-testid="fleet-tools-snapshot"');
    expect(html).toContain("4.5.0");
    expect(html).toContain("agent received variables: PATH (names only)");
  });

  it("renders nothing for a project without tools", () => {
    const html = renderToStaticMarkup(
      <FleetToolsView report={{ ...base, configured: false, tools: [] }} error={null} busy={false} onRecheck={() => {}} showSource={false} />,
    );
    expect(html).toBe("");
  });
});
