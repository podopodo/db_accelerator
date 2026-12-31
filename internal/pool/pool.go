// Package pool owns the bounded set of physical database connections shared by
// all gateway clients. It decides who gets which connection and when. It never
// looks at SQL: session state is described to it as an opaque profile string.
package pool

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	ErrClosed      = errors.New("database connection pool is closed")
	ErrQueueFull   = errors.New("accelerator request queue is full")
	ErrWaitTimeout = errors.New("timed out waiting for a free database connection")
)

// Link is the physical connection behavior the pool needs.
type Link interface {
	comparable
	Broken() bool
	Close() error
	Quit()
	Ping(context.Context) error
}

// DialFunc opens one physical connection. foundRows is fixed for its lifetime
// because MySQL negotiates it during the handshake.
type DialFunc[T Link] func(ctx context.Context, foundRows bool) (T, error)

type Config struct {
	MaxOpen         int
	MaxWaiting      int
	MaxWaitingBytes int64
	IdleTimeout     time.Duration // close a connection unused for this long
	MaxLifetime     time.Duration // retire a connection after this age
	ValidateAfter   time.Duration // ping before reuse when idle longer than this
	DialBackoff     time.Duration // answer from the last dial error for this long
	RideOut         time.Duration // keep trying this long after the database went away before failing
	// Full reports a dial error that means: the database works, but accepts no
	// more connections. Requests then share the ones that are open.
	Full func(error) bool
}

// Want describes the connection a request would like.
type Want[T Link] struct {
	FoundRows bool
	Profile   string   // session settings the request needs
	Prefer    *Conn[T] // connection used last by the same client, if any
	Bytes     int64    // request bytes held in memory while waiting
}

// Conn is one leased or idle physical connection. The holder of the lease owns
// every exported field.
type Conn[T Link] struct {
	Link      T
	FoundRows bool
	Profile   string // session settings currently applied
	Attached  any    // caller-owned state that lives as long as the connection

	createdAt time.Time
	idleSince time.Time
	leased    bool
}

type grant[T Link] struct {
	conn *Conn[T] // nil means: a free slot, open your own connection
	err  error
}

type waiter[T Link] struct {
	want  Want[T]
	ready chan grant[T]
}

// Stats is a consistent snapshot of pool activity.
type Stats struct {
	MaxOpen        int
	Open           int
	InUse          int
	Idle           int
	Waiting        int
	WaitingBytes   int64
	WaitedTotal    uint64
	WaitTotal      time.Duration
	DialsTotal     uint64
	DialErrors     uint64
	DiscardedTotal uint64
	QueueRejected  uint64
	WaitTimeouts   uint64
}

type Pool[T Link] struct {
	config Config
	dial   DialFunc[T]
	now    func() time.Time

	mu           sync.Mutex
	closed       bool
	open         int
	inUse        int
	peakInUse    int // since the last call of Peaks
	peakWaiting  int
	idle         []*Conn[T] // most recently used last
	waiters      *list.List
	stalled      *list.List // waiters that hold a slot but cannot open a connection now
	opening      int        // leased slots without a connection yet
	waitingBytes int64
	lastDialErr  error
	lastDialAt   time.Time
	failingSince time.Time // first of the dial errors without a success between them
	probing      bool      // one request tries to reach a failing database
	doubtedAt    time.Time // connections idle since before this may be dead too
	stats        Stats
	stop         chan struct{}
	background   sync.WaitGroup
}

// tags: connection_pool, server_boot
func New[T Link](config Config, dial DialFunc[T]) (*Pool[T], error) {
	if config.MaxOpen <= 0 {
		return nil, errors.New("pool max open connections must be positive")
	}
	if config.MaxWaiting < 0 || config.MaxWaitingBytes < 0 {
		return nil, errors.New("pool queue limits cannot be negative")
	}
	if dial == nil {
		return nil, errors.New("pool dial function is required")
	}
	pool := &Pool[T]{
		config:  config,
		dial:    dial,
		now:     time.Now,
		waiters: list.New(),
		stalled: list.New(),
		stop:    make(chan struct{}),
	}
	if interval := janitorInterval(config); interval > 0 {
		pool.background.Add(1)
		go pool.runJanitor(interval)
	}
	return pool, nil
}

