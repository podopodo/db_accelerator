package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/podopodo/db_accelerator/internal/pool"
	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
	"github.com/podopodo/db_accelerator/internal/wire"
)

// tags: gateway_query, failure_recovery
func TestClientErrorTellsDriversWhatHappened(t *testing.T) {
	refused := errors.New("dial tcp 10.0.0.7:3306: connection refused")
	for _, test := range []struct {
		name  string
		err   error
		code  uint16
		state string
		want  string
	}{
		{"queue full", pool.ErrQueueFull, 1040, "08004", "request queue is full"},
		{"queue timeout", fmt.Errorf("%w: %w", pool.ErrWaitTimeout, context.DeadlineExceeded), 1040, "08004", "Too many connections"},
		{"database down", &unavailableError{cause: refused}, 1053, "08S01", "Lost connection"},
		{"database full", &unavailableError{cause: &wire.ServerError{Code: 1040, State: "08004"}}, 1040, "08004", "Too many connections"},
		{"database login", &unavailableError{cause: &wire.ServerError{Code: 1045, State: "28000", Message: "secret@internal"}}, 1053, "08S01", "Lost connection"},
		{"response lost", fmt.Errorf("%w: %w", errResponseLost, refused), 1053, "08S01", "outcome is unknown"},
		{"time limit", errTimeLimit, 3024, "HY000", "time limit"},
		{"server error", &wire.ServerError{Code: 1146, State: "42S02", Message: "no table"}, 1146, "42S02", "no table"},
	} {
		code, state, message := clientError(test.err)
		if code != test.code || state != test.state || !strings.Contains(message, test.want) {
			t.Errorf("%s: %d %s %q", test.name, code, state, message)
		}
		if strings.Contains(message, "10.0.0.7") || strings.Contains(message, "secret") {
			t.Errorf("%s: message reveals internals: %q", test.name, message)
		}
	}
}

// tags: session_settings
func TestProfileKeepsTheLastValueAndKnowsWhatItReplaces(t *testing.T) {
	names := namesSetting(collation{charset: "utf8mb4", name: "utf8mb4_bin"})
	login := newProfile([]sqlscan.Setting{names, databaseSetting("a`b")})
	strict := sqlscan.Setting{Key: "sql_mode", SQL: "SESSION sql_mode='ANSI'"}
	changed := login.with([]sqlscan.Setting{strict, {Key: "autocommit", SQL: "autocommit=0"}})
	if changed.autocommit() || !login.autocommit() {
		t.Fatal("autocommit is not tracked")
	}
	if got := strings.Join(changed.statements(), "; "); got != "SET NAMES utf8mb4 COLLATE utf8mb4_bin, SESSION sql_mode='ANSI', autocommit=0; USE `a``b`" {
		t.Fatalf("statements = %s", got)
	}
	if login.overwrites(changed.entries) || !changed.overwrites(login.entries) {
		t.Fatal("a profile without sql_mode cannot replace one that sets it")
	}
	if back := changed.with([]sqlscan.Setting{{Key: "autocommit", SQL: "autocommit=1"}}); !back.autocommit() || back.key == changed.key {
		t.Fatalf("autocommit=1 left %q", back.key)
	}
	results := login.with([]sqlscan.Setting{{Key: "character_set_results", SQL: "SESSION character_set_results=NULL"}})
	if again := results.with([]sqlscan.Setting{names}); len(again.entries) != 2 {
		t.Fatalf("SET NAMES kept an older charset setting: %q", again.key)
	}
	if again := changed.with([]sqlscan.Setting{databaseSetting("a`b"), strict}); again.key != changed.key {
		t.Fatalf("repeating the schema and sql_mode changed %q to %q", changed.key, again.key)
	}
	if other := changed.with([]sqlscan.Setting{databaseSetting("b")}); other.key == changed.key || len(other.entries) != len(changed.entries) {
		t.Fatalf("another schema left %q", other.key)
	}
	// Charset settings overlap, so the last one counts even when it is repeated.
	connection := sqlscan.Setting{Key: "collation_connection", SQL: "SESSION collation_connection=latin1_bin"}
	client := sqlscan.Setting{Key: "character_set_connection", SQL: "SESSION character_set_connection=utf8mb4"}
	if again := login.with([]sqlscan.Setting{connection, client, connection}); again.entries[len(again.entries)-1] != connection {
		t.Fatalf("a repeated collation did not move behind the charset: %q", again.key)
	}
}

// tags: prepared_statements
func TestExecuteCarriesParameterTypesToEveryConnection(t *testing.T) {
	statement := &clientStatement{parameters: 1}
	header := []byte{protocol.CommandStmtExecute, 1, 0, 0, 0, 1, 1, 0, 0, 0, 0}
	first := append(append([]byte(nil), header...), 1, 8, 0, 42)
	complete, ok := statement.normalize(first)
	if !ok || complete[statementIDEnd] != 0 {
		t.Fatalf("cursor flag was kept: %v", complete)
	}
	second, ok := statement.normalize(append(append([]byte(nil), header...), 0, 43))
	if !ok || !bytes.Equal(second[len(header):], []byte{1, 8, 0, 43}) {
		t.Fatalf("second execute = %v", second)
	}
	if _, ok := (&clientStatement{parameters: 1}).normalize(append(append([]byte(nil), header...), 0, 43)); ok {
		t.Fatal("execute without known types was accepted")
	}
	if _, ok := statement.normalize(header[:10]); ok {
		t.Fatal("truncated execute was accepted")
	}
}

