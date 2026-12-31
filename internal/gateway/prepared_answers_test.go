package gateway

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
)

// tags: testkit, prepared_statements
func preparedFrames(columns, parameters, warnings uint16, payloads ...[]byte) []byte {
	first := make([]byte, 12)
	binary.LittleEndian.PutUint32(first[1:], 77)
	binary.LittleEndian.PutUint16(first[5:], columns)
	binary.LittleEndian.PutUint16(first[7:], parameters)
	binary.LittleEndian.PutUint16(first[10:], warnings)
	var frames []byte
	for index, payload := range append([][]byte{first}, payloads...) {
		frames = append(frames, byte(len(payload)), byte(len(payload)>>8), byte(len(payload)>>16), byte(index+1))
		frames = append(frames, payload...)
	}
	return frames
}

// tags: prepared_statements
func TestPreparedAnswerFitsItsClient(t *testing.T) {
	definition := bytes.Repeat([]byte{0xfe}, 30) // starts like an EOF packet, but is longer
	frames := preparedFrames(1, 1, 0, definition, protocol.EOFPayload(2, 0), definition, protocol.EOFPayload(2, 0))
	original := bytes.Clone(frames)
	answer := newPreparedAnswer(frames, time.Now())
	if answer == nil || answer.columns != 1 || answer.parameters != 1 || len(answer.statuses) != 2 {
		t.Fatalf("answer = %+v", answer)
	}
	want := preparedFrames(1, 1, 0, definition, protocol.EOFPayload(3, 0), definition, protocol.EOFPayload(3, 0))
	binary.LittleEndian.PutUint32(want[5:], 1234)
	if got := answer.forClient(1234, 3); !bytes.Equal(got, want) {
		t.Fatalf("got  %x\nwant %x", got, want)
	}
	if !bytes.Equal(answer.frames, original) {
		t.Fatal("an answer for one client changed what is remembered")
	}
	for length := range len(frames) {
		if cut := newPreparedAnswer(frames[:length], time.Now()); cut != nil && len(cut.statuses) == 2 {
			t.Fatalf("a part of %d bytes was taken for the whole", length)
		}
	}
	for name, unusable := range map[string][]byte{
		"warning":             preparedFrames(0, 0, 1),
		"warning in the end":  preparedFrames(1, 0, 0, definition, protocol.EOFPayload(2, 1)),
		"error":               protocolFrame(protocol.ErrorPayload(1146, "42S02", "Table does not exist")),
		"empty packet inside": preparedFrames(1, 0, 0, nil),
	} {
		if newPreparedAnswer(unusable, time.Now()) != nil {
			t.Errorf("%s: remembered", name)
		}
	}
}

// tags: testkit
func protocolFrame(payload []byte) []byte {
	return append([]byte{byte(len(payload)), byte(len(payload) >> 8), byte(len(payload) >> 16), 1}, payload...)
}

// tags: prepared_statements
func TestPreparedAnswersStayWithinTheirLimits(t *testing.T) {
	var answers answerCache
	now := time.Now()
	answer := func(size int) *storedAnswer { return &storedAnswer{frames: make([]byte, size), storedAt: now} }
	check := func() {
		t.Helper()
		total := 0
		for key, stored := range answers.byKey {
			total += len(key) + len(stored.frames)
		}
		if total != answers.bytes || total > maxAnswerBytes || len(answers.byKey) > maxAnswers {
			t.Fatalf("%d answers with %d bytes, counted %d", len(answers.byKey), total, answers.bytes)
		}
	}
	generation := answers.currentGeneration()
	answers.store("a", answer(10), generation)
	answers.store("a", answer(20), generation)
	check()
	if found := answers.find("a", now); found == nil || len(found.frames) != 20 {
		t.Fatalf("found %+v", found)
	}
	if answers.find("a", now.Add(answerLifetime+1)) != nil || answers.find("a", now) != nil {
		t.Fatal("an old answer was used or kept")
	}
	answers.store("big", answer(maxOneAnswer), generation)
	if len(answers.byKey) != 0 {
		t.Fatal("an answer above the limit was kept")
	}
	for index := range maxAnswers + 10 {
		answers.store(fmt.Sprint(index), answer(100), generation)
	}
	check()
	for index := range 2 * maxAnswerBytes / maxOneAnswer {
		answers.store(fmt.Sprint("large ", index), answer(maxOneAnswer-20), generation)
	}
	check()
	answers.drop("not there")
	answers.forgetAll()
	check()
	answers.store("late", answer(10), generation) // prepared before a table changed
	if answers.find("late", now) != nil {
		t.Fatal("an answer from before a table change was kept")
	}
	answers.store("new", answer(10), answers.currentGeneration())
	if answers.find("new", now) == nil {
		t.Fatal("an answer from after a table change was not kept")
	}
}

