package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/crypto/bcrypt"
)

const (
	authTestUser     = "owner"
	authTestPassword = "fake-password-for-tests"
	authTestToken    = "fake-api-token"
	authTestOrigin   = "http://alice.test"
)

func authTestConfig(t *testing.T) WebAuthConfig {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(authTestPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	c := defaultWebAuthConfig()
	c.Username, c.PasswordHash = authTestUser, string(hash)
	return c
}

func newAuthTestInterface(t *testing.T, change ...func(*WebAuthConfig)) (*WebInterface, http.Handler) {
	t.Helper()
	c := authTestConfig(t)
	for _, f := range change {
		f(&c)
	}
	wi := &WebInterface{apiToken: authTestToken}
	if err := wi.SetAuth(c); err != nil {
		t.Fatal(err)
	}
	return wi, wi.CreateRouter()
}

type authReq struct {
	method, path, body, remote string
	headers                    map[string]string
	cookie                     *http.Cookie
}

func serve(h http.Handler, q authReq) *httptest.ResponseRecorder {
	if q.method == "" {
		q.method = http.MethodGet
	}
	req := httptest.NewRequest(q.method, authTestOrigin+q.path, strings.NewReader(q.body))
	if q.remote != "" {
		req.RemoteAddr = q.remote
	}
	for k, v := range q.headers {
		req.Header.Set(k, v)
	}
	if q.cookie != nil {
		req.AddCookie(q.cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func loginBody(user, password string) string {
	b, _ := json.Marshal(map[string]string{"username": user, "password": password})
	return string(b)
}

func signIn(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	rec := serve(h, authReq{method: "POST", path: webAuthLoginPath, body: loginBody(authTestUser, authTestPassword),
		headers: map[string]string{"Origin": authTestOrigin}})
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("login: status %d, %d cookies: %s", rec.Code, len(cookies), rec.Body)
	}
	return cookies[0]
}

type routeList struct{ patterns []string }

func (l *routeList) Handle(p string, _ http.Handler) { l.patterns = append(l.patterns, p) }
func (l *routeList) HandleFunc(p string, _ func(http.ResponseWriter, *http.Request)) {
	l.patterns = append(l.patterns, p)
}

// Every registered route is tried without signing in. A route added later is
// covered without changing this test.
func TestWebAuthProtectsEveryRegisteredRoute(t *testing.T) {
	wi, handler := newAuthTestInterface(t)
	var routes routeList
	wi.registerRoutes(&routes)
	if len(routes.patterns) < 80 {
		t.Fatalf("only %d routes listed", len(routes.patterns))
	}
	param := regexp.MustCompile(`\{[^}]*\}`)
	public := map[string]bool{webAuthLoginPath: true, webAuthStatusPath: true, "/api/health/live": true,
		"/": true, "/assets/": true, "/vite.svg": true}
	checked := 0
	for _, pattern := range routes.patterns {
		method, path, found := strings.Cut(pattern, " ")
		methods := []string{method}
		if !found {
			path, methods = pattern, []string{"GET", "POST", "PUT", "DELETE"}
		}
		if public[path] {
			continue
		}
		path = param.ReplaceAllString(path, "1")
		for _, m := range methods {
			for name, q := range map[string]authReq{
				"no credentials": {},
				"wrong token":    {headers: map[string]string{"Authorization": "Bearer nope"}},
				"made-up cookie": {cookie: &http.Cookie{Name: webSessionCookie, Value: "made-up"}},
				"from localhost": {remote: "127.0.0.1:5000"},
			} {
				q.method, q.path = m, path
				if rec := serve(handler, q); rec.Code != http.StatusUnauthorized {
					t.Errorf("%s %s (%s): status %d, want 401", m, path, name, rec.Code)
				}
				checked++
			}
		}
	}
	for _, path := range []string{"/api/stats", "/ws", "/metrics", "/api/hooks/claude-code", debugGoroutinesPath,
		"/api/not-there", "/api", "/api/auth/other", "/api/health"} {
		if rec := serve(handler, authReq{path: path}); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s: status %d, want 401", path, rec.Code)
		}
	}
	if checked == 0 {
		t.Fatal("nothing checked")
	}
}

func TestWebAuthPublicExceptions(t *testing.T) {
	_, handler := newAuthTestInterface(t)
	for _, path := range []string{"/", "/login", "/fleet/tasks/1", "/assets/none.js", "/vite.svg", webAuthStatusPath, "/api/health/live"} {
		if rec := serve(handler, authReq{path: path}); rec.Code == http.StatusUnauthorized {
			t.Errorf("GET %s needs a login", path)
		}
	}
	if rec := serve(handler, authReq{method: "POST", path: "/somewhere"}); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST to the app route: status %d, want 401", rec.Code)
	}
}

func TestWebAuthLoginLogout(t *testing.T) {
	_, handler := newAuthTestInterface(t)
	cookie := signIn(t, handler)

	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Secure || cookie.Path != "/" {
		t.Errorf("cookie attributes: %+v", cookie)
	}
	if cookie.MaxAge != int((7 * 24 * time.Hour).Seconds()) {
		t.Errorf("cookie Max-Age = %d", cookie.MaxAge)
	}
	if rec := serve(handler, authReq{path: "/api/stats", cookie: cookie}); rec.Code == http.StatusUnauthorized {
		t.Fatalf("signed in but refused: %s", rec.Body)
	}
	status := serve(handler, authReq{path: webAuthStatusPath, cookie: cookie}).Body.String()
	if !strings.Contains(status, `"authenticated":true`) || strings.Contains(status, cookie.Value) {
		t.Errorf("status = %s", status)
	}
	if got := serve(handler, authReq{path: webAuthStatusPath}).Body.String(); strings.Contains(got, authTestUser) {
		t.Errorf("anonymous status names the account: %s", got)
	}

	out := serve(handler, authReq{method: "POST", path: webAuthLogoutPath, cookie: cookie,
		headers: map[string]string{"Origin": authTestOrigin}})
	if out.Code != http.StatusOK || out.Result().Cookies()[0].MaxAge >= 0 {
		t.Fatalf("logout: status %d, cookies %v", out.Code, out.Result().Cookies())
	}
	if rec := serve(handler, authReq{path: "/api/stats", cookie: cookie}); rec.Code != http.StatusUnauthorized {
		t.Errorf("the old cookie still works: status %d", rec.Code)
	}
}

func TestWebAuthSecureCookieOverHTTPS(t *testing.T) {
	_, handler := newAuthTestInterface(t)
	for name, headers := range map[string]map[string]string{
		"proxy says https": {"X-Forwarded-Proto": "https"},
		"https origin":     {"Origin": "https://alice.test"},
	} {
		rec := serve(handler, authReq{method: "POST", path: webAuthLoginPath, headers: headers,
			body: loginBody(authTestUser, authTestPassword)})
		if rec.Code != http.StatusOK || !rec.Result().Cookies()[0].Secure {
			t.Errorf("%s: status %d, cookies %v", name, rec.Code, rec.Result().Cookies())
		}
	}
}

func TestWebAuthSessionTimeouts(t *testing.T) {
	wi, handler := newAuthTestInterface(t, func(c *WebAuthConfig) { c.SessionIdleMinutes, c.SessionMaxHours = 10, 1 })
	now := time.Now()
	wi.auth.now = func() time.Time { return now }
	use := func(cookie *http.Cookie) int { return serve(handler, authReq{path: "/api/stats", cookie: cookie}).Code }

	idle := signIn(t, handler)
	now = now.Add(9 * time.Minute)
	if use(idle) == http.StatusUnauthorized {
		t.Fatal("expired before the idle time")
	}
	// Asking for the status is not activity.
	now = now.Add(9 * time.Minute)
	serve(handler, authReq{path: webAuthStatusPath, cookie: idle})
	now = now.Add(2 * time.Minute)
	if use(idle) != http.StatusUnauthorized {
		t.Error("an idle session still works")
	}

	busy := signIn(t, handler)
	for i := 0; i < 7; i++ {
		now = now.Add(8 * time.Minute)
		if use(busy) == http.StatusUnauthorized {
			t.Fatalf("expired while in use, step %d", i)
		}
	}
	now = now.Add(8 * time.Minute)
	if use(busy) != http.StatusUnauthorized {
		t.Error("a session outlived its maximum age")
	}
}

func TestWebAuthLoginLimit(t *testing.T) {
	wi, handler := newAuthTestInterface(t, func(c *WebAuthConfig) { c.MaxLoginFailures, c.LoginLockoutMinutes = 3, 5 })
	now := time.Now()
	wi.auth.now = func() time.Time { return now }
	try := func(user, password, remote, forwarded string) *httptest.ResponseRecorder {
		return serve(handler, authReq{method: "POST", path: webAuthLoginPath, body: loginBody(user, password),
			remote: remote, headers: map[string]string{"X-Forwarded-For": forwarded}})
	}

	wrongUser := try("nobody", authTestPassword, "192.0.2.1:1", "")
	wrongPassword := try(authTestUser, "wrong", "192.0.2.1:2", "")
	if wrongUser.Code != 401 || wrongPassword.Code != 401 || wrongUser.Body.String() != wrongPassword.Body.String() {
		t.Errorf("replies differ: %d %s / %d %s", wrongUser.Code, wrongUser.Body, wrongPassword.Code, wrongPassword.Body)
	}
	// A new X-Forwarded-For does not make a new source.
	try(authTestUser, "wrong", "192.0.2.1:3", "203.0.113.1")
	locked := try(authTestUser, authTestPassword, "192.0.2.1:4", "203.0.113.2")
	if locked.Code != http.StatusTooManyRequests || locked.Header().Get("Retry-After") != "300" {
		t.Fatalf("not locked: %d, Retry-After %q", locked.Code, locked.Header().Get("Retry-After"))
	}
	if rec := try(authTestUser, authTestPassword, "192.0.2.9:1", ""); rec.Code != http.StatusOK {
		t.Errorf("another source is locked too: %d", rec.Code)
	}
	now = now.Add(5 * time.Minute)
	if rec := try(authTestUser, authTestPassword, "192.0.2.1:5", ""); rec.Code != http.StatusOK {
		t.Errorf("still locked after the lockout: %d", rec.Code)
	}
}

func TestWebAuthSourceIP(t *testing.T) {
	wi, _ := newAuthTestInterface(t, func(c *WebAuthConfig) { c.TrustedProxies = []string{"127.0.0.1", "10.0.0.0/8"} })
	for _, c := range []struct{ remote, forwarded, want string }{
		{"192.0.2.1:1", "203.0.113.5", "192.0.2.1"},                           // untrusted peer
		{"127.0.0.1:1", "203.0.113.5", "203.0.113.5"},                         // trusted proxy
		{"127.0.0.1:1", "198.51.100.7, 203.0.113.5, 10.1.1.1", "203.0.113.5"}, // the left is the client's claim
		{"127.0.0.1:1", "", "127.0.0.1"},
		{"127.0.0.1:1", "junk", "127.0.0.1"},
	} {
		req := httptest.NewRequest("POST", webAuthLoginPath, nil)
		req.RemoteAddr = c.remote
		if c.forwarded != "" {
			req.Header.Set("X-Forwarded-For", c.forwarded)
		}
		if got := wi.auth.sourceIP(req); got != c.want {
			t.Errorf("sourceIP(%s, %q) = %s, want %s", c.remote, c.forwarded, got, c.want)
		}
	}
}

func TestWebAuthRefusesCrossOrigin(t *testing.T) {
	_, handler := newAuthTestInterface(t, func(c *WebAuthConfig) { c.AllowedOrigins = []string{"https://public.example"} })
	cookie := signIn(t, handler)
	write := func(headers map[string]string) int {
		return serve(handler, authReq{method: "POST", path: "/api/language", body: `{"language":"en"}`,
			cookie: cookie, headers: headers}).Code
	}
	for name, headers := range map[string]map[string]string{
		"no origin or referer": {},
		"another site":         {"Origin": "https://evil.example"},
		"another port":         {"Origin": "http://alice.test:3000"},
		"opaque origin":        {"Origin": "null"},
		"foreign referer":      {"Referer": "https://evil.example/x"},
		"same-site fetch":      {"Sec-Fetch-Site": "same-site", "Referer": authTestOrigin + "/"},
	} {
		if code := write(headers); code != http.StatusForbidden {
			t.Errorf("write, %s: status %d, want 403", name, code)
		}
	}
	for name, headers := range map[string]map[string]string{
		"own origin":     {"Origin": authTestOrigin},
		"default port":   {"Origin": "http://alice.test:80"},
		"own referer":    {"Referer": authTestOrigin + "/fleet"},
		"allowed origin": {"Origin": "https://public.example"},
	} {
		if code := write(headers); code != http.StatusOK {
			t.Errorf("write, %s: status %d, want 200", name, code)
		}
	}
	// A read another page could trigger without an Origin.
	rec := serve(handler, authReq{path: "/api/stats", cookie: cookie, headers: map[string]string{"Sec-Fetch-Site": "cross-site"}})
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site read: status %d", rec.Code)
	}
	login := serve(handler, authReq{method: "POST", path: webAuthLoginPath, body: loginBody(authTestUser, authTestPassword),
		headers: map[string]string{"Origin": "https://evil.example"}})
	if login.Code != http.StatusForbidden || len(login.Result().Cookies()) != 0 {
		t.Errorf("cross-origin login: status %d", login.Code)
	}
}