// tags: connection_pool
func janitorInterval(config Config) time.Duration {
	shortest := config.IdleTimeout
	if config.MaxLifetime > 0 && (shortest <= 0 || config.MaxLifetime < shortest) {
		shortest = config.MaxLifetime
	}
	if shortest <= 0 {
		return 0
	}
	return max(shortest/2, 10*time.Millisecond)
}

// Take leases an idle connection if there is one that can be used at once. It
// returns nil in every other case, which Acquire deals with.
// tags: connection_pool
func (p *Pool[T]) Take(want Want[T]) *Conn[T] {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.waiters.Len() > 0 {
		return nil
	}
	index := p.findIdleLocked(want)
	if index < 0 || p.expired(p.idle[index], now) || p.staleLocked(p.idle[index], now) {
		return nil
	}
	return p.leaseIdleLocked(index)
}

// Spare reports whether the next request finds a connection, or room for one,
// without the ones that are leased now.
// tags: connection_pool, admission
func (p *Pool[T]) Spare() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waiters.Len() == 0 && p.stalled.Len() == 0 && (len(p.idle) > 0 || p.open < p.config.MaxOpen)
}

// Acquire leases a connection. Requests wait first-in first-out when every
// connection is busy. The caller must hand the lease back with Release or
// Discard exactly once.
// tags: connection_pool, admission
func (p *Pool[T]) Acquire(ctx context.Context, want Want[T]) (*Conn[T], error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrWaitTimeout, err)
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	// A new request may not overtake requests that already wait.
	if p.waiters.Len() == 0 {
		if conn := p.takeIdleLocked(want); conn != nil {
			p.mu.Unlock()
			return p.validate(ctx, conn, want)
		}
		if p.open < p.config.MaxOpen {
			p.open++
			p.leaseLocked()
			p.mu.Unlock()
			return p.openSlot(ctx, want)
		}
		if victim := p.popOldestIdleLocked(); victim != nil {
			// Idle, but negotiated for the other FOUND_ROWS mode. Reuse its slot.
			p.leaseLocked()
			p.stats.DiscardedTotal++
			p.mu.Unlock()
			victim.Link.Quit()
			return p.openSlot(ctx, want)
		}
	}
	entry, err := p.enqueueLocked(want)
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return p.wait(ctx, entry, want)
}

// tags: connection_pool, admission
func (p *Pool[T]) enqueueLocked(want Want[T]) (*list.Element, error) {
	bytes := max(want.Bytes, 0)
	if p.waiters.Len() >= p.config.MaxWaiting || p.waitingBytes+bytes > p.config.MaxWaitingBytes {
		p.stats.QueueRejected++
		return nil, ErrQueueFull
	}
	p.waitingBytes += bytes
	p.stats.WaitedTotal++
	p.peakWaiting = max(p.peakWaiting, p.waiters.Len()+1)
	return p.waiters.PushBack(&waiter[T]{want: want, ready: make(chan grant[T], 1)}), nil
}

// tags: connection_pool, admission
func (p *Pool[T]) wait(ctx context.Context, entry *list.Element, want Want[T]) (*Conn[T], error) {
	waiting := entry.Value.(*waiter[T])
	started := p.now()
	var received grant[T]
	select {
	case received = <-waiting.ready:
	case <-ctx.Done():
		p.mu.Lock()
		select {
		case received = <-waiting.ready:
			// Granted while giving up. Pass the grant on instead of leaking it.
			p.stats.WaitTimeouts++
			p.mu.Unlock()
			p.returnGrant(received)
		default:
			p.removeWaiterLocked(entry)
			p.stats.WaitTimeouts++
			p.mu.Unlock()
		}
		return nil, fmt.Errorf("%w: %w", ErrWaitTimeout, ctx.Err())
	}
	p.mu.Lock()
	p.stats.WaitTotal += p.now().Sub(started)
	p.mu.Unlock()
	if received.err != nil {
		return nil, received.err
	}
	if received.conn == nil {
		return p.openSlot(ctx, want)
	}
	return received.conn, nil
}

