import { useCallback, useEffect, useState } from "react";
import { clsx } from "clsx";
import { useTranslation } from "react-i18next";
import { AlertTriangle, CheckCircle2, FolderGit2, Plus, XCircle } from "lucide-react";
import { fleetButton as button, fleetInput as input } from "@/components/fleet/fleetStyles";
import FleetReadinessPanel from "@/components/fleet/FleetReadinessPanel";
import FleetReviewSettingsPanel from "@/components/fleet/FleetReviewSettingsPanel";
import TokenForm from "@/components/fleet/FleetTokenForm";
import FleetToolsPanel from "@/components/fleet/FleetToolsPanel";
import FleetUnavailable from "@/components/fleet/FleetUnavailable";
import { FleetApiError, fleetApi } from "@/lib/fleetApi";
import { formatDuration } from "@/lib/fleet";
import { projectDraft, projectRequest, type ProjectDraft } from "@/lib/fleetForms";
import { useFleet } from "@/hooks/useFleet";
import { useFleetStore } from "@/stores/fleetStore";
import { useLanguageStore } from "@/stores/languageStore";
import type { FleetProject, FleetTrustMode, FleetVerification, FleetWorktree } from "@/types/fleet";

const TRUST_MODES: FleetTrustMode[] = ["local-only", "direct-pr", "no-mistakes"];

