package gemini_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
)

// Compile-time assertion: [gemini.Client] satisfies [llm.Provider], the only
// contract the Agent loop depends on (ADR-0004). The generic OpenAI-compat
// behaviour is covered once in pkg/voice/llm/openaicompat; these tests pin the
// Gemini preset's own defaults and the ADR-0035 thinking-cap knobs.
var _ llm.Provider = (*gemini.Client)(nil)

// sse formats one JSON payload as an OpenAI-compatible SSE "data:" frame.
func sse(data string) string { return "data: " + data + "\n\n" }

func readBody(r *http.Request) []byte {
	defer r.Body.Close()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 1024)
	for {
		n, err := r.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf
		}
	}
}

func drain(ch <-chan llm.StreamEvent) {
	for range ch {
	}
}

// captureServer replies with a single stop frame and stores the request body.
func captureServer(t *testing.T, capture *atomic.Value) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if capture != nil {
			capture.Store(readBody(r))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)))
	}))
}

// TestComplete_GeminiPreset_IncludesStreamOptions pins that the Gemini preset
// asks for stream_options.include_usage so token metering gets exact usage
// counts from Gemini's OpenAI-compatible endpoint.
func TestComplete_GeminiPreset_IncludesStreamOptions(t *testing.T) {
	var capture atomic.Value
	srv := captureServer(t, &capture)
	defer srv.Close()

	c := gemini.New("k", gemini.WithBaseURL(srv.URL))
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	drain(ch)

	raw, _ := capture.Load().([]byte)
	if !strings.Contains(string(raw), `"include_usage":true`) {
		t.Errorf("Gemini preset must request stream_options.include_usage; got %s", raw)
	}
}

// TestNew_NoKey_NoEnv_CompleteReturnsMissingKeyError pins the link-time-safety
// property shared with the anthropic and elevenlabs adapters: New must not panic
// without an API key; the missing-key error surfaces at the first request and
// names GEMINI_API_KEY.
func TestNew_NoKey_NoEnv_CompleteReturnsMissingKeyError(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	c := gemini.New("")
	_, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err == nil {
		t.Fatal("Complete without API key returned nil error")
	}
	for _, must := range []string{"gemini.Complete", "missing API key", "GEMINI_API_KEY"} {
		if !strings.Contains(err.Error(), must) {
			t.Errorf("error %q missing required substring %q", err, must)
		}
	}
}

// TestComplete_GeminiDefaults pins the Gemini preset: the BYOK key rides as an
// Authorization Bearer header, the request targets /chat/completions, and an
// unspecified model falls back to gemini-2.5-flash.
func TestComplete_GeminiDefaults(t *testing.T) {
	var capture, seenAuth, seenPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath.Store(r.URL.Path)
		seenAuth.Store(r.Header.Get("Authorization"))
		capture.Store(readBody(r))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)))
	}))
	defer srv.Close()

	c := gemini.New("expected-key", gemini.WithBaseURL(srv.URL))
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Hello Bart."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	drain(ch)

	if got, _ := seenPath.Load().(string); got != "/chat/completions" {
		t.Errorf("path = %q, want /chat/completions", got)
	}
	if got, _ := seenAuth.Load().(string); got != "Bearer expected-key" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer expected-key")
	}
	if gemini.DefaultModel != "gemini-3.5-flash-lite" {
		t.Errorf("DefaultModel = %q, want gemini-3.5-flash-lite", gemini.DefaultModel)
	}
	if gemini.ChatModel != "gemini-4-hydrogen" {
		t.Errorf("ChatModel = %q, want gemini-4-hydrogen", gemini.ChatModel)
	}
	raw, _ := capture.Load().([]byte)
	var body struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("request body not JSON: %v", err)
	}
	if body.Model != gemini.DefaultModel {
		t.Errorf("default model = %q, want %q", body.Model, gemini.DefaultModel)
	}
}

// thinkingBody is the subset of the request body the thinking-cap tests inspect.
type thinkingBody struct {
	ReasoningEffort string `json:"reasoning_effort"`
	ExtraBody       *struct {
		Google struct {
			ThinkingConfig struct {
				ThinkingBudget int `json:"thinking_budget"`
			} `json:"thinking_config"`
		} `json:"google"`
	} `json:"extra_body"`
}

// captureThinking runs one drained completion against a capturing server built
// from opts and returns the decoded thinking-cap fields of the request body.
func captureThinking(t *testing.T, opts ...gemini.Option) thinkingBody {
	t.Helper()
	var capture atomic.Value
	srv := captureServer(t, &capture)
	defer srv.Close()

	c := gemini.New("k", append([]gemini.Option{gemini.WithBaseURL(srv.URL)}, opts...)...)
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	drain(ch)

	raw, _ := capture.Load().([]byte)
	var body thinkingBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("request body not JSON: %v\nbody: %s", err, raw)
	}
	return body
}

