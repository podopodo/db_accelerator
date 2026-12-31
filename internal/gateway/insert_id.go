package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
)

var errInsertIDLost = errors.New("LAST_INSERT_ID() of an earlier insert was lost with its database connection")

// insertIDGrace is how long a connection waits, after an insert, for the next
// statement of the same client. The connection still knows LAST_INSERT_ID(), so
// a client that goes on at once saves the time to read it.
const insertIDGrace = time.Millisecond

// linger keeps the connection for a moment after everything else is done. The
// client has no claim on it: take, release and abandon end this at any time.
// tags: gateway_session, insert_id, connection_pool
func (s *session) linger() {
	s.lingering = true
	s.recordHeld("")
}

// readInsertID moves LAST_INSERT_ID() from the connection to the session and
// clears it there. A value of 0 means the insert used an explicit id, which
// leaves the client's earlier value in place, unless the connection knew that
// value as well.
// tags: gateway_session, insert_id
func (s *session) readInsertID(ctx context.Context) error {
	rows, err := s.conn.Link.QueryRows(ctx, "SELECT LAST_INSERT_ID(), LAST_INSERT_ID(0)", 1)
	if err != nil {
		return err
	}
	if len(rows) != 1 || len(rows[0]) != 2 {
		return errors.New("unexpected LAST_INSERT_ID() result")
	}
	value, err := strconv.ParseUint(text(rows[0][0]), 10, 64)
	if err != nil {
		return fmt.Errorf("read LAST_INSERT_ID(): %w", err)
	}
	if value != 0 || s.insertSynced {
		s.insertID, s.insertLost = value, false
	}
	s.insertDirty, s.insertUnread = false, false
	s.insertSynced = s.insertID == 0 && !s.insertLost
	return nil
}

// syncInsertID gives the connection the client's LAST_INSERT_ID() before a
// statement that reads it.
// tags: gateway_session, insert_id
func (s *session) syncInsertID(ctx context.Context) error {
	if s.insertSynced {
		return nil
	}
	if s.insertDirty {
		if err := s.readInsertID(ctx); err != nil {
			return err
		}
	}
	if s.insertLost {
		return errInsertIDLost
	}
	if s.insertID != 0 {
		if _, err := s.conn.Link.Exec(ctx, "SET last_insert_id="+formatUint(s.insertID)); err != nil {
			return err
		}
		s.insertDirty = true
	}
	s.insertSynced = true
	return nil
}
