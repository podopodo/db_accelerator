package sqlscan

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// tags: sql_scan
func FuzzScan(f *testing.F) {
	for _, query := range []string{
		"SELECT id FROM users WHERE email='a@b.com'", "SELECT GET_LOCK ('job',0)", "/*!50000 CREATE TEMPORARY TABLE x AS */ SELECT 42",
		"SET NAMES utf8mb4 COLLATE utf8mb4_bin, SESSION sql_mode='A,B', @@time_zone='+06:00'", "SET character_set_results = NULL, autocommit=OFF",
		"SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED, READ ONLY", "SET `transaction`=1, x=-1.5e3, y=`a b`, z=\"q\"",
		"CREATE DEFINER=`a`@`b` PROCEDURE p() BEGIN IF a THEN SELECT 1; END IF; END; SELECT 1", "WITH c AS (SELECT 1) UPDATE t SET a=?",
		"SELECT 1 /*!50000 , '*/ x' */ /*M!100100 @a */ /*! ; */ -- \n # \n \\ \xa0 @@session.identity", "USE `a``b`",
	} {
		f.Add(query, uint8(0))
		f.Add(query, uint8(7))
	}
	f.Fuzz(func(t *testing.T, query string, flags uint8) {
		options := Options{NoBackslashEscapes: flags&1 != 0, ANSIQuotes: flags&2 != 0, MariaDB: flags&4 != 0}
		started := time.Now()
		statement := Scan(query, options)
		if elapsed := time.Since(started); elapsed > 200*time.Millisecond+time.Duration(len(query))*2*time.Microsecond {
			t.Fatalf("%d bytes took %v", len(query), elapsed)
		}
		if (statement.Kind == KindRefused) != (statement.Refusal != "") || (statement.Kind == KindRefused) != (statement.Message != "") {
			t.Fatalf("inconsistent refusal: %+v", statement)
		}
		if statement.Kind == KindRefused && !reflect.DeepEqual(statement, refusal(statement.Refusal, statement.Message)) {
			t.Fatalf("a refusal says more than its reason: %+v", statement)
		}
		if len(statement.Settings) != 0 && (statement.Kind != KindSet || statement.Pin != PinNone) {
			t.Fatalf("settings on the wrong statement: %+v", statement)
		}
		if statement.Kind == KindSet && statement.Pin == PinNone && len(statement.Settings) == 0 {
			t.Fatalf("SET without pin or settings: %+v", statement)
		}
		for _, setting := range statement.Settings {
			again := Scan("SET "+setting.SQL, options)
			if again.Kind != KindSet || again.Pin != PinNone || len(again.Settings) != 1 || again.Settings[0] != setting {
				t.Fatalf("%+v scans as %+v", setting, again)
			}
		}
	})
}

// tags: sql_scan
// TestLinearTime feeds patterns that make naive scanners quadratic. Growing the
// input eight times may not cost much more than eight times.
func TestLinearTime(t *testing.T) {
	for _, test := range []struct{ prefix, pattern string }{
		{"SELECT ", "'a''b\\'c', "}, {"SELECT ", "/*!50000 ,1 */ "}, {"SELECT 1", "/* "}, {"SELECT 1", "/*!99999 /* "}, {"SELECT ", "a."},
		{"SELECT ", "("}, {"SELECT ", "`x``"}, {"SET a=1", ",@a=1"}, {"SET a=1", ",a=1"}, {"SELECT 1", "-- \n"}, {"SELECT ", "\xa0a"},
		{"SELECT ", "1e"}, {"SELECT ", "/*!50000 '*/"}, {"WITH ", "a AS (SELECT 1), "}, {"CREATE PROCEDURE p() ", "BEGIN ; "},
	} {
		small, large := test.prefix+strings.Repeat(test.pattern, 1<<14), test.prefix+strings.Repeat(test.pattern, 1<<17)
		fastest := func(query string) time.Duration {
			best := time.Hour
			for range 5 {
				started := time.Now()
				Scan(query, mariadb)
				best = min(best, time.Since(started))
			}
			return best
		}
		if before, after := fastest(small), fastest(large); after > 40*max(before, time.Millisecond) {
			t.Errorf("%q: %v grew to %v", test.pattern, before, after)
		}
	}
}
