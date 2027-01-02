package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/worktree"
)

func fleetCanonicalPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func fleetPathWithin(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	rel, err := filepath.Rel(fleetCanonicalPath(root), fleetCanonicalPath(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// FleetConfig controls the fleet: one agent run per task, each in its own
// git worktree, across every registered project. It is the only task backend.
type FleetConfig struct {
	// Backend is left from when a second task system could be selected. It is
	// still read so that an old config can be warned about.
	//
	// Deprecated: the fleet always runs.
	Backend string `json:"backend"`
	// Enabled is the older on/off switch. It has no effect.
	//
	// Deprecated: the fleet always runs.
	Enabled bool `json:"enabled"`
	// ScoutBackend selects the agent for read-only tasks. Empty uses Claude.
	ScoutBackend string `json:"scout_backend"`
	// ScoutCodexModel overrides the Codex CLI's default model.
	ScoutCodexModel string `json:"scout_codex_model"`
	// ScoutQuota optionally prefers the eligible backend with more estimated capacity.
	ScoutQuota fleetScoutQuotaConfig `json:"scout_quota"`
	// WorktreeRoot is where task checkouts are created. Defaults to
	// "worktrees" beside the database.
	WorktreeRoot string `json:"worktree_root"`
	// WorktreeAddTimeoutMinutes bounds creating a task's checkout
	// (`git worktree add`), which takes time in proportion to the
	// repository and the disk. Zero or less uses alice-core's default of
	// ten minutes.
	WorktreeAddTimeoutMinutes int `json:"worktree_add_timeout_minutes"`
	// NoBaseFetch stops a new task from reading its target branch from the
	// remote first; it then starts from the refs the repository has.
	NoBaseFetch bool `json:"no_base_fetch"`
	// BaseFetchTimeoutSeconds bounds that read. Zero or less uses
	// alice-core's default of two minutes.
	BaseFetchTimeoutSeconds int `json:"base_fetch_timeout_seconds"`
	// ReportRoot is where scout reports are saved. Defaults to
	// "fleet-reports" beside the database.
	ReportRoot string `json:"report_root"`
	// MaxConcurrent caps active tasks across all projects. Zero uses the
	// fleet's default.
	MaxConcurrent int `json:"max_concurrent"`
	// Zero disables startup recovery. Positive values cap attempts per task.
	StartupResumeLimit int `json:"startup_resume_limit"`
	// DefaultTrustMode is given to newly registered projects: "local-only"
	// (default), "direct-pr" or "no-mistakes".
	DefaultTrustMode string `json:"default_trust_mode"`
	// DailyBudgetUSD pauses the whole fleet for the day once reached. Zero
	// means no limit.
	DailyBudgetUSD float64 `json:"daily_budget_usd"`
	// TaskBudgetUSD caps one task's lifetime spend. Zero means no limit.
	TaskBudgetUSD float64 `json:"task_budget_usd"`
	// DailyUnpricedTokens pauses the whole fleet for the day once this many
	// tokens were used without a reported cost (a backend that reports
	// token counts and no amount, such as a Codex scout on a subscription).
	// The dollar limits cannot see that usage. Zero means no limit.
	DailyUnpricedTokens int64 `json:"daily_unpriced_tokens"`
	// TaskUnpricedTokens caps the tokens one task may use without a
	// reported cost. Usage is known when a run ends, so this stops a retry
	// or a continuation, not a first run. Zero means no limit.
	TaskUnpricedTokens int64 `json:"task_unpriced_tokens"`
	// VerifyStepTimeoutMinutes caps each verify command of a task. Zero uses
	// defaultFleetVerifyStepTimeout; a busy machine needs more than a quiet
	// one, since a timed-out check counts as a failed one.
	VerifyStepTimeoutMinutes int `json:"verify_step_timeout_minutes"`
	// RequireVerifyCommands refuses a ship task for a project that has no
	// verify commands, since nothing could accept its result. Off by
	// default: such a task is dispatched as before, and the audit log marks
	// it as unverified.
	RequireVerifyCommands bool `json:"require_verify_commands"`
	// DirectPRDoneOnMerge keeps a direct-pr task waiting for review until
	// its pull request is merged, instead of counting it as done once the
	// pull request is opened. Off by default.
	DirectPRDoneOnMerge bool `json:"direct_pr_done_on_merge"`
	// MergeChecksGraceSeconds is how long after a pull request last changed
	// the absence of checks still means that GitHub has not registered them
	// yet, so the merge is refused. After that, a pull request without
	// checks is merged. Zero uses defaultFleetMergeChecksGrace; a negative
	// value turns the wait off.
	MergeChecksGraceSeconds int `json:"merge_checks_grace_seconds"`
	// ReconcileIntervalMinutes is how often tasks waiting on the owner are
	// compared with their pull request and issue on GitHub, so that work
	// finished outside the fleet leaves the inbox. Zero uses the fleet's
	// default; a negative value turns it off.
	ReconcileIntervalMinutes int `json:"reconcile_interval_minutes"`
	// StaleAfterDays is how many days a task may wait on the owner
	// (review_ready or needs_decision) before lists mark it as waiting too
	// long. Zero uses defaultFleetStaleAfterDays; a negative value turns the
	// mark off.
	StaleAfterDays int `json:"stale_after_days"`
	// IssueLanguage is the language of the comments left on GitHub issues,
	// for a project that sets none of its own (binding issue_language).
	// Empty uses defaultFleetIssueLanguage.
	IssueLanguage string `json:"issue_language"`
	// LocalPushRecheckMinutes is how often a local-only task that was
	// approved but not yet pushed is compared with its remote, so its issue
	// can be told of the push. Zero or less uses
	// defaultFleetPushRecheckInterval.
	LocalPushRecheckMinutes int `json:"local_push_recheck_minutes"`
	// LocalPushRecheckDays is how long after approval that goes on. Zero
	// uses defaultFleetPushRecheckWindow; a negative value turns it off, so
	// only a sync asked for by hand looks at the remote.
	LocalPushRecheckDays int `json:"local_push_recheck_days"`
	// ProjectTools holds each project's tool environment and required
	// tools, keyed by project ID (see fleet_toolenv.go). A project with no
	// entry is dispatched as before.
	ProjectTools map[string]FleetProjectToolsConfig `json:"project_tools"`
	// GHTokenRefreshMinutes is how often alice reads gh's token again to
	// hand it to gh commands directly, so they do not each read the
	// keychain (see ghTokenSource). Zero uses
	// defaultGHTokenRefreshMinutes; a negative value turns this off and
	// leaves gh to find its token itself.
	GHTokenRefreshMinutes int `json:"gh_token_refresh_minutes"`
	// ResearchLabels and ResearchTitleMarkers mark an issue as research: one
	// that asks for findings, not for a change to deliver. A ship task
	// dispatched for such an issue becomes a scout task, and a milestone
	// batch holds the issue back instead of dispatching it. Matching ignores
	// case; a title matches when it contains a marker. Leaving a list out
	// uses its default ("research" and "[Research]"); an empty list turns
	// that half of the rule off.
	ResearchLabels       []string `json:"research_labels"`
	ResearchTitleMarkers []string `json:"research_title_markers"`
	// OwnerUserID is the Telegram user the fleet reports to, and the only
	// one who may approve, merge or wave a task through. Defaults to the
	// first of allowed_user_ids.
	OwnerUserID int64 `json:"owner_user_id"`
	// DashboardURL is the dashboard's address as the owner reaches it, e.g.
	// "http://localhost:3939". When set, task cards link to it.
	DashboardURL string `json:"dashboard_url"`
	// EpicLabels are the GitHub label names that mark an issue as an epic.
	// Defaults to ["epic"] when empty.
	EpicLabels []string `json:"epic_labels"`
	// EpicTitlePattern is a regexp that matches epic issue titles, e.g.
	// `^\[M\d+\] Epic:`. Empty means no title-based detection.
	EpicTitlePattern string `json:"epic_title_pattern"`
	// Milestone holds the rules for working through a whole milestone.
	Milestone fleetMilestoneConfig `json:"milestone"`
	// AutoDelivery carries verified ship tasks through pull request, CI,
	// merge and issue write-back without the owner (#241). Off by default;
	// each project must also opt in. See docs/FLEET_AUTO_DELIVERY.md.
	AutoDelivery fleetAutoDeliveryConfig `json:"auto_delivery"`
	// Review holds the limits of the independent AI code review. A project
	// is only reviewed once its binding ai_review is "on".
	Review fleetReviewConfig `json:"review"`
	// Questions limits the options an agent may offer with a question (#313).
	Questions fleetQuestionConfig `json:"questions"`
	// EpicChildrenHeading titles the sub-issue section appended to epics the
	// dashboard creates. Defaults to "Sub-issues" when empty.
	EpicChildrenHeading string `json:"epic_children_heading"`
	// AutoModel lets the commander choose a model tier for tasks dispatched
	// without one, and escalate auto-chosen models when a task is retried.
	// Nil means on; false restores the single-default-model behaviour. It
	// does nothing unless model_routing.smart_model is set.
	AutoModel *bool `json:"auto_model"`
	// TierLabels maps an issue label (case-insensitive) to a tier: "fast",
	// "smart", "deep" or "flagship". When several labels match, the highest
	// tier wins. Labels not listed here have no effect.
	TierLabels map[string]string `json:"tier_labels"`
	// ScoutBackend is "claude", "codex" or "auto" (the commander decides).
	// Empty means "claude".
	ScoutCodexBinary string `json:"scout_codex_binary"`
	// ScoutCodexTiers lists the tiers whose Scout tasks "auto" may hand to
	// Codex. Empty means auto never picks Codex.
	ScoutCodexTiers []string `json:"scout_codex_tiers"`
	// NoEscalateReasons are lower-case fragments of a task's status reason
	// that mean it stopped for a reason unrelated to model ability (quota,
	// budget, lost process). Custom entries extend the built-in list.
	NoEscalateReasons []string `json:"no_escalate_reasons"`
	// Containment keeps ship tasks inside their checkout until approval.
	Containment FleetContainmentConfig `json:"containment"`

	// webPort is Alice's own API port, which tasks must not reach. Set by
	// main from the top-level web_port.
	webPort string
}

// defaultFleetVerifyStepTimeout is the cap on one verify command when
// fleet.verify_step_timeout_minutes is not set.
const defaultFleetVerifyStepTimeout = 20 * time.Minute

// verifyStepTimeout returns the cap on one verify command of a task.
func (c FleetConfig) verifyStepTimeout() (time.Duration, error) {
	switch {
	case c.VerifyStepTimeoutMinutes < 0:
		return 0, fmt.Errorf("must not be negative, got %d", c.VerifyStepTimeoutMinutes)
	case c.VerifyStepTimeoutMinutes == 0:
		return defaultFleetVerifyStepTimeout, nil
	}
	return time.Duration(c.VerifyStepTimeoutMinutes) * time.Minute, nil
}

// backendWarning explains a fleet.backend value that no longer selects
// anything. It is empty for an unset value or "fleet". An old config must not
// stop startup, so this is only ever logged.
func (c FleetConfig) backendWarning() string {
	switch backend := strings.TrimSpace(c.Backend); {
	case backend == "", strings.EqualFold(backend, "fleet"):
		return ""
	case strings.EqualFold(backend, "hermes"):
		return `fleet.backend "hermes": Hermes has been removed; using fleet`
	default:
		return fmt.Sprintf("fleet.backend %q is not a task backend; using fleet", c.Backend)
	}
}

// autoModelEnabled reports whether the commander picks models.
func (c FleetConfig) autoModelEnabled() bool { return c.AutoModel == nil || *c.AutoModel }

// trustMode returns the configured default trust mode.
func (c FleetConfig) trustMode() (fleet.TrustMode, error) {
	if strings.TrimSpace(c.DefaultTrustMode) == "" {
		return fleet.TrustLocalOnly, nil
	}
	return fleet.ParseTrustMode(c.DefaultTrustMode)
}

// FleetService is the running fleet and everything needed to command it.
type FleetService struct {
	Config    FleetConfig
	TrustMode fleet.TrustMode
	// Routing supplies the tiered models the commander chooses from.
	Routing ModelRoutingConfig

	Store     *fleet.Store
	Runner    *fleet.Runner
	Scheduler *fleet.Scheduler
	Watcher   *fleet.Watcher
	// Reconciler closes waiting tasks whose pull request or issue was
	// settled on GitHub. Nil when turned off.
	Reconciler *fleet.Reconciler
	Commander  *fleet.Commander
	Bus        *fleet.Bus
	IssueSync  *FleetIssueSync
	// Accept is the per-item acceptance log.
	Accept *acceptStore
	// dispatchMu makes "is the issue taken?" and taking it one step.
	dispatchMu sync.Mutex
	// Milestones works through whole GitHub milestones.
	Milestones *milestoneBatches
	// AutoDelivery carries review_ready tasks the rest of the way, when
	// turned on.
	AutoDelivery *fleetAutoDeliverer
	// Review runs the independent AI code review of opted-in projects.
	Review *fleetReviewService
	// reviewSettingsMu serialises SetProjectReviewSettings: the core reads a
	// project and writes it back in separate steps, so two partial updates
	// at once could otherwise drop one of them.
	reviewSettingsMu sync.Mutex
	// ExternalItems recognizes acceptance items that are external writes.
	ExternalItems fleet.ItemMatcher

	cancel context.CancelFunc
	wg     sync.WaitGroup

	// replyMu lets one answer at a time be checked against the question the
	// task is waiting on and sent.
	replyMu sync.Mutex

	// noChangesSeen is what task lists recently learned about each branch.
	noChangesMu   sync.Mutex
	noChangesSeen map[string]fleetNoChangesEntry
	// noChangesReads counts the background reads behind noChangesSeen and
	// diffReads. It is apart from wg: a request may start one while the
	// fleet stops.
	noChangesReads sync.WaitGroup

	// diffReads is the reads of task differences that pages share.
	diffMu    sync.Mutex
	diffReads map[string]*fleetDiffRead
	// endedOutsideSeen keeps endedOutside's answer per finished task.
	endedOutsideSeen sync.Map
}

// globalFleet is the running fleet, or nil when the fleet is disabled.
var globalFleet *FleetService

// fleetEventType is the WebSocket and runtime-event type prefix for fleet
// events, e.g. "fleet.status".
const fleetEventPrefix = "fleet."

// fleetDatabase returns the database the fleet shares with the rest of
// alice, or nil when persistence is off.
func fleetDatabase() *sql.DB {
	if s, ok := globalStorage.(*SQLiteStorage); ok && s != nil {
		return s.db
	}
	return nil
}

// NewFleetService builds the fleet on db without starting anything.
func NewFleetService(cfg FleetConfig, db *sql.DB, databasePath, defaultModel string) (*FleetService, error) {
	if db == nil {
		return nil, fmt.Errorf("fleet needs persistence: enable_persistence must be on")
	}
	if cfg.StartupResumeLimit < 0 {
		return nil, fmt.Errorf("fleet.startup_resume_limit must be non-negative")
	}
	mode, err := cfg.trustMode()
	if err != nil {
		return nil, fmt.Errorf("fleet.default_trust_mode: %w", err)
	}
	verifyStepTimeout, err := cfg.verifyStepTimeout()
	if err != nil {
		return nil, fmt.Errorf("fleet.verify_step_timeout_minutes: %w", err)
	}
	dataDir := filepath.Dir(databasePath)
	if strings.TrimSpace(cfg.WorktreeRoot) == "" {
		cfg.WorktreeRoot = filepath.Join(dataDir, "worktrees")
	}
	if strings.TrimSpace(cfg.ReportRoot) == "" {
		cfg.ReportRoot = filepath.Join(dataDir, "fleet-reports")
	}
	// Agents run with these as paths in other working directories.
	if cfg.WorktreeRoot, err = filepath.Abs(cfg.WorktreeRoot); err != nil {
		return nil, fmt.Errorf("fleet.worktree_root: %w", err)
	}
	if cfg.ReportRoot, err = filepath.Abs(cfg.ReportRoot); err != nil {
		return nil, fmt.Errorf("fleet.report_root: %w", err)
	}

	for id, tools := range cfg.ProjectTools {
		if err := tools.validate(); err != nil {
			return nil, fmt.Errorf("fleet.project_tools.%s: %w", id, err)
		}
	}

	store, err := fleet.NewStore(db)
	if err != nil {
		return nil, err
	}
	// Always set, even with no limits configured: a task dispatched with
	// its own budget is only held to it when the runner has a policy.
	budget := &fleet.Budget{
		Daily: fleet.Limit{CostUSD: cfg.DailyBudgetUSD, UnpricedTokens: max(cfg.DailyUnpricedTokens, 0)},
		Task:  fleet.Limit{CostUSD: cfg.TaskBudgetUSD, UnpricedTokens: max(cfg.TaskUnpricedTokens, 0)},
	}
	runner := &fleet.Runner{
		Store:            store,
		Worktrees:        worktree.Layout{Root: cfg.WorktreeRoot, AddTimeout: time.Duration(max(cfg.WorktreeAddTimeoutMinutes, 0)) * time.Minute},
		NoBaseFetch:      cfg.NoBaseFetch,
		BaseFetchTimeout: time.Duration(max(cfg.BaseFetchTimeoutSeconds, 0)) * time.Second,
		ReportRoot:       cfg.ReportRoot,
		DefaultModel:     defaultModel,
		Budget:           budget,
	}
	appDir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("fleet: working directory: %w", err)
	}
	containment, err := cfg.Containment.build(appDir, filepath.Join(dataDir, fleetStateDirName), databasePath, cfg.webPort)
	if err != nil {
		return nil, err
	}
	if containment != nil {
		if containment.StateRoot, err = filepath.Abs(containment.StateRoot); err != nil {
			return nil, fmt.Errorf("fleet state directory: %w", err)
		}
	}
	suspects, err := fleet.NewSuspectMatcher(cfg.Containment.SuspectRules)
	if err != nil {
		return nil, fmt.Errorf("fleet.containment.suspect_rules: %w", err)
	}
	if _, err := cfg.Containment.verifyRules(); err != nil {
		return nil, err
	}
	externalItems, err := fleet.NewItemMatcher(cfg.Containment.ExternalItemPatterns)
	if err != nil {
		return nil, fmt.Errorf("fleet.containment.external_item_patterns: %w", err)
	}
	runner.Containment, runner.Suspects = containment, suspects
	deliverer := &fleet.Deliverer{Store: store, DirectPRDoneOnMerge: cfg.DirectPRDoneOnMerge, NoHooks: containment != nil,
		Forge: &fleetMergeForge{Forge: fleet.GitHub{}, Grace: cfg.mergeChecksGrace(), Activity: ghPRActivity, MergeAt: ghAutoForge{}.Merge}}
	// The tracker still ticks checklist items; what the issue is told, and
	// when it is closed, is FleetIssueSync's.
	issues := &fleet.IssueTracker{Store: store, NoComments: true, ExternalItems: externalItems}
	// One value on both, so the agent and its verify commands get the same
	// environment; a project with no settings gets the base unchanged.
	envs := fleet.NewEnvironments(func(ctx context.Context, p fleet.Project, t fleet.Task, base []string) ([]string, error) {
		return projectEnvironment(cfg.ProjectTools, ctx, p, t, base)
	})
	runner.Environments = envs
	sched := &fleet.Scheduler{
		Store:              store,
		Runner:             runner,
		Verifier:           &fleet.Verifier{Store: store, ReportRoot: runner.ReportRoot, StepTimeout: verifyStepTimeout, Environments: envs, Containment: containment},
		Deliverer:          deliverer,
		Issues:             issues,
		MaxConcurrent:      cfg.MaxConcurrent,
		OnRecovery:         logFleetRecovery,
		StartupResumeLimit: cfg.StartupResumeLimit,
	}
	accept, err := newAcceptStore(db)
	if err != nil {
		return nil, err
	}
	svc := &FleetService{
		ExternalItems: externalItems,
		Accept:        accept,
		Config:        cfg,
		TrustMode:     mode,
		Store:         store,
		Runner:        runner,
		Scheduler:     sched,
		Watcher:       &fleet.Watcher{Store: store, Runner: runner},
		Commander:     &fleet.Commander{Store: store, Scheduler: sched, Deliverer: deliverer, Issues: issues},
		Bus:           &fleet.Bus{Store: store},
		IssueSync: &FleetIssueSync{Store: store, Host: ghFleetIssueHost{}, DefaultLanguage: cfg.IssueLanguage,
			PushRecheckInterval: time.Duration(cfg.LocalPushRecheckMinutes) * time.Minute,
			PushRecheckWindow:   time.Duration(cfg.LocalPushRecheckDays) * 24 * time.Hour},
	}
	if cfg.ReconcileIntervalMinutes >= 0 {
		svc.Reconciler = &fleet.Reconciler{
			Store:        store,
			PullRequests: fleetVerifiedPullRequests{svc.IssueSync},
			Interval:     time.Duration(cfg.ReconcileIntervalMinutes) * time.Minute,
		}
	}
	matcher, err := cfg.ScoutQuota.errorMatcher()
	if err != nil {
		return nil, err
	}
	runner.MatchQuotaError = matcher
	runner.QuotaUnknownResetAfter = time.Duration(cfg.ScoutQuota.WindowMinutes) * time.Minute
	sched.PauseAutomaticResume = svc.AutoRerunPaused
	deliverer.RequireDirectPRReview = func(ctx context.Context, taskID string) bool {
		// A reviewed project keeps the task waiting, so the review can run.
		if task, err := store.GetTask(ctx, taskID); err != nil {
			return true
		} else if project, err := store.GetProject(ctx, task.ProjectID); err != nil || fleetReviewEnabled(project) {
			return true
		}
		state, err := svc.Acceptance(ctx, taskID)
		return err != nil || state.Structured
	}
	deliverer.BeforeLanding = svc.checkAcceptanceBeforeLanding
	svc.IssueSync.Acceptance = svc.Acceptance
	if err := adoptDependencyWaits(context.Background(), store, db); err != nil {
		return nil, err
	}
	if err := svc.attachMilestones(db); err != nil {
		return nil, err
	}
	if err := svc.attachReview(db, defaultModel); err != nil {
		return nil, err
	}
	if svc.AutoDelivery, err = newFleetAutoDeliverer(svc, db); err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(cfg.ScoutBackend)) {
	case "", fleetBackendClaude:
	case fleetBackendAuto, fleetBackendCodex:
		runner.CodexScoutBinary = strings.TrimSpace(cfg.ScoutCodexBinary)
		if runner.CodexScoutBinary == "" {
			runner.CodexScoutBinary = "codex"
		}
		runner.CodexScoutModel = cfg.ScoutCodexModel
		if strings.EqualFold(strings.TrimSpace(cfg.ScoutBackend), fleetBackendAuto) {
			runner.ScoutRoute = svc.routeScout
			runner.ConfigureScoutQuotaAdmission(svc.planScoutRoute)
			runner.ConfigureScoutQuotaFallback(cfg.ScoutQuota.MaxTransfers, svc.scoutQuotaFallback)
		}
	default:
		return nil, fmt.Errorf("fleet.scout_backend %q: must be claude, codex or auto", cfg.ScoutBackend)
	}
	return svc, nil
}

// Start runs the scheduler, the watcher and the event forwarder until ctx
// ends or Stop is called.
func (f *FleetService) Start(ctx context.Context) error {
	ctx, f.cancel = context.WithCancel(ctx)

	// Subscribe before the scheduler starts, so the events written while it
	// recovers from the last shutdown are forwarded too.
	events, err := f.Bus.Subscribe(ctx, fleet.EventFilter{Types: fleetLifecycleEvents})
	if err != nil {
		f.cancel()
		return fmt.Errorf("fleet: subscribe to events: %w", err)
	}
	f.run("fleet.events", func() error {
		for ev := range events {
			forwardFleetEvent(ev)
		}
		return nil
	})
	if every := f.Config.ghTokenRefreshEvery(); every > 0 {
		startGHTokens(ctx, every)
	}
	f.run("fleet.scheduler", func() error { return f.Scheduler.Run(ctx) })
	f.run("fleet.watcher", func() error { return f.Watcher.Run(ctx) })
	if f.Reconciler != nil {
		f.run("fleet.reconciler", func() error { return f.Reconciler.Run(ctx) })
	}
	f.run("fleet.issue_sync", func() error { return f.IssueSync.Run(ctx, f.Bus) })
	f.run("fleet.milestones", func() error { return f.Milestones.Run(ctx, f.Bus) })
	f.run("fleet.dependency_waits", func() error { return f.runDependencyWaits(ctx) })
	if f.Review != nil {
		f.run("fleet.review", func() error { return f.Review.Run(ctx, f.Bus) })
	}
	if f.AutoDelivery != nil && f.Config.AutoDelivery.Enabled {
		f.run("fleet.auto_delivery", func() error { return f.AutoDelivery.Run(ctx) })
	}
	return nil
}

func (f *FleetService) run(name string, fn func() error) {
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		done := globalJobTracker.Start(name)
		err := fn()
		if err != nil && err != context.Canceled {
			log.Printf("[fleet] %s stopped: %v", name, err)
		}
		done(err)
	}()
}

