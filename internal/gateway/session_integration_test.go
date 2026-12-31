package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"

	"github.com/podopodo/db_accelerator/internal/config"
	"github.com/podopodo/db_accelerator/internal/telemetry"
	"github.com/podopodo/db_accelerator/internal/upstream"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// lab is one gateway in front of a real server, with a schema of its own.
type lab struct {
	t       *testing.T
	cfg     config.Config
	secrets config.Secrets
	service *Service
	admin   *sql.DB
	schema  string
	proxy   *switchProxy
}

var labCounter atomic.Uint64

// tags: testkit
func newLab(t *testing.T, change func(*config.Config)) *lab {
	t.Helper()
	prefix := os.Getenv("DBA_TEST_SERVER_PREFIX")
	if prefix == "" {
		t.Skip("set DBA_TEST_SERVER_PREFIX to enable the pooled gateway integration lane")
	}
	t.Parallel()
	cfg, secrets := gatewayIntegrationConfiguration(t, prefix)
	connector, err := upstream.New(cfg, secrets)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := connector.OpenPool(4)
	if err != nil {
		t.Fatal(err)
	}
	created := &lab{t: t, secrets: secrets, admin: admin, schema: fmt.Sprintf("dba_test_%d_%d", os.Getpid(), labCounter.Add(1))}
	created.must("CREATE DATABASE " + created.schema)
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + created.schema)
		_ = admin.Close()
	})
	created.proxy = newSwitchProxy(t, connector.WireConfig().Address)
	cfg.Upstream.Host, cfg.Upstream.Port = "127.0.0.1", created.proxy.port()
	cfg.Upstream.Database = created.schema
	cfg.Server.MySQLListen = "127.0.0.1:0"
	cfg.Limits.MaxUpstreamConnections = 1
	if change != nil {
		change(&cfg)
	}
	created.cfg = cfg
	created.service = created.start(cfg)
	return created
}

// start runs a gateway until the test ends.
// tags: testkit
func (l *lab) start(cfg config.Config) *Service {
	l.t.Helper()
	pooled, err := upstream.New(cfg, l.secrets)
	if err != nil {
		l.t.Fatal(err)
	}
	logs := io.Discard
	if testing.Verbose() {
		logs = os.Stderr
	}
	service, err := New(cfg, l.secrets, pooled, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		l.t.Fatal(err)
	}
	if err := service.Start(context.Background()); err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if err := service.Shutdown(ctx); err != nil {
			l.t.Errorf("shutdown: %v", err)
		}
	})
	return service
}

// tags: testkit
func (l *lab) must(query string) {
	l.t.Helper()
	if _, err := l.admin.Exec(query); err != nil {
		l.t.Fatalf("%s: %v", query, err)
	}
}

// tags: testkit
func (l *lab) dial(change func(*wire.Config)) (*wire.Conn, error) {
	config := wire.Config{
		Address:     l.service.Address(),
		User:        l.cfg.Server.MySQLClientUser,
		Password:    l.secrets.ClientPassword.Reveal(),
		Database:    l.schema,
		DialTimeout: 5 * time.Second,
	}
	if change != nil {
		change(&config)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return wire.Dial(ctx, config)
}

// client opens a raw protocol client through the gateway.
// tags: testkit
func (l *lab) client(change func(*wire.Config)) *rawClient {
	l.t.Helper()
	conn, err := l.dial(change)
	if err != nil {
		l.t.Fatalf("connect through the gateway: %v", err)
	}
	l.t.Cleanup(func() { _ = conn.Close() })
	return &rawClient{t: l.t, conn: conn}
}

// direct opens the same client straight to the database.
// tags: testkit
func (l *lab) direct(change func(*wire.Config)) *rawClient {
	l.t.Helper()
	return l.client(func(config *wire.Config) {
		config.Address = l.proxy.target
		config.User = l.cfg.Upstream.User
		config.Password = l.secrets.UpstreamPassword.Reveal()
		if change != nil {
			change(config)
		}
	})
}

type rawClient struct {
	t    *testing.T
	conn *wire.Conn
}

// tags: testkit
func (c *rawClient) exec(query string) wire.Summary {
	c.t.Helper()
	summary, err := c.try(query)
	if err != nil {
		c.t.Fatalf("%s: %v", query, err)
	}
	return summary
}

// tags: testkit
func (c *rawClient) try(query string) (wire.Summary, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.conn.Exec(ctx, query)
}

// value returns the first column of the first row.
// tags: testkit
func (c *rawClient) value(query string) string {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := c.conn.QueryRows(ctx, query, 1000)
	if err != nil {
		c.t.Fatalf("%s: %v", query, err)
	}
	if len(rows) == 0 {
		return "<no rows>"
	}
	if rows[0][0] == nil {
		return "<null>"
	}
	return *rows[0][0]
}

// tags: testkit
func (c *rawClient) expect(query, want string) {
	c.t.Helper()
	if got := c.value(query); got != want {
		c.t.Fatalf("%s = %q, want %q", query, got, want)
	}
}

// frames returns the response exactly as it came over the network.
// tags: testkit
func (c *rawClient) frames(query string) []byte {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	frames, _, err := c.conn.Capture(ctx, query, 32<<20)
	if err != nil && !isServerError(err) {
		c.t.Fatalf("%s: %v", query, err)
	}
	return frames
}

// switchProxy is a network path to the database that tests can cut.
type switchProxy struct {
	target   string
	listener net.Listener
	mu       sync.Mutex
	down     bool
	silent   bool
	links    map[net.Conn]struct{}
	cutAt    []byte // cut a connection when it is about to carry this
}

// tags: testkit
func newSwitchProxy(t *testing.T, target string) *switchProxy {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &switchProxy{target: target, listener: listener, links: make(map[net.Conn]struct{})}
	t.Cleanup(func() {
		_ = listener.Close()
		proxy.set(true)
	})
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go proxy.serve(client)
		}
	}()
	return proxy
}

// tags: testkit
func (p *switchProxy) port() int { return p.listener.Addr().(*net.TCPAddr).Port }

// tags: testkit
func (p *switchProxy) serve(client net.Conn) {
	defer client.Close()
	p.mu.Lock()
	down, silent := p.down, p.silent
	p.links[client] = struct{}{}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.links, client)
		p.mu.Unlock()
	}()
	if down {
		return
	}
	if silent {
		_, _ = io.Copy(io.Discard, client)
		return
	}
	server, err := net.Dial("tcp", p.target)
	if err != nil {
		return
	}
	defer server.Close()
	go func() {
		_, _ = io.Copy(cutter{server, p}, client)
		_ = server.Close()
	}()
	_, _ = io.Copy(client, server)
}

// cutter forwards a request unless the proxy must cut the connection there.
type cutter struct {
	net.Conn
	proxy *switchProxy
}

// tags: testkit
func (c cutter) Write(request []byte) (int, error) {
	c.proxy.mu.Lock()
	cut := len(c.proxy.cutAt) > 0 && bytes.Contains(request, c.proxy.cutAt)
	c.proxy.mu.Unlock()
	if cut {
		return 0, net.ErrClosed
	}
	return c.Conn.Write(request)
}

// tags: testkit
func (p *switchProxy) cutBefore(request string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cutAt = []byte(request)
}

// silence makes new connections wait for an answer that never comes.
// tags: testkit
func (p *switchProxy) silence(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.silent = on
}

// set cuts every open connection and refuses new ones while down is true.
// tags: testkit
func (p *switchProxy) set(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	if down {
		for link := range p.links {
			_ = link.Close()
		}
	}
}

