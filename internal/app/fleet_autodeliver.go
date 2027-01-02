package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/chimerakang/alice-core/fleet"
)

// Automatic delivery (issue #241).
//
// A ship task that is review_ready can be carried the rest of the way without
// the owner: its machine-checkable acceptance items are verified and approved,
// a pull request is opened against the pinned target branch, the pull
// request's required CI is awaited on the pinned head commit, the pull
// request is merged, the merge is confirmed on the remote, and the issue is
// told (and closed when authorized) by FleetIssueSync (#213).
//
// It is off unless the fleet turns it on (fleet.auto_delivery.enabled) AND a
// project opts in with an explicit target branch (bindings auto_delivery and
// auto_delivery_branch). Any condition it cannot establish — authorization,
// human judgement, isolation of the agent (#208), scope of the change (#209),
// the independent review (#304), CI (alice-core#75), the remote's answer —
// stops it, records why, and leaves the task to a person. It never bypasses
// branch protection: no admin merge, no force push, and the merge is pinned
// to the head commit that was reviewed and checked.
//
// The independent review is #304's own FleetReviewGate, asked for the base
// the pull request delivers on (see autoSnapshot.Base and explainReview).
// A task is only delivered when its record shows that it ran contained
// throughout (#208, FleetContainmentPassed); otherwise it stops at
// containment_unverified.
//
// Every step is recorded in fleet_auto_deliveries before the remote is
// written, so a restart or a second call never opens a second pull request,
// merges twice or closes twice.

// Project bindings read by automatic delivery.
const (
	// FleetProjectBindingAutoDelivery opts a project in: "auto" delivers,
	// "manual" runs every check and then hands over to the owner. Anything
	// else (including unset) is off.
	FleetProjectBindingAutoDelivery = "auto_delivery"
	// FleetProjectBindingAutoDeliveryBranch is the target branch the owner
	// chose for automatic delivery. It must be set and equal the task's (or
	// the batch's) target branch.
	FleetProjectBindingAutoDeliveryBranch = "auto_delivery_branch"
	// FleetProjectBindingAutoDeliveryChecks lists, comma separated, the CI
	// checks that must pass. Empty uses the checks the forge marks required.
	FleetProjectBindingAutoDeliveryChecks = "auto_delivery_required_checks"
	// FleetProjectBindingAutoDeliveryBlockedPaths lists, comma separated,
	// path patterns a delivered change must not touch. They extend the
	// fleet's auto_delivery.blocked_paths.
	FleetProjectBindingAutoDeliveryBlockedPaths = "auto_delivery_blocked_paths"

	autoDeliveryModeAuto   = "auto"
	autoDeliveryModeManual = "manual"

	// autoDeliveryActor is who automatic delivery acts as in the records.
	autoDeliveryActor = "fleet:auto-delivery"
)

// Stages of one task's automatic delivery.
const (
	autoStageNew       = "new"
	autoStageBlocked   = "blocked"    // a person must act; see Code
	autoStageWaiting   = "waiting"    // waiting on CI; checked again later
	autoStageManual    = "manual"     // every check passed; manual mode hands over
	autoStageOpeningPR = "opening_pr" // about to open the pull request
	autoStagePROpen    = "pr_open"
	autoStageMerging   = "merging" // merge asked for; not yet confirmed
	autoStageMerged    = "merged"  // confirmed on the remote; issue not yet told
	autoStageClosed    = "closed"  // merged (or closed on evidence) and written back
)

// Reasons automatic delivery stops. Each has fleet_auto_block_<code> and
// fleet_auto_handoff_<code> texts.
const (
	autoBlockDisabled          = "disabled"
	autoBlockProjectOff        = "project_off"
	autoBlockNoBranch          = "branch_not_chosen"
	autoBlockTargetMismatch    = "target_mismatch"
	autoBlockLocalOnly         = "local_only"
	autoBlockNotShip           = "not_ship"
	autoBlockNotReady          = "not_review_ready"
	autoBlockNoCriteria        = "no_criteria"
	autoBlockCriteriaChanged   = "criteria_changed"
	autoBlockVerification      = "verification_not_passed"
	autoBlockItemManual        = "item_needs_person"
	autoBlockItemEvidence      = "item_evidence_missing"
	autoBlockItemExternal      = "item_awaiting_external"
	autoBlockEvidenceUnchecked = "evidence_not_verifiable"
	autoBlockAcceptGate        = "acceptance_gate"
	autoBlockDirty             = "worktree_dirty"
	autoBlockGit               = "git_error"
	autoBlockScope             = "out_of_scope"
	autoBlockContainment       = "containment_unverified"
	autoBlockReview            = "review_not_passed"
	autoBlockHeadChanged       = "head_changed"
	autoBlockPRMismatch        = "pr_mismatch"
	autoBlockPRClosed          = "pr_closed"
	autoBlockCIFailed          = "ci_failed"
	autoBlockCIUnknown         = "ci_unknown"
	autoBlockForge             = "forge_error"
	autoBlockMergeUnconfirmed  = "merge_unconfirmed"
	autoBlockManualMode        = "manual_mode"
	autoBlockWriteBack         = "write_back_failed"
	autoWaitCI                 = "ci_pending"
	autoWaitReview             = "review_pending"
	autoBlockReviewOff         = "review_off"
	autoBlockReviewStale       = "review_stale"
	autoBlockReviewBase        = "review_base_mismatch"
)

// Review results as shown.
const (
	autoReviewPassed      = "passed"
	autoReviewRejected    = "rejected"
	autoReviewError       = "error"
	autoReviewUnavailable = "unavailable"
	autoReviewPending     = "pending"
	autoReviewOff         = "off"
	autoReviewStale       = "stale"
	autoReviewBaseDiffers = "base_mismatch"
	// autoReviewNotApplicable: a task closed on its evidence lands nothing
	// on the target, so there is no change for the review to pass.
	autoReviewNotApplicable = "not_applicable"
)

// Event types recorded on the task.
const (
	fleetEventAutoDelivery       = "auto_delivery.state"
	fleetEventAutoDeliveryPR     = "auto_delivery.pr_opened"
	fleetEventAutoDeliveryMerged = "auto_delivery.merged"
)

// fleetAutoDeliveryConfig is fleet.auto_delivery in config.json.
type fleetAutoDeliveryConfig struct {
	// Enabled is the fleet-wide switch. Off by default; turning it off
	// stops every project at once, whatever the projects say.
	Enabled bool `json:"enabled"`
	// IntervalSeconds is how often waiting tasks are looked at. Zero uses
	// defaultAutoDeliveryInterval.
	IntervalSeconds int `json:"interval_seconds"`
	// ManualMarkers are fragments of an acceptance item's text (matched
	// ignoring case) that mean it needs a person's judgement, such as a
	// grade or an outside confirmation. Nil uses the defaults; an empty
	// list turns the rule off.
	ManualMarkers []string `json:"manual_markers"`
	// BlockedPaths are path patterns (path.Match, tried on the whole path
	// and on its last element) no automatically delivered change may touch.
	// Nil uses the defaults.
	BlockedPaths []string `json:"blocked_paths"`
	// MaxForgeAttempts is how many failed forge calls in a row are retried
	// before the task is handed to a person. Zero uses the default.
	MaxForgeAttempts int `json:"max_forge_attempts"`
}

const (
	defaultAutoDeliveryInterval = 2 * time.Minute
	defaultAutoForgeAttempts    = 3
)

