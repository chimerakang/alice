import { useCallback, useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Inbox } from "lucide-react";
import StatusBadge from "@/components/StatusBadge";
import FleetActions from "@/components/fleet/FleetActions";
import FleetUnavailable from "@/components/fleet/FleetUnavailable";
import { fleetApi } from "@/lib/fleetApi";
import { inboxContext, type InboxContextState } from "@/lib/fleetInbox";
import { costUnpriced, firstLine, formatCost, formatDuration, parsePayload, statusTone } from "@/lib/fleet";
import { useFleet } from "@/hooks/useFleet";
import { useNow } from "@/hooks/useNow";
import { selectInbox } from "@/stores/fleetStore";
import type { FleetTask, FleetVerification } from "@/types/fleet";

/**
 * What the owner needs to see to decide: the last thing the agent said and
 * the failing checks. Loading, failing and having nothing to show are three
 * different things and are told apart.
 */
export function InboxContext({ state, onRetry }: { state: InboxContextState; onRetry?: () => void }) {
  const { t } = useTranslation();
  if (state.phase === "loading") {
    return <p className="text-xs text-gray-600" data-testid="inbox-context-loading">{t("common.loading")}</p>;
  }
  if (state.phase === "failed") {
    return (
      <p className="text-xs text-error break-words" data-testid="inbox-context-failed">
        {t("fleet.inbox.context_failed", { error: state.error })}
        {onRetry && (
          <button type="button" onClick={onRetry} className="ml-2 underline hover:text-white">
            {t("fleet.inbox.context_retry")}
          </button>
        )}
      </p>
    );
  }
  return (
    <>
      {state.said ? (
        <blockquote className="max-h-48 overflow-y-auto border-l-2 border-primary/40 pl-3 text-sm text-gray-300 whitespace-pre-wrap break-words">
          {state.said}
        </blockquote>
      ) : (
        state.failed.length === 0 && <p className="text-xs text-gray-600">{t("fleet.inbox.context_empty")}</p>
      )}
      {state.failed.map((check: FleetVerification) => (
        <details key={check.id} className="rounded-md border border-error/30 bg-error/5 text-xs">
          <summary className="cursor-pointer px-3 py-1.5 text-error break-all">
            ✗ {check.command || check.name} ({t("fleet.task.exit_code", { code: check.exit_code })})
          </summary>
          <pre className="max-h-48 overflow-auto border-t border-error/20 p-3 text-gray-300 whitespace-pre-wrap break-words">
            {check.output_tail || check.error}
          </pre>
        </details>
      ))}
    </>
  );
}

