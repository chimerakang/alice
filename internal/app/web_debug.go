package app

import (
	"net"
	"net/http"
	"runtime/pprof"
	"strconv"
	"time"
)

// debugGoroutinesPath answers with the stack of every goroutine. It is what
// tells where a stalled request waits: on the database's one connection, on
// the disk, on a git or gh process. A sample of the process from outside
// shows only the threads that are running, not the goroutines parked behind
// them.
const debugGoroutinesPath = "/debug/pprof/goroutine"

// debugGoroutinesTimeout replaces the server's write timeout for the dump:
// it is asked for when the process is slow.
const debugGoroutinesTimeout = 60 * time.Second

// handleDebugGoroutines serves the dump to a caller on this machine only.
// Anyone else gets what an unknown path gets, so the route does not show.
func (wi *WebInterface) handleDebugGoroutines(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !requestIsLocal(r) {
		http.NotFound(w, r)
		return
	}
	// As net/http/pprof reads it: 2 prints each goroutine's stack in full.
	debug, _ := strconv.Atoi(r.URL.Query().Get("debug"))
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(debugGoroutinesTimeout))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = pprof.Lookup("goroutine").WriteTo(w, debug)
}

// requestIsLocal reports whether the request was made on this machine and
// not handed on by a proxy. The dashboard's proxy reaches the server over
// loopback too, and marks what it forwards.
func requestIsLocal(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