// proxyLikeNginx forwards as nginx.conf does: the Host header is passed
// through and the client is named in X-Real-IP and X-Forwarded-For.
func proxyLikeNginx(t *testing.T, backend string) *httptest.Server {
	t.Helper()
	target, err := url.Parse(backend)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) {
		p.SetURL(target)
		p.SetXForwarded()
		p.Out.Host = p.In.Host
		p.Out.Header.Set("X-Real-IP", "192.0.2.1")
	}})
	t.Cleanup(s.Close)
	return s
}

func TestWebAuthWebSocket(t *testing.T) {
	prev := globalWebSocketHub
	globalWebSocketHub = NewWebSocketHub()
	go globalWebSocketHub.Run()
	t.Cleanup(func() { globalWebSocketHub = prev })

	wi, handler := newAuthTestInterface(t)
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)

	for name, base := range map[string]string{"direct": backend.URL, "through the proxy": proxyLikeNginx(t, backend.URL).URL} {
		t.Run(name, func(t *testing.T) {
			wsURL := "ws" + strings.TrimPrefix(base, "http") + "/ws"
			dial := func(cookie, origin, bearer string) (*websocket.Conn, int) {
				h := http.Header{}
				if cookie != "" {
					h.Set("Cookie", webSessionCookie+"="+cookie)
				}
				if origin != "" {
					h.Set("Origin", origin)
				}
				if bearer != "" {
					h.Set("Authorization", "Bearer "+bearer)
				}
				conn, res, err := websocket.DefaultDialer.Dial(wsURL, h)
				if err != nil {
					if res == nil {
						t.Fatal(err)
					}
					return nil, res.StatusCode
				}
				t.Cleanup(func() { conn.Close() })
				return conn, res.StatusCode
			}
			newSession := func() string {
				id, err := wi.auth.newSession()
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			ended := func(conn *websocket.Conn) {
				t.Helper()
				conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						var closed *websocket.CloseError
						if !errors.As(err, &closed) || closed.Code != wsSessionEnded {
							t.Errorf("connection ended with %v, want close %d", err, wsSessionEnded)
						}
						return
					}
				}
			}

			id := newSession()
			if _, code := dial("", base, ""); code != 401 {
				t.Errorf("no session: %d", code)
			}
			if _, code := dial(id, "https://evil.example", ""); code != 403 {
				t.Errorf("cross origin: %d", code)
			}
			if _, code := dial(id, "", ""); code != 403 {
				t.Errorf("no origin: %d", code)
			}
			if _, code := dial("", "https://evil.example", authTestToken); code != 403 {
				t.Errorf("token from a foreign page: %d", code)
			}
			if conn, code := dial("", "", authTestToken); conn == nil {
				t.Errorf("token client refused: %d", code)
			}

			conn, code := dial(id, base, "")
			if conn == nil {
				t.Fatalf("signed in but refused: %d", code)
			}
			wi.auth.revoke(id)
			ended(conn)

			// Expiry: the session has a moment left when the socket opens.
			id = newSession()
			s := wi.auth.session(id, false)
			wi.auth.mu.Lock()
			s.created = time.Now().Add(-wi.auth.maxAge + 500*time.Millisecond)
			wi.auth.mu.Unlock()
			if conn, code = dial(id, base, ""); conn == nil {
				t.Fatalf("refused: %d", code)
			}
			ended(conn)
		})
	}
}

