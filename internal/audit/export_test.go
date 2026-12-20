package audit

import "time"

// WithWriteTimeoutForTest overrides the per-write and shutdown-drain timeout in
// unit tests so timeout paths can be verified quickly without sleeping 5s.
func WithWriteTimeoutForTest(d time.Duration) Option {
	return func(c *recorderConfig) {
		if d > 0 {
			c.writeTimeout = d
		}
	}
}
