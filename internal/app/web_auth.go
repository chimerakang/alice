package app

// Dashboard login (#314): one owner account, server-side sessions and a limit
// on failed logins. The HTTP side is in web_auth_http.go.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// WebAuthConfig is the "web_auth" block of the configuration. Environment
// variables (ALICE_WEB_*) override the file. Login is on when an account is
// configured, and off when none is.
type WebAuthConfig struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"` // bcrypt, from `alice hash-password`
	// Password is read only to refuse it: a plain-text password is never
	// accepted.
	Password string `json:"password,omitempty"`

	SessionIdleMinutes  int `json:"session_idle_minutes"`
	SessionMaxHours     int `json:"session_max_hours"`
	MaxLoginFailures    int `json:"max_login_failures"`
	LoginLockoutMinutes int `json:"login_lockout_minutes"`

	// TrustedProxies are the addresses (IP or CIDR) whose X-Forwarded-For is
	// believed when counting failed logins. Empty trusts none.
	TrustedProxies []string `json:"trusted_proxies"`
	// AllowedOrigins are origins accepted besides the request's own Host, for
	// a proxy that does not pass the Host header through.
	AllowedOrigins []string `json:"allowed_origins"`
}

func defaultWebAuthConfig() WebAuthConfig {
	return WebAuthConfig{
		SessionIdleMinutes:  12 * 60,
		SessionMaxHours:     7 * 24,
		MaxLoginFailures:    5,
		LoginLockoutMinutes: 15,
	}
}

// applyEnv overrides the file's settings. A number that does not parse becomes
// -1, which newWebAuth refuses, so a typo is not silently ignored.
func (c *WebAuthConfig) applyEnv() {
	str := func(name string, dst *string) {
		if v := os.Getenv(name); v != "" {
			*dst = v
		}
	}
	num := func(name string, dst *int) {
		if v := os.Getenv(name); v != "" {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				n = -1
			}
			*dst = n
		}
	}
	list := func(name string, dst *[]string) {
		if v := os.Getenv(name); v != "" {
			*dst = strings.Split(v, ",")
		}
	}
	str("ALICE_WEB_USERNAME", &c.Username)
	str("ALICE_WEB_PASSWORD_HASH", &c.PasswordHash)
	str("ALICE_WEB_PASSWORD", &c.Password)
	num("ALICE_WEB_SESSION_IDLE_MINUTES", &c.SessionIdleMinutes)
	num("ALICE_WEB_SESSION_MAX_HOURS", &c.SessionMaxHours)
	num("ALICE_WEB_MAX_LOGIN_FAILURES", &c.MaxLoginFailures)
	num("ALICE_WEB_LOGIN_LOCKOUT_MINUTES", &c.LoginLockoutMinutes)
	list("ALICE_WEB_TRUSTED_PROXIES", &c.TrustedProxies)
	list("ALICE_WEB_ALLOWED_ORIGINS", &c.AllowedOrigins)
}

// scrubWebAuthEnv removes the account from this process's environment, so the
// agents and tools Alice starts do not inherit it.
func scrubWebAuthEnv() {
	_ = os.Unsetenv("ALICE_WEB_PASSWORD_HASH")
	_ = os.Unsetenv("ALICE_WEB_PASSWORD")
}

var bcryptHashPattern = regexp.MustCompile(`^\$2[aby]\$(0[4-9]|[12][0-9]|3[01])\$[./A-Za-z0-9]{53}$`)

// bcrypt ignores everything past this many bytes, so longer input is refused.
const maxPasswordBytes = 72

// webAuth holds the account, the live sessions and the failed-login counts.
// Sessions are kept in memory only: restarting Alice signs everyone out.
type webAuth struct {
	userSum [sha256.Size]byte
	name    string
	hash    []byte

	idle, maxAge, lockout time.Duration
	maxFailures           int

	trustedProxies []*net.IPNet
	allowedOrigins map[string]bool

	now func() time.Time

	mu       sync.Mutex
	sessions map[[sha256.Size]byte]*webSession // keyed by the ID's digest
	attempts map[string]*loginAttempts         // keyed by source address
}

type webSession struct {
	created  time.Time
	lastSeen time.Time
	ended    chan struct{} // closed when the session is revoked or expires
}

type loginAttempts struct {
	count int
	since time.Time // start of the counting window, or of the lockout
}