// tags: gateway_query, transactions
func TestBeginsPlainly(t *testing.T) {
	for _, query := range []string{"BEGIN", "begin", " Begin Work ; ", "START TRANSACTION", "start transaction;"} {
		if !beginsPlainly(query) {
			t.Errorf("%q is a plain BEGIN", query)
		}
	}
	for _, query := range []string{"START TRANSACTION READ ONLY", "START TRANSACTION WITH CONSISTENT SNAPSHOT", "BEGIN /* c */", "BEGIN; BEGIN", "BEGIN NOT ATOMIC SELECT 1; END", "BEGINS", ""} {
		if beginsPlainly(query) {
			t.Errorf("%q is not a plain BEGIN", query)
		}
	}
}

// tags: gateway_query, session_settings
func TestReadsSettledVariables(t *testing.T) {
	for _, query := range []string{
		"SELECT @@SESSION.sql_mode", "select @@sql_mode", "SELECT @@version_comment LIMIT 1", "select @@version_comment limit 1;",
		"SELECT @@max_allowed_packet, @@session.time_zone,@@autocommit ; ",
	} {
		if !readsSettledVariables(query) {
			t.Errorf("%q reads settled variables", query)
		}
	}
	for _, query := range []string{
		"", "SELECT 1", "SELECT @@", "SELECT @@read_only", "SELECT @@hostname", "SELECT @@global.sql_mode", "SELECT @@last_insert_id", "SELECT @@warning_count",
		"SELECT @@timestamp", "SELECT @@sql_mode, NOW()", "SELECT @@sql_mode, @@read_only", "SELECT @@sql_mode FROM t", "SELECT @@sql_mode INTO @x", "SELECT @@sql_mode AS m",
		"SELECT @@sql_mode; SELECT 1", "SELECT @@sql_mode -- c", "SELECT @@sql_mode, (SELECT 1)", "SELECT @@session.global.sql_mode", "SELECT @@sql_mode LIMIT 0", "SELECT @@sql_mode,",
		"SELECT @@sql_mode" + strings.Repeat(", @@sql_mode", 100),
	} {
		if readsSettledVariables(query) {
			t.Errorf("%q was taken for settled variables", query)
		}
	}
}

// tags: session_settings, session_diagnostics
func TestSettingWarningsBelongToOneStatementInOneState(t *testing.T) {
	var cache settingCache
	mode := []sqlscan.Setting{{Key: "sql_mode", SQL: "SESSION sql_mode='A'"}}
	schema, other := newProfile([]sqlscan.Setting{databaseSetting("a")}), newProfile([]sqlscan.Setting{databaseSetting("b")})
	cache.rememberWarnings(schema, mode, diagnostics{warnings: 1, frames: []byte("list")})
	if notes, ok := cache.warnings(schema, mode); !ok || notes.warnings != 1 || string(notes.frames) != "list" {
		t.Fatalf("notes = %+v, %t", notes, ok)
	}
	if _, ok := cache.warnings(other, mode); ok {
		t.Error("a session with other settings got the warnings")
	}
	if _, ok := cache.warnings(schema, append(mode, mode...)); ok {
		t.Error("another statement got the warnings")
	}
	if cache.knows(mode) {
		t.Error("the setting counts as one without a warning")
	}
	cache.rememberWarnings(other, mode, diagnostics{warnings: 1})
	cache.rememberWarnings(other, mode, diagnostics{warnings: 1, frames: make([]byte, maxSettingBytes)})
	if _, ok := cache.warnings(other, mode); ok {
		t.Error("a list that is missing or too long was remembered")
	}
	long := []sqlscan.Setting{{Key: "sql_mode", SQL: strings.Repeat("x", maxSettingBytes+1)}}
	cache.remember(long)
	cache.rememberWarnings(schema, long, diagnostics{warnings: 1, frames: []byte("list")})
	if _, ok := cache.warnings(schema, long); ok || cache.knows(long) {
		t.Error("a very long setting was remembered")
	}
	for index := range 2*maxAcceptedSettings + 5 {
		cache.rememberWarnings(newProfile([]sqlscan.Setting{databaseSetting(fmt.Sprint(index))}), mode, diagnostics{warnings: 1, frames: []byte("list")})
	}
	if len(cache.warned) > maxAcceptedSettings {
		t.Errorf("%d lists are kept", len(cache.warned))
	}
	cache.clear()
	if _, ok := cache.warnings(schema, mode); ok {
		t.Error("clear left something")
	}
}

