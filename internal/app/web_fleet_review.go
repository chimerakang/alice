package app

import (
	"context"
	"encoding/json"
	"math"
	"net/http"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// registerFleetReviewRoutes adds the routes of the independent AI review:
//
//	GET /api/fleet/tasks/{id}/reviews   the task's rounds, spend and result
//	GET /api/fleet/projects/{id}/review the project's settings, with or without tasks
//	PUT /api/fleet/projects/{id}/review {"enabled": true|false, "max_rounds": n|null, "budget_usd": x|null, "read_paths": ["/abs/dir"]|null}
//
// A PUT changes only the fields it holds.
func (wi *WebInterface) registerFleetReviewRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/fleet/tasks/{id}/reviews", wi.fleetHandler(false, wi.fleetTaskReviews))
	mux.HandleFunc("GET /api/fleet/projects/{id}/review", wi.fleetHandler(false, wi.fleetGetProjectReview))
	mux.HandleFunc("PUT /api/fleet/projects/{id}/review", wi.fleetHandler(true, wi.fleetSetProjectReview))
}

func (wi *WebInterface) fleetTaskReviews(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	view, err := svc.ReviewView(ctx, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return fleetStructOf(view)
}

func (wi *WebInterface) fleetGetProjectReview(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	view, err := svc.ProjectReviewSettings(ctx, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	return fleetStructOf(view)
}

// fleetSetProjectReview changes the fields sent and leaves the others.
func (wi *WebInterface) fleetSetProjectReview(ctx context.Context, svc *FleetService, r *http.Request) (proto.Message, error) {
	var body structpb.Struct
	if err := readFleetBody(r, &body); err != nil {
		return nil, err
	}
	change, err := parseFleetReviewChange(&body)
	if err != nil {
		return nil, err
	}
	view, err := svc.SetProjectReviewSettings(ctx, wi.fleetWebActor(), r.PathValue("id"), change)
	if err != nil {
		return nil, err
	}
	return fleetStructOf(view)
}

// parseFleetReviewChange reads a PUT body. Only the types are checked here;
// SetProjectReviewSettings checks the values.
func parseFleetReviewChange(body *structpb.Struct) (fleetReviewChange, error) {
	var change fleetReviewChange
	if len(body.GetFields()) == 0 {
		return change, fleetBadRequest("body must set at least one of enabled, max_rounds, budget_usd and read_paths")
	}
	for name, value := range body.GetFields() {
		_, isNull := value.GetKind().(*structpb.Value_NullValue)
		_, isNumber := value.GetKind().(*structpb.Value_NumberValue)
		n := value.GetNumberValue()
		switch name {
		case "enabled":
			b, ok := value.GetKind().(*structpb.Value_BoolValue)
			if !ok {
				return change, fleetBadRequest("enabled must be true or false")
			}
			change.Enabled = &b.BoolValue
		case "max_rounds":
			// The range is checked before converting: a float outside int's
			// range has no defined conversion.
			if !isNull && (!isNumber || n != math.Trunc(n) || n < 1 || n > math.MaxInt32) {
				return change, errFleetReviewMaxRounds
			}
			change.SetMaxRounds, change.MaxRounds = true, nil
			if !isNull {
				rounds := int(n)
				change.MaxRounds = &rounds
			}
		case "budget_usd":
			if !isNull && !isNumber {
				return change, errFleetReviewBudget
			}
			change.SetBudgetUSD, change.BudgetUSD = true, nil
			if !isNull {
				change.BudgetUSD = &n
			}
		case "read_paths":
			_, isList := value.GetKind().(*structpb.Value_ListValue)
			if !isNull && !isList {
				return change, errFleetReviewReadPaths
			}
			paths := []string{}
			for _, item := range value.GetListValue().GetValues() {
				dir, ok := item.GetKind().(*structpb.Value_StringValue)
				if !ok {
					return change, errFleetReviewReadPaths
				}
				paths = append(paths, dir.StringValue)
			}
			change.ReadPaths = &paths
		default:
			return change, fleetBadRequest("unknown field " + name)
		}
	}
	return change, nil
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
