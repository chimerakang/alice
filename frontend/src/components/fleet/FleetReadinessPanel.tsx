import { useCallback, useEffect, useRef, useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { RefreshCw } from "lucide-react";
import { fleetApi, type FleetReadiness, type FleetReadinessFinding } from "@/lib/fleetApi";

const tone: Record<FleetReadinessFinding["severity"], string> = {
  blocker: "text-error",
  warning: "text-warning",
  info: "text-gray-500",
};

interface ViewProps {
  report: FleetReadiness | null;
  error: string;
  busy: boolean;
  /** Only the headline, and only when something is wrong. */
  compact?: boolean;
  onRecheck: () => void;
}

export function FleetReadinessView({ report, error, busy, compact = false, onRecheck }: ViewProps) {
  const { t } = useTranslation();
  const findings = report?.findings ?? [];
  const count = (severity: FleetReadinessFinding["severity"]) => findings.filter((f) => f.severity === severity).length;
  const blockers = count("blocker");
  const warnings = count("warning");
  const clear = blockers + warnings === 0;
  if (!report && (!error || compact)) return null;
  if (compact && clear) return null;

  const summary =
    blockers > 0
      ? t("fleet.readiness.blocked", { blockers, warnings })
      : warnings > 0
        ? t("fleet.readiness.warnings", { warnings })
        : t("fleet.readiness.clear");
  const box = blockers > 0 ? "border-error/40 bg-error/10" : clear ? "border-gray-800" : "border-warning/30 bg-warning/10";

  if (compact) {
    return (
      <p className={clsx("rounded-md border px-3 py-2 text-sm", box, blockers > 0 ? "text-error" : "text-warning")} data-testid="fleet-readiness-summary">
        {summary}{" "}
        <Link to="/fleet/projects" className="underline hover:text-gray-200">
          {t("fleet.readiness.details")}
        </Link>
      </p>
    );
  }
  return (
    <section className={clsx("space-y-2 rounded-lg border p-4", box)} data-testid="fleet-readiness">
      <div className="flex items-center gap-2">
        <h2 className="flex-1 text-sm font-semibold text-gray-200">{t("fleet.readiness.title")}</h2>
        <button
          type="button"
          disabled={busy}
          onClick={onRecheck}
          className="inline-flex items-center gap-1 rounded-md border border-gray-700 px-2 py-1 text-xs text-gray-300 hover:bg-white/5 disabled:opacity-50"
        >
          <RefreshCw className={clsx("w-3 h-3", busy && "animate-spin")} />
          {t("fleet.readiness.recheck")}
        </button>
      </div>
      {error && <p className="text-xs text-error break-words">{error}</p>}
      {report && (
        <>
          <p className="text-sm text-gray-300">{summary}</p>
          <ul className="space-y-1.5">
            {findings.map((f, i) => (
              <li key={i} className="text-xs text-gray-300 whitespace-pre-line break-words" data-severity={f.severity}>
                <span className={clsx("mr-1 font-medium", tone[f.severity])}>{t(`fleet.readiness.severity.${f.severity}`)}</span>
                {f.message}
              </li>
            ))}
          </ul>
          <p className="text-xs text-gray-500">{t("fleet.readiness.caveat")}</p>
        </>
      )}
    </section>
  );
}

/** What will keep ship tasks from working in the sandbox, as the service sees it. */
export default function FleetReadinessPanel({ compact = false }: { compact?: boolean }) {
  const { i18n } = useTranslation();
  const [report, setReport] = useState<FleetReadiness | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const latest = useRef(0);
  const language = i18n.language;

  const check = useCallback(async () => {
    const run = ++latest.current;
    setBusy(true);
    try {
      const next = await fleetApi.getReadiness(language);
      if (run !== latest.current) return;
      setReport(next);
      setError("");
    } catch (err) {
      if (run === latest.current) setError(err instanceof Error ? err.message : String(err));
    } finally {
      if (run === latest.current) setBusy(false);
    }
  }, [language]);

  useEffect(() => {
    const runs = latest;
    void check();
    return () => {
      runs.current++; // an answer still on its way is no longer wanted
    };
  }, [check]);

  return <FleetReadinessView report={report} error={error} busy={busy} compact={compact} onRecheck={() => void check()} />;
}
