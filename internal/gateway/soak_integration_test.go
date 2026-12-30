package gateway

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"

	"github.com/podopodo/db_accelerator/internal/config"
)

const (
	soakClients  = 40
	soakAccounts = 20
	soakBalance  = 1000
)

// soakClient is one application that keeps connecting, working and leaving. It
// knows what the database must have kept.
type soakClient struct {
	lab       *lab
	id        int
	random    *rand.Rand
	network   net.Conn
	conn      *sql.Conn
	entry     int
	confirmed map[int]bool // committed ledger entries
	unknown   map[int]bool // the connection was lost during COMMIT
	totals    *soakTotals
}

type soakTotals struct {
	steps, sessions, losses, deadlocks, abandoned atomic.Int64

	mu     sync.Mutex
	causes map[string]int // what lost connections looked like to the client
}

// tags: soak_test
func (s *soakTotals) loss(err error) {
	s.losses.Add(1)
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.causes[err.Error()]++
}

var errSoakWrong = errors.New("wrong answer")

// TestIntegrationSoak lets many clients work while database connections are
// killed, the database disappears and clients are disconnected or leave in the
// middle of a transaction. No client may ever see the state of another one, and
// no transaction may be applied in part. DBA_TEST_SOAK sets how long it runs.
// tags: gateway_query, soak_test, failure_recovery
func TestIntegrationSoak(t *testing.T) {
	length, long := 4*time.Second, false
	if value := os.Getenv("DBA_TEST_SOAK"); value != "" {
		var err error
		if length, err = time.ParseDuration(value); err != nil {
			t.Fatal(err)
		}
		long = true
	}
	l := newLab(t, func(cfg *config.Config) { cfg.Limits.MaxUpstreamConnections = 8 })
	l.must("CREATE TABLE " + l.schema + ".accounts (id INT PRIMARY KEY, balance BIGINT NOT NULL)")
	l.must("CREATE TABLE " + l.schema + ".ledger (client INT, entry INT, PRIMARY KEY (client, entry))")
	l.must("CREATE TABLE " + l.schema + ".notes (id BIGINT AUTO_INCREMENT PRIMARY KEY, client INT, body VARCHAR(300))")
	for id := range soakAccounts {
		l.must(fmt.Sprintf("INSERT INTO %s.accounts VALUES (%d, %d)", l.schema, id, soakBalance))
	}
	goroutines, heap := soakUsage()
	totals := &soakTotals{causes: map[string]int{}}
	clients := make([]*soakClient, soakClients)
	ctx, cancel := context.WithTimeout(context.Background(), length)
	defer cancel()
	var working sync.WaitGroup
	for id := range clients {
		client := &soakClient{lab: l, id: id, random: rand.New(rand.NewSource(int64(id))), confirmed: map[int]bool{}, unknown: map[int]bool{}, totals: totals}
		clients[id] = client
		working.Add(1)
		go func() {
			defer working.Done()
			client.run(ctx)
		}()
	}
	faults := l.injectFaults(ctx)
	working.Wait()
	killed := <-faults
	t.Logf("%d sessions, %d steps, %d connections killed, %d losses seen, %d deadlocks, %d clients left inside a transaction",
		totals.sessions.Load(), totals.steps.Load(), killed, totals.losses.Load(), totals.deadlocks.Load(), totals.abandoned.Load())
	for cause, count := range totals.causes {
		t.Logf("%6d × %s", count, cause)
	}
	if totals.steps.Load() < 100 || killed == 0 {
		t.Error("the test did too little to prove anything")
	}
	eventually(t, "every client to be gone", func() bool {
		snapshot := l.service.Snapshot()
		return snapshot.Active == 0 && snapshot.DatabaseLinks == 0 && snapshot.PinnedWork == 0 && snapshot.WaitingWork == 0 && len(snapshot.HeldReasons) == 0
	})
	l.checkSoakBooks(clients)
	if long {
		endGoroutines, endHeap := soakUsage()
		t.Logf("goroutines %d -> %d, heap %d -> %d KiB", goroutines, endGoroutines, heap>>10, endHeap>>10)
		if endGoroutines > goroutines+soakClients/2 || endHeap > heap+32<<20 {
			t.Error("something is not released")
		}
	}
}

// tags: soak_test
func soakUsage() (goroutines int, heap uint64) {
	runtime.GC()
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	return runtime.NumGoroutine(), memory.HeapAlloc
}

