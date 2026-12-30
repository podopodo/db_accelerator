package sqlscan

import (
	"strings"
	"testing"
)

const (
	benchSelect = "SELECT `u`.`id`, `u`.`name`, `u`.`email`, `o`.`total` FROM `users` AS `u` INNER JOIN `orders` AS `o` ON `o`.`user_id` = `u`.`id` " +
		"WHERE `u`.`email` = 'a@b.com' AND `o`.`status` IN (1, 2, 3) LIMIT 10"
	benchInsert = "INSERT INTO orders (user_id, status, total, note, created_at, updated_at) VALUES " +
		"(42, 1, 19.99, 'it\\'s urgent', '2024-01-01 00:00:00', NOW()), (43, 2, 5.00, 'none', '2024-01-01 00:00:00', NOW())"
)

// tags: sql_scan
func TestPlainStatementsDoNotAllocate(t *testing.T) {
	for _, query := range []string{
		benchSelect, benchInsert, "SELECT LAST_INSERT_ID()", "COMMIT", "UPDATE t SET a=? WHERE id=?", "SELECT /*!40001 SQL_NO_CACHE */ * FROM t",
		"SELECT 1; SELECT 2",
	} {
		for _, options := range []Options{mysql, mariadb} {
			if allocations := testing.AllocsPerRun(200, func() { Scan(query, options) }); allocations != 0 {
				t.Errorf("Scan %q: %v allocations", query, allocations)
			}
		}
	}
}

// tags: sql_scan
func benchmarkScan(b *testing.B, query string) {
	b.SetBytes(int64(len(query)))
	b.ReportAllocs()
	for range b.N {
		Scan(query, mysql)
	}
}

// tags: sql_scan
func BenchmarkScanSelect(b *testing.B) { benchmarkScan(b, benchSelect) }

// tags: sql_scan
func BenchmarkScanInsert(b *testing.B) { benchmarkScan(b, benchInsert) }

// tags: sql_scan
func BenchmarkScanSet(b *testing.B) {
	benchmarkScan(b, "set names 'utf8mb4' collate 'utf8mb4_unicode_ci', SESSION sql_mode='A,B', SESSION time_zone='+06:00'")
}

// tags: sql_scan
func BenchmarkScanLargeInsert(b *testing.B) {
	benchmarkScan(b, "INSERT INTO t VALUES "+strings.Repeat("(1,'some row text',2.5),", 1<<20)+"(1,'x',2)")
}