function InboxItem({ task }: { task: FleetTask }) {
  const { t } = useTranslation();
  const [context, setContext] = useState<InboxContextState>({ phase: "loading" });
  const [stat, setStat] = useState("");
  const [attempt, setAttempt] = useState(0);
  const retry = useCallback(() => setAttempt((n) => n + 1), []);

  // Reloaded when the task changes: a new question is a new context.
  useEffect(() => {
    let stale = false;
    // A card that already shows its context keeps it while it is re-read.
    setContext((cur) => (cur.phase === "ready" ? cur : { phase: "loading" }));
    Promise.all([fleetApi.getLastTaskEvent(task.id, "agent.text"), fleetApi.getTaskVerifications(task.id)])
      .then(([lastText, checks]) => {
        if (!stale) setContext(inboxContext(lastText ? parsePayload(lastText).text : "", checks));
      })
      .catch((err) => {
        if (!stale) setContext({ phase: "failed", error: err instanceof Error ? err.message : String(err) });
      });
    return () => {
      stale = true;
    };
  }, [task.id, task.updated_at, attempt]);

  // The size of the change is read from git and is the slowest part. What
  // the agent said does not wait for it, and it is left out if it fails.
  useEffect(() => {
    let stale = false;
    if (task.shape !== "ship") return;
    fleetApi
      .getTaskDiff(task.id)
      .then((diff) => {
        if (!stale) setStat((diff?.stat ?? "").trim().split("\n").pop()?.trim() ?? "");
      })
      .catch(() => {});
    return () => {
      stale = true;
    };
  }, [task.id, task.updated_at, task.shape]);

  // A question with options is drawn below; here goes what was said around it.
  const shown =
    task.question && context.phase === "ready" ? { ...context, said: task.question.intro } : context;
  const now = useNow();
  const waited = task.updated_at ? Math.max(0, now - Date.parse(task.updated_at)) : 0;

  return (
    <article className="rounded-lg border border-gray-800 bg-surface/40 p-4 space-y-3" data-inbox-task={task.id}>
      <div className="flex flex-wrap items-center gap-2">
        <StatusBadge variant={statusTone(task.status)} size="sm">
          {t(`fleet.status.${task.status}`)}
        </StatusBadge>
        <span className="text-xs text-gray-500">
          {task.project_name || task.project_id} · {t(`fleet.shape.${task.shape}`)} · {t(`fleet.trust.${task.trust_mode}`)} ·{" "}
          {t("fleet.inbox.waiting", { time: formatDuration(waited) })} ·{" "}
          {costUnpriced(task) ? t("fleet.task.cost_unpriced") : formatCost(task.cost_usd)}
        </span>
        {!!task.stale_days && (
          <span className="rounded border border-warning/40 bg-warning/10 px-1.5 py-0.5 text-xs text-warning" data-testid="stale-marker">
            {t("fleet.task.stale", { count: task.stale_days })}
          </span>
        )}
        <Link to={`/fleet/tasks/${task.id}`} className="ml-auto text-xs text-primary/80 hover:text-primary">
          {t("fleet.inbox.open")} →
        </Link>
      </div>
      <h2 className="text-sm font-medium text-white break-words">
        {task.issue_number > 0 && <span className="text-primary mr-1.5">#{task.issue_number}</span>}
        {firstLine(task.goal)}
      </h2>
      {task.status_reason && <p className="text-xs text-warning break-words">{task.status_reason}</p>}

      {!(task.question && shown.phase === "ready" && !shown.said && shown.failed.length === 0) && (
        <InboxContext state={shown} onRetry={retry} />
      )}
      {stat && <p className="text-xs font-mono text-gray-500">{stat}</p>}
      {task.pr_url && (
        <a href={task.pr_url} target="_blank" rel="noreferrer" className="block text-xs text-primary hover:underline break-all">
          {task.pr_url}
        </a>
      )}

      <FleetActions task={task} compact />
    </article>
  );
}

/** Everything waiting on the owner, each with what is needed to decide. */
export default function FleetInbox() {
  const { t } = useTranslation();
  const { loaded, unavailable, error, tasks } = useFleet();
  const waiting = useMemo(() => selectInbox(tasks), [tasks]);
  const decisions = waiting.filter((task) => task.status === "needs_decision");
  const reviews = waiting.filter((task) => task.status === "review_ready");

  if (!loaded) return <p className="text-sm text-gray-500">{t("common.loading")}</p>;
  if (unavailable) return <FleetUnavailable reason={unavailable} error={error} />;

  return (
    <div className="space-y-6" data-testid="fleet-inbox">
      <div>
        <h1 className="text-2xl font-bold text-white">{t("fleet.inbox.title")}</h1>
        <p className="text-sm text-gray-500">{t("fleet.inbox.subtitle")}</p>
      </div>

      {waiting.length === 0 && (
        <div className="rounded-lg border border-gray-800 p-10 text-center text-sm text-gray-400">
          <Inbox className="mx-auto mb-3 h-8 w-8 text-gray-600" />
          {t("fleet.inbox.empty")}
        </div>
      )}

      {decisions.length > 0 && (
        <section className="space-y-3">
          <h2 className="text-xs font-semibold uppercase tracking-wider text-gray-400">
            {t("fleet.columns.needs_decision")} · {decisions.length}
          </h2>
          {decisions.map((task) => (
            <InboxItem key={task.id} task={task} />
          ))}
        </section>
      )}
      {reviews.length > 0 && (
        <section className="space-y-3">
          <h2 className="text-xs font-semibold uppercase tracking-wider text-gray-400">
            {t("fleet.columns.review_ready")} · {reviews.length}
          </h2>
          {reviews.map((task) => (
            <InboxItem key={task.id} task={task} />
          ))}
        </section>
      )}
    </div>
  );
}