// The same protection applies on 8082 and behind the dashboard's proxy.
func TestWebAuthSameThroughProxy(t *testing.T) {
	_, handler := newAuthTestInterface(t)
	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)
	proxy := proxyLikeNginx(t, backend.URL)

	for _, base := range []string{backend.URL, proxy.URL} {
		do := func(method, path, body string, cookie *http.Cookie, origin string) *http.Response {
			req, _ := http.NewRequestWithContext(context.Background(), method, base+path, strings.NewReader(body))
			if cookie != nil {
				req.AddCookie(cookie)
			}
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			return res
		}
		for _, path := range []string{"/api/stats", "/metrics"} {
			if code := do("GET", path, "", nil, "").StatusCode; code != 401 {
				t.Errorf("%s%s: %d", base, path, code)
			}
		}
		login := do("POST", webAuthLoginPath, loginBody(authTestUser, authTestPassword), nil, base)
		if login.StatusCode != 200 {
			t.Fatalf("%s: login %d", base, login.StatusCode)
		}
		cookie := login.Cookies()[0]
		if code := do("POST", "/api/language", `{"language":"en"}`, cookie, base).StatusCode; code != 200 {
			t.Errorf("%s: write %d", base, code)
		}
		if code := do("POST", "/api/language", `{"language":"en"}`, cookie, "http://evil.example").StatusCode; code != 403 {
			t.Errorf("%s: cross-origin write %d", base, code)
		}
	}

	conf, err := os.ReadFile("../../nginx.conf")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(conf), "Host $host;") {
		t.Error("nginx.conf drops the port from Host, which fails the Origin check on 3939")
	}
}

