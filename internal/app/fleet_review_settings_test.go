package app

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
)

func reviewSettingsOf(e *webFleetEnv, projectID string) (enabled any, rounds any, budget any, overrides map[string]any) {
	e.t.Helper()
	out := e.get("/api/fleet/projects/" + projectID + "/review")
	overrides, _ = out["overrides"].(map[string]any)
	return out["enabled"], out["max_rounds"], out["budget_usd"], overrides
}

// A project without tasks or settings inherits the global limits; fields are
// changed one at a time, cleared with null, and never touch another project.
func TestFleetReviewSettingsAPI(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	e.svc.Config.Review = fleetReviewConfig{MaxRounds: 4, BudgetUSD: 7.5}
	path := "/api/fleet/projects/" + e.project.ID + "/review"
	other, err := e.svc.Commander.RegisterProject(ctx, fleet.Actor{ID: "42", Via: "test"}, fleet.Project{ID: "other-review", RepoPath: newFleetTestRepo(t)})
	if err != nil {
		t.Fatal(err)
	}

	want := func(step string, enabled bool, rounds, budget float64, overrides map[string]any) {
		t.Helper()
		en, r, b, o := reviewSettingsOf(e, e.project.ID)
		if en != enabled || r != rounds || b != budget || !reflect.DeepEqual(o, overrides) {
			t.Fatalf("%s: enabled=%v rounds=%v budget=%v overrides=%v", step, en, r, b, o)
		}
	}
	put := func(body string) map[string]any {
		t.Helper()
		code, out := e.call(http.MethodPut, path, body, true)
		if code != http.StatusOK {
			t.Fatalf("PUT %s: %d %v", body, code, out)
		}
		if got := e.get(path); !reflect.DeepEqual(got, out) {
			t.Fatalf("PUT %s answered %v, GET says %v", body, out, got)
		}
		return out
	}
	none := map[string]any{"enabled": nil, "max_rounds": nil, "budget_usd": nil}

	want("no settings", false, 4, 7.5, none)
	defaults := e.get(path)["defaults"]
	if !reflect.DeepEqual(defaults, map[string]any{"enabled": false, "max_rounds": 4.0, "budget_usd": 7.5}) {
		t.Fatalf("defaults = %v", defaults)
	}

	put(`{"max_rounds":2,"budget_usd":1.25}`)
	want("limits only", false, 2, 1.25, map[string]any{"enabled": nil, "max_rounds": 2.0, "budget_usd": 1.25})
	if out := put(`{"enabled":true}`); out["project_id"] != e.project.ID || out["enabled"] != true {
		t.Fatalf("enabled-only reply = %v", out)
	}
	want("switch only", true, 2, 1.25, map[string]any{"enabled": true, "max_rounds": 2.0, "budget_usd": 1.25})
	put(`{"max_rounds":null}`)
	want("rounds cleared", true, 4, 1.25, map[string]any{"enabled": true, "max_rounds": nil, "budget_usd": 1.25})

	// An inherited value follows the global one; an override does not.
	e.svc.Config.Review = fleetReviewConfig{}
	want("new globals", true, defaultFleetReviewMaxRounds, 1.25, map[string]any{"enabled": true, "max_rounds": nil, "budget_usd": 1.25})

	// Refused bodies change nothing, valid fields beside the bad one included.
	before := e.get(path)
	for _, body := range []string{
		``, `{}`, `[]`, `{"enabled":null}`, `{"enabled":"yes"}`,
		`{"enabled":false,"max_rounds":0}`, `{"enabled":false,"max_rounds":-1}`, `{"enabled":false,"max_rounds":1.5}`,
		`{"enabled":false,"max_rounds":"3"}`, `{"enabled":false,"max_rounds":1e12}`, `{"enabled":false,"max_rounds":true}`,
		`{"max_rounds":9,"budget_usd":0}`, `{"max_rounds":9,"budget_usd":-2}`, `{"max_rounds":9,"budget_usd":"NaN"}`,
		`{"max_rounds":9,"budget_usd":"Infinity"}`, `{"max_rounds":9,"budget_usd":1e999}`, `{"max_rounds":9,"budget_usd":NaN}`,
		`{"max_rounds":9,"budget":3}`, `{"max_rounds":9,"Enabled":true}`, `{"max_rounds":9,"max_rounds":8}`,
	} {
		if code, out := e.call(http.MethodPut, path, body, true); code != http.StatusBadRequest || out["code"] != "invalid" {
			t.Errorf("PUT %s: %d %v", body, code, out)
		}
		if got := e.get(path); !reflect.DeepEqual(got, before) {
			t.Fatalf("PUT %s changed the settings: %v", body, got)
		}
	}

	// Without the token, nothing either.
	if code, _ := e.call(http.MethodPut, path, `{"max_rounds":9}`, false); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if got := e.get(path); !reflect.DeepEqual(got, before) {
		t.Fatalf("unauthorized PUT changed the settings: %v", got)
	}
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		if code, _ := e.call(method, "/api/fleet/projects/no-such/review", `{"max_rounds":9}`, true); code != http.StatusNotFound {
			t.Fatalf("%s unknown project: %d", method, code)
		}
	}

	if en, r, b, o := reviewSettingsOf(e, other.ID); en != false || r != float64(defaultFleetReviewMaxRounds) ||
		b != defaultFleetReviewBudgetUSD || !reflect.DeepEqual(o, none) {
		t.Fatalf("the other project changed: %v %v %v %v", en, r, b, o)
	}

	// Each project's tasks show their own limits.
	for id, budget := range map[string]float64{e.project.ID: 1.25, other.ID: defaultFleetReviewBudgetUSD} {
		task, err := e.svc.Store.CreateTask(ctx, fleet.NewTask{ProjectID: id, Goal: "g"})
		if err != nil {
			t.Fatal(err)
		}
		if view := e.get("/api/fleet/tasks/" + task.ID + "/reviews"); view["budget_usd"] != budget {
			t.Fatalf("reviews of a task in %s = %v", id, view)
		}
	}

	// Turning the review off keeps the limits for the next time.
	put(`{"enabled":false}`)
	want("off", false, defaultFleetReviewMaxRounds, 1.25, map[string]any{"enabled": nil, "max_rounds": nil, "budget_usd": 1.25})

	var notes []string
	for _, entry := range list(t, e.get("/api/fleet/audit?project="+e.project.ID), "entries") {
		if entry["command"] == fleet.CmdUpdateProject && entry["ok"] == true && entry["via"] == "web" {
			notes = append(notes, entry["detail"].(string))
		}
	}
	all := strings.Join(notes, "\n")
	for _, s := range []string{"max rounds: 2; AI code review budget USD: 1.25", "turned on", "max rounds: global default", "turned off"} {
		if !strings.Contains(all, s) {
			t.Errorf("audit lacks %q:\n%s", s, all)
		}
	}
}

