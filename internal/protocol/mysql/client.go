package mysql

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const (
	clientReadBuffer  = 1 << 10
	clientWriteBuffer = 16 << 10

	// loginMessageBytes bounds memory an unauthenticated peer can make us hold.
	loginMessageBytes = 64 << 10

	// Deadlines are set up to this much later than asked, so they do not have
	// to be moved for every statement.
	maxDeadlineSlack = time.Minute
)

// ErrDraining tells a session without open work to end because the listener is
// shutting down.
var ErrDraining = errors.New("mysql listener is draining")

// Write buffers are borrowed only while a response is being written, so ten
// thousand idle clients do not hold ten thousand buffers.
var writeBuffers = sync.Pool{New: func() any { return bufio.NewWriterSize(nil, clientWriteBuffer) }}

// Client owns one accepted network connection and applies deadlines to every
// logical message operation. One goroutine uses it at a time.
type Client struct {
	connection   net.Conn
	reader       *bufio.Reader
	codec        *Codec
	sessionCodec *Codec
	idleTimeout  time.Duration
	writeTimeout time.Duration
	readUntil    time.Time // deadline ReadCommand has set; zero when another one replaced it
	writeUntil   time.Time
	info         ConnectionInfo
	draining     atomic.Bool

	// waiting is true while a read deadline may surface to the caller. Reads
	// inside a message instead survive the one interruption a drain causes.
	waiting     bool
	drainPassed bool

	writeMu sync.Mutex
	pending *bufio.Writer
}

// tags: client_protocol
func (c *Client) Info() ConnectionInfo { return c.info }

// tags: client_protocol
func (c *Client) input() *bufio.Reader {
	if c.reader == nil {
		c.reader = bufio.NewReaderSize(clientReader{client: c}, clientReadBuffer)
	}
	return c.reader
}

type clientReader struct{ client *Client }

// tags: client_protocol, server_shutdown
func (r clientReader) Read(data []byte) (int, error) {
	c := r.client
	count, err := c.connection.Read(data)
	if count > 0 || err == nil || c.waiting || c.drainPassed || !c.draining.Load() || !errors.Is(err, os.ErrDeadlineExceeded) {
		return count, err
	}
	c.drainPassed = true
	if err := c.limitRead(c.idleTimeout); err != nil {
		return 0, err
	}
	return c.connection.Read(data)
}

// limitRead makes reads give up after timeout from now.
// tags: client_protocol
func (c *Client) limitRead(timeout time.Duration) error {
	c.readUntil = time.Time{}
	return c.connection.SetReadDeadline(time.Now().Add(timeout))
}

// limitIdle is limitRead with the idle timeout and some slack. In most cases
// the deadline already set still fits.
// tags: client_protocol
func (c *Client) limitIdle() error {
	return keepDeadline(&c.readUntil, c.idleTimeout, c.connection.SetReadDeadline)
}

// keepDeadline moves the deadline in until, if necessary, to a time that is at
// least timeout away.
// tags: client_protocol
func keepDeadline(until *time.Time, timeout time.Duration, set func(time.Time) error) error {
	now := time.Now()
	if !until.Before(now.Add(timeout)) {
		return nil
	}
	*until = now.Add(timeout + min(timeout/4, maxDeadlineSlack))
	return set(*until)
}

// ReadMessage reads one message under the current idle deadline.
// tags: client_protocol
func (c *Client) ReadMessage() (Message, error) {
	if err := c.limitRead(c.idleTimeout); err != nil {
		return Message{}, err
	}
	return c.codec.ReadMessage(c.input())
}

// ReadCommand waits for the next command. During a drain it returns ErrDraining
// when mayLeave is true, and otherwise lets the session finish its open work.
// tags: client_protocol, server_shutdown
func (c *Client) ReadCommand(mayLeave bool) (Message, error) {
	for {
		if err := c.limitIdle(); err != nil {
			return Message{}, err
		}
		// The flag is set before the drain interrupts the deadline, so one of
		// the two is always noticed.
		if mayLeave && c.draining.Load() {
			return Message{}, ErrDraining
		}
		c.waiting = true
		_, err := c.input().Peek(1)
		c.waiting = false
		if err == nil {
			break
		}
		if errors.Is(err, os.ErrDeadlineExceeded) && c.draining.Load() {
			if mayLeave {
				return Message{}, ErrDraining
			}
			if !c.drainPassed {
				c.drainPassed = true
				c.readUntil = time.Time{}
				continue
			}
		}
		return Message{}, err
	}
	return c.codec.ReadMessage(c.reader)
}

// Pending reports whether the client sends something within the given time.
// tags: client_protocol
func (c *Client) Pending(within time.Duration) (bool, error) {
	if c.draining.Load() {
		return c.input().Buffered() > 0, nil
	}
	return c.peek(within)
}

