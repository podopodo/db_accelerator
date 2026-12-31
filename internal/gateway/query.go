package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// request is one command that needs the database.
type request struct {
	statement sqlscan.Statement
	query     string // SQL text, when there is any
	payload   []byte
	shape     wire.ResponseShape

	prepared   *clientStatement // EXECUTE
	rewriteID  *uint32          // PREPARE: statement id shown to the client
	recorder   *answerRecorder  // keeps a copy of the answer
	keepsState bool             // a ping changes no session state
	clean      bool             // set by run: complete, without error or warning
}

type clientGoneError struct{ cause error }

// tags: failure_recovery
func (e *clientGoneError) Error() string {
	return "client disconnected during a statement: " + e.cause.Error()
}

// tags: failure_recovery
func (e *clientGoneError) Unwrap() error { return e.cause }

// tags: gateway_query
func (s *session) query(ctx context.Context, payload []byte) error {
	query := string(payload[1:])
	s.sql = query
	statement := sqlscan.Scan(query, s.options)
	if done, err := s.answerWithoutDatabase(ctx, statement, query); done {
		return err
	}
	if s.canBeginAhead(statement, query) {
		return s.beginAhead(ctx, statement, query)
	}
	if !s.holds() && readsSettledVariables(query) {
		return s.readVariables(ctx, statement, query, payload)
	}
	return s.run(ctx, &request{statement: statement, query: query, payload: payload, shape: wire.ShapeQuery})
}

// answerWithoutDatabase refuses statements that are unsafe on shared
// connections and answers those whose result is already known.
// tags: gateway_query, session_settings, session_diagnostics
func (s *session) answerWithoutDatabase(ctx context.Context, statement sqlscan.Statement, query string) (bool, error) {
	if refused, err := s.checkAllowed(statement); refused {
		return true, err
	}
	if s.holds() {
		return false, nil
	}
	switch statement.Kind {
	case sqlscan.KindSet:
		if len(statement.Settings) == 0 {
			return false, nil
		}
		if notes, known := s.service.settings.warnings(s.settings, statement.Settings); known && s.applySettings(statement.Settings) {
			return true, s.replyWarned(notes)
		}
		if s.service.settings.knows(statement.Settings) && s.applySettings(statement.Settings) {
			return true, s.replyOK()
		}
	case sqlscan.KindUse:
		if setting := databaseSetting(statement.Database); s.service.settings.knows([]sqlscan.Setting{setting}) {
			s.applySettings([]sqlscan.Setting{setting})
			return true, s.replyOK()
		}
	case sqlscan.KindCommit, sqlscan.KindRollback:
		// Without a connection there is no transaction to end.
		if endsNothing(query) {
			return true, s.replyOK()
		}
	case sqlscan.KindShowWarnings, sqlscan.KindShowErrors, sqlscan.KindShowWarningCount, sqlscan.KindShowErrorCount:
		return true, s.replayDiagnostics(ctx, statement.Kind)
	}
	return false, nil
}

// checkAllowed writes an error for statements that cannot run correctly here.
// tags: gateway_query
func (s *session) checkAllowed(statement sqlscan.Statement) (bool, error) {
	if statement.Kind == sqlscan.KindRefused {
		return true, s.refuse(string(statement.Refusal), refusalCode(statement.Refusal), "42000", refusalMessage(statement))
	}
	if s.holds() {
		return false, nil
	}
	name := ""
	switch {
	case statement.ReadsRowCount:
		name = "ROW_COUNT()"
	case statement.ReadsFoundRows:
		name = "FOUND_ROWS()"
	case statement.ReadsWarnings && (s.notes.warnings > 0 || s.notes.errors > 0):
		name = "@@warning_count"
	default:
		return false, nil
	}
	return true, s.refuse("connection_state", 1235, "42000", name+" needs the connection of the previous statement; run both statements in one transaction")
}

// tags: gateway_query
func endsNothing(query string) bool {
	word := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(query), ";")))
	return word == "commit" || word == "rollback" || word == "commit work" || word == "rollback work"
}

