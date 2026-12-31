package pool

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeLink struct {
	broken  atomic.Bool
	closed  atomic.Bool
	pings   atomic.Int64
	pingErr error
	users   atomic.Int64
	open    *atomic.Int64
}

// tags: connection_pool
func (l *fakeLink) Broken() bool { return l.broken.Load() }

// tags: connection_pool
func (l *fakeLink) Close() error {
	if l.closed.CompareAndSwap(false, true) {
		l.open.Add(-1)
	}
	return nil
}

// tags: connection_pool
func (l *fakeLink) Quit() { _ = l.Close() }

// tags: connection_pool
func (l *fakeLink) Ping(context.Context) error {
	l.pings.Add(1)
	return l.pingErr
}

type fakeDatabase struct {
	open  atomic.Int64
	peak  atomic.Int64
	dials atomic.Int64
	fail  atomic.Pointer[error]
}

// tags: connection_pool
func (d *fakeDatabase) dial(context.Context, bool) (*fakeLink, error) {
	d.dials.Add(1)
	if failure := d.fail.Load(); failure != nil {
		return nil, *failure
	}
	current := d.open.Add(1)
	for {
		peak := d.peak.Load()
		if current <= peak || d.peak.CompareAndSwap(peak, current) {
			break
		}
	}
	return &fakeLink{open: &d.open}, nil
}

// tags: connection_pool
func newTestPool(t *testing.T, config Config) (*Pool[*fakeLink], *fakeDatabase) {
	t.Helper()
	database := &fakeDatabase{}
	pool, err := New(config, database.dial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, database
}

// tags: connection_pool
func mustAcquire(t *testing.T, pool *Pool[*fakeLink], want Want[*fakeLink]) *Conn[*fakeLink] {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := pool.Acquire(ctx, want)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	return conn
}

// tags: connection_pool
func waitForWaiting(t *testing.T, pool *Pool[*fakeLink], count int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for pool.Stats().Waiting != count {
		if time.Now().After(deadline) {
			t.Fatalf("waiting = %d want %d", pool.Stats().Waiting, count)
		}
		time.Sleep(time.Millisecond)
	}
}

// tags: connection_pool
func TestReusePrefersOwnThenMatchingProfile(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 3})
	first := mustAcquire(t, pool, Want[*fakeLink]{})
	second := mustAcquire(t, pool, Want[*fakeLink]{})
	third := mustAcquire(t, pool, Want[*fakeLink]{})
	first.Profile, second.Profile, third.Profile = "a", "b", "c"
	pool.Release(first)
	pool.Release(second)
	pool.Release(third)

	got := mustAcquire(t, pool, Want[*fakeLink]{Profile: "a"})
	if got != first {
		t.Fatal("matching profile was not preferred")
	}
	pool.Release(got)
	got = mustAcquire(t, pool, Want[*fakeLink]{Profile: "a", Prefer: second})
	if got != second {
		t.Fatal("client's previous connection was not preferred")
	}
	pool.Release(got)
	got = mustAcquire(t, pool, Want[*fakeLink]{Profile: "none"})
	if got != second {
		t.Fatal("most recently used connection was not chosen as fallback")
	}
	pool.Release(got)
	if database.dials.Load() != 3 {
		t.Fatalf("dials = %d", database.dials.Load())
	}
}

// tags: connection_pool, admission
func TestWaitersAreServedInOrder(t *testing.T) {
	pool, _ := newTestPool(t, Config{MaxOpen: 1, MaxWaiting: 10})
	held := mustAcquire(t, pool, Want[*fakeLink]{})
	order := make(chan int, 5)
	for index := 0; index < 5; index++ {
		go func() {
			conn, err := pool.Acquire(context.Background(), Want[*fakeLink]{})
			if err != nil {
				t.Error(err)
				return
			}
			order <- index
			pool.Release(conn)
		}()
		waitForWaiting(t, pool, index+1)
	}
	pool.Release(held)
	for want := 0; want < 5; want++ {
		if got := <-order; got != want {
			t.Fatalf("served %d want %d", got, want)
		}
	}
}

