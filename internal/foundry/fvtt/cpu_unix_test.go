//go:build unix

package fvtt

import (
	"syscall"
	"time"
)

// cpuTime is the CPU time the process has used, all threads, user and
// system: what the import's contract is counted in, and unlike the clock
// not at the mercy of whatever else the machine is doing.
func cpuTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
