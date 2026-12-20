package audit

import "time"

// WithShutdownTimeoutForTest overrides the shutdown-drain timeout in unit tests
// (keeping the per-write timeout at its default) so drain-timeout paths can be
// verified deterministically without sleeping 5s.
func WithShutdownTimeoutForTest(d time.Duration) Option {
	return func(c *recorderConfig) {
		if d > 0 {
			c.shutdownTimeout = d
		}
	}
}
