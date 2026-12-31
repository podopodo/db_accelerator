package sqlscan

import "testing"

// tags: sql_scan
func replay(settings ...Setting) Statement {
	return Statement{Kind: KindSet, Settings: settings}
}

// tags: sql_scan
func TestSetReplayable(t *testing.T) {
	names := Setting{"names", "NAMES utf8mb4"}
	mode := Setting{"sql_mode", "SESSION sql_mode='A,B'"}
	checkBoth(t, []scanCase{
		{"SET NAMES utf8mb4", replay(names)},
		{"set /* x */ names\t'UTF8MB4' ;", replay(names)},
		{"SET NAMES \"utf8mb4\"", replay(names)},
		{"SET NAMES `utf8mb4`", replay(names)},
		{"SET NAMES DEFAULT", replay(Setting{"names", "NAMES DEFAULT"})},
		{"SET NAMES default collate utf8mb4_bin", replay(Setting{"names", "NAMES DEFAULT COLLATE utf8mb4_bin"})},
		{"SET NAMES utf8 COLLATE default", replay(Setting{"names", "NAMES utf8 COLLATE DEFAULT"})},
		{"SET NAMES 'default'", replay(Setting{"names", "NAMES 'default'"})},
		{"SET NAMES utf8, NAMES latin1", replay(Setting{"names", "NAMES utf8"}, Setting{"names", "NAMES latin1"})},

		{"SET sql_mode='A,B'", replay(mode)},
		{"SET SQL_MODE := \"A,B\"", replay(mode)},
		{"SET SESSION sql_mode='A,B'", replay(mode)},
		{"SET LOCAL sql_mode='A,B'", replay(mode)},
		{"SET @@sql_mode='A,B'", replay(mode)},
		{"SET @@session.sql_mode='A,B'", replay(mode)},
		{"SET @@local . `sql_mode`='A,B'", replay(mode)},
		{"SET `sql_mode`='A,B'", replay(mode)},
		{"SET sql_mode=''", replay(Setting{"sql_mode", "SESSION sql_mode=''"})},
		{"SET sql_mode=STRICT_ALL_TABLES", replay(Setting{"sql_mode", "SESSION sql_mode=STRICT_ALL_TABLES"})},
		{"SET sql_mode=default", replay(Setting{"sql_mode", "SESSION sql_mode=DEFAULT"})},
		{"SET foreign_key_checks=off, unique_checks=0", replay(
			Setting{"foreign_key_checks", "SESSION foreign_key_checks=OFF"}, Setting{"unique_checks", "SESSION unique_checks=0"})},
		{"SET SESSION a=1, b=2, LOCAL c=3", replay(Setting{"a", "SESSION a=1"}, Setting{"b", "SESSION b=2"}, Setting{"c", "SESSION c=3"})},
		{"SET lock_wait_timeout = + 5, x = - 1.5, y = 1e-3", replay(
			Setting{"lock_wait_timeout", "SESSION lock_wait_timeout=5"}, Setting{"x", "SESSION x=-1.5"}, Setting{"y", "SESSION y=1e-3"})},
		{"SET character_set_results = NULL", replay(Setting{"character_set_results", "SESSION character_set_results=NULL"})},
		{"SET character_set_results = 'UTF8'", replay(Setting{"character_set_results", "SESSION character_set_results=utf8"})},
		{"SET character_set_client = utf8mb4", replay(Setting{"character_set_client", "SESSION character_set_client=utf8mb4"})},
		{"SET collation_connection = Utf8mb4_Bin", replay(Setting{"collation_connection", "SESSION collation_connection=utf8mb4_bin"})},
		{"SET character_set_connection = gbk", replay(Setting{"character_set_connection", "SESSION character_set_connection=gbk"})},

		{"SET SESSION TRANSACTION ISOLATION LEVEL read committed", replay(
			Setting{"transaction_isolation", "SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED"})},
		{"SET LOCAL TRANSACTION READ ONLY, ISOLATION LEVEL SERIALIZABLE", replay(
			Setting{"transaction_read_only", "SESSION TRANSACTION READ ONLY"},
			Setting{"transaction_isolation", "SESSION TRANSACTION ISOLATION LEVEL SERIALIZABLE"})},
		{"SET SESSION TRANSACTION READ WRITE", replay(Setting{"transaction_read_only", "SESSION TRANSACTION READ WRITE"})},
		{"SET SESSION transaction_isolation='READ-COMMITTED'", replay(
			Setting{"transaction_isolation", "SESSION transaction_isolation='READ-COMMITTED'"})},
		// Without @@ the unscoped form is the session value on both servers.
		{"SET tx_isolation='READ-COMMITTED'", replay(Setting{"transaction_isolation", "SESSION tx_isolation='READ-COMMITTED'"})},
		{"SET @@session.tx_read_only=1", replay(Setting{"transaction_read_only", "SESSION tx_read_only=1"})},
		{"SET sql_auto_is_null=0", replay(Setting{"sql_auto_is_null", "SESSION sql_auto_is_null=0"})},
	})
}

