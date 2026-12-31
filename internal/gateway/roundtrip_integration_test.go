package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"

	"github.com/podopodo/db_accelerator/internal/config"
	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// prepare returns the answer to a PREPARE with statement id 0.
// tags: testkit, prepared_statements
func (c *rawClient) prepare(query string) ([]byte, wire.Summary) {
	c.t.Helper()
	if err := c.conn.WriteCommand(append([]byte{protocol.CommandStmtPrepare}, query...), time.Second); err != nil {
		c.t.Fatal(err)
	}
	var frames bytes.Buffer
	none := uint32(0)
	summary, err := c.conn.Forward(&frames, wire.ShapePrepare, 1, 10*time.Second, &none)
	if err != nil {
		c.t.Fatalf("prepare %s: %v", query, err)
	}
	return frames.Bytes(), summary
}

// session opens one connection of the Go driver, which uses the binary protocol
// for statements with parameters.
// tags: testkit
func (l *lab) session(address, user, password string) *sql.Conn {
	l.t.Helper()
	settings := driver.NewConfig()
	settings.Net, settings.Addr, settings.User, settings.Passwd, settings.DBName = "tcp", address, user, password, l.schema
	database, err := sql.Open("mysql", settings.FormatDSN())
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = database.Close() })
	conn, err := database.Conn(context.Background())
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// A PREPARE answered from memory must look exactly like one the database has
// answered, including the status of the client that asks.
// tags: prepared_statements, differential_test
func TestIntegrationPreparedAnswersMatchTheDatabase(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY AUTO_INCREMENT, v VARCHAR(50), n BIGINT NULL, b LONGBLOB)")
	queries := []string{
		"SELECT * FROM t WHERE id = ? AND v = ?", "SELECT 1", "INSERT INTO t (v, n) VALUES (?, ?)", "DELETE FROM t",
		"SELECT v AS 'Ünï', COUNT(*) FROM t GROUP BY v HAVING COUNT(*) > ?",
	}
	remembered := func() int {
		l.service.prepared.mu.Lock()
		defer l.service.prepared.mu.Unlock()
		return len(l.service.prepared.byKey)
	}
	// BEGIN comes second and has the same settings, so its answers are known.
	for _, state := range []string{"DO 1", "BEGIN", "SET NAMES latin1", "SET SESSION sql_mode='ANSI_QUOTES'"} {
		first, second, direct := l.client(nil), l.client(nil), l.direct(nil)
		for _, client := range []*rawClient{first, second, direct} {
			client.exec(state)
			client.exec("DO 1")
		}
		for _, query := range queries {
			want, _ := direct.prepare(query)
			known := remembered()
			if got, _ := first.prepare(query); !bytes.Equal(got, want) {
				t.Fatalf("%s, %s from the database: %s", state, query, difference(want, got))
			}
			eventually(t, "the answer is remembered", func() bool { return remembered() > known || state == "BEGIN" })
			before := l.service.localAnswers.Load()
			got, _ := second.prepare(query)
			if !bytes.Equal(got, want) {
				t.Fatalf("%s, %s from memory: %s", state, query, difference(want, got))
			}
			if l.service.localAnswers.Load() != before+1 {
				t.Fatalf("%s, %s: the second PREPARE went to the database", state, query)
			}
		}
		for _, client := range []*rawClient{first, second, direct} {
			client.conn.Quit()
		}
	}
	// Errors are not remembered.
	client := l.client(nil)
	for range 2 {
		if _, summary := client.prepare("SELECT * FROM missing"); summary.Err == nil || summary.Err.Code != 1146 {
			t.Fatalf("missing table: %+v", summary)
		}
	}
	l.must("CREATE TABLE " + l.schema + ".missing (id INT)")
	if _, summary := client.prepare("SELECT * FROM missing"); summary.Err != nil || summary.Columns != 1 {
		t.Fatalf("after the table was created: %+v", summary)
	}
}

