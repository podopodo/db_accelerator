package gateway

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

const (
	maxDiagnosticsBytes = 4 << 20

	// foundRowsGrace is how long a connection waits for the SELECT FOUND_ROWS()
	// that normally follows SQL_CALC_FOUND_ROWS at once.
	foundRowsGrace = 2 * time.Second

	reportedStatus = protocol.ServerStatusAutocommit | protocol.ServerStatusInTransaction | protocol.ServerStatusNoBackslashEscapes | protocol.ServerStatusANSIQuotes
)

// errSessionLost ends a client session whose transaction or other state went
// away with its database connection. Going on would run later statements
// outside the transaction the client believes it is in.
var errSessionLost = errors.New("client session state was lost with its database connection")

// errRefused ends a client session after a statement that got no connection.
var errRefused = errors.New("the statement got no database connection")

// diagnostics answers SHOW WARNINGS after the connection went back to the pool.
type diagnostics struct {
	frames   []byte // raw SHOW WARNINGS response; nil when there were none
	warnings uint16
	errors   uint16
	lost     bool // could not be read from the database
}

// session is one logged-in client. Only its own goroutine uses it.
type session struct {
	service      *Service
	monitor      *sessionMonitor
	client       *protocol.Client
	facts        *serverFacts
	handshake    *protocol.Handshake
	capabilities protocol.Capability
	foundRows    bool
	login        profile // settings right after login
	loginMode    string  // sql_mode right after login

	settings profile
	options  sqlscan.Options
	status   uint16
	notes    diagnostics
	sql      string // text of the command being served, when it has one

	// learnWarnings is set after a SET with a warning, until its warning list has
	// been read.
	learnWarnings func(diagnostics)

	// alive checks for await whether the client is still there and leaves the
	// answer in gone. It is made once, not for every statement.
	alive func() error
	gone  error

	// conn is the leased connection. Between commands it is kept only while
	// holding reports a reason, or for a moment when lingering.
	conn             *databaseConn
	lingering        bool
	held             string // reason reported to the operator
	last             *databaseConn
	pinned           string // state no other connection has, until disconnect
	tableLock        bool
	noSchema         bool // the client dropped its schema; other connections have one selected
	untracked        bool // sql_mode or character sets may differ from settings on the held connection
	begun            bool // the client was told that BEGIN succeeded; the database was not heard yet
	nextTransaction  bool // SET TRANSACTION waits for the next transaction
	foundRowsPending bool
	resetOnRelease   bool

	// LAST_INSERT_ID(): insertID is the client's value. insertSynced means the
	// leased connection holds it natively. insertDirty means the connection may
	// hold a value that has not been read yet. Idle connections always hold 0.
	insertID     uint64
	insertSynced bool
	insertUnread bool // the connection may know a newer value than insertID
	insertDirty  bool
	insertLost   bool // the value went away with a connection

	statements     map[uint32]*clientStatement
	lastStatement  *clientStatement // result of the latest PREPARE; nil if it failed
	statementBytes int
	statementID    uint32
}

// tags: gateway_session, session_settings
func (s *session) restoreLogin() {
	s.settings = s.login
	s.status = protocol.ServerStatusAutocommit
	s.useSQLMode(s.loginMode)
	s.insertID, s.insertLost = 0, false
	s.notes = diagnostics{}
	clear(s.statements)
	s.lastStatement = nil
	s.statementBytes = 0
}

// checkLogin finds out at login what a direct client finds out at login: that
// the schema or charset is unknown, that the database is down, or that there are
// too many connections. Applications handle a failed login, but may take a failed
// statement for an answer: WordPress then offers to install itself. In normal
// operation the database is not asked.
// tags: gateway_login, session_settings, failure_recovery
func (s *session) checkLogin(ctx context.Context) error {
	if s.service.settings.knows(s.login.entries) && !s.service.troubled() {
		return nil
	}
	if err := s.take(ctx, 0); err != nil {
		if unavailableReason(err) != "session_setting" {
			s.service.recordUnavailable(err)
		}
		return err
	}
	s.service.settings.remember(s.login.entries)
	return s.settle(ctx)
}

