package pollconn

import (
	"context"
	"os"
	"runtime"
	"time"
)

const (
	governInterval = 100 * time.Millisecond

	// fewest leaves one processor to look for data while the other one works.
	fewest = 2

	// mostlyBusy is the share of processor time in real use above which
	// polling would only delay work that already waits.
	mostlyBusy = .8

	// mostlyIdle is the share below which polls may take longer.
	mostlyIdle = .4

	// quietWindows in a row, about two seconds, take a processor away again.
	quietWindows = 20
)

// Govern sets how many processors Go uses, until ctx ends. Every idle processor
// is woken up for each small piece of work, only to find that another one has
// it already. With many of them this costs more than the work. So the number
// starts low and follows the load, up to what the machine or the CPU limit of
// the container allows. More than the limit would be worst of all: the kernel
// then stops the whole process several times per second.
//
// A GOMAXPROCS environment variable takes precedence. Connections poll only
// while Govern runs, and only if poll is true.
// tags: network_polling, server_boot
func Govern(ctx context.Context, poll bool) {
	most := int(cpuLimit())
	if most < 1 {
		return
	}
	current, fixed := min(fewest, most), os.Getenv("GOMAXPROCS") != ""
	if fixed {
		current = runtime.GOMAXPROCS(0)
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))
	setProcessors(current)
	defer func() { spare.Store(false); ample.Store(false) }()
	ticker := time.NewTicker(governInterval)
	defer ticker.Stop()
	quiet, since, used, polled := 0, time.Now(), cpuTime(), polledTime.Load()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now, usedNow, polledNow := time.Now(), cpuTime(), polledTime.Load()
		busy := float64(usedNow-used-time.Duration(polledNow-polled)) / float64(now.Sub(since))
		since, used, polled = now, usedNow, polledNow
		usable := float64(min(current, most))
		spare.Store(poll && busy < mostlyBusy*usable)
		ample.Store(poll && busy < mostlyIdle*usable)
		change := adjustment(current, busy)
		if fixed || change >= 0 {
			quiet = 0
		} else if quiet++; quiet < quietWindows {
			continue
		}
		if next := min(current+change, most); next != current && !fixed {
			current, quiet = next, 0
			setProcessors(current)
		}
	}
}

// adjustment compares the processors in real use, without polling, with the
// current number.
// tags: network_polling
func adjustment(current int, busy float64) int {
	switch {
	case busy > float64(current)-.5:
		return 1
	case current > fewest && busy < float64(current)-1.75:
		return -1
	}
	return 0
}

// tags: network_polling
func setProcessors(count int) {
	runtime.GOMAXPROCS(count)
	processors.Store(int32(count))
}
