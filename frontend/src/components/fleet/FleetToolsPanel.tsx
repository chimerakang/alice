import { useCallback, useEffect, useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { RefreshCw } from "lucide-react";
import type { FleetToolReport, FleetToolStatus } from "@/lib/fleetApi";

const tone: Record<FleetToolStatus["status"], string> = {
  ok: "text-success",
  known_path_only: "text-warning",
  not_found: "text-error",
  not_executable: "text-error",
  version_mismatch: "text-error",
  timeout: "text-error",
};

function ToolTable({ tools }: { tools: FleetToolStatus[] }) {
  const { t } = useTranslation();
  return (
    <table className="w-full text-left text-xs">
            <thead className="text-gray-500">
              <tr>
                <th className="py-1 pr-2">{t("fleet.tools.name")}</th>
                <th className="pr-2">{t("fleet.tools.status")}</th>
                <th className="pr-2">{t("fleet.tools.path")}</th>
                <th>{t("fleet.tools.version")}</th>
              </tr>
            </thead>
            <tbody>
              {tools.map((tool) => (
                <tr key={tool.name} className="align-top border-t border-gray-800" data-testid={`tool-${tool.name}`}>
                  <td className="py-1 pr-2 text-gray-200">
                    {tool.name}
                    <span className="ml-1 text-gray-500">{tool.required ? t("fleet.tools.required") : t("fleet.tools.optional")}</span>
                  </td>
                  <td className={clsx("pr-2", tone[tool.status])}>
                    {t(`fleet.tools.state.${tool.status}`)}
                    {(tool.detail || tool.guidance) && (
                      <span className="block text-gray-400 break-words">{[tool.detail, tool.guidance].filter(Boolean).join(" — ")}</span>
                    )}
                  </td>
                  <td className="pr-2 font-mono break-all text-gray-300">{tool.path ?? "—"}</td>
                  <td className="text-gray-300">
                    {tool.version ?? "—"}
                    {tool.min_version && <span className="text-gray-500"> (≥ {tool.min_version})</span>}
                  </td>
                </tr>
              ))}
            </tbody>
    </table>
  );
}

export function FleetToolsView({
  report,
  error,
  busy,
  onRecheck,
  showSource,
}: {
  report: FleetToolReport | null;
  error: string | null;
  busy: boolean;
  onRecheck: () => void;
  showSource: boolean;
}) {
  const { t } = useTranslation();
  if (!report && !error) return null;
  if (report && !report.configured && report.tools.length === 0) return null;

  return (
    <section className="space-y-2 rounded-md border border-gray-800 p-3" data-testid="fleet-tools">
      <div className="flex items-center gap-2">
        <h3 className="flex-1 text-sm font-medium text-gray-200">{t("fleet.tools.title")}</h3>
        <button
          type="button"
          disabled={busy}
          onClick={onRecheck}
          className="inline-flex items-center gap-1 rounded-md border border-gray-700 px-2 py-1 text-xs text-gray-300 hover:bg-white/5 disabled:opacity-50"
        >
          <RefreshCw className={clsx("w-3 h-3", busy && "animate-spin")} />
          {t("fleet.tools.recheck")}
        </button>
      </div>
      {error && <p className="text-xs text-error break-words">{error}</p>}
      {report && (
        <>
          {report.snapshot && (
            <div data-testid="fleet-tools-snapshot">
              <p className="text-xs font-medium text-gray-400">
                {t("fleet.tools.at_dispatch", { time: new Date(report.snapshot.checked_at).toLocaleString() })}
              </p>
              <ToolTable tools={report.snapshot.tools} />
            </div>
          )}
          {report.snapshot && <p className="text-xs font-medium text-gray-400">{t("fleet.tools.now")}</p>}
          <ToolTable tools={report.tools} />
          {(report.environments ?? []).length > 0 && (
            <ul className="text-xs text-gray-500" data-testid="fleet-tools-environments">
              {(report.environments ?? []).map((e, i) => (
                <li key={i} className="break-words">
                  {t("fleet.tools.env_received", { purpose: e.for, names: (e.set ?? []).join(", ") || "—" })}
                </li>
              ))}
            </ul>
          )}
          <p className="text-xs text-gray-500 break-words">
            {t("fleet.tools.run_as", { user: report.run_as })}
            {report.env_keys.length > 0 && ` · ${t("fleet.tools.env_keys", { keys: report.env_keys.join(", ") })}`}
          </p>
          {showSource && <p className="text-xs text-gray-500">{t("fleet.tools.verify_source")}</p>}
        </>
      )}
    </section>
  );
}

/**
 * Tools a project needs: name, resolved path, version and status, with a
 * re-check button. Renders nothing for a project that declares no tools.
 */
export default function FleetToolsPanel({
  load,
  recheck,
  showSource = false,
}: {
  load: () => Promise<FleetToolReport>;
  recheck?: () => Promise<FleetToolReport>;
  showSource?: boolean;
}) {
  const [report, setReport] = useState<FleetToolReport | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const run = useCallback(async (fn: () => Promise<FleetToolReport>) => {
    setBusy(true);
    setError(null);
    try {
      setReport(await fn());
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }, []);

  useEffect(() => {
    void run(load);
  }, [load, run]);

  return <FleetToolsView report={report} error={error} busy={busy} onRecheck={() => void run(recheck ?? load)} showSource={showSource} />;
}