var (
	defaultAutoManualMarkers = []string{
		"人工", "手動", "評分", "外部確認", "審核者", "主觀", "manual", "by hand", "human", "grade", "reviewer", "sign-off", "sign off",
	}
	defaultAutoBlockedPaths = []string{".env", ".env.*", "*.pem", "*.key", "id_rsa", "id_ed25519", "config.json", "CLAUDE.md"}
)

func (c fleetAutoDeliveryConfig) interval() time.Duration {
	if c.IntervalSeconds > 0 {
		return time.Duration(c.IntervalSeconds) * time.Second
	}
	return defaultAutoDeliveryInterval
}

func (c fleetAutoDeliveryConfig) manualMarkers() []string {
	if c.ManualMarkers == nil {
		return defaultAutoManualMarkers
	}
	return c.ManualMarkers
}

func (c fleetAutoDeliveryConfig) blockedPaths() []string {
	if c.BlockedPaths == nil {
		return defaultAutoBlockedPaths
	}
	return c.BlockedPaths
}

func (c fleetAutoDeliveryConfig) forgeAttempts() int {
	if c.MaxForgeAttempts > 0 {
		return c.MaxForgeAttempts
	}
	return defaultAutoForgeAttempts
}

// ── contracts with other work ──────────────────────────────────────────────

// The independent review's answer (#304) is FleetReviewGate, declared and
// implemented by *FleetService in fleet_review.go. It is reached through
// FleetReviewGateAllows, so a service without it refuses.

// fleetContainmentGate says whether the task ran contained (#208): no
// outside writes, no secrets it was not given. Missing means unproven, and
// unproven stops delivery.
type fleetContainmentGate interface {
	FleetContainmentPassed(ctx context.Context, taskID, headSHA string) (bool, error)
}

// fleetScopeGate is #209's answer on whether the change holds only the
// task's work. Optional: when missing, the blocked-path rule alone applies.
type fleetScopeGate interface {
	FleetScopeVerified(ctx context.Context, taskID, baseSHA, headSHA string) (bool, error)
}

// autoPR is what the forge says about a pull request.
type autoPR struct {
	Number      int
	URL         string
	State       string // OPEN, MERGED or CLOSED
	BaseBranch  string
	HeadBranch  string
	HeadSHA     string
	MergeCommit string
}

// CI states of a pull request's head.
const (
	autoCIPassed  = "passed"
	autoCIPending = "pending"
	autoCIFailed  = "failed"
	autoCIUnknown = "unknown" // no reliable answer, including "no checks"
)

type autoCIResult struct {
	State   string
	Pending []string
	Failed  []string
	Passed  []string
}

// autoDeliveryForge is the code host as automatic delivery needs it. It is
// apart from fleet.Forge so the CI check can be swapped for alice-core#75's
// once that is released.
type autoDeliveryForge interface {
	// FindPullRequest looks for a pull request from branch into base, in any
	// state. ok is false when there is none.
	FindPullRequest(ctx context.Context, dir, branch, base string) (pr autoPR, ok bool, err error)
	OpenPullRequest(ctx context.Context, dir string, pr fleet.PullRequest) (url string, number int, err error)
	PullRequest(ctx context.Context, dir string, number int) (autoPR, error)
	// Checks reports the CI of the pull request's head headSHA. required
	// names the checks that must pass; empty means the ones the forge
	// marks required. No checks at all is autoCIUnknown.
	Checks(ctx context.Context, dir string, number int, headSHA string, required []string) (autoCIResult, error)
	// Merge merges with a merge commit, only if the head is still headSHA.
	// It must not bypass branch protection.
	Merge(ctx context.Context, dir string, number int, headSHA string) error
}

// autoDeliveryGit is the local repository as automatic delivery needs it.
type autoDeliveryGit interface {
	Fetch(ctx context.Context, dir, remote, branch string) error
	ResolveRef(ctx context.Context, dir, ref string) (string, error)
	MergeBase(ctx context.Context, dir, a, b string) (string, error)
	Dirty(ctx context.Context, dir string) (bool, error)
	ChangedFiles(ctx context.Context, dir, base, head string) ([]string, error)
	IsAncestor(ctx context.Context, dir, ancestor, rev string) (bool, error)
	HasFile(ctx context.Context, dir, rev, path string) bool
	Push(ctx context.Context, dir, remote, branch string) error
}

// ── record ──────────────────────────────────────────────────────────────────

// autoDeliveryRecord is one task's automatic delivery, as stored.
type autoDeliveryRecord struct {
	TaskID       string    `json:"task_id"`
	ProjectID    string    `json:"project_id"`
	BatchID      string    `json:"batch_id,omitempty"`
	TargetBranch string    `json:"target_branch"`
	BaseSHA      string    `json:"base_sha,omitempty"`
	HeadSHA      string    `json:"head_sha,omitempty"`
	Stage        string    `json:"stage"`
	Code         string    `json:"code,omitempty"`
	Detail       string    `json:"detail,omitempty"`
	Review       string    `json:"review,omitempty"`
	CI           string    `json:"ci,omitempty"`
	CIDetail     string    `json:"ci_detail,omitempty"`
	PRNumber     int       `json:"pr_number,omitempty"`
	PRURL        string    `json:"pr_url,omitempty"`
	MergeSHA     string    `json:"merge_sha,omitempty"`
	EvidenceOnly bool      `json:"evidence_only,omitempty"`
	IssueClosed  bool      `json:"issue_closed,omitempty"`
	KeptOpen     string    `json:"issue_kept_open,omitempty"`
	Attempts     int       `json:"attempts,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Terminal reports whether nothing more will be done for the task.
func (r autoDeliveryRecord) Terminal() bool { return r.Stage == autoStageClosed }

// exhausted reports a delivery that stopped after the forge failed too many
// times in a row. It waits for a person: the forge may have acted on a call
// whose answer was lost.
func (r autoDeliveryRecord) exhausted(max int) bool {
	return r.Stage == autoStageBlocked && r.Code == autoBlockForge && r.Attempts >= max
}

type autoDeliveryStore struct{ db *sql.DB }

func newAutoDeliveryStore(db *sql.DB) (*autoDeliveryStore, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS fleet_auto_deliveries (
		task_id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		batch_id TEXT NOT NULL DEFAULT '',
		target_branch TEXT NOT NULL DEFAULT '',
		base_sha TEXT NOT NULL DEFAULT '',
		head_sha TEXT NOT NULL DEFAULT '',
		stage TEXT NOT NULL,
		code TEXT NOT NULL DEFAULT '',
		detail TEXT NOT NULL DEFAULT '',
		review TEXT NOT NULL DEFAULT '',
		ci TEXT NOT NULL DEFAULT '',
		ci_detail TEXT NOT NULL DEFAULT '',
		pr_number INTEGER NOT NULL DEFAULT 0,
		pr_url TEXT NOT NULL DEFAULT '',
		merge_sha TEXT NOT NULL DEFAULT '',
		evidence_only INTEGER NOT NULL DEFAULT 0,
		issue_closed INTEGER NOT NULL DEFAULT 0,
		kept_open TEXT NOT NULL DEFAULT '',
		attempts INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	)`)
	if err != nil {
		return nil, fmt.Errorf("fleet auto delivery table: %w", err)
	}
	return &autoDeliveryStore{db: db}, nil
}

const autoDeliveryColumns = `task_id, project_id, batch_id, target_branch, base_sha, head_sha, stage, code, detail, review, ci, ci_detail,
	pr_number, pr_url, merge_sha, evidence_only, issue_closed, kept_open, attempts, updated_at`