// tags: connection_pool, admission
func TestQueueLimitsRejectImmediately(t *testing.T) {
	pool, _ := newTestPool(t, Config{MaxOpen: 1, MaxWaiting: 1, MaxWaitingBytes: 10})
	held := mustAcquire(t, pool, Want[*fakeLink]{})
	if _, err := pool.Acquire(context.Background(), Want[*fakeLink]{Bytes: 11}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("oversized request: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := pool.Acquire(ctx, Want[*fakeLink]{Bytes: 10})
		done <- err
	}()
	waitForWaiting(t, pool, 1)
	if _, err := pool.Acquire(context.Background(), Want[*fakeLink]{}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("second waiter: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, ErrWaitTimeout) || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: %v", err)
	}
	if stats := pool.Stats(); stats.Waiting != 0 || stats.WaitingBytes != 0 || stats.QueueRejected != 2 || stats.WaitTimeouts != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	pool.Release(held)
}

// tags: connection_pool, failure_recovery
func TestDiscardedSlotGoesToWaiter(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 1, MaxWaiting: 1})
	held := mustAcquire(t, pool, Want[*fakeLink]{})
	got := make(chan *Conn[*fakeLink], 1)
	go func() {
		conn, err := pool.Acquire(context.Background(), Want[*fakeLink]{})
		if err != nil {
			t.Error(err)
		}
		got <- conn
	}()
	waitForWaiting(t, pool, 1)
	held.Link.broken.Store(true)
	pool.Release(held)
	conn := <-got
	if conn == held || !held.Link.closed.Load() {
		t.Fatal("broken connection was reused or left open")
	}
	pool.Release(conn)
	if database.peak.Load() > 2 || pool.Stats().Open != 1 {
		t.Fatalf("peak=%d stats=%+v", database.peak.Load(), pool.Stats())
	}
}

// tags: connection_pool
func TestFoundRowsModesNeverMix(t *testing.T) {
	pool, _ := newTestPool(t, Config{MaxOpen: 1, MaxWaiting: 1})
	plain := mustAcquire(t, pool, Want[*fakeLink]{})
	pool.Release(plain)
	found := mustAcquire(t, pool, Want[*fakeLink]{FoundRows: true})
	if found == plain || !found.FoundRows || !plain.Link.closed.Load() {
		t.Fatal("connection was shared across FOUND_ROWS modes")
	}
	got := make(chan *Conn[*fakeLink], 1)
	go func() {
		conn, err := pool.Acquire(context.Background(), Want[*fakeLink]{})
		if err != nil {
			t.Error(err)
		}
		got <- conn
	}()
	waitForWaiting(t, pool, 1)
	pool.Release(found)
	if conn := <-got; conn == found || conn.FoundRows {
		t.Fatal("waiter received an incompatible connection")
	} else {
		pool.Release(conn)
	}
}

// tags: connection_pool, failure_recovery
func TestIdleConnectionIsValidatedAndReplaced(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 1, ValidateAfter: time.Nanosecond})
	conn := mustAcquire(t, pool, Want[*fakeLink]{})
	pool.Release(conn)
	time.Sleep(time.Millisecond)
	again := mustAcquire(t, pool, Want[*fakeLink]{})
	if again != conn || conn.Link.pings.Load() != 1 {
		t.Fatal("healthy idle connection was not pinged and reused")
	}
	conn.Link.pingErr = errors.New("gone")
	pool.Release(again)
	time.Sleep(time.Millisecond)
	replaced := mustAcquire(t, pool, Want[*fakeLink]{})
	if replaced == conn || !conn.Link.closed.Load() || database.open.Load() != 1 {
		t.Fatal("dead idle connection was not replaced")
	}
	pool.Release(replaced)
	if stats := pool.Stats(); stats.Open != 1 || stats.InUse != 0 || stats.Idle != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

