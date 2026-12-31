package gateway

import (
	"context"
	"errors"

	"github.com/podopodo/db_accelerator/internal/pollconn"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// dial opens one physical connection for the pool.
// tags: connection_pool, failure_recovery
func (s *Service) dial(ctx context.Context, foundRows bool) (*wire.Conn, error) {
	config := s.dialConfig
	config.FoundRows = foundRows
	conn, err := wire.Dial(ctx, config)
	if err != nil {
		if ctx.Err() == nil {
			s.databaseFailed(err)
		}
		return nil, &unavailableError{cause: err}
	}
	s.markUpstreamReply()
	s.forgetFactsIfChanged(conn.ServerVersion())
	return conn, nil
}

// lease takes a connection from the pool, unless the caller already has one, and
// gives it the wanted settings. A connection that cannot be brought into a known
// state is replaced once.
// tags: connection_pool, session_settings, admission
func (s *Service) lease(ctx context.Context, conn *databaseConn, want databaseWant, settings profile) (*databaseConn, error) {
	defer pollconn.Waiting()()
	ctx, cancel := context.WithTimeout(ctx, s.timeouts.queue)
	defer cancel()
	for attempt := 0; ; {
		var err error
		if conn == nil {
			if conn, err = s.database.Acquire(ctx, want); err != nil {
				return nil, err
			}
		}
		if conn.Attached == nil {
			conn.Attached = &linkState{schema: s.dialConfig.Database != ""}
		}
		control, cancel := context.WithTimeout(ctx, s.timeouts.control)
		err = s.prepareLink(control, conn, settings)
		cancel()
		if err == nil {
			return conn, nil
		}
		if isServerError(err) && !conn.Link.Broken() {
			// The database refused a setting. Another connection will not help.
			s.database.Release(conn)
			return nil, err
		}
		s.database.Discard(conn)
		conn = nil
		if errors.Is(err, errSchemaSelected) {
			continue // every round removes one such connection
		}
		s.resetDiscards.Add(1)
		if attempt++; attempt > 1 || ctx.Err() != nil {
			return nil, &unavailableError{cause: err}
		}
	}
}

// killStatement asks the database to stop a statement whose client is gone or
// whose time is up. Closing the socket alone would leave it running.
// tags: gateway_query, failure_recovery
func (s *Service) killStatement(threadID uint32) {
	s.killedQueries.Add(1)
	go func() {
		s.kills <- struct{}{}
		defer func() { <-s.kills }()
		ctx, cancel := context.WithTimeout(context.Background(), s.dialConfig.DialTimeout+s.timeouts.control)
		defer cancel()
		conn, err := wire.Dial(ctx, s.dialConfig)
		if err != nil {
			s.logger.Warn("could not cancel a running statement", "thread_id", threadID, "error", err)
			return
		}
		defer conn.Quit()
		if _, err := conn.Exec(ctx, "KILL "+formatUint(uint64(threadID))); err != nil && !isNoSuchThread(err) {
			s.logger.Warn("could not cancel a running statement", "thread_id", threadID, "error", err)
		}
	}()
}

// tags: failure_recovery
func isNoSuchThread(err error) bool {
	var server *wire.ServerError
	return errors.As(err, &server) && server.Code == 1094
}
