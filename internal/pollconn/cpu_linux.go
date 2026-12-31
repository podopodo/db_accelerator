package pollconn

import (
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// cpuTime is the processor time this process has used.
// tags: network_polling
func cpuTime() time.Duration {
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) != nil {
		return 0
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

// yield lets another program run that waits for this processor, for example the
// database that is about to answer.
// tags: network_polling
func yield() { _, _, _ = syscall.RawSyscall(syscall.SYS_SCHED_YIELD, 0, 0, 0) }

// cpuLimit is the number of processors this process may keep busy.
// tags: network_polling, server_boot
func cpuLimit() float64 {
	limit := float64(runtime.NumCPU())
	groups, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return limit
	}
	if quota := groupLimit("/sys/fs/cgroup", string(groups)); quota > 0 {
		limit = min(limit, quota)
	}
	return limit
}

// groupLimit returns the lowest processor limit of the given control groups and
// their parents, or 0 for none.
// tags: network_polling, server_boot
func groupLimit(mount, groups string) (limit float64) {
	for _, line := range strings.Split(groups, "\n") {
		fields := strings.SplitN(line, ":", 3)
		if len(fields) != 3 {
			continue
		}
		root := mount
		if fields[0] != "0" {
			if !strings.Contains(","+fields[1]+",", ",cpu,") {
				continue
			}
			root = path.Join(mount, fields[1])
		}
		// A limit on a parent group counts too. In a container the path may be
		// that of the host, which is not visible; the root is then the group.
		for group := path.Clean("/" + fields[2]); ; group = path.Dir(group) {
			if quota := groupQuota(path.Join(root, group)); quota > 0 && (limit == 0 || quota < limit) {
				limit = quota
			}
			if group == "/" {
				break
			}
		}
	}
	return limit
}

// groupQuota returns the processor limit of one control group, or 0 for none.
// tags: network_polling, server_boot
func groupQuota(directory string) float64 {
	quota := readFields(path.Join(directory, "cpu.max")) // version 2: "400000 100000"
	if len(quota) != 2 {
		quota = append(readFields(path.Join(directory, "cpu.cfs_quota_us")), readFields(path.Join(directory, "cpu.cfs_period_us"))...)
	}
	if len(quota) != 2 {
		return 0
	}
	time, timeError := strconv.ParseFloat(quota[0], 64) // "max" and -1 mean no limit
	period, periodError := strconv.ParseFloat(quota[1], 64)
	if timeError != nil || periodError != nil || time <= 0 || period <= 0 {
		return 0
	}
	return time / period
}

// tags: network_polling, server_boot
func readFields(name string) []string {
	content, err := os.ReadFile(name)
	if err != nil {
		return nil
	}
	return strings.Fields(string(content))
}
