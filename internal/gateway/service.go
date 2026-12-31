// Package gateway implements the protocol-aware pooled MySQL path. Clients
// share a bounded set of database connections. A client keeps one connection to
// itself only while it holds state that no other connection has.
package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/podopodo/db_accelerator/internal/config"
	"github.com/podopodo/db_accelerator/internal/pool"
	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/relay"
	"github.com/podopodo/db_accelerator/internal/telemetry"
	"github.com/podopodo/db_accelerator/internal/upstream"
	"github.com/podopodo/db_accelerator/internal/wire"
)

const (
	loginTimeout          = 10 * time.Second
	idleConnectionTimeout = 60 * time.Second
	connectionLifetime    = 30 * time.Minute
	validateIdleAfter     = time.Second
	dialBackoff           = 200 * time.Millisecond
	outageLogInterval     = 10 * time.Second
	livenessInterval      = time.Second
	pingTrustWindow       = 5 * time.Second
	refusalMemory         = 5 * time.Second // logins are checked this long after a full queue
)

type (
	databasePool = pool.Pool[*wire.Conn]
	databaseConn = pool.Conn[*wire.Conn]
	databaseWant = pool.Want[*wire.Conn]
)

type passwordVerifier struct{ native, cachingSHA2 []byte }

type timeouts struct {
	read    time.Duration
	write   time.Duration
	control time.Duration // internal statements such as a session reset
	idle    time.Duration // client idle time
	queue   time.Duration // wait for a free database connection
	// statement limits the time until the first response byte; 0 is no limit.
	statement time.Duration
}

// rideOut is how long requests wait for a database that went away. It is a bit
// shorter than the queue timeout, so that requests still in the queue learn that
// the database is down instead of that there are too many connections.
// tags: failure_recovery, admission
func (t timeouts) rideOut() time.Duration { return t.queue * 4 / 5 }

type Service struct {
	cfg               config.Config
	database          *databasePool
	dialConfig        wire.Config
	logger            *slog.Logger
	server            *protocol.Server
	auth              *authLimiter
	clientTLS         *tls.Config
	clientCertificate *clientCertificateStore
	clientVerifier    passwordVerifier
	timeouts          timeouts
	facts             factCache
	settings          settingCache
	prepared          answerCache // of PREPARE
	variables         answerCache // of statements that read variables
	kills             chan struct{}
	telemetry         *telemetry.Recorder
	sessions          sessionList

	mu       sync.Mutex
	listener net.Listener
	cancel   context.CancelFunc
	done     chan error

	reasonMu         sync.Mutex
	rejectionReasons map[string]uint64
	pinReasons       map[string]uint64
	heldNow          map[string]uint64
	peakHeld         int64 // since the last sample

	faultMu              sync.Mutex
	beforeCommitResponse func() error

	lastUpstreamReply atomic.Int64 // unix nanoseconds
	pinned            atomic.Int64
	queryErrors       atomic.Uint64
	localAnswers      atomic.Uint64
	databaseDown      atomic.Bool
	outageLoggedAt    atomic.Int64 // Unix nanoseconds
	queueRefusedAt    atomic.Int64 // Unix nanoseconds
	clientBytes       atomic.Uint64
	databaseBytes     atomic.Uint64
	sessionResets     atomic.Uint64
	settingChanges    atomic.Uint64
	resetDiscards     atomic.Uint64
	killedQueries     atomic.Uint64
	commitGeneration  atomic.Uint64
}

