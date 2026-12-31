package gateway

import (
	"context"
	"errors"

	"github.com/podopodo/db_accelerator/internal/pool"
	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/wire"
)

const maxErrorMessageBytes = 2048

var (
	errResponseLost = errors.New("database connection was lost before the statement finished; its outcome is unknown")
	errTimeLimit    = errors.New("statement exceeded the accelerator time limit and was cancelled")
)

// unavailableError marks failures to reach or log in to the database. Its cause
// is for the log only: it can name internal hosts and accounts.
type unavailableError struct{ cause error }

// tags: failure_recovery
func (e *unavailableError) Error() string { return "database is unavailable: " + e.cause.Error() }

// tags: failure_recovery
func (e *unavailableError) Unwrap() error { return e.cause }

// databaseFull recognizes a server that works but accepts no more connections,
// in total or for this account.
// tags: failure_recovery, admission
func databaseFull(err error) bool {
	var server *wire.ServerError
	return errors.As(err, &server) && (server.Code == 1040 || server.Code == 1203 || server.Code == 1226)
}

// clientError maps a failure to what the client sees. SQLSTATE class 08 makes
// drivers and frameworks treat the connection as lost and reconnect.
// tags: gateway_query, failure_recovery
func clientError(err error) (uint16, string, string) {
	var unavailable *unavailableError
	if errors.As(err, &unavailable) {
		if databaseFull(unavailable.cause) {
			return 1040, "08004", "Too many connections: the database refused another connection"
		}
		return 1053, "08S01", "Lost connection: the database is unavailable; Database Accelerator will reconnect when it returns"
	}
	var server *wire.ServerError
	switch {
	case errors.As(err, &server):
		return server.Code, server.State, server.Message
	case errors.Is(err, pool.ErrQueueFull):
		return 1040, "08004", "Too many connections: " + pool.ErrQueueFull.Error()
	case errors.Is(err, pool.ErrWaitTimeout):
		return 1040, "08004", "Too many connections: " + pool.ErrWaitTimeout.Error()
	case errors.Is(err, errTimeLimit), errors.Is(err, context.DeadlineExceeded):
		return 3024, "HY000", "Query execution was interrupted: " + errTimeLimit.Error()
	case errors.Is(err, pool.ErrClosed), errors.Is(err, context.Canceled):
		return 1053, "08S01", "Server shutdown in progress"
	case errors.Is(err, errInsertIDLost):
		return 1053, "08S01", "Lost connection to MySQL server: " + errInsertIDLost.Error() + "; the statement was not run"
	case errors.Is(err, errResponseLost):
		return 1053, "08S01", "Lost connection to MySQL server during query: " + errResponseLost.Error()
	default:
		return 1105, "HY000", "Database Accelerator internal error"
	}
}

// tags: client_protocol
func writeError(client *protocol.Client, sequence uint8, code uint16, state, message string) error {
	if len(message) > maxErrorMessageBytes {
		message = message[:maxErrorMessageBytes]
	}
	_, err := client.WriteMessage(sequence, protocol.ErrorPayload(code, state, message))
	return err
}