// tags: prepared_statements, failure_recovery
func TestIntegrationPreparedAnswersFollowTableChanges(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 3 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY, v INT)")
	l.must("INSERT INTO " + l.schema + ".t VALUES (1, 10)")
	const query = "SELECT * FROM t WHERE id = ?"
	client := l.client(nil)
	columns := func(want uint16) {
		t.Helper()
		if _, summary := client.prepare(query); summary.Err != nil || summary.Columns != want {
			t.Fatalf("PREPARE reports %+v, want %d columns", summary, want)
		}
	}
	columns(2)
	columns(2)
	client.exec("ALTER TABLE t ADD c INT DEFAULT 7")
	columns(3)

	// Another program changes the table. The rows are right at once, and the
	// first EXECUTE makes the gateway ask again.
	conn := l.session(l.service.Address(), l.cfg.Server.MySQLClientUser, l.secrets.ClientPassword.Reveal())
	read := func() (names []string, values []any, err error) {
		statement, err := conn.PrepareContext(context.Background(), query)
		if err != nil {
			return nil, nil, err
		}
		defer statement.Close()
		rows, err := statement.Query(1)
		if err != nil {
			return nil, nil, err
		}
		defer rows.Close()
		names, _ = rows.Columns()
		targets := make([]any, len(names))
		values = make([]any, len(names))
		for index := range values {
			targets[index] = &values[index]
		}
		if !rows.Next() {
			return names, nil, rows.Err()
		}
		return names, values, rows.Scan(targets...)
	}
	l.must("ALTER TABLE " + l.schema + ".t ADD d VARCHAR(10) DEFAULT 'new' FIRST")
	columns(3) // still the earlier answer
	names, values, err := read()
	if err != nil || fmt.Sprint(names) != "[d id v c]" || fmt.Sprintf("%s %v %v %v", values...) != "new 1 10 7" {
		t.Fatalf("after a change by another program: %v %v %v", names, values, err)
	}
	columns(4)
	l.must("DROP TABLE " + l.schema + ".t")
	var missing *driver.MySQLError
	if _, _, err := read(); !errors.As(err, &missing) || missing.Number != 1146 {
		t.Fatalf("dropped table: %v", err)
	}
	if _, summary := client.prepare(query); summary.Err == nil || summary.Err.Code != 1146 {
		t.Fatalf("PREPARE after the error was seen: %+v", summary)
	}

	// A temporary table hides the real one from everybody else's answer.
	l.must("CREATE TABLE " + l.schema + ".t (id INT)")
	columns(1)
	owner := l.client(nil)
	owner.exec("CREATE TEMPORARY TABLE t (id INT, x INT, y INT)")
	if _, summary := owner.prepare(query); summary.Columns != 3 {
		t.Fatalf("the owner of the temporary table sees %+v", summary)
	}
	columns(1)
}

// tags: gateway_query, transactions, differential_test
func TestIntegrationBeginAnswersAsTheDatabaseDoes(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY) ENGINE=InnoDB")
	client, direct := l.client(nil), l.direct(nil)
	for _, begin := range []string{"BEGIN", "begin work;", " START TRANSACTION ", "START TRANSACTION READ ONLY", "START TRANSACTION WITH CONSISTENT SNAPSHOT"} {
		for _, query := range []string{begin, "SHOW WARNINGS", "SELECT 1", "SET TRANSACTION READ ONLY", begin, "ROLLBACK"} {
			if want, got := direct.frames(query), client.frames(query); !bytes.Equal(want, got) {
				t.Fatalf("%s in %s: %s", query, begin, difference(want, got))
			}
		}
	}
	// The transaction is real: its work can be undone and nobody else sees it.
	client.exec("BEGIN")
	client.exec("INSERT INTO t VALUES (1)")
	direct.expect("SELECT COUNT(*) FROM t", "0")
	client.exec("ROLLBACK")
	client.expect("SELECT COUNT(*) FROM t", "0")

	// Clients that leave right after BEGIN leave nothing behind.
	for range 5 {
		leaver := l.client(nil)
		leaver.exec("BEGIN")
		leaver.conn.Quit()
	}
	eventually(t, "connections are free", func() bool { return l.service.database.Stats().InUse == 0 })
	client.exec("INSERT INTO t VALUES (3)")
	direct.expect("SELECT COUNT(*) FROM t", "1")
}

