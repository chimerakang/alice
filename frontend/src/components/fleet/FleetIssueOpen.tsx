import { useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { FleetApiError, fleetApi, getApiToken, setApiToken } from "@/lib/fleetApi";
import { useFleetStore } from "@/stores/fleetStore";
import type { FleetIssueOpen as Open } from "@/types/fleet";

interface Props {
  /** The merged task whose issue is open. */
  taskId: string;
  issue: number;
  open?: Open | null;
  compact?: boolean;
  className?: string;
}

const same = (open?: Open | null) => (open ? `${open.reason}|${open.detail}` : "");

const button =
  "rounded-md border border-primary/30 bg-primary/15 font-medium text-primary transition-colors hover:bg-primary/25 disabled:opacity-50";

/**
 * Why a merged task's issue is still open, and the owner's go-ahead to close
 * it. The server decides: when a condition is not met the issue stays open
 * and the reason is shown here. Draws nothing for any other task.
 */
export default function FleetIssueOpen({ taskId, issue, open, compact = false, className }: Props) {
  const { t } = useTranslation();
  const putTask = useFleetStore((s) => s.putTask);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  // What the server said to a request made here. A waiting task keeps showing
  // its blocker as it was until it is checked again, so the answer stands for
  // as long as the page is given what it was asked about, or the answer itself.
  const [answer, setAnswer] = useState<{ asked: string; open: Open | null } | null>(null);
  const [needToken, setNeedToken] = useState(false);
  const [token, setToken] = useState(getApiToken());

  const now = same(open);
  const said = answer && (now === answer.asked || now === same(answer.open)) ? answer : null;
  if (!open && !said) return null;

  async function close() {
    setBusy(true);
    setError("");
    try {
      const updated = await fleetApi.closeIssue(taskId);
      putTask(updated);
      setNeedToken(false);
      setAnswer({ asked: now, open: updated.issue_open ?? null });
    } catch (err) {
      if (err instanceof FleetApiError && err.unauthorized) setNeedToken(true);
      else setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  const why = said ? said.open : open;
  const size = compact ? "text-xs" : "text-sm";
  if (!why) {
    return (
      <p className={clsx(size, "text-success", className)} role="status" data-testid="issue-closed">
        {t("fleet.issue_open.closed", { issue })}
      </p>
    );
  }
  const localOnly = why.reason === "local_only";
  const recheck = localOnly || why.reason === "remote_unread";
  return (
    <div className={clsx("space-y-1.5", size, className)} data-testid="issue-open" data-reason={why.reason}>
      <p className="text-warning break-words" role={said ? "status" : undefined}>
        {t(said ? "fleet.issue_open.refused" : "fleet.issue_open.note", {
          issue,
          reason: t(`fleet.issue_open.reason_${why.reason}`, { detail: why.detail, defaultValue: why.reason }),
        })}
      </p>
      {localOnly && <p className="text-gray-300">{t("fleet.issue_open.push_hint")}</p>}
      <button
        type="button"
        disabled={busy}
        onClick={() => void close()}
        className={clsx(button, compact ? "px-2.5 py-1 text-xs" : "px-3 py-1.5 text-sm")}
        data-action="close-issue"
      >
        {busy ? t("fleet.actions.working") : t(recheck ? "fleet.issue_open.recheck" : "fleet.issue_open.close", { issue })}
      </button>
      {needToken && (
        <form
          className="flex flex-wrap items-center gap-2"
          onSubmit={(e) => {
            e.preventDefault();
            setApiToken(token.trim());
            setNeedToken(false);
          }}
        >
          <input
            type="password"
            value={token}
            onChange={(e) => setToken(e.target.value)}
            placeholder={t("fleet.token.placeholder")}
            className="min-w-[12rem] flex-1 rounded-md border border-gray-700 bg-black/40 px-2 py-1.5 text-sm text-gray-100 focus:border-primary/50 focus:outline-none"
          />
          <button type="submit" className={clsx(button, "px-3 py-1.5 text-sm")}>
            {t("fleet.token.save")}
          </button>
          <p className="w-full text-xs text-gray-500">{t("fleet.token.hint")}</p>
        </form>
      )}
      {error && <p className="text-xs text-error break-words" role="alert">{error}</p>}
    </div>
  );
}
