package pollconn

import (
	"testing"
	"time"
)

// tags: testkit, network_polling
func setGate(t *testing.T, count int32, hasSpare, hasAmple bool) {
	t.Helper()
	processors.Store(count)
	spare.Store(hasSpare)
	ample.Store(hasAmple)
	pausedTo.Store(0)
	latestClient.Store(0)
	tookTurns.Store(0)
	t.Cleanup(func() {
		processors.Store(0)
		spare.Store(false)
		ample.Store(false)
		pausedTo.Store(0)
		if working.Load() != 0 || polling.Load() != 0 {
			t.Errorf("left behind: %d working, %d polling", working.Load(), polling.Load())
			working.Store(0)
			polling.Store(0)
		}
	})
}

// tags: network_polling
func TestForecastFollowsRecentWaits(t *testing.T) {
	setGate(t, 4, true, true)
	const quick, slow, thinking, idle = 20 * time.Microsecond, 120 * time.Microsecond, 400 * time.Microsecond, 5 * time.Millisecond
	f, only := newForecast(), false
	expect := func(what string, want time.Duration) {
		t.Helper()
		if got := f.budget(func() bool { return only }); got != want {
			t.Fatalf("%s: budget = %s, want %s", what, got, want)
		}
	}
	learn := func(waits ...time.Duration) {
		for _, wait := range waits {
			f.learn(wait)
		}
	}
	expect("at first", shortBudget)
	learn(quick, idle)
	expect("after one long pause", longBudget)
	learn(quick)
	expect("after a quick answer again", shortBudget)
	learn(slow, slow, slow, slow)
	expect("when answers take longer", longBudget)
	ample.Store(false)
	expect("when answers take longer and there is other work", 0)
	ample.Store(true)
	learn(thinking, thinking, thinking)
	expect("when a client works between statements, and others are active", 0)
	only = true
	expect("when the only client works between statements", thinkingBudget)
	learn(idle, idle, idle)
	expect("when the client pauses every time", 0)
	learn(quick, quick, quick)
	expect("when the only client goes on at once", thinkingBudget)
	only = false
	expect("when it no longer does", shortBudget)
}

// tags: network_polling
func TestActiveClientsAreTold(t *testing.T) {
	setGate(t, 4, true, true)
	now := time.Now()
	after := func(pause time.Duration) time.Time {
		now = now.Add(pause)
		return now
	}
	expect := func(what string, client uint64, only, company bool) {
		t.Helper()
		if got := onlyActive(client, now); got != only {
			t.Errorf("%s: only active = %t", what, got)
		}
		if got := inCompany(now); got != company {
			t.Errorf("%s: in company = %t", what, got)
		}
	}
	const first, second = 1 << 40, 1<<40 + 1
	arrived(first, true, now)
	expect("just arrived", first, true, false)
	arrived(second, true, after(time.Microsecond))
	expect("the next one", second, true, false)
	expect("the one before", first, false, false)
	arrived(first, false, after(time.Microsecond))
	expect("the one before is still there", first, false, true)
	arrived(first, false, after(2*alone))
	expect("nobody else for a moment", first, true, true)
	arrived(first, false, after(2*company))
	expect("nobody else for long", first, true, false)
	arrived(second, false, after(time.Microsecond))
	expect("another one comes back", first, false, true)
	expect("the other one itself", second, false, true)
	arrived(first, false, after(company/2))
	arrived(second, false, after(company/2))
	arrived(first, false, after(company/2))
	expect("both now and then", first, false, true)
}

// tags: network_polling
func TestClaimLeavesProcessorsForWork(t *testing.T) {
	setGate(t, 4, true, false)
	now := time.Now()
	expect := func(what string, want bool) {
		t.Helper()
		got := claim(now)
		if got {
			defer polling.Add(-1)
		}
		if got != want {
			t.Fatalf("%s: claim = %t", what, got)
		}
	}
	expect("nothing else to do", true)
	spare.Store(false)
	expect("processors are busy", false)
	spare.Store(true)
	pausedTo.Store(now.Add(time.Millisecond).UnixNano())
	expect("during a pause", false)
	pausedTo.Store(now.UnixNano())
	expect("after a pause", true)

	polling.Add(2)
	expect("half of the processors poll", false)
	polling.Add(-2)

	end := Session()
	working.Add(3)
	expect("every processor has a session to serve", false)
	resume := Waiting()
	expect("one of them waits", true)
	resume()
	working.Add(-3)
	end()

	processors.Store(1)
	expect("with a single processor", false)
}

// tags: network_polling
func TestAdjustmentFollowsTheLoad(t *testing.T) {
	for _, test := range []struct {
		current int
		busy    float64
		want    int
	}{
		{2, 0, 0}, {2, 1.4, 0}, {2, 1.6, 1}, {2, 2.4, 1}, {3, 2.2, 0}, {3, 1.3, 0}, {3, 1.2, -1}, {8, 7.6, 1}, {8, 6.5, 0}, {8, 6, -1}, {8, 0, -1},
	} {
		if got := adjustment(test.current, test.busy); got != test.want {
			t.Errorf("%d processors, %.1f busy: %+d, want %+d", test.current, test.busy, got, test.want)
		}
	}
	// The number settles: what a step up leads to does not lead down again.
	for current := fewest; current < 64; current++ {
		for busy := float64(current) - .5; busy <= float64(current); busy += .1 {
			if adjustment(current, busy) > 0 && adjustment(current+1, busy) < 0 {
				t.Errorf("%d and %d processors alternate at %.1f busy", current, current+1, busy)
			}
		}
	}
}
