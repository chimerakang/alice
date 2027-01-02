import { useCallback, useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import CollapsiblePanel from "@/components/CollapsiblePanel";
import StatusBadge from "@/components/StatusBadge";
import { fleetApi } from "@/lib/fleetApi";
import { formatCost } from "@/lib/fleet";
import { ciChecks, escalationReason, humanApproval, reviewOutdated, reviewState, roundState, type ReviewState } from "@/lib/fleetReview";
import type { FleetDelivery, FleetReviewCI, FleetReviewRound, FleetTask, FleetTaskReviews } from "@/types/fleet";

/** A round starts without the task itself changing, so a waiting task is asked about. */
const POLL_MS = 10_000;

type Tone = "success" | "error" | "warning" | "info" | "neutral";
const TONE: Record<ReviewState, Tone> = {
  none: "neutral", running: "info", awaiting_ci: "info", rework: "warning", passed: "success", needs_human: "warning", error: "error",
};
const SEVERITY: Record<string, Tone> = { blocker: "error", major: "error", minor: "warning", nit: "neutral" };
const CI_TONE: Record<string, Tone> = { passed: "success", failed: "error", pending: "info", skipped: "neutral" };
const CHECK: Record<string, Tone> = { met: "success", not_met: "error", unclear: "warning" };

/** The checks a round waits for, or waited for, with their links. */
function CIWait({ ci }: { ci: FleetReviewCI }) {
  const { t } = useTranslation();
  return (
    <div className="space-y-1 text-xs text-gray-400" data-testid="review-ci" data-state={ci.state}>
      <h4 className="font-semibold">{t("fleet.review.ci.title")}</h4>
      <ul className="space-y-1">
        {ciChecks(ci).map((c) => {
          const url = c.url || ci.pr_url;
          return (
            <li key={c.name} className="flex flex-wrap items-center gap-2" data-testid="review-ci-check">
              <StatusBadge size="sm" variant={CI_TONE[c.state] ?? "warning"}>{t(`fleet.review.ci.state.${c.state}`, { defaultValue: c.state })}</StatusBadge>
              {url ? (
                <a href={url} target="_blank" rel="noreferrer" className="break-all underline hover:text-gray-200">{c.name}</a>
              ) : (
                <code className="break-all">{c.name}</code>
              )}
              {!!c.duration_seconds && <span className="tabular-nums">{t("fleet.review.ci.seconds", { n: c.duration_seconds })}</span>}
              {!!c.missing_tests?.length && <span className="break-all">{t("fleet.review.ci.missing_tests", { tests: c.missing_tests.join(", ") })}</span>}
            </li>
          );
        })}
      </ul>
      {ci.state === "waiting" && <p>{t("fleet.review.ci.deadline", { time: new Date(ci.deadline).toLocaleString([], { hour12: false }) })}</p>}
      {ci.note && <p className="break-words">{ci.note}</p>}
    </div>
  );
}

function Round({ round, delivery, defaultOpen }: { round: FleetReviewRound; delivery: FleetDelivery | null; defaultOpen: boolean }) {
  const { t } = useTranslation();
  const state = roundState(round);
  const findings = round.findings ?? [];
  const checks = round.checks ?? [];
  const refused = round.refused_reads ?? [];
  const instructions = round.instruction_files ?? [];
  const reason = escalationReason(round);
  const running = state === "running";
  const itemText = (id: string) => (id === "goal" ? t("fleet.review.goal_item") : (delivery?.acceptance_items ?? []).find((i) => i.id === id)?.text);
  return (
    <CollapsiblePanel
      defaultOpen={defaultOpen}
      title={t("fleet.review.round", { n: round.round })}
      badge={
        <span className="flex items-center gap-2 text-xs text-gray-500">
          {!running && t("fleet.review.findings_count", { n: findings.length })}
          {!running && <span className="tabular-nums">{formatCost(round.cost_usd)}</span>}
          <StatusBadge variant={TONE[state]}>{t(`fleet.review.state.${state}`)}</StatusBadge>
        </span>
      }
    >
      <div className="space-y-3 pt-3 text-xs" data-testid="review-round" data-round={round.round}>
        <p className="text-gray-500">
          {t("fleet.review.version")}: <code>{round.base_sha.slice(0, 8)}..{round.head_sha.slice(0, 8)}</code>
          {round.dirty && ` ${t("fleet.review.dirty")}`}
          {" · "}
          {new Date(round.started_at).toLocaleString([], { hour12: false })}
          {round.model && ` · ${round.model}`}
          {!running && ` · ${t("fleet.review.tokens", { input: round.input_tokens.toLocaleString(), output: round.output_tokens.toLocaleString() })}`}
        </p>
        {round.summary && <p className="whitespace-pre-wrap break-words text-sm text-gray-300">{round.summary}</p>}
        {round.error && <p className="break-words text-error">{t("fleet.review.error", { error: round.error })}</p>}
        {reason && <p className="break-words text-warning">{t("fleet.review.handed_over", { reason })}</p>}
        {round.ci && <CIWait ci={round.ci} />}
        {round.outcome === "rework_dispatched" && <p className="text-gray-400">{t("fleet.review.sent_back")}</p>}

        {!running && (
          <div>
            <h4 className="mb-1 font-semibold text-gray-400">{t("fleet.review.findings")}</h4>
            {findings.length === 0 && <p className="text-gray-500">{t("fleet.review.no_findings")}</p>}
            <ul className="space-y-2">
              {findings.map((f, i) => (
                <li key={`${f.id}:${i}`} className="space-y-1 rounded border border-gray-800 p-2" data-testid="review-finding" data-severity={f.severity}>
                  <div className="flex flex-wrap items-center gap-2">
                    <StatusBadge size="sm" variant={SEVERITY[f.severity] ?? "neutral"}>{t(`fleet.review.severity.${f.severity}`, { defaultValue: f.severity })}</StatusBadge>
                    <code className="break-all text-gray-300">{f.file ? `${f.file}${f.line ? `:${f.line}` : ""}` : t("fleet.review.no_location")}</code>
                    {f.requires_human && <StatusBadge size="sm" variant="warning">{t("fleet.review.requires_human")}</StatusBadge>}
                  </div>
                  <p className="whitespace-pre-wrap break-words text-gray-200">{f.reason}</p>
                  <p className="whitespace-pre-wrap break-words text-gray-400"><span className="text-gray-500">{t("fleet.review.required_fix")}: </span>{f.required_fix}</p>
                  <p className="whitespace-pre-wrap break-words text-gray-400"><span className="text-gray-500">{t("fleet.review.evidence")}: </span>{f.evidence}</p>
                </li>
              ))}
            </ul>
          </div>
        )}

        {checks.length > 0 && (
          <div>
            <h4 className="mb-1 font-semibold text-gray-400">{t("fleet.review.checks")}</h4>
            <ul className="space-y-2">
              {checks.map((c, i) => (
                <li key={`${c.item}:${i}`} className="space-y-1" data-testid="review-check" data-result={c.result}>
                  <div className="flex items-start gap-2">
                    <StatusBadge size="sm" variant={CHECK[c.result] ?? "neutral"} className="shrink-0">{t(`fleet.review.check.${c.result}`, { defaultValue: c.result })}</StatusBadge>
                    <span className="min-w-0 break-words text-gray-300"><code className="text-gray-500">{c.item}</code> {itemText(c.item)}</span>
                  </div>
                  <p className="whitespace-pre-wrap break-words text-gray-400"><span className="text-gray-500">{t("fleet.review.evidence")}: </span>{c.evidence}</p>
                </li>
              ))}
            </ul>
          </div>
        )}

        {instructions.length > 0 && <p className="break-all text-warning">{t("fleet.review.instruction_files", { files: instructions.join(", ") })}</p>}
        {refused.length > 0 && <p className="break-all text-gray-400">{t("fleet.review.refused_reads", { files: refused.map((r) => r.path).join(", ") })}</p>}
      </div>
    </CollapsiblePanel>
  );
}

interface Props {
  task: FleetTask;
  delivery: FleetDelivery | null;
  /** The task's newest verification round, 0 when it has none. */
  latestAttempt: number;
}

/** What the independent AI review found in a ship task, apart from the owner's own approval. */
export default function FleetReviewPanel({ task, delivery, latestAttempt }: Props) {
  const { t } = useTranslation();
  const [view, setView] = useState<FleetTaskReviews | null>(null);
  const [error, setError] = useState("");
  const turn = useRef(0);

  const read = useCallback(async () => {
    const mine = ++turn.current;
    try {
      const got = await fleetApi.getTaskReviews(task.id);
      if (mine !== turn.current) return;
      if (got?.task_id !== task.id || !Array.isArray(got.rounds)) throw new Error(t("fleet.review.bad_reply"));
      setView(got);
      setError("");
    } catch (err) {
      if (mine !== turn.current) return;
      // An old "passed" must not stay up as if it were still known.
      setView(null);
      setError(err instanceof Error ? err.message : String(err));
    }
  }, [task.id, t]);

  useEffect(() => void read(), [read, task.status, task.updated_at, latestAttempt]);
  useEffect(() => () => void turn.current++, []);

  const waiting = task.status === "review_ready" || view?.result === "running";
  useEffect(() => {
    if (!waiting) return;
    const timer = setInterval(() => void read(), POLL_MS);
    return () => clearInterval(timer);
  }, [waiting, read]);

  const human = humanApproval(task, delivery);
  const { state, reason } = view ? reviewState(view, task) : { state: "none" as const, reason: "" };
  const shownState = error ? "unknown" : view ? state : "loading";
  const last = view?.rounds.at(-1);

  return (
    <section className="space-y-3 rounded-md border border-gray-800 bg-gray-900/40 p-4" data-testid="fleet-review" data-state={shownState}>
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="text-sm font-semibold text-white">{t("fleet.review.title")}</h2>
        {view && (
          <StatusBadge variant={view.enabled ? "info" : "neutral"}>{t(view.enabled ? "fleet.review.enabled" : "fleet.review.disabled")}</StatusBadge>
        )}
        {!view && !error && <span className="text-xs text-gray-500">{t("common.loading")}</span>}
        <Link to="/fleet/projects" className="ml-auto text-xs text-gray-400 underline hover:text-gray-200">{t("fleet.review.open_settings")}</Link>
      </div>

      {error && (
        <p className="flex flex-wrap items-center gap-2 text-xs text-warning" data-testid="review-failed">
          <span className="break-words">{t("fleet.review.read_failed", { error })}</span>
          <button type="button" onClick={() => void read()} className="underline hover:text-gray-200">{t("fleet.review_settings.retry")}</button>
        </p>
      )}

      <dl className="grid grid-cols-[auto_1fr] items-center gap-x-4 gap-y-1 text-xs text-gray-400">
        {view && (
          <>
            <dt>{t("fleet.review.result")}</dt>
            <dd data-testid="review-result"><StatusBadge variant={TONE[state]}>{t(`fleet.review.state.${state}`)}</StatusBadge></dd>
          </>
        )}
        <dt>{t("fleet.review.human")}</dt>
        <dd className={human.key === "items_approved" ? "text-success" : "text-gray-300"} data-testid="review-human" data-human={human.key}>
          {t(`fleet.review.human_state.${human.key}`, { approved: human.approved, total: human.total })}
        </dd>
        {view && (
          <>
            <dt>{t("fleet.review.rounds_used")}</dt>
            <dd className="tabular-nums text-gray-300" data-testid="review-rounds-used">{view.rounds_used ?? view.rounds.length} / {view.max_rounds}</dd>
            <dt>{t("fleet.review.cost")}</dt>
            <dd className="tabular-nums text-gray-300" data-testid="review-cost">{formatCost(view.cost_usd)} / {view.budget_usd < 0.01 ? `$${view.budget_usd}` : formatCost(view.budget_usd)}</dd>
          </>
        )}
      </dl>

      {view && (
        <>
          <p className="text-xs text-gray-500">
            {t(state === "none" ? (view.enabled ? "fleet.review.hint.none_enabled" : "fleet.review.hint.none_disabled") : state === "awaiting_ci" && last?.ci?.after_pass ? "fleet.review.hint.awaiting_ci_after_pass" : `fleet.review.hint.${state}`)}
          </p>
          {reason && <p className="break-words text-xs text-warning" data-testid="review-reason">{t("fleet.review.handed_over", { reason })}</p>}
          {view.waiver && (
            <p className="break-words text-xs text-warning" data-testid="review-waiver" data-superseded={!!view.waiver.superseded_at}>
              <span className="font-semibold">{t("fleet.review.waiver.title")}: </span>
              {t(view.waiver.superseded_at ? "fleet.review.waiver.superseded" : "fleet.review.waiver.current", {
                actor: view.waiver.actor, head: view.waiver.head_sha.slice(0, 8), time: new Date(view.waiver.at).toLocaleString([], { hour12: false }),
              })}
            </p>
          )}
          {last && reviewOutdated(view, task, latestAttempt) && (
            <p className="text-xs text-warning" data-testid="review-outdated">{t("fleet.review.outdated", { n: last.round })}</p>
          )}
          {state === "awaiting_ci" && last?.ci && <CIWait ci={last.ci} />}
          {view.rounds.length > 0 && (
            <div className="space-y-2">
              {[...view.rounds].reverse().map((round) => (
                <Round key={round.id} round={round} delivery={delivery} defaultOpen={false} />
              ))}
            </div>
          )}
        </>
      )}
    </section>
  );
}
