package observe

import (
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// The recorder satisfies the Plan Limit metrics seam (#780, ADR-0069).
// spend.CeilingMetrics is asserted in internal/spend or cmd/glyphoxa because
// internal/spend imports internal/observe.
var _ limits.QuotaMetrics = (*PrometheusRecorder)(nil)

// TestPlanLimitRefusedMetric pins glyphoxa_plan_limit_refused_total: every
// known Plan Limit key passes through, anything outside the closed set clamps
// to "other", and no Tenant label exists (ADR-0032).
func TestPlanLimitRefusedMetric(t *testing.T) {
	rec := NewPrometheusRecorder()
	for _, r := range limits.Resources() {
		rec.PlanLimitRefused(string(r))
	}
	rec.PlanLimitRefused(string(limits.MaxNodes))
	rec.PlanLimitRefused("acme-corp")

	out := scrape(t, rec)
	for _, r := range limits.Resources() {
		wantCount := "1"
		if r == limits.MaxNodes {
			wantCount = "2"
		}
		want := `glyphoxa_plan_limit_refused_total{limit="` + string(r) + `"} ` + wantCount
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q", want)
		}
	}
	if !strings.Contains(out, `glyphoxa_plan_limit_refused_total{limit="other"} 1`) {
		t.Error(`scrape missing clamped glyphoxa_plan_limit_refused_total{limit="other"} 1`)
	}
	if strings.Contains(out, "acme-corp") {
		t.Error("scrape leaked unknown limit label value")
	}
	if strings.Contains(out, `glyphoxa_plan_limit_refused_total{tenant`) {
		t.Error("plan limit metric must never carry a tenant label")
	}
}

// TestPlatformCeilingRefusedMetric pins glyphoxa_platform_ceiling_refused_total
// as an unlabelled counter (ADR-0032).
func TestPlatformCeilingRefusedMetric(t *testing.T) {
	rec := NewPrometheusRecorder()
	rec.PlatformCeilingRefused()
	rec.PlatformCeilingRefused()

	out := scrape(t, rec)
	want := "glyphoxa_platform_ceiling_refused_total 2"
	if !strings.Contains(out, want) {
		t.Fatalf("scrape missing %q\n%s", want, out)
	}
}