function ProjectPanel({ project }: { project: FleetProject }) {
  const { t } = useTranslation();
  const load = useFleetStore((s) => s.load);
  const [draft, setDraft] = useState<ProjectDraft>(() => projectDraft(project));
  const availableLanguages = useLanguageStore((state) => state.availableLanguages);
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState<{ ok: boolean; text: string } | null>(null);
  const [needToken, setNeedToken] = useState(false);
  const [trying, setTrying] = useState(false);
  const [results, setResults] = useState<FleetVerification[] | null>(null);
  const [trees, setTrees] = useState<FleetWorktree[] | null>(null);

  const saved = JSON.stringify(projectDraft(project));
  const dirty = JSON.stringify(draft) !== saved;
  // The form follows the saved values when those change. A change elsewhere in
  // the project, such as its AI review, leaves what is being typed alone.
  const [base, setBase] = useState(saved);
  if (base !== saved) {
    setBase(saved);
    setDraft(projectDraft(project));
    setResults(null);
  }

  useEffect(() => {
    let stale = false;
    fleetApi
      .listProjectWorktrees(project.id)
      .then((list) => !stale && setTrees(list))
      .catch(() => !stale && setTrees([]));
    return () => {
      stale = true;
    };
  }, [project.id, project.updated_at]);

  const fail = useCallback((err: unknown) => {
    if (err instanceof FleetApiError && err.unauthorized) setNeedToken(true);
    setMessage({ ok: false, text: err instanceof Error ? err.message : String(err) });
  }, []);

  async function save() {
    const built = projectRequest(draft);
    if (!built.req) {
      setMessage({ ok: false, text: t(`fleet.projects.error_${built.error}`) });
      return;
    }
    setSaving(true);
    setMessage(null);
    try {
      await fleetApi.updateProject(project.id, built.req);
      await load();
      setMessage({ ok: true, text: t("fleet.projects.saved") });
    } catch (err) {
      fail(err);
    } finally {
      setSaving(false);
    }
  }

  const loadTools = useCallback(() => fleetApi.getProjectTools(project.id), [project.id]);

  async function tryVerify() {
    setTrying(true);
    setMessage(null);
    setResults(null);
    try {
      setResults(await fleetApi.tryVerify(project.id));
    } catch (err) {
      fail(err);
    } finally {
      setTrying(false);
    }
  }

  const set = <K extends keyof ProjectDraft>(key: K, value: ProjectDraft[K]) => setDraft((d) => ({ ...d, [key]: value }));
  // Judged by what is saved: typing commands does not make the project checked.
  const unverified = (project.verify_commands ?? []).length === 0;

  return (
    <section id={projectAnchor(project.id)} className="rounded-lg border border-gray-800 bg-surface/40 p-4 space-y-4" data-project={project.id}>
      <header className="space-y-1">
        <h2 className="flex items-center gap-2 text-base font-semibold text-white">
          <FolderGit2 className="w-4 h-4 text-primary" />
          {project.name || project.id}
          <code className="text-xs font-normal text-gray-600">{project.id}</code>
          {unverified && (
            <span className="rounded border border-warning/40 bg-warning/10 px-1.5 text-xs font-normal text-warning">{t("fleet.projects.no_verify_badge")}</span>
          )}
        </h2>
        <p className="text-xs font-mono text-gray-500 break-all">{project.repo_path}</p>
        <p className="text-xs text-gray-500">
          {t("fleet.projects.branch")}: <span className="text-gray-300">{project.default_branch}</span>
          {" · "}
          {t("fleet.projects.remote")}: <span className="text-gray-300">{project.remote || t("fleet.projects.no_remote")}</span>
          {" · "}
          {t("fleet.projects.topics")}:{" "}
          <span className="text-gray-300">
            {(project.topics ?? []).length === 0
              ? t("fleet.projects.no_topics")
              : project.topics.map((tp) => `${tp.chat_id}${tp.thread_id ? `/${tp.thread_id}` : ""}`).join(", ")}
          </span>
        </p>
      </header>

      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-6">
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.name")}
          <input value={draft.name} onChange={(e) => set("name", e.target.value)} className={input} />
        </label>
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.default_branch")}
          <input value={draft.default_branch} onChange={(e) => set("default_branch", e.target.value)} className={clsx(input, "font-mono")} />
        </label>
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.branch_prefix")}
          <input value={draft.branch_prefix} onChange={(e) => set("branch_prefix", e.target.value)} placeholder="feat/" className={clsx(input, "font-mono")} />
        </label>
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.trust_mode")}
          <select value={draft.trust_mode} onChange={(e) => set("trust_mode", e.target.value as FleetTrustMode)} className={input}>
            {TRUST_MODES.map((mode) => (
              <option key={mode} value={mode}>
                {t(`fleet.trust.${mode}`)}
              </option>
            ))}
          </select>
        </label>
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.issue_language")}
          <select value={draft.issue_language} onChange={(e) => set("issue_language", e.target.value)} className={input} data-testid="project-issue-language" title={t("fleet.projects.issue_language_help")}>
            <option value="">{t("fleet.projects.issue_language_default")}</option>
            {availableLanguages.map((l) => (
              <option key={l.code} value={l.code}>
                {l.name}
              </option>
            ))}
          </select>
        </label>
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.max_concurrent")}
          <input value={draft.max_concurrent} onChange={(e) => set("max_concurrent", e.target.value)} inputMode="numeric" className={input} />
        </label>
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.task_budget")}
          <input value={draft.task_budget} onChange={(e) => set("task_budget", e.target.value)} inputMode="decimal" placeholder={t("fleet.projects.budget_default")} className={input} />
        </label>
        <label className="space-y-1 text-xs text-gray-400">
          {t("fleet.projects.daily_budget")}
          <input value={draft.daily_budget} onChange={(e) => set("daily_budget", e.target.value)} inputMode="decimal" placeholder={t("fleet.projects.budget_default")} className={input} />
        </label>
      </div>
      <p className="text-xs text-gray-500">{t("fleet.projects.default_branch_help")} {t(`fleet.trust_help.${draft.trust_mode}`)}</p>

      <label className="flex items-start gap-2 text-xs text-gray-400">
        <input type="checkbox" checked={draft.serial} onChange={(e) => set("serial", e.target.checked)} className="mt-0.5" data-testid="project-serial" />
        <span>
          <span className="text-gray-200">{t("fleet.projects.serial")}</span>
          <span className="block text-gray-500">
            {t("fleet.projects.serial_help")}
            {draft.serial && draft.trust_mode === "direct-pr" && <> {t("fleet.projects.serial_direct_pr")}</>}
          </span>
        </span>
      </label>

      <label className="flex items-start gap-2 text-xs text-gray-400">
        <input type="checkbox" checked={draft.skip_merge_checks} onChange={(e) => set("skip_merge_checks", e.target.checked)} className="mt-0.5" data-testid="project-skip-merge-checks" />
        <span>
          <span className="text-gray-200">{t("fleet.projects.skip_merge_checks")}</span>
          <span className="block text-gray-500">{t("fleet.projects.skip_merge_checks_help")}</span>
        </span>
      </label>

      <label className="flex items-start gap-2 text-xs text-gray-400">
        <input type="checkbox" checked={draft.issue_auto_close} onChange={(e) => set("issue_auto_close", e.target.checked)} className="mt-0.5" data-testid="project-issue-auto-close" />
        <span>
          <span className="text-gray-200">{t("fleet.projects.issue_auto_close")}</span>
          <span className="block text-gray-500">{t("fleet.projects.issue_auto_close_help")}</span>
        </span>
      </label>

      {unverified && (
        <p className="flex items-start gap-2 rounded-md border border-warning/30 bg-warning/10 px-3 py-2 text-xs text-warning" data-testid="no-verify-warning">
          <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
          {t("fleet.projects.no_verify_warning")}
        </p>
      )}
      <label className="block space-y-1 text-xs text-gray-400">
        {t("fleet.projects.verify_commands")}
        <textarea value={draft.verify} onChange={(e) => set("verify", e.target.value)} rows={3} placeholder={"go build ./...\ngo test ./..."} className={clsx(input, "font-mono")} />
      </label>

      <label className="block space-y-1 text-xs text-gray-400">
        {t("fleet.projects.task_env")}
        <textarea value={draft.task_env} onChange={(e) => set("task_env", e.target.value)} rows={2} placeholder={"STRIPE_TEST_KEY\nAPI_KEY=APP_TEST_API_KEY"} className={clsx(input, "font-mono")} />
        <span className="block text-gray-500">{t("fleet.projects.task_env_help")}</span>
      </label>

      <div className="flex flex-wrap items-center gap-2">
        <button type="button" onClick={() => void save()} disabled={saving || !dirty} className={button}>
          {saving ? t("fleet.actions.working") : t("common.save")}
        </button>
        <button
          type="button"
          onClick={() => void tryVerify()}
          disabled={trying || dirty || (project.verify_commands ?? []).length === 0}
          title={dirty ? t("fleet.projects.try_save_first") : ""}
          className="rounded-md border border-gray-700 px-3 py-1.5 text-sm text-gray-300 hover:bg-white/5 disabled:opacity-50"
        >
          {trying ? t("fleet.projects.trying") : t("fleet.projects.try_verify")}
        </button>
        {message && <span className={clsx("text-xs break-words", message.ok ? "text-success" : "text-error")}>{message.text}</span>}
      </div>
      {needToken && <TokenForm onSaved={() => { setNeedToken(false); setMessage(null); }} />}
      <FleetReviewSettingsPanel projectId={project.id} stamp={project.updated_at ?? ""} unverified={unverified} />
      <FleetToolsPanel
        key={project.updated_at}
        load={loadTools}
        recheck={() => fleetApi.recheckProjectTools(project.id)}
      />

      {results && (
        <div className="space-y-2" data-testid="verify-results">
          {results.map((r) => (
            <div key={r.step_index} className="rounded-md border border-gray-800">
              <div className="flex flex-wrap items-center gap-2 px-3 py-1.5 text-sm">
                {r.passed ? <CheckCircle2 className="w-4 h-4 text-success" /> : <XCircle className="w-4 h-4 text-error" />}
                <code className="min-w-0 flex-1 break-all text-gray-200">{r.command}</code>
                <span className="text-xs text-gray-500 tabular-nums">
                  {t("fleet.task.exit_code", { code: r.exit_code })} · {formatDuration(r.duration_ms)}
                  {r.timed_out && ` · ${t("fleet.task.timed_out")}`}
                </span>
              </div>
              {(r.output_tail || r.error) && (
                <pre className="max-h-56 overflow-auto border-t border-gray-800 bg-black/40 p-3 text-xs text-gray-300 whitespace-pre-wrap break-words">
                  {r.error ? `${r.error}\n` : ""}
                  {r.output_tail}
                </pre>
              )}
            </div>
          ))}
        </div>
      )}

      <div>
        <h3 className="mb-1.5 text-xs font-semibold uppercase tracking-wider text-gray-400">
          {t("fleet.projects.worktrees")} {trees ? `· ${trees.length}` : ""}
        </h3>
        {trees === null && <p className="text-xs text-gray-600">{t("common.loading")}</p>}
        {trees?.length === 0 && <p className="text-xs text-gray-600">{t("fleet.projects.no_worktrees")}</p>}
        <ul className="space-y-1">
          {trees?.map((tree) => (
            <li key={tree.path} className="flex flex-wrap items-center gap-2 text-xs" data-worktree={tree.path}>
              <code className="min-w-0 flex-1 break-all text-gray-400">{tree.path}</code>
              <span className="font-mono text-gray-500">{tree.branch}</span>
              {tree.task_id && <span className="text-gray-500">{tree.task_id} · {tree.task_status}</span>}
              {tree.dirty && <span className="rounded border border-warning/40 bg-warning/10 px-1.5 text-warning">{t("fleet.projects.dirty")}</span>}
              {tree.orphan && <span className="rounded border border-error/40 bg-error/10 px-1.5 text-error">{t("fleet.projects.orphan")}</span>}
              {tree.missing && <span className="rounded border border-gray-600 px-1.5 text-gray-400">{t("fleet.projects.missing")}</span>}
            </li>
          ))}
        </ul>
      </div>
    </section>
  );
}

