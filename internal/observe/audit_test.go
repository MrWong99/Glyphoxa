package observe

import (
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/audit"
)

// The recorder satisfies the audit package's drop-counter seam (ADR-0068, #749).
var _ audit.Metrics = (*PrometheusRecorder)(nil)

// TestAuditDroppedMetric pins the label-free drop counter (ADR-0032, #749).
func TestAuditDroppedMetric(t *testing.T) {
	rec := NewPrometheusRecorder()
	rec.AuditEventDropped()
	rec.AuditEventDropped()

	out := scrape(t, rec)
	const want = `glyphoxa_audit_events_dropped_total 2`
	if !strings.Contains(out, want) {
		t.Errorf("scrape missing %q", want)
	}
}
