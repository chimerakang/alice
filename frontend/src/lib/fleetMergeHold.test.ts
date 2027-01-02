import { afterEach, describe, expect, it, vi } from "vitest";
import i18n from "@/i18n";
import { FleetApiError, fleetApi } from "@/lib/fleetApi";
import { mergeHoldText } from "./fleetMergeHold";

const hold = { pr_number: 12, pr_url: "", pending: [] as string[], failed: [] as string[], wait_seconds: 0 };
const refused = (code: string, over: Partial<typeof hold> = {}) => new FleetApiError(409, code, "fleet: raw", { ...hold, ...over });

afterEach(() => vi.unstubAllGlobals());

describe("mergeHoldText", () => {
  it.each(["zh-TW", "en"])("names the checks in %s and leaves no placeholder", (lang) => {
    const t = i18n.getFixedT(lang);
    const pending = mergeHoldText(t, refused("checks_pending", { pending: ["CI / unit", "lint"] }));
    expect(pending).toContain("#12");
    expect(pending).toContain("CI / unit, lint");
    const both = mergeHoldText(t, refused("checks_failed", { failed: ["unit"], pending: ["e2e"] }));
    expect(both).toContain("unit");
    expect(both).toContain("e2e");
    const all = [
      pending,
      both,
      mergeHoldText(t, refused("checks_failed", { failed: ["unit"] })),
      mergeHoldText(t, refused("checks_not_registered", { wait_seconds: 45 })),
      mergeHoldText(t, refused("checks_unreadable")),
    ];
    expect(new Set(all).size).toBe(5);
    expect(all[3]).toContain("45");
    for (const text of all) {
      expect(text).not.toBe("");
      expect(text).not.toMatch(/\{\{|fleet\.|raw/);
    }
  });

  it.each(["zh-TW", "en"])("says in %s why a waved-through task was not merged", (lang) => {
    const t = i18n.getFixedT(lang);
    const texts = ["waiver_stale", "waiver_pr_state", "waiver_pr_target", "waiver_pr_head"].map((code) =>
      mergeHoldText(t, new FleetApiError(409, code, "fleet: raw", { ...hold, got: "release", want: "develop" })),
    );
    expect(new Set(texts).size).toBe(4);
    for (const text of texts) expect(text).not.toMatch(/^$|[{}]|fleet\.|raw/);
    expect(texts[2]).toContain("release");
    expect(texts[2]).toContain("develop");
  });

  it("leaves other errors alone", () => {
    const t = i18n.getFixedT("en");
    expect(mergeHoldText(t, new FleetApiError(409, "conflict", "busy"))).toBe("");
    expect(mergeHoldText(t, new Error("x"))).toBe("");
  });

  it("is carried by the API client", async () => {
    const body = { error: "raw", code: "checks_pending", merge_hold: { ...hold, pending: ["unit"] } };
    vi.stubGlobal("fetch", vi.fn().mockResolvedValue({ ok: false, status: 409, json: async () => body }));
    const err = await fleetApi.act("t1", "merge").catch((e: unknown) => e);
    expect(mergeHoldText(i18n.getFixedT("en"), err)).toContain("unit");
  });
});
