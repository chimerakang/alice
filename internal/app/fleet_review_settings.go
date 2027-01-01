package app

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/chimerakang/alice-core/fleet"
)

// Per-project review settings (issue #309). A project may override two of
// the limits of fleet.review, and list directories its reviewer may read
// (#311, see fleet_review_scope.go). They are project bindings, like the
// switch itself, so they live in the fleet's database, survive a restart and
// change in one transaction with it.
const (
	FleetProjectBindingAIReviewMaxRounds = "ai_review_max_rounds"
	FleetProjectBindingAIReviewBudget    = "ai_review_budget_usd"
)

var (
	errFleetReviewMaxRounds = fleetBadRequest("max_rounds must be a positive whole number, or null to use the global limit")
	errFleetReviewBudget    = fleetBadRequest("budget_usd must be a positive, finite amount in US dollars, or null to use the global limit")
	errFleetReviewReadPaths = fleetBadRequest("read_paths must be a list of absolute directories, or null for none")
)

// fleetReviewLimits are the limits in force for the tasks of a project.
type fleetReviewLimits struct {
	MaxRounds int
	BudgetUSD float64
}

func validFleetReviewRounds(n int) bool { return n >= 1 && n <= math.MaxInt32 }

func validFleetReviewBudget(x float64) bool { return x > 0 && !math.IsInf(x, 0) && !math.IsNaN(x) }

// fleetReviewRoundsOverride returns a project's own round limit, or nil. A
// stored value that is not valid counts as none.
func fleetReviewRoundsOverride(p fleet.Project) *int {
	n, err := strconv.Atoi(strings.TrimSpace(p.Bindings[FleetProjectBindingAIReviewMaxRounds]))
	if err != nil || !validFleetReviewRounds(n) {
		return nil
	}
	return &n
}

// fleetReviewBudgetOverride is fleetReviewRoundsOverride for the budget.
func fleetReviewBudgetOverride(p fleet.Project) *float64 {
	x, err := strconv.ParseFloat(strings.TrimSpace(p.Bindings[FleetProjectBindingAIReviewBudget]), 64)
	if err != nil || !validFleetReviewBudget(x) {
		return nil
	}
	return &x
}

// limitsFor returns the limits in force for a project: its own where set,
// the global ones otherwise. Everything that applies or shows the limits
// goes through here.
func (c fleetReviewConfig) limitsFor(p fleet.Project) fleetReviewLimits {
	out := fleetReviewLimits{MaxRounds: c.maxRounds(), BudgetUSD: c.budgetUSD()}
	if n := fleetReviewRoundsOverride(p); n != nil {
		out.MaxRounds = *n
	}
	if x := fleetReviewBudgetOverride(p); x != nil {
		out.BudgetUSD = *x
	}
	return out
}

// fleetReviewSettings is a project's review settings: the values in force,
// the global defaults behind them, and what the project itself sets.
type fleetReviewSettings struct {
	ProjectID string  `json:"project_id"`
	Enabled   bool    `json:"enabled"`
	MaxRounds int     `json:"max_rounds"`
	BudgetUSD float64 `json:"budget_usd"`
	// ReadPaths are the directories outside the checkout the reviewer may
	// read. There is no global list, so there is no default to override.
	ReadPaths []string                     `json:"read_paths"`
	Defaults  fleetReviewSettingsDefaults  `json:"defaults"`
	Overrides fleetReviewSettingsOverrides `json:"overrides"`
}

type fleetReviewSettingsDefaults struct {
	Enabled   bool    `json:"enabled"`
	MaxRounds int     `json:"max_rounds"`
	BudgetUSD float64 `json:"budget_usd"`
}

// fleetReviewSettingsOverrides holds null for whatever the project inherits.
type fleetReviewSettingsOverrides struct {
	Enabled   *bool    `json:"enabled"`
	MaxRounds *int     `json:"max_rounds"`
	BudgetUSD *float64 `json:"budget_usd"`
}

func (c fleetReviewConfig) settingsFor(p fleet.Project) fleetReviewSettings {
	limits := c.limitsFor(p)
	out := fleetReviewSettings{
		ProjectID: p.ID, Enabled: fleetReviewEnabled(p), MaxRounds: limits.MaxRounds, BudgetUSD: limits.BudgetUSD,
		ReadPaths: fleetReviewReadPathList(p),
		// There is no global switch: a project without the binding is off.
		Defaults:  fleetReviewSettingsDefaults{Enabled: false, MaxRounds: c.maxRounds(), BudgetUSD: c.budgetUSD()},
		Overrides: fleetReviewSettingsOverrides{MaxRounds: fleetReviewRoundsOverride(p), BudgetUSD: fleetReviewBudgetOverride(p)},
	}
	if _, set := p.Bindings[FleetProjectBindingAIReview]; set {
		enabled := out.Enabled
		out.Overrides.Enabled = &enabled
	}
	return out
}

// ProjectReviewSettings returns a project's review settings. The project
// needs no task.
func (f *FleetService) ProjectReviewSettings(ctx context.Context, projectID string) (fleetReviewSettings, error) {
	project, err := f.Store.GetProject(ctx, projectID)
	if err != nil {
		return fleetReviewSettings{}, err
	}
	return f.Config.Review.settingsFor(project), nil
}

