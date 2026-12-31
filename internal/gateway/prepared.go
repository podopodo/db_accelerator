package gateway

import (
	"container/list"
	"context"
	"encoding/binary"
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
	created := &clientStatement{id: s.nextStatementID(), query: query, statement: statement}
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
func (s *session) answerPrepare(created *clientStatement, answer *preparedAnswer) error {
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
	if key := s.preparedKey(executed.query); changed && key != "" {
		s.service.prepared.drop(key)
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
	s.cacheUpstreamStatement(created.query, summary.StatementID)
}

// tags: prepared_statements
func (s *session) adoptStatement(created *clientStatement) {
	s.statements[created.id] = created
	s.lastStatement = created
	s.statementBytes += len(created.query)
}

// tags: prepared_statements
func (s *session) cacheUpstreamStatement(query string, id uint32) {
	for _, stale := range stateOf(s.conn).prepared.add(statementKey(s.conn, query), id) {
		command := binary.LittleEndian.AppendUint32([]byte{protocol.CommandStmtClose}, stale)
		if s.conn.Link.WriteCommandNoReply(command, s.service.timeouts.write) != nil {
			return // the connection is broken now; settle handles it
		}
	}
}

// The meaning of a statement depends on the settings it was prepared under.
// tags: prepared_statements
func statementKey(conn *databaseConn, query string) string { return conn.Profile + "\x00" + query }

// bindStatement points an EXECUTE at the statement on the leased connection and
// delivers long parameter data. A server error means the statement no longer
// prepares, for example because its table is gone.
// tags: prepared_statements
func (s *session) bindStatement(ctx context.Context, r *request) (*wire.ServerError, error) {
	if r.rewriteID != nil { // PREPARE itself
		return nil, nil
	}
	link := s.conn.Link
	id, known := stateOf(s.conn).prepared.get(statementKey(s.conn, r.prepared.query))
	if !known {
		command := append([]byte{protocol.CommandStmtPrepare}, r.prepared.query...)
		if err := link.WriteCommand(command, s.service.timeouts.write); err != nil {
			return nil, err
		}
		if err := s.await(ctx, sqlscan.KindRead); err != nil {
			return nil, err
		}
		summary, err := link.Forward(nil, wire.ShapePrepare, 1, s.service.timeouts.read, nil)
		if err != nil {
			return nil, err
		}
		if summary.Err != nil {
			return summary.Err, nil
		}
		if int(summary.Parameters) != r.prepared.parameters {
			return &wire.ServerError{Code: 1210, State: "HY000", Message: "Incorrect arguments to mysqld_stmt_execute"}, nil
		}
		id = summary.StatementID
		s.cacheUpstreamStatement(r.prepared.query, id)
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