// Stop stops the fleet's agents and waits for its goroutines, so the
// database can be closed afterwards. Tasks keep their sessions and are
// picked up again by recovery at the next start.
func (f *FleetService) Stop() {
	if f == nil || f.cancel == nil {
		return
	}
	f.cancel()
	f.wg.Wait()
}

// forwardFleetEvent hands one fleet event to the WebSocket hub, as a
// "fleet.<type>" message carrying the same JSON the REST endpoints return,
// and to the runtime event log.
func forwardFleetEvent(ev fleet.BusEvent) {
	if globalWebSocketHub != nil {
		globalWebSocketHub.BroadcastEvent(fleetEventPrefix+ev.Type, fleetEventWSData(ev.Event, ev.ProjectID))
	}
	if globalStorage == nil {
		return
	}
	payload := map[string]interface{}{}
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &payload)
	}
	payload["fleet_event_id"] = ev.ID
	if ev.ProjectID != "" {
		payload["project_id"] = ev.ProjectID
	}
	record := RuntimeEventRecord{
		Timestamp: ev.CreatedAt,
		Type:      fleetEventPrefix + ev.Type,
		TaskID:    ev.TaskID,
		Payload:   payload,
	}
	if err := globalStorage.InsertRuntimeEvent(record); err != nil {
		log.Printf("[fleet] record runtime event %s for task %s: %v", ev.Type, ev.TaskID, err)
	}
}

func logFleetRecovery(report fleet.RecoveryReport) {
	if len(report.Recovered)+len(report.Orphans)+len(report.MissingWorktrees)+len(report.Problems) == 0 {
		return
	}
	log.Printf("[fleet] recovery: %d task(s) recovered, %d orphan checkout(s), %d missing checkout(s), %d problem(s)",
		len(report.Recovered), len(report.Orphans), len(report.MissingWorktrees), len(report.Problems))
	for _, p := range report.Problems {
		log.Printf("[fleet] recovery problem: %s", p)
	}
}
