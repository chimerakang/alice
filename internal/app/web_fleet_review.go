package app

import (
	"context"
	"encoding/json"
	"net/http"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// registerFleetReviewRoutes adds the routes of the independent AI review:
//
//	GET /api/fleet/tasks/{id}/reviews   the task's rounds, spend and result
//	PUT /api/fleet/projects/{id}/review {"enabled": true|false}
func (wi *WebInterface) registerFleetReviewRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/fleet/tasks/{id}/reviews", wi.fleetHandler(false, wi.fleetTaskReviews))
	mux.HandleFunc("PUT /api/fleet/projects/{id}/review", wi.fleetHandler(true, wi.fleetSetProjectReview))
}

func (wi *WebInterface) fleetTaskReviews(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	view, err := svc.ReviewView(ctx, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return fleetStructOf(view)
}

func (wi *WebInterface) fleetSetProjectReview(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	var body structpb.Struct
	if err := readFleetBody(r, &body); err != nil {
		return nil, err
	}
	enabled, ok := body.GetFields()["enabled"]
	if _, isBool := enabled.GetKind().(*structpb.Value_BoolValue); !ok || !isBool || len(body.GetFields()) != 1 {
		return nil, fleetBadRequest(`body must be {"enabled": true} or {"enabled": false}`)
	}
	p, err := svc.SetProjectReview(ctx, wi.fleetWebActor(), r.PathValue("id"), enabled.GetBoolValue())
	if err != nil {
		return nil, err
	}
	return structpb.NewStruct(map[string]any{"project_id": p.ID, "enabled": fleetReviewEnabled(p)})
}

// fleetStructOf turns a JSON-tagged value into a response message.
func fleetStructOf(v any) (proto.Message, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return structpb.NewStruct(m)
}
