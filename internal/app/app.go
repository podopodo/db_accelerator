// Package app composes process lifecycle and foundation services.
package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/podopodo/db_accelerator/internal/buildinfo"
	"github.com/podopodo/db_accelerator/internal/config"
	"github.com/podopodo/db_accelerator/internal/control"
	"github.com/podopodo/db_accelerator/internal/gateway"
	"github.com/podopodo/db_accelerator/internal/lifecycle"
	"github.com/podopodo/db_accelerator/internal/relay"
	"github.com/podopodo/db_accelerator/internal/upstream"
)

type App struct {
	cfg       config.Config
	secrets   config.Secrets
	logger    *slog.Logger
	state     *lifecycle.Manager
	ready     chan struct{}
	readyOnce sync.Once
	mu        sync.RWMutex
	adminAddr string
}

type mysqlService interface {
	Start(context.Context) error
	Shutdown(context.Context) error
	Address() string
	Snapshot() relay.Snapshot
}

// tags: server_boot
func New(cfg config.Config, secrets config.Secrets, logger *slog.Logger) *App {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	return &App{
		cfg:     cfg,
		secrets: secrets,
		logger:  logger,
		state:   lifecycle.New(time.Now()),
		ready:   make(chan struct{}),
	}
}

// tags: server_boot
func (a *App) Ready() <-chan struct{} { return a.ready }

// tags: server_boot
func (a *App) State() *lifecycle.Manager { return a.state }

// tags: server_boot, admin_api
func (a *App) AdminAddress() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.adminAddr
}

// Run serves the foundation control endpoints until the context is cancelled.
// tags: server_boot, server_shutdown
func (a *App) Run(ctx context.Context) error {
	if err := os.MkdirAll(a.cfg.Server.DataDir, 0o700); err != nil {
		_ = a.state.Transition(lifecycle.Failed, "create data directory", time.Now())
		return err
	}

	var trafficService mysqlService
	var connector *upstream.Connector
	var err error
	if a.cfg.Upstream.Enabled {
		connectLimit, _, _, _, durationErr := a.cfg.UpstreamDurations()
		if durationErr != nil {
			_ = a.state.Transition(lifecycle.Failed, "parse upstream duration", time.Now())
			return durationErr
		}
		connector, err = upstream.New(a.cfg, a.secrets)
		if err != nil {
			_ = a.state.Transition(lifecycle.Failed, "configure upstream", time.Now())
			return err
		}
		if strings.EqualFold(a.cfg.Server.MySQLMode, "pooled") {
			trafficService, err = gateway.New(a.cfg, a.secrets, connector, a.logger)
		} else {
			trafficService, err = relay.New(relay.Config{
				ListenAddress:   a.cfg.Server.MySQLListen,
				UpstreamAddress: net.JoinHostPort(a.cfg.Upstream.Host, strconv.Itoa(a.cfg.Upstream.Port)),
				MaxConnections:  a.cfg.Limits.MaxUpstreamConnections,
				DialTimeout:     connectLimit,
			})
		}
		if err != nil {
			_ = a.state.Transition(lifecycle.Failed, "configure mysql service", time.Now())
			return err
		}
		if err := trafficService.Start(ctx); err != nil {
			_ = a.state.Transition(lifecycle.Failed, "open mysql relay", time.Now())
			return err
		}
	}

	listener, err := net.Listen("tcp", a.cfg.Server.AdminListen)
	if err != nil {
		if trafficService != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = trafficService.Shutdown(shutdownCtx)
			cancel()
		}
		_ = a.state.Transition(lifecycle.Failed, "open admin listener", time.Now())
		return err
	}
	a.mu.Lock()
	a.adminAddr = listener.Addr().String()
	a.mu.Unlock()

	runtime := control.NewRuntime(a.state, a.cfg, trafficService, connector, time.Now().UTC())
	runtime.Start(ctx)
	server := &http.Server{
		Handler:           control.AppHandler(a.state, buildinfo.Current(), runtime, a.secrets.AdminToken.Reveal()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	serveResult := make(chan error, 1)
	go func() {
		serveResult <- server.Serve(listener)
	}()

	if err := a.state.Transition(lifecycle.Ready, "foundation services ready", time.Now()); err != nil {
		_ = listener.Close()
		return err
	}
	a.readyOnce.Do(func() { close(a.ready) })
	a.logger.Info("accelerator ready", "admin_listen", listener.Addr().String(), "admin_auth", a.secrets.AdminToken.Reveal() != "", "version", buildinfo.Version)
	if trafficService != nil {
		a.logger.Info("mysql service ready", "mysql_listen", trafficService.Address(), "upstream", a.cfg.Upstream.Host, "mode", trafficService.Snapshot().Mode)
	}

	select {
	case <-ctx.Done():
		_ = a.state.Transition(lifecycle.Draining, "shutdown requested", time.Now())
	case serveErr := <-serveResult:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			_ = a.state.Transition(lifecycle.Failed, "admin server failed", time.Now())
			return serveErr
		}
		_ = a.state.Transition(lifecycle.Draining, "admin server stopped", time.Now())
	}

	if err := a.shutdown(trafficService, server); err != nil {
		_ = a.state.Transition(lifecycle.Failed, "graceful shutdown failed", time.Now())
		return err
	}
	if err := a.state.Transition(lifecycle.Stopped, "shutdown complete", time.Now()); err != nil {
		return err
	}
	a.logger.Info("accelerator stopped")
	return nil
}

// shutdown lets database clients finish first. The console stays available
// until then, so an operator can watch the drain.
// tags: server_shutdown
func (a *App) shutdown(traffic mysqlService, admin *http.Server) error {
	limit, err := a.cfg.ShutdownDuration()
	if err != nil {
		return err
	}
	var trafficErr error
	if traffic != nil {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		trafficErr = traffic.Shutdown(ctx)
		cancel()
		if errors.Is(trafficErr, context.Canceled) {
			trafficErr = nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := admin.Shutdown(ctx); err != nil {
		_ = admin.Close() // only console requests are cut off
	}
	return trafficErr
}