// injectFaults breaks things until ctx ends, then reports how many database
// connections it killed.
// tags: soak_test, failure_recovery
func (l *lab) injectFaults(ctx context.Context) <-chan int {
	done := make(chan int, 1)
	go func() {
		random, killed := rand.New(rand.NewSource(1)), 0
		defer func() { done <- killed }()
		for round := 1; ; round++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			switch {
			case round%25 == 0:
				l.proxy.set(true)
				time.Sleep(50 * time.Millisecond)
				l.proxy.set(false)
			case round%5 == 0:
				if sessions := l.service.Sessions(); len(sessions) > 0 {
					l.service.Disconnect(sessions[random.Intn(len(sessions))].ID)
				}
			default:
				var id int64
				err := l.admin.QueryRow("SELECT ID FROM information_schema.PROCESSLIST WHERE DB = ? AND ID <> CONNECTION_ID() ORDER BY RAND() LIMIT 1", l.schema).Scan(&id)
				if err == nil {
					// The connection may be gone already.
					if _, err := l.admin.Exec(fmt.Sprintf("KILL %d", id)); err == nil {
						killed++
					}
				}
			}
		}
	}()
	return done
}

// tags: soak_test
func (l *lab) checkSoakBooks(clients []*soakClient) {
	l.t.Helper()
	var balance int64
	if err := l.admin.QueryRow("SELECT SUM(balance) FROM " + l.schema + ".accounts").Scan(&balance); err != nil {
		l.t.Fatal(err)
	}
	if balance != soakAccounts*soakBalance {
		l.t.Errorf("the balances sum up to %d, want %d: a transaction was applied in part", balance, soakAccounts*soakBalance)
	}
	rows, err := l.admin.Query("SELECT client, entry FROM " + l.schema + ".ledger")
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	kept := make([]int, len(clients))
	for rows.Next() {
		var id, entry int
		if err := rows.Scan(&id, &entry); err != nil {
			l.t.Fatal(err)
		}
		if client := clients[id]; client.confirmed[entry] {
			kept[id]++
		} else if !client.unknown[entry] {
			l.t.Errorf("client %d: entry %d was committed, but the client was told it failed", id, entry)
		}
	}
	if err := rows.Err(); err != nil {
		l.t.Fatal(err)
	}
	for id, client := range clients {
		if kept[id] != len(client.confirmed) {
			l.t.Errorf("client %d: %d of %d confirmed entries are missing", id, len(client.confirmed)-kept[id], len(client.confirmed))
		}
	}
}

// tags: soak_test
func (c *soakClient) run(ctx context.Context) {
	for ctx.Err() == nil {
		c.totals.sessions.Add(1)
		err := c.session(ctx)
		switch {
		case err == nil:
		case soakLoss(err):
			c.totals.loss(err)
			time.Sleep(10 * time.Millisecond)
		default:
			c.lab.t.Errorf("client %d: %v", c.id, err)
			return
		}
	}
}

// soakLoss reports whether err is a consequence of an injected fault.
// tags: soak_test
func soakLoss(err error) bool {
	var refused *driver.MySQLError
	if errors.As(err, &refused) {
		return refused.Number == 1053 || refused.Number == 1040
	}
	var broken net.Error
	return errors.Is(err, driver.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &broken) && !broken.Timeout() || errors.Is(err, sqldriver.ErrBadConn)
}

// session is one visit: connect, set the session up, work, leave.
// tags: soak_test
func (c *soakClient) session(ctx context.Context) error {
	settings := driver.NewConfig()
	settings.User, settings.Passwd = c.lab.cfg.Server.MySQLClientUser, c.lab.secrets.ClientPassword.Reveal()
	settings.Net, settings.Addr, settings.DBName = "tcp", c.lab.service.Address(), c.lab.schema
	settings.Logger = &driver.NopLogger{}
	settings.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		c.network = conn
		return conn, err
	}
	connector, err := driver.NewConnector(settings)
	if err != nil {
		return err
	}
	database := sql.OpenDB(connector)
	defer database.Close()
	if c.conn, err = database.Conn(context.Background()); err != nil {
		return err
	}
	defer c.conn.Close()
	zone := fmt.Sprintf("+%02d:00", c.id%13)
	if err := c.exec("SET time_zone = '" + zone + "'"); err != nil {
		return err
	}
	steps := []func() error{
		c.transfer, c.transfer, c.note, c.note,
		func() error { return c.expect(zone, "SELECT @@session.time_zone") },
		c.variable, c.temporaryTable, c.read,
	}
	for range 10 + c.random.Intn(40) {
		if ctx.Err() != nil {
			return nil
		}
		if err := steps[c.random.Intn(len(steps))](); err != nil {
			return err
		}
		c.totals.steps.Add(1)
	}
	if c.random.Intn(3) == 0 {
		return c.abandon()
	}
	return nil
}

