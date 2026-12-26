package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The goroutine dump is for a caller on this machine. A request from
// elsewhere, or one a proxy handed on, must not see that the route exists.
func TestDebugGoroutinesIsLocalOnly(t *testing.T) {
	wi := NewWebInterface(nil, "127.0.0.1", "0", t.TempDir(), "secret")
	router := wi.CreateRouter()
	get := func(method, remote string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, debugGoroutinesPath+"?debug=2", nil)
		req.RemoteAddr = remote
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	for _, remote := range []string{"127.0.0.1:50000", "[::1]:50000"} {
		rec := get(http.MethodGet, remote, nil)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "goroutine ") {
			t.Fatalf("%s: status %d, body starts %q", remote, rec.Code, firstRunes(rec.Body.String(), 40))
		}
		if !strings.Contains(rec.Body.String(), "handleDebugGoroutines") {
			t.Errorf("%s: the dump lacks full stacks", remote)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: the dump may be cached", remote)
		}
	}

	refused := []struct {
		name, method, remote string
		headers              map[string]string
	}{
		{"another machine", http.MethodGet, "192.168.1.20:50000", nil},
		{"a public address", http.MethodGet, "203.0.113.9:50000", nil},
		{"through the dashboard's proxy", http.MethodGet, "127.0.0.1:50000", map[string]string{"X-Forwarded-For": "203.0.113.9"}},
		{"proxy that sets only X-Real-IP", http.MethodGet, "127.0.0.1:50000", map[string]string{"X-Real-IP": "203.0.113.9"}},
		{"proxy that sets Forwarded", http.MethodGet, "127.0.0.1:50000", map[string]string{"Forwarded": "for=203.0.113.9"}},
		{"the token does not open it", http.MethodGet, "192.168.1.20:50000", map[string]string{"Authorization": "Bearer secret"}},
		{"not a read", http.MethodPost, "127.0.0.1:50000", nil},
		{"no usable address", http.MethodGet, "garbage", nil},
	}
	for _, c := range refused {
		rec := get(c.method, c.remote, c.headers)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "goroutine ") {
			t.Errorf("%s: status %d, body starts %q", c.name, rec.Code, firstRunes(rec.Body.String(), 40))
		}
	}
}

func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
