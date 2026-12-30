package telemetry

import (
	"fmt"
	"math"
	"testing"
	"time"
)

// tags: metrics
func TestBucketsCoverEveryDuration(t *testing.T) {
	for duration := time.Duration(1); duration < bounds[bucketCount-1]; duration += duration/50 + 1 {
		bucket := bucketOf(duration)
		if duration > bounds[bucket] || (bucket > 0 && duration <= bounds[bucket-1]) {
			t.Fatalf("%s landed in bucket %d (%s)", duration, bucket, bounds[bucket])
		}
	}
	if bucketOf(24*time.Hour) != bucketCount-1 {
		t.Fatal("a very long duration has no bucket")
	}
}

// tags: metrics
func TestQuantilesAreCloseToTheTruth(t *testing.T) {
	var recorded histogram
	for index := 1; index <= 10_000; index++ {
		recorded[bucketOf(time.Duration(index)*10*time.Microsecond)]++
	}
	for share, want := range map[float64]float64{0.50: 50, 0.95: 95, 0.99: 99} {
		if got := milliseconds(recorded.quantile(share, 100*time.Millisecond)); math.Abs(got-want)/want > 0.05 {
			t.Errorf("p%.0f = %.1f ms, want about %.0f", share*100, got, want)
		}
	}
	if (&histogram{}).quantile(0.5, 0) != 0 {
		t.Error("empty histogram has a quantile")
	}
}

// tags: metrics
func TestSeriesCountsEachStatementOnceAndForgetsOldOnes(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	recorder := newRecorder(func() time.Time { return now })
	for range 300 {
		recorder.Statement(Statement{Kind: "read", Total: time.Millisecond, Wait: time.Microsecond, Rows: 2, Bytes: 10})
		recorder.Observe(Gauges{Clients: 7, InUse: 3})
		now = now.Add(time.Second)
	}
	for _, window := range []time.Duration{5 * time.Minute, time.Hour} {
		series := recorder.Series(window, 60)
		var sum uint64
		for index, point := range series.Points {
			sum += point.Statements
			if index > 0 && point.Time.Sub(series.Points[index-1].Time) != time.Duration(series.StepSeconds)*time.Second {
				t.Fatalf("%s: uneven steps", window)
			}
			if point.PerSecond > 1.5 {
				t.Fatalf("%s: %s shows %.1f per second", window, point.Time, point.PerSecond)
			}
		}
		// The oldest step may begin before the window. The slot in progress is
		// only in the summary.
		if len(series.Points) != 60 || sum < 294 || series.Summary.Statements != sum+1 {
			t.Fatalf("%s: %d points, %d statements, summary %d", window, len(series.Points), sum, series.Summary.Statements)
		}
		if series.Summary.Clients != 7 || math.Abs(series.Summary.PerSecond-1) > 0.05 {
			t.Fatalf("%s: summary %+v", window, series.Summary)
		}
	}
	if last := recorder.Series(5*time.Minute, 60).Points[59]; last.Statements != 5 || last.PerSecond != 1 {
		t.Fatalf("the newest step is not a complete one: %+v", last)
	}
	now = now.Add(2 * time.Hour)
	if left := recorder.Series(time.Hour, 60).Summary.Statements; left != 0 {
		t.Fatalf("%d statements are still in the last hour", left)
	}
	if recorder.Totals().Statements["read"] != 300 {
		t.Fatal("totals must not forget")
	}
}

// tags: slow_queries
func TestDigestsStayBoundedAndKeepTheExpensiveOnes(t *testing.T) {
	recorder := New()
	recorder.Statement(Statement{Kind: "read", Digest: "slow", Total: time.Minute})
	for index := range 5 * maxDigests {
		recorder.Statement(Statement{Kind: "read", Digest: fmt.Sprint(index), Total: time.Microsecond, Failed: index%2 == 0})
	}
	stats, _ := recorder.Digests()
	if len(stats) > maxDigests || stats[0].Digest != "slow" || stats[0].Share < 0.99 {
		t.Fatalf("%d digests, first %+v", len(stats), stats[0])
	}
}

// tags: operations_log
func TestEventsMergeRepeatsAndStayBounded(t *testing.T) {
	now := time.Now()
	recorder := newRecorder(func() time.Time { return now })
	for range 50 {
		recorder.Event("error", "database_unreachable", "refused")
		recorder.Event("warning", "queue_full", "busy")
	}
	if events := recorder.Events(); len(events) != 2 || events[1].Count != 50 {
		t.Fatalf("events = %+v", events)
	}
	now = now.Add(2 * eventMergeWindow)
	for index := range 2 * maxEvents {
		recorder.Event("info", "test", fmt.Sprint(index))
	}
	if events := recorder.Events(); len(events) != maxEvents || events[0].Message != fmt.Sprint(2*maxEvents-1) {
		t.Fatalf("%d events, newest %q", len(events), events[0].Message)
	}
}

// tags: metrics, performance
func BenchmarkStatement(b *testing.B) {
	recorder := New()
	b.RunParallel(func(loop *testing.PB) {
		for loop.Next() {
			recorder.Statement(Statement{Kind: "read", Digest: "SELECT ?", Total: 300 * time.Microsecond})
		}
	})
}
