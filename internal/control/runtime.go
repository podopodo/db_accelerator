package control

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/podopodo/db_accelerator/internal/benchmark"
	"github.com/podopodo/db_accelerator/internal/buildinfo"
	"github.com/podopodo/db_accelerator/internal/config"
	"github.com/podopodo/db_accelerator/internal/lifecycle"
	"github.com/podopodo/db_accelerator/internal/relay"
	"github.com/podopodo/db_accelerator/internal/telemetry"
	"github.com/podopodo/db_accelerator/internal/upstream"
)

type Runtime struct {
	state     *lifecycle.Manager
	config    config.Config
	relay     RelaySnapshotter
	monitor   Monitor // nil unless the pooled gateway runs
	upstream  *upstream.Connector
	startedAt time.Time

	mu          sync.RWMutex
	probeStatus string
	probeReport upstream.Report
	probeError  string
	probeKind   upstream.ErrorKind
}

type RelaySnapshotter interface {
	Snapshot() relay.Snapshot
}

type StatusResponse struct {
	Experimental bool               `json:"experimental"`
	ObservedAt   time.Time          `json:"observed_at"`
	UptimeSecs   int64              `json:"uptime_seconds"`
	Lifecycle    lifecycle.Snapshot `json:"lifecycle"`
	Build        buildinfo.Info     `json:"build"`
	Relay        relay.Snapshot     `json:"relay"`
	Upstream     UpstreamStatus     `json:"upstream"`
	Pressure     PressureStatus     `json:"pressure"`
	Limits       LimitsStatus       `json:"limits"`
	Acceleration AccelerationStatus `json:"acceleration"`
	Benchmark    benchmark.Status   `json:"benchmark"`
}

type UpstreamStatus struct {
	Status    string             `json:"status"`
	Address   string             `json:"address"`
	CheckedAt time.Time          `json:"checked_at,omitempty"`
	LatencyMS float64            `json:"latency_ms"`
	ErrorKind upstream.ErrorKind `json:"error_kind,omitempty"`
	Error     string             `json:"error,omitempty"`
	Metadata  upstream.Metadata  `json:"metadata"`
}

type PressureStatus struct {
	LogicalClients int64   `json:"logical_clients"`
	WaitingWork    int64   `json:"waiting_work"`
	ActivePool     int64   `json:"active_pool"`
	PinnedWork     int64   `json:"pinned_work"`
	DatabaseLinks  int64   `json:"database_links"`
	SafeLimit      int     `json:"safe_limit"`
	Percent        float64 `json:"percent"`
	Level          string  `json:"level"` // ok, warning, critical
	Dominant       string  `json:"dominant_constraint"`
	SafeAction     string  `json:"safe_action"`
}

type LimitsStatus struct {
	LogicalConnections  int   `json:"logical_connections"`
	UpstreamConnections int   `json:"upstream_connections"`
	QueuedRequests      int   `json:"queued_requests"`
	QueuedBytes         int64 `json:"queued_bytes"`
}

// SettingsResponse is the part of the configuration an operator needs to see.
// It names secrets by their environment variable, never by value.
type SettingsResponse struct {
	Mode              string              `json:"mode"`
	MySQLListen       string              `json:"mysql_listen"`
	MySQLTLSMode      string              `json:"mysql_tls_mode"`
	ClientUser        string              `json:"client_user"`
	ClientPasswordEnv string              `json:"client_password_env"`
	AdminListen       string              `json:"admin_listen"`
	UpstreamAddress   string              `json:"upstream_address"`
	UpstreamUser      string              `json:"upstream_user"`
	UpstreamDatabase  string              `json:"upstream_database"`
	UpstreamTLSMode   string              `json:"upstream_tls_mode"`
	ShutdownTimeout   string              `json:"shutdown_timeout"`
	Limits            config.LimitsConfig `json:"limits"`
}

type AccelerationStatus struct {
	Enabled bool   `json:"enabled"`
	Mode    string `json:"mode"`
	Reason  string `json:"reason"`
}

// tags: metrics, admin_api
func NewRuntime(state *lifecycle.Manager, cfg config.Config, relayServer RelaySnapshotter, connector *upstream.Connector, startedAt time.Time) *Runtime {
	monitor, _ := relayServer.(Monitor)
	return &Runtime{
		monitor:     monitor,
		state:       state,
		config:      cfg,
		relay:       relayServer,
		upstream:    connector,
		startedAt:   startedAt,
		probeStatus: "checking",
	}
}