// Responses must reach the client exactly as the database sent them.
// tags: gateway_query, differential_test
func TestIntegrationResponsesMatchDirectByteForByte(t *testing.T) {
	l := newLab(t, nil)
	setup := []string{
		"DROP TABLE IF EXISTS things",
		`CREATE TABLE things (id BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY, email VARCHAR(80), at DATETIME NULL, precise DATETIME(3) NULL, day DATE NULL,
			amount DECIMAL(12,4), ratio DOUBLE, small FLOAT, flags BIT(5), kind ENUM('a','b'), tags SET('x','y'), body BLOB, doc JSON, yr YEAR, tiny TINYINT(1), UNIQUE KEY (email))`,
		"SET SESSION sql_mode=''",
		`INSERT INTO things VALUES (1,'a@b.com','2024-01-02 03:04:05','2024-01-02 03:04:05.120','2024-01-02',12.5,0.1,1e10,b'10101','b','x,y',X'00FF27',JSON_ARRAY(1, 2),2024,1),
			(2,NULL,'0000-00-00 00:00:00',NULL,'0000-00-00',-0.0001,-1e300,NULL,NULL,NULL,'',NULL,NULL,NULL,0)`,
	}
	corpus := []string{
		"SELECT * FROM things ORDER BY id",
		"SELECT * FROM things WHERE email = 'a@b.com'",
		"SELECT 'it''s @x and @@y' AS s, \"@z\" AS d, 1 /* @c */, 2 -- @d",
		"SELECT at, day FROM things WHERE id = 2",
		"WITH recent AS (SELECT id FROM things) SELECT COUNT(*) FROM recent",
		"WITH RECURSIVE n AS (SELECT 1 AS i UNION ALL SELECT i+1 FROM n WHERE i < 300) SELECT i, REPEAT('x', i) FROM n",
		"SELECT id FROM things WHERE 1 = 0",
		"SELECT NULL, '', 0.10, CAST(1 AS UNSIGNED), TIME '10:11:12.5', X'41'",
		"(SELECT 1) UNION ALL (SELECT 2)",
		"SHOW COLUMNS FROM things", "DESCRIBE things", "EXPLAIN SELECT * FROM things WHERE id = 1", "SHOW TABLES", "SHOW CREATE TABLE things",
		"SELECT DATABASE(), @@character_set_client, @@character_set_results, @@collation_connection, @@sql_mode, @@autocommit",
		"UPDATE things SET amount = 1 WHERE id = 1", "UPDATE things SET amount = 1 WHERE id = 1",
		"INSERT INTO things (email) VALUES ('a@b.com')", "SHOW WARNINGS", "SHOW COUNT(*) WARNINGS",
		"INSERT IGNORE INTO things (email) VALUES ('a@b.com')", "SHOW WARNINGS",
		"SELECT CAST('12abc' AS UNSIGNED)", "SHOW WARNINGS", "SHOW WARNINGS", "SELECT id FROM things WHERE id = 1", "SHOW WARNINGS",
		"SELECT nope FROM things", "SELECT 1 FRM things", "SELECT * FROM missing_table",
		"START TRANSACTION", "UPDATE things SET ratio = 2 WHERE id = 1", "SAVEPOINT s", "SELECT ratio FROM things WHERE id = 1", "ROLLBACK TO s", "ROLLBACK", "COMMIT",
		"SET autocommit=0", "SELECT 1", "SELECT id FROM things WHERE id = 1", "COMMIT", "SET autocommit=1",
		"REPLACE INTO things (id, email) VALUES (1, 'a@b.com')", "DELETE FROM things WHERE id = 99", "DO 1", "SELECT 1;", "  /* lead */ SELECT 1",
		"SELECT /*+ MAX_EXECUTION_TIME(1000) */ 1", "SELECT REPEAT('y', 70000)", "",
	}
	for _, collationID := range []byte{0, 8, 33, 45, 63, 224, 255} {
		login := func(config *wire.Config) { config.CollationID = collationID }
		record := func(client *rawClient) [][]byte {
			for _, query := range setup {
				client.exec(query)
			}
			responses := make([][]byte, len(corpus))
			for index, query := range corpus {
				responses[index] = client.frames(query)
			}
			_ = client.conn.Close()
			return responses
		}
		want, got := record(l.direct(login)), record(l.client(login))
		for index, query := range corpus {
			if !bytes.Equal(want[index], got[index]) {
				t.Errorf("collation %d, %s\n%s", collationID, query, difference(want[index], got[index]))
			}
		}
	}
}

// difference shows both responses around the first byte that differs.
// tags: testkit
func difference(want, got []byte) string {
	at := 0
	for at < min(len(want), len(got)) && want[at] == got[at] {
		at++
	}
	around := func(data []byte) []byte { return data[min(len(data), max(0, at-24)):min(len(data), at+60)] }
	return fmt.Sprintf(" at byte %d\n direct  (%d) %q\n gateway (%d) %q", at, len(want), around(want), len(got), around(got))
}

// Each client must see its own LAST_INSERT_ID() although all share one
// connection. The old gateway returned a wrong parent for every child row.
// tags: insert_id, differential_test
func TestIntegrationLastInsertIDBelongsToTheClient(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".parent (id INT AUTO_INCREMENT PRIMARY KEY, tag VARCHAR(20))")
	l.must("CREATE TABLE " + l.schema + ".child (id INT AUTO_INCREMENT PRIMARY KEY, parent_id INT, tag VARCHAR(20))")
	l.must("CREATE TABLE " + l.schema + ".fixed (id INT AUTO_INCREMENT PRIMARY KEY, tag VARCHAR(20))")
	var wait sync.WaitGroup
	for worker := range 8 {
		client := l.client(nil)
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range 25 {
				tag := fmt.Sprintf("%d-%d", worker, index)
				if _, err := client.try("INSERT INTO parent (tag) VALUES ('" + tag + "')"); err != nil {
					t.Error(err)
					return
				}
				// An explicit id leaves LAST_INSERT_ID() alone.
				if _, err := client.try(fmt.Sprintf("INSERT INTO fixed (id, tag) VALUES (%d, 'x')", 1+worker*1000+index)); err != nil {
					t.Error(err)
					return
				}
				if _, err := client.try("INSERT INTO child (parent_id, tag) VALUES (LAST_INSERT_ID(), '" + tag + "')"); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wait.Wait()
	var wrong, total int
	if err := l.admin.QueryRow("SELECT COUNT(*), COUNT(*) - COALESCE(SUM(p.tag <=> c.tag), 0) FROM "+l.schema+".child c LEFT JOIN "+l.schema+".parent p ON p.id = c.parent_id").Scan(&total, &wrong); err != nil {
		t.Fatal(err)
	}
	if total != 200 || wrong != 0 {
		t.Fatalf("%d of %d children have the wrong parent", wrong, total)
	}
	first, second := l.client(nil), l.client(nil)
	first.exec("INSERT INTO parent (tag) VALUES ('mine')")
	mine := first.value("SELECT LAST_INSERT_ID()")
	second.expect("SELECT LAST_INSERT_ID()", "0")
	second.exec("INSERT INTO parent (tag) VALUES ('other')")
	first.expect("SELECT LAST_INSERT_ID()", mine)
	first.exec("BEGIN")
	first.exec("INSERT INTO fixed (id, tag) VALUES (900000, 'x')")
	first.expect("SELECT LAST_INSERT_ID()", mine)
	first.exec("INSERT INTO parent (tag) VALUES ('in tx')")
	inside := first.value("SELECT LAST_INSERT_ID()")
	first.exec("COMMIT")
	first.expect("SELECT LAST_INSERT_ID()", inside)
	if first.exec("UPDATE fixed SET id = LAST_INSERT_ID(id + 1) WHERE id = 900000").LastInsertID != 900001 {
		t.Fatal("sequence idiom did not report its value")
	}
	first.expect("SELECT LAST_INSERT_ID()", "900001")
}

// tags: insert_id, failure_recovery
func TestIntegrationLostInsertIDEndsTheSession(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY AUTO_INCREMENT, v INT)")
	client := l.client(nil)
	client.exec("INSERT INTO t (v) VALUES (1)")
	client.expect("SELECT LAST_INSERT_ID()", "1")
	l.proxy.cutBefore("SELECT LAST_INSERT_ID(), LAST_INSERT_ID(0)")
	client.exec("INSERT INTO t (v) VALUES (2)") // the database confirmed it
	eventually(t, "the accelerator has tried to read the id", func() bool { return l.service.database.Stats().InUse == 0 })
	client.exec("BEGIN") // does not need it
	client.exec("UPDATE t SET v = 3 WHERE id = 1")
	var lost *wire.ServerError
	if _, err := client.try("SELECT LAST_INSERT_ID()"); !errors.As(err, &lost) || lost.State != "08S01" || !strings.Contains(lost.Message, "LAST_INSERT_ID()") {
		t.Fatalf("the client got the id of an earlier insert, or an unclear error: %v", err)
	}
	if _, err := client.try("SELECT 1"); err == nil {
		t.Fatal("the session went on outside its transaction")
	}
	l.client(nil).expect("SELECT v FROM t WHERE id = 1", "1")
	l.proxy.cutBefore("")
	l.client(nil).expect("SELECT COUNT(*) FROM t", "2")
}

