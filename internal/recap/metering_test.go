package recap

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing/billingtest"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/groq"
)

// TestMeteringReportedUsage: a provider-reported EventUsage is recorded verbatim as
// LLMTokens on the recapped provider/model.
func TestMeteringReportedUsage(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	rec := &capRec{}
	factory := func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "recap", usage: &llm.Usage{InputTokens: 321, OutputTokens: 99}}, nil
	}
	eng := NewEngine(st, nil, billingtest.Ungated(), rec, nil, WithProviderFactory(factory))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err != nil {
		t.Fatalf("Recap: %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("LLMTokens calls = %d, want 1", len(rec.calls))
	}
	got := rec.calls[0]
	if got.in != 321 || got.out != 99 {
		t.Errorf("tokens = (%d,%d), want (321,99) from reported usage", got.in, got.out)
	}
	if got.provider != observe.ProviderGemini {
		t.Errorf("provider label = %q, want gemini (default)", got.provider)
	}
}

// TestMeteringEstimateNeverZero: with no EventUsage the engine records a ceil(chars/4)
// estimate per direction, never zero (ADR-0045).
func TestMeteringEstimateNeverZero(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	rec := &capRec{}
	factory := func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "a non-empty recap body"}, nil // no usage
	}
	eng := NewEngine(st, nil, billingtest.Ungated(), rec, nil, WithProviderFactory(factory))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err != nil {
		t.Fatalf("Recap: %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("LLMTokens calls = %d, want 1", len(rec.calls))
	}
	got := rec.calls[0]
	if got.in <= 0 || got.out <= 0 {
		t.Errorf("estimate tokens = (%d,%d), want both > 0 (never zero)", got.in, got.out)
	}
}

// TestMeteringReportedUsageOnError: a call that FAILS mid-stream after the provider
// already reported usage still meters that reported usage (ADR-0045 error rule) — no
// fabricated estimate, but no dropped reported usage either.
func TestMeteringReportedUsageOnError(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	rec := &capRec{}
	factory := func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "partial", usage: &llm.Usage{InputTokens: 7, OutputTokens: 3}, errText: "boom"}, nil
	}
	eng := NewEngine(st, nil, billingtest.Ungated(), rec, nil, WithProviderFactory(factory))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err == nil {
		t.Fatal("Recap err = nil, want the stream error")
	}
	if len(rec.calls) != 1 {
		t.Fatalf("LLMTokens calls = %d, want 1 (reported usage on the failed call)", len(rec.calls))
	}
	if got := rec.calls[0]; got.in != 7 || got.out != 3 {
		t.Errorf("metered (%d,%d), want reported (7,3)", got.in, got.out)
	}
}

// TestMeteringDefaultPathPricesGeminiModel: the default path (no provider config)
// requests AND prices gemini.DefaultModel by name — one id for both, so the spend
// meter never misses (gemini, "") (#272 review, #702 review).
func TestMeteringDefaultPathPricesGeminiModel(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	rec := &capRec{}
	var reqModel string
	factory := func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "recap", capture: func(req llm.Request) { reqModel = req.Model }}, nil
	}
	eng := NewEngine(st, nil, billingtest.Ungated(), rec, nil, WithProviderFactory(factory))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err != nil {
		t.Fatalf("Recap: %v", err)
	}
	if reqModel != gemini.DefaultModel {
		t.Errorf("request model = %q, want %q (the model that is priced)", reqModel, gemini.DefaultModel)
	}
	if len(rec.calls) != 1 || rec.calls[0].model != gemini.DefaultModel {
		t.Errorf("priced model = %q, want gemini.DefaultModel %q", rec.calls[0].model, gemini.DefaultModel)
	}
}

// TestMeteringModellessConfigPricesProviderDefault: a saved LLM config that names
// a provider but no model prices on THAT provider's default model, not on "" (a
// price-map miss charged at the conservative fallback).
func TestMeteringModellessConfigPricesProviderDefault(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	st.byComponent[tenantID] = storage.ProviderConfig{Provider: "groq", CredentialsLast4: "env"}
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	rec := &capRec{}
	factory := func(_, _ string) (llm.Provider, error) { return &stubProvider{text: "recap"}, nil }
	eng := NewEngine(st, nil, billingtest.Ungated(), rec, nil, WithProviderFactory(factory))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err != nil {
		t.Fatalf("Recap: %v", err)
	}
	if len(rec.calls) != 1 || rec.calls[0].model != groq.DefaultModel {
		t.Fatalf("priced calls = %+v, want one priced on %q", rec.calls, groq.DefaultModel)
	}
}

