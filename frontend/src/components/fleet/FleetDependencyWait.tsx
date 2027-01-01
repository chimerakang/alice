import { useTranslation } from "react-i18next";
import type { FleetDependencyWait as Wait } from "@/types/fleet";

/**
 * Why a task has not started: what its issue depends on, each linked to
 * GitHub, and what clears the wait. It holds links, so it must not be placed
 * inside one.
 */
export default function FleetDependencyWait({ wait, compact = false }: { wait: Wait; compact?: boolean }) {
  const { t } = useTranslation();
  const checked = wait.checked_at ? new Date(wait.checked_at) : null;
  return (
    <div className={compact ? "space-y-1 text-xs" : "space-y-1 text-sm"} data-testid="dependency-wait" data-state={wait.state}>
      <p className="text-warning break-words">{t(`fleet.wait.state_${wait.state}`)}</p>
      {(wait.blockers ?? []).length > 0 && (
        <ul className="space-y-0.5 text-gray-400" aria-label={t("fleet.wait.waits_on")}>
          {wait.blockers.map((b) => (
            <li key={b.issue} className="break-words" data-blocker={b.issue}>
              {b.url ? (
                <a href={b.url} target="_blank" rel="noreferrer" className="text-primary hover:underline">
                  #{b.issue}
                </a>
              ) : (
                <span className="text-gray-200">#{b.issue}</span>
              )}{" "}
              {t(`fleet.wait.blocker_${b.state}`)}
              {b.detail && <span className="text-gray-500"> ({b.detail})</span>}
            </li>
          ))}
        </ul>
      )}
      {wait.detail && !(wait.blockers ?? []).some((b) => b.detail === wait.detail) && (
        <p className="text-gray-500 break-words">{wait.detail}</p>
      )}
      {!compact && checked && (
        <p className="text-xs text-gray-500">{t("fleet.wait.checked_at", { time: checked.toLocaleString() })}</p>
      )}
    </div>
  );
}
