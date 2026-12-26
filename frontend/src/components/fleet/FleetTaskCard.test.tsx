import { renderToStaticMarkup } from "react-dom/server";
import type { ReactNode } from "react";
import { beforeAll, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { waitingOnLabel } from "@/lib/fleet";
import type { FleetTask } from "@/types/fleet";

vi.mock("react-router-dom", () => ({
  Link: ({ to, children, ...rest }: { to: string; children: ReactNode }) => (
    <a href={to} {...rest}>
      {children}
    </a>
  ),
}));

import FleetTaskCard from "./FleetTaskCard";

function task(over: Partial<FleetTask>): FleetTask {
  return {
    id: "bbbbbbbbbbbb", project_id: "app", project_name: "My App", shape: "ship", goal: "接上第二段",
    source_kind: "issue", issue_number: 71, trust_mode: "local-only", model: "", priority: 0, status: "queued",
    actions: [], status_reason: "", liveness: "unknown", branch: "", worktree_path: "", session_id: "", pr_url: "", pr_number: 0,
    input_tokens: 0, output_tokens: 0, cost_usd: 0, budget_cost_usd: 0, created_at: "2026-01-01T10:00:00Z",
    updated_at: "2026-01-01T10:00:00Z", started_at: null, finished_at: null, last_activity_at: null, ...over,
  } as FleetTask;
}

describe("a task held in a serial project", () => {
  beforeAll(async () => {
    await i18n.changeLanguage("zh-TW");
  });

  it("says which task it waits on, by issue when there is one", () => {
    const html = renderToStaticMarkup(<FleetTaskCard task={task({ waiting_on_task: "aaaaaaaaaaaa1234", waiting_on_issue: 70 })} />);
    expect(html).toContain('data-testid="serial-wait"');
    expect(html.match(/serial-wait">([^<]*)</)?.[1]).toBe("串列模式：等 #70 落地後才開工。");
  });

  it("names the task itself when it has no issue", () => {
    expect(waitingOnLabel({ waiting_on_task: "aaaaaaaaaaaa1234", waiting_on_issue: 0 })).toBe("aaaaaaaa");
    expect(waitingOnLabel({ waiting_on_task: "", waiting_on_issue: 0 })).toBe("");
  });

  it("shows nothing for a task that is not held", () => {
    expect(renderToStaticMarkup(<FleetTaskCard task={task({})} />)).not.toContain("serial-wait");
  });
});

describe("a task that has waited on the owner too long", () => {
  beforeAll(async () => {
    await i18n.changeLanguage("zh-TW");
  });

  it("says how many days", () => {
    const html = renderToStaticMarkup(<FleetTaskCard task={task({ status: "needs_decision", stale_days: 30 })} />);
    expect(html.match(/stale-marker">([^<]*)</)?.[1]).toBe("已等 30 天");
  });

  it("shows nothing below the limit", () => {
    expect(renderToStaticMarkup(<FleetTaskCard task={task({ status: "needs_decision", stale_days: 0 })} />)).not.toContain("stale-marker");
    expect(renderToStaticMarkup(<FleetTaskCard task={task({ status: "needs_decision" })} />)).not.toContain("stale-marker");
  });
});
