import ModelChoice from "@/components/fleet/ModelChoice";
import { clsx } from "clsx";
import { Link } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Clock, Coins, GitPullRequest, Search, Ship } from "lucide-react";
import StatusBadge from "@/components/StatusBadge";
import FleetActions from "@/components/fleet/FleetActions";
import FleetDependencyWait from "@/components/fleet/FleetDependencyWait";
import FleetIssueOpen from "@/components/fleet/FleetIssueOpen";
import LivenessDot from "@/components/fleet/LivenessDot";
import { costUnpriced, firstLine, formatCost, formatDuration, formatTokenTotal, livenessStyle, statusLabelKey, statusTone, taskElapsedMs, waitingOnLabel } from "@/lib/fleet";
import { useNow } from "@/hooks/useNow";
import type { FleetTask } from "@/types/fleet";

/**
 * One task on the board. The card opens the task's page; what a waiting task
 * waits on has links and buttons of its own, and so sits below that link.
 */
export default function FleetTaskCard({ task, showProject = true }: { task: FleetTask; showProject?: boolean }) {
  const { t } = useTranslation();
  const now = useNow();
  const ShapeIcon = task.shape === "scout" ? Search : Ship;
  return (
    <div
      className={clsx("rounded-lg border bg-surface/60 transition-colors hover:bg-surface-hover", livenessStyle(task.liveness).ring)}
      data-task-id={task.id}
    >
    <Link to={`/fleet/tasks/${task.id}`} className="block p-3">
      <div className="flex items-center justify-between gap-2 mb-1.5">
        <StatusBadge variant={statusTone(task.status)} size="sm">
          {t(statusLabelKey(task))}
        </StatusBadge>
        <LivenessDot liveness={task.liveness} />
      </div>
      <p className="text-sm text-gray-100 leading-snug break-words line-clamp-3">
        <ShapeIcon className="w-3.5 h-3.5 inline mr-1.5 -mt-0.5 text-gray-500" />
        {task.issue_number > 0 && <span className="text-primary mr-1">#{task.issue_number}</span>}
        {firstLine(task.goal) || "—"}
      </p>
      {(task.startup_recovered || task.startup_resume_capped) && (
          <p className="text-xs text-gray-400">
            {t(task.startup_resume_capped ? "fleet.task.startup_resume_capped" : "fleet.task.startup_recovered")}
          </p>
        )}
        {task.ended_outside ? (
        <p className="mt-1 text-xs text-gray-400 break-words" data-testid="ended-outside">
          {t(`fleet.task.ended_outside_${task.ended_outside}_note`)}
        </p>
      ) : (
        task.status_reason && !task.dependency_wait && <p className="mt-1 text-xs text-gray-500 line-clamp-2 break-words">{firstLine(task.status_reason)}</p>
      )}
      {!!task.stale_days && (
        <p className="mt-1 text-xs text-warning" data-testid="stale-marker">
          {t("fleet.task.stale", { count: task.stale_days })}
        </p>
      )}
      {task.waiting_on_task && (
        <p className="mt-1 text-xs text-warning break-words" data-testid="serial-wait">
          {t("fleet.task.serial_wait", { task: waitingOnLabel(task) })}
        </p>
      )}
      {(task.suspicious_count ?? 0) > 0 && (
        <p className="mt-1 text-xs text-error" data-testid="fleet-card-suspicious">
          {t("fleet.containment.card_warnings", { count: task.suspicious_count })}
        </p>
      )}
      {(task.pending_external_actions ?? 0) > 0 && (
        <p className="mt-1 text-xs text-warning" data-testid="fleet-card-external">
          {t("fleet.containment.card_pending", { count: task.pending_external_actions })}
        </p>
      )}
      {task.model && task.model_source && (
        <p className="mt-1 text-[11px] text-gray-500 line-clamp-1 break-words" data-testid="model-choice">
          {task.model} · <ModelChoice task={task} />
        </p>
      )}
      <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-gray-500">
        {showProject && <span className="text-gray-400 truncate max-w-[10rem]">{task.project_name || task.project_id}</span>}
        <span className="flex items-center gap-1 tabular-nums">
          <Clock className="w-3 h-3" />
          {formatDuration(taskElapsedMs(task, now))}
        </span>
        <span
          className="flex items-center gap-1 tabular-nums"
          title={costUnpriced(task) ? t("fleet.task.cost_unpriced_hint", { tokens: formatTokenTotal(task) }) : undefined}
          data-testid="task-cost"
        >
          <Coins className="w-3 h-3" />
          {costUnpriced(task) ? t("fleet.task.cost_unpriced") : formatCost(task.cost_usd)}
        </span>
        {task.pr_number > 0 && (
          <span className="flex items-center gap-1">
            <GitPullRequest className="w-3 h-3" />#{task.pr_number}
          </span>
        )}
      </div>
    </Link>
      {task.dependency_wait && (
        <div className="space-y-2 border-t border-gray-800 px-3 py-2">
          <FleetDependencyWait wait={task.dependency_wait} compact />
          <FleetActions task={task} compact />
        </div>
      )}
      <FleetIssueOpen taskId={task.id} issue={task.issue_number} open={task.issue_open} compact className="border-t border-gray-800 px-3 py-2" />
    </div>
  );
}
