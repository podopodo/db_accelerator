package wire

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

const integrationPassword = "wire-Test-pw-1"

// tags: upstream_wire
// integrationConfig reads the server under test from the environment.
func integrationConfig(t *testing.T) Config {
	t.Helper()
	prefix := os.Getenv("DBA_TEST_SERVER_PREFIX")
	if prefix == "" {
		t.Skip("set DBA_TEST_SERVER_PREFIX to enable the wire integration lane")
	}
	required := func(suffix string) string {
		value := os.Getenv(prefix + "_" + suffix)
		if value == "" {
			t.Fatalf("%s_%s is required", prefix, suffix)
		}
		return value
	}
	return Config{
		Address: net.JoinHostPort(required("HOST"), required("PORT")), User: required("USER"),
		Password: os.Getenv(prefix + "_PASSWORD"), DialTimeout: 10 * time.Second,
	}
}

// tags: upstream_wire
func dialTest(t *testing.T, config Config) *Conn {
	t.Helper()
	c, err := Dial(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Quit)
	return c
}

// transports lists the ways to connect the server offers: plain, and with TLS
// if it has a certificate.
// tags: upstream_wire
func transports(t *testing.T, config Config) []*tls.Config {
	t.Helper()
	config.TLS = &tls.Config{InsecureSkipVerify: true}
	c, err := Dial(context.Background(), config)
	if errors.Is(err, ErrNoTLS) {
		t.Log("the server has no TLS")
		return []*tls.Config{nil}
	}
	if err != nil {
		t.Fatal(err)
	}
	c.Quit()
	return []*tls.Config{nil, config.TLS}
}

// tags: upstream_wire
func isMariaDB(c *Conn) bool { return strings.Contains(c.ServerVersion(), "MariaDB") }

// tags: upstream_wire
// testName is unique per process, so parallel test runs share a server.
func testName(suffix string) string { return fmt.Sprintf("wire_test_%d_%s", os.Getpid(), suffix) }

// tags: upstream_wire
func mustExec(t *testing.T, c *Conn, statements ...string) Summary {
	t.Helper()
	var summary Summary
	for _, statement := range statements {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var err error
		summary, err = c.Exec(ctx, statement)
		cancel()
		if err != nil {
			t.Fatalf("%.200s: %v", statement, err)
		}
	}
	return summary
}

// tags: upstream_wire
func queryRow(t *testing.T, c *Conn, sql string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rows, err := c.QueryRows(ctx, sql, 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%s: %d rows, %v", sql, len(rows), err)
	}
	values := make([]string, len(rows[0]))
	for index, value := range rows[0] {
		values[index] = "NULL"
		if value != nil {
			values[index] = *value
		}
	}
	return values
}

// tags: upstream_wire
// testDatabase creates a database that is dropped after the test.
func testDatabase(t *testing.T, config Config, suffix string) string {
	t.Helper()
	name := testName(suffix)
	admin := dialTest(t, config)
	mustExec(t, admin, "DROP DATABASE IF EXISTS "+name, "CREATE DATABASE "+name+" CHARACTER SET utf8mb4")
	t.Cleanup(func() {
		cleaner, err := Dial(context.Background(), config)
		if err == nil {
			_, err = cleaner.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name)
			cleaner.Quit()
		}
		if err != nil {
			t.Errorf("drop %s: %v", name, err)
		}
	})
	return name
}