// The service refuses bad values itself, leaves every other project setting
// alone, keeps concurrent partial changes, and survives a restart.
func TestFleetReviewSettingsService(t *testing.T) {
	ctx := context.Background()
	svc, storage := newFleetTestService(t, FleetConfig{})
	actor := fleet.Actor{ID: "42", Via: "test"}
	p, err := svc.Commander.RegisterProject(ctx, actor, fleet.Project{RepoPath: newFleetTestRepo(t), VerifyCommands: []string{"true"},
		Bindings: map[string]string{FleetProjectBindingAutoDelivery: autoDeliveryModeManual, FleetProjectBindingAIReview: fleetAIReviewOn}})
	if err != nil {
		t.Fatal(err)
	}
	zero, inf := 0, math.Inf(1)
	off := false
	for _, c := range []fleetReviewChange{
		{Enabled: &off, SetMaxRounds: true, MaxRounds: &zero},
		{Enabled: &off, SetBudgetUSD: true, BudgetUSD: &inf},
	} {
		if _, err := svc.SetProjectReviewSettings(ctx, actor, p.ID, c); err == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
	if _, err := svc.SetProjectReviewSettings(ctx, fleet.Actor{}, p.ID, fleetReviewChange{Enabled: &off}); err == nil {
		t.Fatal("accepted a change by nobody")
	}
	audit, err := svc.Commander.Audit(ctx, fleet.AuditFilter{ProjectID: p.ID})
	if err != nil || len(audit) == 0 || audit[0].OK || !strings.Contains(audit[0].Error, "budget_usd") {
		t.Fatalf("refusal not audited: %+v, %v", audit, err)
	}

	rounds, budget := 6, 0.1
	var wg sync.WaitGroup
	for _, c := range []fleetReviewChange{{SetMaxRounds: true, MaxRounds: &rounds}, {SetBudgetUSD: true, BudgetUSD: &budget}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.SetProjectReviewSettings(ctx, actor, p.ID, c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	// A second service over the same database is what a restart builds.
	again, err := NewFleetService(FleetConfig{ReconcileIntervalMinutes: -1}, storage.db, t.TempDir()+"/alice.db", "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	got, err := again.ProjectReviewSettings(ctx, p.ID)
	if err != nil || !got.Enabled || got.MaxRounds != 6 || got.BudgetUSD != 0.1 {
		t.Fatalf("after a restart: %+v, %v", got, err)
	}
	after, err := again.Store.GetProject(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.TrustMode != p.TrustMode || after.Bindings[FleetProjectBindingAutoDelivery] != autoDeliveryModeManual ||
		!reflect.DeepEqual(after.VerifyCommands, p.VerifyCommands) {
		t.Fatalf("other settings changed: %+v", after)
	}

	// A stored value nobody could have set through the API is not obeyed.
	after.Bindings = map[string]string{FleetProjectBindingAIReviewMaxRounds: "-1", FleetProjectBindingAIReviewBudget: "NaN"}
	if l := (fleetReviewConfig{}).limitsFor(after); l.MaxRounds != defaultFleetReviewMaxRounds || l.BudgetUSD != defaultFleetReviewBudgetUSD {
		t.Fatalf("limits from bad bindings = %+v", l)
	}
}

func (e *reviewEnv) setLimits(rounds int, budget float64) {
	e.t.Helper()
	if _, err := e.svc.SetProjectReviewSettings(context.Background(), fleet.Actor{ID: "42", Via: "test"}, e.project.ID,
		fleetReviewChange{SetMaxRounds: true, MaxRounds: &rounds, SetBudgetUSD: true, BudgetUSD: &budget}); err != nil {
		e.t.Error(err)
	}
}

// The project's limits, not the global ones, end the loop with the owner.
func TestFleetReviewProjectLimitsGoToOwner(t *testing.T) {
	for name, c := range map[string]struct {
		rounds int
		budget float64
		reason string
	}{
		"rounds": {1, 50, "1 of 1"},
		"budget": {9, 0.5, "of $0.50"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{MaxRounds: 5, BudgetUSD: 20})
			e.setLimits(c.rounds, c.budget)
			e.reviewer.replies = append(e.reviewer.replies, verdictReply(fleetVerdictChanges, 0.6, blockingFinding))
			id := e.dispatch()
			e.waitFor("hand to owner", func() bool { return e.task(id).Status == fleet.StatusNeedsDecision })
			if reason := e.task(id).StatusReason; !strings.Contains(reason, c.reason) || e.agentRuns() != 1 || e.reviewer.count() != 1 {
				t.Fatalf("reason %q, agent runs %d, reviews %d", reason, e.agentRuns(), e.reviewer.count())
			}
			if v := e.view(id); v.MaxRounds != c.rounds || v.BudgetUSD != c.budget {
				t.Fatalf("view = %+v", v)
			}

			// Raising the limits afterwards starts nothing and forgets nothing.
			e.setLimits(10, 30)
			e.svc.Review.scan(context.Background())
			e.svc.Review.Wait()
			v := e.view(id)
			if v.MaxRounds != 10 || v.BudgetUSD != 30 || len(v.Rounds) != 1 || v.CostUSD != 0.6 ||
				e.task(id).Status != fleet.StatusNeedsDecision || e.agentRuns() != 1 || e.reviewer.count() != 1 {
				t.Fatalf("after raising: view %+v, status %s, agent runs %d, reviews %d", v, e.task(id).Status, e.agentRuns(), e.reviewer.count())
			}
		})
	}
}

// A limit lowered while the reviewer is at work lets that session finish,
// and decides whether its findings go back.
func TestFleetReviewLimitsChangedDuringReview(t *testing.T) {
	e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{})
	reply := verdictReply(fleetVerdictChanges, 0.1, blockingFinding)
	e.reviewer.replies = append(e.reviewer.replies, func(req fleetReviewRequest, b fleetReviewBinding) (fleetReviewerResult, error) {
		e.setLimits(1, 5)
		return reply(req, b)
	})
	id := e.dispatch()
	e.waitFor("hand to owner", func() bool { return e.task(id).Status == fleet.StatusNeedsDecision })
	v := e.view(id)
	if len(v.Rounds) != 1 || v.Rounds[0].Status != fleetReviewChanges || v.Rounds[0].ReworkAt != nil ||
		!strings.Contains(v.Rounds[0].Outcome, "1 of 1") || e.agentRuns() != 1 {
		t.Fatalf("rounds %+v, agent runs %d", v.Rounds, e.agentRuns())
	}
}

// read_paths follows the same partial updates as the limits, in one request
// with them or alone, and a bad value in either refuses both.
func TestFleetReviewSettingsReadPathsWithLimits(t *testing.T) {
	e := newWebFleetEnv(t)
	path := "/api/fleet/projects/" + e.project.ID + "/review"
	shared, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	want := func(step string, out map[string]any, enabled bool, rounds, budget float64, paths ...any) {
		t.Helper()
		if paths == nil {
			paths = []any{}
		}
		if out["enabled"] != enabled || out["max_rounds"] != rounds || out["budget_usd"] != budget || !reflect.DeepEqual(out["read_paths"], paths) {
			t.Fatalf("%s: %v", step, out)
		}
		if got := e.get(path); !reflect.DeepEqual(got, out) {
			t.Fatalf("%s: GET says %v, want %v", step, got, out)
		}
	}
	put := func(body string) map[string]any {
		t.Helper()
		code, out := e.call(http.MethodPut, path, body, true)
		if code != http.StatusOK {
			t.Fatalf("PUT %s: %d %v", body, code, out)
		}
		return out
	}
	rounds, budget := float64(defaultFleetReviewMaxRounds), defaultFleetReviewBudgetUSD

	want("nothing set", e.get(path), false, rounds, budget)
	want("paths alone", put(fmt.Sprintf(`{"read_paths":[%q]}`, link)), false, rounds, budget, shared) // stored resolved
	want("limits keep paths", put(`{"max_rounds":2,"budget_usd":1.5}`), false, 2, 1.5, shared)
	want("null rounds keeps paths", put(`{"enabled":true,"max_rounds":null}`), true, rounds, 1.5, shared)
	want("null paths keeps limits", put(`{"read_paths":null}`), true, rounds, 1.5)
	want("all at once", put(fmt.Sprintf(`{"enabled":true,"max_rounds":4,"budget_usd":2,"read_paths":[%q]}`, shared)), true, 4, 2, shared)

	before := e.get(path)
	for _, body := range []string{
		`{"enabled":false,"max_rounds":9,"budget_usd":9,"read_paths":["/"]}`,
		`{"max_rounds":9,"read_paths":["relative"]}`,
		`{"max_rounds":9,"read_paths":[""]}`,
		`{"max_rounds":9,"read_paths":[null]}`,
		`{"max_rounds":9,"read_paths":{}}`,
		fmt.Sprintf(`{"budget_usd":9,"read_paths":[%q,%q]}`, shared, filepath.Join(shared, "gone")),
		`{"read_paths":[],"max_rounds":0}`,
		`{"read_paths":[],"budget_usd":-1}`,
		`{"read_paths":[],"enabled":null}`,
		`{"read_paths":[],"readPaths":[]}`,
	} {
		if code, out := e.call(http.MethodPut, path, body, true); code != http.StatusBadRequest || out["code"] != "invalid" {
			t.Errorf("PUT %s: %d %v", body, code, out)
		}
		if got := e.get(path); !reflect.DeepEqual(got, before) {
			t.Fatalf("PUT %s changed the settings: %v", body, got)
		}
	}
	if code, _ := e.call(http.MethodPut, path, `{"read_paths":[]}`, false); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}

	want("off keeps the rest", put(`{"enabled":false}`), false, 4, 2, shared)
	found := false
	for _, entry := range list(t, e.get("/api/fleet/audit?project="+e.project.ID), "entries") {
		detail, _ := entry["detail"].(string)
		found = found || entry["ok"] == true && strings.Contains(detail, "max rounds: 4") && strings.Contains(detail, "may also read: ["+shared+"]")
	}
	if !found {
		t.Error("the audit log lacks the combined change")
	}
}

// The reviewer session gets the project's directories and round limit together.
func TestFleetReviewSessionUsesPathsAndLimits(t *testing.T) {
	e := newReviewEnv(t, true, []string{"test -f work.txt"}, fleetReviewConfig{})
	shared, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.setLimits(7, 2)
	if _, err := e.svc.SetProjectReview(context.Background(), fleetActor(42), e.project.ID, true, &[]string{shared}); err != nil {
		t.Fatal(err)
	}
	e.reviewer.replies = append(e.reviewer.replies, verdictReply(fleetVerdictPass, 0.1))
	id := e.dispatch()
	e.waitStatus(id, fleet.StatusReviewReady, fleetReviewPassed)
	req := e.reviewer.calls[0]
	if !reflect.DeepEqual(req.ReadPaths, []string{shared}) || !strings.Contains(req.Prompt, "round 1 of at most 7") {
		t.Fatalf("request = %+v", req)
	}
	v := e.view(id)
	if v.MaxRounds != 7 || v.BudgetUSD != 2 || !reflect.DeepEqual(v.ReadPaths, []string{shared}) || !reflect.DeepEqual(v.Rounds[0].ReadPaths, []string{shared}) {
		t.Fatalf("view = %+v", v)
	}
}
