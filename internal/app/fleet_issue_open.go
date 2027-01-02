package app

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// A merged task whose issue is still open (#317): why it is, who can close
// it, and when the fleet looks again. Tasks waiting on that issue stay held
// until it is closed, so the owner has to be able to see and act on it.

// States of an issue as a sync result records them.
const (
	issueStateOpen   = "open"
	issueStateClosed = "closed"
)

// fleetAuditCloseIssue is the audit log's name for an operator's go-ahead to
// close a task's issue.
const fleetAuditCloseIssue = "close_issue"

// fleetIssueAutoClose reports whether the project lets the fleet close an
// issue once its work is merged.
func fleetIssueAutoClose(p fleet.Project) bool {
	return strings.EqualFold(strings.TrimSpace(p.Bindings[FleetProjectBindingIssueAutoClose]), "true")
}

// setFleetIssueAutoClose writes the setting. Off is the absence of the
// binding, as in a project that never had it.
func setFleetIssueAutoClose(p *fleet.Project, on bool) {
	if !on {
		delete(p.Bindings, FleetProjectBindingIssueAutoClose)
		return
	}
	if p.Bindings == nil {
		p.Bindings = map[string]string{}
	}
	p.Bindings[FleetProjectBindingIssueAutoClose] = "true"
}

// landedStage reports whether nothing of the task's work is left to land.
func landedStage(stage string) bool {
	return stage == issueStageMerged || stage == issueStagePushed || stage == issueStageEvidenceComplete
}

// lastRecord is the task's last sync result and the ID of its event.
func (s *FleetIssueSync) lastRecord(ctx context.Context, taskID string) (rec issueSyncRecord, id int64, ok bool) {
	res, ok, err := s.Store.LastEvent(ctx, taskID, fleetEventIssueSyncResult)
	if err != nil || !ok || json.Unmarshal(res.Payload, &rec) != nil {
		return issueSyncRecord{}, 0, false
	}
	return rec, res.ID, true
}

// fleetIssueOpen is why the issue of a merged task is still open.
type fleetIssueOpen struct {
	Code, Detail string // see closeDecision
	// Landed is false for a change that is only on a local branch.
	Landed bool
}

// IssueOpen returns why the issue of a merged task is open, as its last sync
// found it; ok is false when it is closed, not known, or the task's work is
// not merged.
func (s *FleetIssueSync) IssueOpen(ctx context.Context, task fleet.Task) (open fleetIssueOpen, ok bool) {
	if s == nil || s.Store == nil || !isIssueTask(task) || task.Shape != fleet.ShapeShip || task.Status != fleet.StatusDone {
		return fleetIssueOpen{}, false
	}
	rec, _, ok := s.lastRecord(ctx, task.ID)
	if !ok || rec.Status != string(task.Status) || rec.Issue != issueStateOpen {
		return fleetIssueOpen{}, false
	}
	open = fleetIssueOpen{Code: rec.KeptCode, Detail: rec.KeptDetail, Landed: landedStage(rec.Stage)}
	return open, open.Landed || rec.Stage == issueStageLocalMerged
}

// needsRefresh reports whether the task's issue was closed through another
// task since the last sync.
func (s *FleetIssueSync) needsRefresh(task fleet.Task) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refresh[task.ID]
}

// issueCheckDue limits how often a task is synced again when nothing is
// known to have changed.
func (s *FleetIssueSync) issueCheckDue(task fleet.Task) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, checked := s.issueChecked[task.ID]
	return !checked || time.Since(last) >= s.pushRecheckInterval()
}

// awaitsAutoClose reports whether a merged task was left alone only for want
// of authorization its project has since given. However long ago it was
// merged, it gets one sync under the usual rules. A sync that fails is tried
// again, less often.
func (s *FleetIssueSync) awaitsAutoClose(ctx context.Context, task fleet.Task) bool {
	if task.Status != fleet.StatusDone {
		return false
	}
	project, err := s.Store.GetProject(ctx, task.ProjectID)
	if err != nil || !fleetIssueAutoClose(project) {
		return false
	}
	rec, id, ok := s.lastRecord(ctx, task.ID)
	if !ok {
		return false
	}
	if rec.Inconclusive {
		return s.issueCheckDue(task)
	}
	// Results from before #317 do not say why they were settled.
	unknown := rec.Issue == "" && rec.Settled && rec.Status == string(task.Status)
	if !landedStage(rec.Stage) || !(rec.Unauthorized || unknown) {
		return false
	}
	return !s.errorAfter(ctx, task.ID, id) || s.issueCheckDue(task)
}

// openIssueDue reports whether it is time to see if someone has closed a
// merged task's issue by hand, so that it is not shown as open for good.
func (s *FleetIssueSync) openIssueDue(ctx context.Context, task fleet.Task) bool {
	rec, _, ok := s.lastRecord(ctx, task.ID)
	return ok && landedStage(rec.Stage) && rec.Issue != issueStateClosed && s.issueCheckDue(task)
}
