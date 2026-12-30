package gateway

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/podopodo/db_accelerator/internal/upstream"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// tags: performance, testkit
func benchmarkTargets(b *testing.B) (direct, accelerated wire.Config) {
	b.Helper()
	prefix := os.Getenv("DBA_TEST_SERVER_PREFIX")
	if prefix == "" {
		b.Skip("set DBA_TEST_SERVER_PREFIX to enable the gateway benchmarks")
	}
	cfg, secrets := gatewayIntegrationConfiguration(b, prefix)
	cfg.Upstream.Database = "information_schema"
	cfg.Server.MySQLListen = "127.0.0.1:0"
	cfg.Limits.MaxUpstreamConnections = 16
	connector, err := upstream.New(cfg, secrets)
	if err != nil {
		b.Fatal(err)
	}
	service, err := New(cfg, secrets, connector, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		b.Fatal(err)
	}
	if err := service.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = service.Shutdown(ctx)
	})
	direct = connector.WireConfig()
	accelerated = wire.Config{Address: service.Address(), User: cfg.Server.MySQLClientUser, Password: secrets.ClientPassword.Reveal(), DialTimeout: 5 * time.Second}
	return direct, accelerated
}

// tags: performance
func BenchmarkIntegrationQuery(b *testing.B) {
	direct, accelerated := benchmarkTargets(b)
	for name, target := range map[string]wire.Config{"direct": direct, "gateway": accelerated} {
		b.Run(name, func(b *testing.B) {
			conn := benchmarkDial(b, target)
			defer conn.Quit()
			b.ResetTimer()
			for range b.N {
				if _, err := conn.Exec(context.Background(), "SELECT 1"); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"_parallel", func(b *testing.B) {
			b.RunParallel(func(loop *testing.PB) {
				conn := benchmarkDial(b, target)
				defer conn.Quit()
				for loop.Next() {
					if _, err := conn.Exec(context.Background(), "SELECT 1"); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

// BenchmarkIntegrationRequest is one web request: connect, set the session up,
// run a query, leave. It runs one request at a time, because every request uses
// up a local TCP port for a while.
// tags: performance
func BenchmarkIntegrationRequest(b *testing.B) {
	direct, accelerated := benchmarkTargets(b)
	for name, target := range map[string]wire.Config{"direct": direct, "gateway": accelerated} {
		b.Run(name, func(b *testing.B) {
			for range b.N {
				conn := benchmarkDial(b, target)
				for _, query := range []string{"SET NAMES utf8mb4 COLLATE utf8mb4_unicode_ci", "SET SESSION sql_mode='NO_ENGINE_SUBSTITUTION'", "SELECT 1"} {
					if _, err := conn.Exec(context.Background(), query); err != nil {
						b.Fatal(err)
					}
				}
				conn.Quit()
			}
		})
	}
}

// tags: performance, testkit
func benchmarkDial(b *testing.B, target wire.Config) *wire.Conn {
	b.Helper()
	conn, err := wire.Dial(context.Background(), target)
	if err != nil {
		b.Fatal(err)
	}
	return conn
}
