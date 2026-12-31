package mysql

import (
	"context"
	"errors"
	"net"
	"runtime"
	"testing"
	"time"
)

type testServer struct {
	server *Server
	cancel context.CancelFunc
	result chan error
	addr   string
}

// tags: client_protocol
func startTestServer(t *testing.T, config ListenerConfig, handler HandlerFunc) *testServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(config, handler, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	running := &testServer{server: server, cancel: cancel, result: make(chan error, 1), addr: listener.Addr().String()}
	go func() { running.result <- server.Serve(ctx, listener) }()
	t.Cleanup(cancel)
	return running
}

// tags: client_protocol
func dialTestServer(t *testing.T, address string) (net.Conn, *Codec) {
	t.Helper()
	connection, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	codec, _ := NewCodec(1 << 20)
	return connection, codec
}

// An idle session ends at once; one with open work may finish it.
// tags: client_protocol, server_shutdown
func TestDrainEndsIdleSessionsAndLetsOpenWorkFinish(t *testing.T) {
	ready := make(chan struct{}, 2)
	ended := make(chan error, 2)
	running := startTestServer(t, ListenerConfig{MaxConnections: 4, MaxMessageBytes: 1 << 20, IdleTimeout: time.Minute}, func(_ context.Context, client *Client) error {
		first, err := client.ReadMessage()
		if err != nil {
			return err
		}
		busy := string(first.Payload) == "busy"
		ready <- struct{}{}
		for {
			message, err := client.ReadCommand(!busy)
			if err != nil {
				ended <- err
				return err
			}
			if string(message.Payload) == "commit" {
				busy = false
			}
			if _, err := client.WriteMessage(1, []byte("ok")); err != nil {
				return err
			}
		}
	})
	idle, idleCodec := dialTestServer(t, running.addr)
	busy, busyCodec := dialTestServer(t, running.addr)
	if _, err := idleCodec.WriteMessage(idle, 0, []byte("idle")); err != nil {
		t.Fatal(err)
	}
	if _, err := busyCodec.WriteMessage(busy, 0, []byte("busy")); err != nil {
		t.Fatal(err)
	}
	<-ready
	<-ready
	drained := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		drained <- running.server.Drain(ctx)
	}()
	if err := <-ended; !errors.Is(err, ErrDraining) {
		t.Fatalf("idle session ended with %v", err)
	}
	if late, err := net.DialTimeout("tcp", running.addr, 200*time.Millisecond); err == nil {
		_ = late.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := late.Read(make([]byte, 1)); err == nil {
			t.Fatal("draining server served a new client")
		}
		_ = late.Close()
	}
	for _, command := range []string{"insert", "commit"} {
		// A slow upload that spans the drain must survive too.
		frame := append([]byte{byte(len(command)), 0, 0, 0}, command...)
		if _, err := busy.Write(frame[:5]); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Millisecond)
		if _, err := busy.Write(frame[5:]); err != nil {
			t.Fatal(err)
		}
		if reply, err := busyCodec.ReadMessage(busy); err != nil || string(reply.Payload) != "ok" {
			t.Fatalf("%s during drain: %q %v", command, reply.Payload, err)
		}
	}
	if err := <-ended; !errors.Is(err, ErrDraining) {
		t.Fatalf("busy session ended with %v", err)
	}
	if err := <-drained; err != nil {
		t.Fatalf("drain: %v", err)
	}
	if err := <-running.result; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

// tags: client_protocol, server_shutdown
func TestDrainDeadlineThenCancelCutsOffStuckSessions(t *testing.T) {
	entered := make(chan struct{})
	running := startTestServer(t, ListenerConfig{MaxConnections: 1, MaxMessageBytes: 1024, IdleTimeout: time.Minute}, func(_ context.Context, client *Client) error {
		close(entered)
		_, err := client.ReadCommand(false)
		return err
	})
	dialTestServer(t, running.addr)
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := running.server.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain = %v", err)
	}
	running.cancel()
	select {
	case <-running.result:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not cut off the stuck session")
	}
}