// tags: upstream_wire
func TestIntegrationAuthenticationPlugins(t *testing.T) {
	config := integrationConfig(t)
	admin := dialTest(t, config)
	policies := transports(t, config)
	tested := 0
	for _, plugin := range []struct{ name, mysql, mariadb string }{
		{"mysql_native_password", "IDENTIFIED WITH mysql_native_password BY '%s'", "IDENTIFIED VIA mysql_native_password USING PASSWORD('%s')"},
		{"caching_sha2_password", "IDENTIFIED WITH caching_sha2_password BY '%s'", "IDENTIFIED VIA caching_sha2_password USING PASSWORD('%s')"},
		{"sha256_password", "IDENTIFIED WITH sha256_password BY '%s'", ""},
		{"ed25519", "", "IDENTIFIED VIA ed25519 USING PASSWORD('%s')"},
	} {
		clause := plugin.mysql
		if isMariaDB(admin) {
			clause = plugin.mariadb
		}
		active := queryRow(t, admin, "SELECT COUNT(*) FROM information_schema.plugins WHERE plugin_status = 'ACTIVE' AND plugin_name = '"+plugin.name+"'")[0]
		if clause == "" || active != "1" {
			t.Logf("%s: not active on %s", plugin.name, admin.ServerVersion())
			continue
		}
		tested++
		for _, password := range []string{integrationPassword, ""} {
			t.Run(fmt.Sprintf("%s/empty=%t", plugin.name, password == ""), func(t *testing.T) {
				user := fmt.Sprintf("wire_test_%d", os.Getpid())
				mustExec(t, admin, "DROP USER IF EXISTS "+user, "CREATE USER "+user+" "+fmt.Sprintf(clause, password))
				defer mustExec(t, admin, "DROP USER "+user)
				login := Config{Address: config.Address, User: user, Password: password, DialTimeout: 10 * time.Second}
				// Each round forgets cached logins, so caching_sha2 goes through
				// the full exchange first and the fast path second.
				for _, policy := range policies {
					mustExec(t, admin, "FLUSH PRIVILEGES")
					for attempt := 0; attempt < 2; attempt++ {
						login.TLS = policy
						c, err := Dial(context.Background(), login)
						if err != nil {
							t.Fatalf("tls=%t attempt %d: %v", policy != nil, attempt, err)
						}
						if got := queryRow(t, c, "SELECT CURRENT_USER()")[0]; !strings.HasPrefix(got, user+"@") {
							t.Fatalf("logged in as %s", got)
						}
						cipher := queryRow(t, c, "SELECT variable_value FROM "+statusTable(c)+" WHERE variable_name = 'Ssl_cipher'")[0]
						if (cipher != "") != (policy != nil) {
							t.Fatalf("tls=%t but cipher %q", policy != nil, cipher)
						}
						c.Quit()
					}
				}
				login.Password = "wrong-" + integrationPassword
				_, err := Dial(context.Background(), login)
				var rejection *ServerError
				if !errors.As(err, &rejection) || rejection.Code != 1045 || strings.Contains(err.Error(), integrationPassword) {
					t.Fatalf("wrong password: %v", err)
				}
			})
		}
	}
	if tested == 0 {
		t.Fatal("no supported authentication plugin is active")
	}
	config.Database = "wire_test_missing"
	var rejection *ServerError
	if _, err := Dial(context.Background(), config); !errors.As(err, &rejection) || rejection.Code != 1049 {
		t.Fatalf("missing database: %v", err)
	}
}

// tags: upstream_wire
func statusTable(c *Conn) string {
	if isMariaDB(c) {
		return "information_schema.session_status"
	}
	return "performance_schema.session_status"
}