// tags: session_settings, differential_test
func TestIntegrationSettingsFollowTheClient(t *testing.T) {
	l := newLab(t, nil)
	first := l.client(nil)
	second := l.client(func(config *wire.Config) { config.CollationID = 8 }) // latin1_swedish_ci
	first.exec("SET NAMES utf8mb4 COLLATE utf8mb4_unicode_ci")
	first.exec("SET SESSION sql_mode='ANSI_QUOTES,NO_BACKSLASH_ESCAPES'")
	first.exec("SET time_zone='+06:00'")
	first.exec("SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED")
	defaultMode := second.value("SELECT @@sql_mode")
	for range 3 {
		first.expect("SELECT CONCAT_WS('|', @@collation_connection, @@sql_mode, @@time_zone)", "utf8mb4_unicode_ci|ANSI_QUOTES,NO_BACKSLASH_ESCAPES|+06:00")
		first.expect(`SELECT "sql_mode" FROM (SELECT 'a\' AS "sql_mode") x -- '`, `a\`)
		second.expect("SELECT CONCAT_WS('|', @@collation_connection, @@time_zone)", "latin1_swedish_ci|SYSTEM")
		second.expect("SELECT @@sql_mode", defaultMode)
		second.expect(`SELECT "a\"b"`, `a"b`)
	}
	isolation := "SELECT VARIABLE_VALUE FROM information_schema.SESSION_VARIABLES WHERE VARIABLE_NAME = 'TX_ISOLATION'"
	if !l.service.facts.value.mariaDB {
		isolation = "SELECT @@transaction_isolation"
	}
	first.expect(isolation, "READ-COMMITTED")
	second.expect(isolation, "REPEATABLE-READ")
	if _, err := first.try("SET SESSION no_such_variable=1"); !isServerError(err) {
		t.Fatalf("unknown variable: %v", err)
	}
	if _, err := first.try("SET NAMES gbk"); !isServerError(err) {
		t.Fatalf("unsafe charset: %v", err)
	}
	// Repeated settings need no database statement.
	before := l.service.settingChanges.Load()
	fresh := l.client(nil)
	fresh.exec("SET time_zone='+06:00'")
	if l.service.settingChanges.Load() != before {
		t.Fatal("an already accepted setting went to the database")
	}
	fresh.expect("SELECT @@time_zone", "+06:00")
	reset, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := first.conn.ResetSession(reset); err != nil {
		t.Fatal(err)
	}
	first.expect("SELECT CONCAT_WS('|', @@time_zone, @@sql_mode, DATABASE())", "SYSTEM|"+defaultMode+"|"+l.schema)
}

// tags: session_settings, gateway_login
func TestIntegrationSchemaFollowsTheClient(t *testing.T) {
	// The client that drops its schema keeps one of the two connections.
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	other := l.schema + "_b"
	l.must("CREATE DATABASE " + other)
	t.Cleanup(func() { _, _ = l.admin.Exec("DROP DATABASE IF EXISTS " + other) })
	first := l.client(nil)
	second := l.client(func(config *wire.Config) { config.Database = other })
	first.expect("SELECT DATABASE()", l.schema)
	second.expect("SELECT DATABASE()", other)
	first.exec("USE " + other)
	first.expect("SELECT DATABASE()", other)
	first.exec("USE " + l.schema)
	first.expect("SELECT DATABASE()", l.schema)
	second.exec("DROP DATABASE " + other)
	first.expect("SELECT DATABASE()", l.schema)
	var server *wire.ServerError
	if _, err := l.dial(func(config *wire.Config) { config.Database = "no_such_schema" }); !errors.As(err, &server) || server.Code != 1049 {
		t.Fatalf("login with an unknown schema: %v", err)
	}
	first.expect("SELECT 1", "1")
}

// One login per minute reads the server facts again. While a database restarts
// it may get no answer for seconds, and nobody must wait for that.
// tags: gateway_login, server_facts, failure_recovery
func TestIntegrationLoginsDoNotWaitForASilentDatabase(t *testing.T) {
	l := newLab(t, nil)
	login := func(what string, limit time.Duration) {
		t.Helper()
		started := time.Now()
		conn, err := l.dial(nil)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		conn.Quit()
		if took := time.Since(started); took > limit {
			t.Fatalf("%s: the login took %s", what, took)
		}
	}
	age := func(by time.Duration) (read time.Time) {
		l.service.facts.mu.Lock()
		defer l.service.facts.mu.Unlock()
		l.service.facts.readAt = time.Now().Add(-by)
		return l.service.facts.readAt
	}
	facts := func() (*serverFacts, time.Time, bool) {
		l.service.facts.mu.Lock()
		defer l.service.facts.mu.Unlock()
		return l.service.facts.value, l.service.facts.readAt, l.service.facts.reading != nil
	}
	login("first", 5*time.Second)
	before, _, _ := facts()

	aged := age(factsLifetime * 3 / 2)
	login("old facts", 5*time.Second)
	eventually(t, "the facts are read again", func() bool { _, read, _ := facts(); return read.After(aged) })
	if now, _, _ := facts(); now != before {
		t.Fatal("the same facts were replaced, and with them the login collations")
	}

	l.proxy.silence(true)
	age(factsLifetime * 3 / 2)
	login("old facts, silent database", factsPatience)
	login("again", factsPatience)
	age(factsLifetime * 10)
	login("very old facts, silent database", 4*factsPatience)
	if _, _, reading := facts(); !reading {
		t.Fatal("nobody reads the facts")
	}
	l.proxy.silence(false)
	// Another connection finds a new version while that attempt still hangs.
	l.service.forgetFactsIfChanged("another version")
	login("after an upgrade", factsPatience)
	if now, _, reading := facts(); now == nil || now == before || reading {
		t.Fatal("the facts were not read again")
	}
	after, read, _ := facts()
	l.proxy.set(true) // ends the silent connection
	l.proxy.set(false)
	time.Sleep(100 * time.Millisecond)
	if now, at, _ := facts(); now != after || at != read {
		t.Fatal("the older attempt changed the facts")
	}
	eventually(t, "statements work", func() bool { _, err := l.client(nil).try("SELECT 1"); return err == nil })
}

// Scripts that restore a backup drop the schema they are in and create it again.
// tags: session_settings, differential_test
func TestIntegrationClientDropsItsSchema(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	schema := l.schema + "_own"
	t.Cleanup(func() { l.must("DROP DATABASE IF EXISTS " + schema) })
	script := []string{
		"CREATE DATABASE " + schema, "USE " + schema, "CREATE TABLE t (id INT)", "DROP TABLE t", "SELECT DATABASE()",
		"DROP DATABASE " + schema, "SELECT 1", "SELECT DATABASE()", "CREATE TABLE t (id INT)", "SET NAMES utf8mb4", "SELECT DATABASE()",
		"CREATE DATABASE " + schema, "USE " + schema, "CREATE TABLE t (id INT)", "INSERT INTO t VALUES (1)", "SELECT * FROM t", "SELECT DATABASE()",
		"DROP DATABASE IF EXISTS " + schema + "_missing", "SHOW WARNINGS", "SELECT DATABASE()", "DROP TABLE t",
		"BEGIN", "DROP SCHEMA IF EXISTS " + schema, "SELECT DATABASE()", "ROLLBACK", "SELECT DATABASE()",
		"DROP DATABASE IF EXISTS " + schema, "SHOW WARNINGS", "USE " + l.schema, "SELECT DATABASE()",
		"CREATE DATABASE " + schema, "USE " + schema, "SET @x = 1", "DROP DATABASE " + schema, "SET NAMES latin1", "RESET",
		"SELECT DATABASE(), @x, @@character_set_client", "CREATE TABLE t (id INT)", "CREATE DATABASE " + schema, "SELECT DATABASE()", "RESET", "SELECT DATABASE()",
		"USE " + schema, "CREATE TABLE t (id INT)", "RESET", "SELECT DATABASE()", "CREATE DATABASE " + l.schema + "_c", "SET @x = 1", "DROP DATABASE " + l.schema + "_c", "SELECT ROW_COUNT()",
		"DROP DATABASE " + schema, "USE " + l.schema, "RESET", "SELECT DATABASE()",
	}
	run := func(client *rawClient, query string) []byte {
		if query != "RESET" {
			return client.frames(query)
		}
		if err := client.conn.ResetSession(context.Background()); err != nil {
			t.Fatal(err)
		}
		return client.frames("SET NAMES utf8mb4") // MySQL goes back to its own default, the gateway to that of the login
	}
	var want [][]byte
	direct := l.direct(nil)
	for _, query := range script {
		want = append(want, run(direct, query))
	}
	client := l.client(nil)
	for index, query := range script {
		if got := run(client, query); !bytes.Equal(got, want[index]) {
			t.Fatalf("statement %d, %s\n%s", index, query, difference(want[index], got))
		}
	}
	eventually(t, "the connection is free again", func() bool { return l.service.pinned.Load() == 0 && l.service.database.Stats().InUse == 0 })

	// Whoever gets the connection afterwards has the right schema.
	leaver := l.client(nil)
	leaver.exec("CREATE DATABASE " + schema)
	leaver.exec("USE " + schema)
	leaver.exec("DROP DATABASE " + schema)
	eventually(t, "a client without a schema keeps its connection", func() bool { return l.service.pinned.Load() == 1 })
	leaver.conn.Quit()
	eventually(t, "the connection is free again", func() bool { return l.service.pinned.Load() == 0 })
	for range 4 {
		l.client(nil).expect("SELECT DATABASE()", l.schema)
	}
}

// State that lives in one connection must stay private and disappear with its
// client. The old gateway leaked locks and temporary tables to other clients.
// tags: gateway_session, connection_pool
func TestIntegrationConnectionStateIsPrivateAndCleaned(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY) ENGINE=InnoDB")
	lock := l.schema + "_job"
	owner, other := l.client(nil), l.client(nil)
	owner.exec("SET @secret = 'x'")
	owner.expect("SELECT GET_LOCK ('"+lock+"', 0)", "1")
	owner.exec("/*!50000 CREATE TEMPORARY TABLE scratch (id INT) */")
	owner.exec("INSERT INTO scratch VALUES (1)")
	owner.exec("BEGIN")
	owner.exec("INSERT INTO t VALUES (1)")
	for range 5 {
		other.expect("SELECT @secret", "<null>")
		if _, err := other.try("SELECT * FROM scratch"); !isServerError(err) {
			t.Fatalf("temporary table is visible to another client: %v", err)
		}
		_ = other.conn.Close()
		other = l.client(nil)
	}
	owner.expect("SELECT CONCAT(@secret, (SELECT COUNT(*) FROM scratch))", "x1")
	_ = owner.conn.Close()
	eventually(t, "the lock is free", func() bool {
		var free sql.NullInt64
		return l.admin.QueryRow("SELECT IS_FREE_LOCK('"+lock+"')").Scan(&free) == nil && free.Int64 == 1
	})
	eventually(t, "the transaction is rolled back", func() bool {
		var rows int
		return l.admin.QueryRow("SELECT COUNT(*) FROM "+l.schema+".t").Scan(&rows) == nil && rows == 0
	})
	eventually(t, "nothing stays pinned", func() bool { return l.service.pinned.Load() == 0 && l.service.database.Stats().InUse == 0 })
	for range 4 {
		next := l.client(nil)
		next.expect("SELECT @secret", "<null>")
		_ = next.conn.Close()
	}
}