// tags: client_protocol, failure_recovery
func TestAliveDetectsClosedPeerAndKeepsPipelinedBytes(t *testing.T) {
	step := make(chan struct{})
	result := make(chan error, 3)
	running := startTestServer(t, ListenerConfig{MaxConnections: 1, MaxMessageBytes: 1024, IdleTimeout: time.Minute}, func(_ context.Context, client *Client) error {
		result <- client.Alive()
		<-step
		time.Sleep(20 * time.Millisecond)
		result <- client.Alive()
		message, err := client.ReadCommand(true)
		if err != nil || string(message.Payload) != "next" {
			t.Errorf("pipelined command = %q %v", message.Payload, err)
		}
		<-step
		time.Sleep(20 * time.Millisecond)
		result <- client.Alive()
		return nil
	})
	connection, codec := dialTestServer(t, running.addr)
	if err := <-result; err != nil {
		t.Fatalf("quiet client reported dead: %v", err)
	}
	if _, err := codec.WriteMessage(connection, 0, []byte("next")); err != nil {
		t.Fatal(err)
	}
	step <- struct{}{}
	if err := <-result; err != nil {
		t.Fatalf("client with pending bytes reported dead: %v", err)
	}
	_ = connection.Close()
	step <- struct{}{}
	if err := <-result; err == nil {
		t.Fatal("closed client reported alive")
	}
}

// A peer that has not logged in must not make the server reserve its claimed
// message size.
// tags: client_protocol, auth
func TestLoginPhaseBoundsMessageSize(t *testing.T) {
	result := make(chan error, 1)
	running := startTestServer(t, ListenerConfig{MaxConnections: 1, MaxMessageBytes: DefaultMaxPacket, IdleTimeout: time.Second}, func(_ context.Context, client *Client) error {
		_, err := client.ReadMessage()
		result <- err
		return err
	})
	connection, _ := dialTestServer(t, running.addr)
	if _, err := connection.Write([]byte{0xff, 0xff, 0x7f, 0}); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("oversized login message: %v", err)
	}
}

// tags: client_protocol
func TestReadGrowsWithReceivedBytesNotClaimedLength(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	codec, _ := NewCodec(DefaultMaxPacket)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	done := make(chan error, 1)
	go func() {
		_, err := codec.ReadMessage(server)
		done <- err
	}()
	if _, err := client.Write([]byte{0xf0, 0xff, 0xff, 0}); err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	if err := <-done; err == nil {
		t.Fatal("truncated message accepted")
	}
	runtime.ReadMemStats(&after)
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 4<<20 {
		t.Fatalf("allocated %d bytes for a message that never arrived", grown)
	}
}

// tags: client_protocol
func TestIdleDeadlineMovesRarelyAndNeverComesEarly(t *testing.T) {
	var until, last time.Time
	moved := 0
	set := func(at time.Time) error {
		moved, last = moved+1, at
		return nil
	}
	for range 1000 {
		if err := keepDeadline(&until, time.Hour, set); err != nil {
			t.Fatal(err)
		}
	}
	if left := time.Until(last); moved != 1 || left < time.Hour || left > time.Hour+2*maxDeadlineSlack {
		t.Fatalf("moved %d times, last to %s from now", moved, left)
	}
	until = time.Now().Add(time.Hour - time.Second)
	if _ = keepDeadline(&until, time.Hour, set); moved != 2 {
		t.Fatal("a deadline that comes too early was kept")
	}
}

// Pending looks only a moment ahead although a far deadline is set, and the
// next command is still awaited with the far one.
// tags: client_protocol
func TestPendingWaitsOnlyForItsOwnTime(t *testing.T) {
	result := make(chan string, 4)
	running := startTestServer(t, ListenerConfig{MaxConnections: 1, MaxMessageBytes: 1 << 20, IdleTimeout: time.Hour}, func(ctx context.Context, client *Client) error {
		if _, err := client.ReadCommand(true); err != nil {
			return err
		}
		started := time.Now()
		pending, err := client.Pending(20 * time.Millisecond)
		if elapsed := time.Since(started); pending || err != nil || elapsed < 15*time.Millisecond || elapsed > 2*time.Second {
			result <- "silent client: " + elapsed.String()
		}
		if _, err := client.WriteMessage(1, []byte{0}); err != nil {
			return err
		}
		message, err := client.ReadCommand(true)
		if err != nil {
			result <- "command after a pause: " + err.Error()
			return err
		}
		result <- string(message.Payload)
		return nil
	})
	connection, codec := dialTestServer(t, running.addr)
	if _, err := codec.WriteMessage(connection, 0, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if _, err := codec.ReadMessage(connection); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := codec.WriteMessage(connection, 0, []byte("two")); err != nil {
		t.Fatal(err)
	}
	if got := <-result; got != "two" {
		t.Fatal(got)
	}
}
