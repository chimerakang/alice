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
//	PUT /api/fleet/projects/{id}/review {"enabled": true|false, "read_paths": ["/abs/dir"]}
//
// read_paths is optional; leaving it out keeps the project's list.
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
	const usage = `body must be {"enabled": true|false} with an optional "read_paths" list of directories`
	var (
		enabled   *bool
		readPaths *[]string
	)
	for name, value := range body.GetFields() {
		switch v := value.AsInterface().(type) {
		case bool:
			if name != "enabled" {
				return nil, fleetBadRequest(usage)
			}
			enabled = &v
		case []any:
			if name != "read_paths" {
				return nil, fleetBadRequest(usage)
			}
			paths := []string{}
			for _, item := range v {
				p, ok := item.(string)
				if !ok {
					return nil, fleetBadRequest(usage)
				}
				if _, err := fleetReviewResolveReadPath(p); err != nil {
					return nil, fleetBadRequest(err.Error())
				}
				paths = append(paths, p)
			}
			readPaths = &paths
		default:
			return nil, fleetBadRequest(usage)
		}
	}
	if enabled == nil {
		return nil, fleetBadRequest(usage)
	}
	p, err := svc.SetProjectReview(ctx, wi.fleetWebActor(), r.PathValue("id"), *enabled, readPaths)
	if err != nil {
		return nil, err
	}
	return fleetStructOf(map[string]any{"project_id": p.ID, "enabled": fleetReviewEnabled(p), "read_paths": fleetReviewReadPathList(p)})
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
