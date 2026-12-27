package app

import (
	"context"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/fleet"
	"github.com/chimerakang/alice-core/ghissue"
)

func TestResearchIssueMatch(t *testing.T) {
	issue := func(title string, labels ...string) *ghissue.IssueContext {
		return &ghissue.IssueContext{Number: 1, Title: title, Labels: labels}
	}
	cases := []struct {
		name  string
		cfg   FleetConfig
		issue *ghissue.IssueContext
		want  string
	}{
		{"nothing marks it", FleetConfig{}, issue("Add dark mode", "enhancement"), ""},
		{"default title marker", FleetConfig{}, issue("[M8] [Research] 翻譯品質抽樣評估"), `title "[research]"`},
		{"marker in any case", FleetConfig{}, issue("[RESEARCH] compare engines"), `title "[research]"`},
		{"default label, any case", FleetConfig{}, issue("Compare engines", "bug", "Research"), `label "Research"`},
		{"the word alone is not the marker", FleetConfig{}, issue("Research the login bug and fix it"), ""},
		{"question is not a default label", FleetConfig{}, issue("How do we deploy?", "question"), ""},
		{"configured label", FleetConfig{ResearchLabels: []string{"question"}}, issue("How do we deploy?", "question"), `label "question"`},
		{"configured labels replace the default", FleetConfig{ResearchLabels: []string{"question"}}, issue("Compare engines", "research"), ""},
		{"configured marker", FleetConfig{ResearchTitleMarkers: []string{"[調查]"}}, issue("[調查] 模型選型"), `title "[調查]"`},
		{"empty lists turn the rule off", FleetConfig{ResearchLabels: []string{}, ResearchTitleMarkers: []string{}}, issue("[Research] x", "research"), ""},
		{"blank entries match nothing", FleetConfig{ResearchLabels: []string{" "}, ResearchTitleMarkers: []string{""}}, issue("anything", ""), ""},
		{"no issue", FleetConfig{}, nil, ""},
	}
	for _, c := range cases {
		if got := c.cfg.researchIssueMatch(c.issue); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestFleetDispatchSendsAResearchIssueToAScout(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	host := newFakeIssueHost()
	e.svc.IssueSync.Host = host
	e.svc.Commander.Issues.Host = shipAcceptanceIssueHost{host}
	e.svc.Commander.Issues.NoChecklistSync = true
	me := fleet.Actor{ID: "42", Via: "test"}
	body := "Compare the candidate engines on the sample set and record which one to use, with the numbers behind the choice."
	host.issues[70] = &ghissue.IssueContext{Number: 70, State: "OPEN", Title: "[M8] [Research] 翻譯品質抽樣評估", Body: body, Labels: []string{"question"}}
	host.issues[71] = &ghissue.IssueContext{Number: 71, State: "OPEN", Title: "Compare engines", Body: body, Labels: []string{"Research"}}
	host.issues[72] = &ghissue.IssueContext{Number: 72, State: "OPEN", Title: "Add the privacy page", Body: body, Labels: []string{"enhancement"}}
	host.issues[73] = &ghissue.IssueContext{Number: 73, State: "OPEN", Title: "[Research] survey", Body: body}

	rerouted := func(taskID string) (matched string, found bool) {
		t.Helper()
		events, err := e.svc.Store.ListEvents(ctx, taskID, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.Type == fleetEventDispatchRerouted {
				return string(ev.Payload), true
			}
		}
		return "", false
	}

	for _, number := range []int{70, 71} {
		task, err := e.svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: number, Shape: fleet.ShapeShip})
		if err != nil {
			t.Fatalf("dispatch #%d: %v", number, err)
		}
		if task.Shape != fleet.ShapeScout {
			t.Errorf("#%d: a research issue was queued as %q, want scout", number, task.Shape)
		}
		if strings.Contains(task.Goal, "Fleet delivery rules") {
			t.Errorf("#%d: a scout must not be given the ship delivery rules", number)
		}
		payload, ok := rerouted(task.ID)
		if !ok || !strings.Contains(payload, issueGateReasonResearch) {
			t.Errorf("#%d: the reroute must be recorded on the task: %q, %v", number, payload, ok)
		}
	}

	// An ordinary issue is shipped as asked, and nothing is recorded.
	plain, err := e.svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 72})
	if err != nil || plain.Shape != fleet.ShapeShip {
		t.Fatalf("plain issue: shape %q, err %v", plain.Shape, err)
	}
	if _, ok := rerouted(plain.ID); ok {
		t.Error("a ship task for an ordinary issue must not be marked as rerouted")
	}

	// A scout that was asked for is not a reroute.
	asked, err := e.svc.DispatchIssue(ctx, me, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 73, Shape: fleet.ShapeScout})
	if err != nil || asked.Shape != fleet.ShapeScout {
		t.Fatalf("requested scout: shape %q, err %v", asked.Shape, err)
	}
	if _, ok := rerouted(asked.ID); ok {
		t.Error("a scout the owner asked for must not be marked as rerouted")
	}
}

func TestFleetDispatchShipsAResearchIssueWhenTheRuleIsOff(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	host := newFakeIssueHost()
	e.svc.IssueSync.Host = host
	e.svc.Commander.Issues.Host = shipAcceptanceIssueHost{host}
	e.svc.Commander.Issues.NoChecklistSync = true
	e.svc.Config.ResearchLabels, e.svc.Config.ResearchTitleMarkers = []string{}, []string{}
	host.issues[70] = &ghissue.IssueContext{Number: 70, State: "OPEN", Title: "[Research] survey", Labels: []string{"research"},
		Body: "Compare the candidate engines on the sample set and record which one to use, with the numbers behind the choice."}

	task, err := e.svc.DispatchIssue(ctx, fleet.Actor{ID: "42", Via: "test"}, fleet.DispatchRequest{ProjectID: e.project.ID, Issue: 70, Shape: fleet.ShapeShip})
	if err != nil || task.Shape != fleet.ShapeShip {
		t.Fatalf("shape %q, err %v", task.Shape, err)
	}
}

func TestFleetMilestoneGateHoldsBackAResearchIssue(t *testing.T) {
	ctx := context.Background()
	issues := map[int]*ghissue.IssueContext{
		70: {Number: 70, State: "OPEN", Title: "[Research] 模型選型", Checklist: []ghissue.ChecklistItem{{Text: "x"}}},
		71: {Number: 71, State: "OPEN", Title: "Add the privacy page", Checklist: []ghissue.ChecklistItem{{Text: "x"}}},
	}
	previous := fleetFetchIssue
	fleetFetchIssue = func(_ context.Context, _ string, n int) (*ghissue.IssueContext, error) { return issues[n], nil }
	t.Cleanup(func() { fleetFetchIssue = previous })

	if why, err := fleetMilestoneGate(ctx, FleetConfig{}, fleet.Project{}, 70); err != nil || why != issueGateReasonResearch {
		t.Errorf("research issue: %q, %v", why, err)
	}
	if why, err := fleetMilestoneGate(ctx, FleetConfig{}, fleet.Project{}, 71); err != nil || why != "" {
		t.Errorf("ordinary issue: %q, %v", why, err)
	}
	off := FleetConfig{ResearchLabels: []string{}, ResearchTitleMarkers: []string{}}
	if why, err := fleetMilestoneGate(ctx, off, fleet.Project{}, 70); err != nil || why != "" {
		t.Errorf("research issue with the rule off: %q, %v", why, err)
	}
}