// tags: prepared_statements, session_settings
func TestReadingAsTakesOverWhatShapesTheText(t *testing.T) {
	names, ansi := namesSetting(collation{charset: "utf8mb4", name: "utf8mb4_bin"}), sqlscan.Setting{Key: "sql_mode", SQL: "SESSION sql_mode='ANSI_QUOTES'"}
	zone := sqlscan.Setting{Key: "time_zone", SQL: "SESSION time_zone='+01:00'"}
	a, b := databaseSetting("a"), databaseSetting("b")
	for name, test := range map[string]struct{ now, then, want []sqlscan.Setting }{
		"same":                       {[]sqlscan.Setting{names, a}, []sqlscan.Setting{names, a}, []sqlscan.Setting{names, a}},
		"another schema":             {[]sqlscan.Setting{names, b}, []sqlscan.Setting{names, a}, []sqlscan.Setting{names, a}},
		"another sql_mode":           {[]sqlscan.Setting{names, a, ansi}, []sqlscan.Setting{names, a}, []sqlscan.Setting{names, a}},
		"no schema before":           {[]sqlscan.Setting{names, a}, []sqlscan.Setting{names}, []sqlscan.Setting{names, a}},
		"no schema now":              {[]sqlscan.Setting{names}, []sqlscan.Setting{names, a}, []sqlscan.Setting{names, a}},
		"others are those of now":    {[]sqlscan.Setting{names, a, zone}, []sqlscan.Setting{names, a}, []sqlscan.Setting{names, a, zone}},
		"others and another schema":  {[]sqlscan.Setting{names, b, zone}, []sqlscan.Setting{names, a}, []sqlscan.Setting{zone, names, a}},
		"others before do not count": {[]sqlscan.Setting{names, b}, []sqlscan.Setting{names, zone, a}, []sqlscan.Setting{names, a}},
	} {
		if got := newProfile(test.now).readingAs(newProfile(test.then)); got.key != newProfile(test.want).key {
			t.Errorf("%s: %q", name, got.key)
		}
	}
}

// tags: session_settings, prepared_statements
func TestStatementsThatChangeTextUnseen(t *testing.T) {
	for query, want := range map[string]bool{
		"SET @x = 1": false, "SET SESSION sql_mode=@x": true, "SET @a=1, `SQL_MODE`=''": true, "SET character_set_client=@c": true,
		"SET NAMES latin1": false, "SET sql_log_bin=0": false, "CALL p()": true, "EXECUTE s": true, "CREATE TEMPORARY TABLE names (id INT)": false, "SELECT 1": false,
	} {
		if got := changesTextUnseen(sqlscan.Scan(query, sqlscan.Options{}), query); got != want {
			t.Errorf("%s: %v", query, got)
		}
	}
	for query, want := range map[string]bool{
		"SELECT FOUND_ROWS()": true, " select row_count( ) as `n`; ": true, "SELECT @@session.warning_count": true, "SELECT @@error_count AS n": true,
		"SELECT FOUND_ROWS() FROM t": false, "INSERT INTO t SELECT ROW_COUNT()": false, "SELECT ROW_COUNT(), n FROM t": false, "SELECT FOUND_ROWS() + (SELECT 1 FROM t)": false,
	} {
		if got := asksOnlyForState.MatchString(query); got != want {
			t.Errorf("%s: %v", query, got)
		}
	}
}

// tags: session_settings
func TestMayDropSchema(t *testing.T) {
	for query, want := range map[string]bool{
		"DROP DATABASE shop": true, "drop schema if exists `SHOP`": true, "DROP DATABASE other": false,
		"DROP TABLE shop": false, "DROP TABLE schema_migrations": false,
	} {
		s := &session{settings: newProfile([]sqlscan.Setting{databaseSetting("Shop")})}
		if got := s.mayDropSchema(query); got != want {
			t.Errorf("%s: %v", query, got)
		}
		s.settings = newProfile([]sqlscan.Setting{databaseSetting("a`b")})
		if got := s.mayDropSchema(query); got != (query != "DROP TABLE shop") {
			t.Errorf("%s with a name that can be written in several ways: %v", query, got)
		}
		s.settings = profile{}
		if s.mayDropSchema(query) {
			t.Errorf("%s without a schema", query)
		}
	}
}
