package gateway

import (
	"errors"
	"strings"

	"github.com/podopodo/db_accelerator/internal/pool"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// refusalCode picks the MySQL error number a client library expects.
// tags: gateway_query
func refusalCode(refusal sqlscan.Refusal) uint16 {
	switch refusal {
	case sqlscan.RefusedCharset:
		return 1115 // ER_UNKNOWN_CHARACTER_SET
	case sqlscan.RefusedMalformed, sqlscan.RefusedUnknown:
		return 1064 // ER_PARSE_ERROR; an unknown statement is most often a typo
	default:
		return 1235 // ER_NOT_SUPPORTED_YET
	}
}

// tags: gateway_query
func refusalMessage(statement sqlscan.Statement) string {
	if statement.Refusal == sqlscan.RefusedUnknown {
		return "You have an error in your SQL syntax, or " + statement.Message
	}
	return statement.Message
}

// tags: gateway_login, session_settings
func unsupportedCharset(name string) error {
	return &wire.ServerError{Code: 1115, State: "42000", Message: "Database Accelerator does not support the client character set '" + name + "'; use utf8mb4"}
}

// unavailableReason names why a statement never reached the database.
// tags: gateway_query, admission, metrics
func unavailableReason(err error) string {
	switch {
	case errors.Is(err, pool.ErrQueueFull):
		return "queue_full"
	case errors.Is(err, pool.ErrWaitTimeout):
		return "queue_timeout"
	case isServerError(err) && !isUnavailable(err):
		return "session_setting"
	default:
		return "database_unavailable"
	}
}

// tags: failure_recovery
func isUnavailable(err error) bool {
	var unavailable *unavailableError
	return errors.As(err, &unavailable)
}

// sqlModeOf reads the mode from a setting such as SESSION sql_mode='A,B'. It
// reports false when only the database can tell the resulting mode.
// tags: session_settings, sql_scan
func (s *session) sqlModeOf(setting sqlscan.Setting) (string, bool) {
	_, value, found := strings.Cut(setting.SQL, "=")
	if !found || value == "" {
		return "", false
	}
	if strings.EqualFold(value, "DEFAULT") {
		return s.facts.sqlMode, true
	}
	if quote := value[0]; quote == '\'' || quote == '"' {
		inner := strings.TrimSuffix(value[1:], string(quote))
		return inner, !strings.ContainsAny(inner, `\'"`)
	}
	return value, value[0] < '0' || value[0] > '9'
}
