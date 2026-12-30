package sqlscan

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// tags: sql_scan, slow_queries
func TestDigest(t *testing.T) {
	for _, test := range []struct{ query, want string }{
		{"SELECT 1", "SELECT ?"},
		{"  select *\n\tfrom `users`  where id = 42 ; ", "select * from `users` where id = ?"},
		{"SELECT a.b, c FROM t WHERE x='it''s' AND y=\"q\"", "SELECT a.b, c FROM t WHERE x=? AND y=?"},
		{"SELECT * FROM t WHERE id IN (1,2, 3)", "SELECT * FROM t WHERE id IN (?, ...)"},
		{"SELECT * FROM t WHERE id IN (?, ?, ?)", "SELECT * FROM t WHERE id IN (?, ...)"},
		{"SELECT * FROM t WHERE id IN (7)", "SELECT * FROM t WHERE id IN (?)"},
		{"INSERT INTO t (a,b) VALUES (1,'x'),(2,NULL), (-3,'z')", "INSERT INTO t (a, b) VALUES (?, ...), ..."},
		{"INSERT INTO t VALUES (1),(2),(3)", "INSERT INTO t VALUES (?), ..."},
		{"INSERT INTO t VALUES (1,NOW()),(2,NOW()),(3,NOW())", "INSERT INTO t VALUES (?, NOW()), ..."},
		{"SELECT * FROM t WHERE a IS NOT NULL AND b = NULL", "SELECT * FROM t WHERE a IS NOT NULL AND b = ?"},
		{"SELECT a-1, b - -2 FROM t LIMIT 10, 20", "SELECT a-?, b - -? FROM t LIMIT ?, ..."},
		{"SELECT /* user 7 */ x'41', 0xFF, 0b01, _utf8'z' -- secret\n FROM t", "SELECT x?, ..., _utf8? FROM t"},
		{"SELECT * FROM 2fa_codes", "SELECT * FROM 2fa_codes"},
		{"CREATE USER u IDENTIFIED BY 'secret'", "CREATE USER u IDENTIFIED BY ?"},
		{"SELECT 'unterminated secret", "SELECT ? ..."},
		{"", ""},
		{"/* only */", ""},
	} {
		if got := Digest(test.query, Options{}); got != test.want {
			t.Errorf("Digest(%q)\n got %q\nwant %q", test.query, got, test.want)
		}
	}
	if got := Digest(`SELECT "name" FROM t WHERE a='\' OR b='x'`, Options{ANSIQuotes: true, NoBackslashEscapes: true}); got != `SELECT "name" FROM t WHERE a=? OR b=?` {
		t.Errorf("sql_mode is ignored: %q", got)
	}
}

// tags: sql_scan, slow_queries
func TestDigestIsTheSameForAnyNumberOfRows(t *testing.T) {
	want := "INSERT INTO t VALUES (?, ...), ..."
	for _, rows := range []int{2, 3, 500, 50_000} {
		query := "INSERT INTO t VALUES " + strings.Repeat("(1,'abc',NULL),", rows-1) + "(1,'abc',NULL)"
		if got := Digest(query, Options{}); got != want {
			t.Errorf("%d rows: %q", rows, got)
		}
	}
	long := Digest("SELECT "+strings.Repeat("columné, ", 1000)+"1", Options{})
	if len(long) > maxDigestBytes+len(more) || !utf8.ValidString(long) || !strings.HasSuffix(long, " ...") {
		t.Errorf("long digest: %d bytes, ends with %q", len(long), long[len(long)-20:])
	}
}

// Digests are shown in the console, so a value must never reach one.
// tags: sql_scan, slow_queries
func FuzzDigestHidesValues(f *testing.F) {
	for _, seed := range []string{"SELECT %", "INSERT INTO t VALUES (%, -%), (%)", "a.%b", "SELECT /*!50000 % */", "x%", "(((%", "'\\'%", "\"%\""} {
		f.Add(seed, false, false)
	}
	f.Fuzz(func(t *testing.T, template string, ansi, backslash bool) {
		if strings.Contains(template, "s3cret") {
			return
		}
		options := Options{ANSIQuotes: ansi, NoBackslashEscapes: backslash}
		// Only values that the scanner itself sees as a string are values.
		query := strings.ReplaceAll(template, "%", "'s3cret'")
		visible := false
		s := scanner{query: query, options: options, limit: everyVersion}
		for {
			current := s.next()
			if current.kind == tokenEnd {
				break
			}
			if current.kind != tokenString && current.kind != tokenMalformed && current.kind != tokenAmbiguous && strings.Contains(query[current.start:current.end], "s3cret") {
				visible = true // the template turned it into a name
			}
			if current.kind == tokenMalformed || current.kind == tokenAmbiguous {
				break
			}
		}
		if digest := Digest(query, options); !visible && strings.Contains(digest, "s3cret") {
			t.Fatalf("Digest(%q) = %q", query, digest)
		}
	})
}

// tags: sql_scan, slow_queries, performance
func BenchmarkDigest(b *testing.B) {
	query := "SELECT u.id, u.name, u.email FROM users u JOIN orders o ON o.user_id = u.id WHERE u.status = 'active' AND o.total > 100 ORDER BY o.created_at DESC LIMIT 20"
	b.ReportAllocs()
	for range b.N {
		Digest(query, Options{})
	}
}