// tags: metrics, upstream_probe
func (r *Runtime) Start(ctx context.Context) {
	go func() {
		r.probe(ctx)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.probe(ctx)
			}
		}
	}()
}

// tags: metrics, upstream_probe
func (r *Runtime) probe(ctx context.Context) {
	if r.upstream == nil {
		r.mu.Lock()
		r.probeStatus = "disabled"
		r.probeError = "upstream diagnostic connector is disabled"
		r.probeKind = upstream.KindConfiguration
		r.mu.Unlock()
		return
	}
	report, err := r.upstream.Probe(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.probeStatus = "error"
		r.probeError = err.Error()
		var typed *upstream.Error
		if errors.As(err, &typed) {
			r.probeKind = typed.Kind
		} else {
			r.probeKind = upstream.KindServer
		}
		return
	}
	r.probeStatus = "ok"
	r.probeReport = report
	r.probeError = ""
	r.probeKind = ""
}

// tags: metrics, admin_api
func (r *Runtime) Snapshot() StatusResponse {
	now := time.Now().UTC()
	relaySnapshot := relay.Snapshot{
		Mode:            "disabled",
		ListenAddress:   r.config.Server.MySQLListen,
		UpstreamAddress: fmt.Sprintf("%s:%d", r.config.Upstream.Host, r.config.Upstream.Port),
		MaxConnections:  r.config.Limits.MaxUpstreamConnections,
	}
	if r.relay != nil {
		relaySnapshot = r.relay.Snapshot()
	}
	r.mu.RLock()
	upstreamStatus := UpstreamStatus{
		Status:    r.probeStatus,
		Address:   relaySnapshot.UpstreamAddress,
		CheckedAt: r.probeReport.CheckedAt,
		LatencyMS: float64(r.probeReport.Latency) / float64(time.Millisecond),
		ErrorKind: r.probeKind,
		Error:     r.probeError,
		Metadata:  r.probeReport.Metadata,
	}
	r.mu.RUnlock()

	active := relaySnapshot.Active
	databaseLinks := relaySnapshot.DatabaseLinks
	waiting := relaySnapshot.WaitingWork
	pinned := relaySnapshot.PinnedWork
	limit := r.config.Limits.MaxUpstreamConnections
	percent := 0.0
	if limit > 0 {
		percent = math.Min(100, float64(databaseLinks)/float64(limit)*100)
	}
	level, dominant, safeAction := verdict(relaySnapshot, upstreamStatus, r.recent())

	return StatusResponse{
		Experimental: true,
		ObservedAt:   now,
		UptimeSecs:   int64(now.Sub(r.startedAt).Seconds()),
		Lifecycle:    r.state.Snapshot(),
		Build:        buildinfo.Current(),
		Relay:        relaySnapshot,
		Upstream:     upstreamStatus,
		Pressure: PressureStatus{
			LogicalClients: active,
			WaitingWork:    waiting,
			ActivePool:     databaseLinks,
			PinnedWork:     pinned,
			DatabaseLinks:  databaseLinks,
			SafeLimit:      limit,
			Percent:        percent,
			Level:          level,
			Dominant:       dominant,
			SafeAction:     safeAction,
		},
		Limits: LimitsStatus{
			LogicalConnections:  r.config.Limits.MaxLogicalConnections,
			UpstreamConnections: r.config.Limits.MaxUpstreamConnections,
			QueuedRequests:      r.config.Limits.MaxQueuedRequests,
			QueuedBytes:         r.config.Limits.MaxQueuedBytes,
		},
		Acceleration: accelerationStatus(relaySnapshot.Mode),
		Benchmark:    benchmark.LoadStatus(filepath.Join(r.config.Server.DataDir, "benchmark-latest.json")),
	}
}

// tags: admin_api, config
func (r *Runtime) settings() SettingsResponse {
	server, database := r.config.Server, r.config.Upstream
	listen := server.MySQLListen
	if r.relay != nil {
		listen = r.relay.Snapshot().ListenAddress
	}
	return SettingsResponse{
		Mode:              server.MySQLMode,
		MySQLListen:       listen,
		MySQLTLSMode:      server.MySQLTLSMode,
		ClientUser:        server.MySQLClientUser,
		ClientPasswordEnv: server.MySQLClientPasswordEnv,
		AdminListen:       server.AdminListen,
		UpstreamAddress:   net.JoinHostPort(database.Host, strconv.Itoa(database.Port)),
		UpstreamUser:      database.User,
		UpstreamDatabase:  database.Database,
		UpstreamTLSMode:   database.TLSMode,
		ShutdownTimeout:   server.ShutdownTimeout,
		Limits:            r.config.Limits,
	}
}

