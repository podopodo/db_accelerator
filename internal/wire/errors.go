package wire

import (
	"errors"
	"fmt"
)

var (
	// ErrBroken is returned when a connection is used after an I/O error, a
	// protocol error or Close.
	ErrBroken = errors.New("wire: connection is broken")
	// ErrProtocol marks bytes from the server that violate the MySQL protocol.
	ErrProtocol = errors.New("wire: mysql protocol violation")
	// ErrNoTLS is returned by Dial, before any credential is sent, when TLS is
	// required and the server does not offer it.
	ErrNoTLS = errors.New("wire: server does not support TLS")
	// ErrResponseTimeout is returned by AwaitResponse when its limit passes.
	ErrResponseTimeout = errors.New("wire: timed out waiting for the server response")
	// ErrResultTooLarge is returned by Capture and QueryRows when a result
	// exceeds the caller's bound.
	ErrResultTooLarge = errors.New("wire: result exceeds the caller's limit")
)

// ServerError is an ERR packet sent by the database.
type ServerError struct {
	Code    uint16
	State   string
	Message string
}

// tags: upstream_wire
func (e *ServerError) Error() string {
	return fmt.Sprintf("Error %d (%s): %s", e.Code, e.State, e.Message)
}

// SinkError wraps a failure writing to the caller's sink, so a dead client can
// be told apart from a dead database. It is always returned as *SinkError.
type SinkError struct{ Err error }

// tags: upstream_wire
func (e *SinkError) Error() string { return "wire: write response to sink: " + e.Err.Error() }

// tags: upstream_wire
func (e *SinkError) Unwrap() error { return e.Err }

// tags: upstream_wire
func violation(format string, arguments ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, arguments...))
}

// tags: upstream_wire
// closesConnection reports server errors after which the server itself drops
// the connection, so returning it to a pool would only fail the next statement.
func closesConnection(code uint16) bool {
	switch code {
	case 1053, // ER_SERVER_SHUTDOWN
		1153, // ER_NET_PACKET_TOO_LARGE
		1927, // MariaDB ER_CONNECTION_KILLED
		4031: // MySQL ER_CLIENT_INTERACTION_TIMEOUT
		return true
	default:
		return false
	}
}
