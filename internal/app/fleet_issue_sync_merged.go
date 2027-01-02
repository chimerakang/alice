package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

// A pull request merged on GitHub while its task still waits for the owner,
// at review_ready or needs_decision (issue #319). The task is finished only
// when the merge is shown to be its own work: the recorded pull request, from
// the task's branch, into the task's target branch, holding the task's head
// commit. Nothing is pushed, opened or run again, and acceptance items keep
// whatever was decided on them.

// fleetMergedOutsideInterval is how often a needs_decision task's pull
// request is looked at. A review_ready one is read at every sync already.
const fleetMergedOutsideInterval = fleet.DefaultReconcileInterval

func waitingOnOwner(task fleet.Task) bool {
	return task.Status == fleet.StatusReviewReady || task.Status == fleet.StatusNeedsDecision
}

func issueClosed(issue *ghissue.IssueContext) bool {
	return issue != nil && strings.EqualFold(strings.TrimSpace(issue.State), "closed")
}

// checkMergedHead returns nil when a merged pull request holds the work of
// the task: it came from the task's branch and brought in its head commit.
// More commits may have followed, such as GitHub's "Update branch".
func (s *FleetIssueSync) checkMergedHead(ctx context.Context, task fleet.Task, project fleet.Project, pr FleetPullRequest) error {
	if pr.HeadBranch != task.Branch {
		return fmt.Errorf("it came from branch %q, not %q", pr.HeadBranch, task.Branch)
	}
	head, _, err := s.Host.LocalCommit(ctx, project.RepoPath, "refs/heads/"+task.Branch)
	if err != nil {
		return fmt.Errorf("the task's head commit cannot be read: %w", err)
	}
	if head == "" {
		return errors.New("the task's head commit is not known")
	}
	if head == pr.HeadSHA {
		return nil
	}
	for _, c := range pr.Commits {
		if c == head {
			return nil
		}
	}
	return fmt.Errorf("it merged %s, which does not hold the task's head %s", shortSHA(pr.HeadSHA), shortSHA(head))
}

// landedGate is how the acceptance items of a landed task stand, or nil when
// it has none to decide.
func (s *FleetIssueSync) landedGate(ctx context.Context, in issueSyncInput) *acceptGate {
	if s.Acceptance == nil {
		return nil
	}
	state, err := s.Acceptance(ctx, in.Task.ID)
	if err != nil {
		return &acceptGate{Code: "unreadable", Message: in.t("fleet_issue_gate_unreadable")}
	}
	if !state.Structured {
		return nil
	}
	gate := evaluateAcceptGate(state, true)
	if gate.OK && in.Issue != nil && !issueCriteriaCovered(state, in.Issue) {
		gate = acceptGate{Code: "criteria_changed", Message: in.t("fleet_issue_gate_criteria_changed")}
		if onlyExternalUncovered(state, in.Issue) {
			gate = acceptGate{Code: acceptGateExternalPending, Message: in.t("fleet_issue_gate_external_pending")}
		}
	}
	return &gate
}

// mayFinishMerged reports whether a verified merge finishes a waiting task:
// its items are all approved, or someone has closed the issue. Items left for
// after the approval do not hold it: they can only be carried out once the
// task is done, and they keep the issue open.
func (in issueSyncInput) mayFinishMerged() bool {
	return in.Acceptance == nil || in.Acceptance.OK || in.Acceptance.Code == acceptGateExternalPending || issueClosed(in.Issue)
}

// resolveMergedOutside sets the stage of a needs_decision task whose pull
// request was merged meanwhile. Anything else leaves it a problem to decide.
func (s *FleetIssueSync) resolveMergedOutside(ctx context.Context, in *issueSyncInput) {
	seen := *in
	s.resolvePR(ctx, &seen)
	if seen.PR != nil && seen.PR.Merged() {
		*in = seen
	}
}