// tags: connection_pool, admission
func (p *Pool[T]) returnGrant(received grant[T]) {
	switch {
	case received.err != nil:
	case received.conn != nil:
		p.Release(received.conn)
	default:
		p.mu.Lock()
		p.freeSlotLocked()
		p.mu.Unlock()
	}
}

// tags: connection_pool, admission
func (p *Pool[T]) removeWaiterLocked(entry *list.Element) *waiter[T] {
	waiting := p.waiters.Remove(entry).(*waiter[T])
	p.waitingBytes -= max(waiting.want.Bytes, 0)
	return waiting
}

// tags: connection_pool
func (p *Pool[T]) takeIdleLocked(want Want[T]) *Conn[T] {
	if index := p.findIdleLocked(want); index >= 0 {
		return p.leaseIdleLocked(index)
	}
	return nil
}

// findIdleLocked prefers the client's previous connection, then one that
// already has the right session settings, then the most recently used one. It
// returns -1 when no idle connection fits.
// tags: connection_pool
func (p *Pool[T]) findIdleLocked(want Want[T]) int {
	best := -1
	for index := len(p.idle) - 1; index >= 0; index-- {
		candidate := p.idle[index]
		if candidate.FoundRows != want.FoundRows {
			continue
		}
		if candidate == want.Prefer {
			best = index
			break
		}
		if best < 0 || p.idle[best].Profile != want.Profile && candidate.Profile == want.Profile {
			best = index
		}
		if want.Prefer == nil && candidate.Profile == want.Profile {
			break
		}
	}
	return best
}

// tags: connection_pool
func (p *Pool[T]) leaseIdleLocked(index int) *Conn[T] {
	conn := p.idle[index]
	p.idle = append(p.idle[:index], p.idle[index+1:]...)
	p.leaseLocked()
	conn.leased = true
	return conn
}

// tags: connection_pool
func (p *Pool[T]) popOldestIdleLocked() *Conn[T] {
	if len(p.idle) == 0 {
		return nil
	}
	conn := p.idle[0]
	p.idle = append(p.idle[:0], p.idle[1:]...)
	return conn
}

// validate checks a connection that sat idle long enough to have been closed
// by the server, a firewall, or a restart.
// tags: connection_pool, failure_recovery
func (p *Pool[T]) validate(ctx context.Context, conn *Conn[T], want Want[T]) (*Conn[T], error) {
	now := p.now()
	if p.expired(conn, now) {
		conn.Link.Quit()
	} else if !p.stale(conn, now) {
		return conn, nil
	} else if err := conn.Link.Ping(ctx); err == nil && !conn.Link.Broken() {
		return conn, nil
	} else {
		_ = conn.Link.Close()
	}
	p.mu.Lock()
	p.stats.DiscardedTotal++
	conn.leased = false
	p.mu.Unlock()
	return p.openSlot(ctx, want)
}

// tags: connection_pool, failure_recovery
func (p *Pool[T]) stale(conn *Conn[T], now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.staleLocked(conn, now)
}

// staleLocked reports whether conn must be checked before use: it was idle for
// long, or another connection broke since it was last used. A restart or
// failover closes all of them at once.
// tags: connection_pool, failure_recovery
func (p *Pool[T]) staleLocked(conn *Conn[T], now time.Time) bool {
	return !p.doubtedAt.IsZero() && !conn.idleSince.After(p.doubtedAt) ||
		p.config.ValidateAfter > 0 && now.Sub(conn.idleSince) >= p.config.ValidateAfter
}

// tags: connection_pool
func (p *Pool[T]) expired(conn *Conn[T], now time.Time) bool {
	return p.config.MaxLifetime > 0 && now.Sub(conn.createdAt) >= p.config.MaxLifetime
}

// dialRetry is the pause between attempts while an outage is still short.
const dialRetry = 50 * time.Millisecond