// tags: connection_pool, failure_recovery
func TestDialFailureBacksOffAndRecovers(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 2, DialBackoff: 50 * time.Millisecond})
	failure := errors.New("database is down")
	database.fail.Store(&failure)
	for attempt := 0; attempt < 20; attempt++ {
		if _, err := pool.Acquire(context.Background(), Want[*fakeLink]{}); !errors.Is(err, failure) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if dials := database.dials.Load(); dials != 1 {
		t.Fatalf("dial storm: %d dials", dials)
	}
	database.fail.Store(nil)
	time.Sleep(60 * time.Millisecond)
	pool.Release(mustAcquire(t, pool, Want[*fakeLink]{}))
	if stats := pool.Stats(); stats.Open != 1 || stats.InUse != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

// tags: connection_pool
func TestJanitorClosesIdleConnections(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 4, IdleTimeout: 20 * time.Millisecond})
	var held []*Conn[*fakeLink]
	for index := 0; index < 4; index++ {
		held = append(held, mustAcquire(t, pool, Want[*fakeLink]{}))
	}
	for _, conn := range held {
		pool.Release(conn)
	}
	deadline := time.Now().Add(2 * time.Second)
	for database.open.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("idle connections still open: %d", database.open.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if stats := pool.Stats(); stats.Open != 0 || stats.Idle != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

// tags: connection_pool, failure_recovery
func TestDoubleReturnIsHarmless(t *testing.T) {
	pool, _ := newTestPool(t, Config{MaxOpen: 2})
	conn := mustAcquire(t, pool, Want[*fakeLink]{})
	pool.Release(conn)
	pool.Release(conn)
	pool.Discard(conn)
	if stats := pool.Stats(); stats.Open != 1 || stats.InUse != 0 || stats.Idle != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

// tags: connection_pool, server_shutdown
func TestCloseRejectsWaitersAndClosesReturnedConnections(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 1, MaxWaiting: 1})
	held := mustAcquire(t, pool, Want[*fakeLink]{})
	done := make(chan error, 1)
	go func() {
		_, err := pool.Acquire(context.Background(), Want[*fakeLink]{})
		done <- err
	}()
	waitForWaiting(t, pool, 1)
	pool.Close()
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("waiter: %v", err)
	}
	pool.Release(held)
	if _, err := pool.Acquire(context.Background(), Want[*fakeLink]{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("acquire after close: %v", err)
	}
	if database.open.Load() != 0 || pool.Stats().Open != 0 {
		t.Fatalf("open=%d stats=%+v", database.open.Load(), pool.Stats())
	}
}

// Random load must never share a connection, exceed the limit, or leak a slot.
// tags: connection_pool, admission
func TestInvariantsUnderRandomLoad(t *testing.T) {
	const limit = 4
	pool, database := newTestPool(t, Config{
		MaxOpen: limit, MaxWaiting: 1000, MaxWaitingBytes: 1 << 20,
		IdleTimeout: 5 * time.Millisecond, MaxLifetime: 20 * time.Millisecond, ValidateAfter: time.Millisecond,
	})
	var leases atomic.Int64
	var group sync.WaitGroup
	for worker := 0; worker < 64; worker++ {
		group.Add(1)
		go func() {
			defer group.Done()
			random := rand.New(rand.NewSource(int64(worker)))
			var last *Conn[*fakeLink]
			for step := 0; step < 200; step++ {
				timeout := time.Second
				if random.Intn(10) == 0 {
					timeout = time.Duration(random.Intn(200)) * time.Microsecond
				}
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				conn, err := pool.Acquire(ctx, Want[*fakeLink]{FoundRows: random.Intn(4) == 0, Prefer: last, Bytes: 10})
				cancel()
				if err != nil {
					continue
				}
				if current := leases.Add(1); current > limit {
					t.Errorf("%d concurrent leases", current)
				}
				if conn.Link.users.Add(1) != 1 {
					t.Error("connection leased twice")
				}
				if random.Intn(20) == 0 {
					time.Sleep(time.Duration(random.Intn(300)) * time.Microsecond)
				}
				conn.Link.users.Add(-1)
				leases.Add(-1)
				last = conn
				switch random.Intn(20) {
				case 0:
					pool.Discard(conn)
				case 1:
					conn.Link.broken.Store(true)
					pool.Release(conn)
				default:
					pool.Release(conn)
				}
			}
		}()
	}
	group.Wait()
	if stats := pool.Stats(); stats.InUse != 0 || stats.Waiting != 0 || stats.WaitingBytes != 0 || stats.Open != stats.Idle {
		t.Fatalf("leaked state: %+v", stats)
	}
	pool.Close()
	if database.open.Load() != 0 {
		t.Fatalf("%d connections leaked", database.open.Load())
	}
}

// tags: connection_pool
func BenchmarkAcquireRelease(b *testing.B) {
	database := &fakeDatabase{}
	pool, err := New(Config{MaxOpen: 8, MaxWaiting: 1000}, database.dial)
	if err != nil {
		b.Fatal(err)
	}
	defer pool.Close()
	b.ReportAllocs()
	b.RunParallel(func(loop *testing.PB) {
		for loop.Next() {
			conn, err := pool.Acquire(context.Background(), Want[*fakeLink]{})
			if err != nil {
				b.Error(err)
				return
			}
			pool.Release(conn)
		}
	})
}

