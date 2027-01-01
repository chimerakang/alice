import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { fleetApi } from "@/lib/fleetApi";
import type { FleetAutoDelivery } from "@/types/fleet";

// Automatic delivery (#241): where the task stands, why it stopped, what the
// review and CI said, and how a person takes over. The reason and the way to
// take over come worded from the backend in each language.

const waitingStages = new Set(["waiting", "opening_pr", "pr_open", "merging", "merged"]);

function pick(texts: Record<string, string> | undefined, lang: string): string {
  if (!texts) return "";
  return texts[lang] ?? texts[lang.startsWith("zh") ? "zh-TW" : "en"] ?? texts.en ?? "";
}

interface ViewProps {
  view: FleetAutoDelivery;
  busy?: boolean;
  onRun?: () => void;
  onReset?: () => void;
}

export function FleetAutoDeliveryView({ view, busy, onRun, onReset }: ViewProps) {
  const { t, i18n } = useTranslation();
  const rec = view.record;
  const stopped = view.found && (rec.stage === "blocked" || rec.stage === "manual");
  const tone = !view.found ? "text-gray-400" : rec.stage === "closed" ? "text-success" : stopped ? "text-warning" : "text-gray-300";
  return (
    <section className="rounded border border-gray-800 p-3 space-y-1 text-sm" data-testid="fleet-auto-delivery" data-stage={view.found ? rec.stage : "none"} data-code={rec.code ?? ""}>
      <h3 className="text-xs uppercase tracking-wide text-gray-500">{t("fleet.auto_delivery.title")}</h3>
      {!view.enabled && <p className="text-xs text-gray-400">{t("fleet.auto_delivery.fleet_off")}</p>}
      <p className={tone}>{view.found ? t(`fleet.auto_delivery.stage.${rec.stage}`, { defaultValue: rec.stage }) : t("fleet.auto_delivery.not_started")}</p>
      {view.found && rec.code && <p className="text-xs text-warning break-words" data-testid="fleet-auto-delivery-reason">{pick(view.message, i18n.language)}</p>}
      {view.found && rec.code && (
        <p className="text-xs text-gray-300 break-words" data-testid="fleet-auto-delivery-handoff">
          {t("fleet.auto_delivery.handoff")}: {pick(view.handoff, i18n.language)}
        </p>
      )}
      {view.found && (
        <dl className="grid grid-cols-[auto_1fr] gap-x-2 text-xs text-gray-400">
          {rec.target_branch && (<><dt>{t("fleet.auto_delivery.target")}</dt><dd><code>{rec.target_branch}</code></dd></>)}
          {rec.head_sha && (<><dt>{t("fleet.auto_delivery.version")}</dt><dd><code>{rec.base_sha?.slice(0, 8)}..{rec.head_sha.slice(0, 8)}</code></dd></>)}
          <dt>{t("fleet.auto_delivery.review")}</dt>
          <dd data-testid="fleet-auto-delivery-review">{t(`fleet.auto_delivery.review_state.${rec.review || "none"}`, { defaultValue: rec.review })}</dd>
          <dt>{t("fleet.auto_delivery.ci")}</dt>
          <dd>{t(`fleet.auto_delivery.ci_state.${rec.ci || "none"}`, { defaultValue: rec.ci })}{rec.ci_detail ? ` (${rec.ci_detail})` : ""}</dd>
          {rec.pr_url && (<><dt>PR</dt><dd><a className="underline" href={rec.pr_url} target="_blank" rel="noreferrer">#{rec.pr_number}</a></dd></>)}
          {rec.merge_sha && (<><dt>{t("fleet.auto_delivery.merged")}</dt><dd><code>{rec.merge_sha.slice(0, 8)}</code></dd></>)}
          {rec.issue_kept_open && (<><dt>{t("fleet.auto_delivery.issue_open")}</dt><dd className="break-words">{rec.issue_kept_open}</dd></>)}
        </dl>
      )}
      {view.enabled && (onRun || onReset) && (
        <div className="flex gap-2 pt-1">
          {onRun && rec.stage !== "closed" && (
            <button type="button" className="btn btn-xs" disabled={busy} onClick={onRun} data-testid="fleet-auto-delivery-run">{t("fleet.auto_delivery.run")}</button>
          )}
          {onReset && stopped && (
            <button type="button" className="btn btn-xs" disabled={busy} onClick={onReset} data-testid="fleet-auto-delivery-reset">{t("fleet.auto_delivery.reset")}</button>
          )}
        </div>
      )}
      {view.found && waitingStages.has(rec.stage) && <p className="text-xs text-gray-500">{t("fleet.auto_delivery.in_progress")}</p>}
    </section>
  );
}

export default function FleetAutoDeliveryPanel({ taskId, status }: { taskId: string; status: string }) {
  const [view, setView] = useState<FleetAutoDelivery | null>(null);
  const [busy, setBusy] = useState(false);
  useEffect(() => {
    let active = true;
    fleetApi.getAutoDelivery(taskId).then((v) => { if (active) setView(v); }, () => { if (active) setView(null); });
    return () => { active = false; };
  }, [taskId, status]);
  if (!view || (!view.found && !view.enabled)) return null;
  const act = (f: () => Promise<FleetAutoDelivery>) => {
    setBusy(true);
    f().then(setView, () => undefined).finally(() => setBusy(false));
  };
  return (
    <FleetAutoDeliveryView
      view={view}
      busy={busy}
      onRun={() => act(() => fleetApi.autoDeliveryOp(taskId, "run"))}
      onReset={() => act(() => fleetApi.autoDeliveryOp(taskId, "reset"))}
    />
  );
}