// replayDiagnostics answers SHOW WARNINGS and its variants for the previous
// statement, whose connection is already back in the pool.
// tags: gateway_query, session_diagnostics
func (s *session) replayDiagnostics(ctx context.Context, kind sqlscan.Kind) error {
	switch kind {
	case sqlscan.KindShowWarningCount:
		return s.replyCount("@@session.warning_count", s.notes.warnings)
	case sqlscan.KindShowErrorCount:
		return s.replyCount("@@session.error_count", s.notes.errors)
	case sqlscan.KindShowErrors:
		if s.notes.errors > 0 {
			return s.refuse("connection_state", 1235, "42000", "SHOW ERRORS is not available here; use SHOW WARNINGS, which includes errors")
		}
		return s.emptyDiagnostics(ctx, "SHOW ERRORS LIMIT 0")
	}
	if s.notes.lost {
		return s.refuse("connection_state", 1235, "42000", "The warning list of the previous statement could not be kept")
	}
	if s.notes.frames == nil {
		return s.emptyDiagnostics(ctx, "SHOW WARNINGS LIMIT 0")
	}
	s.service.localAnswers.Add(1)
	if _, err := s.client.Write(s.notes.frames); err != nil {
		return err
	}
	return s.client.Flush()
}

// emptyDiagnostics lets the database describe the empty list, because the
// column metadata depends on the client's charset. Without LIMIT 0 the answer
// could show warnings another client left on the connection.
// tags: gateway_query, session_diagnostics
func (s *session) emptyDiagnostics(ctx context.Context, query string) error {
	return s.run(ctx, &request{
		statement: sqlscan.Statement{Kind: sqlscan.KindRead},
		payload:   append([]byte{protocol.CommandQuery}, query...),
		shape:     wire.ShapeQuery,
	})
}

// tags: gateway_query, session_diagnostics
func (s *session) replyCount(name string, count uint16) error {
	column := protocol.ColumnDefinition{Name: name, Charset: 63, Length: 21, Type: protocol.ColumnTypeLongLong, Flags: protocol.ColumnFlagUnsigned | protocol.ColumnFlagBinary}
	sequence := uint8(1)
	for _, payload := range [][]byte{
		protocol.ColumnCountPayload(1),
		protocol.ColumnDefinitionPayload(column),
		protocol.EOFPayload(s.status, 0),
		protocol.AppendLengthEncodedBytes(nil, []byte(formatUint(uint64(count)))),
		protocol.EOFPayload(s.status, 0),
	} {
		var err error
		if sequence, err = s.client.QueueMessage(sequence, payload); err != nil {
			return err
		}
	}
	return s.client.Flush()
}

// run sends one command to the database and passes the response on.
// tags: gateway_query
func (s *session) run(ctx context.Context, r *request) error {
	started := time.Now()
	s.monitor.waiting(started, r.query, s.options)
	if err := s.take(ctx, len(r.payload)); err != nil {
		s.observe(r, started, time.Now(), wire.Summary{}, true)
		return s.reportUnavailable(err)
	}
	if s.begun {
		if err := s.confirmBegin(ctx); err != nil {
			s.observe(r, started, time.Now(), wire.Summary{}, true)
			return s.fail(ctx, r, err, wire.Summary{NextSequence: 1})
		}
	}
	acquired := time.Now()
	s.monitor.running(started, s.conn.Link.ThreadID())
	changesTables := r.statement.Kind == sqlscan.KindDDL
	if changesTables {
		s.service.prepared.forgetAll()
	}
	summary, err := s.exchange(ctx, r)
	if changesTables { // again, for what was learned meanwhile, before the client knows
		s.service.prepared.forgetAll()
	}
	if err != nil {
		s.observe(r, started, acquired, summary, true)
		return s.fail(ctx, r, err, summary)
	}
	r.clean = summary.Err == nil && summary.Warnings == 0
	s.service.markUpstreamReply()
	s.service.databaseBytes.Add(summary.Bytes)
	if r.statement.Kind == sqlscan.KindCommit && summary.Err == nil {
		s.service.commitGeneration.Add(1)
		if err := s.service.runBeforeCommitResponse(); err != nil {
			return err
		}
	}
	if err := s.client.Flush(); err != nil {
		return err
	}
	s.observe(r, started, acquired, summary, summary.Err != nil)
	if !r.keepsState {
		s.follow(ctx, r, summary)
	}
	return s.settle(ctx)
}