// tags: gateway_session
func (s *session) serve(ctx context.Context) error {
	s.monitor.resting(time.Now(), "", s.settings)
	for {
		if s.conn != nil && s.holding() == "found_rows" {
			waiting, err := s.client.Pending(foundRowsGrace)
			if err != nil {
				return err
			}
			if !waiting {
				s.foundRowsPending = false
				if err := s.settle(ctx); err != nil {
					return err
				}
			}
		}
		if s.lingering {
			waiting, err := s.client.Pending(insertIDGrace)
			if err != nil {
				return err
			}
			if !waiting {
				s.release(ctx)
			}
		}
		message, err := s.client.ReadCommand(!s.openWork())
		if err != nil {
			return err
		}
		if message.Sequence != 0 || len(message.Payload) == 0 {
			return protocol.ErrSequence
		}
		s.service.clientBytes.Add(uint64(len(message.Payload) + protocol.HeaderBytes))
		if message.Payload[0] == protocol.CommandQuit {
			return nil
		}
		if err := s.dispatch(ctx, message.Payload); err != nil {
			return err
		}
		s.sql = ""
		s.monitor.resting(time.Now(), s.heldFor(), s.settings)
	}
}

// openWork reports work that a shutdown should let the client finish.
// tags: gateway_session, server_shutdown
func (s *session) openWork() bool {
	return s.conn != nil && (s.inTransaction() || s.tableLock || s.nextTransaction)
}

// tags: gateway_session
func (s *session) dispatch(ctx context.Context, payload []byte) error {
	body := payload[1:]
	switch payload[0] {
	case protocol.CommandQuery:
		return s.query(ctx, payload)
	case protocol.CommandPing:
		return s.ping(ctx)
	case protocol.CommandInitDB:
		return s.selectDatabase(ctx, string(body))
	case protocol.CommandFieldList:
		return s.run(ctx, &request{payload: payload, shape: wire.ShapeFieldList, statement: sqlscan.Statement{Kind: sqlscan.KindRead}})
	case protocol.CommandStmtPrepare:
		return s.prepare(ctx, payload)
	case protocol.CommandStmtExecute:
		return s.execute(ctx, payload)
	case protocol.CommandStmtSendLongData:
		s.keepLongData(payload)
		return nil
	case protocol.CommandStmtClose:
		s.closeStatement(body)
		return nil
	case protocol.CommandStmtReset:
		return s.resetStatement(body)
	case protocol.CommandStmtFetch:
		return s.refuse("prepared_cursor", 1421, "HY000", "The statement has no open cursor")
	case protocol.CommandChangeUser:
		return s.changeUser(ctx, payload)
	case protocol.CommandResetConnection:
		return s.reset(ctx)
	case protocol.CommandSetOption:
		if len(body) == 2 && body[0] == 1 && body[1] == 0 { // MYSQL_OPTION_MULTI_STATEMENTS_OFF
			_, err := s.client.WriteMessage(1, protocol.EOFPayload(s.status, 0))
			return err
		}
		return s.refuse("multi_statement", 1235, "42000", "Database Accelerator does not support multi-statements")
	default:
		return s.refuse("unknown_command", 1047, "08S01", "Unknown command: not supported by Database Accelerator")
	}
}

// tags: gateway_session
func (s *session) refuse(reason string, code uint16, state, message string) error {
	s.service.recordRejection(reason)
	description := message
	if s.sql != "" {
		description += ": " + sqlscan.Digest(s.sql, s.options)
	}
	s.service.telemetry.Event("warning", "statement_refused", description)
	return writeError(s.client, 1, code, state, message)
}

// replyOK answers a command that needs nothing from the database.
// tags: gateway_session
func (s *session) replyOK() error {
	s.service.localAnswers.Add(1)
	s.notes = diagnostics{}
	_, err := s.client.WriteMessage(1, protocol.OKPayload(0, 0, s.status, 0))
	return err
}

// replyWarned is replyOK for a statement that is known to give warnings.
// tags: gateway_session, session_diagnostics
func (s *session) replyWarned(notes diagnostics) error {
	s.service.localAnswers.Add(1)
	s.notes = notes
	_, err := s.client.WriteMessage(1, protocol.OKPayload(0, 0, s.status, notes.warnings))
	return err
}

// tags: gateway_session
func (s *session) inTransaction() bool {
	return s.status&protocol.ServerStatusInTransaction != 0
}

