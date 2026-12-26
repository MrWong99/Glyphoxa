package wirenpc

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agenttool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/retry"
)

// modelCapturingProvider is a keyless streaming [llm.Provider] that records the
// Model of every [llm.Request] it is handed, then streams a trivial done event.
// It lets the engineFactory tests assert the model resolved from provider_config
// reaches the Groq completion request (#227) with no live API.
type modelCapturingProvider struct {
	mu     sync.Mutex
	models []string
	last   llm.Request
}

func (p *modelCapturingProvider) Complete(_ context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	p.models = append(p.models, req.Model)
	p.last = req
	p.mu.Unlock()
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		ch <- llm.StreamEvent{Type: llm.EventText, Text: "ok"}
		ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "end_turn"}
	}()
	return ch, nil
}

func (p *modelCapturingProvider) lastModel(t *testing.T) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.models) == 0 {
		t.Fatal("provider.Complete was never called")
	}
	return p.models[len(p.models)-1]
}

// generateOnce drives one Agent turn through an engine so the provider records
// the request it carried. rec/provName label the LLM spans (#272).
func generateOnce(t *testing.T, spec npcSpec, prov llm.Provider, rec observe.StageRecorder, provName observe.Provider) {
	t.Helper()
	factory := engineFactory(prov, tool.NewRegistry(), "en", rec, provName, retry.Policy{})
	eng := factory(spec)
	if _, err := eng.Generate(context.Background(), []llm.Message{
		{Role: llm.RoleSystem, Text: "You are Bart."},
		{Role: llm.RoleUser, Text: "Hello."},
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
}

// labelCapturingRecorder records the provider label the engine tags its LLM spans
// with, so the metrics-label threading (#272) is asserted without Prometheus.
type labelCapturingRecorder struct {
	observe.Discard
	roundProvider  observe.Provider
	tokensProvider observe.Provider
	tokensModel    string
}

func (r *labelCapturingRecorder) LLMRound(p observe.Provider, _ int, _ bool, _ time.Duration) {
	r.roundProvider = p
}

func (r *labelCapturingRecorder) LLMTokens(p observe.Provider, model string, _, _ int) {
	r.tokensProvider = p
	r.tokensModel = model
}

// TestEngineFactory_ThreadsConfiguredModel is the #227 unit pin: the model on the
// npcSpec (resolved from provider_config) is the model the Groq request carries.
func TestEngineFactory_ThreadsConfiguredModel(t *testing.T) {
	prov := &modelCapturingProvider{}
	generateOnce(t, npcSpec{agentID: "bart", name: "Bart", model: "meta-llama/llama-4-scout-17b-16e-instruct"}, prov, observe.Discard{}, observe.ProviderGroq)
	if got := prov.lastModel(t); got != "meta-llama/llama-4-scout-17b-16e-instruct" {
		t.Errorf("request model = %q, want the configured model", got)
	}
}

// TestEngineFactory_LabelsMetricsWithProvider is the #272 guard: the provider label
// engineFactory is built with reaches the LLM span metrics AND the token/price sink,
// so a non-Groq voice session is not mispriced as groq. Without the threading the
// engine hardcoded observe.ProviderGroq and this fails.
func TestEngineFactory_LabelsMetricsWithProvider(t *testing.T) {
	prov := &modelCapturingProvider{}
	rec := &labelCapturingRecorder{}
	generateOnce(t, npcSpec{agentID: "bart", name: "Bart", model: "claude-x"}, prov, rec, observe.ProviderAnthropic)
	if rec.roundProvider != observe.ProviderAnthropic {
		t.Errorf("LLMRound provider = %q, want anthropic", rec.roundProvider)
	}
	if rec.tokensProvider != observe.ProviderAnthropic {
		t.Errorf("LLMTokens provider = %q, want anthropic", rec.tokensProvider)
	}
	if rec.tokensModel != "claude-x" {
		t.Errorf("LLMTokens model = %q, want claude-x", rec.tokensModel)
	}
}

// TestEngineFactory_EmptyModelFlowsThrough pins the fallback contract: an empty
// spec.model is passed through as "" at the wirenpc layer (NO fallback code
// here), leaving the openaicompat adapter to fill its provider default. This
// keeps the "empty → provider default" behavior with zero duplicated defaulting.
func TestEngineFactory_EmptyModelFlowsThrough(t *testing.T) {
	prov := &modelCapturingProvider{}
	generateOnce(t, npcSpec{agentID: "bart", name: "Bart", model: ""}, prov, observe.Discard{}, observe.ProviderGroq)
	if got := prov.lastModel(t); got != "" {
		t.Errorf("request model = %q, want empty (adapter fills the default)", got)
	}
}

// stubProposalTool is a [tool.ProposalMediated] stand-in for remember_knowledge:
// the only Tools the reply_complete mark is spliced onto (#687).
type stubProposalTool struct{}

func (stubProposalTool) Name() string        { return "remember_knowledge" }
func (stubProposalTool) Description() string { return "Remember a fact." }
func (stubProposalTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string"}},"required":["kind"]}`)
}
func (stubProposalTool) ReadOnly() bool         { return false }
func (stubProposalTool) SupportsScope() bool    { return false }
func (stubProposalTool) ProposalMediated() bool { return true }
func (stubProposalTool) Execute(context.Context, json.RawMessage, any) (string, error) {
	return "noted", nil
}

// declaredSchema runs one turn through an engine built by engineFactory with
// opts and returns the remember_knowledge schema the request declared.
func declaredSchema(t *testing.T, opts ...agenttool.EngineOption) string {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(stubProposalTool{}); err != nil {
		t.Fatal(err)
	}
	prov := &modelCapturingProvider{}
	eng := engineFactory(prov, reg, "en", observe.Discard{}, observe.ProviderGroq, retry.Policy{}, opts...)(npcSpec{agentID: "flo", name: "Flo", grants: []tool.Grant{{ToolName: "remember_knowledge"}}})
	if _, err := eng.Generate(context.Background(), []llm.Message{
		{Role: llm.RoleSystem, Text: "You are Flo."},
		{Role: llm.RoleUser, Text: "Remember: I owe you two silver."},
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	for _, d := range prov.last.Tools {
		if d.Name == "remember_knowledge" {
			return string(d.InputSchema)
		}
	}
	t.Fatalf("request declared no remember_knowledge (tools: %+v)", prov.last.Tools)
	return ""
}

// TestEngineFactory_ReplyCompleteMarkOption pins the engine half of the #687
// wiring: extra options reach agenttool.NewEngine, so an engine built with
// WithReplyCompleteMark declares the mark on its proposal Tool and one built
// without it keeps the pre-#687 declared bytes.
func TestEngineFactory_ReplyCompleteMarkOption(t *testing.T) {
	if got := declaredSchema(t, agenttool.WithReplyCompleteMark()); !strings.Contains(got, "reply_complete") {
		t.Errorf("with WithReplyCompleteMark: schema = %s, want reply_complete declared", got)
	}
	if got := declaredSchema(t); strings.Contains(got, "reply_complete") {
		t.Errorf("without the option: schema = %s, want no reply_complete", got)
	}
}

// declaredTools runs one turn of utterance through an engine built by
// engineFactory over the built-in registry and returns the Tool names the
// request declared.
func declaredTools(t *testing.T, spec npcSpec, utterance string) []string {
	t.Helper()
	prov := &modelCapturingProvider{}
	eng := engineFactory(prov, tool.BuiltinRegistry(tool.Deps{}), "en", observe.Discard{}, observe.ProviderGroq, retry.Policy{})(spec)
	if _, err := eng.Generate(context.Background(), []llm.Message{
		{Role: llm.RoleSystem, Text: "You are Glyphoxa."},
		{Role: llm.RoleUser, Text: utterance},
	}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	names := make([]string, 0, len(prov.last.Tools))
	for _, d := range prov.last.Tools {
		names = append(names, d.Name)
	}
	return names
}

// TestEngineFactory_ButlerWebSearchDeclarations pins the whole ADR-0071 chain as
// a session builds it: hydrated grants → scopeGrants → engineFactory → what the
// model is shown. The Butler sees web_search only with a backend AND on a
// lookup ask; an opted-in Character NPC sees web_search on every turn when a
// backend is offered, and never when no backend resolves.
func TestEngineFactory_ButlerWebSearchDeclarations(t *testing.T) {
	const lookup = "GM: Glyphoxa, look up how grappling works."
	const plain = "GM: Glyphoxa, who is Lady Veyra?"
	roster := func(offered bool) []npcSpec {
		return scopeGrants([]npcSpec{
			{agentID: "bart", name: "Bart", role: "character", grants: []tool.Grant{{ToolName: "recap"}, {ToolName: tool.WebSearchName}}},
			{agentID: "butler", name: "Glyphoxa", role: "butler", grants: []tool.Grant{{ToolName: "recap"}, {ToolName: tool.WebSearchName}}},
		}, offered)
	}
	for _, tc := range []struct {
		name      string
		offered   bool
		spec      int
		utterance string
		want      string
	}{
		{"butler, backend, lookup ask", true, 1, lookup, "recap,web_search"},
		{"butler, backend, plain question", true, 1, plain, "recap"},
		{"butler, no backend, lookup ask", false, 1, lookup, "recap"},
		{"character with opt-in grant, lookup ask", true, 0, lookup, "recap,web_search"},
		{"character with opt-in grant, plain question (ungated)", true, 0, plain, "recap,web_search"},
		{"character with opt-in grant, no backend", false, 0, plain, "recap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(declaredTools(t, roster(tc.offered)[tc.spec], tc.utterance), ",")
			if got != tc.want {
				t.Errorf("declared tools = %q, want %q", got, tc.want)
			}
		})
	}
}
