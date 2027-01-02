import { useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { FleetApiError, fleetApi } from "@/lib/fleetApi";
import { runnableSelection } from "@/lib/fleetContainment";
import type { FleetTask } from "@/types/fleet";

interface Props {
  task: FleetTask;
  selected: ReadonlySet<string>;
  onSelect: (selected: Set<string>) => void;
  /** Called with the task as the server returned it after running actions. */
  onDone?: (task: FleetTask) => void;
}

/**
 * What a ship task was flagged for, and the external actions it declared
 * instead of performing. Nothing is ticked until the owner ticks it. While
 * the task awaits approval the ticked actions run with Approve; once it is
 * done they can be run, or retried, from here.
 */
export default function FleetContainmentPanel({ task, selected, onSelect, onDone }: Props) {
  const { t } = useTranslation();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const actions = task.external_actions ?? [];
  const warnings = task.suspicions ?? [];
  const ids = runnableSelection(actions, selected);
  const done = task.status === "done";
  const open = !done && task.status !== "cancelled";

  function toggle(id: string) {
    const next = new Set(selected);
    if (!next.delete(id)) next.add(id);
    onSelect(next);
  }

  async function runSelected() {
    setBusy(true);
    setError("");
    try {
      const updated = await fleetApi.runExternalActions(task.id, ids);
      onSelect(new Set());
      onDone?.(updated);
    } catch (err) {
      setError(err instanceof FleetApiError && err.unauthorized ? t("fleet.token.hint") : err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      {warnings.length > 0 && (
        <section className="rounded-md border border-error/40 bg-error/10 p-3 space-y-2" data-testid="fleet-suspicions">
          <h2 className="text-sm font-semibold text-error">{t("fleet.containment.warnings", { count: warnings.length })}</h2>
          <ul className="space-y-1">
            {warnings.map((w, i) => (
              <li key={i} className="text-xs text-gray-300">
                <span className="text-error">{t(`fleet.containment.rule.${w.rule}`, { defaultValue: w.rule })}</span>
                <span className="text-gray-500"> · {w.tool}: </span>
                <code className="break-all">{w.excerpt}</code>
              </li>
            ))}
          </ul>
          <p className="text-xs text-gray-500">{t("fleet.containment.warnings_help")}</p>
        </section>
      )}

      {actions.length > 0 && (
        <section className="rounded-md border border-gray-700 p-3 space-y-2" data-testid="fleet-external-actions">
          <h2 className="text-sm font-semibold text-gray-200">{t("fleet.containment.actions_title")}</h2>
          <p className="text-xs text-gray-500">
            {t(done ? "fleet.containment.help_done" : open ? "fleet.containment.help_pending" : "fleet.containment.help_cancelled")}
          </p>
          <ul className="space-y-2">
            {actions.map((a) => (
              <li key={a.id} className="flex items-start gap-2 text-sm" data-action-id={a.id}>
                <input
                  type="checkbox"
                  aria-label={`${a.action} ${a.target}`}
                  checked={a.ok || selected.has(a.id)}
                  disabled={!a.executable || a.ok || task.status === "cancelled" || busy}
                  onChange={() => toggle(a.id)}
                  className="mt-1"
                />
                <div className="min-w-0 space-y-0.5">
                  <p className="text-gray-200 break-words">
                    {t(`fleet.containment.action.${a.action.replace(".", "_")}`, { defaultValue: a.action })}{" "}
                    <code>{a.target}</code>
                    {a.close_reason && <span className="text-xs text-gray-500"> ({a.close_reason})</span>}
                    {!a.executable && <span className="ml-2 text-xs text-warning">{t("fleet.containment.manual")}</span>}
                    {a.executed && (
                      <span className={clsx("ml-2 text-xs", a.ok ? "text-success" : "text-error")}>
                        {t(a.ok ? "fleet.containment.ran" : "fleet.containment.failed")}
                      </span>
                    )}
                  </p>
                  {a.body && <pre className="whitespace-pre-wrap break-words text-xs text-gray-400">{a.body}</pre>}
                  {a.reason && <p className="text-xs text-gray-500 break-words">{t("fleet.containment.reason", { reason: a.reason })}</p>}
                  {a.executed && !a.ok && a.error && <p className="text-xs text-error break-words">{a.error}</p>}
                </div>
              </li>
            ))}
          </ul>
          {done && (
            <button
              type="button"
              disabled={busy || ids.length === 0}
              onClick={() => void runSelected()}
              className="rounded-md border border-primary/30 bg-primary/15 px-3 py-1.5 text-sm font-medium text-primary disabled:opacity-50"
            >
              {busy ? t("fleet.actions.working") : t("fleet.containment.run", { count: ids.length })}
            </button>
          )}
          {error && <p className="text-xs text-error break-words">{error}</p>}
        </section>
      )}
    </>
  );
}