// exchange runs the command on the leased connection. A prepared statement may
// first have to be prepared there.
// tags: gateway_query, prepared_statements
func (s *session) exchange(ctx context.Context, r *request) (wire.Summary, error) {
	first := wire.Summary{NextSequence: 1}
	link := s.conn.Link
	if r.statement.ReadsInsertID {
		if err := s.control(ctx, s.syncInsertID); err != nil {
			return first, err
		}
	}
	payload := r.payload
	if r.prepared != nil {
		refused, err := s.bindStatement(ctx, r)
		if err != nil {
			return first, err
		}
		if refused != nil {
			next, err := s.client.QueueMessage(1, protocol.ErrorPayload(refused.Code, refused.State, refused.Message))
			if err != nil {
				return first, &wire.SinkError{Err: err}
			}
			return wire.Summary{Err: refused, NextSequence: next}, nil
		}
		payload = r.payload
	}
	if err := link.WriteCommand(payload, s.service.timeouts.write); err != nil {
		return first, err
	}
	if err := s.await(ctx, r.statement.Kind); err != nil {
		return first, err
	}
	if r.recorder != nil {
		return link.Forward(r.recorder, r.shape, 1, s.service.timeouts.read, r.rewriteID)
	}
	return link.Forward(s.client, r.shape, 1, s.service.timeouts.read, r.rewriteID)
}

// await waits for the first response byte. It stops the statement when its
// client is gone, its time is up, or the service shuts down.
// tags: gateway_query, failure_recovery
func (s *session) await(ctx context.Context, kind sqlscan.Kind) error {
	limit := s.service.timeouts.statement
	if kind == sqlscan.KindDDL {
		limit = 0 // stopping a schema change half way helps nobody
	}
	s.gone = nil
	err := s.conn.Link.AwaitResponse(ctx, limit, livenessInterval, s.alive)
	if err == nil {
		return nil
	}
	if !s.conn.Link.Broken() {
		s.service.killStatement(s.conn.Link.ThreadID())
	}
	switch {
	case s.gone != nil:
		return &clientGoneError{cause: s.gone}
	case errors.Is(err, wire.ErrResponseTimeout):
		return errTimeLimit
	}
	return err
}

// recordUnavailable counts and reports a request that got no connection.
// tags: gateway_query, gateway_login, admission, metrics
func (s *Service) recordUnavailable(err error) {
	reason := unavailableReason(err)
	s.recordRejection(reason)
	switch reason {
	case "queue_full":
		s.telemetry.Event("error", reason, "Statements were refused: the queue for database connections is full")
	case "queue_timeout":
		s.telemetry.Event("error", reason, "Statements were refused: no database connection became free in "+s.timeouts.queue.String())
	default:
		return
	}
	s.queueRefusedAt.Store(time.Now().UnixNano())
}

// troubled reports that the next request may well get no connection.
// tags: gateway_login, failure_recovery, admission
func (s *Service) troubled() bool {
	return s.databaseDown.Load() || time.Since(time.Unix(0, s.queueRefusedAt.Load())) < refusalMemory
}

// reportUnavailable answers a statement that never reached the database. An
// error of SQLSTATE class 08 also ends the session, as it would end a direct
// connection: the client connects again and learns the truth at login.
// tags: gateway_query, failure_recovery, admission
func (s *session) reportUnavailable(err error) error {
	s.service.queryErrors.Add(1)
	s.service.recordUnavailable(err)
	s.notes = diagnostics{}
	code, state, message := clientError(err)
	if err := writeError(s.client, 1, code, state, message); err != nil {
		return err
	}
	if strings.HasPrefix(state, "08") {
		return fmt.Errorf("%w: %w", errRefused, err)
	}
	return nil
}

