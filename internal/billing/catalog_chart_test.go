package billing_test

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// chartValuesPath is the shipped chart's values file, relative to this package.
const chartValuesPath = "../../deploy/charts/glyphoxa/values.yaml"

// TestChartDefaultCatalogParses is the #521 launch-catalog gate: the plan
// catalog the chart ships as its DEFAULT must survive the same strict parser
// `glyphoxa billing plans-sync` runs (ADR-0054) — unknown keys, a bad key
// source, or an allowance on a BYOK tier all fail the sync at deploy time, and
// finding that out during a launch install is far too late.
//
// It also pins the launch posture itself: a platform-keyed trial with a
// configured monthly allowance, and a free BYOK tier for sustained use, both
// free of charge — the public-beta promise the landing page makes.
func TestChartDefaultCatalogParses(t *testing.T) {
	raw, err := os.ReadFile(chartValuesPath)
	if err != nil {
		t.Fatalf("read chart values: %v", err)
	}

	// The chart authors the catalog as YAML under plans.catalog and renders it
	// to JSON in the ConfigMap; do the same round-trip here so this test parses
	// exactly what the cluster would.
	var values struct {
		Plans struct {
			Catalog map[string]any `yaml:"catalog"`
		} `yaml:"plans"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse chart values: %v", err)
	}
	catalogJSON, err := json.Marshal(values.Plans.Catalog)
	if err != nil {
		t.Fatalf("marshal catalog to JSON: %v", err)
	}

	catalog, err := billing.ParseCatalog(catalogJSON)
	if err != nil {
		t.Fatalf("the chart's default plan catalog does not parse: %v\ncatalog: %s", err, catalogJSON)
	}

	bySlug := map[string]billing.Plan{}
	for _, p := range catalog.Plans {
		bySlug[p.Slug] = p
	}

	trial, ok := bySlug["beta-trial"]
	if !ok {
		t.Fatalf("no beta-trial plan in the shipped catalog; got %v", catalog.Plans)
	}
	if trial.KeySource != billing.KeySourcePlatform {
		t.Errorf("beta-trial key_source = %q, want %q — the trial spends the deployment's keys",
			trial.KeySource, billing.KeySourcePlatform)
	}
	if trial.IncludedUsageUSD == nil || *trial.IncludedUsageUSD <= 0 {
		t.Errorf("beta-trial included_usage_usd = %v, want a positive allowance", trial.IncludedUsageUSD)
	}

	byok, ok := bySlug["byok-free"]
	if !ok {
		t.Fatalf("no byok-free plan in the shipped catalog; got %v", catalog.Plans)
	}
	if byok.KeySource != billing.KeySourceBYOK {
		t.Errorf("byok-free key_source = %q, want %q", byok.KeySource, billing.KeySourceBYOK)
	}

	// Nothing in the beta charges money: there is no payment flow to charge it
	// with, so a non-zero price would be a promise signup cannot keep.
	for _, p := range catalog.Plans {
		if p.MonthlyPriceUSD != 0 {
			t.Errorf("plan %q costs %v/month, but the beta bills nobody", p.Slug, p.MonthlyPriceUSD)
		}
	}
}

// TestChartCatalogCarriesPlanLimits pins ADR-0069 S3: both launch Plans state
// all thirteen Plan Limit keys, at the beta defaults, so an operator reading
// values.yaml sees every lever they can lift.
func TestChartCatalogCarriesPlanLimits(t *testing.T) {
	raw, err := os.ReadFile(chartValuesPath)
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Plans struct {
			Catalog map[string]any `yaml:"catalog"`
		} `yaml:"plans"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	catalogJSON, err := json.Marshal(values.Plans.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := billing.ParseCatalog(catalogJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range catalog.Plans {
		for _, r := range limits.Resources() {
			if _, ok := p.Limits[string(r)]; !ok {
				t.Errorf("plan %s does not state %s", p.Slug, r)
			}
		}
		bag, err := p.LimitsJSON()
		if err != nil {
			t.Fatal(err)
		}
		got, err := limits.ParseLimits(bag, limits.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if got != limits.BetaDefaults() {
			t.Errorf("plan %s limits = %+v, want the beta defaults %+v", p.Slug, got, limits.BetaDefaults())
		}
	}
}

// TestCatalogEmptyYAMLLimitIsRefused pins the plans-sync path for an empty
// YAML value: `max_nodes:` renders to JSON null, which must fail the sync
// rather than read as 0 = unlimited (ADR-0069 S3).
func TestCatalogEmptyYAMLLimitIsRefused(t *testing.T) {
	t.Parallel()
	src := `
plans:
  - slug: beta
    display_name: Beta
    key_source: byok
    limits:
      max_nodes:
`
	var catalog map[string]any
	if err := yaml.Unmarshal([]byte(src), &catalog); err != nil {
		t.Fatalf("yaml: %v", err)
	}
	catalogJSON, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("json: %v", err)
	}
	if _, err := billing.ParseCatalog(catalogJSON); err == nil || !strings.Contains(err.Error(), "max_nodes") {
		t.Fatalf("ParseCatalog(%s) err = %v, want a refusal naming max_nodes", catalogJSON, err)
	}
}
