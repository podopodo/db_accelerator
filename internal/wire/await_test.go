package wire

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// tags: upstream_wire
func TestAwaitResponsePollsUntilDataArrives(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	if err := c.WriteCommand([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	response := newFrames(1).add(okPayload(4, 0, 2, 0))
	polls := 0
	started := time.Now()
	err := c.AwaitResponse(context.Background(), 10*time.Second, 20*time.Millisecond, func() error {
		if polls++; polls == 4 {
			_, err := server.Write(response.data)
			return err
		}
		return nil
	})
	if elapsed := time.Since(started); err != nil || polls != 4 || elapsed < 80*time.Millisecond {
		t.Fatalf("err=%v polls=%d elapsed=%s", err, polls, elapsed)
	}
	// Buffered data answers at once, even when the context has ended.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.AwaitResponse(ended, time.Nanosecond, 0, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond) // a deadline left behind would fire now
	var sink bytes.Buffer
	if summary, err := c.Forward(&sink, ShapeQuery, 1, 0, nil); err != nil || summary.AffectedRows != 4 || !bytes.Equal(sink.Bytes(), response.data) {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
}

// tags: upstream_wire
// Giving up leaves the connection waiting, so the caller can kill the
// statement and still read its answer.
func TestAwaitResponseGivesUpWithoutBreaking(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	if err := c.WriteCommand([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.AwaitResponse(context.Background(), 30*time.Millisecond, 0, nil); !errors.Is(err, ErrResponseTimeout) {
		t.Fatalf("limit: %v", err)
	}
	stop := errors.New("client went away")
	if err := c.AwaitResponse(context.Background(), 0, 10*time.Millisecond, func() error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("poll: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	started := time.Now()
	if err := c.AwaitResponse(ctx, 0, 0, nil); !errors.Is(err, context.Canceled) || time.Since(started) > time.Second {
		t.Fatalf("cancel: %v after %s", err, time.Since(started))
	}
	if err := c.AwaitResponse(ctx, 0, 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("already cancelled: %v", err)
	}
	expired, cancelExpired := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelExpired()
	if err := c.AwaitResponse(expired, time.Minute, time.Minute, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("context deadline: %v", err)
	}
	if c.Broken() {
		t.Fatal("giving up broke the connection")
	}

	if _, err := server.Write(newFrames(1).add(okPayload(0, 0, 2, 0)).data); err != nil {
		t.Fatal(err)
	}
	if err := c.AwaitResponse(context.Background(), 5*time.Second, 0, nil); err != nil {
		t.Fatal(err)
	}
	if summary, err := c.Forward(nil, ShapeQuery, 1, 0, nil); err != nil || !summary.OK || c.Broken() {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
}

// tags: upstream_wire
func TestAwaitResponseCancellationRace(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	response := newFrames(1).add(okPayload(0, 0, 2, 0)).data
	for round := 0; round < 300; round++ {
		if err := c.WriteCommand([]byte{3}, 0); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go cancel()
		go func() { _, _ = server.Write(response) }()
		if err := c.AwaitResponse(ctx, 0, 0, nil); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		// A late interrupt must not leave a deadline that fails this read.
		if _, err := c.Forward(nil, ShapeQuery, 1, 0, nil); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		cancel()
	}
}

// tags: upstream_wire
func TestAwaitResponseDisconnect(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	if err := c.WriteCommand([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	_ = server.(*net.TCPConn).CloseWrite()
	err := c.AwaitResponse(context.Background(), 5*time.Second, 0, nil)
	wantNetError(t, err, false)
	if !c.Broken() {
		t.Fatal("a disconnected connection is not broken")
	}
	if err := c.AwaitResponse(context.Background(), 0, 0, nil); !errors.Is(err, ErrBroken) {
		t.Fatalf("second wait: %v", err)
	}
}

// slowConn delivers every write in small delayed pieces, so read deadlines
// fire in the middle of TLS records and packet headers.
type slowConn struct {
	net.Conn
	slow bool
}

// tags: upstream_wire
func (s *slowConn) Write(data []byte) (int, error) {
	if !s.slow {
		return s.Conn.Write(data)
	}
	for sent := 0; sent < len(data); sent += 7 {
		if _, err := s.Conn.Write(data[sent:min(sent+7, len(data))]); err != nil {
			return sent, err
		}
		time.Sleep(4 * time.Millisecond)
	}
	return len(data), nil
}

// tags: upstream_wire
func TestAwaitResponseKeepsBytesAcrossDeadlines(t *testing.T) {
	response := newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(2, 0), rowPayload("value"), eofPayload(2, 0)).data
	for _, version := range []uint16{0, tls.VersionTLS12, tls.VersionTLS13} {
		client, server := socketPair(t)
		c := newConn(client)
		slow := &slowConn{Conn: server}
		stream := net.Conn(slow)
		if version != 0 {
			session := tls.Server(slow, serverTLS(t, version))
			done := make(chan error, 1)
			go func() { done <- session.Handshake() }()
			secured := tls.Client(client, &tls.Config{InsecureSkipVerify: true})
			if err := secured.Handshake(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			c.stream = secured
			stream = session
		}
		if err := c.WriteCommand([]byte{3}, 0); err != nil {
			t.Fatal(err)
		}
		slow.slow = true
		written := make(chan error, 1)
		go func() {
			_, err := stream.Write(response)
			written <- err
		}()
		polls := 0
		if err := c.AwaitResponse(context.Background(), 10*time.Second, time.Millisecond, func() error { polls++; return nil }); err != nil {
			t.Fatalf("version %x: %v", version, err)
		}
		if version != 0 && polls < 3 {
			t.Fatalf("version %x: only %d deadlines fired inside the record", version, polls)
		}
		var sink bytes.Buffer
		if _, err := c.Forward(&sink, ShapeQuery, 1, 5*time.Second, nil); err != nil || !bytes.Equal(sink.Bytes(), response) {
			t.Fatalf("version %x: err=%v\n got %x\nwant %x", version, err, sink.Bytes(), response)
		}
		if err := <-written; err != nil {
			t.Fatal(err)
		}
	}
}

// tags: upstream_wire
func TestForwardProgressTimeout(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	if err := c.WriteCommand([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	head := newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(2, 0))
	go func() {
		// Slower than the limit in total, never silent for as long as it.
		for _, char := range head.data {
			_, _ = server.Write([]byte{char})
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var sink bytes.Buffer
	summary, err := c.Forward(&sink, ShapeQuery, 1, 300*time.Millisecond, nil)
	wantNetError(t, err, true)
	if !c.Broken() || summary.PartialPacket || summary.NextSequence != 4 || !bytes.Equal(sink.Bytes(), head.data) {
		t.Fatalf("summary=%+v broken=%t forwarded=%x", summary, c.Broken(), sink.Bytes())
	}
}

// tags: upstream_wire
// A slow client must not be mistaken for a silent server.
func TestForwardProgressIgnoresSinkTime(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	if err := c.WriteCommand([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	response := newFrames(1).add([]byte{1}, columnPayload("a"), eofPayload(2, 0), make([]byte, 200<<10), eofPayload(2, 0))
	go func() { _, _ = server.Write(response.data) }()
	sink := sinkFunc(func(data []byte) (int, error) {
		time.Sleep(60 * time.Millisecond)
		return len(data), nil
	})
	if _, err := c.Forward(sink, ShapeQuery, 1, 300*time.Millisecond, nil); err != nil {
		t.Fatal(err)
	}
}

type sinkFunc func([]byte) (int, error)

// tags: upstream_wire
func (f sinkFunc) Write(data []byte) (int, error) { return f(data) }

// tags: upstream_wire
func TestForwardLeavesNoDeadlineBehind(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	response := newFrames(1).add(okPayload(0, 0, 2, 0)).data
	for _, delay := range []time.Duration{0, 400 * time.Millisecond} {
		if err := c.WriteCommand([]byte{3}, 0); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(delay, func() { _, _ = server.Write(response) })
		progress := 300 * time.Millisecond
		if delay > 0 {
			progress = 0
		}
		if _, err := c.Forward(nil, ShapeQuery, 1, progress, nil); err != nil {
			t.Fatalf("after %s: %v", delay, err)
		}
	}
}

// A connection registers with a context once, however many statements run under
// it, and forgets it when it moves to another one or closes.
// tags: upstream_wire
func TestInterruptFollowsTheContextOfTheConnection(t *testing.T) {
	client, server := socketPair(t)
	c := newConn(client)
	first, cancelFirst := context.WithCancel(context.Background())
	second, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	answer := func(ctx context.Context) {
		t.Helper()
		if err := c.WriteCommand([]byte{protocol.CommandPing}, time.Second); err != nil {
			t.Fatal(err)
		}
		if _, err := server.Write(newFrames(1).add(okPayload(0, 0, 2, 0)).data); err != nil {
			t.Fatal(err)
		}
		if err := c.AwaitResponse(ctx, time.Minute, time.Minute, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Forward(nil, ShapeSimple, 1, time.Second, nil); err != nil {
			t.Fatal(err)
		}
	}
	answer(first)
	registered := c.interrupt.done
	answer(first)
	if c.interrupt.done != registered || registered != first.Done() {
		t.Fatal("the second wait registered again")
	}
	answer(second)
	cancelFirst() // no longer concerns this connection
	time.Sleep(10 * time.Millisecond)
	answer(second)

	// The context ends between two waits, and during one.
	answer(context.Background())
	if err := c.AwaitResponse(first, 0, 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait under an ended context: %v", err)
	}
	answer(second)
	time.AfterFunc(10*time.Millisecond, cancelSecond)
	if err := c.AwaitResponse(second, 0, 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait under a context that ends: %v", err)
	}
	answer(context.Background())

	third, cancelThird := context.WithCancel(context.Background())
	answer(third)
	_ = c.Close()
	if c.interrupt.stop() {
		t.Fatal("a closed connection stayed registered with its context")
	}
	cancelThird()
}

// Deadlines move only when the current one no longer fits.
// tags: upstream_wire
func TestDeadlinesAreKeptBetweenCommands(t *testing.T) {
	raw := &countingDeadlines{}
	c := newConn(raw)
	for range 100 {
		if err := c.limitWrite(time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if raw.set != 1 || time.Until(raw.last) < time.Minute {
		t.Fatalf("%d deadlines, the last in %s", raw.set, time.Until(raw.last))
	}
	_ = c.limitWrite(time.Second) // much earlier
	_ = c.limitWrite(time.Minute) // much later
	if raw.set != 3 {
		t.Fatalf("%d deadlines after two different limits", raw.set)
	}
	for range 2 {
		if err := c.limitWrite(0); err != nil || !raw.last.IsZero() || raw.set != 4 {
			t.Fatalf("no limit: %v %s, set %d times", err, raw.last, raw.set)
		}
	}
}

type countingDeadlines struct {
	memoryConn
	set  int
	last time.Time
}

// tags: testkit
func (c *countingDeadlines) SetWriteDeadline(until time.Time) error {
	c.set, c.last = c.set+1, until
	return nil
}
