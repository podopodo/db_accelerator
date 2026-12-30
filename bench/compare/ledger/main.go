// Command ledger checks whether transactions can be trusted while connections
// are killed and servers crash. Clients move money between accounts and remember
// what they were told. Afterwards the database must agree with every client.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	accounts = 50
	start    = 10000
)

type report struct {
	Confirmed         int64    `json:"confirmed"`          // COMMIT was answered with success
	RolledBack        int64    `json:"rolled_back"`        // by the client on purpose
	Deadlocks         int64    `json:"deadlocks"`          // rolled back by the database
	Failed            int64    `json:"failed"`             // an error before COMMIT
	Unknown           int64    `json:"unknown"`            // the connection was lost during COMMIT
	UnknownKept       int64    `json:"unknown_kept"`       // of those, found in the database
	Reads             int64    `json:"reads"`              // sums over all accounts by other clients
	ConnectionsKilled int64    `json:"connections_killed"` // by this program
	Wrong             []string `json:"wrong"`
}

type book struct {
	mu     sync.Mutex
	told   map[int64]string // what the client of a transfer was told
	counts report
	last   atomic.Int64
}

// tags: benchmark_transactions
func main() {
	address := flag.String("address", "db:3306", "where the clients connect")
	database := flag.String("database", "db:3306", "the database itself, for the check at the end")
	clients := flag.Int("clients", 100, "clients that move money")
	length := flag.Duration("length", 40*time.Second, "how long to run")
	flag.Parse()
	result, err := run(*address, *database, *clients, *length)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	text, _ := json.Marshal(result)
	fmt.Println("RESULT", string(text))
}

// tags: benchmark_transactions
func open(address, user, password string, prepared bool) *sql.DB {
	settings := mysql.NewConfig()
	settings.Net, settings.Addr, settings.User, settings.Passwd, settings.DBName = "tcp", address, user, password, "bench"
	settings.InterpolateParams = !prepared
	settings.Timeout, settings.ReadTimeout = 5*time.Second, 30*time.Second
	settings.Logger = &mysql.NopLogger{}
	connector, err := mysql.NewConnector(settings)
	if err != nil {
		panic(err)
	}
	return sql.OpenDB(connector)
}

// tags: benchmark_transactions
func run(address, database string, clients int, length time.Duration) (report, error) {
	admin := open(database, "root", os.Getenv("ROOT_PASSWORD"), false)
	defer admin.Close()
	for _, query := range []string{
		"DROP TABLE IF EXISTS ledger, accounts",
		"CREATE TABLE accounts (id INT PRIMARY KEY, balance BIGINT NOT NULL) ENGINE=InnoDB",
		"CREATE TABLE ledger (id BIGINT PRIMARY KEY, source INT NOT NULL, target INT NOT NULL, amount INT NOT NULL) ENGINE=InnoDB",
	} {
		if _, err := admin.Exec(query); err != nil {
			return report{}, err
		}
	}
	for id := range accounts {
		if _, err := admin.Exec("INSERT INTO accounts VALUES (?, ?)", id, start); err != nil {
			return report{}, err
		}
	}
	b := &book{told: map[int64]string{}, counts: report{Wrong: []string{}}}
	ctx, cancel := context.WithTimeout(context.Background(), length)
	defer cancel()
	var working sync.WaitGroup
	for id := range clients + clients/10 {
		working.Add(1)
		go func() {
			defer working.Done()
			db := open(address, "bench", os.Getenv("PASSWORD"), id%2 == 0)
			defer db.Close()
			db.SetMaxOpenConns(1)
			random := rand.New(rand.NewSource(int64(id)))
			for ctx.Err() == nil {
				if id >= clients {
					b.read(db)
				} else if !b.transfer(db, random) {
					time.Sleep(50 * time.Millisecond)
				}
			}
		}()
	}
	working.Add(1)
	go func() {
		defer working.Done()
		b.killConnections(ctx, admin)
	}()
	working.Wait()
	return b.check(admin)
}