// holding names the reason this client must keep its database connection, or
// returns "" when the connection can serve other clients.
// tags: gateway_session, connection_pool
func (s *session) holding() string {
	switch {
	case s.pinned != "":
		return s.pinned
	case s.inTransaction():
		return "transaction"
	case s.tableLock:
		return "table_lock"
	case s.noSchema:
		return "no_schema"
	case s.nextTransaction:
		return "transaction_setting"
	case s.foundRowsPending:
		return "found_rows"
	}
	return ""
}

// holds reports whether the session has a connection with state of the client.
// tags: gateway_session, connection_pool
func (s *session) holds() bool { return s.conn != nil && !s.lingering }

// heldFor is holding for a session that has a connection.
// tags: gateway_session, session_list
func (s *session) heldFor() string {
	if s.conn == nil {
		return ""
	}
	return s.holding()
}

// take makes sure the session has a leased connection with its settings.
// tags: gateway_session, connection_pool, admission
func (s *session) take(ctx context.Context, bytes int) error {
	if s.lingering && !hasSettings(s.conn, s.settings) {
		s.release(ctx)
	}
	s.lingering = false
	if s.conn != nil {
		return nil
	}
	want := databaseWant{FoundRows: s.foundRows, Profile: s.settings.key, Prefer: s.last, Bytes: int64(bytes)}
	conn := s.service.database.Take(want)
	if conn == nil || !hasSettings(conn, s.settings) {
		var err error
		if conn, err = s.service.lease(ctx, conn, want, s.settings); err != nil {
			return err
		}
	}
	s.conn, s.last = conn, conn
	s.insertSynced = s.insertID == 0 && !s.insertLost
	s.insertDirty, s.insertUnread = false, false
	return nil
}

// settle runs after every command that used a connection. It reads what the
// client may still ask about and returns the connection to the pool, unless the
// client needs to keep it.
// tags: gateway_session, connection_pool
func (s *session) settle(ctx context.Context) error {
	learn := s.learnWarnings
	s.learnWarnings = nil
	if s.conn == nil {
		return nil
	}
	if s.conn.Link.Broken() {
		return s.dropConnection()
	}
	if s.notes.errors > 0 || (s.notes.warnings > 0 && s.holding() == "") {
		if err := s.control(ctx, s.readDiagnostics); err != nil {
			return s.dropConnection()
		}
		if learn != nil && !s.notes.lost {
			learn(s.notes)
		}
	}
	if reason := s.holding(); reason != "" {
		s.recordHeld(reason)
		return nil
	}
	if s.insertDirty && !s.resetOnRelease && s.service.database.Spare() {
		s.linger()
		return nil
	}
	s.release(ctx)
	return nil
}

// release returns the connection to the pool without anything of the client.
// tags: gateway_session, connection_pool
func (s *session) release(ctx context.Context) {
	if s.insertDirty {
		if err := s.control(ctx, s.readInsertID); err != nil {
			_ = s.dropConnection() // nothing is held, so only the id is lost
			return
		}
	}
	if s.resetOnRelease {
		stateOf(s.conn).unknown = true
	}
	s.service.database.Release(s.letGo())
}

// recordHeld tells the operator why the client keeps its connection. An empty
// reason means that it does not.
// tags: gateway_session, session_list, metrics
func (s *session) recordHeld(reason string) {
	if s.held != reason {
		s.service.recordHold(s.held, reason)
		s.held = reason
	}
}

// control runs a step of the gateway's own on the leased connection, within the
// time allowed for these.
// tags: gateway_session
func (s *session) control(ctx context.Context, step func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, s.service.timeouts.control)
	defer cancel()
	return step(ctx)
}

// letGo ends the session's claim on its connection and returns it.
// tags: gateway_session, connection_pool
func (s *session) letGo() *databaseConn {
	conn := s.conn
	s.recordHeld("")
	s.conn = nil
	s.lingering = false
	s.begun = false
	s.pinned = ""
	s.tableLock = false
	s.noSchema = false
	s.untracked = false
	s.nextTransaction = false
	s.foundRowsPending = false
	s.resetOnRelease = false
	s.status &^= protocol.ServerStatusInTransaction
	return conn
}

// dropConnection closes a connection that can no longer be used. It returns
// errSessionLost when client state went with it. A LAST_INSERT_ID() that was not
// read yet ends the session later, if the client asks for it.
// tags: gateway_session, failure_recovery
func (s *session) dropConnection() error {
	lost := s.holding() != ""
	s.insertLost = s.insertLost || s.insertUnread
	s.service.database.Discard(s.letGo())
	s.last = nil
	if lost {
		return errSessionLost
	}
	return nil
}