const (
	recentWindow     = time.Minute
	noticeableWaitMS = 500
	mostlyFailing    = 0.2 // share of failed statements
)

// recentTraffic is what the last minute looked like. A busy moment is normal;
// waiting, refused or failing statements are not.
type recentTraffic struct {
	telemetry.Point
	refused bool // statements were turned away for lack of a connection
}

// tags: metrics, admin_api
func (r *Runtime) recent() recentTraffic {
	if r.monitor == nil {
		return recentTraffic{}
	}
	recorder := r.monitor.Telemetry()
	recent := recentTraffic{Point: recorder.Series(recentWindow, 12).Summary}
	for _, event := range recorder.Events() {
		if (event.Code == "queue_full" || event.Code == "queue_timeout") && time.Since(event.LastTime) < recentWindow {
			recent.refused = true
		}
	}
	return recent
}

// verdict says in one sentence how the service is doing and what to do about it.
// tags: metrics, admin_api
func verdict(traffic relay.Snapshot, database UpstreamStatus, recent recentTraffic) (level, finding, action string) {
	pooled := traffic.Mode == "protocol-pooled"
	open := traffic.DatabaseLinks + traffic.IdleDatabaseLinks
	switch {
	case database.Status == "error" && database.ErrorKind == upstream.KindFull && open > 0:
		return "warning", fmt.Sprintf("The database accepts no more connections. Statements share the %d open ones.", open), "Lower limits.max_upstream_connections, close connections of other programs, or raise max_connections on the server."
	case database.Status == "error" && database.ErrorKind == upstream.KindFull:
		return "critical", "The database accepts no more connections.", "Close connections of other programs, or raise max_connections on the server."
	case database.Status == "error":
		return "critical", "The database does not answer.", "Check that the database server runs, then its address, account and TLS settings."
	case traffic.Mode == "disabled":
		return "warning", "No MySQL traffic is served.", "Enable the upstream database in the configuration."
	case !pooled && traffic.Active >= int64(traffic.MaxConnections):
		return "critical", fmt.Sprintf("All %d connections are taken. New clients are refused.", traffic.MaxConnections), "Close unused clients, or set server.mysql_mode to pooled to share connections."
	case !pooled && traffic.Active > 0:
		return "ok", counted(traffic.Active, "client uses", "clients use") + " one database connection each.", "Set server.mysql_mode to pooled to share connections."
	case recent.refused:
		return "critical", "Statements are refused because no database connection becomes free.", "Look for slow statements and long transactions before raising limits.max_upstream_connections."
	case recent.WaitWorstMS >= noticeableWaitMS:
		return "warning", fmt.Sprintf("Statements waited up to %.1f seconds for a database connection.", recent.WaitWorstMS/1000), "Look for slow statements and long transactions before raising limits.max_upstream_connections."
	case pooled && database.Metadata.MaxConnections > 0 && traffic.MaxConnections > database.Metadata.MaxConnections:
		return "warning", fmt.Sprintf("The database allows %d connections, fewer than the %d configured here.", database.Metadata.MaxConnections, traffic.MaxConnections), "Lower limits.max_upstream_connections, and leave some for other programs."
	case recent.Statements >= 20 && float64(recent.Failed) >= mostlyFailing*float64(recent.Statements):
		return "warning", fmt.Sprintf("%d of the last %d statements failed.", recent.Failed, recent.Statements), "Sort the statements by failures to find the cause."
	case traffic.Active > 0:
		return "ok", fmt.Sprintf("%s %s.", counted(traffic.Active, "client shares", "clients share"), counted(open, "database connection", "database connections")), "Nothing to do."
	}
	return "ok", "Ready. No client is connected.", "Point an application at the MySQL address."
}

// tags: admin_api
func counted(count int64, one, many string) string {
	if count == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", count, many)
}

// tags: metrics, admin_api
func accelerationStatus(mode string) AccelerationStatus {
	if mode == "protocol-pooled" {
		return AccelerationStatus{
			Enabled: true,
			Mode:    "protocol-aware connection pooling",
			Reason:  "Clients share a bounded set of database connections. A client keeps one to itself only during a transaction or while it holds other private state.",
		}
	}
	return AccelerationStatus{
		Enabled: false,
		Mode:    "transparent compatibility relay",
		Reason:  "Every client has its own database connection. Set server.mysql_mode to pooled to share them.",
	}
}
