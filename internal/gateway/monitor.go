package gateway

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/telemetry"
	"github.com/podopodo/db_accelerator/internal/wire"
)

const (
	gaugeInterval   = time.Second
	maxProgramBytes = 64
)

// sessionMonitor shows the console what one client is doing. The session
// writes it, the console reads it.
type sessionMonitor struct {
	client      *protocol.Client
	program     string
	connectedAt time.Time

	mu         sync.Mutex
	settings   profile
	state      string
	holding    string
	since      time.Time
	statements uint64
	failed     uint64
	query      string // the running statement
	options    sqlscan.Options
	digest     string // the last finished statement
	thread     uint32
}

// tags: session_list, metrics
func newSessionMonitor(client *protocol.Client, response protocol.HandshakeResponse) *sessionMonitor {
	now := time.Now()
	return &sessionMonitor{client: client, program: programName(response.Attributes), connectedAt: now, since: now, state: "idle"}
}

// tags: session_list
func programName(attributes map[string]string) string {
	name := cmp.Or(attributes["program_name"], attributes["_client_name"])
	if version := attributes["_client_version"]; name != "" && attributes["program_name"] == "" && version != "" {
		name += " " + version
	}
	name = strings.Map(func(letter rune) rune {
		if letter < ' ' || letter == 0x7f {
			return -1
		}
		return letter
	}, strings.ToValidUTF8(name, ""))
	if len(name) > maxProgramBytes {
		name = strings.ToValidUTF8(name[:maxProgramBytes], "")
	}
	return name
}

// tags: session_list
func (m *sessionMonitor) waiting(started time.Time, query string, options sqlscan.Options) {
	m.mu.Lock()
	m.state, m.since, m.query, m.options = "waiting", started, query, options
	m.mu.Unlock()
}

// tags: session_list
func (m *sessionMonitor) running(started time.Time, thread uint32) {
	m.mu.Lock()
	m.state, m.since, m.thread = "running", started, thread
	m.mu.Unlock()
}

// tags: session_list
func (m *sessionMonitor) finished(digest string, failed bool) {
	m.mu.Lock()
	m.statements++
	if failed {
		m.failed++
	}
	m.query = ""
	if digest != "" {
		m.digest = digest
	}
	m.mu.Unlock()
}

// tags: session_list
func (m *sessionMonitor) resting(now time.Time, holding string, settings profile) {
	m.mu.Lock()
	m.state, m.holding, m.since, m.settings = "idle", holding, now, settings
	if holding != "" {
		m.state = "holding"
	} else {
		m.thread = 0
	}
	m.mu.Unlock()
}

// tags: session_list, admin_api
func (m *sessionMonitor) view() telemetry.Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	info := m.client.Info()
	view := telemetry.Session{
		ID:          info.ID,
		Remote:      info.RemoteAddr,
		Program:     m.program,
		State:       m.state,
		Holding:     m.holding,
		Since:       m.since.UTC(),
		ConnectedAt: m.connectedAt.UTC(),
		Statements:  m.statements,
		Failed:      m.failed,
		Statement:   m.digest,
		Thread:      m.thread,
	}
	if m.query != "" {
		view.Statement = sqlscan.Digest(m.query, m.options)
	}
	if database, ok := m.settings.entry("database"); ok {
		name := strings.TrimSuffix(strings.TrimPrefix(database.SQL, "USE `"), "`")
		view.Schema = strings.ReplaceAll(name, "``", "`")
	}
	return view
}

// sessionList holds the logged-in clients.
type sessionList struct {
	mu   sync.Mutex
	byID map[uint64]*sessionMonitor
}

// tags: session_list
func (l *sessionList) add(monitor *sessionMonitor) (remove func()) {
	id := monitor.client.Info().ID
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byID == nil {
		l.byID = make(map[uint64]*sessionMonitor)
	}
	l.byID[id] = monitor
	return func() {
		l.mu.Lock()
		delete(l.byID, id)
		l.mu.Unlock()
	}
}

// Sessions lists the logged-in clients in the order they connected.
// tags: session_list, admin_api
func (s *Service) Sessions() []telemetry.Session {
	s.sessions.mu.Lock()
	monitors := make([]*sessionMonitor, 0, len(s.sessions.byID))
	for _, monitor := range s.sessions.byID {
		monitors = append(monitors, monitor)
	}
	s.sessions.mu.Unlock()
	views := make([]telemetry.Session, len(monitors))
	for index, monitor := range monitors {
		views[index] = monitor.view()
	}
	slices.SortFunc(views, func(a, b telemetry.Session) int { return cmp.Compare(a.ID, b.ID) })
	return views
}

// Disconnect closes one client's connection. The database cancels its running
// statement and rolls its transaction back. It reports false for an unknown id.
// tags: session_list, admin_api
func (s *Service) Disconnect(id uint64) bool {
	s.sessions.mu.Lock()
	monitor, ok := s.sessions.byID[id]
	s.sessions.mu.Unlock()
	if !ok {
		return false
	}
	monitor.client.Abort()
	s.telemetry.Event("warning", "client_disconnected", "An operator disconnected client "+formatUint(id)+" from "+authKey(monitor.client.Info().RemoteAddr))
	return true
}

// tags: metrics, admin_api
func (s *Service) Telemetry() *telemetry.Recorder { return s.telemetry }

// sample feeds the charts with the peaks of every second until ctx ends.
// tags: metrics
func (s *Service) sample(ctx context.Context) {
	ticker := time.NewTicker(gaugeInterval)
	defer ticker.Stop()
	for {
		stats := s.database.Stats()
		inUse, waiting := s.database.Peaks()
		s.telemetry.Observe(telemetry.Gauges{
			Clients: s.server.ActiveConnections(),
			InUse:   int64(inUse),
			Idle:    int64(stats.Idle),
			Waiting: int64(waiting),
			Held:    s.takePeakHeld(),
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// observe records a finished statement. It runs after the client has its
// answer, so it adds nothing to that statement's latency.
// tags: gateway_query, metrics, slow_queries
func (s *session) observe(r *request, started, acquired time.Time, summary wire.Summary, failed bool) {
	if r.keepsState { // a ping
		return
	}
	kind, digest := r.statement.Kind.String(), ""
	switch {
	case r.rewriteID != nil:
		kind = "prepare"
	case r.prepared != nil:
		if r.prepared.digest == "" {
			r.prepared.digest = sqlscan.Digest(r.query, s.options)
		}
		digest = r.prepared.digest
	case r.query != "":
		digest = sqlscan.Digest(r.query, s.options)
	}
	s.service.telemetry.Statement(telemetry.Statement{
		Kind:   kind,
		Digest: digest,
		Wait:   acquired.Sub(started),
		Total:  time.Since(started),
		Rows:   summary.Rows + summary.AffectedRows,
		Bytes:  summary.Bytes,
		Failed: failed,
	})
	s.monitor.finished(digest, failed)
}

// databaseFailed reports the start of an outage to the operator, and again
// while it lasts.
// tags: operations_log, failure_recovery
func (s *Service) databaseFailed(err error) {
	s.databaseDown.Store(true)
	now, last := time.Now().UnixNano(), s.outageLoggedAt.Load()
	if now-last >= int64(outageLogInterval) && s.outageLoggedAt.CompareAndSwap(last, now) {
		s.logger.Warn("open database connection failed", "error", err)
	}
	s.telemetry.Event("error", "database_unreachable", "Cannot connect to the database: "+strings.TrimPrefix(err.Error(), "wire: dial: "))
}