// A connection that breaks before its transaction has done anything can be
// replaced. One that breaks later cannot.
// tags: transactions, failure_recovery
func TestIntegrationBeginSurvivesALostConnection(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY) ENGINE=InnoDB")
	client := l.client(nil)
	client.exec("DO 1")
	links := func() int {
		l.proxy.mu.Lock()
		defer l.proxy.mu.Unlock()
		return len(l.proxy.links)
	}
	before := links()
	l.proxy.cutBefore("START TRANSACTION")
	client.exec("BEGIN")
	eventually(t, "the connection is cut", func() bool { return links() < before })
	l.proxy.cutBefore("")
	client.exec("INSERT INTO t VALUES (1)")
	client.exec("ROLLBACK")
	client.expect("SELECT COUNT(*) FROM t", "0")

	client.exec("BEGIN")
	client.exec("INSERT INTO t VALUES (2)")
	l.proxy.cutBefore("VALUES (3)")
	if _, err := client.try("INSERT INTO t VALUES (3)"); err == nil {
		t.Fatal("a statement on a cut connection succeeded")
	}
	l.proxy.cutBefore("")
	if _, err := client.try("INSERT INTO t VALUES (4)"); err == nil {
		t.Fatal("the session went on outside its transaction")
	}

	// When the database does not come back in time, the statement fails and the
	// client is told that its connection is gone.
	stuck := l.client(nil)
	stuck.exec("DO 1")
	l.proxy.cutBefore("START TRANSACTION")
	stuck.exec("BEGIN")
	var refused *wire.ServerError
	if _, err := stuck.try("INSERT INTO t VALUES (5)"); !errors.As(err, &refused) || refused.State != "08S01" {
		t.Fatalf("statement without a transaction: %v", err)
	}
	if _, err := stuck.try("INSERT INTO t VALUES (6)"); err == nil {
		t.Fatal("the session went on outside its transaction")
	}
	l.proxy.cutBefore("")
	eventually(t, "connections are free", func() bool { return l.service.database.Stats().InUse == 0 })
	l.client(nil).expect("SELECT COUNT(*) FROM t", "0")
}

// The id is read after the client has its answer. With a single connection and
// no queue, the next statement must still find that connection.
// tags: insert_id, admission
func TestIntegrationInsertIDIsReadWithoutRefusingTheClient(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxQueuedRequests = 1 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY AUTO_INCREMENT, v INT)")
	client, other := l.client(nil), l.client(nil)
	for index := 1; index <= 100; index++ {
		if summary := client.exec("INSERT INTO t (v) VALUES (1)"); summary.LastInsertID != uint64(2*index-1) {
			t.Fatalf("insert %d got id %d", index, summary.LastInsertID)
		}
		if index%3 == 0 {
			client.exec("INSERT INTO t (id, v) VALUES (" + fmt.Sprint(100000+index) + ", 1) ON DUPLICATE KEY UPDATE v = 2")
			client.exec("DELETE FROM t WHERE id >= 100000")
			client.exec("ALTER TABLE t AUTO_INCREMENT = 1")
		}
		if index%2 == 0 {
			client.expect("SELECT LAST_INSERT_ID()", fmt.Sprint(2*index-1))
		}
		other.exec("INSERT INTO t (v) VALUES (2)")
	}
	client.expect("SELECT LAST_INSERT_ID()", "199")
	other.expect("SELECT LAST_INSERT_ID()", "200")
	l.client(nil).expect("SELECT LAST_INSERT_ID()", "0")
}

// A client that goes on at once keeps its connection after an insert, so nothing
// has to be read or cleared between its statements. When it pauses, the
// connection becomes free for others.
// tags: insert_id, performance
func TestIntegrationInsertsNeedNoExtraStatements(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY AUTO_INCREMENT, v INT) ENGINE=InnoDB")
	client := l.client(nil)
	questions := func() (value int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rows, err := client.conn.QueryRows(ctx, "SHOW SESSION STATUS LIKE 'Questions'", 2)
		if err != nil || len(rows) != 1 {
			t.Fatalf("read counter: %v", err)
		}
		_, _ = fmt.Sscan(*rows[0][1], &value)
		return value
	}
	client.exec("DO 1")
	before := questions()
	const rounds = 100
	for range rounds {
		client.exec("INSERT INTO t (v) VALUES (1)")
		client.exec("BEGIN")
		client.exec("INSERT INTO t (v) VALUES (1)")
		client.exec("COMMIT")
	}
	// The test itself may be held up for longer than the grace now and then.
	if extra := questions() - before - 1 - 4*rounds; extra < 0 || extra > rounds {
		t.Fatalf("%d statements more than the client sent in %d rounds", extra, rounds)
	}
	eventually(t, "the connection is free", func() bool { return l.service.database.Stats().InUse == 0 })
	client.expect("SELECT LAST_INSERT_ID()", fmt.Sprint(2*rounds))

	// What the client says next is answered as if the connection were free.
	client.exec("INSERT INTO t (v) VALUES (1)")
	client.exec("SET NAMES latin1")
	client.expect("SELECT @@character_set_client", "latin1")
	client.expect("SELECT LAST_INSERT_ID()", fmt.Sprint(2*rounds+1))
	client.exec("INSERT INTO t (v) VALUES (1)")
	if _, err := client.try("SELECT ROW_COUNT()"); !isServerError(err) {
		t.Fatalf("ROW_COUNT() depends on how fast the client is: %v", err)
	}

	// Without a free connection for others, it is not kept back.
	first, second := l.client(nil), l.client(nil)
	first.exec("BEGIN")
	first.exec("DO 1")
	client.exec("INSERT INTO t (v) VALUES (1)")
	second.expect("SELECT LAST_INSERT_ID()", "0")
	client.expect("SELECT LAST_INSERT_ID()", fmt.Sprint(2*rounds+3))
}

