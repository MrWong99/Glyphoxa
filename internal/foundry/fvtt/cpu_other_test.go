//go:build !unix

package fvtt

import "time"

var cpuStart = time.Now()

// cpuTime falls back to the clock where the process's CPU time is not to be
// had.
func cpuTime() time.Duration { return time.Since(cpuStart) }