// fail ends a statement whose connection cannot be used any more. Statements
// are never repeated: the database may have carried them out.
// tags: gateway_query, failure_recovery
func (s *session) fail(ctx context.Context, r *request, err error, summary wire.Summary) error {
	s.service.queryErrors.Add(1)
	lost := s.dropConnection()
	if ctx.Err() != nil {
		return ctx.Err() // hard shutdown closes the client as well
	}
	var sink *wire.SinkError
	var gone *clientGoneError
	if errors.As(err, &sink) || errors.As(err, &gone) || summary.PartialPacket {
		return err
	}
	if errors.Is(err, errTimeLimit) {
		s.service.telemetry.Event("warning", "time_limit", "Cancelled after "+s.service.timeouts.statement.String()+": "+sqlscan.Digest(r.query, s.options))
	} else {
		s.service.telemetry.Event("error", "connection_lost", "A database connection was lost while it ran a statement")
		err = fmt.Errorf("%w: %w", errResponseLost, err)
		lost = err
		s.service.logger.Warn("database connection lost during a statement", "connection_id", s.client.Info().ID, "error", err)
	}
	code, state, message := clientError(err)
	if err := writeError(s.client, summary.NextSequence, code, state, message); err != nil {
		return err
	}
	return lost
}

// follow records what a completed statement did to the session.
// tags: gateway_query, session_settings
func (s *session) follow(ctx context.Context, r *request, summary wire.Summary) {
	statement := r.statement
	consumed := s.nextTransaction && statement.Kind != sqlscan.KindSet && statement.Kind != sqlscan.KindSetTransaction && r.rewriteID == nil
	if summary.StatusKnown {
		s.status = summary.Status & reportedStatus
	}
	s.notes = diagnostics{warnings: summary.Warnings}
	if summary.Err != nil {
		s.service.queryErrors.Add(1)
		s.notes.errors = 1
	}
	if consumed {
		// SET TRANSACTION is spent, but make sure nothing of it reaches the
		// next client.
		s.nextTransaction = false
		s.resetOnRelease = true
	}
	if r.rewriteID != nil { // PREPARE runs nothing, so FOUND_ROWS() stays too
		if summary.Err == nil {
			s.registerStatement(r.prepared, summary)
		}
		return
	}
	s.foundRowsPending = false
	if r.prepared != nil {
		s.checkPreparedAnswer(r.prepared, summary)
	}
	if statement.ReadsConnectionID && s.pinned == "" {
		s.pinned = "connection_id"
	}
	if statement.Pin != sqlscan.PinNone && s.pinned == "" {
		s.pinned = string(statement.Pin)
	}
	s.untracked = s.untracked || changesTextUnseen(statement, r.query)
	if summary.LastInsertID != 0 || statement.SetsInsertID || statement.Kind == sqlscan.KindCall ||
		(summary.Err != nil && statement.Kind == sqlscan.KindWrite) {
		s.insertDirty, s.insertUnread = true, true
	}
	if summary.Err != nil {
		return
	}
	switch statement.Kind {
	case sqlscan.KindSet:
		if statement.Pin != sqlscan.PinNone {
			s.readSQLMode(ctx)
			return
		}
		before := s.settings
		if !s.applySettings(statement.Settings) {
			s.readSQLMode(ctx)
			s.settings = s.settings.with(statement.Settings)
		}
		s.service.recordSettings(s.conn, s.settings)
		switch {
		case r.prepared != nil:
			// The database may have warned at PREPARE already.
		case summary.Warnings == 0:
			s.service.settings.remember(statement.Settings)
		case mayWarnLater(statement.Settings):
			s.learnWarnings = func(notes diagnostics) {
				s.service.settings.rememberWarnings(before, statement.Settings, notes)
			}
		}
	case sqlscan.KindUse:
		setting := []sqlscan.Setting{databaseSetting(statement.Database)}
		s.noSchema = false
		s.applySettings(setting)
		s.service.recordSettings(s.conn, s.settings)
		s.service.settings.remember(setting)
	case sqlscan.KindSetTransaction:
		s.nextTransaction = true
	case sqlscan.KindLockTables:
		s.tableLock = true
	case sqlscan.KindUnlockTables:
		s.tableLock = false
	case sqlscan.KindDDL:
		if strings.Contains(strings.ToLower(r.query), "drop") {
			s.resetOnRelease = true
			// A warning says that there was nothing to drop. Asking would lose it.
			if summary.Warnings == 0 && s.mayDropSchema(r.query) {
				s.checkSchema(ctx)
			}
		}
	}
	if statement.CalcFoundRows {
		s.foundRowsPending = true
	}
}

