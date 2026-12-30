package telemetry

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

const (
	slotLength = 5 * time.Second
	slotCount  = 720 // one hour

	maxDigests = 500
	maxEvents  = 200

	// Repeats of one event within this time raise its count instead of filling
	// the list.
	eventMergeWindow = time.Minute
)

// Statement is one finished client statement.
type Statement struct {
	Kind   string
	Digest string // SQL without values; empty for commands without SQL
	Wait   time.Duration
	Total  time.Duration // as the client saw it, waiting included
	Rows   uint64
	Bytes  uint64
	Failed bool
}

// Gauges are levels at one moment. Series report their peak per point.
type Gauges struct {
	Clients int64 `json:"clients"`
	InUse   int64 `json:"in_use"`
	Idle    int64 `json:"idle"`
	Waiting int64 `json:"waiting"`
	Held    int64 `json:"held"`
}

type slot struct {
	index      int64 // slot number since the epoch; tells stale slots apart
	statements uint64
	failed     uint64
	rows       uint64
	bytes      uint64
	total      time.Duration
	wait       time.Duration
	maxWait    time.Duration
	longest    time.Duration
	latency    histogram
	gauges     Gauges
}

type digest struct {
	kind     string
	count    uint64
	failed   uint64
	rows     uint64
	total    time.Duration
	longest  time.Duration
	lastSeen time.Time
	latency  histogram
}

// Point is one step of a time series.
type Point struct {
	Time        time.Time `json:"time"`
	Statements  uint64    `json:"statements"`
	Failed      uint64    `json:"failed"`
	Rows        uint64    `json:"rows"`
	Bytes       uint64    `json:"bytes"`
	PerSecond   float64   `json:"per_second"`
	P50MS       float64   `json:"p50_ms"`
	P95MS       float64   `json:"p95_ms"`
	P99MS       float64   `json:"p99_ms"`
	WaitMeanMS  float64   `json:"wait_mean_ms"`
	WaitWorstMS float64   `json:"wait_worst_ms"`
	Gauges
}

// Series covers a window that ends now.
type Series struct {
	StepSeconds int     `json:"step_seconds"`
	Points      []Point `json:"points"`
	Summary     Point   `json:"summary"` // the whole window as one point
}

// DigestStat summarizes every statement of one shape.
type DigestStat struct {
	Digest   string    `json:"digest"`
	Kind     string    `json:"kind"`
	Count    uint64    `json:"count"`
	Failed   uint64    `json:"failed"`
	Rows     uint64    `json:"rows"`
	TotalMS  float64   `json:"total_ms"`
	MeanMS   float64   `json:"mean_ms"`
	P95MS    float64   `json:"p95_ms"`
	MaxMS    float64   `json:"max_ms"`
	Share    float64   `json:"share"` // of all time spent, 0 to 1
	LastSeen time.Time `json:"last_seen"`
}

// Event is something an operator may want to know about.
type Event struct {
	ID       uint64    `json:"id"`
	Time     time.Time `json:"time"`      // first occurrence
	LastTime time.Time `json:"last_time"` // latest occurrence
	Level    string    `json:"level"`     // info, warning, error
	Code     string    `json:"code"`
	Message  string    `json:"message"`
	Count    uint64    `json:"count"`
}

// Totals only grow. Prometheus reads them.
type Totals struct {
	Statements map[string]uint64 // by kind
	Failed     uint64
	Rows       uint64
	Time       time.Duration
	Wait       time.Duration
	Bounds     []time.Duration
	Buckets    []uint64 // same length as Bounds, not cumulative
}

// Recorder is safe for concurrent use.
type Recorder struct {
	now func() time.Time

	mu      sync.Mutex
	started time.Time
	slots   [slotCount]slot
	kinds   map[string]uint64
	failed  uint64
	rows    uint64
	time    time.Duration
	wait    time.Duration
	buckets [bucketCount]uint64
	digests map[string]*digest
	events  []Event // oldest first
	eventID uint64
}

// tags: metrics
func New() *Recorder {
	return newRecorder(time.Now)
}

