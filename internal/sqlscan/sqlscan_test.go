package sqlscan

import (
	"reflect"
	"strings"
	"testing"
)

var (
	mysql   = Options{}
	mariadb = Options{MariaDB: true}
)

type scanCase struct {
	query string
	want  Statement
}

// tags: sql_scan
// checkScan compares everything except Message, which is only checked to exist
// for refusals and never to repeat the statement.
func checkScan(t *testing.T, options Options, cases []scanCase) {
	t.Helper()
	for _, test := range cases {
		got := Scan(test.query, options)
		if (got.Message != "") != (got.Kind == KindRefused) {
			t.Errorf("%q: message %q with kind %s", test.query, got.Message, got.Kind)
		}
		got.Message = ""
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%q\n got %+v\nwant %+v", test.query, got, test.want)
		}
	}
}

// tags: sql_scan
func checkBoth(t *testing.T, cases []scanCase) {
	t.Helper()
	checkScan(t, mysql, cases)
	checkScan(t, mariadb, cases)
}

// tags: sql_scan
func refused(reason Refusal) Statement {
	return Statement{Kind: KindRefused, Refusal: reason}
}

// tags: sql_scan
// TestProvenFailures holds every statement the substring classifier got wrong
// against a live server.
func TestProvenFailures(t *testing.T) {
	checkBoth(t, []scanCase{
		{"SELECT id FROM users WHERE email='a@b.com'", Statement{Kind: KindRead}},
		{"SELECT GET_LOCK ('job',0)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"/*!50000 CREATE TEMPORARY TABLE leaked AS */ SELECT 42", refused(RefusedUnknown)},
		{"INSERT INTO child(parent_id) VALUES(LAST_INSERT_ID())", Statement{Kind: KindWrite, ReadsInsertID: true}},
		{"WITH c AS (SELECT 1 AS x) SELECT x FROM c", Statement{Kind: KindRead}},
		{"SET NAMES utf8mb4 COLLATE utf8mb4_unicode_ci", Statement{Kind: KindSet, Settings: []Setting{
			{"names", "NAMES utf8mb4 COLLATE utf8mb4_unicode_ci"}}}},
		{"SET SESSION sql_mode='STRICT_TRANS_TABLES'", Statement{Kind: KindSet, Settings: []Setting{
			{"sql_mode", "SESSION sql_mode='STRICT_TRANS_TABLES'"}}}},
	})
}

// tags: sql_scan
func TestKinds(t *testing.T) {
	groups := map[Kind][]string{
		KindEmpty: {"", "  \t\r\n\v\f", ";", "-- only a comment", "# only a comment", "/* only */ ; -- x", "/**/"},
		KindRead: {
			"SELECT 1", "select 1;", "SELECT/**/1", "SELECT\v1", "SHOW TABLES", "DESC t", "DESCRIBE t",
			"EXPLAIN SELECT 1", "EXPLAIN UPDATE t SET a=1", "EXPLAIN ANALYZE UPDATE t JOIN u SET t.a=1",
			"TABLE t", "VALUES ROW(1,2)", "(SELECT 1)", "((SELECT 1) UNION (SELECT 2)) LIMIT 1",
			"(WITH c AS (SELECT 1) SELECT * FROM c)", "WITH c AS (SELECT 1) SELECT * FROM c",
			"WITH c(x) AS (SELECT 1) (SELECT * FROM c) ORDER BY 1", "WITH c AS (SELECT 1) TABLE c",
			"WITH RECURSIVE a AS (SELECT 1), b AS (SELECT 2) SELECT * FROM a, b",
			"SELECT * FROM t WHERE id=1 FOR UPDATE", "SELECT * FROM t LOCK IN SHARE MODE",
			"SELECT 1 AS dumpfile", "SELECT t.outfile FROM t", "ANALYZE SELECT 1", "ANALYZE FORMAT=JSON SELECT 1",
		},
		KindWrite: {
			"INSERT INTO t VALUES (1)", "UPDATE t SET a=1", "DELETE FROM t", "REPLACE INTO t VALUES (1)", "DO SLEEP(0)",
			"INSERT INTO t VALUES (1) RETURNING id", "WITH c AS (SELECT 1) UPDATE t SET a=1", "WITH c AS (SELECT 1) DELETE FROM t",
			"INSERT INTO t WITH c AS (SELECT 1) SELECT * FROM c", "ANALYZE UPDATE t SET a=1", "ANALYZE FORMAT=JSON DELETE FROM t",
		},
		KindDDL: {
			"CREATE TABLE t (a int)", "ALTER TABLE t ADD b int", "DROP TABLE t", "TRUNCATE t", "TRUNCATE TABLE t",
			"RENAME TABLE a TO b", "ANALYZE TABLE t", "ANALYZE LOCAL TABLE t", "OPTIMIZE TABLE t", "CHECK TABLE t",
			"REPAIR NO_WRITE_TO_BINLOG TABLE t", "CREATE OR REPLACE VIEW v AS SELECT 1", "CREATE UNIQUE INDEX i ON t (a)",
			"CREATE TABLE temporary (id int)", "ALTER TABLE t ADD COLUMN temporary int",
			"GRANT SELECT ON db.* TO 'u'@'h'", "REVOKE ALL ON db.* FROM u@h", "CREATE USER 'u'@'h' IDENTIFIED BY 'p'",
			"ALTER USER `u`@`h` IDENTIFIED BY 'p'", "DROP USER u@localhost, 'v' @'h'", "RENAME USER a@b TO c@d", "CREATE ROLE r@h",
		},
		KindBegin:    {"BEGIN", "begin work;", "START TRANSACTION", "START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY"},
		KindCommit:   {"COMMIT", "COMMIT WORK", "COMMIT AND CHAIN", "COMMIT AND NO CHAIN NO RELEASE", "COMMIT RELEASE"},
		KindRollback: {"ROLLBACK", "ROLLBACK WORK", "ROLLBACK AND CHAIN", "ROLLBACK WORK RELEASE"},
		KindSavepoint: {"SAVEPOINT a", "RELEASE SAVEPOINT a", "ROLLBACK TO a", "ROLLBACK TO SAVEPOINT a",
			"ROLLBACK WORK TO a", "ROLLBACK /* x */ TO a"},
		KindSetTransaction: {"SET TRANSACTION READ ONLY", "SET TRANSACTION ISOLATION LEVEL READ COMMITTED, READ WRITE",
			"SET @@transaction_isolation='SERIALIZABLE'", "SET @@tx_isolation = 'READ-COMMITTED'",
			"SET @@transaction_read_only=1", "SET @@tx_read_only=OFF"},
		KindUnlockTables:     {"UNLOCK TABLES", "UNLOCK TABLE", "UNLOCK INSTANCE"},
		KindShowWarnings:     {"SHOW WARNINGS", "SHOW WARNINGS LIMIT 1, 2"},
		KindShowErrors:       {"SHOW ERRORS", "show errors limit 5"},
		KindShowWarningCount: {"SHOW COUNT(*) WARNINGS"},
		KindShowErrorCount:   {"SHOW COUNT(*) ERRORS"},
	}
	for kind, queries := range groups {
		for _, query := range queries {
			checkBoth(t, []scanCase{{query, Statement{Kind: kind}}})
		}
	}
}

// tags: sql_scan
func TestPins(t *testing.T) {
	checkBoth(t, []scanCase{
		// User locks, however the function name is written.
		{"SELECT get_lock/* x */\n('a',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT `GET_LOCK`('a',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT {fn GET_LOCK('a',1)}", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT RELEASE_LOCK('a')", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"DO RELEASE_ALL_LOCKS()", Statement{Kind: KindWrite, Pin: PinUserLock}},
		{"SELECT service_get_write_locks('n','l',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT service_get_read_locks('n','l',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT service_release_locks('n')", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"INSERT INTO t SELECT GET_LOCK('a',1)", Statement{Kind: KindWrite, Pin: PinUserLock}},
		{"CREATE TABLE t AS SELECT GET_LOCK('a',1)", Statement{Kind: KindDDL, Pin: PinUserLock}},
		{"EXPLAIN ANALYZE SELECT GET_LOCK('a',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT IS_FREE_LOCK('a'), IS_USED_LOCK('a')", Statement{Kind: KindRead}},
		{"SELECT app.GET_LOCK('a'), app . GET_LOCK('a')", Statement{Kind: KindRead}},
		{"SELECT get_lock FROM t", Statement{Kind: KindRead}},
		{"SELECT load_file FROM t", Statement{Kind: KindRead}},
		{"SELECT load_file/* x */\n('/etc/passwd')", refused(RefusedFileAccess)},
		{"INSERT INTO t VALUES (LOAD_FILE('/etc/passwd'))", refused(RefusedFileAccess)},
		{"SELECT 'GET_LOCK(1)', \"GET_LOCK(1)\", `GET_LOCK(1)` -- GET_LOCK(1)", Statement{Kind: KindRead}},

		// User variables in every spelling the servers accept.
		{"SELECT @a", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT@a", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT @'a b', @\"c\", @`d`, @e.f", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT @", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT 1 INTO @a", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"UPDATE t SET a=(@n:=@n+1)", Statement{Kind: KindWrite, Pin: PinUserVariable}},
		{"CREATE TABLE t AS SELECT @a:=1", Statement{Kind: KindDDL, Pin: PinUserVariable}},
		{"SHOW TABLES WHERE Tables_in_x = @a", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT '@a', \"@a\", `@a` /* @a */ # @a", Statement{Kind: KindRead}},
		{"SELECT @@version, @@session.sql_mode, @@global.port", Statement{Kind: KindRead}},

		// Accounts are not variables.
		{"CREATE DEFINER=root@localhost VIEW v AS SELECT 1", Statement{Kind: KindDDL}},
		{"CREATE DEFINER = 'a'@'%' SQL SECURITY INVOKER VIEW v AS SELECT 1", Statement{Kind: KindDDL}},
		{"CREATE DEFINER=root@localhost VIEW v AS SELECT @a", Statement{Kind: KindDDL, Pin: PinUserVariable}},
		{"ALTER DEFINER=`a`@`b` EVENT e DISABLE", Statement{Kind: KindDDL}},
		{"SHOW GRANTS FOR 'u'@'h'", Statement{Kind: KindRead}},
		{"SHOW CREATE USER u@h", Statement{Kind: KindRead}},

		{"CREATE TEMPORARY TABLE t (a int)", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},
		{"create /* x */ temporary table t (a int)", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},
		{"CREATE OR REPLACE TEMPORARY TABLE t (a int)", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},
		{"DROP TEMPORARY TABLE IF EXISTS t", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},
		{"CREATE TEMPORARY TABLE t AS SELECT @a", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},

		{"CALL p(1)", Statement{Kind: KindCall, Pin: PinStoredCode}},
		{"CALL p(@out)", Statement{Kind: KindCall, Pin: PinStoredCode}},
		{"LOCK TABLES t WRITE", Statement{Kind: KindLockTables, Pin: PinTableLock}},
		{"LOCK TABLE t READ", Statement{Kind: KindLockTables, Pin: PinTableLock}},
		{"LOCK INSTANCE FOR BACKUP", Statement{Kind: KindLockTables, Pin: PinTableLock}},
		{"FLUSH TABLES WITH READ LOCK", Statement{Kind: KindLockTables, Pin: PinTableLock}},
		{"FLUSH LOCAL TABLES a, b WITH READ LOCK", Statement{Kind: KindLockTables, Pin: PinTableLock}},
		{"FLUSH TABLES t FOR EXPORT", Statement{Kind: KindLockTables, Pin: PinTableLock}},
		{"PREPARE s FROM 'SELECT ?'", Statement{Kind: KindWrite, Pin: PinSQLPrepare}},
		{"EXECUTE s USING @a", Statement{Kind: KindWrite, Pin: PinSQLPrepare}},
		{"EXECUTE IMMEDIATE 'SELECT 1'", Statement{Kind: KindWrite, Pin: PinSQLPrepare}},
		{"DEALLOCATE PREPARE s", Statement{Kind: KindWrite, Pin: PinSQLPrepare}},
		{"DROP PREPARE s", Statement{Kind: KindWrite, Pin: PinSQLPrepare}},
		{"HANDLER t OPEN", Statement{Kind: KindRead, Pin: PinHandler}},
	})
}

// tags: sql_scan
func TestDiagnosticReads(t *testing.T) {
	checkBoth(t, []scanCase{
		{"SELECT LAST_INSERT_ID()", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT last_insert_id /* x */ ( /* y */ )", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT `LAST_INSERT_ID`()", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT @@last_insert_id", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT @@IDENTITY", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT @@session.last_insert_id", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT @@session/**/. `identity`", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT @@`last_insert_id`", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT identity, last_insert_id FROM t", Statement{Kind: KindRead}},
		{"UPDATE t SET id=LAST_INSERT_ID(id+1)", Statement{Kind: KindWrite, SetsInsertID: true}},
		{"SELECT LAST_INSERT_ID(LAST_INSERT_ID())", Statement{Kind: KindRead, SetsInsertID: true, ReadsInsertID: true}},
		{"CREATE TABLE t AS SELECT LAST_INSERT_ID()", Statement{Kind: KindDDL, ReadsInsertID: true}},
		{"SELECT FOUND_ROWS()", Statement{Kind: KindRead, ReadsFoundRows: true}},
		{"SELECT ROW_COUNT ()", Statement{Kind: KindRead, ReadsRowCount: true}},
		{"INSERT INTO log VALUES (ROW_COUNT())", Statement{Kind: KindWrite, ReadsRowCount: true}},
		{"SELECT @@warning_count, @@session.error_count", Statement{Kind: KindRead, ReadsWarnings: true}},
		{"GET DIAGNOSTICS @n = NUMBER", Statement{Kind: KindRead, Pin: PinUserVariable, ReadsWarnings: true}},
		{"GET CURRENT DIAGNOSTICS n = NUMBER", Statement{Kind: KindRead, ReadsWarnings: true}},
		{"SELECT CONNECTION_ID()", Statement{Kind: KindRead, ReadsConnectionID: true}},
		{"SELECT PS_CURRENT_THREAD_ID()", Statement{Kind: KindRead, ReadsConnectionID: true}},
		{"SELECT @@pseudo_thread_id", Statement{Kind: KindRead, ReadsConnectionID: true}},
		{"SELECT SQL_CALC_FOUND_ROWS * FROM t LIMIT 1", Statement{Kind: KindRead, CalcFoundRows: true}},
		{"SELECT `SQL_CALC_FOUND_ROWS`, 'SQL_CALC_FOUND_ROWS' FROM t", Statement{Kind: KindRead}},
	})
}

// tags: sql_scan
func TestRefusals(t *testing.T) {
	groups := map[Refusal][]string{
		RefusedMultiStatement: {
			"SELECT 1; SELECT 2", "SELECT 1; -- x\nSELECT 2", "SELECT 1 /* ' */; DROP TABLE t -- '", "SELECT 1;;",
			"SELECT 1 -- '\n; DROP TABLE t", "SELECT 1 # '\n; DROP TABLE t", "SELECT 'a\\'; DROP TABLE t; -- ' ; SELECT 1",
			"SELECT `a\\`; DROP TABLE t -- `", "SELECT 1; 'unterminated", "SET a=1; SELECT 1", "SET NAMES utf8; SELECT 1", "SET SESSION TRANSACTION READ ONLY; SELECT 1", "USE a; SELECT 1",
			"/*!40000 SELECT 1; */ SELECT 2",
		},
		RefusedFileAccess: {
			"LOAD DATA INFILE 'x' INTO TABLE t", "LOAD XML INFILE 'x' INTO TABLE t", "SELECT 1 INTO OUTFILE 'x'",
			"SELECT 1 INTO /* x */ dumpfile 'x'", "SELECT 1.INTO OUTFILE 'x'", "SELECT 1e5INTO OUTFILE 'x'", "SELECT 'a'INTO OUTFILE 'x'",
		},
		RefusedGlobalSetting: {
			"SET GLOBAL a=1", "SET PERSIST a=1", "SET PERSIST_ONLY a=1", "SET @@global.a=1", "SET @@persist.a=1", "SET @@persist_only . a=1",
			"SET @@`global`.a=1", "SET a=1, GLOBAL b=2", "SET NAMES utf8, @@global.a=1", "SET PASSWORD='x'", "SET PASSWORD FOR u@h='x'",
			"SET ROLE NONE", "SET DEFAULT ROLE r TO u", "SET GLOBAL TRANSACTION READ ONLY",
		},
		RefusedCharset: {
			"SET NAMES gbk", "SET NAMES 'GBK'", "SET NAMES \"gb18030\"", "SET NAMES `big5`", "SET NAMES sjis", "SET NAMES cp932 COLLATE cp932_bin",
			"SET CHARACTER SET gbk", "SET CHARSET gbk", "SET CHAR SET gbk", "SET character_set_client=gbk", "SET @@session.character_set_client='gbk'",
			"SET NAMES '\\gbk'", "SET character_set_client=28", "SET character_set_client='g' 'bk'", "SET character_set_client=x'67626b'",
			"SET character_set_client=CONCAT('g','bk')", "SET a=1, NAMES gbk",
		},
		RefusedAdministrative: {
			"SHUTDOWN", "KILL 1", "RESET MASTER", "PURGE BINARY LOGS TO 'x'", "CHANGE MASTER TO MASTER_HOST='x'", "START REPLICA", "START SLAVE",
			"START GROUP_REPLICATION", "STOP REPLICA", "INSTALL PLUGIN p SONAME 'x'", "UNINSTALL PLUGIN p", "CLONE LOCAL DATA DIRECTORY 'x'",
			"BINLOG 'x'", "RESTART", "IMPORT TABLE FROM 'x'", "XA START 'x'", "FLUSH PRIVILEGES", "FLUSH TABLES", "FLUSH TABLES a, b",
			"SET RESOURCE GROUP g", "LOAD INDEX INTO CACHE t",
		},
		RefusedMalformed: {
			"SELECT 'a", "SELECT \"a", "SELECT `a", "SELECT 1 /* a", "SELECT 'a\\'", "SELECT 1 /*!50000 , 2", "SELECT @'a", "SELECT @@`a", "/*",
			"SELECT 1 /*!50000 -- */",
		},
		RefusedUnknown: {
			"FOO", "1", "'x'", "()", "(UPDATE t SET a=1)", "BEGIN NOT ATOMIC SELECT 1; END", "BEGIN foo", "IF 1 THEN SELECT 1", "START foo", "LOCK foo",
			"WITH c AS (SELECT 1)", "ANALYZE foo", "OPTIMIZE foo", "RELEASE foo", "GET foo", "USE", "USE a b", "USE 'a'", "USE a.b", "USE 1",
			"SET", "SET a", "SET a=", "SET a=1,", "SET a 1", "SET =1", "SET NAMES", "SET SESSION NAMES utf8", "SET NAMES utf8 foo", "SET CHARACTER SET utf8 COLLATE utf8_bin", "SET CHARACTER utf8", "SET @@a.b.c",
			"SET STATEMENT max_statement_time=1 FOR SELECT GET_LOCK('a',0)", "SET SESSION TRANSACTION FOO", "SET a=1, SESSION TRANSACTION READ ONLY",
			"SHOW COUNT(*)", "FLUSH", "\x00",
		},
	}
	for reason, queries := range groups {
		for _, query := range queries {
			// FLUSH without object is an administrative statement cut short.
			if query == "FLUSH" {
				checkBoth(t, []scanCase{{query, refused(RefusedAdministrative)}})
				continue
			}
			checkBoth(t, []scanCase{{query, refused(reason)}})
		}
	}
}

// tags: sql_scan
func TestMessagesNeverRepeatTheStatement(t *testing.T) {
	for _, query := range []string{
		"SELECT 1; SELECT 'zebra'", "FOO zebra", "SET GLOBAL zebra='zebra'", "SET NAMES gbk COLLATE zebra", "LOAD DATA INFILE 'zebra'",
		"SELECT 'zebra", "KILL zebra", "SET zebra",
	} {
		got := Scan(query, mysql)
		if got.Kind != KindRefused || got.Message == "" || strings.Contains(strings.ToLower(got.Message), "zebra") {
			t.Errorf("%q: %+v", query, got)
		}
	}
}

// tags: sql_scan
func TestSQLModeOptions(t *testing.T) {
	noEscapes := Options{NoBackslashEscapes: true}
	checkScan(t, noEscapes, []scanCase{
		{`SELECT 'a\', @b, '\'`, Statement{Kind: KindRead, Pin: PinUserVariable}},
		{`SELECT 'a\'; DROP TABLE t`, refused(RefusedMultiStatement)},
		{`SELECT 'a\'b'`, refused(RefusedMalformed)},
	})
	ansi := Options{ANSIQuotes: true}
	checkScan(t, ansi, []scanCase{
		{`SELECT "a\", @b, "\"`, Statement{Kind: KindRead, Pin: PinUserVariable}},
		{`SELECT "GET_LOCK"('a',1)`, Statement{Kind: KindRead, Pin: PinUserLock}},
		{`USE "my""db"`, Statement{Kind: KindUse, Database: `my"db`}},
		{`SET time_zone="+06:00"`, Statement{Kind: KindSet, Settings: []Setting{{"time_zone", "SESSION time_zone='+06:00'"}}}},
	})
	checkScan(t, mysql, []scanCase{
		{`SELECT 'a\', @b, '`, Statement{Kind: KindRead}},
		{`SELECT 'a''', @b, "c""", 'd\\'`, Statement{Kind: KindRead, Pin: PinUserVariable}},
		{`SELECT "GET_LOCK"('a',1)`, Statement{Kind: KindRead}},
	})
}

// tags: sql_scan
func TestUse(t *testing.T) {
	checkBoth(t, []scanCase{
		{"use `db`;", Statement{Kind: KindUse, Database: "db"}},
		{"USE shop", Statement{Kind: KindUse, Database: "shop"}},
		{"USE `a``b`", Statement{Kind: KindUse, Database: "a`b"}},
		{"USE `my-db`", Statement{Kind: KindUse, Database: "my-db"}},
		{"USE 2024_shop -- x", Statement{Kind: KindUse, Database: "2024_shop"}},
	})
}

// tags: sql_scan
// TestLexerDetails covers behavior confirmed on MySQL 8.4 and MariaDB 11.7.
func TestLexerDetails(t *testing.T) {
	variable := Statement{Kind: KindRead, Pin: PinUserVariable}
	plain := Statement{Kind: KindRead}
	checkBoth(t, []scanCase{
		{"SELECT 5--@a", variable}, // minus minus, not a comment
		{"SELECT 1 --\n, @a", variable},
		{"SELECT 1 --\x01 , @a", plain}, // a control character starts a comment too
		{"SELECT 1 -- x\r, @a", plain},  // carriage return does not end a comment
		{"SELECT 1 --", plain},
		{"SELECT 1 /*/ , @a /*/", plain},
		{"SELECT 1 /* /* */ , @a", variable}, // ordinary comments do not nest
		{"SELECT /*+ SET_VAR(a='*/ @a -- ') */ 1", variable},
		{"SELECT 1.e5, .5, 1e-5, 0x41, t.5, 1.5AS x", plain},
		{"SELECT N'@', x'41', _utf8'@', 'a' '@'", plain},
		{"SELECT a$b, $c, _d FROM `\\`", plain},
	})
}

// tags: sql_scan
// TestNonASCIISpace guards against clients in single-byte character sets, where
// a byte such as 0xA0 separates words but looks like part of an identifier.
func TestNonASCIISpace(t *testing.T) {
	checkBoth(t, []scanCase{
		{"SELECT GET_LOCK\xa0('a',1)", refused(RefusedCharset)},
		{"SELECT 1 INTO\xa0OUTFILE 'x'", refused(RefusedCharset)},
		{"SELECT 1 --\xa0 ' \n , @a -- '", refused(RefusedCharset)},
		{"SELECT @@identity\xa0AS x", refused(RefusedCharset)},
		{"SELECT @@warning_count\xa0AS x", refused(RefusedCharset)},
		// Between tokens such a byte can only be a space.
		{"SELECT `GET_LOCK`\xa0('a',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT GET_LOCK \xa0 ('a',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT LAST_INSERT_ID(\xa0)", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT @@session . \xa0last_insert_id", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT 1 INTO \xa0 OUTFILE 'x'", refused(RefusedFileAccess)},
		{"CREATE \xffTEMPORARY TABLE t (a int)", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},
		{"ROLLBACK \xa0TO a", Statement{Kind: KindSavepoint}},
		{"SELECT a\xa0INTO OUTFILE 'x'", refused(RefusedCharset)},
		{"SELECT 1\xa0INTO OUTFILE 'x'", refused(RefusedCharset)},
		{"SELECT @a\xa0INTO OUTFILE 'x'", refused(RefusedCharset)},
		{"SELECT @@version\xa0INTO OUTFILE 'x'", refused(RefusedCharset)},
		{"SELECT t.a\xa0INTO OUTFILE 'x'", refused(RefusedCharset)},
		{"SELECT mariadb_schema\xa0.GET_LOCK('a',1)", refused(RefusedCharset)},
		{"SET @@global\xa0.a=1", refused(RefusedCharset)},
		{"SET @@character_set_client\xa0=gbk", refused(RefusedCharset)},
		{"SET @@session.character_set_client\xa0=gbk", refused(RefusedCharset)},
		{"SET SESSION character_set_client\xa0=gbk", refused(RefusedCharset)},
		{"SET NAMES\xa0gbk", refused(RefusedCharset)},
		{"SET NAMES utf8\xa0COLLATE utf8_bin", refused(RefusedCharset)},
		{"WITH données AS (SELECT é FROM t) SELECT * FROM données", Statement{Kind: KindRead}},
		{"SET @é=1", Statement{Kind: KindSet, Pin: PinUserVariable}},
		{"USE données", Statement{Kind: KindUse, Database: "données"}},
		{"SET \xa0GLOBAL a=1", refused(RefusedGlobalSetting)},
		{"SELECT größe, 名前, `x\xa0y`, 'x\xa0y' FROM t", Statement{Kind: KindRead}},
		{"SELECT gr\xf6\xdfe FROM t", Statement{Kind: KindRead}},
	})
}

// tags: sql_scan
func TestStoredPrograms(t *testing.T) {
	plain := Statement{Kind: KindDDL}
	checkBoth(t, []scanCase{
		{"CREATE PROCEDURE p() BEGIN SET @a=1; SELECT GET_LOCK('a',1); END", plain},
		{"CREATE PROCEDURE p() BEGIN SELECT LAST_INSERT_ID(); END;", plain},
		{"CREATE DEFINER=`root`@`localhost` FUNCTION f() RETURNS int BEGIN RETURN @a; END", plain},
		{"CREATE DEFINER=CURRENT_USER() TRIGGER t BEFORE INSERT ON x FOR EACH ROW BEGIN SET NEW.a=1; SET NEW.b=2; END", plain},
		{"CREATE OR REPLACE PROCEDURE p() BEGIN IF a THEN SELECT 1; END IF; CASE a WHEN 1 THEN SELECT 1; END CASE; SELECT 1; END", plain},
		{"CREATE PROCEDURE p() BEGIN SELECT CASE WHEN 1 THEN 2 END; SELECT 2; END", plain},
		{"CREATE PROCEDURE p() BEGIN WHILE 0 DO SELECT 1; END WHILE; l: LOOP LEAVE l; END LOOP l; SELECT 1; END", plain},
		{"CREATE PROCEDURE IF NOT EXISTS p() IF 1 THEN SELECT 1; SELECT 2; END IF", plain},
		{"CREATE PROCEDURE p() WHILE 0 DO SELECT 1; SELECT 2; END WHILE;", plain},
		{"CREATE EVENT e ON SCHEDULE EVERY 1 DAY DO BEGIN SET @a=1; SET @b=1; END", plain},
		{"ALTER DEFINER=a@b EVENT e DO BEGIN SET @a=1; SET @b=1; END", plain},
		{"CREATE TRIGGER t AFTER INSERT ON x FOR EACH ROW SET @a=1;", plain},
		// The schedule of an event is evaluated now, the body is not.
		{"CREATE EVENT e ON SCHEDULE AT NOW() + INTERVAL GET_LOCK('a',0) DAY DO SELECT 1", Statement{Kind: KindDDL, Pin: PinUserLock}},
		{"CREATE PROCEDURE p() SELECT 1; DROP TABLE t", refused(RefusedMultiStatement)},
		{"CREATE PROCEDURE p() BEGIN SELECT 1; END; DROP TABLE t", refused(RefusedMultiStatement)},
		{"CREATE PROCEDURE p() IF 1 THEN SELECT 1; END IF; DROP TABLE t", refused(RefusedMultiStatement)},
		{"CREATE PROCEDURE p() BEGIN SELECT 'a; END", refused(RefusedMalformed)},
		{"DROP PROCEDURE p; DROP TABLE t", refused(RefusedMultiStatement)},
	})
}

// tags: sql_scan
func TestExecutableComments(t *testing.T) {
	names := Statement{Kind: KindSet, Settings: []Setting{{"names", "NAMES utf8"}}}
	checkBoth(t, []scanCase{
		{"/*!40101 SET NAMES utf8 */", names},
		{"/*!40101 SET NAMES utf8 */;", names},
		{"/*! SET NAMES utf8 */", names},
		{"SELECT /*!40001 SQL_NO_CACHE */ * FROM t", Statement{Kind: KindRead}},
		{"SELECT 1 /*!50000 , GET_LOCK('a',1) */", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT 1 /*! , LAST_INSERT_ID() */", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"CREATE /*!50000 TEMPORARY */ TABLE t (a int)", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},
		{"SELECT 1 /*!50000 INTO OUTFILE 'x' */", refused(RefusedFileAccess)},
		{"SELECT 1 /*!50000 ; DROP TABLE t */", refused(RefusedMultiStatement)},
		{"SELECT LAST_INSERT_ID(/*!50000 5 */)", Statement{Kind: KindRead, ReadsInsertID: true, SetsInsertID: true}},
		// The two readings end the comment at different places.
		{"SELECT 1 /*!50000 , '*/ , @a -- ' */", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT 1 /*!50000 , '*/ ; DROP TABLE t -- ' */", refused(RefusedMultiStatement)},
		{"SELECT 1 /*!50000 , 2 /* x */ , @a */", Statement{Kind: KindRead, Pin: PinUserVariable}},
		// Only one of three readings is a temporary table.
		{"CREATE /*!50001 TEMPORARY */ /*!50002 TABLE t AS */ SELECT 1", Statement{Kind: KindDDL, Pin: PinTemporaryTable}},
		{"/*!50000 SELECT 1 */ /*!50001 INTO @a */", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SET /*!50000 a=1, */ b=2", Statement{Kind: KindSet, Pin: PinSessionSetting}},
		{"USE /*!50000 a */ /*!50001 b */", refused(RefusedUnknown)},
		// Newer mariadb-dump files start with this line; no server has version 99.99.99.
		{"/*M!999999\\- enable the sandbox mode */", Statement{Kind: KindEmpty}},
		{"/*M!999999\\- enable the sandbox mode */ SELECT 1", Statement{Kind: KindRead}},
		{"SELECT 1 /*+ @a ; */", Statement{Kind: KindRead}},
	})
	checkScan(t, mariadb, []scanCase{
		{"/*M!100000 SET NAMES utf8 */", names},
		{"SELECT 1 /*M!50701 , @a */", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT 1 /*M! , @a */", Statement{Kind: KindRead, Pin: PinUserVariable}},
		{"SELECT mariadb_schema.GET_LOCK('a',1)", Statement{Kind: KindRead, Pin: PinUserLock}},
		{"SELECT `mariadb_schema` . `LAST_INSERT_ID`()", Statement{Kind: KindRead, ReadsInsertID: true}},
		{"SELECT oracle_schema.LAST_INSERT_ID(5)", Statement{Kind: KindRead, SetsInsertID: true}},
		{"SELECT LASTVAL(s)", refused(RefusedUnknown)},
		{"SELECT PREVIOUS /* x */ VALUE FOR s", refused(RefusedUnknown)},
		{"SELECT @@last_gtid", refused(RefusedUnknown)},
		{"SELECT previous, value, NEXTVAL(s) FROM t", Statement{Kind: KindRead}},
		{"SELECT previous value FROM t", Statement{Kind: KindRead}},
		// MariaDB never runs comments written for MySQL 5.7 to 9.99.
		{"/*!80000 SET SESSION information_schema_stats_expiry=0 */", Statement{Kind: KindEmpty}},
		{"SELECT 1 /*!50700 , @a */ /*!99999 ; */", Statement{Kind: KindRead}},
		{"SELECT 1 /*!50699 , @a */", Statement{Kind: KindRead, Pin: PinUserVariable}},
		// Six digits are always a version on MariaDB.
		{"SELECT 1 + /*!100100@a */ 1", Statement{Kind: KindRead, Pin: PinUserVariable}},
	})
	checkScan(t, mysql, []scanCase{
		{"/*M!100000 SET NAMES utf8 */", Statement{Kind: KindEmpty}},
		{"SELECT 1 /*M!50701 , @a */", Statement{Kind: KindRead}},
		{"SELECT mariadb_schema.GET_LOCK('a',1)", Statement{Kind: KindRead}},
		{"SELECT LASTVAL(s)", Statement{Kind: KindRead}},
		{"SELECT 1 /*!80000 , @a */", Statement{Kind: KindRead, Pin: PinUserVariable}},
		// MySQL reads a sixth digit as SQL unless whitespace follows it.
		{"/*!080400 SET NAMES utf8 */", names},
		{"/*!080400SET NAMES utf8 */", refused(RefusedUnknown)},
	})
	if got := Scan("SELECT 1"+strings.Repeat(" ", 3)+
		"/*!10001,1*/ /*!10002,1*/ /*!10003,1*/ /*!10004,1*/ /*!10005,1*/ /*!10006,1*/ /*!10007,1*/ /*!10008,1*/ /*!10009,1*/", mysql); got.Refusal != RefusedUnknown {
		t.Errorf("too many versions must be refused: %+v", got)
	}
}

// tags: sql_scan
func TestKindNames(t *testing.T) {
	seen := map[string]bool{}
	for kind := KindEmpty; kind <= KindRefused; kind++ {
		name := kind.String()
		if name == "" || name == "unknown" || seen[name] || strings.ToLower(name) != name {
			t.Errorf("kind %d has name %q", kind, name)
		}
		seen[name] = true
	}
	if Kind(200).String() != "unknown" {
		t.Error("an unknown kind needs a name too")
	}
}