// readDiagnostics keeps the warning list for a later SHOW WARNINGS. After an
// error it also reveals whether the database rolled the transaction back: an
// error packet carries no transaction status.
// tags: gateway_session, session_diagnostics
func (s *session) readDiagnostics(ctx context.Context) error {
	frames, summary, err := s.conn.Link.Capture(ctx, "SHOW WARNINGS", maxDiagnosticsBytes)
	if err != nil {
		s.notes = diagnostics{warnings: s.notes.warnings, errors: s.notes.errors, lost: true}
		if !isServerError(err) {
			return err
		}
	}
	if summary.StatusKnown {
		s.status = summary.Status & reportedStatus
	}
	s.notes.frames = frames
	if s.notes.errors > 0 {
		s.notes.warnings = uint16(min(summary.Rows, 1<<16-1))
	}
	return nil
}

// tags: gateway_session
func (s *session) ping(ctx context.Context) error {
	if !s.holds() && s.service.upstreamRecentlyAlive() {
		_, err := s.client.WriteMessage(1, protocol.OKPayload(0, 0, s.status, 0))
		return err
	}
	notes := s.notes
	err := s.run(ctx, &request{payload: []byte{protocol.CommandPing}, shape: wire.ShapeSimple, statement: sqlscan.Statement{Kind: sqlscan.KindRead}, keepsState: true})
	s.notes = notes
	return err
}

// tags: gateway_session, session_settings
func (s *session) selectDatabase(ctx context.Context, name string) error {
	if name == "" {
		return writeError(s.client, 1, 1046, "3D000", "No database selected")
	}
	setting := databaseSetting(name)
	return s.query(ctx, append([]byte{protocol.CommandQuery}, setting.SQL...))
}

// reset serves COM_RESET_CONNECTION, which client pools send between users.
// tags: gateway_session, session_settings
func (s *session) reset(ctx context.Context) error {
	if s.noSchema {
		return s.resetWithoutSchema(ctx)
	}
	s.abandon()
	database, selected := s.settings.entry("database")
	s.restoreLogin()
	if selected { // the current schema survives a reset
		s.settings = s.settings.with([]sqlscan.Setting{database})
	}
	return s.replyOK()
}

// resetWithoutSchema serves COM_RESET_CONNECTION after the client has dropped its
// schema. A reset selects none, so the client goes on with this connection.
// tags: gateway_session, session_settings
func (s *session) resetWithoutSchema(ctx context.Context) error {
	s.restoreLogin()
	s.settings = s.settings.without("database")
	err := s.control(ctx, func(ctx context.Context) error {
		if err := s.service.resetLink(ctx, s.conn); err != nil {
			return err
		}
		return s.service.prepareLink(ctx, s.conn, s.settings)
	})
	if err != nil {
		return errors.Join(s.dropConnection(), err)
	}
	s.pinned = ""
	s.untracked, s.tableLock, s.nextTransaction, s.foundRowsPending = false, false, false, false
	s.insertSynced, s.insertDirty, s.insertUnread = true, false, false
	s.recordHeld(s.holding())
	return s.replyOK()
}

// abandon returns the connection after the client left or started over.
// Everything the client left behind, such as an open transaction or a lock, is
// undone right away.
// tags: gateway_session, connection_pool
func (s *session) abandon() {
	if s.conn == nil {
		return
	}
	if s.lingering {
		s.release(context.Background())
		return
	}
	begun := s.begun // the connection still owes an answer
	conn := s.letGo()
	ctx, cancel := context.WithTimeout(context.Background(), s.service.timeouts.control)
	defer cancel()
	if begun || conn.Link.Broken() || s.service.resetLink(ctx, conn) != nil {
		s.service.resetDiscards.Add(1)
		s.service.database.Discard(conn)
		return
	}
	s.service.database.Release(conn)
}

// tags: session_settings
func databaseSetting(name string) sqlscan.Setting {
	return sqlscan.Setting{Key: "database", SQL: "USE `" + strings.ReplaceAll(name, "`", "``") + "`"}
}

// tags: gateway_session
func formatUint(value uint64) string { return strconv.FormatUint(value, 10) }
