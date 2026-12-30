package control

import (
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/podopodo/db_accelerator/internal/telemetry"
)

// consoleHeader marks requests from the console's own script. Other websites
// cannot send it without a CORS permission that this server never gives.
const consoleHeader = "X-DBA-Console"

const seriesPoints = 60

var seriesWindows = map[string]time.Duration{"5m": 5 * time.Minute, "15m": 15 * time.Minute, "1h": time.Hour}

// Monitor is implemented by the pooled gateway. The transparent relay does not
// see statements and has nothing to offer here.
type Monitor interface {
	Telemetry() *telemetry.Recorder
	Sessions() []telemetry.Session
	Disconnect(id uint64) bool
}

// tags: admin_api, metrics
func (r *Runtime) monitorRoutes(mux *http.ServeMux, auth *adminAuth) {
	read := func(path string, answer func(*http.Request) (int, any)) {
		mux.Handle("GET "+path, auth.require(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if r.monitor == nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "only the pooled gateway measures statements"})
				return
			}
			status, body := answer(request)
			writeJSON(w, status, body)
		})))
	}
	read("/api/v1/series", func(request *http.Request) (int, any) {
		name := request.URL.Query().Get("window")
		if name == "" {
			name = "5m"
		}
		window, ok := seriesWindows[name]
		if !ok {
			return http.StatusBadRequest, map[string]string{"error": "window must be 5m, 15m or 1h"}
		}
		return http.StatusOK, r.monitor.Telemetry().Series(window, seriesPoints)
	})
	read("/api/v1/statements", func(*http.Request) (int, any) {
		statements, since := r.monitor.Telemetry().Digests()
		return http.StatusOK, map[string]any{"since": since, "statements": statements}
	})
	read("/api/v1/sessions", func(*http.Request) (int, any) {
		return http.StatusOK, map[string]any{"observed_at": time.Now().UTC(), "sessions": r.monitor.Sessions(), "can_disconnect": auth.required()}
	})
	read("/api/v1/events", func(*http.Request) (int, any) {
		return http.StatusOK, map[string]any{"events": r.monitor.Telemetry().Events()}
	})
	mux.Handle("POST /api/v1/sessions/{id}/disconnect", auth.require(auth.requireAction(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		id, err := strconv.ParseUint(request.PathValue("id"), 10, 64)
		if err != nil || r.monitor == nil || !r.monitor.Disconnect(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "this client is no longer connected"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"disconnected": true})
	}))))
}

// requireAction guards requests that change something. They need an admin token
// to be configured, and they must come from the console itself.
// tags: admin_api, auth
func (a *adminAuth) requireAction(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.required() {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "set an admin token to allow actions"})
			return
		}
		if r.Header.Get(consoleHeader) == "" {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing " + consoleHeader + " header"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// localOnly protects a console without a token. A website could otherwise point
// its own host name at this machine and read the console through the browser.
// tags: admin_api, auth
func (a *adminAuth) localOnly(next http.Handler) http.Handler {
	if a.required() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
		if address := net.ParseIP(host); host != "localhost" && address == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "open the console by IP address or localhost, or set an admin token"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