// openSlot opens a connection for a slot the caller already holds. Nothing was
// sent yet, so a short outage only delays the request. When it lasts longer
// than RideOut, requests fail at once until one of them gets through.
// tags: connection_pool, failure_recovery
func (p *Pool[T]) openSlot(ctx context.Context, want Want[T]) (*Conn[T], error) {
	p.mu.Lock()
	p.opening++
	p.mu.Unlock()
	for {
		p.mu.Lock()
		probe := p.lastDialErr != nil
		if probe {
			if conn := p.takeIdleLocked(want); conn != nil {
				p.giveUpSlotLocked()
				p.mu.Unlock()
				return p.validate(ctx, conn, want)
			}
			now := p.now()
			pause := p.config.DialBackoff
			if now.Sub(p.failingSince) < p.config.RideOut {
				pause = min(pause, dialRetry)
			}
			if p.probing || now.Sub(p.lastDialAt) < pause {
				if !p.patientLocked(now) || ctx.Err() != nil {
					defer p.mu.Unlock()
					p.giveUpSlotLocked()
					return nil, p.lastDialErr
				}
				entry := p.stalled.PushBack(&waiter[T]{want: want, ready: make(chan grant[T], 1)})
				p.mu.Unlock()
				if conn := p.standBy(ctx, entry, dialRetry/2); conn != nil {
					return conn, nil
				}
				continue
			}
			p.probing = true
		}
		p.stats.DialsTotal++
		p.mu.Unlock()

		link, err := p.dial(ctx, want.FoundRows)
		now := p.now()
		p.mu.Lock()
		if probe {
			p.probing = false
		}
		if err == nil {
			defer p.mu.Unlock()
			p.lastDialErr = nil
			if p.closed {
				p.giveUpSlotLocked()
				go link.Quit()
				return nil, ErrClosed
			}
			p.opening--
			return &Conn[T]{Link: link, FoundRows: want.FoundRows, createdAt: now, leased: true}, nil
		}
		p.stats.DialErrors++
		// A caller that gave up says nothing about database health.
		if ctx.Err() == nil {
			if p.lastDialErr == nil {
				p.failingSince = now
			}
			p.lastDialErr, p.lastDialAt = err, now
			if p.patientLocked(now) {
				p.mu.Unlock()
				continue
			}
		}
		p.giveUpSlotLocked()
		p.mu.Unlock()
		return nil, err
	}
}

// patientLocked reports whether a request that cannot open a connection should
// wait: during a short outage, or while others may hand theirs over.
// tags: connection_pool, failure_recovery
func (p *Pool[T]) patientLocked(now time.Time) bool {
	if p.closed {
		return false
	}
	return now.Sub(p.failingSince) < p.config.RideOut ||
		p.inUse > p.opening && p.config.Full != nil && p.config.Full(p.lastDialErr)
}

// giveUpSlotLocked returns the slot of a request that opens no connection.
// tags: connection_pool, admission
func (p *Pool[T]) giveUpSlotLocked() {
	p.opening--
	p.freeSlotLocked()
}

// standBy waits a moment for a connection that another request releases. The
// one who hands it over also gives up the slot of this request.
// tags: connection_pool, failure_recovery
func (p *Pool[T]) standBy(ctx context.Context, entry *list.Element, length time.Duration) *Conn[T] {
	ready := entry.Value.(*waiter[T]).ready
	timer := time.NewTimer(length)
	defer timer.Stop()
	select {
	case received := <-ready:
		return received.conn
	case <-timer.C:
	case <-ctx.Done():
	case <-p.stop:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case received := <-ready:
		return received.conn
	default:
		p.stalled.Remove(entry)
		return nil
	}
}

// Release returns a healthy connection. Broken or retired ones are closed.
// tags: connection_pool
func (p *Pool[T]) Release(conn *Conn[T]) {
	if conn == nil {
		return
	}
	if conn.Link.Broken() {
		p.Discard(conn)
		return
	}
	now := p.now()
	p.mu.Lock()
	if !conn.leased {
		p.mu.Unlock()
		return
	}
	if p.closed || p.expired(conn, now) {
		p.dropLocked(conn)
		p.mu.Unlock()
		conn.Link.Quit()
		return
	}
	conn.idleSince = now
	for entry := p.stalled.Front(); entry != nil; entry = entry.Next() {
		if waiting := entry.Value.(*waiter[T]); waiting.want.FoundRows == conn.FoundRows {
			p.stalled.Remove(entry)
			p.giveUpSlotLocked()
			waiting.ready <- grant[T]{conn: conn}
			p.mu.Unlock()
			return
		}
	}
	entry := p.waiters.Front()
	if entry == nil {
		conn.leased = false
		p.inUse--
		p.idle = append(p.idle, conn)
		p.mu.Unlock()
		return
	}
	waiting := p.removeWaiterLocked(entry)
	if waiting.want.FoundRows == conn.FoundRows {
		waiting.ready <- grant[T]{conn: conn}
		p.mu.Unlock()
		return
	}
	// The slot moves to the waiter, the incompatible connection does not.
	conn.leased = false
	p.stats.DiscardedTotal++
	waiting.ready <- grant[T]{}
	p.mu.Unlock()
	conn.Link.Quit()
}