func TestWebAuthBearerToken(t *testing.T) {
	_, handler := newAuthTestInterface(t)
	bearer := map[string]string{"Authorization": "Bearer " + authTestToken}
	for _, q := range []authReq{
		{path: "/api/stats"},
		{path: "/metrics"},
		{path: "/api/health"},
		{method: "POST", path: "/api/hooks/user-prompt-submit", body: `{"session_id":"s","prompt":"hi"}`},
	} {
		q.headers = bearer
		if rec := serve(handler, q); rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
			t.Errorf("%s %s with the token: %d", q.method, q.path, rec.Code)
		}
	}
	// A signed-in owner passes the control endpoints without the token.
	cookie := signIn(t, handler)
	for _, path := range []string{"/api/model-routing/set", "/api/fleet/tasks/1/cancel"} {
		rec := serve(handler, authReq{method: "POST", path: path, cookie: cookie, body: "{}",
			headers: map[string]string{"Origin": authTestOrigin}})
		if rec.Code == http.StatusUnauthorized {
			t.Errorf("%s still asks for the token: %s", path, rec.Body)
		}
	}
	got := serve(handler, authReq{path: "/api/fleet/auth", cookie: cookie}).Body.String()
	if !strings.Contains(got, `"token_required":false`) {
		t.Errorf("fleet auth = %s", got)
	}
}

