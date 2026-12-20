package spend

import (
	"math"
	"os"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/observe"
)

// TestWebSearchFee_OneSearchIsOneCent pins the Butler web search fee (ADR-0071)
// with HARD-CODED expectations: Anthropic bills $10 per 1,000 searches, and the
// search count rides the LLM sink's output-token argument.
func TestWebSearchFee_OneSearchIsOneCent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		searches int
		want     float64
	}{{0, 0}, {1, 0.01}, {3, 0.03}, {30, 0.30}, {1000, 10}} {
		usd, known := llmCostUSD(observe.ProviderAnthropic, WebSearchModel, 0, tc.searches)
		if !known {
			t.Fatal("the web search fee must be a known price, never the conservative fallback")
		}
		if math.Abs(usd-tc.want) > 1e-9 {
			t.Errorf("%d searches = $%v, want $%v", tc.searches, usd, tc.want)
		}
		if got := EstimateLLMUSD(observe.ProviderAnthropic, WebSearchModel, 0, tc.searches); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("EstimateLLMUSD(%d searches) = $%v, want $%v (the Usage Ledger prices through it)", tc.searches, got, tc.want)
		}
	}
	// A unit fee is per unit: tokens passed as input must not add to it.
	if usd, _ := llmCostUSD(observe.ProviderAnthropic, WebSearchModel, 1_000_000, 1); math.Abs(usd-0.01) > 1e-9 {
		t.Errorf("input tokens leaked into the unit fee: $%v", usd)
	}

	// Gemini Google Search grounding: $14 per 1,000 search queries ($0.014/query).
	for _, tc := range []struct {
		searches int
		want     float64
	}{{0, 0}, {1, 0.014}, {3, 0.042}, {1000, 14}} {
		usd, known := llmCostUSD(observe.ProviderGemini, WebSearchModel, 0, tc.searches)
		if !known {
			t.Fatal("the Gemini web search fee must be a known price")
		}
		if math.Abs(usd-tc.want) > 1e-9 {
			t.Errorf("gemini %d searches = $%v, want $%v", tc.searches, usd, tc.want)
		}
	}
	if LLMPriced(observe.ProviderGemini, WebSearchModel) {
		t.Error("LLMPriced(gemini, web_search) = true: the fee must not be offered as a model")
	}
}

// TestWebSearchFeeIsNotAModel pins that the fee lives OUTSIDE the model price
// map. LLMPriced is the gate that lets a model be stored and run on the platform
// key (the provider RPCs and the planning chat ask it); a fee key answering true
// there would make "web_search" a selectable model.
func TestWebSearchFeeIsNotAModel(t *testing.T) {
	t.Parallel()
	if LLMPriced(observe.ProviderAnthropic, WebSearchModel) {
		t.Error("LLMPriced(anthropic, web_search) = true: the fee must not be offered as a model")
	}
	if _, ok := llmPrices[llmKey{observe.ProviderAnthropic, WebSearchModel}]; ok {
		t.Error("web_search has a row in llmPrices; it belongs in unitFeePrices only")
	}
	for key := range unitFeePrices {
		if _, ok := llmPrices[key]; ok {
			t.Errorf("(%s, %s) is in both price maps", key.provider, key.model)
		}
	}
	// The fee is Anthropic's. Another provider under the same model id is an
	// unknown model and falls to the conservative default, loudly.
	if _, known := llmCostUSD(observe.ProviderGroq, WebSearchModel, 0, 1); known {
		t.Error("(groq, web_search) must not be a known price")
	}
}

// TestWebSearchModelTokensArePriced pins that the model the search sub-request
// runs has a real price row: its roughly 15k result tokens per search would
// otherwise be charged at the fallback, fifty times the real input rate.
func TestWebSearchModelTokensArePriced(t *testing.T) {
	t.Parallel()
	usd, known := llmCostUSD(observe.ProviderAnthropic, "claude-haiku-5-5", 15_000, 200)
	if !known {
		t.Fatal("claude-haiku-5-5 has no price row")
	}
	if want := 0.0015 + 0.0001; math.Abs(usd-want) > 1e-9 {
		t.Errorf("15k in + 200 out = $%v, want $%v", usd, want)
	}
}

// TestMeter_WebSearchFeeCountsAgainstTheCap pins that the live session meter
// (the mid-session spend gate) sees the fee at its unit price and without the
// unknown-model warning.
func TestMeter_WebSearchFeeCountsAgainstTheCap(t *testing.T) {
	t.Parallel()
	hard := 0.025
	tripped := false
	m := NewMeter(Caps{HardUSD: &hard}, nil, nil, func() { tripped = true })
	m.LLMTokens(observe.ProviderAnthropic, WebSearchModel, 0, 2)
	if tripped {
		t.Fatal("two searches ($0.02) must not trip a $0.025 cap")
	}
	m.LLMTokens(observe.ProviderAnthropic, WebSearchModel, 0, 1)
	if !tripped {
		t.Error("the third search ($0.03 total) must trip the $0.025 hard cap")
	}
	if len(m.warned) != 0 {
		t.Errorf("the fee was treated as an unknown model: %v", m.warned)
	}
}

// TestWebSearchDocumentedCostMatchesThePriceRows pins the per-search cost the
// operator documents quote to what the meter actually charges. The documents
// once said "$0.01 to $0.02 of Haiku tokens" against a price row that meters a
// tenth of that: an operator reconciling `billing report` against the runbook
// then looks for spend that was never there. Change a price row and this test
// names the documents to change with it.
func TestWebSearchDocumentedCostMatchesThePriceRows(t *testing.T) {
	t.Parallel()
	const model = "claude-haiku-5-5" // anthropic.WebSearchModel; spend does not import the adapter
	perSearch := func(inputTokens int) float64 {
		tokens, known := llmCostUSD(observe.ProviderAnthropic, model, inputTokens, 200)
		if !known {
			t.Fatalf("%s has no price row: every search's tokens would meter at the fallback rate", model)
		}
		return EstimateLLMUSD(observe.ProviderAnthropic, WebSearchModel, 0, 1) + tokens
	}
	// A search reads 5k to 20k input tokens and writes a short answer.
	low, high := perSearch(5_000), perSearch(20_000)
	if low < 0.0105 || high > 0.0125 {
		t.Fatalf("one search meters at $%.4f to $%.4f; the documents say about $0.012: update them and this bound", low, high)
	}
	if session := 30 * high; session < 0.30 || session > 0.40 {
		t.Fatalf("30 searches meter at up to $%.2f; the documents say about $0.35: update them and this bound", session)
	}
	for _, doc := range []string{
		"../../docs/deploy/saas-operations.md",
		"../../docs/configuration.md",
		"../../docs/adr/0071-butler-web-search.md",
		"../../docs/deploy/k3s-proxmox.md",
		"../../deploy/charts/glyphoxa/values.yaml",
	} {
		raw, err := os.ReadFile(doc)
		if err != nil {
			t.Fatalf("read %s: %v", doc, err)
		}
		if !strings.Contains(string(raw), "0.012 per search") {
			t.Errorf("%s does not quote the metered cost (\"0.012 per search\")", doc)
		}
	}
}
