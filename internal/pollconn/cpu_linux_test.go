package pollconn

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// tags: network_polling, server_boot
func TestGroupLimitReadsBothVersions(t *testing.T) {
	const container = "/docker/0123"
	for name, test := range map[string]struct {
		files  map[string]string
		groups string
		want   float64
	}{
		"version 2":                 {map[string]string{"app/cpu.max": "250000 100000\n"}, "0::/app\n", 2.5},
		"version 2, no limit":       {map[string]string{"app/cpu.max": "max 100000\n"}, "0::/app\n", 0},
		"version 2, limited parent": {map[string]string{"a/cpu.max": "150000 100000", "a/b/cpu.max": "400000 100000", "a/b/c/cpu.max": "max 100000"}, "0::/a/b/c\n", 1.5},
		"version 2, in a container": {map[string]string{"cpu.max": "400000 100000"}, "0::/\n", 4},
		"version 1":                 {map[string]string{"cpu,cpuacct/app/cpu.cfs_quota_us": "50000\n", "cpu,cpuacct/app/cpu.cfs_period_us": "100000\n"}, "5:memory:/app\n4:cpu,cpuacct:/app\n1:cpuset:/app\n", .5},
		"version 1, no limit":       {map[string]string{"cpu/app/cpu.cfs_quota_us": "-1\n", "cpu/app/cpu.cfs_period_us": "100000\n"}, "4:cpu:/app\n", 0},
		"version 1, path of host":   {map[string]string{"cpu/cpu.cfs_quota_us": "300000", "cpu/cpu.cfs_period_us": "100000"}, "4:cpu:" + container + "\n", 3},
		"nothing there":             {nil, "0::/app\n", 0},
		"not understood":            {map[string]string{"cpu.max": "many few"}, "\nx\n0:/\n0::/\n", 0},
	} {
		mount := t.TempDir()
		for file, content := range test.files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(mount, file)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(mount, file), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := groupLimit(mount, test.groups); got != test.want {
			t.Errorf("%s: %.2f, want %.2f", name, got, test.want)
		}
	}
	if limit := cpuLimit(); limit <= 0 || limit > float64(runtime.NumCPU()) {
		t.Errorf("limit of this machine = %.2f", limit)
	}
}

// tags: network_polling
func TestGovernFollowsTheLoad(t *testing.T) {
	most := int(cpuLimit())
	if most < 3 || os.Getenv("GOMAXPROCS") != "" {
		t.Skip("needs three processors that can be switched on and off")
	}
	before := runtime.GOMAXPROCS(0)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { Govern(ctx, true); close(ended) }()
	wait := func(what string, reached func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !reached(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("not reached: %s; %d processors, spare %t, ample %t", what, runtime.GOMAXPROCS(0), spare.Load(), ample.Load())
			}
		}
	}
	wait("few processors and time to poll", func() bool { return runtime.GOMAXPROCS(0) == fewest && spare.Load() && ample.Load() })
	var stop atomic.Bool
	for range most {
		go func() {
			for !stop.Load() {
			}
		}()
	}
	wait("every processor in use and no time to poll", func() bool { return runtime.GOMAXPROCS(0) == most && !spare.Load() && !ample.Load() })
	stop.Store(true)
	wait("one processor less", func() bool { return runtime.GOMAXPROCS(0) < most && spare.Load() })
	cancel()
	<-ended
	if now := runtime.GOMAXPROCS(0); now != before || spare.Load() || ample.Load() {
		t.Errorf("after the end: %d processors instead of %d, spare %t", now, before, spare.Load())
	}
}