// PHP asks for FOUND_ROWS() with a prepared statement.
// tags: prepared_statements, session_diagnostics, differential_test
func TestIntegrationFoundRowsSurvivePrepare(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY)")
	l.must("INSERT INTO " + l.schema + ".t VALUES (1), (2), (3), (4)")
	run := func(conn *sql.Conn) (found int) {
		t.Helper()
		var id int
		for _, step := range []struct {
			query  string
			target *int
			values []any
		}{{"SELECT SQL_CALC_FOUND_ROWS id FROM t WHERE id > ? LIMIT 1", &id, []any{1}}, {"SELECT FOUND_ROWS()", &found, nil}} {
			statement, err := conn.PrepareContext(context.Background(), step.query)
			if err != nil {
				t.Fatal(err)
			}
			if err := statement.QueryRow(step.values...).Scan(step.target); err != nil {
				t.Fatalf("%s: %v", step.query, err)
			}
			_ = statement.Close()
		}
		return found
	}
	want := run(l.session(l.proxy.target, l.cfg.Upstream.User, l.secrets.UpstreamPassword.Reveal()))
	for range 3 {
		if got := run(l.session(l.service.Address(), l.cfg.Server.MySQLClientUser, l.secrets.ClientPassword.Reveal())); got != want {
			t.Fatalf("FOUND_ROWS() = %d, directly %d", got, want)
		}
	}
}

// Applications set up their session each time they connect. This is what
// WordPress sends. Most values of sql_mode give a warning in MySQL 8.
var connectStatements = []string{
	"SET NAMES utf8mb4", "SET NAMES 'utf8mb4' COLLATE 'utf8mb4_unicode_520_ci'", "SELECT @@SESSION.sql_mode",
	"SET SESSION sql_mode='NO_ZERO_IN_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION'",
}

// The first statement of a page must be the first one the database sees of it,
// once another page has set up its session in the same way.
// tags: session_settings, performance
func TestIntegrationRepeatedSetupNeedsNoStatements(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 1 })
	page := func() (questions int) {
		client := l.client(nil)
		defer client.conn.Quit()
		for _, statement := range connectStatements {
			client.frames(statement)
		}
		client.exec("USE " + l.schema)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		rows, err := client.conn.QueryRows(ctx, "SHOW SESSION STATUS LIKE 'Questions'", 2)
		if err != nil || len(rows) != 1 {
			t.Fatalf("read counter: %v", err)
		}
		_, _ = fmt.Sscan(*rows[0][1], &questions)
		return questions
	}
	page()
	last, resets, changes := page(), l.service.sessionResets.Load(), l.service.settingChanges.Load()
	for range 5 {
		now := page()
		if now != last+1 {
			t.Fatalf("a page with one query sent %d statements", now-last)
		}
		last = now
	}
	if l.service.sessionResets.Load() != resets || l.service.settingChanges.Load() != changes {
		t.Fatalf("%d resets and %d changes of settings for pages with the same settings", l.service.sessionResets.Load()-resets, l.service.settingChanges.Load()-changes)
	}
}

