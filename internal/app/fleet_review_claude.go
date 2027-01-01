package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// claudeFleetReviewer runs a review as a new Claude Code CLI session that
// can only read. It is never resumed from, nor resumes, the implementer's
// session.
type claudeFleetReviewer struct {
	binary func() string
	model  string
}

// fleetReviewAllowedTools are the only tools the reviewer session has.
var fleetReviewAllowedTools = []string{"Read", "Grep", "Glob"}

// fleetReviewDeniedTools are refused outright, whatever settings the
// checkout carries: anything that writes, runs, reaches the network or
// starts other agents, and reading protected files.
func fleetReviewDeniedTools() []string {
	denied := []string{"Bash", "Edit", "Write", "MultiEdit", "NotebookEdit", "WebFetch", "WebSearch", "Task", "Agent", "TodoWrite", "KillShell", "BashOutput"}
	for _, p := range fleetReviewSecretPatterns {
		denied = append(denied, "Read(**/"+p+")", "Grep(**/"+p+")")
	}
	return denied
}

// fleetReviewArgs is the command line of one review session.
func fleetReviewArgs(model string) []string {
	args := []string{
		"-p",
		"--output-format", "json",
		"--permission-mode", "default",
		"--allowedTools", strings.Join(fleetReviewAllowedTools, ","),
		"--disallowedTools", strings.Join(fleetReviewDeniedTools(), ","),
		// No MCP server: none of them is needed to read a diff.
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
	}
	if model = strings.TrimSpace(model); model != "" {
		args = append(args, "--model", model)
	}
	return args
}

// fleetReviewEnv is the reviewer's environment: alice's own, less anything
// that looks like a credential other than the CLI's own login.
func fleetReviewEnv() []string {
	keep := map[string]bool{"ANTHROPIC_API_KEY": true, "CLAUDE_CODE_OAUTH_TOKEN": true, "ANTHROPIC_AUTH_TOKEN": true}
	var out []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		if !keep[upper] && (strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "API_KEY") || strings.Contains(upper, "APIKEY") ||
			strings.HasPrefix(upper, "AWS_") || strings.HasPrefix(upper, "GH_") || strings.HasPrefix(upper, "GITHUB_")) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// claudeReviewOutput is the CLI's JSON result.
type claudeReviewOutput struct {
	Type         string  `json:"type"`
	Subtype      string  `json:"subtype"`
	IsError      bool    `json:"is_error"`
	Result       string  `json:"result"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	Usage        struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
}

func (c *claudeFleetReviewer) Review(ctx context.Context, req fleetReviewRequest) (fleetReviewerResult, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = c.model
	}
	res := fleetReviewerResult{Model: model}
	if strings.TrimSpace(req.Dir) == "" {
		return res, errors.New("no checkout to review")
	}
	cmd := exec.CommandContext(ctx, c.binary(), fleetReviewArgs(model)...)
	cmd.Dir = req.Dir
	cmd.Env = fleetReviewEnv()
	cmd.Stdin = strings.NewReader(req.Prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	// The cost is read even from a failed session: it was spent.
	out, parseErr := parseClaudeReviewOutput(stdout.Bytes())
	res.Text, res.CostUSD, res.InputTokens, res.OutputTokens = out.Result, out.TotalCostUSD, out.Usage.InputTokens, out.Usage.OutputTokens
	switch {
	case ctx.Err() != nil:
		return res, ctx.Err()
	case runErr != nil:
		return res, fmt.Errorf("%v: %s", runErr, fleetTailString(strings.TrimSpace(stderr.String()), 2000))
	case parseErr != nil:
		return res, parseErr
	case out.IsError:
		return res, fmt.Errorf("reviewer session ended with an error (%s)", out.Subtype)
	}
	return res, nil
}

// parseClaudeReviewOutput reads the CLI's JSON result, which is the last
// JSON object of its output.
func parseClaudeReviewOutput(raw []byte) (claudeReviewOutput, error) {
	var out claudeReviewOutput
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return out, errors.New("reviewer printed nothing")
	}
	if err := json.Unmarshal(trimmed, &out); err == nil {
		return out, nil
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if err := json.Unmarshal(bytes.TrimSpace(lines[i]), &out); err == nil && out.Type == "result" {
			return out, nil
		}
	}
	return out, errors.New("reviewer output is not the CLI's JSON result")
}

func fleetTailString(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
