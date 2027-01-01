// Command alice-mcp is a local stdio MCP server for Alice's Fleet. It talks
// to a running Alice over its REST API; see docs/FLEET_MCP.md.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"claude-tg-agent/internal/fleetmcp"
)

func main() {
	base := strings.TrimSpace(os.Getenv("ALICE_URL"))
	if base == "" {
		base = "http://127.0.0.1:8082"
	}
	cfg := fleetmcp.Config{
		BaseURL:    base,
		Token:      os.Getenv("ALICE_API_TOKEN"),
		AllowWrite: os.Getenv("ALICE_MCP_ALLOW_WRITE") == "1",
		// stdout carries the protocol, so diagnostics go to stderr.
		Log: log.New(os.Stderr, "alice-mcp: ", log.LstdFlags),
	}
	if v := os.Getenv("ALICE_MCP_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			fmt.Fprintln(os.Stderr, "alice-mcp: ALICE_MCP_TIMEOUT must be a duration such as 90s")
			os.Exit(2)
		}
		cfg.Timeout = d
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := fleetmcp.New(cfg).Serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "alice-mcp:", err)
		os.Exit(1)
	}
}