// tags: upstream_wire
func TestIntegrationForwardsValuesVerbatim(t *testing.T) {
	config := integrationConfig(t)
	config.Database = testDatabase(t, config, "values")
	c := dialTest(t, config)
	mustExec(t, c, "SET SESSION sql_mode = ''",
		"CREATE TABLE stamps (id INT PRIMARY KEY, d DATE, t TIME, dt DATETIME, precise DATETIME(3))",
		"INSERT INTO stamps VALUES (1, '2024-01-02', '03:04:05', '2024-01-02 03:04:05', '2024-01-02 03:04:05.100'), (2, 0, 0, 0, 0), (3, NULL, NULL, NULL, NULL)")
	frames, summary, err := c.Capture(context.Background(), "SELECT d, t, dt, precise FROM stamps ORDER BY id", 1<<20)
	if err != nil || summary.Rows != 3 {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	for _, row := range [][]byte{
		rowPayload("2024-01-02", "03:04:05", "2024-01-02 03:04:05", "2024-01-02 03:04:05.100"),
		rowPayload("0000-00-00", "00:00:00", "0000-00-00 00:00:00", "0000-00-00 00:00:00.000"),
		{0xfb, 0xfb, 0xfb, 0xfb},
	} {
		if !bytes.Contains(frames, row) {
			t.Fatalf("row %q is not in the response %q", row, frames)
		}
	}

	// The binary protocol sends a zero date as a value of length 0.
	id := prepareTest(t, c, "SELECT dt FROM stamps WHERE id = 2")
	var sink bytes.Buffer
	if err := c.WriteCommand(executePayload(id, 0), 0); err != nil {
		t.Fatal(err)
	}
	if summary, err = c.Forward(&sink, ShapeQuery, 1, 10*time.Second, nil); err != nil || summary.Rows != 1 || !bytes.Contains(sink.Bytes(), []byte{3, 0, 0, 4, 0, 0, 0}) {
		t.Fatalf("summary=%+v err=%v bytes=%x", summary, err, sink.Bytes())
	}
}

// tags: upstream_wire
func prepareTest(t *testing.T, c *Conn, sql string) uint32 {
	t.Helper()
	if err := c.WriteCommand(append([]byte{protocol.CommandStmtPrepare}, sql...), 0); err != nil {
		t.Fatal(err)
	}
	summary, err := c.Forward(nil, ShapePrepare, 1, 10*time.Second, nil)
	if err != nil || summary.Err != nil || !summary.OK {
		t.Fatalf("prepare %s: %+v %v", sql, summary, err)
	}
	return summary.StatementID
}

// tags: upstream_wire
func executePayload(id uint32, cursor byte) []byte {
	payload := binary.LittleEndian.AppendUint32([]byte{protocol.CommandStmtExecute}, id)
	return append(payload, cursor, 1, 0, 0, 0)
}

// tags: upstream_wire
func TestIntegrationPreparedStatements(t *testing.T) {
	c := dialTest(t, integrationConfig(t))
	if err := c.WriteCommand([]byte("\x16SELECT ? AS a, 2 AS b"), 0); err != nil {
		t.Fatal(err)
	}
	var sink bytes.Buffer
	replacement := uint32(0xaabbccdd)
	summary, err := c.Forward(&sink, ShapePrepare, 1, 10*time.Second, &replacement)
	if err != nil || summary.Parameters != 1 || summary.Columns != 2 || !summary.StatusKnown || binary.LittleEndian.Uint32(sink.Bytes()[5:]) != replacement {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}
	id := summary.StatementID

	long := append(binary.LittleEndian.AppendUint32([]byte{protocol.CommandStmtSendLongData}, id), 0, 0)
	for _, part := range []string{"long ", "data"} {
		if err := c.WriteCommandNoReply(append(bytes.Clone(long), part...), 0); err != nil {
			t.Fatal(err)
		}
	}
	execute := append(executePayload(id, 0), 0, 1, protocol.ColumnTypeBlob, 0) // null bitmap, new types, type
	if err := c.WriteCommand(execute, 0); err != nil {
		t.Fatal(err)
	}
	sink.Reset()
	if summary, err = c.Forward(&sink, ShapeQuery, 1, 10*time.Second, nil); err != nil || summary.Rows != 1 || !bytes.Contains(sink.Bytes(), []byte("\x09long data")) {
		t.Fatalf("summary=%+v err=%v bytes=%q", summary, err, sink.Bytes())
	}
	closing := binary.LittleEndian.AppendUint32([]byte{protocol.CommandStmtClose}, id)
	if err := c.WriteCommandNoReply(closing, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteCommand(execute, 0); err != nil {
		t.Fatal(err)
	}
	if summary, err = c.Forward(nil, ShapeQuery, 1, 10*time.Second, nil); err != nil || summary.Err == nil || summary.Err.Code != 1243 || c.Broken() {
		t.Fatalf("closed statement: summary=%+v err=%v", summary, err)
	}

	id = prepareTest(t, c, "DO 1") // no parameters and no columns
	if err := c.WriteCommand(executePayload(id, 0), 0); err != nil {
		t.Fatal(err)
	}
	if summary, err = c.Forward(nil, ShapeQuery, 1, 10*time.Second, nil); err != nil || !summary.OK {
		t.Fatalf("summary=%+v err=%v", summary, err)
	}

	// A read-only cursor leaves the rows on the server.
	id = prepareTest(t, c, "SELECT table_name FROM information_schema.tables")
	if err := c.WriteCommand(executePayload(id, 1), 0); err != nil {
		t.Fatal(err)
	}
	if summary, err = c.Forward(nil, ShapeQuery, 1, 10*time.Second, nil); err != nil || summary.Rows != 0 || summary.Status&statusCursorExists == 0 {
		t.Fatalf("cursor: summary=%+v err=%v", summary, err)
	}
	if err := c.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// tags: upstream_wire
func TestIntegrationProcedures(t *testing.T) {
	config := integrationConfig(t)
	config.Database = testDatabase(t, config, "procedures")
	c := dialTest(t, config)
	mustExec(t, c,
		"CREATE PROCEDURE two() BEGIN SELECT 1 AS a UNION SELECT 2; SELECT 'x' AS b; END",
		"CREATE PROCEDURE fails() BEGIN SELECT 1 AS a; SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'stop', MYSQL_ERRNO = 5000; END",
		`CREATE PROCEDURE walks() BEGIN DECLARE v INT; DECLARE walk CURSOR FOR SELECT 1 UNION SELECT 2; OPEN walk; FETCH walk INTO v; SELECT v AS a; CLOSE walk; END`,
	)
	for _, execute := range []bool{false, true} {
		run := func(sql string) ([]byte, Summary) {
			t.Helper()
			command := queryCommand(sql)
			if execute {
				command = executePayload(prepareTest(t, c, sql), 0)
			}
			if err := c.WriteCommand(command, 0); err != nil {
				t.Fatal(err)
			}
			var sink bytes.Buffer
			summary, err := c.Forward(&sink, ShapeQuery, 1, 10*time.Second, nil)
			if err != nil || c.Broken() {
				t.Fatalf("%s: %+v %v", sql, summary, err)
			}
			return sink.Bytes(), summary
		}
		if frames, summary := run("CALL two()"); summary.ResultSets != 2 || summary.Rows != 1 || !summary.OK || !bytes.Contains(frames, []byte("x")) {
			t.Fatalf("execute=%t two: %+v", execute, summary)
		}
		if _, summary := run("CALL fails()"); summary.ResultSets != 1 || summary.Err == nil || summary.Err.State != "45000" || summary.Err.Code != 5000 || summary.StatusKnown {
			t.Fatalf("execute=%t fails: %+v", execute, summary)
		}
		if _, summary := run("CALL walks()"); summary.ResultSets != 1 || summary.Rows != 1 || !summary.OK {
			t.Fatalf("execute=%t walks: %+v", execute, summary)
		}
	}
	rows, err := c.QueryRows(context.Background(), "CALL two()", 10)
	if err != nil || len(rows) != 2 || *rows[1][0] != "2" {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
}

// tags: upstream_wire
func TestIntegrationLargeRowsAndCommands(t *testing.T) {
	config := integrationConfig(t)
	for _, policy := range transports(t, config) {
		config.TLS = policy
		c := dialTest(t, config)
		const column = 8 << 20
		sql := "SELECT 1"
		for index := 0; index < 6; index++ {
			sql += fmt.Sprintf(", REPEAT('%d', %d)", index, column)
		}
		if err := c.WriteCommand(queryCommand(sql+" UNION ALL SELECT 2, '', '', '', '', '', ''"), 0); err != nil {
			t.Fatal(err)
		}
		sink := &frameChecker{t: t, sequence: 1}
		summary, err := c.Forward(sink, ShapeQuery, 1, 30*time.Second, nil)
		if err != nil || summary.Err != nil || summary.Rows != 2 || sink.bytes < 6*column || c.Broken() {
			t.Fatalf("tls=%t summary=%+v err=%v", policy != nil, summary, err)
		}

		// A command of several frames is answered after its last sequence number.
		limit := queryRow(t, c, "SELECT @@max_allowed_packet")[0]
		if limit == "16777216" {
			t.Logf("max_allowed_packet is %s, too small for a command of two frames", limit)
			continue
		}
		command := queryCommand("SELECT LENGTH('" + strings.Repeat("y", 17<<20) + "')")
		if err := c.WriteCommand(command, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		if summary, err = c.Forward(nil, ShapeQuery, 1, 30*time.Second, nil); err != nil || summary.Rows != 1 {
			t.Fatalf("tls=%t large command: %+v %v", policy != nil, summary, err)
		}
	}
}

// tags: upstream_wire
func TestIntegrationFoundRowsAndLocalInfile(t *testing.T) {
	config := integrationConfig(t)
	config.Database = testDatabase(t, config, "found")
	for _, found := range []bool{false, true} {
		config.FoundRows = found
		c := dialTest(t, config)
		mustExec(t, c, "CREATE TABLE IF NOT EXISTS numbers (n INT)", "TRUNCATE numbers", "INSERT INTO numbers VALUES (1), (1), (2)")
		want := uint64(1)
		if found {
			want = 3
		}
		if summary := mustExec(t, c, "UPDATE numbers SET n = 1"); summary.AffectedRows != want || c.FoundRows() != found {
			t.Fatalf("found=%t: %d affected rows, want %d", found, summary.AffectedRows, want)
		}
		_, err := c.Exec(context.Background(), "LOAD DATA LOCAL INFILE 'wire_test_no_such_file' INTO TABLE numbers")
		var rejection *ServerError
		if !errors.As(err, &rejection) || c.Broken() {
			t.Fatalf("local infile: %v broken=%t", err, c.Broken())
		}
		t.Logf("LOAD DATA LOCAL: %v", rejection)
	}
}