// tags: soak_test
func (c *soakClient) exec(query string, values ...any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.conn.ExecContext(ctx, query, values...); err != nil {
		return fmt.Errorf("%s: %w", query, err)
	}
	return nil
}

// tags: soak_test
func (c *soakClient) expect(want, query string, values ...any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var got sql.NullString
	if err := c.conn.QueryRowContext(ctx, query, values...).Scan(&got); err != nil {
		return fmt.Errorf("%s: %w", query, err)
	}
	if got.String != want {
		return fmt.Errorf("%w to %s: %q, want %q", errSoakWrong, query, got.String, want)
	}
	return nil
}

// transfer moves money in a transaction and writes a ledger entry with it.
// tags: soak_test
func (c *soakClient) transfer() error {
	c.entry++
	entry, from, to, amount := c.entry, c.random.Intn(soakAccounts), c.random.Intn(soakAccounts), c.random.Intn(50)
	steps := []func() error{
		func() error { return c.exec("START TRANSACTION") },
		func() error { return c.exec("UPDATE accounts SET balance = balance - ? WHERE id = ?", amount, from) },
		func() error { return c.exec("INSERT INTO ledger VALUES (?, ?)", c.id, entry) },
		func() error {
			return c.exec(fmt.Sprintf("UPDATE accounts SET balance = balance + %d WHERE id = %d", amount, to))
		},
	}
	for index, step := range steps {
		err := step()
		if err == nil {
			continue
		}
		var refused *driver.MySQLError
		if errors.As(err, &refused) && refused.Number == 1213 {
			c.totals.deadlocks.Add(1)
			return c.exec("ROLLBACK")
		}
		// A careless application goes on after an error. The rest of a lost
		// transaction must not take effect.
		if index > 0 && index < len(steps)-1 && soakLoss(err) && steps[len(steps)-1]() == nil {
			return fmt.Errorf("%w: a statement ran after its transaction was lost", errSoakWrong)
		}
		return err
	}
	if err := c.exec("COMMIT"); err != nil {
		c.unknown[entry] = true
		return err
	}
	c.confirmed[entry] = true
	return nil
}

// tags: soak_test
func (c *soakClient) note() error {
	body := fmt.Sprintf("%d:%0*d", c.id, 1+c.random.Intn(200), c.random.Intn(1000))
	if err := c.exec("INSERT INTO notes (client, body) VALUES (?, ?)", c.id, body); err != nil {
		return err
	}
	return c.expect(body, "SELECT body FROM notes WHERE id = LAST_INSERT_ID() AND client = ?", c.id)
}

// tags: soak_test
func (c *soakClient) variable() error {
	if err := c.expect("", "SELECT @mine"); err != nil {
		return err
	}
	if err := c.exec(fmt.Sprintf("SET @mine = %d", c.id)); err != nil {
		return err
	}
	if err := c.expect(fmt.Sprint(c.id), "SELECT @mine"); err != nil {
		return err
	}
	return c.exec("SET @mine = NULL")
}

// tags: soak_test
func (c *soakClient) temporaryTable() error {
	for _, query := range []string{"CREATE TEMPORARY TABLE mine (id INT)", fmt.Sprintf("INSERT INTO mine VALUES (%d)", c.id)} {
		if err := c.exec(query); err != nil {
			return err
		}
	}
	if err := c.expect(fmt.Sprint(c.id), "SELECT GROUP_CONCAT(id) FROM mine"); err != nil {
		return err
	}
	return c.exec("DROP TEMPORARY TABLE mine")
}

// tags: soak_test
func (c *soakClient) read() error {
	return c.expect(fmt.Sprint(soakAccounts*soakBalance), "SELECT SUM(balance) FROM accounts")
}

// abandon drops the network connection inside a transaction, as a crashed
// application does.
// tags: soak_test, failure_recovery
func (c *soakClient) abandon() error {
	if err := c.exec("START TRANSACTION"); err != nil {
		return err
	}
	if err := c.exec("UPDATE accounts SET balance = balance - 500 WHERE id = ?", c.random.Intn(soakAccounts)); err != nil {
		var refused *driver.MySQLError
		if errors.As(err, &refused) && refused.Number == 1213 {
			return nil
		}
		return err
	}
	c.totals.abandoned.Add(1)
	return c.network.Close()
}