func TestWebAuthNotConfigured(t *testing.T) {
	wi := &WebInterface{apiToken: authTestToken}
	if err := wi.SetAuth(defaultWebAuthConfig()); err != nil || wi.auth != nil {
		t.Fatalf("SetAuth: %v, auth %v", err, wi.auth)
	}
	handler := wi.CreateRouter()
	if rec := serve(handler, authReq{path: "/api/stats"}); rec.Code == http.StatusUnauthorized {
		t.Error("reads need a login although none is set up")
	}
	if rec := serve(handler, authReq{method: "POST", path: "/api/model-routing/set", body: "{}"}); rec.Code != 401 {
		t.Errorf("control endpoint without the token: %d", rec.Code)
	}
	if got := serve(handler, authReq{path: webAuthStatusPath}).Body.String(); !strings.Contains(got, `"enabled":false`) {
		t.Errorf("status = %s", got)
	}
}

func TestWebAuthWrongSettingsNeverOpen(t *testing.T) {
	good := authTestConfig(t)
	for name, change := range map[string]func(*WebAuthConfig){
		"no username":     func(c *WebAuthConfig) { c.Username = "" },
		"no hash":         func(c *WebAuthConfig) { c.PasswordHash = "" },
		"plain password":  func(c *WebAuthConfig) { c.Password = authTestPassword },
		"only plain":      func(c *WebAuthConfig) { c.Username, c.PasswordHash, c.Password = "", "", authTestPassword },
		"not a hash":      func(c *WebAuthConfig) { c.PasswordHash = authTestPassword },
		"cut-off hash":    func(c *WebAuthConfig) { c.PasswordHash = c.PasswordHash[:30] },
		"bad number":      func(c *WebAuthConfig) { c.SessionIdleMinutes = -1 },
		"bad proxy":       func(c *WebAuthConfig) { c.TrustedProxies = []string{"nginx"} },
		"bad origin":      func(c *WebAuthConfig) { c.AllowedOrigins = []string{"example.com"} },
		"zero max logins": func(c *WebAuthConfig) { c.MaxLoginFailures = 0 },
	} {
		c := good
		change(&c)
		wi := &WebInterface{apiToken: authTestToken}
		err := wi.SetAuth(c)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if strings.Contains(err.Error(), authTestPassword) || strings.Contains(err.Error(), good.PasswordHash[:20]) {
			t.Errorf("%s: the error quotes the secret", name)
		}
		handler := wi.CreateRouter()
		for _, path := range []string{"/", "/api/stats", "/metrics", "/ws", webAuthStatusPath} {
			rec := serve(handler, authReq{path: path, headers: map[string]string{"Authorization": "Bearer " + authTestToken}})
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: GET %s = %d, want 503", name, path, rec.Code)
			}
		}
		// The watchdog must not restart Alice over this.
		if rec := serve(handler, authReq{path: "/api/health/live"}); strings.Contains(rec.Body.String(), "auth_misconfigured") {
			t.Errorf("%s: liveness is refused", name)
		}
	}
}

