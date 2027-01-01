package app

// The HTTP side of the dashboard login: the gate every request passes, and the
// login, logout and status endpoints. See docs/DASHBOARD_LOGIN.md.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	webSessionCookie = "alice_session"

	webAuthLoginPath  = "/api/auth/login"
	webAuthLogoutPath = "/api/auth/logout"
	webAuthStatusPath = "/api/auth/status"

	webAuthMaxBody = 4 << 10
)

// webPublicPaths are the only API paths served without signing in. Everything
// else, including routes added later, needs a session or the API token.
var webPublicPaths = map[string]bool{
	webAuthLoginPath:   true,
	webAuthStatusPath:  true,
	"/api/health/live": true,
}

// webStaticPatterns are the routes that only serve the files of the login
// page and the rest of the single-page app.
var webStaticPatterns = map[string]bool{"/": true, "/assets/": true, "/vite.svg": true}

// routeMux is the part of http.ServeMux that routes are registered with, so a
// test can list every registered route.
type routeMux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

type webPrincipalKey struct{}

// webPrincipal is who the gate let through.
type webPrincipal struct {
	session *webSession // nil for the API token
}

func webPrincipalFrom(ctx context.Context) (webPrincipal, bool) {
	p, ok := ctx.Value(webPrincipalKey{}).(webPrincipal)
	return p, ok
}

// SetAuth puts the login settings in force. It must be called before Start.
// With an error the interface serves nothing but the liveness probe, so that a
// wrong setting never leaves the dashboard open.
func (wi *WebInterface) SetAuth(config WebAuthConfig) error {
	wi.auth, wi.authErr = newWebAuth(config)
	return wi.authErr
}

// bearerTokenValid reports whether the request carries the API token.
func (wi *WebInterface) bearerTokenValid(r *http.Request) bool {
	if wi.apiToken == "" {
		return false
	}
	sent := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	want := sha256.Sum256([]byte("Bearer " + wi.apiToken))
	return subtle.ConstantTimeCompare(sent[:], want[:]) == 1
}

// commandAllowed is the check control endpoints make for themselves. With the
// login on, the gate has already decided; without it, the API token is asked
// for when one is set.
func (wi *WebInterface) commandAllowed(r *http.Request) bool {
	if _, ok := webPrincipalFrom(r.Context()); ok {
		return true
	}
	return wi.apiToken == "" || wi.bearerTokenValid(r)
}

// authGate protects every route of mux.
func (wi *WebInterface) authGate(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wi.authErr != nil {
			if r.URL.Path == "/api/health/live" {
				mux.ServeHTTP(w, r)
				return
			}
			writeAuthError(w, http.StatusServiceUnavailable, "auth_misconfigured",
				"the web interface is disabled because the login settings are wrong; see Alice's log")
			return
		}
		a := wi.auth
		if a == nil || webRequestIsPublic(mux, r) {
			mux.ServeHTTP(w, r)
			return
		}
		isWS := r.URL.Path == "/ws"
		if wi.bearerTokenValid(r) {
			// A script sends no Origin. A page that somehow holds the token
			// still may not open a socket from elsewhere.
			if origin := r.Header.Get("Origin"); isWS && origin != "" && !a.originAllowed(r, origin) {
				writeAuthError(w, http.StatusForbidden, "cross_origin", "cross-origin request refused")
				return
			}
			mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), webPrincipalKey{}, webPrincipal{})))
			return
		}
		var session *webSession
		if cookie, err := r.Cookie(webSessionCookie); err == nil {
			session = a.session(cookie.Value, true)
		}
		if session == nil {
			writeAuthError(w, http.StatusUnauthorized, "login_required", "sign in or send the API token")
			return
		}
		if !a.sameOrigin(r, isWS || !safeMethod(r.Method)) {
			writeAuthError(w, http.StatusForbidden, "cross_origin", "cross-origin request refused")
			return
		}
		mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), webPrincipalKey{}, webPrincipal{session: session})))
	})
}

// webRequestIsPublic decides by the route that will serve the request, so a
// new route is protected without being listed anywhere.
func webRequestIsPublic(mux *http.ServeMux, r *http.Request) bool {
	path := r.URL.Path
	if webPublicPaths[path] {
		return true
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	// An unknown API path also falls to the app's catch-all route.
	for _, prefix := range []string{"/api", "/ws", "/metrics", "/debug"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return false
		}
	}
	_, pattern := mux.Handler(r)
	return webStaticPatterns[pattern]
}

func safeMethod(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// sameOrigin is the CSRF check for a request that carries the cookie. Browsers
// send Origin on writes and socket upgrades; required says one of Origin or
// Referer must be there. SameSite alone does not cover another port of the
// same host.
func (a *webAuth) sameOrigin(r *http.Request, required bool) bool {
	origin := r.Header.Get("Origin")
	if origin != "" {
		return a.originAllowed(r, origin)
	}
	// A page elsewhere can read nothing, but could trigger a GET.
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
		return false
	}
	if !required {
		return true
	}
	referer := r.Header.Get("Referer")
	return r.URL.Path != "/ws" && referer != "" && a.originAllowed(r, referer)
}

