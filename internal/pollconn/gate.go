// Package pollconn shortens the wait for answers that arrive within
// microseconds.
//
// A goroutine that waits for the network is parked. Parking it, sleeping in the
// kernel and waking it up again takes longer than the database needs for a
// small statement, and a statement passes through two such waits. A connection
// from this package looks for data a little longer before it parks.
//
// Looking costs processor time, so it happens only while a processor has
// nothing else to do, and only on connections whose recent waits were short.
package pollconn

import (
	"sync/atomic"
	"time"
)

const (
	// A read looks for data this long before it parks. The short budget is a
	// little more than a small statement takes on a database nearby. The long
	// one is for connections whose answers regularly take longer, such as those
	// with inserts, and needs a machine with little else to do. The thinking one
	// is for a client that works for a moment between two statements, as a PHP
	// page does. It pays only while this is the only active client, and then
	// comes first: a page is over before a forecast could learn.
	shortBudget    = 50 * time.Microsecond
	longBudget     = 200 * time.Microsecond
	thinkingBudget = 3 * time.Millisecond

	// alone is how long no other client may have sent anything before a client
	// counts as the only active one.
	alone = time.Millisecond

	// One thread at a time waits for the network on behalf of all sleeping
	// sessions. When it wakes up for a session whose polls then succeed, it never
	// gets back to that, and the others would wait for Go's supervisor, which
	// looks only every 10 milliseconds. So a session that has not slept for this
	// time wakes another thread, which takes over. That makes the session itself
	// slower, because the other thread wakes up for its data too. It is not done
	// while there was no other client for the time of company.
	relief  = 200 * time.Microsecond
	company = time.Second

	// A poll takes about a microsecond, or longer when it lets another program
	// use the processor. A short gap is welcome: it may be the database working
	// on the answer. A long one means that the machine is busy. Then nobody
	// polls for the time of pause.
	gap   = 200 * time.Microsecond // longer than any single step of a poll
	pause = 10 * time.Millisecond

	// A connection uses a budget while its confidence in it is more than half of
	// the maximum. One unusual wait therefore does not change its mind.
	maxConfidence = 3
)

var (
	processors atomic.Int32
	working    atomic.Int32 // sessions that run code, neither waiting nor polling
	polling    atomic.Int32
	polledTime atomic.Int64 // nanoseconds all connections together have polled
	spare      atomic.Bool  // the processors have time for polling; set by Govern
	ample      atomic.Bool  // they are mostly idle, so polls may take longer
	pausedTo   atomic.Int64 // Unix nanoseconds

	latestClient atomic.Uint64 // the client that sent something last
	tookTurns    atomic.Int64  // when two clients last took turns, in Unix nanoseconds
	clients      atomic.Uint64 // the last number given to a client connection
)

// arrived notes that a client sent something. A client that does so for the
// first time does not take turns with the one before it. It may be the next of
// many web pages, each of which connects after the one before has finished.
// tags: network_polling
func arrived(client uint64, first bool, now time.Time) {
	if latestClient.Load() == client {
		return
	}
	if !first {
		tookTurns.Store(now.UnixNano())
	}
	latestClient.Store(client)
}

// onlyActive reports whether no other client sent anything lately.
// tags: network_polling
func onlyActive(client uint64, now time.Time) bool {
	return latestClient.Load() == client && now.UnixNano()-tookTurns.Load() > int64(alone)
}

// Session counts a goroutine that serves a client as working until the returned
// function is called. Reads on its connections count as waiting by themselves.
// tags: network_polling
func Session() (end func()) {
	working.Add(1)
	return func() { working.Add(-1) }
}

// Waiting marks a session that waits for something other than the network until
// the returned function is called.
// tags: network_polling
func Waiting() (end func()) {
	working.Add(-1)
	return func() { working.Add(1) }
}

// claim asks for permission to poll. At most half of the processors do, so the
// others stay free for connections whose data arrives meanwhile.
// tags: network_polling
func claim(now time.Time) bool {
	if !spare.Load() || now.UnixNano() < pausedTo.Load() {
		return false
	}
	if polling.Add(1) <= processors.Load()/2 && !crowded() {
		return true
	}
	polling.Add(-1)
	return false
}

// crowded reports that polling would take a processor away from real work.
// tags: network_polling
func crowded() bool { return working.Load()+polling.Load() > processors.Load() }

// forecast predicts from the latest waits of a connection how long the next one
// takes.
type forecast struct{ short, long, thinking confidence }

// confidence that a wait stays within a budget.
type confidence int8

// tags: network_polling
func newForecast() forecast {
	return forecast{short: maxConfidence, long: maxConfidence, thinking: maxConfidence}
}

// inCompany reports whether more than one client was active lately.
// tags: network_polling
func inCompany(now time.Time) bool { return now.UnixNano()-tookTurns.Load() < int64(company) }

// budget is the time worth spending on the next poll, or 0 for none. only says
// that the connection is that of the only active client.
// tags: network_polling
func (f *forecast) budget(only func() bool) time.Duration {
	switch {
	case f.thinking.high() && ample.Load() && only():
		return thinkingBudget
	case f.short < maxConfidence && f.long.high() && ample.Load():
		return longBudget
	case f.short.high():
		return shortBudget
	}
	return 0
}

// tags: network_polling
func (f *forecast) learn(waited time.Duration) {
	f.short.learn(waited <= shortBudget)
	f.long.learn(waited <= longBudget)
	f.thinking.learn(waited <= thinkingBudget)
}

// tags: network_polling
func (c confidence) high() bool { return c*2 > maxConfidence }

// tags: network_polling
func (c *confidence) learn(right bool) {
	if right {
		*c = min(*c+1, maxConfidence)
	} else {
		*c = max(*c-1, 0)
	}
}