// tags: testkit
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("timed out waiting until %s", what)
}

// tags: gateway_session, transactions
func TestIntegrationTransactionsAcrossClients(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) {
		cfg.Limits.MaxUpstreamConnections = 2
		cfg.Limits.QueueTimeout = "300ms"
	})
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY, v INT) ENGINE=InnoDB")
	first, second := l.client(nil), l.client(nil)
	first.exec("SET autocommit=0")
	first.exec("INSERT INTO t VALUES (1, 1)")
	second.expect("SELECT COUNT(*) FROM t", "0")
	first.exec("ROLLBACK")
	second.expect("SELECT COUNT(*) FROM t", "0")
	first.exec("INSERT INTO t VALUES (1, 1)")
	first.exec("SET autocommit=1") // commits
	second.expect("SELECT COUNT(*) FROM t", "1")
	second.exec("INSERT INTO t VALUES (2, 2)")
	first.expect("SELECT COUNT(*) FROM t", "2")

	// SET TRANSACTION is for one transaction of one client only.
	first.exec("SET TRANSACTION READ ONLY")
	first.exec("BEGIN")
	if _, err := first.try("INSERT INTO t VALUES (3, 3)"); !isServerError(err) {
		t.Fatalf("write in a read only transaction: %v", err)
	}
	first.exec("ROLLBACK")
	for id := 10; id < 14; id++ {
		first.exec(fmt.Sprintf("INSERT INTO t VALUES (%d, 1)", id))
		second.exec(fmt.Sprintf("INSERT INTO t VALUES (%d, 1)", id+10))
	}

	// SQL_CALC_FOUND_ROWS keeps its connection for the next statement.
	first.exec("SELECT SQL_CALC_FOUND_ROWS id FROM t LIMIT 1")
	second.expect("SELECT COUNT(*) FROM t WHERE id = 1", "1")
	first.expect("SELECT FOUND_ROWS()", "10")
	eventually(t, "connections are free", func() bool { return l.service.database.Stats().InUse == 0 })

	// With every connection in a transaction, others get a clear error in time.
	first.exec("BEGIN")
	first.exec("UPDATE t SET v = 5 WHERE id = 1")
	second.exec("BEGIN")
	second.exec("UPDATE t SET v = 5 WHERE id = 2")
	third := l.client(nil)
	started := time.Now()
	var refused *wire.ServerError
	if _, err := third.try("SELECT 1"); !errors.As(err, &refused) || refused.Code != 1040 || time.Since(started) > 2*time.Second {
		t.Fatalf("exhausted pool: %v after %s", err, time.Since(started))
	}
	first.exec("COMMIT")
	l.client(nil).expect("SELECT v FROM t WHERE id = 1", "5")
	second.exec("ROLLBACK")
}