// tags: prepared_statements
// tags: prepared_statements
func TestLongDataOfAllStatementsSharesOneLimit(t *testing.T) {
	first, second := &clientStatement{id: 1, query: "a"}, &clientStatement{id: 2, query: "b"}
	s := &session{statements: map[uint32]*clientStatement{1: first, 2: second}, statementBytes: 2}
	piece := func(id uint32, size int) []byte {
		payload := make([]byte, longDataHeaderBytes+size)
		binary.LittleEndian.PutUint32(payload[1:], id)
		return payload
	}
	const pieces, size = 40, 1 << 20
	for index := 0; index < pieces; index++ {
		s.keepLongData(piece(1, size))
	}
	if first.overflow || len(first.longData) != pieces {
		t.Fatalf("first statement: overflow=%t pieces=%d", first.overflow, len(first.longData))
	}
	for index := 0; index < pieces; index++ {
		s.keepLongData(piece(2, size))
	}
	if !second.overflow || second.longData != nil || first.overflow || s.statementBytes > maxClientStatementBytes {
		t.Fatalf("second statement: overflow=%t pieces=%d bytes=%d", second.overflow, len(second.longData), s.statementBytes)
	}
	for index := 0; index < maxClientStatementBytes/longPieceOverhead; index++ {
		s.keepLongData(piece(1, 0)) // empty pieces use memory too
	}
	if !first.overflow {
		t.Fatalf("empty pieces are not counted: %d kept", len(first.longData))
	}
	for id := uint32(1); id <= 2; id++ {
		s.closeStatement(piece(id, 0)[1:])
	}
	if s.statementBytes != 0 || len(s.statements) != 0 {
		t.Fatalf("after closing: bytes=%d statements=%d", s.statementBytes, len(s.statements))
	}
}

// tags: prepared_statements
func TestStatementIDsAreNotReusedAfterWrapAround(t *testing.T) {
	s := &session{statementID: latestStatementID - 2, statements: map[uint32]*clientStatement{1: {}, 2: {}}}
	for _, want := range []uint32{latestStatementID - 1, 3, 4} {
		if got := s.nextStatementID(); got != want {
			t.Fatalf("id = %d, want %d", got, want)
		}
	}
}

// tags: prepared_statements
func TestPreparedCacheClosesOldestAndReplaced(t *testing.T) {
	var cache preparedCache
	for id := uint32(0); id < maxConnectionStatements; id++ {
		if stale := cache.add(fmt.Sprint(id), id); stale != nil {
			t.Fatalf("closed %v early", stale)
		}
	}
	cache.get("0")
	if stale := cache.add("new", 900); len(stale) != 1 || stale[0] != 1 {
		t.Fatalf("evicted %v, want the least recently used", stale)
	}
	if stale := cache.add("new", 901); len(stale) != 1 || stale[0] != 900 {
		t.Fatalf("replaced %v", stale)
	}
	cache.forgetAll()
	if _, ok := cache.get("new"); ok {
		t.Fatal("statement survived a reset")
	}
}

// tags: gateway_login, auth
func TestAuthenticationLimiterLocksExpiresAndClears(t *testing.T) {
	now := time.Date(2026, time.July, 19, 0, 0, 0, 0, time.UTC)
	limiter := newAuthLimiter()
	limiter.now = func() time.Time { return now }
	remote := "192.0.2.10:12345"
	for attempt := 0; attempt < limiter.maxFailures; attempt++ {
		if !limiter.allowed(remote) {
			t.Fatalf("attempt %d locked early", attempt)
		}
		limiter.failure(remote)
	}
	if limiter.allowed("192.0.2.10:54321") {
		t.Fatal("source address was not locked across source ports")
	}
	now = now.Add(limiter.lockout + time.Second)
	if !limiter.allowed(remote) {
		t.Fatal("lockout did not expire")
	}
	limiter.failure(remote)
	limiter.success(remote)
	if !limiter.allowed(remote) {
		t.Fatal("successful authentication did not clear failures")
	}
}

// tags: gateway_session
func TestPinAndRejectionReasonsExposeOnlyStableCategories(t *testing.T) {
	service := &Service{rejectionReasons: make(map[string]uint64), pinReasons: make(map[string]uint64), heldNow: make(map[string]uint64)}
	service.recordHold("", "transaction")
	service.recordHold("", "prepared_statement")
	service.recordRejection("temporary_object")
	snapshot := service.reasonSnapshot(service.pinReasons)
	if snapshot["transaction"] != 1 || snapshot["prepared_statement"] != 1 {
		t.Fatalf("pin reasons=%v", snapshot)
	}
	snapshot["transaction"] = 99
	if service.pinReasons["transaction"] != 1 {
		t.Fatal("reason snapshot aliases mutable metrics")
	}
}

// tags: gateway_login, auth
func TestAuthenticationLimiterBoundsSourceInventory(t *testing.T) {
	limiter := newAuthLimiter()
	limiter.maxEntries = 2
	limiter.failure("192.0.2.1:1")
	limiter.failure("192.0.2.2:2")
	limiter.failure("192.0.2.3:3")
	if len(limiter.attempts) != 2 {
		t.Fatalf("attempt inventory size=%d", len(limiter.attempts))
	}
}

// One misconfigured program must not lock out the others on its host.
// tags: gateway_login, auth
func TestAuthenticationLimiterSparesHostsWithAWorkingLogin(t *testing.T) {
	limiter := newAuthLimiter()
	limiter.success("192.0.2.1:1")
	for range 3 * limiter.maxFailures {
		limiter.failure("192.0.2.1:2")
		limiter.failure("192.0.2.9:2")
	}
	if !limiter.allowed("192.0.2.1:3") {
		t.Fatal("host with a working login was locked out")
	}
	if limiter.allowed("192.0.2.9:3") {
		t.Fatal("host without a working login was not locked out")
	}
}
