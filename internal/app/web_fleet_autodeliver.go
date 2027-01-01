package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/chimerakang/alice-core/fleet"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// Automatic delivery over HTTP (#241):
//
//	GET  /api/fleet/tasks/{id}/auto-delivery         where a task stands, why it stopped, how to take over
//	POST /api/fleet/tasks/{id}/auto-delivery/run     take one step now (single-task entry)
//	POST /api/fleet/tasks/{id}/auto-delivery/reset   send a stopped delivery round again
//	POST /api/fleet/batches/{id}/auto-delivery       take one step for every task of a milestone batch
//	PUT  /api/fleet/projects/{id}/auto-delivery      opt a project in or out
func (wi *WebInterface) registerFleetAutoDeliveryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/fleet/tasks/{id}/auto-delivery", wi.fleetHandler(false, wi.fleetAutoDeliveryGet))
	mux.HandleFunc("POST /api/fleet/tasks/{id}/auto-delivery/{op}", wi.fleetHandlerWithin(true, fleetIssueSyncTimeout*3, wi.fleetAutoDeliveryOp))
	mux.HandleFunc("POST /api/fleet/batches/{id}/auto-delivery", wi.fleetHandlerWithin(true, fleetIssueSyncTimeout*10, wi.fleetAutoDeliveryBatch))
	mux.HandleFunc("PUT /api/fleet/projects/{id}/auto-delivery", wi.fleetHandler(true, wi.fleetAutoDeliveryProject))
}

// autoDeliveryView is a record as the dashboard shows it, with the reason and
// the way to take over worded in each language.
func autoDeliveryView(svc *FleetService, rec autoDeliveryRecord, found bool) (*structpb.Struct, error) {
	out := map[string]any{"enabled": svc.Config.AutoDelivery.Enabled, "found": found}
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	out["record"] = fields
	code := rec.Code
	if !found {
		code = ""
	}
	if code != "" {
		messages, handoff := map[string]any{}, map[string]any{}
		for _, lang := range []string{"zh-TW", "en"} {
			loc := issueLocalizerFor(nil, lang)
			messages[lang] = loc("fleet_auto_block_"+code, map[string]string{"detail": rec.Detail})
			handoff[lang] = loc("fleet_auto_handoff_"+code, nil)
		}
		out["message"], out["handoff"] = messages, handoff
	}
	return structpb.NewStruct(out)
}

func (wi *WebInterface) fleetAutoDeliveryGet(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	id := r.PathValue("id")
	if _, err := svc.Store.GetTask(ctx, id); err != nil {
		return nil, err
	}
	rec, found, err := svc.AutoDelivery.Record(ctx, id)
	if err != nil {
		return nil, err
	}
	return autoDeliveryView(svc, rec, found)
}

func (wi *WebInterface) fleetAutoDeliveryOp(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	id := r.PathValue("id")
	if _, err := svc.Store.GetTask(ctx, id); err != nil {
		return nil, err
	}
	var (
		rec autoDeliveryRecord
		err error
	)
	switch r.PathValue("op") {
	case "run":
		rec, err = svc.AutoDelivery.Step(ctx, id, svc.AutoDelivery.entryFor(ctx, id))
	case "reset":
		_, _ = svc.Store.AppendEvent(ctx, id, fleetEventAutoDelivery, map[string]any{"reset_by": wi.fleetWebActor().ID})
		rec, err = svc.AutoDelivery.Reset(ctx, id)
	default:
		return nil, fleetBadRequest("unknown operation " + r.PathValue("op"))
	}
	if err != nil {
		return nil, err
	}
	return autoDeliveryView(svc, rec, true)
}

func (wi *WebInterface) fleetAutoDeliveryBatch(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	recs, err := svc.AutoDelivery.StepBatch(ctx, r.PathValue("id"))
	if err != nil {
		if err == errBatchNotFound {
			return nil, fleet.ErrTaskNotFound
		}
		return nil, err
	}
	items := make([]any, 0, len(recs))
	for _, rec := range recs {
		v, err := autoDeliveryView(svc, rec, true)
		if err != nil {
			return nil, err
		}
		items = append(items, v.AsMap())
	}
	return structpb.NewStruct(map[string]any{"batch_id": r.PathValue("id"), "tasks": items})
}

type autoDeliveryProjectRequest struct {
	// Mode is "auto", "manual" or "off".
	Mode           string `json:"mode"`
	Branch         string `json:"branch"`
	RequiredChecks string `json:"required_checks"`
	BlockedPaths   string `json:"blocked_paths"`
}

// fleetAutoDeliveryProject sets a project's automatic delivery bindings. The
// branch must be named and exist; the change goes to the audit log.
func (wi *WebInterface) fleetAutoDeliveryProject(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	var req autoDeliveryProjectRequest
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, fleetWebMaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, fleetBadRequest("invalid body: " + err.Error())
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	branch := strings.TrimSpace(req.Branch)
	switch mode {
	case autoDeliveryModeAuto, autoDeliveryModeManual:
		if branch == "" {
			return nil, fleetBadRequest("branch is required: automatic delivery needs an explicitly chosen target branch")
		}
	case "off", "":
		mode = ""
	default:
		return nil, fleetBadRequest("mode must be auto, manual or off")
	}
	id := r.PathValue("id")
	project, err := svc.Store.GetProject(ctx, id)
	if err != nil {
		return nil, err
	}
	if mode != "" {
		if _, err := (execAutoGit{}).ResolveRef(ctx, project.RepoPath, "refs/remotes/"+project.Remote+"/"+branch); err != nil {
			if _, err := (execAutoGit{}).ResolveRef(ctx, project.RepoPath, "refs/heads/"+branch); err != nil {
				return nil, fleetBadRequest("branch " + branch + " does not exist in the repository")
			}
		}
	}
	project, err = svc.Commander.UpdateProject(ctx, wi.fleetWebActor(), id, "auto delivery: "+firstNonEmpty(mode, "off")+" "+branch,
		func(p *fleet.Project) error {
			if p.Bindings == nil {
				p.Bindings = map[string]string{}
			}
			set := func(key, value string) {
				if value = strings.TrimSpace(value); value == "" {
					delete(p.Bindings, key)
				} else {
					p.Bindings[key] = value
				}
			}
			set(FleetProjectBindingAutoDelivery, mode)
			set(FleetProjectBindingAutoDeliveryBranch, branch)
			set(FleetProjectBindingAutoDeliveryChecks, req.RequiredChecks)
			set(FleetProjectBindingAutoDeliveryBlockedPaths, req.BlockedPaths)
			return nil
		})
	if err != nil {
		return nil, err
	}
	return structpb.NewStruct(map[string]any{
		"project_id":      project.ID,
		"mode":            firstNonEmpty(project.Bindings[FleetProjectBindingAutoDelivery], "off"),
		"branch":          project.Bindings[FleetProjectBindingAutoDeliveryBranch],
		"required_checks": project.Bindings[FleetProjectBindingAutoDeliveryChecks],
		"blocked_paths":   project.Bindings[FleetProjectBindingAutoDeliveryBlockedPaths],
		"fleet_enabled":   svc.Config.AutoDelivery.Enabled,
	})
}
