package app

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/client"
	"github.com/chimerakang/alice-core/process"
)

func TestGHTokenSourceKeepsTheLastGoodToken(t *testing.T) {
	answers := []struct {
		token string
		err   error
	}{{"first", nil}, {"", errors.New("keychain timed out")}, {"", nil}, {"second", nil}}
	n := 0
	s := &ghTokenSource{read: func(context.Context) (string, error) {
		a := answers[n]
		n++
		return a.token, a.err
	}}
	if s.env() != nil {
		t.Fatalf("env before any read = %v", s.env())
	}
	want := []string{"first", "first", "first", "second"}
	for i, w := range want {
		s.refresh(context.Background())
		if got := s.env(); len(got) != 1 || got[0] != "GH_TOKEN="+w {
			t.Fatalf("after read %d: env = %v, want GH_TOKEN=%s", i+1, got, w)
		}
	}
	var none *ghTokenSource
	if none.env() != nil {
		t.Error("a nil source must add nothing")
	}
}

// The token reaches gh and nothing else: not alice's own environment, and so
// not the environment an agent is started with.
func TestGHTokenReachesOnlyGH(t *testing.T) {
	if os.Getenv(ghTokenEnvName) != "" {
		t.Skip("GH_TOKEN is set in the test environment")
	}
	dir := t.TempDir()
	// A stand-in gh that prints the token it was given.
	script := "#!/bin/sh\necho \"${GH_TOKEN:-none}\"\n"
	if err := os.WriteFile(dir+"/gh", []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := newGHTokenSource()
	source.read = func(context.Context) (string, error) { return "secret-token", nil }
	ghTokens = source
	process.SetBinaryEnv("gh", source.env)
	t.Cleanup(func() { ghTokens = nil; process.SetBinaryEnv("gh", nil) })
	source.refresh(ctx)

	out, err := process.RunOutput(ctx, process.Options{}, "gh", "api", "user")
	if err != nil || strings.TrimSpace(string(out)) != "secret-token" {
		t.Fatalf("gh through alice-core: out = %q, err = %v", out, err)
	}
	out, err = ghOutput(ctx, dir, time.Second*10, "api", "user")
	if err != nil || strings.TrimSpace(string(out)) != "secret-token" {
		t.Fatalf("gh through alice: out = %q, err = %v", out, err)
	}
	out, err = process.RunOutput(ctx, process.Options{}, "sh", "-c", "echo ${GH_TOKEN:-none}")
	if err != nil || strings.TrimSpace(string(out)) != "none" {
		t.Fatalf("another command saw the token: out = %q, err = %v", out, err)
	}
	if os.Getenv(ghTokenEnvName) != "" {
		t.Fatal("the token was put in alice's own environment")
	}
	for _, e := range client.CLIEnv() {
		if strings.HasPrefix(e, ghTokenEnvName+"=") {
			t.Fatal("an agent would be started with the token")
		}
	}
}

func TestGHTokenRefreshEvery(t *testing.T) {
	t.Setenv(ghTokenEnvName, "")
	for _, c := range []struct {
		minutes int
		want    time.Duration
	}{{0, 30 * time.Minute}, {5, 5 * time.Minute}, {-1, 0}} {
		if got := (FleetConfig{GHTokenRefreshMinutes: c.minutes}).ghTokenRefreshEvery(); got != c.want {
			t.Errorf("minutes %d: every = %s, want %s", c.minutes, got, c.want)
		}
	}
	// With GH_TOKEN already given to alice, gh uses that one.
	t.Setenv(ghTokenEnvName, "from-outside")
	if got := (FleetConfig{}).ghTokenRefreshEvery(); got != 0 {
		t.Errorf("GH_TOKEN set outside: every = %s, want off", got)
	}
}