func TestWebAuthEnvironment(t *testing.T) {
	good := authTestConfig(t)
	t.Setenv("ALICE_WEB_USERNAME", "from-env")
	t.Setenv("ALICE_WEB_PASSWORD_HASH", good.PasswordHash)
	t.Setenv("ALICE_WEB_SESSION_IDLE_MINUTES", "soon")
	c := defaultWebAuthConfig()
	c.Username = "from-file"
	c.applyEnv()
	if c.Username != "from-env" || c.PasswordHash != good.PasswordHash || c.SessionIdleMinutes != -1 {
		t.Errorf("applyEnv: username %q, idle %d", c.Username, c.SessionIdleMinutes)
	}
	scrubWebAuthEnv()
	if os.Getenv("ALICE_WEB_PASSWORD_HASH") != "" {
		t.Error("the hash is still in the environment")
	}
}

func TestWebAuthLogsAndRepliesHoldNoSecrets(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })

	wi, handler := newAuthTestInterface(t)
	var replies strings.Builder
	for _, body := range []string{loginBody(authTestPassword, authTestPassword), loginBody(authTestUser, "typo-"+authTestPassword), `{"password":"` + authTestPassword} {
		replies.WriteString(serve(handler, authReq{method: "POST", path: webAuthLoginPath, body: body}).Body.String())
	}
	cookie := signIn(t, handler)
	replies.WriteString(serve(handler, authReq{path: webAuthStatusPath, cookie: cookie}).Body.String())
	replies.WriteString(serve(handler, authReq{method: "POST", path: webAuthLogoutPath, cookie: cookie,
		headers: map[string]string{"Origin": authTestOrigin}}).Body.String())

	for name, secret := range map[string]string{"password": authTestPassword, "hash": string(wi.auth.hash),
		"session ID": cookie.Value, "token": authTestToken} {
		if strings.Contains(logs.String(), secret) || strings.Contains(replies.String(), secret) {
			t.Errorf("the %s appears in a log or reply", name)
		}
	}
}

