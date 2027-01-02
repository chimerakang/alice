package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/chimerakang/alice-core/fleet"
)

// Endpoints behind the dashboard's tool panels (issue #300). They return
// FleetToolReport, which holds names, paths, versions and statuses but no
// environment values.

func (wi *WebInterface) registerFleetToolRoutes(mux routeMux) {
	mux.HandleFunc("GET /api/fleet/projects/{id}/tools", wi.fleetToolsHandler(false, wi.fleetProjectToolReport))
	mux.HandleFunc("POST /api/fleet/projects/{id}/tools/check", wi.fleetToolsHandler(true, wi.fleetProjectToolReport))
	mux.HandleFunc("GET /api/fleet/readiness", wi.fleetToolsHandler(false, wi.fleetReadiness))
	mux.HandleFunc("GET /api/fleet/tasks/{id}/tools", wi.fleetToolsHandler(false, wi.fleetTaskToolReport))
}

// fleetToolsTaskReply is a task's tool report. Verification results come
// from Fleet's own run after the agent finished; what the agent ran itself is
// in the task's events and is not counted there.
type fleetToolsTaskReply struct {
	FleetToolReport
	TaskID             string `json:"task_id"`
	VerificationSource string `json:"verification_source"`
	// Snapshot is what the check found when the task was dispatched, when
	// one was recorded. The embedded report is the tools as they are now.
	Snapshot *FleetToolReport `json:"snapshot,omitempty"`
	// Environments are the variable names the agent and the verification
	// actually received, from the environment.prepared events (no values).
	Environments []json.RawMessage `json:"environments"`
}

func (wi *WebInterface) fleetToolsHandler(isCommand bool, h func(context.Context, *FleetService, *http.Request) (any, error)) http.HandlerFunc {
	return wi.handleWithRecovery(func(w http.ResponseWriter, r *http.Request) {
		if isCommand && !wi.commandAllowed(r) {
			writeFleetError(w, http.StatusUnauthorized, "unauthorized", "a valid API token is required")
			return
		}
		svc := wi.fleetService()
		if svc == nil {
			writeFleetError(w, http.StatusServiceUnavailable, "disabled", "the fleet is not enabled")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), fleetWebTimeout)
		defer cancel()
		out, err := h(ctx, svc, r)
		if err != nil {
			status, code := fleetErrorStatus(err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "code": code})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	})
}

func (wi *WebInterface) fleetProjectToolReport(ctx context.Context, svc *FleetService, r *http.Request) (any, error) {
	project, err := svc.Commander.GetProject(ctx, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	report, err := svc.CheckProjectTools(ctx, project.ID)
	if err != nil {
		return nil, fleetBadRequest(err.Error())
	}
	return nonNilToolReport(report), nil
}

func (wi *WebInterface) fleetTaskToolReport(ctx context.Context, svc *FleetService, r *http.Request) (any, error) {
	task, err := svc.Commander.GetTask(ctx, strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		return nil, err
	}
	report, err := svc.CheckProjectTools(ctx, task.ProjectID)
	if err != nil {
		return nil, fleetBadRequest(err.Error())
	}
	reply := fleetToolsTaskReply{FleetToolReport: nonNilToolReport(report), TaskID: task.ID, VerificationSource: "fleet", Environments: []json.RawMessage{}}
	if ev, ok, err := svc.Store.LastEvent(ctx, task.ID, fleetEventToolsChecked); err == nil && ok {
		var snap FleetToolReport
		if json.Unmarshal(ev.Payload, &snap) == nil {
			snap = nonNilToolReport(snap)
			reply.Snapshot = &snap
		}
	}
	if events, err := svc.Store.ListEvents(ctx, task.ID, 0, 1000); err == nil {
		for _, ev := range events {
			if ev.Type == fleet.EventEnvironment {
				reply.Environments = append(reply.Environments, json.RawMessage(ev.Payload))
			}
		}
	}
	return reply, nil
}

// nonNilToolReport makes empty lists encode as [] so the page need not guard.
func nonNilToolReport(r FleetToolReport) FleetToolReport {
	if r.Tools == nil {
		r.Tools = []FleetToolStatus{}
	}
	if r.Blocking == nil {
		r.Blocking = []string{}
	}
	if r.Warnings == nil {
		r.Warnings = []string{}
	}
	if r.EnvKeys == nil {
		r.EnvKeys = []string{}
	}
	if r.SearchPath == nil {
		r.SearchPath = []string{}
	}
	return r
}

// fleetReadiness is the sandbox check of fleet_readiness.go, in the language
// of the page.
func (wi *WebInterface) fleetReadiness(ctx context.Context, svc *FleetService, r *http.Request) (any, error) {
	report, err := svc.Readiness(ctx)
	if err != nil {
		return nil, err
	}
	messages, err := newBundledI18nManager("zh-TW")
	if err != nil {
		return nil, err
	}
	lang := r.URL.Query().Get("lang")
	report.localize(func(key string) string { return messages.GetMessage(lang, key, nil) })
	return report, nil
}
