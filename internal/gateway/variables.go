package gateway

import (
	"context"
	"strings"
	"time"

	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// maxVariableQuery is far longer than any list of variables a driver asks for.
const maxVariableQuery = 512

// settledVariables follow from the settings of a session and the configuration
// of the database. Applications ask for them each time they connect. Variables
// that tell servers or their roles apart, such as read_only and hostname, must
// not be added: they exist to be asked again.
var settledVariables = map[string]bool{
	"autocommit":               true,
	"character_set_client":     true,
	"character_set_connection": true,
	"character_set_results":    true,
	"collation_connection":     true,
	"lower_case_table_names":   true,
	"max_allowed_packet":       true,
	"sql_mode":                 true,
	"time_zone":                true,
	"transaction_isolation":    true,
	"tx_isolation":             true,
	"version":                  true,
	"version_comment":          true,
}

// readsSettledVariables recognises statements such as SELECT @@SESSION.sql_mode
// and SELECT @@version_comment LIMIT 1. In case of doubt it says no.
// tags: gateway_query, session_settings
func readsSettledVariables(query string) bool {
	const start, verb = "SELECT @@", "SELECT "
	if len(query) < len(start) || len(query) > maxVariableQuery || !strings.EqualFold(query[:len(start)], start) {
		return false
	}
	list := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query[len(verb):]), ";")))
	list = strings.TrimSuffix(list, " limit 1")
	for _, item := range strings.Split(list, ",") {
		name, variable := strings.CutPrefix(strings.TrimSpace(item), "@@")
		name = strings.TrimPrefix(name, "session.")
		if !variable || !settledVariables[name] {
			return false
		}
	}
	return true
}

// readVariables answers from memory when a client with the same settings has
// asked the same within the last minute. While the database has trouble it is
// asked, so that the client learns of it.
// tags: gateway_query, session_settings
func (s *session) readVariables(ctx context.Context, statement sqlscan.Statement, query string, payload []byte) error {
	key := s.settings.key + "\x00" + query
	if answer := s.service.variables.find(key, time.Now()); answer != nil && !s.service.troubled() {
		s.service.localAnswers.Add(1)
		s.notes = diagnostics{}
		if _, err := s.client.Write(answer.frames); err != nil {
			return err
		}
		return s.client.Flush()
	}
	generation := s.service.variables.currentGeneration()
	recorder := &answerRecorder{client: s.client}
	asked := &request{statement: statement, query: query, payload: payload, shape: wire.ShapeQuery, recorder: recorder}
	err := s.run(ctx, asked)
	if err == nil && asked.clean && !recorder.full {
		s.service.variables.store(key, &storedAnswer{frames: recorder.frames, storedAt: time.Now()}, generation)
	}
	return err
}
