package pollconn

import (
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

// conn is a TCP connection whose reads poll before they park. As with the
// buffers above it, only one goroutine reads at a time.
type conn struct {
	*net.TCPConn
	raw      syscall.RawConn
	client   uint64 // number of the client, 0 for a connection to the database
	known    bool   // the client has sent something before
	receive  func(descriptor uintptr) bool
	forecast forecast
	awakeAt  time.Time // when this connection last slept or woke another thread

	data  []byte // where receive stores its result
	count int
	errno error
}

// WrapClient is Wrap for the connection of a client.
// tags: network_polling
func WrapClient(connection net.Conn) net.Conn {
	wrapped := Wrap(connection)
	if c, ok := wrapped.(*conn); ok {
		c.client = clients.Add(1)
	}
	return wrapped
}

// Wrap returns connection with polling reads, or unchanged when it is not a
// plain TCP connection.
// tags: network_polling
func Wrap(connection net.Conn) net.Conn {
	tcp, ok := connection.(*net.TCPConn)
	if !ok {
		return connection
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return connection
	}
	c := &conn{TCPConn: tcp, raw: raw, forecast: newForecast()}
	c.receive = func(descriptor uintptr) bool {
		c.count, c.errno = syscall.Read(int(descriptor), c.data)
		return true // never wait inside the callback
	}
	return c
}

// Read behaves like the Read of a TCP connection.
// tags: network_polling
func (c *conn) Read(data []byte) (int, error) {
	if len(data) == 0 {
		return c.TCPConn.Read(data)
	}
	if count, done, err := c.attempt(data); done {
		c.arrived(count, time.Now())
		return count, err
	}
	working.Add(-1)
	defer working.Add(1)
	started := time.Now()
	count, done, err := 0, false, error(nil)
	only := func() bool { return c.client != 0 && onlyActive(c.client, started) }
	if budget := c.forecast.budget(only); budget > 0 && claim(started) {
		count, done, err = c.poll(data, started, budget)
	}
	if !done {
		count, err = c.TCPConn.Read(data)
	}
	waited := time.Since(started)
	now := started.Add(waited)
	if !done {
		c.awakeAt = now
	}
	c.forecast.learn(waited)
	c.arrived(count, now)
	return count, err
}

// tags: network_polling
func (c *conn) arrived(count int, now time.Time) {
	if c.client != 0 && count > 0 {
		arrived(c.client, !c.known, now)
		c.known = true
	}
}

// poll looks for data until the budget is spent or the processor is needed,
// here or by another program.
// tags: network_polling
func (c *conn) poll(data []byte, started time.Time, budget time.Duration) (count int, done bool, err error) {
	defer polling.Add(-1)
	waited := time.Duration(0)
	for !done && waited <= budget && !crowded() {
		if now := started.Add(waited); now.Sub(c.awakeAt) > relief && inCompany(now) {
			c.awakeAt = now
			go func() {}() // wakes a thread, if one sleeps
		}
		if budget == thinkingBudget && latestClient.Load() != c.client {
			break
		}
		yield()
		count, done, err = c.attempt(data)
		now := time.Since(started)
		if now-waited > gap {
			pausedTo.Store(started.Add(now + pause).UnixNano())
			waited = now
			break
		}
		waited = now
	}
	polledTime.Add(int64(waited))
	return count, done, err
}

// attempt reads what has already arrived. When it is not done, there was
// nothing yet, or the connection has a problem that an ordinary read reports.
// tags: network_polling
func (c *conn) attempt(data []byte) (count int, done bool, err error) {
	c.data = data
	err = c.raw.Read(c.receive)
	c.data = nil
	switch {
	case err != nil: // closed, or its deadline has passed
		return 0, false, nil
	case c.errno == syscall.EAGAIN || c.errno == syscall.EINTR:
		return 0, false, nil
	case c.errno != nil:
		// The kernel reports a reset only once, so it cannot be left to the
		// ordinary read.
		return 0, true, &net.OpError{Op: "read", Net: "tcp", Source: c.LocalAddr(), Addr: c.RemoteAddr(), Err: os.NewSyscallError("read", c.errno)}
	case c.count == 0:
		return 0, true, io.EOF
	}
	return c.count, true, nil
}