// TestComplete_DefaultCapsThinking pins the ADR-0035 default: a client built with
// no thinking Option still sends reasoning_effort "low" to bound 2.5-flash's
// dynamic thinking wall-time — so prod gets the cap without opting in — and does
// NOT send an extra_body thinking_budget (the two are mutually exclusive on the
// wire). This is the regression guard for "the cap silently stops shipping".
func TestComplete_DefaultCapsThinking(t *testing.T) {
	body := captureThinking(t)
	if body.ReasoningEffort != gemini.DefaultReasoningEffort {
		t.Errorf("reasoning_effort = %q, want default %q", body.ReasoningEffort, gemini.DefaultReasoningEffort)
	}
	if body.ReasoningEffort != "low" {
		t.Errorf("default reasoning_effort = %q, want low", body.ReasoningEffort)
	}
	if body.ExtraBody != nil {
		t.Errorf("extra_body = %+v, want omitted when reasoning_effort drives the cap", body.ExtraBody)
	}
}

// TestComplete_WithReasoningEffort pins the override: a non-empty effort rides as
// the top-level reasoning_effort field, empty sends neither field (model's old
// time-unbounded default), and either way no extra_body is emitted.
func TestComplete_WithReasoningEffort(t *testing.T) {
	for _, effort := range []string{"none", "high"} {
		body := captureThinking(t, gemini.WithReasoningEffort(effort))
		if body.ReasoningEffort != effort {
			t.Errorf("reasoning_effort = %q, want %q", body.ReasoningEffort, effort)
		}
		if body.ExtraBody != nil {
			t.Errorf("effort %q: extra_body = %+v, want omitted", effort, body.ExtraBody)
		}
	}

	// Empty effort disables the cap: neither field is sent.
	body := captureThinking(t, gemini.WithReasoningEffort(""))
	if body.ReasoningEffort != "" {
		t.Errorf("empty effort sent reasoning_effort = %q, want omitted", body.ReasoningEffort)
	}
	if body.ExtraBody != nil {
		t.Errorf("empty effort sent extra_body = %+v, want omitted", body.ExtraBody)
	}
}

// TestComplete_WithThinkingBudget pins the explicit-budget path and its mutual
// exclusivity: a budget rides under extra_body.google.thinking_config.thinking_
// budget and SUPPRESSES reasoning_effort, so the endpoint never receives both (it
// rejects that). A budget of 0 (thinking off) must still be emitted — the nil/0
// distinction is load-bearing.
func TestComplete_WithThinkingBudget(t *testing.T) {
	for _, budget := range []int{0, 512, -1} {
		body := captureThinking(t, gemini.WithThinkingBudget(budget))
		if body.ReasoningEffort != "" {
			t.Errorf("budget %d: reasoning_effort = %q, want omitted (mutually exclusive)", budget, body.ReasoningEffort)
		}
		if body.ExtraBody == nil {
			t.Fatalf("budget %d: extra_body omitted, want thinking_config", budget)
		}
		if got := body.ExtraBody.Google.ThinkingConfig.ThinkingBudget; got != budget {
			t.Errorf("thinking_budget = %d, want %d", got, budget)
		}
	}
}

func TestNormalizeAndFilterModelIDs(t *testing.T) {
	if got := gemini.NormalizeModelID("models/gemini-4-hydrogen"); got != "gemini-4-hydrogen" {
		t.Errorf("NormalizeModelID = %q, want gemini-4-hydrogen", got)
	}
	if got := gemini.NormalizeModelID("gemini-3.5-flash-lite"); got != "gemini-3.5-flash-lite" {
		t.Errorf("NormalizeModelID = %q, want gemini-3.5-flash-lite", got)
	}

	for _, id := range []string{
		"models/gemini-3.5-flash-lite",
		"gemini-4-hydrogen",
		"gemini-4-neon",
		"gemini-4-carbon",
		"gemini-3.8-flash",
		"gemma-4-31b-it",
	} {
		if !gemini.IsTextLLMModel(id) {
			t.Errorf("IsTextLLMModel(%q) = false, want true", id)
		}
	}
	for _, id := range []string{
		"",
		"models/gemini-nano-banana-2.1",
		"gemini-2.5-flash-image",
		"gemini-3.1-flash-lite-image",
		"gemini-3.8-flash-tts",
		"gemini-3.8-flash-lite-tts",
		"gemini-transcribe-1",
		"gemini-transcribe-live-1",
		"gemini-4-live",
		"gemini-embedding-001",
		"gemini-embedding-2",
		"gemini-decision-2",
		"lyria-4",
		"imagen-4.0",
		"veo-3",
		"aqa",
	} {
		if gemini.IsTextLLMModel(id) {
			t.Errorf("IsTextLLMModel(%q) = true, want false", id)
		}
	}
}