// originAllowed reports whether the origin is the one the request was sent to,
// or a configured one. The scheme is not compared with the request's: TLS ends
// at a proxy.
func (a *webAuth) originAllowed(r *http.Request, raw string) bool {
	origin, ok := normalizeOrigin(raw)
	if !ok {
		return false
	}
	if a.allowedOrigins[origin] {
		return true
	}
	scheme, host, _ := strings.Cut(origin, "://")
	return host == trimDefaultPort(scheme, strings.ToLower(r.Host))
}

// normalizeOrigin reduces an origin or URL to scheme://host[:port].
func normalizeOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	return u.Scheme + "://" + trimDefaultPort(u.Scheme, strings.ToLower(u.Host)), true
}

func trimDefaultPort(scheme, hostport string) string {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil || (scheme == "http" && port != "80") || (scheme == "https" && port != "443") {
		return hostport
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// requestIsHTTPS reports whether the browser reached the dashboard over TLS,
// which decides the cookie's Secure attribute. Believing these headers can only
// make the cookie stricter.
func requestIsHTTPS(r *http.Request) bool {
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return r.TLS != nil || strings.EqualFold(strings.TrimSpace(proto), "https") ||
		strings.HasPrefix(r.Header.Get("Origin"), "https://")
}

func sessionCookie(r *http.Request, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     webSessionCookie,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	}
}

func writeAuthJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeAuthError(w http.ResponseWriter, status int, code, message string) {
	writeAuthJSON(w, status, map[string]string{"code": code, "error": message})
}

func (wi *WebInterface) registerAuthRoutes(mux routeMux) {
	mux.HandleFunc(webAuthStatusPath, wi.handleAuthStatus)
	mux.HandleFunc(webAuthLoginPath, wi.handleAuthLogin)
	mux.HandleFunc(webAuthLogoutPath, wi.handleAuthLogout)
}

type webAuthStatus struct {
	Enabled       bool   `json:"enabled"`
	Authenticated bool   `json:"authenticated"`
	Username      string `json:"username,omitempty"`
}

// handleAuthStatus says whether there is a login and whether this browser has
// passed it. Asking does not count as activity.
func (wi *WebInterface) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	var status webAuthStatus
	if a := wi.auth; a != nil {
		status.Enabled = true
		if cookie, err := r.Cookie(webSessionCookie); err == nil && a.session(cookie.Value, false) != nil {
			status.Authenticated, status.Username = true, a.name
		}
	}
	writeAuthJSON(w, http.StatusOK, status)
}

func (wi *WebInterface) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	a := wi.auth
	if a == nil {
		writeAuthError(w, http.StatusNotFound, "login_disabled", "login is not set up")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !a.originAllowed(r, origin) {
		writeAuthError(w, http.StatusForbidden, "cross_origin", "cross-origin request refused")
		return
	}
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, webAuthMaxBody)).Decode(&req); err != nil {
		// The decoder's message can quote the input, so it is not passed on.
		writeAuthError(w, http.StatusBadRequest, "invalid", "invalid JSON body")
		return
	}
	source := a.sourceIP(r)
	if wait, ok := a.beginAttempt(source); !ok {
		seconds := int(math.Ceil(wait.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		writeAuthError(w, http.StatusTooManyRequests, "too_many_attempts", "too many failed logins; try again later")
		return
	}
	// Neither the log nor the reply names the username: a password typed into
	// the wrong box must not be recorded.
	if !a.checkPassword(req.Username, req.Password) {
		log.Printf("[web] failed login from %s", source)
		writeAuthError(w, http.StatusUnauthorized, "invalid_credentials", "wrong username or password")
		return
	}
	a.loginSucceeded(source)
	id, err := a.newSession()
	if err != nil {
		log.Printf("[web] could not start a session: %v", err)
		writeAuthError(w, http.StatusInternalServerError, "internal", "could not sign in")
		return
	}
	if old, err := r.Cookie(webSessionCookie); err == nil {
		a.revoke(old.Value)
	}
	log.Printf("[web] signed in from %s", source)
	http.SetCookie(w, sessionCookie(r, id, int(a.maxAge.Seconds())))
	writeAuthJSON(w, http.StatusOK, webAuthStatus{Enabled: true, Authenticated: true, Username: a.name})
}

func (wi *WebInterface) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	if a := wi.auth; a != nil {
		if cookie, err := r.Cookie(webSessionCookie); err == nil {
			a.revoke(cookie.Value)
		}
	}
	http.SetCookie(w, sessionCookie(r, "", -1))
	writeAuthJSON(w, http.StatusOK, webAuthStatus{Enabled: wi.auth != nil})
}

// wsSessionEnded is the close code the dashboard reads as "sign in again".
const wsSessionEnded = 4401

func closeForEndedSession(conn *websocket.Conn) {
	// WriteControl and Close may run beside the connection's own pumps.
	_ = conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(wsSessionEnded, "session ended"), time.Now().Add(time.Second))
	_ = conn.Close()
}
