package gateway

import (
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

const (
	maxClientStatements     = 4096
	maxClientStatementBytes = 64 << 20
	maxConnectionStatements = 64
	longPieceOverhead       = 64 // memory for a stored piece besides its bytes

	// MariaDB clients send EXECUTE right behind PREPARE, before they know the
	// new id, and use this value instead.
	latestStatementID = 0xffffffff

	statementIDEnd      = 5
	executeHeaderBytes  = 10 // command, id, flags, iteration count
	longDataHeaderBytes = 7  // command, id, parameter
)

// clientStatement is a prepared statement as the client knows it. Its id is
// valid on any connection: the statement is prepared again where needed.
type clientStatement struct {
	id         uint32
	query      string
	statement  sqlscan.Statement
	settings   profile // of the session at PREPARE; they decide what the text means
	own        bool    // settings may not show everything, so only upstreamID has this meaning
	upstreamID uint32  // on the connection the client keeps, if own is set
	digest     string
	parameters int
	columns    int
	types      []byte   // parameter types from the last EXECUTE that sent them
	longData   [][]byte // COM_STMT_SEND_LONG_DATA commands waiting for EXECUTE
	longBytes  int      // their share of session.statementBytes
	overflow   bool
}

// tags: prepared_statements
func (s *session) prepare(ctx context.Context, payload []byte) error {
	query := string(payload[1:])
	s.sql = query
	statement := sqlscan.Scan(query, s.options)
	switch statement.Kind {
	case sqlscan.KindShowWarnings, sqlscan.KindShowErrors, sqlscan.KindShowWarningCount, sqlscan.KindShowErrorCount:
		return writeError(s.client, 1, 1295, "HY000", "This command is not supported in the prepared statement protocol yet")
	}
	if statement.Kind == sqlscan.KindRefused {
		return s.refuse(string(statement.Refusal), refusalCode(statement.Refusal), "42000", refusalMessage(statement))
	}
	if len(s.statements) >= maxClientStatements || s.statementBytes+len(query) > maxClientStatementBytes {
		return s.refuse("prepared_limit", 1461, "42000", "Can't create more prepared statements on this connection; close unused ones")
	}
	s.lastStatement = nil
	created := &clientStatement{id: s.nextStatementID(), query: query, statement: statement, settings: s.settings, own: s.untracked}
	key := s.preparedKey(query)
	if key != "" {
		if answer := s.service.prepared.find(key, time.Now()); answer != nil {
			return s.answerPrepare(created, answer)
		}
	}
	generation := s.service.prepared.currentGeneration()
	recorder := &answerRecorder{client: s.client}
	err := s.run(ctx, &request{
		statement: sqlscan.Statement{Kind: sqlscan.KindRead},
		query:     query,
		payload:   payload,
		shape:     wire.ShapePrepare,
		rewriteID: &created.id,
		recorder:  recorder,
		prepared:  created,
	})
	if err == nil && key != "" && s.lastStatement == created && !recorder.full {
		if answer := newPreparedAnswer(recorder.frames, time.Now()); answer != nil {
			s.service.prepared.store(key, answer, generation)
		}
	}
	return err
}

// preparedKey identifies the answer to a PREPARE of this session. It is empty
// when the answer may depend on something only this session has, such as a
// temporary table.
// tags: prepared_statements
func (s *session) preparedKey(query string) string {
	if s.pinned != "" {
		return ""
	}
	return s.settings.key + "\x00" + query
}

// answerPrepare answers PREPARE without the database. EXECUTE prepares the
// statement on its connection where necessary.
// tags: prepared_statements
func (s *session) answerPrepare(created *clientStatement, answer *storedAnswer) error {
	created.parameters, created.columns = answer.parameters, answer.columns
	s.adoptStatement(created)
	s.service.localAnswers.Add(1)
	s.notes = diagnostics{}
	if _, err := s.client.Write(answer.forClient(created.id, s.status)); err != nil {
		return err
	}
	return s.client.Flush()
}

// checkPreparedAnswer forgets an answer that no longer describes the tables.
// Changes made through this gateway are known, others show up here.
// tags: prepared_statements
func (s *session) checkPreparedAnswer(executed *clientStatement, summary wire.Summary) {
	changed := executed.columns > 0 && summary.ResultSets > 0 && summary.ResultColumns != uint64(executed.columns) ||
		summary.Err != nil && strings.HasPrefix(summary.Err.State, "42") // unknown table or column, no access
	if changed {
		s.service.prepared.drop(executed.settings.key + "\x00" + executed.query)
	}
}

// nextStatementID skips ids in use after the counter has wrapped around, and the
// two values with a special meaning.
// tags: prepared_statements
func (s *session) nextStatementID() uint32 {
	for {
		s.statementID++
		if _, used := s.statements[s.statementID]; !used && s.statementID != 0 && s.statementID != latestStatementID {
			return s.statementID
		}
	}
}

// tags: prepared_statements
func (s *session) find(body []byte) (*clientStatement, bool) {
	if len(body) < 4 {
		return nil, false
	}
	id := binary.LittleEndian.Uint32(body)
	if id == latestStatementID {
		return s.lastStatement, s.lastStatement != nil
	}
	found, ok := s.statements[id]
	return found, ok
}

// tags: prepared_statements
func (s *session) execute(ctx context.Context, payload []byte) error {
	found, ok := s.find(payload[1:])
	if !ok || len(payload) < executeHeaderBytes {
		return writeError(s.client, 1, 1243, "HY000", "Unknown prepared statement handler given to mysqld_stmt_execute")
	}
	s.sql = found.query
	if found.overflow {
		s.dropLongData(found)
		return s.refuse("prepared_limit", 1153, "08S01", "Got a packet bigger than 'max_allowed_packet' bytes in long parameter data")
	}
	if refused, err := s.checkAllowed(found.statement); refused {
		return err
	}
	payload, ok = found.normalize(payload)
	if !ok {
		return writeError(s.client, 1, 1210, "HY000", "Incorrect arguments to mysqld_stmt_execute")
	}
	err := s.run(ctx, &request{statement: found.statement, query: found.query, payload: payload, shape: wire.ShapeQuery, prepared: found})
	s.dropLongData(found)
	return err
}

// normalize makes an EXECUTE command independent of earlier ones. Clients send
// parameter types only the first time, but the next connection has not seen
// them. A cursor request is dropped: the server may always answer with the full
// result instead, and clients must accept that.
// tags: prepared_statements
func (c *clientStatement) normalize(payload []byte) ([]byte, bool) {
	payload[statementIDEnd] = 0
	if c.parameters == 0 {
		return payload, true
	}
	flag := executeHeaderBytes + (c.parameters+7)/8
	if len(payload) <= flag {
		return nil, false
	}
	typeBytes := 2 * c.parameters
	if payload[flag] == 1 {
		if len(payload) < flag+1+typeBytes {
			return nil, false
		}
		c.types = append(c.types[:0], payload[flag+1:flag+1+typeBytes]...)
		return payload, true
	}
	if len(c.types) != typeBytes {
		return nil, false
	}
	complete := make([]byte, 0, len(payload)+typeBytes)
	complete = append(complete, payload[:flag]...)
	complete = append(complete, 1)
	complete = append(complete, c.types...)
	return append(complete, payload[flag+1:]...), true
}

// keepLongData stores a parameter piece until EXECUTE decides on a connection.
// The protocol has no reply here, so an overflow is reported by EXECUTE. All
// statements of a client share one limit.
// tags: prepared_statements
func (s *session) keepLongData(payload []byte) {
	found, ok := s.find(payload[1:])
	if !ok || len(payload) < longDataHeaderBytes || found.overflow {
		return
	}
	size := len(payload) + longPieceOverhead
	if s.statementBytes+size > maxClientStatementBytes {
		s.dropLongData(found)
		found.overflow = true
		return
	}
	found.longData = append(found.longData, payload)
	found.longBytes += size
	s.statementBytes += size
}

// tags: prepared_statements
func (s *session) dropLongData(statement *clientStatement) {
	s.statementBytes -= statement.longBytes
	statement.longData, statement.longBytes, statement.overflow = nil, 0, false
}

// tags: prepared_statements
func (s *session) closeStatement(body []byte) {
	if found, ok := s.find(body); ok {
		if found.own && s.conn != nil {
			s.closeUpstream(found.upstreamID)
		}
		s.dropLongData(found)
		s.statementBytes -= len(found.query)
		delete(s.statements, found.id)
		if s.lastStatement == found {
			s.lastStatement = nil
		}
	}
}

// tags: prepared_statements
func (s *session) resetStatement(body []byte) error {
	found, ok := s.find(body)
	if !ok {
		return writeError(s.client, 1, 1243, "HY000", "Unknown prepared statement handler given to mysqld_stmt_reset")
	}
	s.dropLongData(found)
	return s.replyOK()
}

// registerStatement keeps a statement the database has just prepared.
// tags: prepared_statements
func (s *session) registerStatement(created *clientStatement, summary wire.Summary) {
	created.parameters, created.columns = int(summary.Parameters), int(summary.Columns)
	s.adoptStatement(created)
	if created.own {
		created.upstreamID = summary.StatementID
		return
	}
	s.cacheUpstreamStatement(statementKey(created.settings, created.query), summary.StatementID)
}

// tags: prepared_statements
func (s *session) adoptStatement(created *clientStatement) {
	s.statements[created.id] = created
	s.lastStatement = created
	s.statementBytes += len(created.query)
}

// tags: prepared_statements
func (s *session) cacheUpstreamStatement(key string, id uint32) {
	for _, stale := range stateOf(s.conn).prepared.add(key, id) {
		s.closeUpstream(stale)
	}
}

// closeUpstream closes a statement on the leased connection. If that breaks the
// connection, the next command finds out.
// tags: prepared_statements
func (s *session) closeUpstream(id uint32) {
	command := binary.LittleEndian.AppendUint32([]byte{protocol.CommandStmtClose}, id)
	_ = s.conn.Link.WriteCommandNoReply(command, s.service.timeouts.write)
}

// The meaning of a statement depends on the settings it was prepared under.
// tags: prepared_statements
func statementKey(settings profile, query string) string { return settings.key + "\x00" + query }

// asksOnlyForState matches statements about the one before. Their text means the
// same under all settings.
var asksOnlyForState = regexp.MustCompile("(?i)^\\s*select\\s+(found_rows\\s*\\(\\s*\\)|row_count\\s*\\(\\s*\\)|@@(session\\.|local\\.)?(warning|error)_count)(\\s+(as\\s+)?`?\\w+`?)?\\s*;?\\s*$")

// bindStatement points an EXECUTE at the statement on the leased connection and
// delivers long parameter data. A server error means the statement no longer
// prepares, for example because its table is gone.
// tags: prepared_statements
func (s *session) bindStatement(ctx context.Context, r *request) (*wire.ServerError, error) {
	if r.rewriteID != nil { // PREPARE itself
		return nil, nil
	}
	link := s.conn.Link
	id := r.prepared.upstreamID
	if !r.prepared.own {
		var refused *wire.ServerError
		var err error
		if id, refused, err = s.sharedStatement(ctx, r.prepared); err != nil || refused != nil {
			return refused, err
		}
	}
	for _, piece := range r.prepared.longData {
		binary.LittleEndian.PutUint32(piece[1:], id)
		if err := link.WriteCommandNoReply(piece, s.service.timeouts.write); err != nil {
			return nil, err
		}
	}
	binary.LittleEndian.PutUint32(r.payload[1:], id)
	return nil, nil
}

// sharedStatement returns the id of a statement on the leased connection, where
// any client with the same settings may have prepared it before.
// tags: prepared_statements
func (s *session) sharedStatement(ctx context.Context, statement *clientStatement) (uint32, *wire.ServerError, error) {
	settings := s.settings.readingAs(statement.settings)
	key := statementKey(settings, statement.query)
	if id, known := stateOf(s.conn).prepared.get(key); known {
		return id, nil, nil
	}
	prepare := s.prepareUpstream
	if settings.key != s.settings.key || s.untracked {
		prepare = s.prepareAsBefore
		// Changing settings first would make FOUND_ROWS() and the like forget
		// what the client asks for.
		if reads := statement.statement; reads.ReadsFoundRows || reads.ReadsRowCount || reads.ReadsWarnings {
			if !asksOnlyForState.MatchString(statement.query) {
				return 0, &wire.ServerError{Code: 1235, State: "42000", Message: "This statement reads the result of the previous one and was prepared with another schema, sql_mode or character set; prepare it again"}, nil
			}
			prepare = s.prepareUpstream
		}
	}
	id, refused, err := prepare(ctx, statement)
	if err == nil && refused == nil {
		s.cacheUpstreamStatement(key, id)
	}
	return id, refused, err
}

// prepareUpstream prepares a statement of the client on the leased connection.
// tags: prepared_statements
func (s *session) prepareUpstream(ctx context.Context, statement *clientStatement) (uint32, *wire.ServerError, error) {
	link := s.conn.Link
	command := append([]byte{protocol.CommandStmtPrepare}, statement.query...)
	if err := link.WriteCommand(command, s.service.timeouts.write); err != nil {
		return 0, nil, err
	}
	if err := s.await(ctx, sqlscan.KindRead); err != nil {
		return 0, nil, err
	}
	summary, err := link.Forward(nil, wire.ShapePrepare, 1, s.service.timeouts.read, nil)
	if err != nil || summary.Err != nil {
		return 0, summary.Err, err
	}
	if int(summary.Parameters) != statement.parameters {
		return 0, &wire.ServerError{Code: 1210, State: "HY000", Message: "Incorrect arguments to mysqld_stmt_execute"}, nil
	}
	return summary.StatementID, nil, nil
}

// prepareAsBefore prepares a statement under the settings the client had at its
// PREPARE. In MySQL a statement keeps its schema, sql_mode and character set, so
// after USE it still works on the tables of the schema it was prepared in.
// Afterwards the connection has the settings of now again, or it is closed.
// tags: prepared_statements, session_settings
func (s *session) prepareAsBefore(ctx context.Context, statement *clientStatement) (uint32, *wire.ServerError, error) {
	link := s.conn.Link
	then, _ := statement.settings.textSettings()
	if _, changed := then.entry("sql_mode"); !changed {
		then = then.with([]sqlscan.Setting{{Key: "sql_mode", SQL: "SESSION sql_mode=DEFAULT"}})
	}
	var now []string
	var schema *string
	err := s.control(ctx, func(ctx context.Context) (err error) {
		now, schema, err = readTextSettings(ctx, link)
		return err
	})
	var refused *wire.ServerError
	if errors.As(err, &refused) {
		return 0, refused, nil // nothing has changed yet
	} else if err != nil {
		return 0, nil, err
	}
	if wanted, selects := then.entry("database"); selects {
		if schema == nil { // a connection cannot go back to that
			return 0, &wire.ServerError{Code: 1046, State: "3D000", Message: "No database selected"}, nil
		}
		if current := databaseSetting(*schema); current == wanted {
			then = then.without("database")
		} else {
			now = append(now, current.SQL)
		}
	}
	var id uint32
	err = s.control(ctx, func(ctx context.Context) error { return execAll(ctx, link, then.statements()) })
	if err == nil {
		id, refused, err = s.prepareUpstream(ctx, statement)
	} else if errors.As(err, &refused) {
		err = nil // such as an unknown schema; some settings may have changed
	}
	if err != nil {
		return 0, nil, err
	}
	if err = s.control(ctx, func(ctx context.Context) error { return execAll(ctx, link, now) }); err != nil {
		_ = link.Close()
		return 0, nil, fmt.Errorf("restore the settings of the session: %v", err)
	}
	return id, refused, nil
}

// readTextSettings returns the current schema, and the statement that gives the
// connection its present sql_mode and character sets again. They are read from
// the connection, because a client that keeps its connection can have set them
// in ways the gateway does not follow.
// tags: prepared_statements, session_settings
func readTextSettings(ctx context.Context, link *wire.Conn) (statements []string, schema *string, err error) {
	rows, err := link.QueryRows(ctx, "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client, @@SESSION.collation_connection, @@SESSION.character_set_results, DATABASE()", 1)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) != 1 || len(rows[0]) != 5 {
		return nil, nil, errors.New("the database did not tell the settings of the session")
	}
	mode, client, connection, results := rows[0][0], rows[0][1], rows[0][2], rows[0][3]
	resultsValue := "NULL"
	if results != nil {
		resultsValue = "'" + *results + "'"
	}
	return []string{"SET SESSION sql_mode='" + text(mode) + "', SESSION character_set_client='" + text(client) +
		"', SESSION collation_connection='" + text(connection) + "', SESSION character_set_results=" + resultsValue}, rows[0][4], nil
}

