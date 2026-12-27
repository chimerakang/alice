package app

import (
	"context"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chimerakang/alice-core/process"
)

// defaultGHTokenRefreshMinutes is how often the gh token is read again when
// fleet.gh_token_refresh_minutes is not set.
const defaultGHTokenRefreshMinutes = 30

// ghTokenEnvName is the variable gh takes a token from instead of looking in
// the keychain.
const ghTokenEnvName = "GH_TOKEN"

// ghTokenReadTimeout bounds one `gh auth token` call.
const ghTokenReadTimeout = 30 * time.Second

// ghTokenSource hands gh its token through the environment.
//
// Without it every gh call reads the token from the macOS keychain. On a
// busy host that read can time out; gh then sends the request with no token,
// and GitHub answers 404 for a private repository as if it did not exist.
// Reading the token once and passing it on removes the keychain from each
// call.
//
// The token is kept in memory only and given to gh alone: it is not put in
// alice's own environment, so the agents alice starts do not inherit it.
type ghTokenSource struct {
	mu    sync.RWMutex
	token string
	// read returns the current token; it is `gh auth token` outside tests.
	read func(ctx context.Context) (string, error)
}

// ghTokens is the source every gh call in this process uses, or nil when the
// feature is off.
var ghTokens *ghTokenSource

func newGHTokenSource() *ghTokenSource {
	return &ghTokenSource{read: readGHToken}
}

// readGHToken asks gh for the token of the account it is logged in to. The
// output is the secret itself, so it is never logged.
func readGHToken(ctx context.Context) (string, error) {
	out, err := process.RunOutput(ctx, process.Options{
		// Explicit, so this call never carries an older token and always
		// reads what gh has stored now.
		Env:       environWithout(ghTokenEnvName),
		Timeout:   ghTokenReadTimeout,
		LogPrefix: "gh.token",
		LogLabel:  "gh auth token",
	}, "gh", "auth", "token")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func environWithout(name string) []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, name+"=") {
			env = append(env, e)
		}
	}
	return env
}

// refresh reads the token again. A failed or empty read keeps the token
// already held: the keychain is the thing that fails under load.
func (s *ghTokenSource) refresh(ctx context.Context) bool {
	token, err := s.read(ctx)
	if err != nil || token == "" {
		if err != nil {
			log.Printf("[gh.token] could not read the gh token, keeping the one in use: %v", err)
		}
		return false
	}
	s.mu.Lock()
	s.token = token
	s.mu.Unlock()
	return true
}

// env is what a gh command gets on top of the inherited environment.
func (s *ghTokenSource) env() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.token == "" {
		return nil
	}
	return []string{ghTokenEnvName + "=" + s.token}
}

// run reads the token and keeps it fresh until ctx ends. The first read is
// retried sooner than the rest: until it succeeds gh still uses the keychain.
func (s *ghTokenSource) run(ctx context.Context, every time.Duration) {
	const firstRetry = time.Minute
	wait := every
	if !s.refresh(ctx) {
		wait = firstRetry
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = every
		if !s.refresh(ctx) && s.env() == nil {
			wait = firstRetry
		}
	}
}

// ghTokenRefreshEvery is the refresh interval, or zero when the feature is
// off: fleet.gh_token_refresh_minutes is negative, or alice was started with
// GH_TOKEN already set, in which case gh uses that and nothing is needed.
func (c FleetConfig) ghTokenRefreshEvery() time.Duration {
	minutes := c.GHTokenRefreshMinutes
	if minutes == 0 {
		minutes = defaultGHTokenRefreshMinutes
	}
	if minutes < 0 || os.Getenv(ghTokenEnvName) != "" {
		return 0
	}
	return time.Duration(minutes) * time.Minute
}

// startGHTokens gives every gh command the token from now on.
func startGHTokens(ctx context.Context, every time.Duration) *ghTokenSource {
	source := newGHTokenSource()
	ghTokens = source
	process.SetBinaryEnv("gh", source.env)
	go source.run(ctx, every)
	return source
}
