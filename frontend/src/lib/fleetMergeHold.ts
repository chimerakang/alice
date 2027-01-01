import type { TFunction } from "i18next";
import { FleetApiError } from "@/lib/fleetApi";

/**
 * Why a merge was held back by the pull request's checks, in the reader's
 * language, or "" when err is something else. The wording is the one Telegram
 * uses (fleet_merge_checks_* in locales/).
 */
export function mergeHoldText(t: TFunction, err: unknown): string {
  if (!(err instanceof FleetApiError) || !err.mergeHold) return "";
  const hold = err.mergeHold;
  const names = (list?: string[]) => (list ?? []).join(", ");
  const vars = { number: hold.pr_number, pending: names(hold.pending), failed: names(hold.failed), seconds: hold.wait_seconds };
  switch (err.code) {
    case "checks_pending":
      return t("fleet.merge_checks.pending", vars);
    case "checks_failed":
      return t(vars.pending ? "fleet.merge_checks.failed_and_pending" : "fleet.merge_checks.failed", vars);
    case "checks_not_registered":
      return t("fleet.merge_checks.not_registered", vars);
    case "checks_unreadable":
      return t("fleet.merge_checks.unreadable", vars);
  }
  return "";
}
