import { renderToStaticMarkup } from "react-dom/server";
import { beforeAll, describe, expect, it } from "vitest";
import i18n from "@/i18n";
import type { FleetAutoDelivery } from "@/types/fleet";
import { FleetAutoDeliveryView } from "./FleetAutoDeliveryPanel";

beforeAll(async () => {
  await i18n.changeLanguage("zh-TW");
});

const record = { task_id: "t1", project_id: "p", target_branch: "develop", stage: "blocked", updated_at: "" };

describe("FleetAutoDeliveryView", () => {
  it("shows why delivery stopped, the review result and how to take over", () => {
    const view: FleetAutoDelivery = {
      enabled: true,
      found: true,
      record: { ...record, code: "review_not_passed", review: "unavailable", ci: "", base_sha: "aaaaaaaaaa", head_sha: "bbbbbbbbbb" },
      message: { "zh-TW": "獨立審查尚未通過此版本：x", en: "the independent review has not passed this version: x" },
      handoff: { "zh-TW": "請等待或重跑審查，或人工審閱核准。", en: "Wait for or rerun the review." },
    };
    const html = renderToStaticMarkup(<FleetAutoDeliveryView view={view} onRun={() => {}} onReset={() => {}} />);
    expect(html).toContain("已停止，需要人工處理");
    expect(html).toContain("獨立審查尚未通過此版本");
    expect(html).toContain("人工接手");
    expect(html).toContain("請等待或重跑審查");
    expect(html).toContain("無法使用");
    expect(html).toContain("aaaaaaaa..bbbbbbbb");
    expect(html).toContain('data-testid="fleet-auto-delivery-reset"');
  });

  it("shows a delivered task with its pull request and merge commit, without a reset", () => {
    const view: FleetAutoDelivery = {
      enabled: true,
      found: true,
      record: { ...record, stage: "closed", review: "passed", ci: "passed", ci_detail: "unit", pr_number: 7, pr_url: "https://x/pull/7", merge_sha: "cccccccccc" },
    };
    const html = renderToStaticMarkup(<FleetAutoDeliveryView view={view} onRun={() => {}} onReset={() => {}} />);
    expect(html).toContain("已交付");
    expect(html).toContain("#7");
    expect(html).toContain("cccccccc");
    expect(html).not.toContain("fleet-auto-delivery-reset");
    expect(html).not.toContain("fleet-auto-delivery-run");
  });

  it("says the fleet switch is off", () => {
    const html = renderToStaticMarkup(<FleetAutoDeliveryView view={{ enabled: false, found: false, record }} />);
    expect(html).toContain("自動交付未啟用");
  });
});