// tags: sql_scan
func TestSetAutocommit(t *testing.T) {
	off := replay(Setting{"autocommit", "autocommit=0"})
	on := replay(Setting{"autocommit", "autocommit=1"})
	for _, value := range []string{"0", "off", "FALSE", "'0'", "'OFF'", "\"false\"", "`off`", "+0"} {
		for _, name := range []string{"autocommit", "SESSION AUTOCOMMIT", "@@autocommit", "@@session.autocommit", "`autocommit`"} {
			checkBoth(t, []scanCase{{"SET " + name + " = " + value, off}})
		}
	}
	for _, value := range []string{"1", "ON", "true", "'1'", "'on'"} {
		checkBoth(t, []scanCase{{"SET autocommit=" + value, on}})
	}
	pinned := Statement{Kind: KindSet, Pin: PinSessionSetting}
	checkBoth(t, []scanCase{
		{"SET autocommit=DEFAULT", pinned},
		{"SET autocommit=2", pinned},
		{"SET autocommit=-1", pinned},
		{"SET autocommit=@@global.autocommit", pinned},
		{"SET autocommit=0, sql_mode='x'", replay(Setting{"autocommit", "autocommit=0"}, Setting{"sql_mode", "SESSION sql_mode='x'"})},
	})
}

// tags: sql_scan
func TestSetPinned(t *testing.T) {
	setting := Statement{Kind: KindSet, Pin: PinSessionSetting}
	for _, query := range []string{
		"SET insert_id=5", "SET last_insert_id=5", "SET identity=5", "SET timestamp=1", "SET rand_seed1=1", "SET rand_seed2=1",
		"SET pseudo_thread_id=1", "SET pseudo_slave_mode=1", "SET pseudo_replica_mode=1", "SET gtid_next='AUTOMATIC'", "SET server_id=1",
		"SET character_set_database=latin1", "SET SESSION collation_database=latin1_bin", "SET sql_log_bin=0", "SET debug='d'", "SET debug_sync='x'", "SET warning_count=1", "SET error_count=1",
		"SET transaction_allow_batching=1", "SET profiling=1", "SET sql_auto_is_null=1", "SET gtid_seq_no=1",
		"SET sql_mode=CONCAT(@@sql_mode, ',ANSI')", "SET sql_mode=(SELECT 'a,b')", "SET sql_mode=@@global.sql_mode", "SET a=1+1", "SET a=-b",
		"SET a='x' 'y'", "SET a=N'x'", "SET a=x'41'", "SET a=CURRENT_USER", "SET a=b.c", "SET a.b=1", "SET @@a.b=1",
		// The result depends on the default database at that moment.
		"SET CHARACTER SET 'utf8'", "SET CHARSET utf8", "SET char set DEFAULT", "SET CHARACTER SET utf8, a=1", "SET a=1, CHARSET utf8",
		"SET `0`=0", "SET a=1e5b",
		"SET a='it''s'", "SET a='x\\n'", "SET a='caf\xe9'", "SET a=1, timestamp=2", "SET timestamp=2, a=1",
		"SET @@transaction_isolation='SERIALIZABLE', sql_mode=''", "SET sql_mode='', @@tx_read_only=1",
	} {
		checkBoth(t, []scanCase{{query, setting}})
	}
	variable := Statement{Kind: KindSet, Pin: PinUserVariable}
	checkBoth(t, []scanCase{
		{"SET @a=1", variable},
		{"SET @a := 1, @b = (SELECT 1, 2)", variable},
		{"SET @names='x', sql_mode=''", variable},
		{"SET sql_mode='', @a=1", variable},
		{"SET sql_mode=@a", variable},
		{"SET timestamp=@a", variable},
		{"SET character_set_client=@a", variable},
		{"SET @a=GET_LOCK('x',1)", variable},
		{"SET character_set_client=@@character_set_results", setting},
		{"SET a=GET_LOCK('x',1)", Statement{Kind: KindSet, Pin: PinUserLock}},
		{"SET @a=LAST_INSERT_ID()", Statement{Kind: KindSet, Pin: PinUserVariable, ReadsInsertID: true}},
		{"SET @@transaction_isolation=@a", Statement{Kind: KindSetTransaction, Pin: PinUserVariable}},
	})
}