// finishMergedOutside moves a waiting task whose merge was verified to done.
func (s *FleetIssueSync) finishMergedOutside(ctx context.Context, in issueSyncInput) (fleet.Task, error) {
	const reason = "PR merged on GitHub"
	task := in.Task
	if task.Status == fleet.StatusNeedsDecision {
		// The lifecycle has no direct step.
		if _, err := s.Store.Transition(ctx, task.ID, fleet.StatusReviewReady, reason); err != nil {
			return task, err
		}
	}
	updated, err := s.Store.Transition(ctx, task.ID, fleet.StatusDone, reason)
	if err != nil {
		return task, err
	}
	payload := map[string]any{
		"from": task.Status, "to": updated.Status, "reason": reason, "pull_request": task.PRNumber, "issue": task.Source.IssueNumber,
		"base": in.PR.BaseBranch, "head_sha": in.PR.HeadSHA, "merge_commit": in.PR.MergeCommit,
	}
	if in.Acceptance != nil && !in.Acceptance.OK {
		payload["acceptance_open"] = in.Acceptance.Open
	}
	if _, err := s.Store.AppendEvent(ctx, task.ID, fleet.EventReconciled, payload); err != nil {
		log.Printf("[fleet] record the merge of task %s: %v", task.ID, err)
	}
	return updated, nil
}

func (s *FleetIssueSync) mergedOutsideDue(task fleet.Task) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, checked := s.issueChecked[task.ID]
	return !checked || time.Since(last) >= fleetMergedOutsideInterval
}

// fleetVerifiedPullRequests is what alice-core's Reconciler reads pull
// requests with. The Reconciler finishes any waiting task whose pull request
// was merged; this keeps it from doing so for a merge that is not the task's
// work or went to another branch, and while the issue is open with items
// nobody approved, by answering that with an error, which leaves the task
// alone.
type fleetVerifiedPullRequests struct{ sync *FleetIssueSync }

func (r fleetVerifiedPullRequests) PullRequestState(ctx context.Context, dir string, number int) (fleet.PullRequestState, error) {
	pr, err := r.sync.Host.PullRequest(ctx, dir, number)
	if err != nil {
		return "", err
	}
	switch strings.ToUpper(strings.TrimSpace(pr.State)) {
	case "OPEN":
		return fleet.PullRequestOpen, nil
	case "CLOSED":
		return fleet.PullRequestClosed, nil
	case "MERGED":
	default:
		return "", fmt.Errorf("pull request #%d: unknown state %q", number, pr.State)
	}
	tasks, err := r.sync.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleet.StatusReviewReady, fleet.StatusNeedsDecision}})
	if err != nil {
		return "", err
	}
	for _, task := range tasks {
		if task.PRNumber != number {
			continue
		}
		project, err := r.sync.Store.GetProject(ctx, task.ProjectID)
		if err != nil {
			return "", err
		}
		if project.RepoPath != dir {
			continue
		}
		if target := issueTargetBranch(task, project); target == "" || pr.BaseBranch != target {
			return "", fmt.Errorf("pull request #%d was merged into %q, but task %s targets %q", number, pr.BaseBranch, task.ID, target)
		}
		if err := r.sync.checkMergedHead(ctx, task, project, pr); err != nil {
			return "", fmt.Errorf("pull request #%d of task %s: %w", number, task.ID, err)
		}
		if !isIssueTask(task) {
			continue
		}
		in := issueSyncInput{Task: task, Project: project}
		if in.Issue, err = r.sync.Host.Fetch(ctx, project.RepoPath, task.Source.IssueNumber); err != nil {
			return "", fmt.Errorf("read issue #%d of task %s: %w", task.Source.IssueNumber, task.ID, err)
		}
		if in.Acceptance = r.sync.landedGate(ctx, in); !in.mayFinishMerged() {
			return "", fmt.Errorf("pull request #%d was merged, but issue #%d is open and the acceptance of task %s is not complete: %s",
				number, task.Source.IssueNumber, task.ID, in.Acceptance.Message)
		}
	}
	return fleet.PullRequestMerged, nil
}