// TestAttributionLogOnFailure: a midway failure still emits the attribution line with
// ok=false, so metered spend is never orphaned (#272 review).
func TestAttributionLogOnFailure(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	eng := NewEngine(st, nil, billingtest.Ungated(), observe.Discard{}, log, WithProviderFactory(func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "partial", usage: &llm.Usage{InputTokens: 4, OutputTokens: 2}, errText: "boom"}, nil
	}))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err == nil {
		t.Fatal("Recap err = nil, want failure")
	}
	out := buf.String()
	if !strings.Contains(out, "recap: llm usage") {
		t.Errorf("no attribution log on failure: %q", out)
	}
	if !strings.Contains(out, "ok=false") {
		t.Errorf("attribution log missing ok=false: %q", out)
	}
	if !strings.Contains(out, sid.String()) {
		t.Errorf("attribution log missing session id: %q", out)
	}
}

// TestAttributionLog: the post-run log line carries the recapped session id and the
// estimated USD.
func TestAttributionLog(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	eng := NewEngine(st, nil, billingtest.Ungated(), observe.Discard{}, log, WithProviderFactory(func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "recap", usage: &llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
	}))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err != nil {
		t.Fatalf("Recap: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "recap: llm usage") {
		t.Errorf("missing attribution log line: %q", out)
	}
	if !strings.Contains(out, sid.String()) {
		t.Errorf("attribution log missing session id: %q", out)
	}
	if !strings.Contains(out, "estimated_usd") {
		t.Errorf("attribution log missing estimated_usd: %q", out)
	}
}

// TestNeverReadsCaps: the Store surface has no spend-cap method, so a recap cannot
// read a tenant cap or gate on it (ADR-0046 is live-session-only). This compiles as
// a structural proof: recap.Store deliberately omits GetTenantSpendCaps, and the
// engine still recaps normally regardless of any caps configured elsewhere.
func TestNeverReadsCaps(t *testing.T) {
	// The interface itself is the assertion — assign the store and confirm no
	// caps-reading method is required to satisfy recap.Store.
	var _ Store = newFakeStore()

	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())
	eng := NewEngine(st, nil, billingtest.Ungated(), observe.Discard{}, nil, WithProviderFactory(okFactory))
	if _, err := eng.Recap(context.Background(), []uuid.UUID{sid}); err != nil {
		t.Fatalf("Recap must succeed without any cap surface: %v", err)
	}
}

// refusingGate is a spend gate past its cap.
type refusingGate struct{}

func (refusingGate) AllowTurn() bool { return false }

// TestRecapChargesTheCallersMeteringFromContext (A1): the engine is one shared
// process-wide value, so a recap run from inside a live session or a chat
// exchange must charge THAT caller's recorder (its spend meter, hard cap and
// Usage Ledger hang off it), not the process recorder the engine was built with.
func TestRecapChargesTheCallersMeteringFromContext(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	process, caller := &capRec{}, &capRec{}
	factory := func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "recap", usage: &llm.Usage{InputTokens: 40, OutputTokens: 9}}, nil
	}
	eng := NewEngine(st, nil, billingtest.Ungated(), process, nil, WithProviderFactory(factory))

	ctx := WithMetering(context.Background(), Metering{Rec: caller})
	if _, err := eng.Recap(ctx, []uuid.UUID{sid}); err != nil {
		t.Fatalf("Recap: %v", err)
	}
	if len(caller.calls) != 1 || caller.calls[0].in != 40 || caller.calls[0].out != 9 {
		t.Errorf("caller's recorder calls = %+v, want the one (40,9) completion", caller.calls)
	}
	if len(process.calls) != 0 {
		t.Errorf("process recorder calls = %+v, want none (the caller's recorder already forwards to it; a second record double counts)", process.calls)
	}
}

// TestRecapRefusedByCallersSpendGate (A1): a caller past its spend cap gets no
// recap, and no LLM call is made on its behalf.
func TestRecapRefusedByCallersSpendGate(t *testing.T) {
	st := newFakeStore()
	tenantID := uuid.New()
	butler := storage.Agent{Role: storage.AgentRoleButler, Persona: "Butler."}
	sid := seedSession(st, tenantID, uuid.New(), "English", butler, time.Now(), sampleLines())

	rec := &capRec{}
	calls := 0
	factory := func(_, _ string) (llm.Provider, error) {
		return &stubProvider{text: "recap", capture: func(llm.Request) { calls++ }}, nil
	}
	eng := NewEngine(st, nil, billingtest.Ungated(), nil, nil, WithProviderFactory(factory))

	ctx := WithMetering(context.Background(), Metering{Rec: rec, Gate: refusingGate{}})
	_, err := eng.Recap(ctx, []uuid.UUID{sid})
	if !errors.Is(err, ErrSpendCapReached) {
		t.Fatalf("Recap err = %v, want ErrSpendCapReached", err)
	}
	if calls != 0 || len(rec.calls) != 0 {
		t.Errorf("provider calls = %d, metered = %+v; want no LLM call past the cap", calls, rec.calls)
	}
}
