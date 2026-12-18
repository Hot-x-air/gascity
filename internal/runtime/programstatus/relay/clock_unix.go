//go:build linux || darwin

package relay

import (
	"time"

	"golang.org/x/sys/unix"
)

// threadCPUTime is the CPU time consumed by the current OS thread. It excludes
// time the goroutine was runnable but descheduled, so CI CPU contention does
// not count against the relay's forward budget (gc-snsf.282).
func threadCPUTime() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts); err != nil {
		return 0
	}
	return time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)
}