// tags: gateway_query, stored_code
func TestIntegrationStoredProceduresReturnAllResults(t *testing.T) {
	l := newLab(t, nil)
	l.must("CREATE PROCEDURE " + l.schema + ".two_results(IN n INT) BEGIN SELECT n AS a; SELECT n + 1 AS b, 'x' AS c; END")
	accelerated, direct := l.client(nil), l.direct(nil)
	if want, got := direct.frames("CALL two_results(4)"), accelerated.frames("CALL two_results(4)"); !bytes.Equal(want, got) {
		t.Fatal(difference(want, got))
	}
	accelerated.expect("SELECT 5", "5")
}

// A statement keeps the schema, sql_mode and character set it was prepared with,
// whatever the client changes afterwards and on whatever connection it runs.
// tags: prepared_statements, session_settings, differential_test
func TestIntegrationPreparedStatementsKeepTheirSettings(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 3 })
	ctx := context.Background()
	other, gone := l.schema+"_b", l.schema+"_c"
	for _, schema := range []string{l.schema, other, gone} {
		if schema != l.schema {
			l.must("CREATE DATABASE " + schema)
			t.Cleanup(func() { l.must("DROP DATABASE IF EXISTS " + schema) })
		}
		l.must("CREATE TABLE " + schema + ".t (name VARCHAR(90), n INT DEFAULT 0)")
		l.must("INSERT INTO " + schema + ".t (name) VALUES ('" + schema + "')")
	}
	texts := []string{
		"SELECT name, n FROM t WHERE name <> ?", "SELECT DATABASE(), ?", `SELECT "name", ? FROM t`, "SELECT 'a' || 'b', ?",
		"SELECT CHARSET('x'), COLLATION('x'), ?", "UPDATE t SET n = n + 1 WHERE name <> ?",
	}
	changes := []string{
		"DO 1", "USE " + other, "SET SESSION sql_mode='ANSI_QUOTES,PIPES_AS_CONCAT'", "SET NAMES latin1", "SET time_zone='+01:00'", "BEGIN",
		"USE " + l.schema, "SET SESSION sql_mode=''", "COMMIT", "USE " + gone, "SET NAMES utf8mb4", "USE " + other, "DROP DATABASE " + gone,
		"SET @mode = 'ANSI_QUOTES'", "SET SESSION sql_mode=@mode", "USE " + l.schema, "SET character_set_results=NULL", "USE " + other,
	}
	const state = "SELECT DATABASE(), @@sql_mode, @@character_set_client, @@character_set_connection, @@collation_connection, @@character_set_results, @@time_zone"
	// play returns everything one client sees. between runs before each statement.
	play := func(conn *sql.Conn, between func()) []string {
		var seen []string
		type prepared struct {
			name, schema string
			usesTable    bool
			stmt         *sql.Stmt
		}
		schema := l.schema
		var statements []prepared
		read := func(rows *sql.Rows, err error) string {
			if err != nil {
				return err.Error()
			}
			defer rows.Close()
			var lines []string
			for rows.Next() {
				columns, _ := rows.Columns()
				values, targets := make([]sql.NullString, len(columns)), make([]any, len(columns))
				for index := range values {
					targets[index] = &values[index]
				}
				if err := rows.Scan(targets...); err != nil {
					return err.Error()
				}
				lines = append(lines, fmt.Sprint(values))
			}
			return fmt.Sprint(lines, rows.Err())
		}
		for step, change := range changes {
			_, err := conn.ExecContext(ctx, change)
			seen = append(seen, fmt.Sprintf("%d %s: %v", step, change, err))
			if name, uses := strings.CutPrefix(change, "USE "); uses {
				schema = name
			}
			for _, text := range texts {
				if step%3 != 0 && step != 14 {
					break // the others only see the statements of before
				}
				stmt, err := conn.PrepareContext(ctx, text)
				seen = append(seen, fmt.Sprintf("%d prepare %s: %v", step, text, err))
				if err == nil {
					defer stmt.Close()
					statements = append(statements, prepared{fmt.Sprintf("%s of step %d", text, step), schema, strings.Contains(text, " t"), stmt})
				}
			}
			for _, one := range statements {
				between()
				rows, err := one.stmt.QueryContext(ctx, "x")
				result := read(rows, err)
				if one.schema == gone && step >= slices.Index(changes, "DROP DATABASE "+gone) {
					if !one.usesTable {
						continue // the database still runs it, the gateway cannot prepare it
					}
					result = fmt.Sprint("fails: ", strings.HasPrefix(result, "Error 1")) // 1146, or 1049 from the gateway
				}
				seen = append(seen, fmt.Sprintf("%d %s: %s", step, one.name, result))
			}
			rows, err := conn.QueryContext(ctx, state)
			seen = append(seen, fmt.Sprintf("%d state: %s", step, read(rows, err)))
		}
		return seen
	}
	restore := func() {
		l.must("CREATE DATABASE IF NOT EXISTS " + gone)
		l.must("CREATE TABLE IF NOT EXISTS " + gone + ".t (name VARCHAR(90), n INT DEFAULT 0)")
		l.must("DELETE FROM " + gone + ".t")
		l.must("INSERT INTO " + gone + ".t (name) VALUES ('" + gone + "')")
		l.must("UPDATE " + l.schema + ".t SET n = 0")
		l.must("UPDATE " + other + ".t SET n = 0")
	}
	want := play(l.session(l.proxy.target, l.cfg.Upstream.User, l.secrets.UpstreamPassword.Reveal()), func() {})
	// Now and then a neighbour takes the connection the client used last.
	neighbour, turn := l.client(nil), 0
	for _, moving := range []bool{false, true} {
		restore()
		got := play(l.session(l.service.Address(), l.cfg.Server.MySQLClientUser, l.secrets.ClientPassword.Reveal()), func() {
			if turn++; moving && turn%2 == 0 {
				neighbour.exec("ROLLBACK")
				neighbour.exec("BEGIN")
				neighbour.exec("SELECT 1")
			}
		})
		for index := range want {
			if index >= len(got) || got[index] != want[index] {
				t.Fatalf("moving %v, result %d\ndatabase: %s\ngateway:  %s", moving, index, want[index], got[index])
			}
		}
		neighbour.exec("ROLLBACK")
	}
	t.Logf("%d results are the same", len(want))
}