// tags: connection_pool, metrics
func TestPeaksIncludeLeasesBetweenSamples(t *testing.T) {
	pool, _ := newTestPool(t, Config{MaxOpen: 3, MaxWaiting: 5, MaxWaitingBytes: 100})
	first, second := mustAcquire(t, pool, Want[*fakeLink]{}), mustAcquire(t, pool, Want[*fakeLink]{})
	pool.Release(second)
	if inUse, waiting := pool.Peaks(); inUse != 2 || waiting != 0 {
		t.Fatalf("peaks = %d in use, %d waiting", inUse, waiting)
	}
	if inUse, _ := pool.Peaks(); inUse != 1 {
		t.Fatalf("the next interval starts at %d, want the current level 1", inUse)
	}
	pool.Release(first)
}

// tags: connection_pool, failure_recovery
func TestShortOutageOnlyDelaysRequests(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 4, MaxWaiting: 20, MaxWaitingBytes: 100, DialBackoff: 20 * time.Millisecond, RideOut: 10 * time.Second})
	failure := errors.New("database restarts")
	database.fail.Store(&failure)
	var requests sync.WaitGroup
	for range 12 {
		requests.Add(1)
		go func() {
			defer requests.Done()
			conn, err := pool.Acquire(context.Background(), Want[*fakeLink]{})
			if err != nil {
				t.Errorf("a request failed during a short outage: %v", err)
				return
			}
			pool.Release(conn)
		}()
	}
	time.Sleep(150 * time.Millisecond)
	if dials := database.dials.Load(); dials > 12 {
		t.Errorf("dial storm: %d dials in 150 ms", dials)
	}
	database.fail.Store(nil)
	requests.Wait()
	if stats := pool.Stats(); stats.InUse != 0 || stats.Waiting != 0 {
		t.Fatalf("stats = %+v", stats)
	}
}

// tags: connection_pool, failure_recovery
func TestLongOutageFailsRequestsAtOnce(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 1, MaxWaiting: 20, MaxWaitingBytes: 100, DialBackoff: 20 * time.Millisecond, RideOut: 100 * time.Millisecond})
	failure := errors.New("database is down")
	database.fail.Store(&failure)
	for attempt, limit := range []time.Duration{2 * time.Second, 50 * time.Millisecond, 50 * time.Millisecond} {
		started := time.Now()
		if _, err := pool.Acquire(context.Background(), Want[*fakeLink]{}); !errors.Is(err, failure) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		if took := time.Since(started); took > limit {
			t.Fatalf("attempt %d took %s", attempt, took)
		}
	}
	// A request that gives up leaves no slot behind, and closing ends a wait.
	patient, _ := newTestPool(t, Config{MaxOpen: 1, MaxWaiting: 20, MaxWaitingBytes: 100, DialBackoff: time.Second, RideOut: time.Hour})
	patient.dial = func(context.Context, bool) (*fakeLink, error) { return nil, failure }
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := patient.Acquire(ctx, Want[*fakeLink]{}); !errors.Is(err, failure) {
		t.Fatalf("after giving up: %v", err)
	}
	if stats := patient.Stats(); stats.Open != 0 || stats.InUse != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	time.AfterFunc(50*time.Millisecond, patient.Close)
	if _, err := patient.Acquire(context.Background(), Want[*fakeLink]{}); err == nil {
		t.Fatal("a closed pool handed out a connection")
	}
}

// tags: connection_pool, failure_recovery
func TestOneBrokenConnectionPutsTheIdleOnesInDoubt(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 3, ValidateAfter: time.Hour})
	var conns []*Conn[*fakeLink]
	for range 3 {
		conns = append(conns, mustAcquire(t, pool, Want[*fakeLink]{}))
	}
	pool.Release(conns[0])
	pool.Release(conns[1])
	conns[0].Link.pingErr, conns[1].Link.pingErr = errors.New("gone"), errors.New("gone")
	conns[2].Link.broken.Store(true)
	pool.Discard(conns[2])
	for range 2 {
		conn := mustAcquire(t, pool, Want[*fakeLink]{})
		if conn == conns[0] || conn == conns[1] {
			t.Fatal("a dead connection was handed out")
		}
		time.Sleep(time.Millisecond)
		pool.Release(conn)
		if again := mustAcquire(t, pool, Want[*fakeLink]{Prefer: conn}); again != conn || conn.Link.pings.Load() != 0 {
			t.Fatal("a connection opened after the failure is still in doubt")
		}
	}
	if dials := database.dials.Load(); dials != 5 {
		t.Fatalf("%d dials, want 5", dials)
	}
}