// TestComplete_MultiRoundToolCall_PreservesThoughtSignature pins the live
// Gemini 4 planning-chat tool-call loop: round 0 emits a tool call carrying
// `extra_content.google.thought_signature`, and round 1 echoes it verbatim so
// Gemini's OpenAI-compat endpoint accepts the tool result instead of 400ing.
func TestComplete_MultiRoundToolCall_PreservesThoughtSignature(t *testing.T) {
	var round atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if round.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_theme_1","type":"function","function":{"name":"propose_theme","arguments":"{\"prompt\":\"saltmarsh\"}"},"extra_content":{"google":{"thought_signature":"gemini4_opaque_sig"}}}]}}]}`) +
					sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			))
			return
		}
		if !strings.Contains(string(body), `"thought_signature":"gemini4_opaque_sig"`) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`[{"error":{"code":400,"message":"Function call is missing a thought_signature","status":"INVALID_ARGUMENT"}}]`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"Here is your Saltmarsh theme."},"finish_reason":"stop"}]}`)))
	}))
	defer srv.Close()

	c := gemini.New("k", gemini.WithBaseURL(srv.URL), gemini.WithReasoningEffort(gemini.ChatReasoningEffort))

	ch0, err := c.Complete(context.Background(), llm.Request{
		Model:    gemini.ChatModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Propose a Saltmarsh theme."}},
	})
	if err != nil {
		t.Fatalf("round 0 Complete: %v", err)
	}
	var calls []llm.ToolCall
	for ev := range ch0 {
		if ev.Type == llm.EventToolCall {
			calls = append(calls, ev.ToolCall)
		}
	}
	if len(calls) != 1 || calls[0].ID != "call_theme_1" {
		t.Fatalf("round 0 tool calls = %+v, want call_theme_1", calls)
	}

	ch1, err := c.Complete(context.Background(), llm.Request{
		Model: gemini.ChatModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Text: "Propose a Saltmarsh theme."},
			{Role: llm.RoleAssistant, ToolCalls: calls},
			{Role: llm.RoleTool, ToolResults: []llm.ToolResult{{CallID: "call_theme_1", Content: `{"status":"proposed"}`}}},
		},
	})
	if err != nil {
		t.Fatalf("round 1 Complete: %v", err)
	}
	var text strings.Builder
	for ev := range ch1 {
		if ev.Type == llm.EventText {
			text.WriteString(ev.Text)
		}
	}
	if text.String() != "Here is your Saltmarsh theme." {
		t.Errorf("round 1 text = %q, want %q", text.String(), "Here is your Saltmarsh theme.")
	}
}

// TestComplete_GeminiPreset_FoldsSystemMessages pins the ADR-0059 Gemini fix:
// Gemini's OpenAI-compat endpoint overwrites systemInstruction with the last
// role:"system" message, dropping earlier ones. The Gemini preset must fold all
// non-blank RoleSystem messages (e.g. Persona + trailing volatile tail) into a
// single leading "system"-role message while preserving non-system turn order.
func TestComplete_GeminiPreset_FoldsSystemMessages(t *testing.T) {
	var capture atomic.Value
	srv := captureServer(t, &capture)
	defer srv.Close()

	c := gemini.New("k", gemini.WithBaseURL(srv.URL))
	orig := []llm.Message{
		{Role: llm.RoleSystem, Text: "persona"},
		{Role: llm.RoleUser, Text: "hi"},
		{Role: llm.RoleAssistant, Text: "hey"},
		{Role: llm.RoleUser, Text: "q"},
		{Role: llm.RoleSystem, Text: "volatile tail"},
	}
	snapshot := append([]llm.Message(nil), orig...)

	ch, err := c.Complete(context.Background(), llm.Request{Messages: orig})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	drain(ch)

	raw, _ := capture.Load().([]byte)
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("request body not JSON: %v\nbody: %s", err, raw)
	}
	want := []struct{ role, content string }{
		{"system", "persona\n\nvolatile tail"},
		{"user", "hi"},
		{"assistant", "hey"},
		{"user", "q"},
	}
	if len(body.Messages) != len(want) {
		t.Fatalf("len(messages) = %d, want %d\nbody: %s", len(body.Messages), len(want), raw)
	}
	for i, w := range want {
		if body.Messages[i].Role != w.role || body.Messages[i].Content != w.content {
			t.Errorf("messages[%d] = {%q, %q}, want {%q, %q}", i, body.Messages[i].Role, body.Messages[i].Content, w.role, w.content)
		}
	}
	for i := range snapshot {
		if orig[i].Role != snapshot[i].Role || orig[i].Text != snapshot[i].Text {
			t.Errorf("caller messages[%d] mutated: got %+v, want %+v", i, orig[i], snapshot[i])
		}
	}
}

