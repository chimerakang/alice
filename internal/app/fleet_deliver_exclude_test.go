package app

import (
	"context"
	"net/http"
	"reflect"
	"testing"
)

// The dashboard sets and clears the paths a project's deliveries leave out.
func TestFleetDeliverExcludeOverTheAPI(t *testing.T) {
	ctx := context.Background()
	e := newWebFleetEnv(t)
	path := "/api/fleet/projects/" + e.project.ID

	listed := func() []any {
		t.Helper()
		for _, p := range list(t, e.get("/api/fleet/projects"), "projects") {
			if p["id"] == e.project.ID {
				patterns, _ := p["deliver_exclude"].([]any)
				return patterns
			}
		}
		t.Fatal("project is not listed")
		return nil
	}
	if got := listed(); len(got) != 0 {
		t.Fatalf("a project excludes nothing until asked, got %v", got)
	}

	base := `"trust_mode":"` + string(e.project.TrustMode) + `","max_concurrent":1,"verify_commands":["true"]`
	body := `{` + base + `,"deliver_exclude":[" CLAUDE.md ","","gen/go/**/*.pb.go","CLAUDE.md"]}`
	status, out := e.call(http.MethodPut, path, body, true)
	if status != http.StatusOK {
		t.Fatalf("setting the patterns: status %d, reply %v", status, out)
	}
	want := []any{"CLAUDE.md", "gen/go/**/*.pb.go"}
	if got, _ := out["deliver_exclude"].([]any); !reflect.DeepEqual(got, want) {
		t.Fatalf("reply = %v, want %v", out["deliver_exclude"], want)
	}
	if got := listed(); !reflect.DeepEqual(got, want) {
		t.Fatalf("listed = %v, want %v", got, want)
	}
	stored, err := e.svc.Store.GetProject(ctx, e.project.ID)
	if err != nil || !reflect.DeepEqual(stored.DeliverExclude, []string{"CLAUDE.md", "gen/go/**/*.pb.go"}) {
		t.Fatalf("stored = %q (%v)", stored.DeliverExclude, err)
	}

	// A request without the list clears it, like the other project settings.
	if status, out := e.call(http.MethodPut, path, `{`+base+`}`, true); status != http.StatusOK {
		t.Fatalf("clearing the patterns: status %d, reply %v", status, out)
	}
	if got := listed(); len(got) != 0 {
		t.Fatalf("listed after clearing = %v, want none", got)
	}
}

// The fleet-wide patterns from the configuration reach the deliverer.
func TestFleetDeliverExcludeFromConfig(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		svc, _ := newFleetTestService(t, FleetConfig{DeliverExclude: []string{"CLAUDE.md", "*.log"}})
		if got := svc.Commander.Deliverer.DefaultExclude; !reflect.DeepEqual(got, []string{"CLAUDE.md", "*.log"}) {
			t.Fatalf("deliverer default = %q", got)
		}
	})
	t.Run("left out", func(t *testing.T) {
		svc, _ := newFleetTestService(t, FleetConfig{})
		if got := svc.Commander.Deliverer.DefaultExclude; len(got) != 0 {
			t.Fatalf("with nothing configured the default is empty, got %q", got)
		}
	})
}
