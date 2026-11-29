//go:build !unix

package foundry_test

import "time"

// cpuTime is not measured here; the attack tests then bound wall time only.
func cpuTime() time.Duration { return 0 }
