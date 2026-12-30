package wire

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
)

// tags: upstream_wire
// sessionState reads what a reset might change.
func sessionState(t *testing.T, c *Conn) map[string]string {
	t.Helper()
	names := []string{
		"@@character_set_client", "@@character_set_connection", "@@character_set_results", "@@collation_connection",
		"@@character_set_database", "DATABASE()", "@@sql_mode", "@@autocommit", "@@time_zone", "@@wait_timeout",
		"@@transaction_isolation", "@@foreign_key_checks", "@variable", "LAST_INSERT_ID()",
	}
	if isMariaDB(c) {
		names[10] = "@@tx_isolation" // the only name before 11.1
	}
	values := queryRow(t, c, "SELECT "+strings.Join(names, ", "))
	state := make(map[string]string, len(names))
	for index, name := range names {
		state[name] = values[index]
	}
	return state
}

// tags: upstream_wire
func wantCode(t *testing.T, what string, err error, code uint16) {
	t.Helper()
	var rejection *ServerError
	if !errors.As(err, &rejection) || rejection.Code != code {
		t.Errorf("%s: %v, want server error %d", what, err, code)
	}
}

// tags: upstream_wire
// TestIntegrationResetSession records exactly what COM_RESET_CONNECTION does;
// the pool relies on every line of it.
func TestIntegrationResetSession(t *testing.T) {
	ctx := context.Background()
	config := integrationConfig(t)
	first := testDatabase(t, config, "reset_first")
	second := testDatabase(t, config, "reset_second")
	config.Database = first
	config.FoundRows = true
	observer := dialTest(t, config)
	mustExec(t, observer, "ALTER DATABASE "+second+" CHARACTER SET latin1",
		"CREATE TABLE items (id INT PRIMARY KEY, n INT) ENGINE=InnoDB", "INSERT INTO items VALUES (1, 1)", "SET SESSION lock_wait_timeout = 1")
	c := dialTest(t, config)
	fresh := sessionState(t, c)

	lock := testName("lock")
	id := prepareTest(t, c, "SELECT 1")
	mustExec(t, c, "USE "+second, "SET NAMES latin2", "SET SESSION sql_mode = 'ANSI_QUOTES'", "SET autocommit = 0", "SET time_zone = '+05:00'",
		"SET SESSION wait_timeout = 77", "SET SESSION TRANSACTION ISOLATION LEVEL SERIALIZABLE", "SET foreign_key_checks = 0", "SET @variable = 1",
		"SELECT LAST_INSERT_ID(9)", "CREATE TEMPORARY TABLE "+first+".scratch (id INT)", "PREPARE named FROM 'SELECT 1'",
		"SELECT GET_LOCK('"+lock+"', 0)", "START TRANSACTION", "INSERT INTO "+first+".items VALUES (2, 2)")
	dirty := sessionState(t, c)
	if queryRow(t, observer, "SELECT IS_FREE_LOCK('"+lock+"')")[0] != "0" || c.Status()&inTransaction == 0 {
		t.Fatal("the session is not dirty enough to test a reset")
	}
	if err := c.ResetSession(ctx); err != nil || c.Broken() {
		t.Fatal(err)
	}
	if c.Status() != protocol.ServerStatusAutocommit {
		t.Errorf("status after reset = %#04x", c.Status())
	}
	after := sessionState(t, c)

	want := map[string]string{}
	for name, value := range fresh {
		want[name] = value
		t.Logf("%-28s fresh=%s dirty=%s after=%s", name, value, dirty[name], after[name])
	}
	want["DATABASE()"] = second // the current database survives
	if !isMariaDB(c) {
		// MySQL forgets the handshake collation and returns to the server's
		// global character set. MariaDB returns to the handshake collation.
		global := queryRow(t, c, "SELECT @@global.character_set_client, @@global.character_set_connection, @@global.character_set_results, @@global.collation_connection")
		want["@@character_set_client"], want["@@character_set_connection"] = global[0], global[1]
		want["@@character_set_results"], want["@@collation_connection"] = global[2], global[3]
	}
	for name, value := range want {
		if after[name] != value {
			t.Errorf("%s = %q after reset, want %q (dirty: %q)", name, after[name], value, dirty[name])
		}
	}

	_, err := c.Exec(ctx, "SELECT * FROM "+first+".scratch")
	wantCode(t, "temporary table", err, 1146)
	_, err = c.Exec(ctx, "EXECUTE named")
	wantCode(t, "PREPARE statement", err, 1243)
	if err := c.WriteCommand(executePayload(id, 0), 0); err != nil {
		t.Fatal(err)
	}
	summary, err := c.Forward(nil, ShapeQuery, 1, 10*time.Second, nil)
	if err != nil || summary.Err == nil || summary.Err.Code != 1243 {
		t.Errorf("binary prepared statement: summary=%+v err=%v", summary, err)
	}
	if free := queryRow(t, observer, "SELECT IS_FREE_LOCK('"+lock+"')")[0]; free != "1" {
		t.Errorf("GET_LOCK still held: IS_FREE_LOCK=%s", free)
	}
	if count := queryRow(t, observer, "SELECT COUNT(*) FROM items")[0]; count != "1" {
		t.Errorf("open transaction was not rolled back: %s rows", count)
	}

	// CLIENT_FOUND_ROWS belongs to the connection, not the session.
	mustExec(t, c, "USE "+first)
	if summary := mustExec(t, c, "UPDATE items SET n = 1"); summary.AffectedRows != 1 {
		t.Errorf("CLIENT_FOUND_ROWS lost: %d affected rows", summary.AffectedRows)
	}

	// START TRANSACTION would release table locks, so they get their own round.
	mustExec(t, c, "LOCK TABLES items WRITE")
	_, err = observer.Exec(ctx, "INSERT INTO items VALUES (3, 3)")
	wantCode(t, "insert while locked", err, 1205)
	if err := c.ResetSession(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = observer.Exec(ctx, "INSERT INTO items VALUES (3, 3)"); err != nil {
		t.Errorf("LOCK TABLES still held: %v", err)
	}
}

// tags: upstream_wire
func TestIntegrationKilledConnections(t *testing.T) {
	config := integrationConfig(t)
	admin := dialTest(t, config)
	kill := func(c *Conn, scope string) { mustExec(t, admin, fmt.Sprintf("KILL %s %d", scope, c.ThreadID())) }

	idle := dialTest(t, config)
	kill(idle, "CONNECTION")
	time.Sleep(100 * time.Millisecond)
	if err := idle.Ping(context.Background()); err == nil || !idle.Broken() {
		t.Fatalf("killed while idle: %v broken=%t", err, idle.Broken())
	}

	// Killed while running, noticed through AwaitResponse.
	busy := dialTest(t, config)
	if err := busy.WriteCommand(queryCommand("SELECT SLEEP(20)"), time.Second); err != nil {
		t.Fatal(err)
	}
	polls := 0
	err := busy.AwaitResponse(context.Background(), 10*time.Second, 50*time.Millisecond, func() error {
		if polls++; polls == 2 {
			kill(busy, "CONNECTION")
		}
		return nil
	})
	if err == nil {
		_, err = busy.Forward(nil, ShapeQuery, 1, 10*time.Second, nil)
	}
	if !busy.Broken() {
		t.Fatalf("killed while running: %v, still usable", err)
	}

	// A killed statement leaves the connection usable. The server may answer
	// with ERR 1317 or, for a bare SLEEP on MySQL, with an ordinary row.
	busy = dialTest(t, config)
	if err := busy.WriteCommand(queryCommand("SELECT SLEEP(20)"), time.Second); err != nil {
		t.Fatal(err)
	}
	if err := busy.AwaitResponse(context.Background(), 100*time.Millisecond, 0, nil); !errors.Is(err, ErrResponseTimeout) {
		t.Fatalf("limit: %v", err)
	}
	kill(busy, "QUERY")
	var sink bytes.Buffer
	summary, err := busy.Forward(&sink, ShapeQuery, 1, 10*time.Second, nil)
	if err != nil || busy.Broken() || (summary.Err != nil && summary.Err.Code != 1317) {
		t.Fatalf("killed statement: %+v %v", summary, err)
	}
	t.Logf("KILL QUERY answered with Err=%v rows=%d", summary.Err, summary.Rows)
	if err := busy.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// tags: upstream_wire
func TestIntegrationIdleTimeoutAndOversizedCommand(t *testing.T) {
	config := integrationConfig(t)
	idle := dialTest(t, config)
	mustExec(t, idle, "SET SESSION wait_timeout = 1")
	time.Sleep(2500 * time.Millisecond)
	_, err := idle.Exec(context.Background(), "SELECT 1")
	if err == nil || !idle.Broken() {
		t.Fatalf("idle timeout: %v broken=%t", err, idle.Broken())
	}
	t.Logf("idle timeout: %v", err)

	// Both servers close the connection after ERR 1153.
	c := dialTest(t, config)
	var limit int
	if _, err := fmt.Sscan(queryRow(t, c, "SELECT @@max_allowed_packet")[0], &limit); err != nil {
		t.Fatal(err)
	}
	_, err = c.Exec(context.Background(), "SELECT LENGTH('"+strings.Repeat("y", limit)+"')")
	if err == nil || !c.Broken() {
		t.Fatalf("oversized command: %v broken=%t", err, c.Broken())
	}
	t.Logf("oversized command: %v", err)
}
