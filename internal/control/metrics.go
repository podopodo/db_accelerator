package control

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// scrape allows Prometheus to send the admin token as a bearer token.
// tags: prometheus, auth
func (a *adminAuth) scrape(next http.Handler) http.Handler {
	browser := a.require(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !a.required() {
			browser.ServeHTTP(w, r)
			return
		}
		client := remoteHost(r.RemoteAddr)
		if a.rateLimited(client, time.Now()) {
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many login attempts"})
			return
		}
		hash := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(hash[:], a.tokenHash[:]) != 1 {
			a.recordFailure(client, time.Now())
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid admin token"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// metricsWriter writes the Prometheus text format.
type metricsWriter struct{ out io.Writer }

// tags: prometheus
func (m metricsWriter) family(name, kind, help string) {
	fmt.Fprintf(m.out, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

// tags: prometheus
func (m metricsWriter) single(name, kind, help string, value float64) {
	m.family(name, kind, help)
	m.sample(name, "", "", value)
}

// tags: prometheus
func (m metricsWriter) sample(name, label, labelValue string, value float64) {
	if label != "" {
		name += "{" + label + "=" + strconv.Quote(labelValue) + "}"
	}
	fmt.Fprintf(m.out, "%s %s\n", name, strconv.FormatFloat(value, 'g', -1, 64))
}

// tags: prometheus
func (m metricsWriter) counts(name, help, label string, values map[string]uint64) {
	m.family(name, "counter", help)
	names := make([]string, 0, len(values))
	for value := range values {
		names = append(names, value)
	}
	slices.Sort(names)
	for _, value := range names {
		m.sample(name, label, value, float64(values[value]))
	}
}

// tags: prometheus, metrics
func (r *Runtime) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	status := r.Snapshot()
	traffic := status.Relay
	m := metricsWriter{out: w}
	databaseUp := 0.0
	if status.Upstream.Status == "ok" {
		databaseUp = 1
	}
	m.family("dba_build_info", "gauge", "Version of Database Accelerator.")
	m.sample("dba_build_info", "version", status.Build.Version, 1)
	m.single("dba_uptime_seconds", "gauge", "Time since the process started.", float64(status.UptimeSecs))
	m.single("dba_database_up", "gauge", "1 when the last health probe reached the database.", databaseUp)
	m.single("dba_database_probe_seconds", "gauge", "Duration of the last health probe.", status.Upstream.LatencyMS/1000)
	m.single("dba_clients", "gauge", "Connected clients.", float64(traffic.Active))
	m.single("dba_clients_limit", "gauge", "Most clients that may connect.", float64(status.Limits.LogicalConnections))
	m.family("dba_database_connections", "gauge", "Open database connections.")
	m.sample("dba_database_connections", "state", "in_use", float64(traffic.DatabaseLinks))
	m.sample("dba_database_connections", "state", "idle", float64(traffic.IdleDatabaseLinks))
	m.single("dba_database_connections_limit", "gauge", "Most database connections that may be open.", float64(status.Limits.UpstreamConnections))
	m.single("dba_database_connections_held", "gauge", "Connections one client keeps to itself, for example during a transaction.", float64(traffic.PinnedWork))
	m.single("dba_waiting_statements", "gauge", "Statements waiting for a database connection.", float64(traffic.WaitingWork))
	m.single("dba_client_connections_total", "counter", "Accepted client connections.", float64(traffic.AcceptedTotal))
	m.single("dba_client_connections_rejected_total", "counter", "Client connections refused because of the client limit.", float64(traffic.RejectedTotal))
	m.single("dba_database_dial_errors_total", "counter", "Failed attempts to open a database connection.", float64(traffic.DialErrorsTotal))
	m.single("dba_received_bytes_total", "counter", "Bytes received from clients.", float64(traffic.ClientToDBBytes))
	m.single("dba_sent_bytes_total", "counter", "Response bytes sent to clients.", float64(traffic.DBToClientBytes))
	m.single("dba_cancelled_statements_total", "counter", "Statements cancelled because the client left or the time limit was reached.", float64(traffic.CancelledTotal))
	m.single("dba_local_answers_total", "counter", "Commands answered without asking the database.", float64(traffic.LocalAnswersTotal))
	m.counts("dba_refusals_total", "Refused logins and statements.", "reason", traffic.RejectionReasons)
	m.counts("dba_held_total", "How often a client kept a connection to itself.", "reason", traffic.PinReasons)
	if r.monitor == nil {
		return
	}
	totals := r.monitor.Telemetry().Totals()
	m.counts("dba_statements_total", "Finished statements.", "kind", totals.Statements)
	m.single("dba_statement_errors_total", "counter", "Statements that ended with an error.", float64(totals.Failed))
	m.single("dba_rows_total", "counter", "Rows returned or changed.", float64(totals.Rows))
	m.single("dba_statement_wait_seconds_total", "counter", "Time statements waited for a database connection.", totals.Wait.Seconds())
	const duration = "dba_statement_duration_seconds"
	m.family(duration, "histogram", "Statement duration as clients see it, waiting included.")
	var cumulative uint64
	for index, bound := range totals.Bounds {
		cumulative += totals.Buckets[index]
		if last := index == len(totals.Bounds)-1; last {
			m.sample(duration+"_bucket", "le", "+Inf", float64(cumulative))
		} else if index%2 == 1 {
			m.sample(duration+"_bucket", "le", strconv.FormatFloat(bound.Seconds(), 'g', 4, 64), float64(cumulative))
		}
	}
	m.sample(duration+"_sum", "", "", totals.Time.Seconds())
	m.sample(duration+"_count", "", "", float64(cumulative))
}