// A client that keeps its connection can change sql_mode in ways the gateway does
// not follow. Statements of before still mean the same, and nothing is undone.
// tags: prepared_statements, session_settings
func TestIntegrationOlderStatementsIgnoreSettingsOfTheConnection(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	ctx := context.Background()
	conn := l.session(l.service.Address(), l.cfg.Server.MySQLClientUser, l.secrets.ClientPassword.Reveal())
	const quoted = `SELECT "x", ?`
	expect := func(stmt *sql.Stmt, want string) {
		t.Helper()
		var got, parameter string
		if err := stmt.QueryRowContext(ctx, "p").Scan(&got, &parameter); err != nil || got != want {
			t.Fatalf("got %q %v, want %q", got, err, want)
		}
	}
	before, err := conn.PrepareContext(ctx, quoted)
	if err != nil {
		t.Fatal(err)
	}
	neighbour := l.client(nil) // takes the connection that knows the statement
	neighbour.exec("BEGIN")
	neighbour.exec("SELECT 1")
	for _, query := range []string{"SET @mode = 'ANSI_QUOTES'", "SET SESSION sql_mode=@mode"} {
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	expect(before, "x")
	if _, err := conn.PrepareContext(ctx, quoted); err == nil {
		t.Fatal("sql_mode of the client was undone")
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode=''"); err != nil {
		t.Fatal(err)
	}
	after, err := conn.PrepareContext(ctx, quoted)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode=@mode"); err != nil {
		t.Fatal(err)
	}
	expect(before, "x")
	expect(after, "x")
	own, err := conn.PrepareContext(ctx, `SELECT 'y' AS "x", ?`)
	if err != nil {
		t.Fatal(err)
	}
	// Other statements never push it out: nobody could prepare it again.
	const rounds = 2 * maxConnectionStatements
	for index := range rounds {
		more, err := conn.PrepareContext(ctx, fmt.Sprintf(`SELECT 'z' AS "%d", ?`, index))
		if err != nil {
			t.Fatal(err)
		}
		_ = more.Close()
	}
	expect(own, "y")
	expect(after, "x")
	var name string
	var closed int
	if err := conn.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE 'Com_stmt_close'").Scan(&name, &closed); err != nil || closed < rounds {
		t.Fatalf("the database closed %d of %d statements, %v", closed, rounds, err)
	}
}

// Preparing a statement again must not lose what it asks for.
// tags: prepared_statements, session_diagnostics, differential_test
func TestIntegrationStatementsAboutThePreviousOneKeepTheirAnswer(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	ctx := context.Background()
	other := l.schema + "_b"
	l.must("CREATE DATABASE " + other)
	t.Cleanup(func() { l.must("DROP DATABASE " + other) })
	const audit = "INSERT INTO t SELECT ROW_COUNT()"
	run := func(conn *sql.Conn, move func()) (seen []string) {
		for _, schema := range []string{l.schema, other} {
			l.must("DROP TABLE IF EXISTS " + schema + ".t")
			l.must("CREATE TABLE " + schema + ".t (n INT)")
			l.must("INSERT INTO " + schema + ".t VALUES (1), (2), (3), (4)")
		}
		statements := make(map[string]*sql.Stmt)
		for _, query := range []string{"SELECT FOUND_ROWS()", "select row_count() as changed;", audit} {
			statement, err := conn.PrepareContext(ctx, query)
			if err != nil {
				t.Fatal(err)
			}
			statements[query] = statement
		}
		move()
		for _, query := range []string{
			"USE " + other, "SELECT SQL_CALC_FOUND_ROWS n FROM t LIMIT 1", "SELECT FOUND_ROWS()", "SET @x = 1",
			"UPDATE t SET n = n + 1 WHERE n < 4", "select row_count() as changed;",
			"SELECT SQL_CALC_FOUND_ROWS n FROM t LIMIT 2", "SELECT FOUND_ROWS()",
		} {
			var value sql.NullString
			var err error
			if statement := statements[query]; statement != nil {
				err = statement.QueryRowContext(ctx).Scan(&value)
			} else if strings.HasPrefix(query, "SELECT") {
				err = conn.QueryRowContext(ctx, query).Scan(&value)
			} else {
				_, err = conn.ExecContext(ctx, query)
			}
			seen = append(seen, fmt.Sprint(query, ": ", value.String, " ", err))
		}
		_, err := statements[audit].ExecContext(ctx)
		return append(seen, fmt.Sprint(err))
	}
	want := run(l.session(l.proxy.target, l.cfg.Upstream.User, l.secrets.UpstreamPassword.Reveal()), func() {})
	got := run(l.session(l.service.Address(), l.cfg.Server.MySQLClientUser, l.secrets.ClientPassword.Reveal()), func() {
		neighbour := l.client(nil) // takes the connection that knows the statements
		neighbour.exec("BEGIN")
		neighbour.exec("SELECT 1")
	})
	last := len(want) - 1
	for index := range last {
		if got[index] != want[index] {
			t.Errorf("database: %s\ngateway:  %s", want[index], got[index])
		}
	}
	// This one needs both the state of now and the schema of before.
	if want[last] != "<nil>" || !strings.HasPrefix(got[last], "Error 1235") {
		t.Errorf("%s: database %s, gateway %s", audit, want[last], got[last])
	}
}

// tags: prepared_statements, differential_test
func TestIntegrationPreparedStatementsMoveBetweenConnections(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 2 })
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY AUTO_INCREMENT, v VARCHAR(50), n BIGINT NULL, b LONGBLOB)")
	var wait sync.WaitGroup
	for worker := range 6 {
		database := openGatewayClient(t, l.cfg, l.secrets, l.service.Address())
		t.Cleanup(func() { _ = database.Close() })
		insert, err := database.Prepare("INSERT INTO t (v, n, b) VALUES (?, ?, ?)")
		if err != nil {
			t.Fatal(err)
		}
		read, err := database.Prepare("SELECT v, n, b FROM t WHERE id = ? AND v = ?")
		if err != nil {
			t.Fatal(err)
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range 20 {
				value, blob := fmt.Sprintf("%d-%d", worker, index), bytes.Repeat([]byte{byte(index)}, 10+index*997)
				var number any = int64(index)
				if index%3 == 0 {
					number = nil
				}
				result, err := insert.Exec(value, number, blob)
				if err != nil {
					t.Error(err)
					return
				}
				id, _ := result.LastInsertId()
				var gotValue string
				var gotNumber sql.NullInt64
				var gotBlob []byte
				if err := read.QueryRow(id, value).Scan(&gotValue, &gotNumber, &gotBlob); err != nil {
					t.Errorf("read %d: %v", id, err)
					return
				}
				if gotValue != value || gotNumber.Valid != (number != nil) || !bytes.Equal(gotBlob, blob) {
					t.Errorf("row %d came back changed: %q %v %d bytes", id, gotValue, gotNumber, len(gotBlob))
				}
			}
		}()
	}
	wait.Wait()
	// The statement keeps working after its table changed or came back.
	database := openGatewayClient(t, l.cfg, l.secrets, l.service.Address())
	defer database.Close()
	count, err := database.Prepare("SELECT COUNT(*) FROM t WHERE id > ?")
	if err != nil {
		t.Fatal(err)
	}
	l.must("DROP TABLE " + l.schema + ".t")
	var rows int
	if err := count.QueryRow(0).Scan(&rows); err == nil {
		t.Fatal("statement on a dropped table succeeded")
	}
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY)")
	if err := count.QueryRow(0).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("after the table came back: rows=%d err=%v", rows, err)
	}
}

// tags: failure_recovery
func TestIntegrationClientDisconnectStopsItsStatement(t *testing.T) {
	l := newLab(t, nil)
	client := l.client(nil)
	marker := "stop_" + l.schema
	go func() { _, _ = client.conn.Exec(context.Background(), "SELECT SLEEP(30) AS "+marker) }()
	running := func() bool {
		var count int
		err := l.admin.QueryRow("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE INFO LIKE 'SELECT SLEEP%" + marker + "'").Scan(&count)
		return err == nil && count == 1
	}
	eventually(t, "the statement runs", running)
	_ = client.conn.Close()
	eventually(t, "the statement is stopped", func() bool { return !running() })
	l.client(nil).expect("SELECT 1", "1")
}

// tags: failure_recovery, session_limits
func TestIntegrationStatementTimeLimit(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.StatementTimeout = "300ms" })
	client := l.client(nil)
	var refused *wire.ServerError
	if _, err := client.try("SELECT SLEEP(20)"); !errors.As(err, &refused) || refused.Code != 3024 {
		t.Fatalf("time limit: %v", err)
	}
	client.expect("SELECT 1", "1")
	client.exec("BEGIN")
	if _, err := client.try("SELECT SLEEP(20)"); !errors.As(err, &refused) || refused.Code != 3024 {
		t.Fatalf("time limit in a transaction: %v", err)
	}
	if _, err := client.try("SELECT 1"); err == nil || isServerError(err) {
		t.Fatalf("session went on after its transaction was lost: %v", err)
	}
}

