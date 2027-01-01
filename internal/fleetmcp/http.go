package fleetmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var bearerPattern = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]{6,}`)

type apiResult struct {
	Status int
	Body   any // decoded JSON, or a string when the body was not JSON
}

// apiError is a failed call, already safe to show.
type apiError struct {
	Code    string
	Message string
	Extra   map[string]any
}

func (e *apiError) Error() string { return e.Message }

// doAPI makes exactly one request. It never retries: a command that timed
// out may still have been carried out, and repeating it could dispatch twice.
func (s *Server) doAPI(ctx context.Context, method, path string, body any, command bool, timeout time.Duration) (*apiResult, *apiError) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, &apiError{Code: "invalid", Message: "could not encode the request"}
		}
		reader = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, s.cfg.BaseURL+path, reader)
	if err != nil {
		return nil, &apiError{Code: "internal", Message: "could not build the request"}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	// Queries need it too once Alice's dashboard login is on.
	if s.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.Token)
	}
	resp, err := s.cfg.HTTP.Do(req)
	if err != nil {
		unknown := ""
		if command {
			unknown = " The command may or may not have been carried out: check the task list before repeating it. It was not retried."
		}
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return nil, &apiError{Code: "timeout", Message: "Alice did not answer within " + timeout.String() + "." + unknown, Extra: map[string]any{"outcome_unknown": command}}
		}
		return nil, &apiError{Code: "unreachable", Message: "could not reach Alice at the configured address (is the bot running, and is ALICE_URL right?)." + unknown, Extra: map[string]any{"outcome_unknown": command}}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return nil, &apiError{Code: "unreachable", Message: "the response from Alice was cut off.", Extra: map[string]any{"outcome_unknown": command}}
	}
	if len(raw) > maxResponseSize {
		return nil, &apiError{Code: "too_large", Message: "the response is too large; narrow the query"}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		decoded = strings.TrimSpace(string(raw))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return &apiResult{Status: resp.StatusCode, Body: decoded}, nil
	}
	apiErr := &apiError{Code: "http_" + http.StatusText(resp.StatusCode), Message: http.StatusText(resp.StatusCode), Extra: map[string]any{"http_status": resp.StatusCode}}
	if m, ok := decoded.(map[string]any); ok {
		if c, ok := m["code"].(string); ok && c != "" {
			apiErr.Code = c
		}
		if msg, ok := m["error"].(string); ok && msg != "" {
			apiErr.Message = msg
		}
		if b, ok := m["blocked"]; ok && b != nil {
			apiErr.Extra["blocked"] = b
		}
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		apiErr.Code = "unauthorized"
		apiErr.Message = "Alice rejected the API token. Set ALICE_API_TOKEN in the MCP server's environment to the bot's token."
	case http.StatusServiceUnavailable:
		if apiErr.Code == "disabled" {
			apiErr.Message = "the Fleet is not enabled in Alice."
		}
	case http.StatusGatewayTimeout:
		if command {
			apiErr.Extra["outcome_unknown"] = true
			apiErr.Message += " The command may have been partly carried out; it was not retried."
		}
	}
	return nil, apiErr
}
