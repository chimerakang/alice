// Package fleetmcp is a local stdio MCP server in front of Alice's Fleet REST
// API (/api/fleet/*). It keeps no state and runs no scheduler: every tool is
// one HTTP call (or a read followed by one call), so the dashboard and MCP
// clients always see the same Fleet.
package fleetmcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Config is how the server reaches Fleet and what it may do.
type Config struct {
	BaseURL    string        // Alice web address, e.g. http://127.0.0.1:8082
	Token      string        // Bearer token for commands; from the environment only
	AllowWrite bool          // without it every mutating tool is refused
	Timeout    time.Duration // per request; verification gets VerifyTimeout
	VerifyTime time.Duration
	HTTP       *http.Client
	Log        *log.Logger // diagnostics, always redacted
}

const (
	defaultTimeout  = 100 * time.Second
	defaultVerify   = 11 * time.Minute
	maxResponseSize = 8 << 20
	maxTextSize     = 256 << 10
	protocolLatest  = "2025-06-18"
)

var supportedProtocols = map[string]bool{"2024-11-05": true, "2025-03-26": true, "2025-06-18": true}

// Server speaks newline-delimited JSON-RPC 2.0.
type Server struct {
	cfg    Config
	tools  []tool
	byName map[string]*tool
	mu     sync.Mutex // serialises writes to the output
}

// New builds a server.
func New(cfg Config) *Server {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.VerifyTime <= 0 {
		cfg.VerifyTime = defaultVerify
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{}
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	s := &Server{cfg: cfg, tools: buildTools(), byName: map[string]*tool{}}
	for i := range s.tools {
		s.byName[s.tools[i].Name] = &s.tools[i]
	}
	return s
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve reads requests from in until it ends or ctx is cancelled.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	reader := bufio.NewReaderSize(in, 1<<20)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			s.handleLine(ctx, bytes.TrimSpace(line), out)
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (s *Server) handleLine(ctx context.Context, line []byte, out io.Writer) {
	var req rpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.write(out, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}})
		return
	}
	isNotification := len(req.ID) == 0
	result, rerr := s.dispatch(ctx, req)
	if isNotification {
		return
	}
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	if rerr != nil {
		resp.Error = rerr
	} else {
		resp.Result = result
	}
	s.write(out, resp)
}

func (s *Server) write(out io.Writer, resp rpcResponse) {
	body, err := json.Marshal(resp)
	if err != nil {
		body = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal error"}}`)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = out.Write(append(body, '\n'))
}

func (s *Server) dispatch(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := protocolLatest
		if supportedProtocols[p.ProtocolVersion] {
			version = p.ProtocolVersion
		}
		mode := "read-only"
		if s.cfg.AllowWrite {
			mode = "read-write (confirmation required for approvals and outward writes)"
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "alice-fleet", "version": "1.0.0"},
			"instructions":    "Alice Fleet MCP server, mode: " + mode + ". Queries are always available. Mutating tools need the server started with ALICE_MCP_ALLOW_WRITE=1; approvals, merges, project registration, epics and issue creation also need confirm=true.",
		}, nil
	case "notifications/initialized", "notifications/cancelled":
		return nil, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			list = append(list, t.describe())
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return nil, &rpcError{-32602, "invalid params: name is required"}
		}
		t, ok := s.byName[p.Name]
		if !ok {
			return nil, &rpcError{-32602, "unknown tool " + p.Name}
		}
		return s.call(ctx, t, p.Arguments), nil
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

// toolResult is an MCP CallToolResult.
func (s *Server) toolResult(payload any, isError bool) map[string]any {
	structured, ok := payload.(map[string]any)
	if !ok {
		structured = map[string]any{"result": payload}
	}
	raw, _ := json.MarshalIndent(structured, "", "  ")
	text := s.redact(string(raw))
	if len(text) > maxTextSize {
		text = text[:maxTextSize] + "\n…[truncated; use narrower queries]"
		structured = map[string]any{"truncated": true, "note": "output exceeded the size limit; see text for the first part"}
	} else {
		var clean map[string]any
		if json.Unmarshal([]byte(text), &clean) == nil {
			structured = clean
		}
	}
	res := map[string]any{
		"content":           []map[string]any{{"type": "text", "text": text}},
		"structuredContent": structured,
	}
	if isError {
		res["isError"] = true
	}
	return res
}

func (s *Server) failure(code, message string, extra map[string]any) map[string]any {
	body := map[string]any{"ok": false, "error": message, "code": code}
	for k, v := range extra {
		body[k] = v
	}
	return s.toolResult(body, true)
}

// redact removes the token, and anything shaped like a bearer credential,
// from text that leaves the process.
func (s *Server) redact(text string) string {
	if t := s.cfg.Token; t != "" {
		text = strings.ReplaceAll(text, t, "[REDACTED]")
		if q := url.QueryEscape(t); q != t {
			text = strings.ReplaceAll(text, q, "[REDACTED]")
		}
		if j, err := json.Marshal(t); err == nil && len(j) > 2 {
			text = strings.ReplaceAll(text, string(j[1:len(j)-1]), "[REDACTED]")
		}
	}
	return bearerPattern.ReplaceAllString(text, "Bearer [REDACTED]")
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Log != nil {
		s.cfg.Log.Print(s.redact(fmt.Sprintf(format, args...)))
	}
}
