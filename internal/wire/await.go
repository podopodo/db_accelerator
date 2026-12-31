package wire

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// interrupt cuts a wait short when its context ends. It stays registered with
// the context between waits: every statement of a session waits under the same
// one, and registering costs more than the rest of a short wait.
type interrupt struct {
	mu       sync.Mutex
	done     <-chan struct{} // identifies the context
	stop     func() bool
	waiting  bool // the context may shorten the read deadline
	ended    bool
	released bool
}

// tags: upstream_wire
// AwaitResponse blocks until the first response byte is buffered, limit
// passes, ctx ends, or poll returns an error. poll may be nil; it is called
// about once per interval while waiting. A zero limit or interval disables it.
//
// Nothing is consumed from the stream, and giving up does not break the
// connection: the caller may kill the statement and await again. Until the
// response is forwarded the connection accepts no other command.
func (c *Conn) AwaitResponse(ctx context.Context, limit, interval time.Duration, poll func() error) error {
	if c.read < c.write {
		return nil
	}
	if c.broken.Load() {
		return ErrBroken
	}
	c.interrupt.begin(ctx, c)
	defer c.endWait()

	now := time.Now()
	var expires, nextPoll time.Time
	if limit > 0 {
		expires = now.Add(limit)
	}
	if interval > 0 && poll != nil {
		nextPoll = now.Add(interval)
	}
	c.read, c.write = 0, 0
	for {
		// A deadline left from an earlier wait may be too early. It then only
		// takes this loop once more.
		if err := c.limitRead(now, earliest(expires, nextPoll)); err != nil {
			return err
		}
		// Checked after the deadline is set, so a cancellation is either seen
		// here or shortens the deadline just set.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wire: await response: %w", err)
		}
		err := c.readMore()
		if err == nil {
			return nil
		}
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return c.fail(fmt.Errorf("wire: read from server: %w", err))
		}
		c.readUntil = passed
		now = time.Now()
		if !expires.IsZero() && !now.Before(expires) {
			return ErrResponseTimeout
		}
		if !nextPoll.IsZero() && !now.Before(nextPoll) && ctx.Err() == nil {
			if err := poll(); err != nil {
				return err
			}
			now = time.Now()
			nextPoll = now.Add(interval)
		}
	}
}

// passed is a deadline that fits no read, so the next one sets its own.
var passed = time.Unix(1, 0)

// tags: upstream_wire
// endWait returns from the state in which ctx may touch the read deadline.
func (c *Conn) endWait() {
	if c.interrupt.end() {
		c.readUntil = passed
	}
}

// tags: upstream_wire
// begin lets ctx cut the wait of c short until end is called.
func (i *interrupt) begin(ctx context.Context, c *Conn) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.waiting = true
	done := ctx.Done()
	if done == i.done || i.released {
		return
	}
	if i.stop != nil {
		i.stop()
	}
	i.done, i.stop, i.ended = done, nil, false
	if done == nil {
		return
	}
	i.stop = context.AfterFunc(ctx, func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		if i.done != done {
			return // the connection serves another context by now
		}
		i.ended = true
		if i.waiting {
			_ = c.raw.SetReadDeadline(passed)
		}
	})
}

// tags: upstream_wire
// end reports whether the context ended, which may have moved the deadline.
func (i *interrupt) end() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.waiting = false
	return i.ended
}

// tags: upstream_wire
// release detaches a closed connection from its context, which lives longer.
func (i *interrupt) release() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.released = true
	if i.stop != nil {
		i.stop()
	}
}

// tags: upstream_wire
// earliest returns the earlier of two times, ignoring zero values.
func earliest(first, second time.Time) time.Time {
	if first.IsZero() || (!second.IsZero() && second.Before(first)) {
		return second
	}
	return first
}
