package gateway

import (
	"context"
	"errors"
	"strings"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

var beginCommand = append([]byte{protocol.CommandQuery}, "START TRANSACTION"...)

// beginsPlainly reports a BEGIN whose answer is known in advance. Other forms
// do more, such as taking a snapshot, or can be refused by the database.
// tags: gateway_query, transactions
func beginsPlainly(query string) bool {
	switch strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";"))) {
	case "begin", "begin work", "start transaction":
		return true
	}
	return false
}

// tags: gateway_query, transactions
func (s *session) canBeginAhead(statement sqlscan.Statement, query string) bool {
	return statement.Kind == sqlscan.KindBegin && !s.holds() && s.settings.autocommit() && beginsPlainly(query)
}

// beginAhead sends BEGIN to the database and tells the client at once that it
// succeeded, so the database starts the transaction while the client prepares
// its first statement. That statement is sent only after the database has
// confirmed the BEGIN; confirmBegin sees to it.
//
// It is used only when the session holds no state on a connection. Then BEGIN ends nothing
// that came before and the connection has no state of the client.
// tags: gateway_query, transactions
func (s *session) beginAhead(ctx context.Context, statement sqlscan.Statement, query string) error {
	r := &request{statement: statement, query: query}
	started := time.Now()
	s.monitor.waiting(started, query, s.options)
	if err := s.take(ctx, 0); err != nil {
		s.observe(r, started, time.Now(), wire.Summary{}, true)
		return s.reportUnavailable(err)
	}
	acquired := time.Now()
	s.monitor.running(started, s.conn.Link.ThreadID())
	// When this fails, confirmBegin finds the connection broken and replaces it.
	_ = s.conn.Link.WriteCommand(beginCommand, s.service.timeouts.write)
	s.begun = true
	s.notes = diagnostics{}
	s.status |= protocol.ServerStatusInTransaction
	if _, err := s.client.WriteMessage(1, protocol.OKPayload(0, 0, s.status, 0)); err != nil {
		return err
	}
	s.observe(r, started, acquired, wire.Summary{}, false)
	s.recordHeld(s.holding())
	return nil
}

var errBeginRefused = errors.New("the database did not start the transaction")

// confirmBegin waits until the database has started the transaction the client
// believes it is in. A connection that broke before that carried nothing but
// the BEGIN, which has no effect without a connection. So this one command can
// be sent again on another connection.
// tags: gateway_query, transactions, failure_recovery
func (s *session) confirmBegin(ctx context.Context) error {
	s.begun = false
	err := s.readBegin(ctx)
	if err == nil || !s.conn.Link.Broken() || ctx.Err() != nil {
		return err
	}
	_ = s.dropConnection()
	s.status |= protocol.ServerStatusInTransaction
	if err := s.take(ctx, 0); err != nil {
		return err
	}
	if err := s.conn.Link.WriteCommand(beginCommand, s.service.timeouts.write); err != nil {
		return err
	}
	return s.readBegin(ctx)
}

// tags: gateway_query, transactions
func (s *session) readBegin(ctx context.Context) error {
	if err := s.await(ctx, sqlscan.KindBegin); err != nil {
		return err
	}
	summary, err := s.conn.Link.Forward(nil, wire.ShapeSimple, 1, s.service.timeouts.read, nil)
	switch {
	case err != nil:
		return err
	case summary.Err != nil:
		return summary.Err
	case summary.Status&protocol.ServerStatusInTransaction == 0:
		return errBeginRefused
	}
	s.service.markUpstreamReply()
	return nil
}