// fleetReviewChange is a partial change of a project's review settings. A
// limit changes only when its Set field is true; nil then clears it.
// ReadPaths, when not nil, replaces the whole list; an empty one clears it.
type fleetReviewChange struct {
	Enabled      *bool
	SetMaxRounds bool
	MaxRounds    *int
	SetBudgetUSD bool
	BudgetUSD    *float64
	ReadPaths    *[]string
}

// resolveReadPaths returns c with every read path checked and its symbolic
// links resolved, which is the form that is stored.
func (c fleetReviewChange) resolveReadPaths() (fleetReviewChange, error) {
	if c.ReadPaths == nil {
		return c, nil
	}
	paths := []string{}
	for _, dir := range *c.ReadPaths {
		resolved, err := fleetReviewResolveReadPath(dir)
		if err != nil {
			return c, fleetBadRequest(err.Error())
		}
		paths = append(paths, resolved)
	}
	c.ReadPaths = &paths
	return c, nil
}

func (c fleetReviewChange) validate() error {
	if c.SetMaxRounds && c.MaxRounds != nil && !validFleetReviewRounds(*c.MaxRounds) {
		return errFleetReviewMaxRounds
	}
	if c.SetBudgetUSD && c.BudgetUSD != nil && !validFleetReviewBudget(*c.BudgetUSD) {
		return errFleetReviewBudget
	}
	return nil
}

// bindings returns the binding values to store; an empty one is removed.
func (c fleetReviewChange) bindings() map[string]string {
	out := map[string]string{}
	if c.Enabled != nil {
		out[FleetProjectBindingAIReview] = ""
		if *c.Enabled {
			out[FleetProjectBindingAIReview] = fleetAIReviewOn
		}
	}
	if c.SetMaxRounds {
		out[FleetProjectBindingAIReviewMaxRounds] = ""
		if c.MaxRounds != nil {
			out[FleetProjectBindingAIReviewMaxRounds] = strconv.Itoa(*c.MaxRounds)
		}
	}
	if c.SetBudgetUSD {
		out[FleetProjectBindingAIReviewBudget] = ""
		if c.BudgetUSD != nil {
			out[FleetProjectBindingAIReviewBudget] = strconv.FormatFloat(*c.BudgetUSD, 'g', -1, 64)
		}
	}
	if c.ReadPaths != nil {
		out[FleetProjectBindingAIReviewReadPaths] = strings.Join(*c.ReadPaths, ",")
	}
	return out
}

// note words the change for the audit log.
func (c fleetReviewChange) note() string {
	var parts []string
	if c.Enabled != nil {
		if *c.Enabled {
			parts = append(parts, "AI code review turned on")
		} else {
			parts = append(parts, "AI code review turned off")
		}
	}
	values := c.bindings()
	if c.SetMaxRounds {
		parts = append(parts, "AI code review max rounds: "+firstNonEmpty(values[FleetProjectBindingAIReviewMaxRounds], "global default"))
	}
	if c.SetBudgetUSD {
		parts = append(parts, "AI code review budget USD: "+firstNonEmpty(values[FleetProjectBindingAIReviewBudget], "global default"))
	}
	if c.ReadPaths != nil {
		parts = append(parts, "reviewer may also read: ["+strings.Join(*c.ReadPaths, ", ")+"]")
	}
	return strings.Join(parts, "; ")
}

// SetProjectReviewSettings applies a partial change to a project's review
// settings, all of it or none. It starts, stops and resets nothing: tasks
// meet the new values at their next decision (see docs/FLEET_REVIEW.md).
func (f *FleetService) SetProjectReviewSettings(ctx context.Context, actor fleet.Actor, projectID string, change fleetReviewChange) (fleetReviewSettings, error) {
	f.reviewSettingsMu.Lock()
	defer f.reviewSettingsMu.Unlock()
	change, pathsErr := change.resolveReadPaths()
	project, err := f.Commander.UpdateProject(ctx, actor, projectID, change.note(), func(p *fleet.Project) error {
		// Checked in here so that a refused change is in the audit log too.
		if err := change.validate(); err != nil {
			return err
		}
		if pathsErr != nil {
			return pathsErr
		}
		if p.Bindings == nil {
			p.Bindings = map[string]string{}
		}
		for key, value := range change.bindings() {
			if value == "" {
				delete(p.Bindings, key)
			} else {
				p.Bindings[key] = value
			}
		}
		return nil
	})
	if err != nil {
		return fleetReviewSettings{}, err
	}
	return f.Config.Review.settingsFor(project), nil
}

// SetProjectReview turns the review on or off for a project, and leaves its
// limits as they are. readPaths, when not nil, replaces the directories its
// reviewer may read besides the task's checkout.
func (f *FleetService) SetProjectReview(ctx context.Context, actor fleet.Actor, projectID string, enabled bool, readPaths *[]string) (fleetReviewSettings, error) {
	return f.SetProjectReviewSettings(ctx, actor, projectID, fleetReviewChange{Enabled: &enabled, ReadPaths: readPaths})
}