// New validates configuration only. The database may be down: clients get a
// clear error until it returns.
// tags: gateway_service, server_boot
func New(cfg config.Config, secrets config.Secrets, connector *upstream.Connector, logger *slog.Logger) (*Service, error) {
	if connector == nil {
		return nil, errors.New("pooled gateway requires an upstream connector")
	}
	if secrets.ClientPassword.Reveal() == "" {
		return nil, errors.New("pooled gateway requires a client password")
	}
	clientTLS, clientCertificate, err := newClientTLS(cfg.Server)
	if err != nil {
		return nil, err
	}
	_, read, write, control, err := cfg.UpstreamDurations()
	if err != nil {
		return nil, err
	}
	idle, queue, statement, err := cfg.SessionDurations()
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	service := &Service{
		cfg:               cfg,
		dialConfig:        connector.WireConfig(),
		logger:            logger,
		auth:              newAuthLimiter(),
		clientTLS:         clientTLS,
		clientCertificate: clientCertificate,
		clientVerifier: passwordVerifier{
			native:      protocol.NativePasswordVerifier(secrets.ClientPassword.Reveal()),
			cachingSHA2: protocol.CachingSHA2Verifier(secrets.ClientPassword.Reveal()),
		},
		timeouts:         timeouts{read: read, write: write, control: control, idle: idle, queue: queue, statement: statement},
		kills:            make(chan struct{}, 4),
		telemetry:        telemetry.New(),
		done:             make(chan error, 1),
		rejectionReasons: make(map[string]uint64),
		pinReasons:       make(map[string]uint64),
		heldNow:          make(map[string]uint64),
	}
	service.database, err = pool.New(pool.Config{
		MaxOpen:         cfg.Limits.MaxUpstreamConnections,
		MaxWaiting:      cfg.Limits.MaxQueuedRequests,
		MaxWaitingBytes: cfg.Limits.MaxQueuedBytes,
		IdleTimeout:     idleConnectionTimeout,
		MaxLifetime:     connectionLifetime,
		ValidateAfter:   validateIdleAfter,
		DialBackoff:     dialBackoff,
		RideOut:         service.timeouts.rideOut(),
		Full:            databaseFull,
	}, service.dial)
	if err != nil {
		return nil, err
	}
	service.server, err = protocol.NewServer(protocol.ListenerConfig{
		MaxConnections:  cfg.Limits.MaxLogicalConnections,
		MaxMessageBytes: protocol.DefaultMaxPacket,
		IdleTimeout:     loginTimeout,
		WriteTimeout:    write,
	}, protocol.HandlerFunc(service.handleClient), service.handleConnectionError)
	if err != nil {
		service.database.Close()
		return nil, err
	}
	return service, nil
}

// Start opens the listener. The parent context does not stop the service:
// Shutdown does, so open transactions can finish first.
// tags: gateway_service, server_boot
func (s *Service) Start(parent context.Context) error {
	listener, err := net.Listen("tcp", s.cfg.Server.MySQLListen)
	if err != nil {
		return fmt.Errorf("open pooled mysql listener: %w", err)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	s.mu.Lock()
	if s.listener != nil {
		s.mu.Unlock()
		cancel()
		_ = listener.Close()
		return errors.New("pooled mysql listener already started")
	}
	s.listener = listener
	s.cancel = cancel
	s.mu.Unlock()
	go func() { s.done <- s.server.Serve(ctx, listener) }()
	go s.sample(ctx)
	s.telemetry.Event("info", "started", "Accepting MySQL clients on "+listener.Addr().String())
	if _, err := s.serverFacts(ctx); err != nil {
		s.logger.Warn("database is not reachable yet; clients are refused until it is", "error", err)
	}
	return nil
}

// Shutdown stops accepting clients and lets running statements and open
// transactions finish until ctx ends. Whatever remains is then cut off and the
// database rolls it back.
// tags: gateway_service, server_shutdown
func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.cancel
	s.mu.Unlock()
	if cancel == nil {
		s.database.Close()
		return nil
	}
	s.telemetry.Event("info", "draining", "Shutting down: open transactions may finish, new clients are refused")
	drainErr := s.server.Drain(ctx)
	cancel()
	defer s.database.Close()
	select {
	case err := <-s.done:
		if err != nil {
			return err
		}
	case <-time.After(5 * time.Second):
		return errors.New("client sessions did not stop")
	}
	if drainErr != nil {
		s.logger.Warn("shutdown deadline cut off open client work", "error", drainErr)
	}
	return nil
}

