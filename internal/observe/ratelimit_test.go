package observe

import (
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// The recorder satisfies the limiter's metrics seam (ADR-0069).
var _ limits.Metrics = (*PrometheusRecorder)(nil)

// TestRateLimitMetrics pins the two Rate Limit series: refusals by class and
// scope, and suppressed audit denials. Neither carries a tenant or user label
// (ADR-0032).
func TestRateLimitMetrics(t *testing.T) {
	rec := NewPrometheusRecorder()
	rec.RateLimited("write", "actor")
	rec.RateLimited("write", "actor")
	rec.RateLimited("none", "ip")
	rec.AuditDenialSuppressed()

	out := scrape(t, rec)
	for _, want := range []string{
		`glyphoxa_rate_limited_total{class="write",scope="actor"} 2`,
		`glyphoxa_rate_limited_total{class="none",scope="ip"} 1`,
		`glyphoxa_audit_denials_suppressed_total 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q", want)
		}
	}
}