// tags: metrics
func newRecorder(now func() time.Time) *Recorder {
	return &Recorder{now: now, started: now(), kinds: make(map[string]uint64), digests: make(map[string]*digest)}
}

// tags: metrics
func (r *Recorder) slotLocked(now time.Time) *slot {
	index := now.UnixNano() / int64(slotLength)
	current := &r.slots[index%slotCount]
	if current.index != index {
		*current = slot{index: index}
	}
	return current
}

// tags: metrics, slow_queries
func (r *Recorder) Statement(statement Statement) {
	now := r.now()
	bucket := bucketOf(statement.Total)
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.slotLocked(now)
	current.statements++
	current.rows += statement.Rows
	current.bytes += statement.Bytes
	current.total += statement.Total
	current.wait += statement.Wait
	current.maxWait = max(current.maxWait, statement.Wait)
	current.longest = max(current.longest, statement.Total)
	current.latency[bucket]++
	r.kinds[statement.Kind]++
	r.rows += statement.Rows
	r.time += statement.Total
	r.wait += statement.Wait
	r.buckets[bucket]++
	if statement.Failed {
		current.failed++
		r.failed++
	}
	if statement.Digest == "" {
		return
	}
	entry, ok := r.digests[statement.Digest]
	if !ok {
		if len(r.digests) >= maxDigests {
			r.dropDigestsLocked()
		}
		entry = &digest{kind: statement.Kind}
		r.digests[statement.Digest] = entry
	}
	entry.count++
	entry.rows += statement.Rows
	entry.total += statement.Total
	entry.longest = max(entry.longest, statement.Total)
	entry.latency[bucket]++
	entry.lastSeen = now
	if statement.Failed {
		entry.failed++
	}
}

// dropDigestsLocked removes the quarter that costs the least time, so a client
// that never repeats a statement cannot push out the ones that matter.
// tags: slow_queries
func (r *Recorder) dropDigestsLocked() {
	keys := make([]string, 0, len(r.digests))
	for key := range r.digests {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Compare(r.digests[a].total, r.digests[b].total) })
	for _, key := range keys[:len(keys)/4] {
		delete(r.digests, key)
	}
}

// Observe records current levels. Call it about once per second.
// tags: metrics
func (r *Recorder) Observe(gauges Gauges) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current := &r.slotLocked(r.now()).gauges
	current.raise(gauges)
}

// tags: metrics
func (g *Gauges) raise(other Gauges) {
	g.Clients = max(g.Clients, other.Clients)
	g.InUse = max(g.InUse, other.InUse)
	g.Idle = max(g.Idle, other.Idle)
	g.Waiting = max(g.Waiting, other.Waiting)
	g.Held = max(g.Held, other.Held)
}

// Series returns the last window in at most points steps. The window is cut to
// one hour. The summary includes the slot in progress, the points do not: a rate
// measured over a few milliseconds would look like a sudden change.
// tags: metrics, admin_api
func (r *Recorder) Series(window time.Duration, points int) Series {
	points = min(max(points, 1), slotCount)
	wanted := int64(min(max(window, slotLength), slotCount*slotLength) / slotLength)
	perPoint := max((wanted+int64(points)-1)/int64(points), 1)
	step := time.Duration(perPoint) * slotLength
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	current := now.UnixNano() / int64(slotLength)
	complete := time.Unix(0, current*int64(slotLength))
	// Align steps to the clock, so points do not change shape on every refresh.
	end := ((current-1)/perPoint + 1) * perPoint
	series := Series{StepSeconds: int(step / time.Second), Points: make([]Point, 0, points)}
	var whole slot
	if source := &r.slots[current%slotCount]; source.index == current {
		whole.merge(source)
	}
	for first := end - (wanted+perPoint-1)/perPoint*perPoint; first < end; first += perPoint {
		var merged slot
		for index := first; index < min(first+perPoint, current); index++ {
			if source := &r.slots[(index%slotCount+slotCount)%slotCount]; source.index == index {
				merged.merge(source)
			}
		}
		whole.merge(&merged)
		from := time.Unix(0, first*int64(slotLength))
		covered := min(step, complete.Sub(from))
		if from.Before(r.started) {
			covered = max(from.Add(covered).Sub(r.started), 0)
		}
		series.Points = append(series.Points, merged.point(from, covered))
	}
	series.Summary = whole.point(now, min(window, now.Sub(r.started)))
	return series
}