// tags: failure_recovery
// An application must learn at login that the database is down, as it does
// without the gateway. WordPress offers its installer to visitors when the login
// works and the first statement fails.
func TestIntegrationLoginsFailWhileTheDatabaseIsDown(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) {
		cfg.Limits.MaxUpstreamConnections = 3
		cfg.Limits.QueueTimeout = "3s"
	})
	early := l.client(nil)
	early.exec("DO 1")
	wantLost := func(what string, err error) {
		t.Helper()
		var refused *wire.ServerError
		if !errors.As(err, &refused) || refused.Code != 1053 || refused.State != "08S01" {
			t.Fatalf("%s: %v", what, err)
		}
	}
	l.proxy.set(true)
	time.Sleep(validateIdleAfter + 100*time.Millisecond)
	_, err := early.try("DO 1")
	wantLost("statement while the database is down", err)
	if _, err := early.try("DO 1"); err == nil || isServerError(err) {
		t.Fatalf("the client is still connected: %v", err)
	}
	for range 3 {
		started := time.Now()
		_, err := l.dial(nil)
		wantLost("login while the database is down", err)
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("the refusal took %s", elapsed)
		}
	}
	l.proxy.set(false)
	eventually(t, "logins work again", func() bool {
		conn, err := l.dial(nil)
		if err == nil {
			conn.Quit()
		}
		return err == nil
	})

	// A short outage only delays a login.
	other := l.client(nil)
	other.exec("DO 1")
	l.proxy.set(true)
	time.Sleep(validateIdleAfter + 100*time.Millisecond) // later, idle connections are checked before use
	answer := make(chan error, 2)
	for range 2 {
		go func() {
			conn, err := l.dial(nil)
			if err == nil {
				_, err = conn.Exec(context.Background(), "DO 1")
				conn.Quit()
			}
			answer <- err
		}()
	}
	time.Sleep(time.Second)
	l.proxy.set(false)
	for range 2 {
		if err := <-answer; err != nil {
			t.Fatalf("login during a short outage: %v", err)
		}
	}
}

// tags: failure_recovery, admission
// More requests than connections wait for a database that is away. Those in the
// queue must be told the real reason, not that there are too many connections.
func TestIntegrationQueueLearnsThatTheDatabaseIsDown(t *testing.T) {
	const clients = 12
	l := newLab(t, func(cfg *config.Config) {
		cfg.Limits.MaxUpstreamConnections = 2
		cfg.Limits.QueueTimeout = "2s"
	})
	waiting := make([]*rawClient, clients)
	for index := range waiting {
		waiting[index] = l.client(nil)
	}
	waiting[0].exec("DO 1")
	ask := func() (failed int) {
		answers := make(chan error, clients)
		for _, client := range waiting {
			go func() { _, err := client.try("DO 1"); answers <- err }()
		}
		time.Sleep(time.Second)
		if len(answers) != 0 {
			t.Errorf("%d answers in the first second", len(answers))
		}
		l.proxy.set(false)
		for range waiting {
			if <-answers != nil {
				failed++
			}
		}
		return failed
	}
	l.proxy.set(true)
	time.Sleep(validateIdleAfter + 100*time.Millisecond)
	if failed := ask(); failed != 0 {
		t.Fatalf("%d of %d failed in an outage shorter than the limit", failed, clients)
	}
	l.proxy.set(true)
	time.Sleep(validateIdleAfter + 100*time.Millisecond)
	answers := make(chan error, clients)
	for _, client := range waiting {
		go func() { _, err := client.try("DO 1"); answers <- err }()
	}
	for range waiting {
		var refused *wire.ServerError
		if err := <-answers; !errors.As(err, &refused) || refused.Code != 1053 {
			t.Errorf("during a long outage: %v", err)
		}
	}
}

// tags: failure_recovery, admission
// The same is true for too many connections.
func TestIntegrationLoginsFailWhileNoConnectionBecomesFree(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.QueueTimeout = "300ms" })
	busy, waiting := l.client(nil), l.client(nil)
	busy.exec("BEGIN")
	busy.exec("DO 1")
	wantFull := func(what string, err error) {
		t.Helper()
		var refused *wire.ServerError
		if !errors.As(err, &refused) || refused.Code != 1040 || refused.State != "08004" {
			t.Fatalf("%s: %v", what, err)
		}
	}
	if conn, err := l.dial(nil); err != nil {
		t.Fatalf("login before anything was refused: %v", err)
	} else {
		conn.Quit()
	}
	_, err := waiting.try("DO 1")
	wantFull("statement", err)
	_, err = l.dial(nil)
	wantFull("login after a refused statement", err)
	busy.exec("COMMIT")
	conn, err := l.dial(nil)
	if err != nil {
		t.Fatalf("login after the connection became free: %v", err)
	}
	conn.Quit()
}

// tags: failure_recovery
// The database allows this account fewer connections than the gateway may open.
// Clients share those instead of seeing errors.
func TestIntegrationSharesConnectionsWhenTheDatabaseIsFull(t *testing.T) {
	const clients = 24
	l := newLab(t, nil)
	l.must("CREATE TABLE " + l.schema + ".t (id INT AUTO_INCREMENT PRIMARY KEY, client INT) ENGINE=InnoDB")
	user := l.schema + "_u"
	l.must("CREATE USER " + user + " IDENTIFIED BY '" + l.secrets.UpstreamPassword.Reveal() + "' WITH MAX_USER_CONNECTIONS 2")
	t.Cleanup(func() { l.must("DROP USER " + user) })
	l.must("GRANT ALL ON " + l.schema + ".* TO " + user)
	cfg := l.cfg
	cfg.Upstream.User = user
	cfg.Limits.MaxUpstreamConnections = 8
	cfg.Limits.QueueTimeout = "3s"
	service := l.start(cfg)

	// Longer than a short outage is waited for, so that is not what helps here.
	until := time.Now().Add(service.timeouts.rideOut() + 1500*time.Millisecond)
	var committed atomic.Int64
	failures := make(chan error, clients)
	for number := range clients {
		go func() {
			failures <- func() error {
				db := openGatewayClient(t, cfg, l.secrets, service.Address())
				defer db.Close()
				for time.Now().Before(until) {
					tx, err := db.Begin()
					if err != nil {
						return err
					}
					if _, err := tx.Exec("INSERT INTO t (client) VALUES (?)", number); err != nil {
						return err
					}
					if err := tx.Commit(); err != nil {
						return err
					}
					committed.Add(1)
				}
				return nil
			}()
		}()
	}
	for range clients {
		if err := <-failures; err != nil {
			t.Error(err)
		}
	}
	var rows int64
	if err := l.admin.QueryRow("SELECT COUNT(*) FROM " + l.schema + ".t").Scan(&rows); err != nil || rows != committed.Load() || rows < clients {
		t.Errorf("rows=%d, want %d, err=%v", rows, committed.Load(), err)
	}
	// A connection stays with its client for up to insertIDGrace after an insert.
	eventually(t, "connections are free", func() bool { return service.database.Stats().InUse == 0 })
	if stats := service.database.Stats(); stats.Open > 2 {
		t.Errorf("connections afterwards: %+v", stats)
	}
}

