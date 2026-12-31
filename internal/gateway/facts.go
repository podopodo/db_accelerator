package gateway

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/upstream"
	"github.com/podopodo/db_accelerator/internal/wire"
)

type collation struct {
	name    string
	charset string
}

// serverFacts holds what the gateway must know about the database to answer the
// login handshake and to read SQL the way the database does.
type serverFacts struct {
	version   string
	mariaDB   bool
	sqlMode   string
	defaultID byte // collation id for the greeting
	firstRead time.Time

	mu     sync.Mutex
	logins map[byte]collation // what each login collation id turns into
}

const (
	factsLifetime   = time.Minute
	factsPatience   = time.Second
	factsRetryAfter = 500 * time.Millisecond
)

type factCache struct {
	mu       sync.Mutex
	value    *serverFacts
	readAt   time.Time
	failure  error
	failedAt time.Time
	reading  chan struct{} // closed when the present attempt to read is over
}

// serverFacts returns cached facts, which one login per minute has read again
// with a dedicated connection. Nobody waits for that unless there are no facts
// yet: a database that restarts may not answer for seconds. Only after a longer
// time without logins, a login gives the database a moment to answer first.
// After a failure waiting clients share the answer instead of each trying.
// tags: server_facts, failure_recovery
func (s *Service) serverFacts(ctx context.Context) (*serverFacts, error) {
	for {
		s.facts.mu.Lock()
		value, age := s.facts.value, time.Since(s.facts.readAt)
		if value != nil && age < factsLifetime {
			s.facts.mu.Unlock()
			return value, nil
		}
		if failure := s.facts.failure; value == nil && failure != nil && time.Since(s.facts.failedAt) < factsRetryAfter {
			s.facts.mu.Unlock()
			return nil, failure
		}
		if s.facts.reading == nil {
			s.facts.reading = make(chan struct{})
			go s.refreshFacts(s.facts.reading)
		}
		reading := s.facts.reading
		s.facts.mu.Unlock()
		var patience <-chan time.Time
		if value != nil {
			if age < 2*factsLifetime {
				return value, nil
			}
			patience = time.After(factsPatience)
		}
		select {
		case <-reading:
		case <-patience:
			return value, nil
		case <-ctx.Done():
			return nil, &unavailableError{cause: ctx.Err()}
		}
	}
}

// refreshFacts reads the facts for everyone who waits for reading. Old ones stay
// in use when the database cannot be asked or says the same.
// tags: server_facts, failure_recovery
func (s *Service) refreshFacts(reading chan struct{}) {
	facts, err := s.readFacts(context.Background())
	s.facts.mu.Lock()
	defer s.facts.mu.Unlock()
	if s.facts.reading != reading {
		return // forgetFactsIfChanged knows better; this may be the old server
	}
	s.endReadingLocked()
	now, current := time.Now(), s.facts.value
	switch {
	case err == nil:
		if current != nil && current.version != facts.version {
			s.databaseChanged(current.version, facts.version)
		}
		if current == nil || !current.describes(facts) || now.Sub(current.firstRead) > connectionLifetime {
			s.facts.value = facts
		}
		s.facts.readAt, s.facts.failure = now, nil
	case current != nil:
		s.facts.readAt = now
	default:
		s.databaseFailed(err)
		s.facts.failure, s.facts.failedAt = &unavailableError{cause: err}, now
	}
}

// endReadingLocked lets everyone who waits for the facts look again.
// tags: server_facts
func (s *Service) endReadingLocked() {
	if s.facts.reading != nil {
		close(s.facts.reading)
		s.facts.reading = nil
	}
}

// describes reports that f, with the login collations it has learned, is still
// right for a database with these newer facts.
// tags: server_facts
func (f *serverFacts) describes(newer *serverFacts) bool {
	return f.version == newer.version && f.mariaDB == newer.mariaDB && f.sqlMode == newer.sqlMode && f.defaultID == newer.defaultID
}

// tags: server_facts
func (s *Service) readFacts(ctx context.Context) (*serverFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, s.dialConfig.DialTimeout+s.timeouts.control)
	defer cancel()
	conn, err := wire.Dial(ctx, s.dialConfig)
	if err != nil {
		return nil, err
	}
	defer conn.Quit()
	s.markUpstreamReply()
	return readServerFacts(ctx, conn)
}

// forgetFactsIfChanged drops cached facts after an upgrade or failover.
// tags: server_facts, failure_recovery
func (s *Service) forgetFactsIfChanged(version string) {
	s.facts.mu.Lock()
	defer s.facts.mu.Unlock()
	if s.facts.value != nil && s.facts.value.version != version {
		s.databaseChanged(s.facts.value.version, version)
		s.facts.value = nil
		s.endReadingLocked()
	}
}