// tags: gateway_service
func (s *Service) Address() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return s.cfg.Server.MySQLListen
	}
	return s.listener.Addr().String()
}

// tags: gateway_service, metrics
func (s *Service) Snapshot() relay.Snapshot {
	stats := s.database.Stats()
	return relay.Snapshot{
		Mode:               "protocol-pooled",
		ListenAddress:      s.Address(),
		UpstreamAddress:    net.JoinHostPort(s.cfg.Upstream.Host, strconv.Itoa(s.cfg.Upstream.Port)),
		Active:             s.server.ActiveConnections(),
		DatabaseLinks:      int64(stats.InUse),
		IdleDatabaseLinks:  int64(stats.Idle),
		WaitingWork:        int64(stats.Waiting),
		PinnedWork:         s.pinned.Load(),
		AcceptedTotal:      s.server.AcceptedConnections(),
		RejectedTotal:      s.server.RejectedConnections(),
		DialErrorsTotal:    stats.DialErrors,
		RelayErrorsTotal:   s.queryErrors.Load(),
		ClientToDBBytes:    s.clientBytes.Load(),
		DBToClientBytes:    s.databaseBytes.Load(),
		ResetDiscardsTotal: s.resetDiscards.Load(),
		LocalAnswersTotal:  s.localAnswers.Load(),
		CancelledTotal:     s.killedQueries.Load(),
		CommitGeneration:   s.commitGeneration.Load(),
		RejectionReasons:   s.reasonSnapshot(s.rejectionReasons),
		PinReasons:         s.reasonSnapshot(s.pinReasons),
		HeldReasons:        s.reasonSnapshot(s.heldNow),
		MaxConnections:     s.cfg.Limits.MaxUpstreamConnections,
		ClientTLSMode:      s.cfg.Server.MySQLTLSMode,
		ClientTLSExpires:   s.clientCertificate.expiry(),
	}
}

// tags: gateway_service, metrics
func (s *Service) recordRejection(reason string) {
	s.reasonMu.Lock()
	s.rejectionReasons[reason]++
	s.reasonMu.Unlock()
}

// recordHold follows why a client holds its connection. An empty previous
// reason starts a hold, an empty reason ends it.
// tags: gateway_service, metrics
func (s *Service) recordHold(previous, reason string) {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	if previous == "" {
		s.peakHeld = max(s.peakHeld, s.pinned.Add(1))
		s.pinReasons[reason]++
	} else if s.heldNow[previous]--; s.heldNow[previous] == 0 {
		delete(s.heldNow, previous)
	}
	if reason == "" {
		s.pinned.Add(-1)
		return
	}
	s.heldNow[reason]++
}

// takePeakHeld returns the most connections held at once since the last call.
// tags: gateway_service, metrics
func (s *Service) takePeakHeld() int64 {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	peak := s.peakHeld
	s.peakHeld = s.pinned.Load()
	return peak
}

// tags: gateway_service, metrics
func (s *Service) reasonSnapshot(source map[string]uint64) map[string]uint64 {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	copied := make(map[string]uint64, len(source))
	for reason, count := range source {
		copied[reason] = count
	}
	return copied
}

// tags: gateway_service
func (s *Service) handleConnectionError(info protocol.ConnectionInfo, err error) {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) || errors.Is(err, protocol.ErrDraining) {
		return
	}
	// These come in thousands during an outage. They are counted, and the cause
	// is logged once in a while.
	if errors.Is(err, errRefused) || isUnavailable(err) || errors.Is(err, pool.ErrQueueFull) || errors.Is(err, pool.ErrWaitTimeout) {
		return
	}
	s.logger.Warn("pooled mysql client ended", "connection_id", info.ID, "remote", info.RemoteAddr, "error", err)
}

// tags: fault_injection
func (s *Service) runBeforeCommitResponse() error {
	s.faultMu.Lock()
	hook := s.beforeCommitResponse
	s.faultMu.Unlock()
	if hook == nil {
		return nil
	}
	return hook()
}