// tags: failure_recovery
func TestIntegrationSurvivesDatabaseOutage(t *testing.T) {
	l := newLab(t, func(cfg *config.Config) {
		cfg.Limits.MaxUpstreamConnections = 3
		cfg.Limits.QueueTimeout = "3s"
	})
	l.must("CREATE TABLE " + l.schema + ".t (id INT PRIMARY KEY) ENGINE=InnoDB")
	inside := l.client(nil)
	idle := openGatewayClient(t, l.cfg, l.secrets, l.service.Address())
	defer idle.Close()
	inside.exec("BEGIN")
	inside.exec("INSERT INTO t VALUES (1)")
	l.proxy.set(true)

	var refused *wire.ServerError
	if _, err := inside.try("INSERT INTO t VALUES (2)"); !errors.As(err, &refused) || refused.State != "08S01" || !strings.Contains(refused.Message, "Lost connection") {
		t.Fatalf("statement in a lost transaction: %v", err)
	}
	if _, err := inside.try("COMMIT"); err == nil || isServerError(err) {
		t.Fatalf("COMMIT of a lost transaction: %v", err)
	}
	time.Sleep(validateIdleAfter + 100*time.Millisecond)
	var down *driver.MySQLError
	if _, err := idle.Exec("DO 1"); !errors.As(err, &down) || string(down.SQLState[:]) != "08S01" || strings.Contains(down.Message, "127.0.0.1") {
		t.Fatalf("statement while the database is down: %v", err)
	}
	started := time.Now()
	for range 20 {
		_, _ = idle.Exec("DO 1")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("20 refusals took %s", elapsed)
	}
	l.proxy.set(false)
	eventually(t, "the application works again", func() bool { _, err := idle.Exec("DO 1"); return err == nil })
	var rows int
	if err := idle.QueryRow("SELECT COUNT(*) FROM t").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
}

// tags: failure_recovery, server_boot
func TestIntegrationStartsBeforeTheDatabase(t *testing.T) {
	l := newLab(t, nil)
	l.proxy.set(true)
	pooled, err := upstream.New(l.cfg, l.secrets)
	if err != nil {
		t.Fatal(err)
	}
	early, err := New(l.cfg, l.secrets, pooled, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := early.Start(context.Background()); err != nil {
		t.Fatalf("start without a database: %v", err)
	}
	defer func() { _ = early.Shutdown(context.Background()) }()
	toEarly := func(config *wire.Config) { config.Address = early.Address() }
	var refused *wire.ServerError
	if _, err := l.dial(toEarly); !errors.As(err, &refused) || refused.Code != 1053 {
		t.Fatalf("login while the database is down: %v", err)
	}
	l.proxy.set(false)
	eventually(t, "clients can log in", func() bool {
		conn, err := l.dial(toEarly)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
}

// The accelerator must not add statements of its own to plain queries. The old
// gateway sent about twenty for each.
// tags: gateway_query, performance
func TestIntegrationSendsOneStatementPerQuery(t *testing.T) {
	l := newLab(t, nil)
	client := l.client(nil)
	questions := func() (value int) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		rows, err := client.conn.QueryRows(ctx, "SHOW SESSION STATUS LIKE 'Questions'", 2)
		if err != nil || len(rows) != 1 {
			t.Fatalf("read counter: %v", err)
		}
		_, _ = fmt.Sscan(*rows[0][1], &value)
		return value
	}
	before := questions()
	for range 100 {
		client.expect("SELECT 1", "1")
	}
	if sent := questions() - before - 1; sent != 100 {
		t.Fatalf("100 queries became %d statements", sent)
	}
}

// tags: gateway_query, session_diagnostics
func TestIntegrationRefusesWhatItCannotAnswer(t *testing.T) {
	l := newLab(t, nil)
	client := l.client(nil)
	client.exec("DO 1")
	for _, query := range []string{"SELECT ROW_COUNT()", "SELECT FOUND_ROWS()", "KILL 1", "KILL QUERY 1", "SET GLOBAL max_connections=5", "SELECT 1; SELECT 2", "SELECT 1 INTO OUTFILE '/tmp/x'", "SHUTDOWN"} {
		var refused *wire.ServerError
		if _, err := client.try(query); !errors.As(err, &refused) || refused.Message == "" {
			t.Errorf("%s: %v", query, err)
		}
	}
	client.exec("BEGIN")
	client.exec("DO 1")
	client.expect("SELECT ROW_COUNT()", "0")
	client.exec("COMMIT")
	client.expect("SELECT 1", "1")
}

// tags: session_list, metrics, slow_queries, operations_log
func TestIntegrationShowsOperatorsWhatHappens(t *testing.T) {
	lab := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 4 })
	session := func(id uint32) telemetry.Session {
		for _, session := range lab.service.Sessions() {
			if session.ID == uint64(id) {
				return session
			}
		}
		return telemetry.Session{}
	}
	idle := lab.client(nil)
	idle.exec("SELECT 'private' AS answer")
	idle.exec("SELECT 'other' AS answer")
	eventually(t, "the idle client is listed with its last statement", func() bool {
		seen := session(idle.conn.ThreadID())
		return seen.State == "idle" && seen.Statement == "SELECT ? AS answer" && seen.Statements == 2 && seen.Schema == lab.schema && seen.Thread == 0
	})
	holder := lab.client(nil)
	holder.exec("BEGIN")
	eventually(t, "an open transaction is shown", func() bool {
		seen := session(holder.conn.ThreadID())
		return seen.State == "holding" && seen.Holding == "transaction" && seen.Thread != 0
	})
	runner := lab.client(nil)
	stopped := make(chan error, 1)
	go func() {
		_, err := runner.try("SELECT SLEEP(20)")
		stopped <- err
	}()
	eventually(t, "a running statement is shown", func() bool {
		seen := session(runner.conn.ThreadID())
		return seen.State == "running" && seen.Statement == "SELECT SLEEP(?)"
	})
	if !lab.service.Disconnect(uint64(runner.conn.ThreadID())) || lab.service.Disconnect(1<<40) {
		t.Fatal("Disconnect does not tell known from unknown clients")
	}
	select {
	case err := <-stopped:
		if err == nil {
			t.Fatal("the disconnected client got an answer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the client is still connected")
	}
	eventually(t, "the statement of the disconnected client ends", func() bool {
		var running int
		if err := lab.admin.QueryRow("SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE DB = ? AND INFO LIKE 'SELECT SLEEP(20)%'", lab.schema).Scan(&running); err != nil {
			t.Fatal(err)
		}
		return running == 0 && len(lab.service.Sessions()) == 2
	})
	if _, err := idle.try("HANDLER t OPEN; SELECT 1"); err == nil {
		t.Fatal("two statements in one command were accepted")
	}
	statements, _ := lab.service.Telemetry().Digests()
	counts := map[string]uint64{}
	for _, statement := range statements {
		counts[statement.Digest] = statement.Count
		if strings.Contains(statement.Digest, "private") {
			t.Fatalf("a value is visible: %q", statement.Digest)
		}
	}
	if counts["SELECT ? AS answer"] != 2 || counts["BEGIN"] != 1 || counts["SELECT SLEEP(?)"] != 1 {
		t.Fatalf("statements = %v", counts)
	}
	codes := map[string]string{}
	for _, event := range lab.service.Telemetry().Events() {
		codes[event.Code] = event.Message
	}
	if codes["started"] == "" || codes["client_disconnected"] == "" || !strings.Contains(codes["statement_refused"], "HANDLER t OPEN; SELECT ?") {
		t.Fatalf("events = %v", codes)
	}
	if summary := lab.service.Telemetry().Series(5*time.Minute, 60).Summary; summary.Statements < 4 || summary.Failed != 1 || summary.P99MS <= 0 {
		t.Fatalf("summary = %+v", summary)
	}
}
