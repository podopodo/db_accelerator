package wire

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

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
	defer c.clearReadDeadline()
	if ctx.Done() != nil {
		interrupted := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(interrupted)
			_ = c.raw.SetReadDeadline(time.Unix(1, 0))
		})
		// Wait for an interrupt already running, or it could set its deadline
		// after ours is cleared.
		defer func() {
			if !stop() {
				<-interrupted
			}
		}()
	}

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
		if err := c.setReadDeadline(earliest(expires, nextPoll)); err != nil {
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
		now = time.Now()
		if !expires.IsZero() && !now.Before(expires) {
			return ErrResponseTimeout
		}
		if !nextPoll.IsZero() && !now.Before(nextPoll) && ctx.Err() == nil {
			if err := poll(); err != nil {
				return err
			}
			nextPoll = time.Now().Add(interval)
		}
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