// Whatever comes from memory must look exactly like the database's answer.
// tags: session_settings, session_diagnostics, differential_test
func TestIntegrationSetupAnswersMatchTheDatabase(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT)")
	const state = "SELECT @@sql_mode, DATABASE(), @@collation_connection, @@character_set_results, @@autocommit, 'a\\\\b'"
	reads := []string{"SELECT @@sql_mode", "SELECT @@session.autocommit, @@time_zone", "select @@version_comment limit 1", "SELECT @@max_allowed_packet", "SELECT @@character_set_client, @@collation_connection;"}
	diagnostic := []string{"SHOW WARNINGS", "SHOW COUNT(*) WARNINGS", "SHOW WARNINGS"}
	var script []string
	add := func(statements ...string) { script = append(script, statements...) }
	add(connectStatements...)
	add(diagnostic...)
	add(state)
	for _, setup := range []string{
		"SET SESSION sql_mode='ANSI_QUOTES,NO_BACKSLASH_ESCAPES,NO_ZERO_DATE'", "SET NAMES latin1", "SET SESSION sql_mode='NO_ZERO_DATE'",
		"SET SESSION sql_mode='NO_ZERO_DATE', time_zone='+05:00'", "SET autocommit=0", "SET SESSION sql_mode='STRICT_TRANS_TABLES,NO_ZERO_DATE'",
		"SET SESSION sql_mode='NO_SUCH_MODE'", "SET autocommit=1",
		"SET SESSION sql_mode='PAD_CHAR_TO_FULL_LENGTH'",                                                        // MySQL warns only when this mode is new
		"SET SESSION sql_mode='STRICT_ALL_TABLES'", "SET SESSION sql_mode=''", "SET SESSION sort_buffer_size=1", // too small, which is an error in strict mode
	} {
		add(setup)
		add(diagnostic...)
		add(reads...)
		// MariaDB keeps a warning list until a statement uses a table. The gateway
		// does not imitate that.
		add(setup, setup, "SHOW WARNINGS", "SELECT @@sql_mode", state, "SELECT COUNT(*) FROM t")
	}
	add("SET SESSION sql_mode=''", "SET SESSION sort_buffer_size=1", "SELECT 1", state)
	// Inside a transaction the answers carry another status.
	add("BEGIN")
	add(reads...)
	add("SET SESSION sql_mode='NO_ZERO_DATE'", "SHOW WARNINGS", "SELECT @@sql_mode", "ROLLBACK", "SELECT @@sql_mode", state)
	// USE changes this variable too, so the client keeps its connection from here.
	add("SET SESSION character_set_database=latin1", "USE "+l.schema, "SELECT @@character_set_database", state)

	record := func(client *rawClient) [][]byte {
		defer client.conn.Quit()
		answers := make([][]byte, len(script))
		for index, query := range script {
			answers[index] = client.frames(query)
		}
		return answers
	}
	want := record(l.direct(nil))
	for round := range 3 {
		before := l.service.localAnswers.Load()
		for index, got := range record(l.client(nil)) {
			if !bytes.Equal(got, want[index]) {
				t.Fatalf("round %d, statement %d, %s\n%s", round, index, script[index], difference(want[index], got))
			}
		}
		t.Logf("round %d: %d of %d answers came from memory", round, l.service.localAnswers.Load()-before, len(script))
	}
}

// tags: session_settings, failure_recovery
func TestIntegrationVariablesAreAskedAgainWhenInDoubt(t *testing.T) {
	l := newLab(t, nil)
	const query = "SELECT @@SESSION.sql_mode"
	client := l.client(nil)
	fromMemory := func(what string, want bool) {
		t.Helper()
		before := l.service.localAnswers.Load()
		client.exec(query)
		if got := l.service.localAnswers.Load() != before; got != want {
			t.Errorf("%s: answered from memory = %t", what, got)
		}
	}
	fromMemory("first", false)
	fromMemory("second", true)
	l.service.queueRefusedAt.Store(time.Now().UnixNano())
	fromMemory("while the database has trouble", false)
	l.service.queueRefusedAt.Store(0)
	fromMemory("afterwards", true)
	l.service.variables.forgetAll()
	fromMemory("after the answers were dropped", false)
	fromMemory("once more", true)
	l.service.databaseChanged("old", "new")
	fromMemory("after an upgrade of the database", false)
	waiting := l.client(nil)
	waiting.exec(query)
	client.exec("SET @x = 1")
	fromMemory("with a connection of its own", false)

	l.proxy.set(true)
	l.service.databaseFailed(errors.New("the test took the database away"))
	if _, err := waiting.try(query); err == nil {
		t.Error("a client was told about variables while the database is down")
	}
}