// newWebAuth builds the login from its settings. It returns nil and no error
// when no account is configured, and an error when the settings are
// incomplete or wrong: the caller must then not serve anything unprotected.
// Errors never contain the configured values.
func newWebAuth(c WebAuthConfig) (*webAuth, error) {
	user, hash := strings.TrimSpace(c.Username), strings.TrimSpace(c.PasswordHash)
	if c.Password != "" {
		return nil, errors.New("a plain-text password is not accepted: remove web_auth.password / ALICE_WEB_PASSWORD and set a hash from `alice hash-password`")
	}
	switch {
	case user == "" && hash == "":
		return nil, nil
	case user == "":
		return nil, errors.New("a password hash is set but the username is missing (ALICE_WEB_USERNAME or web_auth.username)")
	case hash == "":
		return nil, errors.New("a username is set but the password hash is missing (ALICE_WEB_PASSWORD_HASH or web_auth.password_hash)")
	case !bcryptHashPattern.MatchString(hash):
		return nil, errors.New("the password hash is not a bcrypt hash; make one with `alice hash-password` (in a shell or .env file, quote it with single quotes)")
	}
	for name, v := range map[string]int{
		"session_idle_minutes":  c.SessionIdleMinutes,
		"session_max_hours":     c.SessionMaxHours,
		"max_login_failures":    c.MaxLoginFailures,
		"login_lockout_minutes": c.LoginLockoutMinutes,
	} {
		if v <= 0 {
			return nil, fmt.Errorf("web_auth.%s must be a positive whole number", name)
		}
	}
	a := &webAuth{
		userSum:        sha256.Sum256([]byte(user)),
		name:           user,
		hash:           []byte(hash),
		idle:           time.Duration(c.SessionIdleMinutes) * time.Minute,
		maxAge:         time.Duration(c.SessionMaxHours) * time.Hour,
		lockout:        time.Duration(c.LoginLockoutMinutes) * time.Minute,
		maxFailures:    c.MaxLoginFailures,
		allowedOrigins: map[string]bool{},
		now:            time.Now,
		sessions:       map[[sha256.Size]byte]*webSession{},
		attempts:       map[string]*loginAttempts{},
	}
	for _, raw := range c.TrustedProxies {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if ip := net.ParseIP(raw); ip != nil {
			bits := 128
			if ip.To4() != nil {
				bits = 32
			}
			raw = fmt.Sprintf("%s/%d", raw, bits)
		}
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			return nil, errors.New("web_auth.trusted_proxies holds a value that is not an IP address or CIDR range")
		}
		a.trustedProxies = append(a.trustedProxies, network)
	}
	for _, raw := range c.AllowedOrigins {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		origin, ok := normalizeOrigin(raw)
		if !ok {
			return nil, errors.New("web_auth.allowed_origins holds a value that is not an origin such as https://alice.example.com")
		}
		a.allowedOrigins[origin] = true
	}
	return a, nil
}

// checkPassword compares both the username and the password, doing the same
// work whether or not the username is right.
func (a *webAuth) checkPassword(username, password string) bool {
	sum := sha256.Sum256([]byte(username))
	userOK := subtle.ConstantTimeCompare(sum[:], a.userSum[:]) == 1
	tooLong := len(password) > maxPasswordBytes
	if tooLong {
		password = password[:maxPasswordBytes]
	}
	passOK := bcrypt.CompareHashAndPassword(a.hash, []byte(password)) == nil
	return userOK && passOK && !tooLong
}

// beginAttempt counts a login attempt before the password is checked, so that
// parallel requests cannot all slip under the limit. When the source is locked
// out it returns how long for.
func (a *webAuth) beginAttempt(source string) (wait time.Duration, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for key, at := range a.attempts {
		if now.Sub(at.since) >= a.lockout {
			delete(a.attempts, key)
		}
	}
	at := a.attempts[source]
	if at == nil {
		at = &loginAttempts{since: now}
		a.attempts[source] = at
	}
	if at.count >= a.maxFailures {
		return a.lockout - now.Sub(at.since), false
	}
	at.count++
	if at.count == a.maxFailures {
		at.since = now // the lockout runs from the last failure
	}
	return 0, true
}

func (a *webAuth) loginSucceeded(source string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.attempts, source)
}

// sourceIP is the address failed logins are counted against. X-Forwarded-For
// is read only when the connection comes from a trusted proxy, and then from
// the right: everything left of the last untrusted address is the client's
// own claim.
func (a *webAuth) sourceIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !a.trusted(host) {
		return host
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		ip := net.ParseIP(strings.TrimSpace(hops[i]))
		if ip == nil {
			break
		}
		host = ip.String()
		if !a.trusted(host) {
			break
		}
	}
	return host
}

func (a *webAuth) trusted(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, network := range a.trustedProxies {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// newSession starts a session and returns its ID, which exists nowhere but in
// the owner's cookie.
func (a *webAuth) newSession() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id := base64.RawURLEncoding.EncodeToString(raw)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for key, s := range a.sessions {
		if !now.Before(a.deadline(s)) {
			a.endLocked(key)
		}
	}
	a.sessions[sha256.Sum256([]byte(id))] = &webSession{created: now, lastSeen: now, ended: make(chan struct{})}
	return id, nil
}

// session returns the live session with this ID, or nil. With touch the
// request counts as activity and restarts the idle time.
func (a *webAuth) session(id string, touch bool) *webSession {
	if id == "" {
		return nil
	}
	key := sha256.Sum256([]byte(id))
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[key]
	if s == nil {
		return nil
	}
	now := a.now()
	if !now.Before(a.deadline(s)) {
		a.endLocked(key)
		return nil
	}
	if touch {
		s.lastSeen = now
	}
	return s
}

func (a *webAuth) revoke(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.endLocked(sha256.Sum256([]byte(id)))
}

func (a *webAuth) endLocked(key [sha256.Size]byte) {
	if s := a.sessions[key]; s != nil {
		delete(a.sessions, key)
		close(s.ended)
	}
}

// deadline is when the session expires if nothing more happens.
func (a *webAuth) deadline(s *webSession) time.Time {
	end := s.created.Add(a.maxAge)
	if idleEnd := s.lastSeen.Add(a.idle); idleEnd.Before(end) {
		return idleEnd
	}
	return end
}

// watch calls end when the session is revoked or expires, for connections that
// outlive the request that was checked. It returns when closed does.
func (a *webAuth) watch(s *webSession, closed <-chan struct{}, end func()) {
	for {
		a.mu.Lock()
		wait := a.deadline(s).Sub(a.now())
		a.mu.Unlock()
		if wait <= 0 {
			end()
			return
		}
		timer := time.NewTimer(wait)
		select {
		case <-closed:
			timer.Stop()
			return
		case <-s.ended:
			timer.Stop()
			end()
			return
		case <-timer.C:
		}
	}
}
