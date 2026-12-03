package billing_test

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// runbookPath is the SaaS operator runbook, relative to this package.
const runbookPath = "../../docs/deploy/saas-operations.md"

// runbookCatalogMarker precedes the yaml block in the runbook that an operator
// pastes as plans.catalog before the open flip.
const runbookCatalogMarker = "<!-- runbook-catalog: pinned by internal/billing/catalog_runbook_test.go -->"

// runbookCatalog extracts the marked yaml block from the runbook.
func runbookCatalog(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("read runbook: %v", err)
	}
	doc := string(raw)
	i := strings.Index(doc, runbookCatalogMarker)
	if i < 0 {
		t.Fatalf("runbook has no %q block", runbookCatalogMarker)
	}
	rest := doc[i+len(runbookCatalogMarker):]
	start := strings.Index(rest, "```yaml\n")
	if start < 0 {
		t.Fatal("no ```yaml block after the runbook-catalog marker")
	}
	rest = rest[start+len("```yaml\n"):]
	end := strings.Index(rest, "```")
	if end < 0 {
		t.Fatal("unterminated ```yaml block after the runbook-catalog marker")
	}
	// The block may be indented (inside a checklist item): strip the common
	// indentation of its first line from every line.
	block := rest[:end]
	indent := len(block) - len(strings.TrimLeft(block, " "))
	var b strings.Builder
	for _, line := range strings.Split(block, "\n") {
		if len(line) >= indent && strings.TrimSpace(line[:indent]) == "" {
			line = line[indent:]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// TestRunbookCatalogKeepsChartDefaults pins the paste-ready plans.catalog in
// the open-flip runbook (ADR-0069 S6). Helm replaces lists wholesale, so a
// values file that sets only an operator tier drops the chart's beta-trial and
// byok-free — and the open boot then refuses the unsynced signup slug. The
// runbook's block must therefore carry the full catalog: the two chart
// defaults with the beta limits spelled out, plus the all-zero operator tiers.
func TestRunbookCatalogKeepsChartDefaults(t *testing.T) {
	var values struct {
		Plans struct {
			Catalog map[string]any `yaml:"catalog"`
		} `yaml:"plans"`
	}
	if err := yaml.Unmarshal(runbookCatalog(t), &values); err != nil {
		t.Fatalf("parse runbook catalog block: %v", err)
	}
	catalogJSON, err := json.Marshal(values.Plans.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := billing.ParseCatalog(catalogJSON)
	if err != nil {
		t.Fatalf("runbook catalog does not parse: %v\ncatalog: %s", err, catalogJSON)
	}

	bySlug := map[string]billing.Plan{}
	for _, p := range catalog.Plans {
		bySlug[p.Slug] = p
	}
	resolved := func(p billing.Plan) limits.Limits {
		t.Helper()
		for _, r := range limits.Resources() {
			if _, ok := p.Limits[string(r)]; !ok {
				t.Errorf("plan %s does not state %s", p.Slug, r)
			}
		}
		bag, err := p.LimitsJSON()
		if err != nil {
			t.Fatal(err)
		}
		got, err := limits.ParseLimits(bag, limits.BetaDefaults())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	for _, slug := range []string{"beta-trial", "byok-free"} {
		p, ok := bySlug[slug]
		if !ok {
			t.Errorf("runbook catalog drops the chart default %s; got %v", slug, catalog.Plans)
			continue
		}
		if got := resolved(p); got != limits.BetaDefaults() {
			t.Errorf("runbook %s limits = %+v, want the beta defaults", slug, got)
		}
	}
	if p, ok := bySlug["beta-trial"]; ok && (p.KeySource != billing.KeySourcePlatform || p.IncludedUsageUSD == nil) {
		t.Errorf("runbook beta-trial = %+v, want platform keys with an allowance", p)
	}
	if p, ok := bySlug["byok-free"]; ok && p.KeySource != billing.KeySourceBYOK {
		t.Errorf("runbook byok-free key_source = %q, want byok", p.KeySource)
	}

	// The operator tiers bind the operator's own Tenants before the flip: one
	// per Platform Keys switch, so a Tenant admitted with the switch off does
	// not gain the env-fallback keys when open mode lets the subscription
	// decide them. Both unlimited, neither carries an allowance.
	for slug, want := range map[string]billing.KeySource{
		"operator":      billing.KeySourcePlatform,
		"operator-byok": billing.KeySourceBYOK,
	} {
		op, ok := bySlug[slug]
		if !ok {
			t.Errorf("runbook catalog has no %s tier; got %v", slug, catalog.Plans)
			continue
		}
		if op.KeySource != want {
			t.Errorf("%s key_source = %q, want %q", slug, op.KeySource, want)
		}
		if op.IncludedUsageUSD != nil {
			t.Errorf("%s included_usage_usd = %v, want none (no allowance gate)", slug, *op.IncludedUsageUSD)
		}
		if got := resolved(op); !reflect.DeepEqual(got, limits.Limits{}) {
			t.Errorf("%s limits = %+v, want all thirteen at 0 (unlimited)", slug, got)
		}
	}
}