// transfer is one transaction as an application writes it: lock and read two
// rows, compute, write both and a ledger entry. It reports whether it went well.
// tags: benchmark_transactions
func (b *book) transfer(db *sql.DB, random *rand.Rand) bool {
	entry, source, target, amount := b.last.Add(1), random.Intn(accounts), random.Intn(accounts), 1+random.Intn(20)
	if source == target {
		target = (target + 1) % accounts
	}
	tx, err := db.Begin()
	if err != nil {
		return b.tell(entry, "failed", &b.counts.Failed)
	}
	for _, step := range []struct{ id, change int }{{source, -amount}, {target, amount}} {
		var balance int64
		if err = tx.QueryRow("SELECT balance FROM accounts WHERE id = ? FOR UPDATE", step.id).Scan(&balance); err == nil {
			_, err = tx.Exec("UPDATE accounts SET balance = ? WHERE id = ?", balance+int64(step.change), step.id)
		}
		if err != nil {
			break
		}
	}
	if err == nil {
		_, err = tx.Exec("INSERT INTO ledger VALUES (?, ?, ?, ?)", entry, source, target, amount)
	}
	var refused *mysql.MySQLError
	switch {
	case errors.As(err, &refused) && refused.Number == 1213:
		_ = tx.Rollback()
		b.tell(entry, "deadlock", &b.counts.Deadlocks)
		return true
	case err != nil:
		_ = tx.Rollback()
		return b.tell(entry, "failed", &b.counts.Failed)
	case random.Intn(10) == 0:
		_ = tx.Rollback()
		b.tell(entry, "rolled back", &b.counts.RolledBack)
		return true
	}
	if tx.Commit() != nil {
		return b.tell(entry, "unknown", &b.counts.Unknown)
	}
	b.tell(entry, "confirmed", &b.counts.Confirmed)
	return true
}

// tags: benchmark_transactions
func (b *book) tell(entry int64, what string, count *int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.told[entry] = what
	*count++
	return false
}

// read looks at all accounts at once. It must never see half a transfer.
// tags: benchmark_transactions
func (b *book) read(db *sql.DB) {
	var sum int64
	if db.QueryRow("SELECT SUM(balance) FROM accounts").Scan(&sum) != nil {
		time.Sleep(50 * time.Millisecond)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.counts.Reads++
	if sum != accounts*start {
		b.counts.Wrong = append(b.counts.Wrong, fmt.Sprintf("a reader saw a sum of %d", sum))
	}
}

// tags: benchmark_transactions, fault_injection
func (b *book) killConnections(ctx context.Context, admin *sql.DB) {
	for ctx.Err() == nil {
		time.Sleep(100 * time.Millisecond)
		var id int64
		if admin.QueryRow("SELECT id FROM information_schema.processlist WHERE user = 'bench' ORDER BY RAND() LIMIT 1").Scan(&id) != nil {
			continue
		}
		if _, err := admin.Exec(fmt.Sprintf("KILL %d", id)); err == nil {
			b.counts.ConnectionsKilled++
		}
	}
}

type entry struct {
	id, amount     int64
	source, target int
}

// check reads the database and compares it with what the clients were told.
// tags: benchmark_transactions
func (b *book) check(admin *sql.DB) (report, error) {
	time.Sleep(time.Second) // rollbacks of lost connections
	rows, err := admin.Query("SELECT id, source, target, amount FROM ledger")
	if err != nil {
		return b.counts, err
	}
	defer rows.Close()
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.id, &e.source, &e.target, &e.amount); err != nil {
			return b.counts, err
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return b.counts, err
	}
	balances := make([]int64, accounts)
	for id := range balances {
		if err := admin.QueryRow("SELECT balance FROM accounts WHERE id = ?", id).Scan(&balances[id]); err != nil {
			return b.counts, err
		}
	}
	b.judge(entries, balances)
	return b.counts, nil
}

// judge finds every difference between the database and the clients.
// tags: benchmark_transactions
func (b *book) judge(entries []entry, balances []int64) {
	wrong := func(format string, values ...any) {
		b.counts.Wrong = append(b.counts.Wrong, fmt.Sprintf(format, values...))
	}
	want, kept := make([]int64, len(balances)), int64(0)
	for _, e := range entries {
		want[e.source] -= e.amount
		want[e.target] += e.amount
		switch told := b.told[e.id]; told {
		case "confirmed":
			kept++
		case "unknown":
			b.counts.UnknownKept++
		default:
			wrong("transfer %d is in the database, but its client was told: %s", e.id, told)
		}
	}
	if kept != b.counts.Confirmed {
		wrong("%d of %d confirmed transfers are missing", b.counts.Confirmed-kept, b.counts.Confirmed)
	}
	for id, balance := range balances {
		if balance != start+want[id] {
			wrong("account %d has %d, but its transfers add up to %d", id, balance, start+want[id])
		}
	}
}
