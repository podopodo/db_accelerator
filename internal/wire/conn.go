// Package wire is the database side of the gateway: a native MySQL and MariaDB
// client connection whose response packets are forwarded byte for byte, with
// only their sequence numbers rewritten.
package wire

import (
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

const (
	bufferBytes   = 32 << 10
	quitTimeout   = 500 * time.Millisecond
	maxEmptyReads = 100
)

// maxFramePayload is a variable only so tests can exercise frame splitting
// without moving 16 MiB. Each connection copies it when created.
var maxFramePayload = protocol.MaxFramePayload

// Conn is one authenticated database connection. It is owned by one goroutine
// at a time; only Close may be called from another. Any I/O or protocol error
// marks it Broken, after which it must be closed and never reused.
type Conn struct {
	raw    net.Conn // the TCP socket; deadlines and Close always act on it
	stream net.Conn // raw, or the TLS session on top of it

	buffer     []byte // unread bytes are buffer[read:write]
	read       int
	write      int
	frameLimit int
	sequence   uint8 // next sequence number expected from, or sent to, the server

	pending bool // a command was sent and its response is not fully read
	cursor  bool // the pending command asked for a server-side cursor

	// Deadlines set on the socket; zero means none. They stay set between
	// commands and are moved only when they no longer fit, because setting one
	// for every command would cost more than parsing its response.
	readUntil  time.Time
	writeUntil time.Time
	interrupt  interrupt

	version   string
	threadID  uint32
	foundRows bool
	status    uint16
	createdAt time.Time

	broken    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// tags: upstream_wire
func newConn(raw net.Conn) *Conn {
	return &Conn{
		raw:        raw,
		stream:     raw,
		buffer:     make([]byte, bufferBytes),
		frameLimit: maxFramePayload,
		createdAt:  time.Now(),
	}
}

// tags: upstream_wire
// ServerVersion is the version from the greeting, without the 5.5.5-
// compatibility prefix some MariaDB versions add.
func (c *Conn) ServerVersion() string { return c.version }

// tags: upstream_wire
// ThreadID is the server's connection id, as used by KILL.
func (c *Conn) ThreadID() uint32 { return c.threadID }

// tags: upstream_wire
// FoundRows reports whether CLIENT_FOUND_ROWS was negotiated.
func (c *Conn) FoundRows() bool { return c.foundRows }

// tags: upstream_wire
// Broken reports whether the connection must be closed instead of reused.
func (c *Conn) Broken() bool { return c.broken.Load() }

// tags: upstream_wire
// Status returns the server status flags from the last OK or EOF packet. An
// ERR packet carries no flags, so Ping after an error to refresh them.
func (c *Conn) Status() uint16 { return c.status }

// tags: upstream_wire
// CreatedAt is when the connection was opened.
func (c *Conn) CreatedAt() time.Time { return c.createdAt }

// tags: upstream_wire
// Close closes the socket immediately. It is idempotent and may be called from
// another goroutine to abort I/O in progress.
func (c *Conn) Close() error {
	c.broken.Store(true)
	// The raw socket is closed, not the TLS session, because a TLS close first
	// tries to write an alert and can block on a stalled peer.
	c.closeOnce.Do(func() {
		c.closeErr = c.raw.Close()
		c.interrupt.release()
	})
	return c.closeErr
}

// tags: upstream_wire
// Quit tells the server goodbye when the connection is idle, then closes it.
func (c *Conn) Quit() {
	if !c.pending {
		_ = c.WriteCommandNoReply([]byte{protocol.CommandQuit}, quitTimeout)
	}
	_ = c.Close()
}

// tags: upstream_wire
// WriteCommand sends one command message starting at sequence 0. timeout
// limits the whole write, give or take a quarter; zero means no limit. The
// response must be read with Forward before the next command.
func (c *Conn) WriteCommand(payload []byte, timeout time.Duration) error {
	if err := c.WriteCommandNoReply(payload, timeout); err != nil {
		return err
	}
	c.pending = true
	return nil
}

// tags: upstream_wire
// WriteCommandNoReply is WriteCommand for commands the server never answers,
// such as COM_STMT_CLOSE and COM_STMT_SEND_LONG_DATA.
func (c *Conn) WriteCommandNoReply(payload []byte, timeout time.Duration) error {
	if c.broken.Load() {
		return ErrBroken
	}
	if len(payload) == 0 {
		return errors.New("wire: empty command")
	}
	if c.pending {
		return c.fail(violation("command sent before the previous response was read"))
	}
	c.sequence = 0
	c.cursor = payload[0] == protocol.CommandStmtExecute && len(payload) > 5 && payload[5] != 0
	return c.writeMessage(payload, timeout)
}

// tags: upstream_wire
// writeMessage sends one message at the current sequence, split into frames.
func (c *Conn) writeMessage(payload []byte, timeout time.Duration) error {
	if c.read != c.write {
		return c.fail(violation("server sent %d unexpected bytes", c.write-c.read))
	}
	c.read, c.write = 0, 0
	if err := c.limitWrite(timeout); err != nil {
		return err
	}
	for {
		size := min(len(payload), c.frameLimit)
		if err := c.writeFrame(payload[:size]); err != nil {
			return c.fail(fmt.Errorf("wire: write to server: %w", err))
		}
		payload = payload[size:]
		if size < c.frameLimit {
			return nil
		}
	}
}

// tags: upstream_wire
// writeFrame borrows the read buffer, which is empty while a command is being
// written, to send the header and the start of the payload in one write.
func (c *Conn) writeFrame(payload []byte) error {
	c.buffer[0], c.buffer[1], c.buffer[2] = byte(len(payload)), byte(len(payload)>>8), byte(len(payload)>>16)
	c.buffer[3] = c.sequence
	c.sequence++
	copied := copy(c.buffer[headerBytes:], payload)
	if _, err := c.stream.Write(c.buffer[:headerBytes+copied]); err != nil {
		return err
	}
	if copied == len(payload) {
		return nil
	}
	_, err := c.stream.Write(payload[copied:])
	return err
}

// tags: upstream_wire
// fill blocks until size unread bytes are contiguous in the buffer. silence is
// the longest wait for each read, give or take a quarter; zero means no limit.
func (c *Conn) fill(size int, silence time.Duration) error {
	if c.write-c.read >= size {
		return nil
	}
	if c.read == c.write {
		c.read, c.write = 0, 0
	} else if len(c.buffer)-c.read < size {
		c.write = copy(c.buffer, c.buffer[c.read:c.write])
		c.read = 0
	}
	for c.write-c.read < size {
		var earliest, latest time.Time
		if silence > 0 {
			now := time.Now()
			earliest, latest = now.Add(silence), now.Add(silence+silence/4)
		}
		if err := c.limitRead(earliest, latest); err != nil {
			return err
		}
		if err := c.readMore(); err != nil {
			return c.fail(fmt.Errorf("wire: read from server: %w", err))
		}
	}
	return nil
}

// tags: upstream_wire
// readMore performs one read that returns data or an error.
func (c *Conn) readMore() error {
	for attempt := 0; attempt < maxEmptyReads; attempt++ {
		count, err := c.stream.Read(c.buffer[c.write:])
		c.write += count
		if count > 0 {
			return nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			// Callers classify network failures by net.Error, which a bare EOF is not.
			return &net.OpError{Op: "read", Net: "tcp", Addr: c.raw.RemoteAddr(), Err: io.ErrUnexpectedEOF}
		}
		if err != nil {
			return err
		}
	}
	return io.ErrNoProgress
}

// tags: upstream_wire
// limitRead makes the next read give up at some time from earliest to latest. A
// zero latest means no limit.
func (c *Conn) limitRead(earliest, latest time.Time) error {
	if latest.IsZero() && c.readUntil.IsZero() ||
		!latest.IsZero() && !c.readUntil.Before(earliest) && !c.readUntil.After(latest) {
		return nil
	}
	if err := c.raw.SetReadDeadline(latest); err != nil {
		return c.fail(fmt.Errorf("wire: set read deadline: %w", err))
	}
	c.readUntil = latest
	return nil
}

// tags: upstream_wire
// limitWrite makes the next write give up after timeout or up to a quarter
// later. Zero means no limit.
func (c *Conn) limitWrite(timeout time.Duration) error {
	var latest time.Time
	if timeout > 0 {
		now := time.Now()
		if !c.writeUntil.Before(now.Add(timeout)) && !c.writeUntil.After(now.Add(timeout+timeout/4)) {
			return nil
		}
		latest = now.Add(timeout + timeout/4)
	} else if c.writeUntil.IsZero() {
		return nil
	}
	if err := c.raw.SetWriteDeadline(latest); err != nil {
		return c.fail(fmt.Errorf("wire: set write deadline: %w", err))
	}
	c.writeUntil = latest
	return nil
}

// tags: upstream_wire
// fail marks the connection broken and returns err unchanged.
func (c *Conn) fail(err error) error {
	c.broken.Store(true)
	return err
}