func (s *autoDeliveryStore) get(ctx context.Context, taskID string) (autoDeliveryRecord, bool, error) {
	var r autoDeliveryRecord
	var evidenceOnly, closed int
	var updated int64
	err := s.db.QueryRowContext(ctx, `SELECT `+autoDeliveryColumns+` FROM fleet_auto_deliveries WHERE task_id = ?`, taskID).Scan(
		&r.TaskID, &r.ProjectID, &r.BatchID, &r.TargetBranch, &r.BaseSHA, &r.HeadSHA, &r.Stage, &r.Code, &r.Detail, &r.Review, &r.CI, &r.CIDetail,
		&r.PRNumber, &r.PRURL, &r.MergeSHA, &evidenceOnly, &closed, &r.KeptOpen, &r.Attempts, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return autoDeliveryRecord{}, false, nil
	}
	if err != nil {
		return autoDeliveryRecord{}, false, err
	}
	r.EvidenceOnly, r.IssueClosed = evidenceOnly != 0, closed != 0
	r.UpdatedAt = time.UnixMilli(updated)
	return r, true, nil
}

func (s *autoDeliveryStore) put(ctx context.Context, r autoDeliveryRecord) error {
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO fleet_auto_deliveries (`+autoDeliveryColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET project_id = excluded.project_id, batch_id = excluded.batch_id,
			target_branch = excluded.target_branch, base_sha = excluded.base_sha, head_sha = excluded.head_sha,
			stage = excluded.stage, code = excluded.code, detail = excluded.detail, review = excluded.review,
			ci = excluded.ci, ci_detail = excluded.ci_detail, pr_number = excluded.pr_number, pr_url = excluded.pr_url,
			merge_sha = excluded.merge_sha, evidence_only = excluded.evidence_only, issue_closed = excluded.issue_closed,
			kept_open = excluded.kept_open, attempts = excluded.attempts, updated_at = excluded.updated_at`,
		r.TaskID, r.ProjectID, r.BatchID, r.TargetBranch, r.BaseSHA, r.HeadSHA, r.Stage, r.Code, r.Detail, r.Review, r.CI, r.CIDetail,
		r.PRNumber, r.PRURL, r.MergeSHA, b2i(r.EvidenceOnly), b2i(r.IssueClosed), r.KeptOpen, r.Attempts, r.UpdatedAt.UnixMilli())
	return err
}