// tags: client_protocol
func (c *Client) peek(within time.Duration) (bool, error) {
	if c.input().Buffered() > 0 {
		return true, nil
	}
	if err := c.limitRead(within); err != nil {
		return false, err
	}
	c.waiting = true
	_, err := c.reader.Peek(1)
	c.waiting = false
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return false, nil
	}
	return err == nil, err
}

// interrupt wakes a session that waits for its next command.
// tags: client_protocol, server_shutdown
func (c *Client) interrupt() {
	c.draining.Store(true)
	_ = c.info.transport.SetReadDeadline(time.Unix(1, 0))
}

// Authenticated ends the login phase and applies session limits.
// tags: client_protocol, auth
func (c *Client) Authenticated(idleTimeout time.Duration) {
	c.idleTimeout = idleTimeout
	c.readUntil = time.Time{}
	if c.sessionCodec != nil {
		c.codec = c.sessionCodec
	}
}

// Alive reports an error when the peer has closed the connection. It takes
// about a millisecond, so callers use it only while a statement runs long.
// tags: client_protocol, failure_recovery
func (c *Client) Alive() error {
	_, err := c.peek(time.Millisecond)
	return err
}

// Write queues already framed response bytes. Flush sends them.
// tags: client_protocol
func (c *Client) Write(frames []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.bufferedLocked().Write(frames)
}

// tags: client_protocol
func (c *Client) bufferedLocked() *bufio.Writer {
	if c.pending == nil {
		c.pending = writeBuffers.Get().(*bufio.Writer)
		c.pending.Reset(deadlineWriter{client: c})
	}
	return c.pending
}

// Flush sends every queued byte and returns the buffer to the shared pool.
// tags: client_protocol
func (c *Client) Flush() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.pending == nil {
		return nil
	}
	err := c.pending.Flush()
	c.pending.Reset(nil)
	writeBuffers.Put(c.pending)
	c.pending = nil
	return err
}

// WriteMessage frames one message, sends it, and returns the next sequence.
// tags: client_protocol
func (c *Client) WriteMessage(sequence uint8, payload []byte) (uint8, error) {
	next, err := c.QueueMessage(sequence, payload)
	if err != nil {
		return next, err
	}
	return next, c.Flush()
}

// QueueMessage frames one message without sending it yet.
// tags: client_protocol
func (c *Client) QueueMessage(sequence uint8, payload []byte) (uint8, error) {
	return c.codec.WriteMessage(c, sequence, payload)
}

type deadlineWriter struct{ client *Client }

// tags: client_protocol
func (w deadlineWriter) Write(data []byte) (int, error) {
	timeout := w.client.writeTimeout
	if timeout <= 0 {
		timeout = w.client.idleTimeout
	}
	if err := keepDeadline(&w.client.writeUntil, timeout, w.client.connection.SetWriteDeadline); err != nil {
		return 0, err
	}
	return w.client.connection.Write(data)
}

// UpgradeTLS completes a server-side TLS handshake and replaces the transport
// used by subsequent MySQL packets. It is valid only during the serialized
// protocol handshake, before command processing starts.
// tags: client_protocol, tls
func (c *Client) UpgradeTLS(ctx context.Context, config *tls.Config) error {
	if config == nil {
		return errors.New("mysql client TLS configuration is required")
	}
	// The TLS client hello may already sit in the read buffer. Hand it to the
	// TLS layer; nothing read as plaintext can be mistaken for later commands
	// because the old reader is dropped.
	buffered, err := io.ReadAll(io.LimitReader(c.input(), int64(c.input().Buffered())))
	if err != nil {
		return err
	}
	if err := c.connection.SetDeadline(time.Now().Add(c.idleTimeout)); err != nil {
		return err
	}
	secure := tls.Server(&prefixedConn{Conn: c.connection, prefix: buffered}, config)
	if err := secure.HandshakeContext(ctx); err != nil {
		return err
	}
	if err := secure.SetDeadline(time.Time{}); err != nil {
		return err
	}
	c.connection = secure
	c.reader = nil
	c.readUntil, c.writeUntil = time.Time{}, time.Time{}
	return nil
}

// prefixedConn replays bytes that were read ahead before a TLS upgrade.
type prefixedConn struct {
	net.Conn
	prefix []byte
}

// tags: client_protocol, tls
func (c *prefixedConn) Read(data []byte) (int, error) {
	if len(c.prefix) > 0 {
		count := copy(data, c.prefix)
		c.prefix = c.prefix[count:]
		return count, nil
	}
	return c.Conn.Read(data)
}

// Abort cuts the connection from another goroutine. The session notices at its
// next read or write.
// tags: client_protocol, session_list
func (c *Client) Abort() { _ = c.info.transport.Close() }

// tags: client_protocol
func (c *Client) Close() error { return c.connection.Close() }