// tags: session_settings
func execAll(ctx context.Context, link *wire.Conn, statements []string) error {
	for _, statement := range statements {
		if _, err := link.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// preparedCache remembers which statements one connection has prepared. The
// least recently used ones are closed first.
type preparedCache struct {
	byKey map[string]*list.Element
	order *list.List // most recently used first
}

type preparedEntry struct {
	key string
	id  uint32
}

// tags: prepared_statements
func (c *preparedCache) get(key string) (uint32, bool) {
	element, ok := c.byKey[key]
	if !ok {
		return 0, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*preparedEntry).id, true
}

// add stores id and returns the ids that must be closed on the connection.
// tags: prepared_statements
func (c *preparedCache) add(key string, id uint32) []uint32 {
	if c.byKey == nil {
		c.byKey = make(map[string]*list.Element)
		c.order = list.New()
	}
	if element, ok := c.byKey[key]; ok {
		entry := element.Value.(*preparedEntry)
		stale := entry.id
		entry.id = id
		c.order.MoveToFront(element)
		return []uint32{stale}
	}
	c.byKey[key] = c.order.PushFront(&preparedEntry{key: key, id: id})
	if c.order.Len() <= maxConnectionStatements {
		return nil
	}
	oldest := c.order.Remove(c.order.Back()).(*preparedEntry)
	delete(c.byKey, oldest.key)
	return []uint32{oldest.id}
}

// forgetAll follows a session reset, which closes every statement server-side.
// tags: prepared_statements
func (c *preparedCache) forgetAll() { *c = preparedCache{} }