// changesTextUnseen reports a statement that may change sql_mode or a character
// set in a way that the settings of the session do not show. The client keeps
// its connection after each of them.
// tags: session_settings, prepared_statements
func changesTextUnseen(statement sqlscan.Statement, query string) bool {
	switch statement.Pin {
	case sqlscan.PinStoredCode, sqlscan.PinSQLPrepare:
		return true
	case sqlscan.PinNone:
		return false
	}
	if statement.Kind != sqlscan.KindSet {
		return false
	}
	query = strings.ToLower(query)
	for _, word := range []string{"sql_mode", "char", "names", "collation"} {
		if strings.Contains(query, word) {
			return true
		}
	}
	return false
}

// applySettings changes the session's settings and how its SQL is read. It
// returns false and changes nothing when the new sql_mode is not known here.
// tags: session_settings, sql_scan
func (s *session) applySettings(settings []sqlscan.Setting) bool {
	for _, setting := range settings {
		if setting.Key == "sql_mode" {
			mode, known := s.sqlModeOf(setting)
			if !known {
				return false
			}
			s.useSQLMode(mode)
		}
	}
	s.settings = s.settings.with(settings)
	if s.settings.autocommit() {
		s.status |= protocol.ServerStatusAutocommit
	} else {
		s.status &^= protocol.ServerStatusAutocommit
	}
	return true
}

// tags: session_settings, sql_scan
func (s *session) useSQLMode(mode string) {
	s.options = scanOptions(s.facts.mariaDB, mode)
	s.status &^= protocol.ServerStatusNoBackslashEscapes | protocol.ServerStatusANSIQuotes
	if s.options.NoBackslashEscapes {
		s.status |= protocol.ServerStatusNoBackslashEscapes
	}
	if s.options.ANSIQuotes && s.facts.mariaDB {
		s.status |= protocol.ServerStatusANSIQuotes
	}
}

// mayDropSchema reports that a DROP names the current schema. Asking after every
// DROP would change what ROW_COUNT() tells the client.
// tags: session_settings
func (s *session) mayDropSchema(query string) bool {
	current, selected := s.settings.entry("database")
	if !selected {
		return false
	}
	query = strings.ToLower(query)
	if !strings.Contains(query, "database") && !strings.Contains(query, "schema") {
		return false
	}
	name := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(current.SQL, "USE `"), "`"))
	for _, char := range []byte(name) {
		if char >= 0x80 || char == '`' || char == '"' {
			return true // the query may write it in another way
		}
	}
	return strings.Contains(query, name)
}

// checkSchema finds out whether a statement has dropped the current schema. Then
// none is selected, which no SET or USE can do on another connection. The client
// keeps this one until it selects a schema again.
// tags: session_settings
func (s *session) checkSchema(ctx context.Context) {
	control, cancel := context.WithTimeout(ctx, s.service.timeouts.control)
	defer cancel()
	rows, err := s.conn.Link.QueryRows(control, "SELECT DATABASE()", 1)
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 {
		s.noSchema = true       // perhaps, and no other connection can do for it
		_ = s.conn.Link.Close() // so settle ends the session
		return
	}
	if rows[0][0] == nil {
		s.noSchema = true
		s.settings = s.settings.without("database")
		s.service.recordSettings(s.conn, s.settings)
		stateOf(s.conn).schema = false
	}
}

// readSQLMode asks the connection after a SET whose value cannot be known from
// its text, such as sql_mode=CONCAT(@@sql_mode, ',ANSI_QUOTES').
// tags: session_settings, sql_scan
func (s *session) readSQLMode(ctx context.Context) {
	control, cancel := context.WithTimeout(ctx, s.service.timeouts.control)
	defer cancel()
	rows, err := s.conn.Link.QueryRows(control, "SELECT @@SESSION.sql_mode", 1)
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 {
		_ = s.conn.Link.Close() // settle notices and ends the session
		return
	}
	s.useSQLMode(text(rows[0][0]))
}
