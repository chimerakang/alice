package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// A local-only task lands on a local branch, and its owner pushes that branch
// whenever they like. This file notices the push: a task counts as pushed once
// the remote's target branch contains the task's commit. Work that reached the
// remote as a different commit (squashed or cherry-picked) is not recognised;
// its issue is closed by hand. See docs/FLEET_ISSUE_SYNC.md.

const (
	defaultFleetPushRecheckInterval = 30 * time.Minute
	defaultFleetPushRecheckWindow   = 14 * 24 * time.Hour
)

// remoteUnreadError is a remote that could not be checked for a task's commit.
type remoteUnreadError struct {
	Ref   string
	Cause error
}

func (e *remoteUnreadError) Error() string {
	return fmt.Sprintf("cannot tell whether the change is on %s: %v", e.Ref, e.Cause)
}

func (e *remoteUnreadError) Unwrap() error { return e.Cause }

func (s *FleetIssueSync) pushRecheckInterval() time.Duration {
	if s.PushRecheckInterval > 0 {
		return s.PushRecheckInterval
	}
	return defaultFleetPushRecheckInterval
}

// withinPushWindow reports whether a local-only task is recent enough to be
// compared with its remote without anyone asking.
func (s *FleetIssueSync) withinPushWindow(task fleet.Task) bool {
	window := s.PushRecheckWindow
	if window == 0 {
		window = defaultFleetPushRecheckWindow
	}
	landed := task.UpdatedAt
	if task.FinishedAt != nil {
		landed = *task.FinishedAt
	}
	return time.Since(landed) <= window
}

func issueRemoteBranch(task fleet.Task, project fleet.Project) string {
	return project.Remote + "/" + issueTargetBranch(task, project)
}

// landedLocally reports whether the task's approval moved a local branch and
// nothing else, as resolveDone decides it.
func (s *FleetIssueSync) landedLocally(ctx context.Context, task fleet.Task) bool {
	return task.Status == fleet.StatusDone && task.Shape != fleet.ShapeScout && task.PRNumber == 0 &&
		task.TrustMode == fleet.TrustLocalOnly && !strings.HasPrefix(task.StatusReason, fleetEvidenceFinishedPrefix) &&
		s.approved(ctx, task.ID)
}

// landedRecord returns the last sync result, when it told the issue where the
// currently approved change had landed.
func (s *FleetIssueSync) landedRecord(ctx context.Context, taskID string) (issueSyncRecord, bool) {
	rec, id, ok := s.lastRecord(ctx, taskID)
	if !ok {
		return issueSyncRecord{}, false
	}
	approved, ok, err := s.Store.LastEvent(ctx, taskID, fleet.EventDeliveryApproved)
	if err != nil || !ok || approved.ID > id {
		return issueSyncRecord{}, false
	}
	return rec, rec.Stage == issueStageLocalMerged || rec.Stage == issueStagePushed
}

// taskCommit is the commit a local-only task landed: the one an earlier sync
// recorded, or else the tip of its branch.
func (s *FleetIssueSync) taskCommit(ctx context.Context, task fleet.Task, project fleet.Project) (sha, subject string, err error) {
	if rec, ok := s.landedRecord(ctx, task.ID); ok && rec.Commit != "" {
		_, subject, _ = s.Host.LocalCommit(ctx, project.RepoPath, rec.Commit)
		return rec.Commit, subject, nil
	}
	return s.Host.LocalCommit(ctx, project.RepoPath, "refs/heads/"+task.Branch)
}

// resolveLocal works out whether a local merge has since been pushed.
func (s *FleetIssueSync) resolveLocal(ctx context.Context, in *issueSyncInput) {
	task, project := in.Task, in.Project
	in.Stage = issueStageLocalMerged
	var err error
	in.LocalSHA, in.LocalSubject, err = s.taskCommit(ctx, task, project)
	if project.Remote == "" {
		return
	}
	in.Rechecked = s.withinPushWindow(task)
	if s.remoteChecked == nil {
		s.remoteChecked = map[string]time.Time{}
	}
	s.remoteChecked[task.ID] = time.Now()
	pushed := false
	if err == nil {
		pushed, err = s.Host.RemoteContains(ctx, project.RepoPath, project.Remote, issueTargetBranch(task, project), in.LocalSHA)
	}
	if err != nil {
		in.RemoteError = &remoteUnreadError{Ref: issueRemoteBranch(task, project), Cause: err}
		return
	}
	if pushed {
		in.Stage = issueStagePushed
	}
}

// needsRecheck reports whether the timer should sync a task again.
func (s *FleetIssueSync) needsRecheck(ctx context.Context, task fleet.Task) bool {
	if s.needsRefresh(task) || s.awaitsAutoClose(ctx, task) {
		return true
	}
	recent := time.Since(task.UpdatedAt) <= fleetIssueSyncLookback
	if task.Status == fleet.StatusNeedsDecision && task.PRNumber > 0 && recent && s.mergedOutsideDue(task) {
		return true
	}
	if s.landedLocally(ctx, task) {
		project, err := s.Store.GetProject(ctx, task.ProjectID)
		if err != nil {
			return false
		}
		if project.Remote != "" {
			s.mu.Lock()
			last, checked := s.remoteChecked[task.ID]
			s.mu.Unlock()
			if checked && time.Since(last) < s.pushRecheckInterval() {
				return false
			}
			within := s.withinPushWindow(task)
			if rec, ok := s.landedRecord(ctx, task.ID); ok && rec.Stage == issueStageLocalMerged {
				// Also true of results from before pushes were noticed,
				// which call every local merge settled.
				return within
			}
			recent = recent || within
		}
	}
	return recent && (!s.settled(ctx, task) || s.openIssueDue(ctx, task))
}