func TestHashPasswordCommand(t *testing.T) {
	run := func(entries ...string) (string, error) {
		var out bytes.Buffer
		err := hashPassword(func(string) ([]byte, error) {
			next := entries[0]
			entries = entries[1:]
			return []byte(next), nil
		}, &out, func(key string) string { return key })
		return strings.TrimSpace(out.String()), err
	}
	hash, err := run(authTestPassword, authTestPassword)
	if err != nil || !bcryptHashPattern.MatchString(hash) || bcrypt.CompareHashAndPassword([]byte(hash), []byte(authTestPassword)) != nil {
		t.Fatalf("hash %q, err %v", hash, err)
	}
	if _, err := run(strings.Repeat("a", 10), strings.Repeat("a", 10)); err != nil {
		t.Errorf("ten characters refused: %v", err)
	}
	for name, entries := range map[string][]string{
		"password_too_short": {strings.Repeat("a", 9)},
		"password_too_long":  {strings.Repeat("a", maxPasswordBytes+1)},
		"password_mismatch":  {authTestPassword, authTestPassword + "x"},
	} {
		if out, err := run(entries...); err == nil || err.Error() != name || out != "" {
			t.Errorf("%s: out %q, err %v", name, out, err)
		}
	}
	if err := hashPasswordCommand([]string{"on-the-command-line"}); err == nil {
		t.Error("a password argument was accepted")
	}
}

// The configuration keeps the account while a child process, started the way
// agents and tools are, does not inherit it.
func TestLoadRuntimeConfigKeepsTheAccountFromChildProcesses(t *testing.T) {
	t.Chdir(t.TempDir()) // no config.json: the environment is all there is
	good := authTestConfig(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "fake-telegram-token")
	t.Setenv("ALICE_WEB_USERNAME", authTestUser)
	t.Setenv("ALICE_WEB_PASSWORD_HASH", good.PasswordHash)
	t.Setenv("ALICE_WEB_PASSWORD", authTestPassword)

	config, err := loadRuntimeConfig()
	if err != nil {
		t.Fatal(err)
	}
	if config.WebAuth.PasswordHash != good.PasswordHash || config.WebAuth.Password != authTestPassword {
		t.Error("the config lost the account that SetAuth needs")
	}
	out, err := exec.Command("env").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ALICE_WEB_PASSWORD_HASH=", "ALICE_WEB_PASSWORD="} {
		if strings.Contains(string(out), name) {
			t.Errorf("a child process inherits %s", strings.TrimSuffix(name, "="))
		}
	}
}

// Main must read the configuration through loadRuntimeConfig, with nothing
// before it that could start a process.
func TestMainScrubsTheAccountBeforeStartingAnything(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := func(n ast.Node) (names []string) {
		ast.Inspect(n, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				names = append(names, types.ExprString(call.Fun))
			}
			return true
		})
		return names
	}
	// What may come first: the subcommands, which exit, and log setup.
	allowed := []string{"len", "exportHermesHistory", "hashPasswordCommand", "fleetReadinessCLI", "log.Fatalf",
		"fmt.Fprintln", "os.Exit", "log.SetFlags"}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Main" {
			continue
		}
		if slices.Contains(calls(fn), "LoadConfig") {
			t.Error("Main calls LoadConfig directly, which leaves the account in the environment")
		}
		for _, stmt := range fn.Body.List {
			names := calls(stmt)
			if slices.Contains(names, "loadRuntimeConfig") {
				return
			}
			for _, name := range names {
				if !slices.Contains(allowed, name) {
					t.Errorf("Main calls %s before loadRuntimeConfig", name)
				}
			}
		}
	}
	t.Fatal("Main does not call loadRuntimeConfig")
}
