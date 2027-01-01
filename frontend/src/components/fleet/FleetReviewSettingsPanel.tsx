import { useCallback, useEffect, useRef, useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { RefreshCw } from "lucide-react";
import StatusBadge from "@/components/StatusBadge";
import { FleetApiError, fleetApi } from "@/lib/fleetApi";
import { formatCost } from "@/lib/fleet";
import { reviewChangeApplied, reviewDraft, reviewLimitsChange, type ReviewDraft, type ReviewLimit } from "@/lib/fleetReview";
import type { FleetReviewSettings, FleetReviewSettingsRequest } from "@/types/fleet";
import { fleetButton, fleetInput } from "./fleetStyles";
import TokenForm from "./FleetTokenForm";

const LIMITS: ReviewLimit[] = ["max_rounds", "budget_usd"];
const NOTES = ["budget", "rework", "timing", "no_merge"] as const;

interface Props {
  projectId: string;
  /** Changes whenever the project does, here or elsewhere. */
  stamp: string;
  /** The project has no verify commands, which the review depends on. */
  unverified: boolean;
}

/**
 * A project's independent AI review: the switch and its two limits. What is
 * shown is always what the server last answered; when that is not known, it
 * says so instead of showing a value.
 */
export default function FleetReviewSettingsPanel({ projectId, stamp, unverified }: Props) {
  const { t } = useTranslation();
  const [settings, setSettings] = useState<FleetReviewSettings | null>(null);
  const [draft, setDraft] = useState<ReviewDraft>({ max_rounds: "", budget_usd: "" });
  const [readError, setReadError] = useState("");
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState<{ ok: boolean; text: string } | null>(null);
  const [needToken, setNeedToken] = useState(false);

  // State set by a click is not there yet for a second click in the same
  // moment, so the guard against saving twice is a ref.
  const busy = useRef(false);
  // Numbers the reads; only the newest may be shown. A save takes a number
  // too, so a read from before it cannot bring the old values back.
  const turn = useRef(0);
  const shown = useRef<FleetReviewSettings | null>(null);

  const explain = useCallback(
    (err: unknown): string => {
      if (!(err instanceof FleetApiError)) return err instanceof Error ? err.message : String(err);
      if (err.unauthorized) return t("fleet.review_settings.error_unauthorized");
      if (err.status === 403) return t("fleet.review_settings.error_forbidden");
      if (err.status === 404) return t("fleet.review_settings.error_not_found");
      if (err.disabled) return t("fleet.review_settings.error_disabled");
      if (err.status === 400) return t("fleet.review_settings.error_invalid", { error: err.message });
      return t("fleet.review_settings.error_other", { error: err.message });
    },
    [t],
  );

  /** Shows the server's values. Typed limits stay, except those in `fields` and untouched ones. */
  const show = useCallback((next: FleetReviewSettings | null, fields: ReviewLimit[] = []) => {
    const before = shown.current && reviewDraft(shown.current);
    shown.current = next;
    setSettings(next);
    if (!next) return;
    const stored = reviewDraft(next);
    setDraft((cur) => {
      const merged = { ...cur };
      for (const f of LIMITS) if (!before || fields.includes(f) || cur[f] === before[f]) merged[f] = stored[f];
      return merged;
    });
  }, []);

  const read = useCallback(async (): Promise<FleetReviewSettings | null> => {
    const mine = ++turn.current;
    try {
      const got = await fleetApi.getProjectReview(projectId);
      if (mine !== turn.current) return null;
      if (got?.project_id !== projectId) throw new Error(t("fleet.review_settings.error_mismatch"));
      show(got);
      setReadError("");
      return got;
    } catch (err) {
      if (mine === turn.current) {
        show(null);
        setReadError(explain(err));
      }
      return null;
    }
  }, [projectId, show, explain, t]);

  useEffect(() => {
    // A save under way ends with the newest values itself.
    if (!busy.current) void read();
  }, [read, stamp]);
  useEffect(() => () => void turn.current++, []);

  async function reload() {
    if (busy.current) return;
    busy.current = true;
    setSaving(true);
    setMessage(null);
    await read();
    busy.current = false;
    setSaving(false);
  }

  async function save(change: FleetReviewSettingsRequest) {
    if (busy.current || !settings) return;
    busy.current = true;
    turn.current++;
    setSaving(true);
    setMessage(null);
    const fields = LIMITS.filter((f) => f in change);
    try {
      const got = await fleetApi.setProjectReview(projectId, change);
      if (got && reviewChangeApplied(projectId, got, change)) {
        show(got, fields);
        setNeedToken(false);
        setMessage({ ok: true, text: t("fleet.review_settings.saved") });
      } else {
        await read();
        setMessage({ ok: false, text: t("fleet.review_settings.error_mismatch") });
      }
    } catch (err) {
      if (err instanceof FleetApiError && err.unauthorized) setNeedToken(true);
      setMessage({ ok: false, text: explain(err) });
      // Refused outright, nothing was written. After anything else, such as a
      // lost connection, the change may have gone through: ask what is stored.
      const refused = err instanceof FleetApiError && err.status >= 400 && err.status < 500;
      if (!refused) {
        const got = await read();
        if (got && reviewChangeApplied(projectId, got, change)) {
          show(got, fields);
          setMessage({ ok: true, text: t("fleet.review_settings.saved_after_all") });
        }
      }
    } finally {
      busy.current = false;
      setSaving(false);
    }
  }

  const title = (
    <h3 className="text-xs font-semibold uppercase tracking-wider text-gray-400">{t("fleet.review_settings.title")}</h3>
  );
  const reloadButton = (
    <button type="button" onClick={() => void reload()} disabled={saving} className="inline-flex items-center gap-1 text-xs text-gray-400 hover:text-gray-200 disabled:opacity-50" data-testid="review-reload">
      <RefreshCw className={clsx("h-3 w-3", saving && "animate-spin")} />
      {settings ? t("fleet.review_settings.reload") : t("fleet.review_settings.retry")}
    </button>
  );
  const feedback = (
    <>
      {message && (
        <p role={message.ok ? "status" : "alert"} className={clsx("text-xs break-words", message.ok ? "text-success" : "text-error")} data-testid="review-message">
          {message.text}
        </p>
      )}
      {needToken && <TokenForm onSaved={() => { setNeedToken(false); setMessage(null); }} />}
    </>
  );

  if (!settings) {
    return (
      <section className="space-y-2 rounded-md border border-gray-800 p-3" data-testid="review-settings" data-state={readError ? "unknown" : "loading"}>
        <div className="flex flex-wrap items-center gap-2">
          {title}
          {readError ? <StatusBadge variant="warning">{t("fleet.review_settings.unknown")}</StatusBadge> : <span className="text-xs text-gray-500">{t("common.loading")}</span>}
          {readError && reloadButton}
        </div>
        {readError && <p className="text-xs text-warning break-words" data-testid="review-read-error">{t("fleet.review_settings.read_failed", { error: readError })}</p>}
        {feedback}
      </section>
    );
  }

  const { change, invalid } = reviewLimitsChange(settings, draft);
  const dirty = Object.keys(change).length > 0;
  const wording = (field: ReviewLimit, value: number) =>
    field === "max_rounds" ? t("fleet.review_settings.rounds_value", { n: value }) : formatLimit(value);

  return (
    <section className="space-y-3 rounded-md border border-gray-800 p-3" data-testid="review-settings" data-state={settings.enabled ? "on" : "off"} aria-busy={saving}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
        {title}
        <button
          type="button"
          role="switch"
          aria-checked={settings.enabled}
          aria-label={t("fleet.review_settings.switch")}
          disabled={saving}
          onClick={() => void save({ enabled: !settings.enabled })}
          className={clsx("relative h-5 w-9 shrink-0 rounded-full border transition-colors disabled:opacity-50", settings.enabled ? "border-success/50 bg-success/40" : "border-gray-600 bg-gray-700")}
          data-testid="review-switch"
        >
          <span className={clsx("absolute left-0.5 top-0.5 h-3.5 w-3.5 rounded-full bg-white transition-transform", settings.enabled && "translate-x-4")} />
        </button>
        <span className={clsx("text-sm", settings.enabled ? "text-success" : "text-gray-300")} data-testid="review-enabled">
          {t(settings.enabled ? "fleet.review_settings.on" : "fleet.review_settings.off")}
        </span>
        <span className="text-xs text-gray-500">
          {t(settings.overrides.enabled === null ? "fleet.review_settings.source_global" : "fleet.review_settings.source_project")}
        </span>
        <span className="ml-auto">{reloadButton}</span>
      </div>
      <p className="text-xs text-gray-500">{t("fleet.review_settings.intro")}</p>
      {settings.enabled && unverified && <p className="text-xs text-warning" data-testid="review-no-verify">{t("fleet.review_settings.no_verify")}</p>}

      <form
        className="space-y-3"
        onSubmit={(e) => {
          e.preventDefault();
          if (dirty && invalid.length === 0) void save(change);
        }}
      >
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          {LIMITS.map((field) => {
            const inherited = settings.overrides[field] === null;
            const bad = invalid.includes(field);
            return (
              <div key={field} className="space-y-1 text-xs text-gray-400" data-limit={field}>
                <label className="block space-y-1">
                  <span>{t(`fleet.review_settings.${field}`)}</span>
                  <input
                    value={draft[field]}
                    onChange={(e) => setDraft((d) => ({ ...d, [field]: e.target.value }))}
                    disabled={saving}
                    inputMode={field === "max_rounds" ? "numeric" : "decimal"}
                    placeholder={t("fleet.review_settings.placeholder", { value: wording(field, settings.defaults[field]) })}
                    aria-invalid={bad}
                    className={clsx(fleetInput, bad && "border-error/60")}
                  />
                </label>
                {bad && <p className="text-error">{t(`fleet.review_settings.invalid_${field}`)}</p>}
                <p className="flex flex-wrap items-center gap-x-2 text-gray-500">
                  <span data-testid="review-effective">
                    {t("fleet.review_settings.effective", { value: wording(field, settings[field]) })}
                    {" · "}
                    {inherited
                      ? t("fleet.review_settings.source_global")
                      : `${t("fleet.review_settings.source_project")} ${t("fleet.review_settings.global_is", { value: wording(field, settings.defaults[field]) })}`}
                  </span>
                  {!inherited && (
                    <button type="button" disabled={saving} onClick={() => void save({ [field]: null })} className="text-primary hover:underline disabled:opacity-50" data-testid="review-restore">
                      {t("fleet.review_settings.restore")}
                    </button>
                  )}
                </p>
              </div>
            );
          })}
        </div>
        <button type="submit" disabled={saving || !dirty || invalid.length > 0} className={fleetButton} data-testid="review-save">
          {saving ? t("fleet.actions.working") : t("fleet.review_settings.save")}
        </button>
      </form>
      {feedback}

      <details className="text-xs text-gray-400">
        <summary className="cursor-pointer hover:text-gray-200">{t("fleet.review_settings.help")}</summary>
        <dl className="mt-2 space-y-2">
          {NOTES.map((note) => (
            <div key={note}>
              <dt className="text-gray-300">{t(`fleet.review_settings.note.${note}_title`)}</dt>
              <dd className="text-gray-500">{t(`fleet.review_settings.note.${note}`)}</dd>
            </div>
          ))}
        </dl>
      </details>
    </section>
  );
}

/** Two decimals, or as many as a limit below a cent needs: it must not read as $0.00. */
function formatLimit(usd: number): string {
  return Number(usd.toFixed(2)) === usd ? formatCost(usd) : `$${usd}`;
}