// Discard closes a connection whose state is uncertain and frees its slot.
// tags: connection_pool, failure_recovery
func (p *Pool[T]) Discard(conn *Conn[T]) {
	if conn == nil {
		return
	}
	p.mu.Lock()
	if !conn.leased {
		p.mu.Unlock()
		return
	}
	if conn.Link.Broken() {
		p.doubtedAt = p.now()
	}
	p.dropLocked(conn)
	p.mu.Unlock()
	_ = conn.Link.Close()
}

// tags: connection_pool
func (p *Pool[T]) dropLocked(conn *Conn[T]) {
	conn.leased = false
	p.stats.DiscardedTotal++
	p.freeSlotLocked()
}

// freeSlotLocked gives a leased slot to the next waiter or back to the pool.
// tags: connection_pool, admission
func (p *Pool[T]) freeSlotLocked() {
	if entry := p.waiters.Front(); entry != nil && !p.closed {
		p.removeWaiterLocked(entry).ready <- grant[T]{}
		return
	}
	p.open--
	p.inUse--
}

// tags: connection_pool
func (p *Pool[T]) runJanitor(interval time.Duration) {
	defer p.background.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
			for _, conn := range p.collectStale() {
				conn.Link.Quit()
			}
		}
	}
}

// tags: connection_pool
func (p *Pool[T]) collectStale() []*Conn[T] {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	var stale []*Conn[T]
	kept := p.idle[:0]
	for _, conn := range p.idle {
		if p.expired(conn, now) || p.config.IdleTimeout > 0 && now.Sub(conn.idleSince) >= p.config.IdleTimeout {
			stale = append(stale, conn)
			continue
		}
		kept = append(kept, conn)
	}
	clear(p.idle[len(kept):])
	p.idle = kept
	p.open -= len(stale)
	p.stats.DiscardedTotal += uint64(len(stale))
	return stale
}

// Close rejects waiters and closes idle connections. Leased connections close
// when their holders return them.
// tags: connection_pool, server_shutdown
func (p *Pool[T]) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	close(p.stop)
	idle := p.idle
	p.idle = nil
	p.open -= len(idle)
	for p.waiters.Len() > 0 {
		p.removeWaiterLocked(p.waiters.Front()).ready <- grant[T]{err: ErrClosed}
	}
	p.mu.Unlock()
	for _, conn := range idle {
		conn.Link.Quit()
	}
	p.background.Wait()
}

// tags: connection_pool, metrics
func (p *Pool[T]) leaseLocked() {
	p.inUse++
	p.peakInUse = max(p.peakInUse, p.inUse)
}

// Peaks returns the highest number of leased connections and waiting requests
// since the previous call. Leases are often shorter than any sampling interval,
// so sampling Stats would miss most of them.
// tags: connection_pool, metrics
func (p *Pool[T]) Peaks() (inUse, waiting int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inUse, waiting = p.peakInUse, p.peakWaiting
	p.peakInUse, p.peakWaiting = p.inUse, p.waiters.Len()
	return inUse, waiting
}

// tags: connection_pool, metrics
func (p *Pool[T]) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	stats := p.stats
	stats.MaxOpen = p.config.MaxOpen
	stats.Open = p.open
	stats.InUse = p.inUse
	stats.Idle = len(p.idle)
	stats.Waiting = p.waiters.Len()
	stats.WaitingBytes = p.waitingBytes
	return stats
}