const projectAnchor = (id: string) => `project-${id}`;

/** Register repositories and set how the fleet treats each. */
export default function FleetProjects() {
  const { t } = useTranslation();
  const { loaded, unavailable, error, projects, load } = useFleet();
  const [path, setPath] = useState("");
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [needToken, setNeedToken] = useState(false);

  if (!loaded) return <p className="text-sm text-gray-500">{t("common.loading")}</p>;
  if (unavailable) return <FleetUnavailable reason={unavailable} error={error} />;
  const unverified = projects.filter((p) => (p.verify_commands ?? []).length === 0);

  async function register() {
    setBusy(true);
    setMessage("");
    try {
      await fleetApi.registerProject({ repo_path: path.trim() });
      setPath("");
      await load();
    } catch (err) {
      if (err instanceof FleetApiError && err.unauthorized) setNeedToken(true);
      setMessage(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="space-y-5" data-testid="fleet-projects">
      <div>
        <h1 className="text-2xl font-bold text-white">{t("fleet.projects.title")}</h1>
        <p className="text-sm text-gray-500">{t("fleet.projects.subtitle")}</p>
      </div>

      <div className="rounded-lg border border-gray-800 p-4 space-y-2">
        <div className="flex flex-wrap gap-2">
          <input value={path} onChange={(e) => setPath(e.target.value)} placeholder={t("fleet.projects.path_placeholder")} className={clsx(input, "flex-1 min-w-[14rem] font-mono")} />
          <button type="button" onClick={() => void register()} disabled={busy || path.trim() === ""} className={clsx(button, "inline-flex items-center gap-1.5")}>
            <Plus className="w-4 h-4" />
            {t("fleet.projects.register")}
          </button>
        </div>
        <p className="text-xs text-gray-500">{t("fleet.projects.register_hint")}</p>
        {message && !needToken && <p className="text-xs text-error break-words">{message}</p>}
        {needToken && <TokenForm onSaved={() => { setNeedToken(false); setMessage(""); }} />}
      </div>

      <FleetReadinessPanel />

      {unverified.length > 0 && (
        <p className="rounded-md border border-warning/30 bg-warning/10 px-3 py-2 text-sm text-warning" data-testid="no-verify-summary">
          {t("fleet.projects.no_verify_summary", { count: unverified.length })}{" "}
          {unverified.map((p, i) => (
            <span key={p.id}>
              {i > 0 && "、"}
              <a href={`#${projectAnchor(p.id)}`} className="underline hover:text-gray-200">
                {p.name || p.id}
              </a>
            </span>
          ))}
        </p>
      )}

      {projects.length === 0 && <p className="text-sm text-gray-500">{t("fleet.projects.empty")}</p>}
      {projects.map((project) => (
        <ProjectPanel key={project.id} project={project} />
      ))}
    </div>
  );
}