// pending lists the tasks whose delivery is under way but not finished.
func (s *autoDeliveryStore) pending(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id FROM fleet_auto_deliveries WHERE stage IN (?, ?, ?, ?) ORDER BY updated_at`,
		autoStageOpeningPR, autoStagePROpen, autoStageMerging, autoStageMerged)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ── deliverer ───────────────────────────────────────────────────────────────

// autoEntry says how a task came to automatic delivery.
type autoEntry struct {
	// BatchID and BatchTarget are set for a milestone batch, whose target
	// branch was fixed when it was created.
	BatchID     string
	BatchTarget string
}

// fleetAutoDeliverer runs automatic delivery for a FleetService.
type fleetAutoDeliverer struct {
	svc   *FleetService
	store *autoDeliveryStore
	Forge autoDeliveryForge
	Git   autoDeliveryGit
	// Gates is asked for the optional review, containment and scope
	// answers. Defaults to the FleetService.
	Gates any
	Now   func() time.Time

	mu sync.Mutex // one step at a time: two must not open or merge the same PR
}

func newFleetAutoDeliverer(svc *FleetService, db *sql.DB) (*fleetAutoDeliverer, error) {
	st, err := newAutoDeliveryStore(db)
	if err != nil {
		return nil, err
	}
	return &fleetAutoDeliverer{svc: svc, store: st, Forge: ghAutoForge{}, Git: execAutoGit{}}, nil
}

func (a *fleetAutoDeliverer) cfg() fleetAutoDeliveryConfig { return a.svc.Config.AutoDelivery }

func (a *fleetAutoDeliverer) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *fleetAutoDeliverer) gates() any {
	if a.Gates != nil {
		return a.Gates
	}
	return a.svc
}

// Record returns a task's automatic delivery as stored.
func (a *fleetAutoDeliverer) Record(ctx context.Context, taskID string) (autoDeliveryRecord, bool, error) {
	return a.store.get(ctx, taskID)
}

// Run looks at waiting tasks on a timer until ctx ends.
func (a *fleetAutoDeliverer) Run(ctx context.Context) error {
	t := time.NewTicker(a.cfg().interval())
	defer t.Stop()
	for {
		a.Sweep(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Sweep takes one step for every review_ready ship task and every delivery
// left half way.
func (a *fleetAutoDeliverer) Sweep(ctx context.Context) {
	if !a.cfg().Enabled {
		return
	}
	seen := map[string]bool{}
	ids, err := a.store.pending(ctx)
	if err != nil {
		log.Printf("[fleet] auto delivery: list pending: %v", err)
	}
	tasks, err := a.svc.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleet.StatusReviewReady}})
	if err != nil {
		log.Printf("[fleet] auto delivery: list tasks: %v", err)
	}
	for _, t := range tasks {
		if t.Shape == fleet.ShapeShip {
			ids = append(ids, t.ID)
		}
	}
	held, err := a.svc.Store.ListTasks(ctx, fleet.TaskFilter{Statuses: []fleet.Status{fleet.StatusNeedsDecision}})
	if err != nil {
		log.Printf("[fleet] auto delivery: list tasks: %v", err)
	}
	for _, t := range held {
		if autoNothingDelivered(t) {
			ids = append(ids, t.ID)
		}
	}
	optedIn := map[string]bool{}
	for _, id := range ids {
		if seen[id] || ctx.Err() != nil {
			continue
		}
		seen[id] = true
		if _, started, _ := a.store.get(ctx, id); !started && !a.projectOptedIn(ctx, id, optedIn) {
			// Leave no trace on projects that never chose this.
			continue
		}
		entry := a.entryFor(ctx, id)
		if _, err := a.Step(ctx, id, entry); err != nil {
			log.Printf("[fleet] auto delivery %s: %v", id, err)
		}
	}
}

// projectOptedIn reports whether the task's project chose automatic
// delivery, remembering answers per sweep.
func (a *fleetAutoDeliverer) projectOptedIn(ctx context.Context, taskID string, cache map[string]bool) bool {
	task, err := a.svc.Store.GetTask(ctx, taskID)
	if err != nil {
		return false
	}
	if v, ok := cache[task.ProjectID]; ok {
		return v
	}
	project, err := a.svc.Store.GetProject(ctx, task.ProjectID)
	mode := ""
	if err == nil {
		mode = strings.ToLower(strings.TrimSpace(project.Bindings[FleetProjectBindingAutoDelivery]))
	}
	cache[task.ProjectID] = mode == autoDeliveryModeAuto || mode == autoDeliveryModeManual
	return cache[task.ProjectID]
}

// entryFor finds the milestone batch a task belongs to, if any.
func (a *fleetAutoDeliverer) entryFor(ctx context.Context, taskID string) autoEntry {
	if rec, ok, err := a.store.get(ctx, taskID); err == nil && ok && rec.BatchID != "" {
		return autoEntry{BatchID: rec.BatchID, BatchTarget: rec.TargetBranch}
	}
	if a.svc.Milestones == nil {
		return autoEntry{}
	}
	task, err := a.svc.Store.GetTask(ctx, taskID)
	if err != nil || task.Source.Kind != fleet.SourceIssue {
		return autoEntry{}
	}
	batch, err := a.svc.Milestones.ByIssue(ctx, task.ProjectID, task.Source.IssueNumber)
	if err != nil {
		return autoEntry{}
	}
	return autoEntry{BatchID: batch.ID, BatchTarget: batch.TargetBranch}
}

// Reset lets a person send a stopped delivery round again. What was already
// done on the remote (a pull request, a merge) is kept and found again.
func (a *fleetAutoDeliverer) Reset(ctx context.Context, taskID string) (autoDeliveryRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rec, ok, err := a.store.get(ctx, taskID)
	if err != nil || !ok || rec.Terminal() {
		return rec, err
	}
	before := rec
	rec.Attempts = 0
	if rec.Stage == autoStageBlocked || rec.Stage == autoStageManual {
		rec.Stage = autoStageNew
		if rec.PRNumber > 0 {
			rec.Stage = autoStagePROpen
		}
	}
	return rec, a.save(ctx, before, rec)
}

// StepBatch takes one step for every task of a milestone batch, all against
// the target branch the batch fixed.
func (a *fleetAutoDeliverer) StepBatch(ctx context.Context, batchID string) ([]autoDeliveryRecord, error) {
	if a.svc.Milestones == nil {
		return nil, errBatchNotFound
	}
	batch, err := a.svc.Milestones.Get(ctx, batchID)
	if err != nil {
		return nil, err
	}
	items, err := a.svc.Milestones.Items(ctx, batchID)
	if err != nil {
		return nil, err
	}
	var out []autoDeliveryRecord
	for _, it := range items {
		if it.TaskID == "" {
			continue
		}
		rec, err := a.Step(ctx, it.TaskID, autoEntry{BatchID: batch.ID, BatchTarget: batch.TargetBranch})
		if err != nil {
			return out, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// autoStop ends a step with the task handed to a person (or, for
// autoStageWaiting, to a later step).
type autoStop struct {
	stage, code, detail string
}

func (s *autoStop) Error() string { return s.code + ": " + s.detail }

func stopAt(code, detail string) *autoStop {
	return &autoStop{stage: autoStageBlocked, code: code, detail: detail}
}

// Step takes a task as far as it can go now, and returns where it stands.
// It is safe to call any number of times, from a restart or twice in a row.
func (a *fleetAutoDeliverer) Step(ctx context.Context, taskID string, entry autoEntry) (autoDeliveryRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	rec, found, err := a.store.get(ctx, taskID)
	if err != nil {
		return rec, err
	}
	if !found {
		rec = autoDeliveryRecord{TaskID: taskID, Stage: autoStageNew}
	}
	if rec.Terminal() || rec.exhausted(a.cfg().forgeAttempts()) {
		// Finished, or handed to a person until Reset.
		return rec, nil
	}
	before := rec
	task, err := a.svc.Store.GetTask(ctx, taskID)
	if err != nil {
		return rec, err
	}
	rec.ProjectID = task.ProjectID
	if rec.BatchID == "" && entry.BatchID != "" {
		rec.BatchID = entry.BatchID
	}

	stop := a.step(ctx, &rec, task, entry)
	if stop != nil {
		rec.Stage, rec.Code, rec.Detail = stop.stage, stop.code, fleetClip(stop.detail, 500)
	} else {
		rec.Code, rec.Detail = "", ""
	}
	if err := a.save(ctx, before, rec); err != nil {
		return rec, err
	}
	return rec, nil
}

// save stores the record and, when its state changed, tells the task log.
func (a *fleetAutoDeliverer) save(ctx context.Context, before, rec autoDeliveryRecord) error {
	rec.UpdatedAt = a.now()
	if err := a.store.put(ctx, rec); err != nil {
		return err
	}
	if before.Stage != rec.Stage || before.Code != rec.Code || before.Review != rec.Review || before.CI != rec.CI {
		_, _ = a.svc.Store.AppendEvent(ctx, rec.TaskID, fleetEventAutoDelivery, map[string]any{
			"stage": rec.Stage, "code": rec.Code, "detail": rec.Detail, "review": rec.Review, "ci": rec.CI,
			"base": rec.BaseSHA, "head": rec.HeadSHA, "target": rec.TargetBranch, "pr": rec.PRNumber,
		})
	}
	return nil
}

// checkpoint stores the record now, before a remote write, so a restart
// knows the write may have happened.
func (a *fleetAutoDeliverer) checkpoint(ctx context.Context, rec autoDeliveryRecord) error {
	rec.UpdatedAt = a.now()
	return a.store.put(ctx, rec)
}

// policy is who allowed what, read fresh every time it is needed.
type autoPolicy struct {
	Mode    string
	Target  string
	Project fleet.Project
}

func (a *fleetAutoDeliverer) policy(ctx context.Context, task fleet.Task, rec autoDeliveryRecord, entry autoEntry) (autoPolicy, *autoStop) {
	if !a.cfg().Enabled {
		return autoPolicy{}, stopAt(autoBlockDisabled, "fleet.auto_delivery.enabled is off")
	}
	project, err := a.svc.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return autoPolicy{}, stopAt(autoBlockGit, "read project: "+err.Error())
	}
	mode := strings.ToLower(strings.TrimSpace(project.Bindings[FleetProjectBindingAutoDelivery]))
	if mode != autoDeliveryModeAuto && mode != autoDeliveryModeManual {
		return autoPolicy{}, stopAt(autoBlockProjectOff, "project binding "+FleetProjectBindingAutoDelivery+" is not auto or manual")
	}
	chosen := strings.TrimSpace(project.Bindings[FleetProjectBindingAutoDeliveryBranch])
	if chosen == "" {
		return autoPolicy{}, stopAt(autoBlockNoBranch, "project binding "+FleetProjectBindingAutoDeliveryBranch+" is not set")
	}
	if task.Shape != fleet.ShapeShip {
		return autoPolicy{}, stopAt(autoBlockNotShip, string(task.Shape))
	}
	if !task.TrustMode.NeedsRemote() {
		// local-only keeps its own flow: the owner fast-forwards by hand.
		return autoPolicy{}, stopAt(autoBlockLocalOnly, string(task.TrustMode))
	}
	target := issueTargetBranch(task, project)
	for _, want := range []string{chosen, entry.BatchTarget, rec.TargetBranch} {
		if want != "" && want != target {
			return autoPolicy{}, stopAt(autoBlockTargetMismatch, fmt.Sprintf("task targets %s, expected %s", target, want))
		}
	}
	if task.TargetBranch != "" && task.TargetBranch != chosen {
		return autoPolicy{}, stopAt(autoBlockTargetMismatch, fmt.Sprintf("task targets %s, project chose %s", task.TargetBranch, chosen))
	}
	return autoPolicy{Mode: mode, Target: target, Project: project}, nil
}

// snapshot pins the commits being delivered.
type autoSnapshot struct {
	// Base is the merge-base of Head with the remote target branch, just
	// fetched: what the pull request delivers on top of.
	Base, Head string
	Files      []string
	// Target and Remote name the branch Base was read from.
	Target, Remote string
}

func (a *fleetAutoDeliverer) snapshot(ctx context.Context, task fleet.Task, pol autoPolicy) (autoSnapshot, *autoStop) {
	dir, remote := task.WorktreePath, pol.Project.Remote
	if dir == "" || remote == "" {
		return autoSnapshot{}, stopAt(autoBlockGit, "the task has no checkout or the project no remote")
	}
	dirty, err := a.Git.Dirty(ctx, dir)
	if err != nil {
		return autoSnapshot{}, stopAt(autoBlockGit, err.Error())
	}
	if dirty {
		// What is not committed was never reviewed.
		return autoSnapshot{}, stopAt(autoBlockDirty, dir)
	}
	if err := a.Git.Fetch(ctx, dir, remote, pol.Target); err != nil {
		return autoSnapshot{}, stopAt(autoBlockGit, err.Error())
	}
	head, err := a.Git.ResolveRef(ctx, dir, "HEAD")
	if err != nil {
		return autoSnapshot{}, stopAt(autoBlockGit, err.Error())
	}
	targetRef, err := a.Git.ResolveRef(ctx, dir, "refs/remotes/"+remote+"/"+pol.Target)
	if err != nil {
		return autoSnapshot{}, stopAt(autoBlockGit, err.Error())
	}
	base, err := a.Git.MergeBase(ctx, dir, targetRef, head)
	if err != nil {
		return autoSnapshot{}, stopAt(autoBlockGit, err.Error())
	}
	files, err := a.Git.ChangedFiles(ctx, dir, base, head)
	if err != nil {
		return autoSnapshot{}, stopAt(autoBlockGit, err.Error())
	}
	return autoSnapshot{Base: base, Head: head, Files: files, Target: pol.Target, Remote: remote}, nil
}

func (a *fleetAutoDeliverer) step(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task, entry autoEntry) *autoStop {
	// A merge already confirmed only needs the issue told.
	if rec.Stage == autoStageMerged {
		return a.writeBack(ctx, rec, task)
	}
	if task.Status != fleet.StatusReviewReady && !autoNothingDelivered(task) {
		if rec.Stage == autoStageMerging || rec.Stage == autoStagePROpen {
			// It may have been merged, by us or on the forge; find out.
			return a.confirmMerge(ctx, rec, task)
		}
		return stopAt(autoBlockNotReady, "task is "+string(task.Status))
	}

	if rec.PRNumber > 0 && (rec.Stage == autoStageMerging || rec.Stage == autoStageBlocked) {
		// A merge asked for earlier may have gone through with its answer
		// lost; once merged, the target contains the head and the pinned
		// base no longer applies, so look before pinning again.
		if pr, err := a.Forge.PullRequest(ctx, task.WorktreePath, rec.PRNumber); err == nil && strings.EqualFold(pr.State, "MERGED") {
			return a.confirmMerge(ctx, rec, task)
		}
	}
	pol, stop := a.policy(ctx, task, *rec, entry)
	if stop != nil {
		return stop
	}
	rec.TargetBranch = pol.Target
	snap, stop := a.snapshot(ctx, task, pol)
	if stop != nil {
		return stop
	}
	if rec.HeadSHA != "" && (rec.HeadSHA != snap.Head || rec.BaseSHA != snap.Base) {
		if rec.PRNumber > 0 || rec.Stage == autoStageOpeningPR || rec.Stage == autoStageMerging {
			return stopAt(autoBlockHeadChanged, fmt.Sprintf("pinned %s..%s, now %s..%s", shortSHA(rec.BaseSHA), shortSHA(rec.HeadSHA), shortSHA(snap.Base), shortSHA(snap.Head)))
		}
		// Nothing was written for the old snapshot; start over on the new one.
		rec.Review, rec.CI, rec.CIDetail = "", "", ""
	}
	rec.BaseSHA, rec.HeadSHA = snap.Base, snap.Head
	rec.EvidenceOnly = len(snap.Files) == 0 && task.PRNumber == 0
	if task.Status != fleet.StatusReviewReady && !rec.EvidenceOnly {
		return stopAt(autoBlockNotReady, "task is "+string(task.Status)+" and has changes")
	}

	if stop := a.verifyAcceptance(ctx, task, snap, rec.EvidenceOnly); stop != nil {
		return stop
	}
	if stop := a.checkScope(ctx, task, pol, snap); stop != nil {
		return stop
	}
	if stop := a.checkContainment(ctx, task, snap); stop != nil {
		return stop
	}
	if rec.EvidenceOnly {
		// Nothing is pushed, opened or merged; the review guards those.
		rec.Review = autoReviewNotApplicable
	} else if stop := a.checkReview(ctx, rec, task, snap); stop != nil {
		return stop
	}
	if pol.Mode == autoDeliveryModeManual {
		return &autoStop{stage: autoStageManual, code: autoBlockManualMode, detail: "every automatic check passed; the owner delivers"}
	}

	if rec.EvidenceOnly {
		return a.closeOnEvidence(ctx, rec, task)
	}
	if task.PRNumber == 0 && rec.PRNumber == 0 {
		if stop := a.openPR(ctx, rec, task, pol, entry, snap); stop != nil {
			return stop
		}
	} else if rec.PRNumber == 0 {
		rec.PRNumber, rec.PRURL = task.PRNumber, task.PRURL
	}
	return a.mergeWhenGreen(ctx, rec, task, pol, entry, snap)
}

// preflight checks, right before a remote write, that authorization, the
// pinned commits and the review still hold.
func (a *fleetAutoDeliverer) preflight(ctx context.Context, rec *autoDeliveryRecord, entry autoEntry, snap autoSnapshot) *autoStop {
	task, err := a.svc.Store.GetTask(ctx, rec.TaskID)
	if err != nil {
		return stopAt(autoBlockGit, err.Error())
	}
	if task.Status != fleet.StatusReviewReady {
		return stopAt(autoBlockNotReady, "task is "+string(task.Status))
	}
	pol, stop := a.policy(ctx, task, *rec, entry)
	if stop != nil {
		return stop
	}
	if pol.Mode != autoDeliveryModeAuto {
		return &autoStop{stage: autoStageManual, code: autoBlockManualMode, detail: "project switched to manual"}
	}
	now, stop := a.snapshot(ctx, task, pol)
	if stop != nil {
		return stop
	}
	if now.Head != snap.Head || now.Base != snap.Base {
		return stopAt(autoBlockHeadChanged, fmt.Sprintf("pinned %s..%s, now %s..%s", shortSHA(snap.Base), shortSHA(snap.Head), shortSHA(now.Base), shortSHA(now.Head)))
	}
	if stop := a.checkReview(ctx, rec, task, snap); stop != nil {
		return stop
	}
	gate, _, err := a.svc.CheckClose(ctx, rec.TaskID)
	if err != nil {
		return stopAt(autoBlockAcceptGate, err.Error())
	}
	if !gate.OK && gate.Code != acceptGateDeliveryPending {
		return stopAt(autoBlockAcceptGate, gate.Message)
	}
	return nil
}

// ── gates ───────────────────────────────────────────────────────────────────

// verifyAcceptance approves the items whose evidence the machine can check
// against the pinned snapshot (#224), and stops at the first that needs a
// person. It approves nothing unless every item passes.
func (a *fleetAutoDeliverer) verifyAcceptance(ctx context.Context, task fleet.Task, snap autoSnapshot, evidenceOnly bool) *autoStop {
	st, err := a.svc.Acceptance(ctx, task.ID)
	if err != nil {
		return stopAt(autoBlockAcceptGate, err.Error())
	}
	if !st.Structured {
		return stopAt(autoBlockNoCriteria, "the task has no acceptance items on record")
	}
	if st.Proposal != nil {
		return stopAt(autoBlockCriteriaChanged, fmt.Sprintf("criteria version %d awaits review", st.Proposal.Version))
	}
	d, err := a.svc.Delivery(ctx, task.ID)
	if err != nil {
		return stopAt(autoBlockVerification, err.Error())
	}
	if d.VerificationSkipped || d.Verification != deliveryVerifyPassed {
		return stopAt(autoBlockVerification, "automatic verification is "+d.Verification)
	}
	passedCmds := map[string]bool{}
	for _, c := range d.Checks {
		if c.Passed {
			passedCmds[strings.TrimSpace(firstNonEmpty(c.Command, c.Name))] = true
		}
	}
	changed := map[string]bool{}
	for _, f := range snap.Files {
		changed[f] = true
	}
	// Which external writes are carried out is the owner's choice, made with
	// the approval (#208).
	if states, err := a.svc.Store.ExternalActions(ctx, task.ID); err != nil {
		return stopAt(autoBlockAcceptGate, err.Error())
	} else if n := pendingExternal(states); n > 0 {
		return stopAt(autoBlockItemManual, fmt.Sprintf("%d declared external action(s) wait for the owner", n))
	}
	var toApprove []string
	for _, it := range st.active() {
		if it.External {
			return stopAt(autoBlockItemManual, it.ID+" is carried out after approval: "+fleetClip(it.Text, 120))
		}
		switch it.Decision {
		case acceptDecisionExternal:
			return stopAt(autoBlockItemExternal, it.ID)
		case acceptDecisionNeeds:
			return stopAt(autoBlockItemEvidence, it.ID+": "+it.Note)
		}
		if it.Decision == acceptDecisionApproved && it.DecidedBy != autoDeliveryActor {
			// A person read the evidence and approved it; the log reopens
			// the item if the criterion or the evidence changes later.
			continue
		}
		if a.needsPerson(it.Text) {
			return stopAt(autoBlockItemManual, it.ID+": "+fleetClip(it.Text, 120))
		}
		switch it.Report {
		case acceptReportEvidence:
		case acceptReportExternal:
			return stopAt(autoBlockItemExternal, it.ID)
		default:
			return stopAt(autoBlockItemEvidence, it.ID+": "+it.Report)
		}
		if reason := a.checkEvidence(ctx, task, snap, changed, passedCmds, it.Evidence); reason != "" {
			return stopAt(autoBlockEvidenceUnchecked, it.ID+": "+reason)
		}
		if it.Decision != acceptDecisionApproved {
			toApprove = append(toApprove, it.ID)
		}
	}
	for _, id := range toApprove {
		if err := a.svc.Accept.append(ctx, task.ID, acceptKindDecision, 0, autoDeliveryActor, acceptDecision{
			ItemID: id, Decision: acceptDecisionApproved, Note: "machine-verified at " + shortSHA(snap.Head),
		}); err != nil {
			return stopAt(autoBlockAcceptGate, err.Error())
		}
	}
	gate, _, err := a.svc.CheckClose(ctx, task.ID)
	if err != nil {
		return stopAt(autoBlockAcceptGate, err.Error())
	}
	if !gate.OK && !(gate.Code == acceptGateDeliveryPending && !evidenceOnly) {
		return stopAt(autoBlockAcceptGate, gate.Message)
	}
	return nil
}

func (a *fleetAutoDeliverer) needsPerson(text string) bool {
	low := strings.ToLower(text)
	for _, m := range a.cfg().manualMarkers() {
		if m = strings.ToLower(strings.TrimSpace(m)); m != "" && strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// checkEvidence says why the evidence cannot be confirmed from the pinned
// snapshot, or "" when every piece of it is. A PR or a report needs someone
// to read it, so it is never confirmed here.
func (a *fleetAutoDeliverer) checkEvidence(ctx context.Context, task fleet.Task, snap autoSnapshot, changed, passedCmds map[string]bool, evidence []acceptEvidence) string {
	if len(evidence) == 0 {
		return "no evidence"
	}
	dir := task.WorktreePath
	for _, ev := range evidence {
		switch ev.Type {
		case acceptEvidenceTest:
			if !passedCmds[strings.TrimSpace(ev.Ref)] {
				return "test " + fleetClip(ev.Ref, 80) + " is not a check that passed in the latest run"
			}
		case acceptEvidenceCommit:
			sha, err := a.Git.ResolveRef(ctx, dir, ev.Ref+"^{commit}")
			if err != nil {
				return "commit " + ev.Ref + " not found"
			}
			inHead, _ := a.Git.IsAncestor(ctx, dir, sha, snap.Head)
			inBase, _ := a.Git.IsAncestor(ctx, dir, sha, snap.Base)
			if !inHead {
				return "commit " + ev.Ref + " is not in the delivered branch"
			}
			if inBase {
				// Already on the target: it is existing work, fine for
				// evidence, but its paths must still exist.
				for _, p := range ev.Paths {
					if !a.Git.HasFile(ctx, dir, snap.Head, p) {
						return "path " + p + " not in " + shortSHA(snap.Head)
					}
				}
				continue
			}
			for _, p := range ev.Paths {
				if !changed[p] {
					return "path " + p + " is not in the delivered change"
				}
			}
		case acceptEvidenceFile:
			paths := ev.Paths
			if len(paths) == 0 && ev.Ref != "" {
				paths = []string{ev.Ref}
			}
			if len(paths) == 0 {
				return "file evidence names no path"
			}
			for _, p := range paths {
				if !a.Git.HasFile(ctx, dir, snap.Head, p) {
					return "file " + p + " not in " + shortSHA(snap.Head)
				}
			}
		default:
			return ev.Type + " evidence needs a person to read it"
		}
	}
	return ""
}

func (a *fleetAutoDeliverer) checkScope(ctx context.Context, task fleet.Task, pol autoPolicy, snap autoSnapshot) *autoStop {
	patterns := append([]string{}, a.cfg().blockedPaths()...)
	patterns = append(patterns, splitBindingList(pol.Project.Bindings[FleetProjectBindingAutoDeliveryBlockedPaths])...)
	for _, f := range snap.Files {
		for _, p := range patterns {
			if m, _ := path.Match(p, f); m {
				return stopAt(autoBlockScope, f+" matches "+p)
			}
			if m, _ := path.Match(p, path.Base(f)); m {
				return stopAt(autoBlockScope, f+" matches "+p)
			}
		}
	}
	if g, ok := a.gates().(fleetScopeGate); ok {
		passed, err := g.FleetScopeVerified(ctx, task.ID, snap.Base, snap.Head)
		if err != nil {
			return stopAt(autoBlockScope, err.Error())
		}
		if !passed {
			return stopAt(autoBlockScope, "the change holds work outside the task")
		}
	}
	return nil
}

func (a *fleetAutoDeliverer) checkContainment(ctx context.Context, task fleet.Task, snap autoSnapshot) *autoStop {
	g, ok := a.gates().(fleetContainmentGate)
	if !ok {
		return stopAt(autoBlockContainment, "no containment check is available (#208)")
	}
	passed, err := g.FleetContainmentPassed(ctx, task.ID, snap.Head)
	if err != nil {
		return stopAt(autoBlockContainment, err.Error())
	}
	if !passed {
		return stopAt(autoBlockContainment, "the task's run was not shown to be contained")
	}
	return nil
}

func (a *fleetAutoDeliverer) checkReview(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task, snap autoSnapshot) *autoStop {
	passed, err := FleetReviewGateAllows(ctx, a.gates(), task.ID, snap.Base, snap.Head)
	switch {
	case errors.Is(err, errFleetReviewGateMissing):
		rec.Review = autoReviewUnavailable
		return stopAt(autoBlockReview, "the independent review (#304) is not wired in")
	case err != nil:
		rec.Review = autoReviewError
		return stopAt(autoBlockReview, err.Error())
	case passed:
		rec.Review = autoReviewPassed
		return nil
	}
	return a.explainReview(ctx, rec, task, snap)
}

// fleetReviewRounds is satisfied by *FleetService, and by anything that
// embeds it, so the rounds behind its FleetReviewPassed can be read back.
type fleetReviewRounds interface{ reviewRoundsOf() *FleetService }

func (f *FleetService) reviewRoundsOf() *FleetService { return f }

// explainReview says why the review did not pass this base and head, from
// the stored rounds when the gate is the fleet's own review. The answer
// itself stays FleetReviewPassed's: this only words it.
func (a *fleetAutoDeliverer) explainReview(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task, snap autoSnapshot) *autoStop {
	rec.Review = autoReviewRejected
	generic := stopAt(autoBlockReview, "no passing review for "+shortSHA(snap.Base)+".."+shortSHA(snap.Head))
	src, ok := a.gates().(fleetReviewRounds)
	if !ok {
		return generic
	}
	f := src.reviewRoundsOf()
	if f == nil {
		return generic
	}
	view, err := f.ReviewView(ctx, task.ID)
	if err != nil {
		return generic
	}
	if !view.Enabled {
		rec.Review = autoReviewOff
		return stopAt(autoBlockReviewOff, "project binding "+FleetProjectBindingAIReview+" is not "+fleetAIReviewOn)
	}
	if view.Waiver.stands() {
		return stopAt(autoBlockReview, "the owner waved this change through without a passing review; only the owner can land it")
	}
	if len(view.Rounds) == 0 || view.Rounds[len(view.Rounds)-1].Status == fleetReviewRunning {
		rec.Review = autoReviewPending
		return &autoStop{stage: autoStageWaiting, code: autoWaitReview, detail: "the review of " + shortSHA(snap.Head) + " has not finished"}
	}
	last := view.Rounds[len(view.Rounds)-1]
	if last.Status == fleetReviewAwaitingCI && last.Outcome == "" && last.CI != nil {
		rec.Review = autoReviewPending
		return &autoStop{stage: autoStageWaiting, code: autoWaitReview, detail: "the review waits for CI: " + last.CI.describe()}
	}
	switch {
	case last.Status != fleetReviewPassed:
		return stopAt(autoBlockReview, fmt.Sprintf("round %d is %s: %s", last.Round, last.Status, fleetClip(firstNonEmpty(last.Error, last.Summary), 200)))
	case last.HeadSHA != snap.Head:
		rec.Review = autoReviewStale
		return stopAt(autoBlockReviewStale, fmt.Sprintf("round %d reviewed head %s; the delivery pins %s", last.Round, shortSHA(last.HeadSHA), shortSHA(snap.Head)))
	case last.BaseSHA != snap.Base:
		// The review diffs against the task's base as alice-core chooses
		// it, which is the local target branch when that is ahead of the
		// remote one. The pull request delivers against the remote one, so
		// it would carry commits the review never saw.
		rec.Review = autoReviewBaseDiffers
		return stopAt(autoBlockReviewBase, fmt.Sprintf("round %d reviewed %s..%s, but the pull request delivers %s..%s against %s/%s; the local %s is probably ahead of the remote",
			last.Round, shortSHA(last.BaseSHA), shortSHA(last.HeadSHA), shortSHA(snap.Base), shortSHA(snap.Head), snap.Remote, snap.Target, snap.Target))
	}
	rec.Review = autoReviewStale
	return stopAt(autoBlockReviewStale, fmt.Sprintf("round %d passed this version but no longer holds: it expired, or the checkout, checks or acceptance evidence changed since", last.Round))
}

// ── remote ──────────────────────────────────────────────────────────────────

func (a *fleetAutoDeliverer) forgeFailed(rec *autoDeliveryRecord, stage string, err error) *autoStop {
	rec.Attempts++
	if rec.Attempts >= a.cfg().forgeAttempts() {
		return stopAt(autoBlockForge, err.Error())
	}
	return &autoStop{stage: stage, code: autoBlockForge, detail: err.Error()}
}

func (a *fleetAutoDeliverer) openPR(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task, pol autoPolicy, entry autoEntry, snap autoSnapshot) *autoStop {
	dir := task.WorktreePath
	// A restart, or an earlier call whose answer was lost, may have opened
	// it already: never open a second one.
	pr, ok, err := a.Forge.FindPullRequest(ctx, dir, task.Branch, pol.Target)
	if err != nil {
		return a.forgeFailed(rec, autoStageOpeningPR, err)
	}
	if ok {
		return a.adoptPR(ctx, rec, task, pr)
	}
	if stop := a.preflight(ctx, rec, entry, snap); stop != nil {
		return stop
	}
	rec.Stage = autoStageOpeningPR
	if err := a.checkpoint(ctx, *rec); err != nil {
		return stopAt(autoBlockGit, err.Error())
	}
	if err := a.Git.Push(ctx, dir, pol.Project.Remote, task.Branch); err != nil {
		return a.forgeFailed(rec, autoStageOpeningPR, err)
	}
	url, number, err := a.Forge.OpenPullRequest(ctx, dir, fleet.PullRequest{
		Branch: task.Branch, Base: pol.Target, Title: autoPRTitle(task),
		Body: autoPRBody(task, *rec),
	})
	if err != nil {
		return a.forgeFailed(rec, autoStageOpeningPR, err)
	}
	return a.adoptPR(ctx, rec, task, autoPR{Number: number, URL: url})
}

func (a *fleetAutoDeliverer) adoptPR(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task, pr autoPR) *autoStop {
	if err := a.svc.Store.SetPullRequest(ctx, task.ID, pr.URL, pr.Number); err != nil {
		return stopAt(autoBlockGit, err.Error())
	}
	rec.PRNumber, rec.PRURL, rec.Stage, rec.Attempts = pr.Number, pr.URL, autoStagePROpen, 0
	_, _ = a.svc.Store.AppendEvent(ctx, task.ID, fleetEventAutoDeliveryPR, map[string]any{"url": pr.URL, "number": pr.Number, "head": rec.HeadSHA})
	return a.checkpointOr(ctx, *rec)
}

func (a *fleetAutoDeliverer) checkpointOr(ctx context.Context, rec autoDeliveryRecord) *autoStop {
	if err := a.checkpoint(ctx, rec); err != nil {
		return stopAt(autoBlockGit, err.Error())
	}
	return nil
}

func autoPRTitle(task fleet.Task) string {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(task.Goal), "\n", 2)[0])
	if task.Source.Kind == fleet.SourceIssue && task.Source.IssueNumber > 0 && !strings.Contains(line, fmt.Sprintf("#%d", task.Source.IssueNumber)) {
		line = fmt.Sprintf("#%d %s", task.Source.IssueNumber, line)
	}
	return fleetClip(firstNonEmpty(line, "Fleet task "+task.ID), 100)
}

// autoNothingDelivered is a ship task the Deliverer stopped because it
// changed nothing: it can still be closed on its evidence.
func autoNothingDelivered(task fleet.Task) bool {
	return task.Shape == fleet.ShapeShip && task.Status == fleet.StatusNeedsDecision && task.PRNumber == 0 &&
		strings.HasPrefix(task.StatusReason, fleetNothingDeliveredReason)
}

func autoPRBody(task fleet.Task, rec autoDeliveryRecord) string {
	var sb strings.Builder
	sb.WriteString("Automatic delivery of fleet task " + task.ID + ".\n\n")
	if task.Source.Kind == fleet.SourceIssue && task.Source.IssueNumber > 0 {
		fmt.Fprintf(&sb, "Issue: #%d\n", task.Source.IssueNumber)
	}
	fmt.Fprintf(&sb, "Base: %s\nHead: %s\n", rec.BaseSHA, rec.HeadSHA)
	return sb.String()
}

// mergeWhenGreen merges the pull request once its pinned head passed CI, and
// confirms the merge on the remote.
func (a *fleetAutoDeliverer) mergeWhenGreen(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task, pol autoPolicy, entry autoEntry, snap autoSnapshot) *autoStop {
	dir := task.WorktreePath
	pr, err := a.Forge.PullRequest(ctx, dir, rec.PRNumber)
	if err != nil {
		return a.forgeFailed(rec, autoStagePROpen, err)
	}
	if strings.EqualFold(pr.State, "MERGED") {
		return a.confirmMerge(ctx, rec, task)
	}
	switch {
	case strings.EqualFold(pr.State, "CLOSED"):
		return stopAt(autoBlockPRClosed, pr.URL)
	case pr.BaseBranch != pol.Target:
		return stopAt(autoBlockPRMismatch, fmt.Sprintf("pull request targets %s, not %s", pr.BaseBranch, pol.Target))
	case pr.HeadSHA != snap.Head:
		return stopAt(autoBlockPRMismatch, fmt.Sprintf("pull request head is %s, not the pinned %s", shortSHA(pr.HeadSHA), shortSHA(snap.Head)))
	}
	ci, err := a.Forge.Checks(ctx, dir, rec.PRNumber, snap.Head, splitBindingList(pol.Project.Bindings[FleetProjectBindingAutoDeliveryChecks]))
	if err != nil {
		rec.CI = autoCIUnknown
		return stopAt(autoBlockCIUnknown, err.Error())
	}
	rec.CI = ci.State
	switch ci.State {
	case autoCIPassed:
		rec.CIDetail = strings.Join(ci.Passed, ", ")
	case autoCIPending:
		rec.CIDetail = strings.Join(ci.Pending, ", ")
		return &autoStop{stage: autoStageWaiting, code: autoWaitCI, detail: rec.CIDetail}
	case autoCIFailed:
		rec.CIDetail = strings.Join(ci.Failed, ", ")
		return stopAt(autoBlockCIFailed, rec.CIDetail)
	default:
		rec.CI, rec.CIDetail = autoCIUnknown, ""
		return stopAt(autoBlockCIUnknown, "no required check reported a result")
	}

	if stop := a.preflight(ctx, rec, entry, snap); stop != nil {
		return stop
	}
	rec.Stage = autoStageMerging
	if err := a.checkpoint(ctx, *rec); err != nil {
		return stopAt(autoBlockGit, err.Error())
	}
	if err := a.Forge.Merge(ctx, dir, rec.PRNumber, snap.Head); err != nil {
		return a.forgeFailed(rec, autoStageMerging, err)
	}
	return a.confirmMerge(ctx, rec, task)
}

// confirmMerge marks the task done only once the remote says the pull
// request was merged into the pinned target.
func (a *fleetAutoDeliverer) confirmMerge(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task) *autoStop {
	if rec.PRNumber == 0 {
		return stopAt(autoBlockMergeUnconfirmed, "no pull request on record")
	}
	pr, err := a.Forge.PullRequest(ctx, task.WorktreePath, rec.PRNumber)
	if err != nil {
		return &autoStop{stage: rec.Stage, code: autoBlockMergeUnconfirmed, detail: err.Error()}
	}
	switch {
	case !strings.EqualFold(pr.State, "MERGED"):
		if strings.EqualFold(pr.State, "CLOSED") {
			return stopAt(autoBlockPRClosed, pr.URL)
		}
		return &autoStop{stage: rec.Stage, code: autoBlockMergeUnconfirmed, detail: "pull request is " + pr.State}
	case pr.BaseBranch != rec.TargetBranch:
		return stopAt(autoBlockMergeUnconfirmed, fmt.Sprintf("merged into %s, not %s", pr.BaseBranch, rec.TargetBranch))
	case pr.MergeCommit == "":
		return &autoStop{stage: rec.Stage, code: autoBlockMergeUnconfirmed, detail: "no merge commit reported yet"}
	case rec.HeadSHA != "" && pr.HeadSHA != "" && pr.HeadSHA != rec.HeadSHA:
		return stopAt(autoBlockMergeUnconfirmed, "merged head "+shortSHA(pr.HeadSHA)+" is not the pinned "+shortSHA(rec.HeadSHA))
	}
	rec.MergeSHA, rec.Stage, rec.Attempts = pr.MergeCommit, autoStageMerged, 0
	fresh, err := a.svc.Store.GetTask(ctx, task.ID)
	if err != nil {
		return &autoStop{stage: autoStageMerged, code: autoBlockWriteBack, detail: err.Error()}
	}
	if fresh.Status == fleet.StatusReviewReady {
		_, _ = a.svc.Store.AppendEvent(ctx, task.ID, fleet.EventDeliveryApproved, map[string]any{"approver": autoDeliveryActor, "landed": "merged " + pr.URL})
		if _, err := a.svc.Store.Transition(ctx, task.ID, fleet.StatusDone, "auto-delivered: merged "+pr.URL+" into "+pr.BaseBranch); err != nil {
			return &autoStop{stage: autoStageMerged, code: autoBlockWriteBack, detail: err.Error()}
		}
	}
	_, _ = a.svc.Store.AppendEvent(ctx, task.ID, fleetEventAutoDeliveryMerged, map[string]any{
		"pr": rec.PRNumber, "merge_commit": pr.MergeCommit, "target": pr.BaseBranch, "head": rec.HeadSHA,
	})
	if err := a.checkpoint(ctx, *rec); err != nil {
		return stopAt(autoBlockGit, err.Error())
	}
	fresh, _ = a.svc.Store.GetTask(ctx, task.ID)
	return a.writeBack(ctx, rec, fresh)
}

// closeOnEvidence finishes a task that changed nothing, without a commit or
// a pull request.
func (a *fleetAutoDeliverer) closeOnEvidence(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task) *autoStop {
	if task.PRNumber > 0 {
		return stopAt(autoBlockPRMismatch, "a task with no changes has a pull request")
	}
	if task.Status == fleet.StatusNeedsDecision {
		// Not "waved through": verification ran and passed; only the
		// delivery found nothing to commit.
		if _, err := a.svc.Store.Transition(ctx, task.ID, fleet.StatusReviewReady, "auto-delivery: no file changes, evidence only"); err != nil {
			return stopAt(autoBlockAcceptGate, err.Error())
		}
	}
	_, _ = a.svc.Store.AppendEvent(ctx, task.ID, fleet.EventDeliveryApproved, map[string]any{"approver": autoDeliveryActor, "landed": "evidence only"})
	updated, err := a.svc.Store.Transition(ctx, task.ID, fleet.StatusDone, fleetEvidenceFinishedPrefix+autoDeliveryActor+": no file changes")
	if err != nil {
		return stopAt(autoBlockAcceptGate, err.Error())
	}
	rec.Stage = autoStageMerged
	if err := a.checkpoint(ctx, *rec); err != nil {
		return stopAt(autoBlockGit, err.Error())
	}
	return a.writeBack(ctx, rec, updated)
}

// writeBack tells the issue (#213). Closing follows the project's
// issue_auto_close and the sync's own rules.
func (a *fleetAutoDeliverer) writeBack(ctx context.Context, rec *autoDeliveryRecord, task fleet.Task) *autoStop {
	if a.svc.IssueSync == nil || !isIssueTask(task) {
		rec.Stage = autoStageClosed
		return nil
	}
	res, err := a.svc.IssueSync.Sync(ctx, task.ID, IssueSyncOptions{})
	if err != nil {
		return &autoStop{stage: autoStageMerged, code: autoBlockWriteBack, detail: err.Error()}
	}
	if res != nil {
		rec.IssueClosed, rec.KeptOpen = res.Closed, res.KeptOpen
		if res.inconclusive {
			return &autoStop{stage: autoStageMerged, code: autoBlockWriteBack, detail: "the forge could not confirm the result yet"}
		}
	}
	rec.Stage = autoStageClosed
	return nil
}

func splitBindingList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