// databaseChanged forgets everything another version has said.
// tags: server_facts, failure_recovery
func (s *Service) databaseChanged(from, to string) {
	s.logger.Info("database version changed", "from", from, "to", to)
	s.telemetry.Event("info", "database_version", "The database version changed from "+from+" to "+to)
	s.settings.clear()
	s.prepared.forgetAll()
	s.variables.forgetAll()
}

// tags: server_facts
func readServerFacts(ctx context.Context, conn *wire.Conn) (*serverFacts, error) {
	rows, err := conn.QueryRows(ctx, "SELECT @@version_comment, @@GLOBAL.sql_mode, @@GLOBAL.autocommit, (SELECT MAX(ID) FROM information_schema.COLLATIONS WHERE COLLATION_NAME = @@collation_server)", 1)
	if err != nil {
		return nil, fmt.Errorf("read server defaults: %w", err)
	}
	if len(rows) != 1 || len(rows[0]) != 4 {
		return nil, errors.New("read server defaults: unexpected result")
	}
	row := rows[0]
	if text(row[2]) != "1" {
		return nil, errors.New("the database runs with global autocommit=0, which connection sharing does not support")
	}
	facts := &serverFacts{
		version:   conn.ServerVersion(),
		sqlMode:   text(row[1]),
		defaultID: protocol.DefaultCharsetID,
		firstRead: time.Now(),
		logins:    make(map[byte]collation),
	}
	if id, err := strconv.ParseUint(text(row[3]), 10, 8); err == nil && id > 0 {
		facts.defaultID = byte(id)
	}
	switch upstream.DetectVendor(facts.version, text(row[0])) {
	case "mariadb":
		facts.mariaDB = true
	case "mysql":
	default:
		return nil, fmt.Errorf("unsupported database server %q", facts.version)
	}
	return facts, nil
}

// loginCollation finds out what the database makes of the collation id in a
// client's login. The rules differ: MariaDB replaces some ids according to
// character_set_collations, and unknown ids become the server default. Asking
// with the same id gives the exact answer.
// tags: server_facts, session_settings
func (s *Service) loginCollation(ctx context.Context, facts *serverFacts, id byte) (collation, error) {
	facts.mu.Lock()
	defer facts.mu.Unlock()
	if known, ok := facts.logins[id]; ok {
		return known, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.dialConfig.DialTimeout+s.timeouts.control)
	defer cancel()
	config := s.dialConfig
	config.CollationID = id
	conn, err := wire.Dial(ctx, config)
	if err != nil {
		return collation{}, &unavailableError{cause: err}
	}
	defer conn.Quit()
	rows, err := conn.QueryRows(ctx, "SELECT @@collation_connection, @@character_set_client", 1)
	if err != nil || len(rows) != 1 || len(rows[0]) != 2 {
		return collation{}, &unavailableError{cause: fmt.Errorf("read login collation: %w", err)}
	}
	learned := collation{name: text(rows[0][0]), charset: text(rows[0][1])}
	facts.logins[id] = learned
	return learned, nil
}

// unsafeClientCharset reports charsets whose multi-byte characters can contain
// a backslash or quote byte. SQL in them cannot be read safely byte by byte.
// tags: server_facts, sql_scan
func unsafeClientCharset(charset string) bool {
	switch charset {
	case "gbk", "gb18030", "big5", "sjis", "cp932":
		return true
	}
	return false
}

// tags: server_facts, sql_scan
func scanOptions(mariaDB bool, sqlMode string) sqlscan.Options {
	options := sqlscan.Options{MariaDB: mariaDB}
	for _, mode := range strings.Split(strings.ToUpper(sqlMode), ",") {
		switch strings.TrimSpace(mode) {
		case "NO_BACKSLASH_ESCAPES":
			options.NoBackslashEscapes = true
		case "ANSI_QUOTES", "ANSI", "DB2", "MAXDB", "MSSQL", "ORACLE", "POSTGRESQL":
			options.ANSIQuotes = true
		}
	}
	return options
}

// tags: server_facts
func text(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// tags: gateway_service, failure_recovery
func (s *Service) markUpstreamReply() {
	s.lastUpstreamReply.Store(time.Now().UnixNano())
	if s.databaseDown.Load() && s.databaseDown.CompareAndSwap(true, false) {
		s.telemetry.Event("info", "database_recovered", "The database answers again")
	}
}

// tags: gateway_service, failure_recovery
func (s *Service) upstreamRecentlyAlive() bool {
	return time.Since(time.Unix(0, s.lastUpstreamReply.Load())) < pingTrustWindow
}