// TestComplete_GeminiPreset_FoldsSystemMessages_MultiRoundToolCalls pins that
// when a voice turn carries a volatile tail AND enters a second tool-call round
// (where assistant tool_calls and RoleTool results follow the tail), Gemini
// folds the system messages into index 0 while preserving exact user/assistant/
// tool ordering and reattaching the thought_signature on round 1.
func TestComplete_GeminiPreset_FoldsSystemMessages_MultiRoundToolCalls(t *testing.T) {
	var round atomic.Int32
	var round1Body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if round.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_kg_1","type":"function","function":{"name":"kg_query","arguments":"{\"q\":\"inn\"}"},"extra_content":{"google":{"thought_signature":"sig_fold_1"}}}]}}]}`) +
					sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			))
			return
		}
		round1Body.Store(body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"Welcome to the Pony."},"finish_reason":"stop"}]}`)))
	}))
	defer srv.Close()

	c := gemini.New("k", gemini.WithBaseURL(srv.URL))
	baseMsgs := []llm.Message{
		{Role: llm.RoleSystem, Text: "persona"},
		{Role: llm.RoleUser, Text: "What inn is this?"},
		{Role: llm.RoleSystem, Text: "volatile tail"},
	}
	ch0, err := c.Complete(context.Background(), llm.Request{Messages: baseMsgs})
	if err != nil {
		t.Fatalf("round 0 Complete: %v", err)
	}
	var calls []llm.ToolCall
	for ev := range ch0 {
		if ev.Type == llm.EventToolCall {
			calls = append(calls, ev.ToolCall)
		}
	}
	if len(calls) != 1 || calls[0].ID != "call_kg_1" {
		t.Fatalf("round 0 calls = %+v, want call_kg_1", calls)
	}

	round1Msgs := append(append([]llm.Message(nil), baseMsgs...),
		llm.Message{Role: llm.RoleAssistant, ToolCalls: calls},
		llm.Message{Role: llm.RoleTool, ToolResults: []llm.ToolResult{{CallID: "call_kg_1", Content: `{"name":"Pony"}`}}},
	)
	ch1, err := c.Complete(context.Background(), llm.Request{Messages: round1Msgs})
	if err != nil {
		t.Fatalf("round 1 Complete: %v", err)
	}
	drain(ch1)

	raw, _ := round1Body.Load().([]byte)
	var body struct {
		Messages []struct {
			Role       string                       `json:"role"`
			Content    string                       `json:"content"`
			ToolCallID string                       `json:"tool_call_id"`
			ToolCalls  []map[string]json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal round 1: %v\nbody: %s", err, raw)
	}
	if len(body.Messages) != 4 {
		t.Fatalf("round 1 len(messages) = %d, want 4\nbody: %s", len(body.Messages), raw)
	}
	if body.Messages[0].Role != "system" || body.Messages[0].Content != "persona\n\nvolatile tail" {
		t.Errorf("messages[0] = {%q, %q}, want folded system", body.Messages[0].Role, body.Messages[0].Content)
	}
	if body.Messages[1].Role != "user" || body.Messages[1].Content != "What inn is this?" {
		t.Errorf("messages[1] = {%q, %q}", body.Messages[1].Role, body.Messages[1].Content)
	}
	if body.Messages[2].Role != "assistant" || len(body.Messages[2].ToolCalls) != 1 {
		t.Fatalf("messages[2] = %+v, want assistant with 1 tool_call", body.Messages[2])
	}
	if got := string(body.Messages[2].ToolCalls[0]["extra_content"]); got != `{"google":{"thought_signature":"sig_fold_1"}}` {
		t.Errorf("replayed extra_content = %s, want thought_signature sig_fold_1", got)
	}
	if body.Messages[3].Role != "tool" || body.Messages[3].ToolCallID != "call_kg_1" || body.Messages[3].Content != `{"name":"Pony"}` {
		t.Errorf("messages[3] = %+v", body.Messages[3])
	}
}
