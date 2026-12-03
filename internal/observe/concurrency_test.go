package observe

import (
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// The recorder satisfies the Gates' metrics seam (ADR-0069 S2b).
var _ limits.GateMetrics = (*PrometheusRecorder)(nil)

// TestConcurrencyRefusedMetric pins glyphoxa_concurrency_refused_total: one
// closed kind label (upload, sse), anything else clamped to other.
func TestConcurrencyRefusedMetric(t *testing.T) {
	rec := NewPrometheusRecorder()
	rec.ConcurrencyRefused("upload")
	rec.ConcurrencyRefused("upload")
	rec.ConcurrencyRefused("sse")
	rec.ConcurrencyRefused("user-42")

	out := scrape(t, rec)
	for _, want := range []string{
		`glyphoxa_concurrency_refused_total{kind="upload"} 2`,
		`glyphoxa_concurrency_refused_total{kind="sse"} 1`,
		`glyphoxa_concurrency_refused_total{kind="other"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q", want)
		}
	}
}