// tags: metrics
func (s *slot) merge(other *slot) {
	s.statements += other.statements
	s.failed += other.failed
	s.rows += other.rows
	s.bytes += other.bytes
	s.total += other.total
	s.wait += other.wait
	s.maxWait = max(s.maxWait, other.maxWait)
	s.longest = max(s.longest, other.longest)
	s.latency.add(&other.latency)
	s.gauges.raise(other.gauges)
}

// tags: metrics
func (s *slot) point(at time.Time, covered time.Duration) Point {
	point := Point{
		Time:        at.UTC(),
		Statements:  s.statements,
		Failed:      s.failed,
		Rows:        s.rows,
		Bytes:       s.bytes,
		P50MS:       milliseconds(s.latency.quantile(0.50, s.longest)),
		P95MS:       milliseconds(s.latency.quantile(0.95, s.longest)),
		P99MS:       milliseconds(s.latency.quantile(0.99, s.longest)),
		WaitWorstMS: milliseconds(s.maxWait),
		Gauges:      s.gauges,
	}
	if s.statements > 0 {
		point.WaitMeanMS = milliseconds(s.wait) / float64(s.statements)
	}
	point.PerSecond = float64(s.statements) / max(covered.Seconds(), 1)
	return point
}

// tags: metrics
func milliseconds(value time.Duration) float64 { return float64(value) / float64(time.Millisecond) }

// Digests returns every tracked statement shape, the most expensive first, and
// the time tracking began.
// tags: slow_queries, admin_api
func (r *Recorder) Digests() ([]DigestStat, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stats := make([]DigestStat, 0, len(r.digests))
	for text, entry := range r.digests {
		stat := DigestStat{
			Digest:   text,
			Kind:     entry.kind,
			Count:    entry.count,
			Failed:   entry.failed,
			Rows:     entry.rows,
			TotalMS:  milliseconds(entry.total),
			P95MS:    milliseconds(entry.latency.quantile(0.95, entry.longest)),
			MaxMS:    milliseconds(entry.longest),
			LastSeen: entry.lastSeen.UTC(),
		}
		stat.MeanMS = stat.TotalMS / float64(entry.count)
		if r.time > 0 {
			stat.Share = float64(entry.total) / float64(r.time)
		}
		stats = append(stats, stat)
	}
	slices.SortFunc(stats, func(a, b DigestStat) int {
		return cmp.Or(cmp.Compare(b.TotalMS, a.TotalMS), cmp.Compare(a.Digest, b.Digest))
	})
	return stats, r.started.UTC()
}

// tags: metrics, operations_log
func (r *Recorder) Event(level, code, message string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now().UTC()
	for index := len(r.events) - 1; index >= 0; index-- {
		event := &r.events[index]
		if now.Sub(event.LastTime) > eventMergeWindow {
			break
		}
		if event.Code == code && event.Message == message {
			event.Count++
			event.LastTime = now
			return
		}
	}
	if len(r.events) >= maxEvents {
		r.events = slices.Delete(r.events, 0, 1)
	}
	r.eventID++
	r.events = append(r.events, Event{ID: r.eventID, Time: now, LastTime: now, Level: level, Code: code, Message: message, Count: 1})
}

// Events returns the newest events first.
// tags: operations_log, admin_api
func (r *Recorder) Events() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := slices.Clone(r.events)
	slices.Reverse(events)
	return events
}

// tags: metrics, prometheus
func (r *Recorder) Totals() Totals {
	r.mu.Lock()
	defer r.mu.Unlock()
	totals := Totals{Statements: make(map[string]uint64, len(r.kinds)), Failed: r.failed, Rows: r.rows, Time: r.time, Wait: r.wait, Bounds: slices.Clone(bounds[:]), Buckets: slices.Clone(r.buckets[:])}
	for kind, count := range r.kinds {
		totals.Statements[kind] = count
	}
	return totals
}