// tags: connection_pool, failure_recovery
func TestRequestsShareOpenConnectionsWhenTheDatabaseIsFull(t *testing.T) {
	full := errors.New("too many connections")
	pool, database := newTestPool(t, Config{MaxOpen: 10, MaxWaiting: 100, MaxWaitingBytes: 100, DialBackoff: 20 * time.Millisecond, RideOut: 50 * time.Millisecond,
		Full: func(err error) bool { return errors.Is(err, full) }})
	first, second := mustAcquire(t, pool, Want[*fakeLink]{}), mustAcquire(t, pool, Want[*fakeLink]{})
	database.fail.Store(&full)
	var requests sync.WaitGroup
	for range 60 {
		requests.Add(1)
		go func() {
			defer requests.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := pool.Acquire(ctx, Want[*fakeLink]{})
			if err != nil {
				t.Errorf("a request failed although connections were released: %v", err)
				return
			}
			time.Sleep(time.Millisecond)
			pool.Release(conn)
		}()
	}
	time.Sleep(200 * time.Millisecond) // longer than RideOut
	pool.Release(first)
	pool.Release(second)
	requests.Wait()
	stats := pool.Stats()
	if stats.InUse != 0 || stats.Open != 2 || stats.Waiting != 0 || database.dials.Load() > 60 {
		t.Fatalf("stats = %+v, %d dials", stats, database.dials.Load())
	}
	if pool.opening != 0 || pool.stalled.Len() != 0 {
		t.Fatalf("%d slots are still opening, %d requests stalled", pool.opening, pool.stalled.Len())
	}
	// Without an open connection nobody can hand one over.
	alone, _ := newTestPool(t, Config{MaxOpen: 10, DialBackoff: 20 * time.Millisecond, RideOut: 50 * time.Millisecond, Full: func(error) bool { return true }})
	alone.dial = func(context.Context, bool) (*fakeLink, error) { return nil, full }
	started := time.Now()
	if _, err := alone.Acquire(context.Background(), Want[*fakeLink]{}); !errors.Is(err, full) || time.Since(started) > time.Second {
		t.Fatalf("after %s: %v", time.Since(started), err)
	}
}

// tags: connection_pool
func TestTakeReturnsOnlyWhatCanBeUsedAtOnce(t *testing.T) {
	pool, database := newTestPool(t, Config{MaxOpen: 2, MaxWaiting: 1, MaxLifetime: time.Hour, ValidateAfter: time.Minute})
	now := time.Now()
	pool.now = func() time.Time { return now }
	want := Want[*fakeLink]{}
	if pool.Take(want) != nil || database.dials.Load() != 0 {
		t.Fatal("an empty pool gave a connection or opened one")
	}
	first, second := mustAcquire(t, pool, want), mustAcquire(t, pool, want)
	if pool.Spare() {
		t.Fatal("room is reported while every connection is leased")
	}
	pool.Release(first)
	pool.Release(second)
	if !pool.Spare() {
		t.Fatal("no room is reported while connections are idle")
	}
	if got := pool.Take(Want[*fakeLink]{Prefer: first}); got != first || pool.Stats().InUse != 1 {
		t.Fatalf("got %p want %p, %+v", got, first, pool.Stats())
	}
	if pool.Take(Want[*fakeLink]{FoundRows: true}) != nil {
		t.Fatal("got a connection with the wrong FOUND_ROWS mode")
	}
	pool.Release(first)

	now = now.Add(2 * time.Minute) // idle for long: Acquire has to check it
	if pool.Take(want) != nil {
		t.Fatal("got a connection that must be checked first")
	}
	checked := mustAcquire(t, pool, want)
	pool.Release(checked)
	if got := pool.Take(want); got != checked {
		t.Fatal("a connection just used was not given")
	}
	pool.Release(checked)
	now = now.Add(time.Hour)
	if pool.Take(want) != nil {
		t.Fatal("got a connection past its lifetime")
	}

	// A connection released while somebody waits belongs to the one who waits.
	first, second = mustAcquire(t, pool, want), mustAcquire(t, pool, want)
	granted := make(chan *Conn[*fakeLink], 1)
	go func() {
		conn, _ := pool.Acquire(context.Background(), want)
		granted <- conn
	}()
	waitForWaiting(t, pool, 1)
	if pool.Spare() || pool.Take(want) != nil {
		t.Fatal("overtook a waiting request")
	}
	pool.Release(first)
	pool.Release(<-granted)
	pool.Release(second)
	pool.Close()
	if pool.Take(want) != nil {
		t.Fatal("a closed pool gave a connection")
	}
}
