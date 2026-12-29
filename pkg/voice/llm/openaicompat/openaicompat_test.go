package openaicompat_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/openaicompat"
	"github.com/MrWong99/Glyphoxa/pkg/voice/providererr"
	"github.com/MrWong99/Glyphoxa/pkg/voice/retry"
)

// Compile-time assertion: [openaicompat.Client] satisfies [llm.Provider], the
// only contract the Agent loop depends on — so every preset (groq, gemini, …)
// swaps in behind this interface with no rework (ADR-0004).
var _ llm.Provider = (*openaicompat.Client)(nil)

// newClient builds a keyed adapter pointed at srv with a stable provider name and
// model, plus any extra options the test needs.
func newClient(srv string, opts ...openaicompat.Option) *openaicompat.Client {
	base := []openaicompat.Option{
		openaicompat.WithProviderName("test"),
		openaicompat.WithAPIKey("k"),
		openaicompat.WithBaseURL(srv),
		openaicompat.WithModel("test-model"),
	}
	return openaicompat.New(append(base, opts...)...)
}

// sseServer returns an httptest server that replies to /chat/completions with the
// given pre-built SSE chunk lines, captures the request body for assertions, and
// runs without any API key reaching a live endpoint (the cassette-replay posture
// per ADR-0021).
func sseServer(t *testing.T, capture *atomic.Value, events ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		if capture != nil {
			capture.Store(body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for _, ev := range events {
			_, _ = w.Write([]byte(ev))
		}
	}))
}

func readBody(r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 1024)
	for {
		n, err := r.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf, nil
		}
	}
}

// collect drains a completion stream into a slice for assertion.
func collect(t *testing.T, ch <-chan llm.StreamEvent) []llm.StreamEvent {
	t.Helper()
	var out []llm.StreamEvent
	for ev := range ch {
		out = append(out, ev)
	}
	return out
}

// sse formats one JSON payload as an OpenAI-compatible SSE "data:" frame.
func sse(data string) string { return "data: " + data + "\n\n" }

// captureBody runs one drained completion against a capturing server and returns
// the raw request body for wire assertions.
func captureBody(t *testing.T, req llm.Request, opts ...openaicompat.Option) []byte {
	t.Helper()
	var capture atomic.Value
	srv := sseServer(t, &capture, sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`))
	defer srv.Close()
	c := newClient(srv.URL, opts...)
	ch, err := c.Complete(context.Background(), req)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	collect(t, ch)
	raw, _ := capture.Load().([]byte)
	return raw
}

// TestComplete_IncludeUsage_SetsStreamOptionsOnWire pins the #127 preset gate: with
// WithIncludeUsage the request carries stream_options.include_usage=true (so the
// trailing usage chunk is emitted); without it the field is omitted entirely — a
// gateway that rejects stream_options would otherwise 400 every turn (ADR-0045).
func TestComplete_IncludeUsage_SetsStreamOptionsOnWire(t *testing.T) {
	req := llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}}}

	on := captureBody(t, req, openaicompat.WithIncludeUsage(true))
	var body struct {
		StreamOptions *struct {
			IncludeUsage *bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(on, &body); err != nil {
		t.Fatalf("request body not JSON: %v\n%s", err, on)
	}
	if body.StreamOptions == nil || body.StreamOptions.IncludeUsage == nil || !*body.StreamOptions.IncludeUsage {
		t.Errorf("with WithIncludeUsage the wire must carry stream_options.include_usage=true; got %s", on)
	}

	off := captureBody(t, req) // default: no include-usage
	if strings.Contains(string(off), "stream_options") {
		t.Errorf("without WithIncludeUsage the wire must omit stream_options entirely; got %s", off)
	}
}

// TestComplete_TrailingUsageChunk_EmitsEventUsage is THE hoisted-capture regression
// trap (#127): the final usage chunk arrives with an empty choices array. The
// chunk loop's len(choices)==0 continue guard would silently swallow it, so usage
// must be captured BEFORE that guard. One EventUsage with the reported tokens must
// reach the consumer.
func TestComplete_TrailingUsageChunk_EmitsEventUsage(t *testing.T) {
	srv := sseServer(t, nil,
		sse(`{"choices":[{"delta":{"content":"Hi"},"finish_reason":null}]}`),
		sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`),
		// Trailing usage chunk: empty choices, non-null usage.
		sse(`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}`),
	)
	defer srv.Close()

	c := newClient(srv.URL, openaicompat.WithIncludeUsage(true))
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Greet me."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var usageCount int
	usageIdx, doneIdx := -1, -1
	for i, ev := range collect(t, ch) {
		switch ev.Type {
		case llm.EventUsage:
			usageCount++
			usageIdx = i
			if ev.Usage.InputTokens != 100 || ev.Usage.OutputTokens != 50 {
				t.Errorf("usage = %+v, want {InputTokens:100, OutputTokens:50}", ev.Usage)
			}
		case llm.EventDone:
			doneIdx = i
		}
	}
	if usageCount != 1 {
		t.Fatalf("EventUsage count = %d, want exactly 1 (the trailing empty-choices chunk must not be swallowed)", usageCount)
	}
	if doneIdx < 0 || usageIdx >= doneIdx {
		t.Errorf("EventUsage index = %d, EventDone index = %d; want EventUsage before EventDone", usageIdx, doneIdx)
	}
}

// TestComplete_CumulativeUsageChunks_EmitsFinalEventUsage is the #804 regression
// test: Gemini's OpenAI-compatible endpoint emits cumulative usage on every SSE
// chunk starting with the first token (e.g. completion_tokens: 1). Latching on
// the first non-zero chunk under-counts output tokens. Exactly one EventUsage
// carrying the final non-zero totals must be emitted before EventDone.
func TestComplete_CumulativeUsageChunks_EmitsFinalEventUsage(t *testing.T) {
	srv := sseServer(t, nil,
		sse(`{"choices":[{"delta":{"content":"The"},"finish_reason":null}],"usage":{"prompt_tokens":1248,"completion_tokens":1,"total_tokens":1249}}`),
		sse(`{"choices":[{"delta":{"content":" tavern"},"finish_reason":null}],"usage":{"prompt_tokens":1248,"completion_tokens":4,"total_tokens":1252}}`),
		sse(`{"choices":[{"delta":{"content":" burns."},"finish_reason":"stop"}],"usage":{"prompt_tokens":1248,"completion_tokens":87,"total_tokens":1335}}`),
		// A trailing zero-usage chunk must not clobber the last non-zero totals.
		sse(`{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`),
	)
	defer srv.Close()

	c := newClient(srv.URL, openaicompat.WithIncludeUsage(true))
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Describe the scene."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var text strings.Builder
	var usageCount int
	usageIdx, doneIdx := -1, -1
	for i, ev := range collect(t, ch) {
		switch ev.Type {
		case llm.EventText:
			text.WriteString(ev.Text)
		case llm.EventUsage:
			usageCount++
			usageIdx = i
			if ev.Usage.InputTokens != 1248 || ev.Usage.OutputTokens != 87 {
				t.Errorf("usage = %+v, want {InputTokens:1248, OutputTokens:87}", ev.Usage)
			}
		case llm.EventDone:
			doneIdx = i
		}
	}
	if got := text.String(); got != "The tavern burns." {
		t.Errorf("accumulated text = %q, want %q", got, "The tavern burns.")
	}
	if usageCount != 1 {
		t.Fatalf("EventUsage count = %d, want exactly 1", usageCount)
	}
	if doneIdx < 0 || usageIdx >= doneIdx {
		t.Errorf("EventUsage index = %d, EventDone index = %d; want EventUsage before EventDone", usageIdx, doneIdx)
	}
}

// TestComplete_SplitUsageChunks_PreservesPromptTokens pins that gateways
// reporting prompt_tokens on an early chunk and completion_tokens on a later
// chunk (with prompt_tokens: 0) do not clobber InputTokens back to 0.
func TestComplete_SplitUsageChunks_PreservesPromptTokens(t *testing.T) {
	srv := sseServer(t, nil,
		sse(`{"choices":[{"delta":{"content":"Hi"},"finish_reason":null}],"usage":{"prompt_tokens":900,"completion_tokens":0,"total_tokens":900}}`),
		sse(`{"choices":[{"delta":{"content":" there."},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":42,"total_tokens":42}}`),
		sse(`{"choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`),
	)
	defer srv.Close()

	c := newClient(srv.URL, openaicompat.WithIncludeUsage(true))
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Hello."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var usageCount int
	var gotUsage llm.Usage
	usageIdx, doneIdx := -1, -1
	for i, ev := range collect(t, ch) {
		switch ev.Type {
		case llm.EventUsage:
			usageCount++
			usageIdx = i
			gotUsage = ev.Usage
		case llm.EventDone:
			doneIdx = i
		}
	}
	if usageCount != 1 {
		t.Fatalf("EventUsage count = %d, want 1", usageCount)
	}
	if gotUsage.InputTokens != 900 || gotUsage.OutputTokens != 42 {
		t.Errorf("usage = %+v, want {InputTokens:900, OutputTokens:42}", gotUsage)
	}
	if doneIdx < 0 || usageIdx >= doneIdx {
		t.Errorf("EventUsage index = %d, EventDone index = %d; want EventUsage before EventDone", usageIdx, doneIdx)
	}
}

// TestComplete_StreamErrorAfterUsage_EmitsLastUsageBeforeError pins that a
// truncated/errored stream still reports the latest observed cumulative usage
// before the terminal EventError (#804), and never emits EventDone.
func TestComplete_StreamErrorAfterUsage_EmitsLastUsageBeforeError(t *testing.T) {
	srv := sseServer(t, nil,
		sse(`{"choices":[{"delta":{"content":"First"},"finish_reason":null}],"usage":{"prompt_tokens":500,"completion_tokens":3,"total_tokens":503}}`),
		sse(`{"choices":[{"delta":{"content":" second"},"finish_reason":null}],"usage":{"prompt_tokens":500,"completion_tokens":19,"total_tokens":519}}`),
		sse(`{"error":{"message":"upstream reset","code":"internal_error"}}`),
	)
	defer srv.Close()

	c := newClient(srv.URL, openaicompat.WithIncludeUsage(true))
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Speak."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var usageCount int
	usageIdx, errIdx := -1, -1
	for i, ev := range collect(t, ch) {
		switch ev.Type {
		case llm.EventUsage:
			usageCount++
			usageIdx = i
			if ev.Usage.InputTokens != 500 || ev.Usage.OutputTokens != 19 {
				t.Errorf("usage = %+v, want {InputTokens:500, OutputTokens:19}", ev.Usage)
			}
		case llm.EventError:
			errIdx = i
		case llm.EventDone:
			t.Error("stream emitted EventDone despite upstream error")
		}
	}
	if usageCount != 1 {
		t.Fatalf("EventUsage count = %d, want exactly 1", usageCount)
	}
	if errIdx < 0 || usageIdx >= errIdx {
		t.Errorf("EventUsage index = %d, EventError index = %d; want EventUsage before EventError", usageIdx, errIdx)
	}
}

// TestNew_NoKey_CompleteReturnsMissingKeyError pins the link-time-safety property
// shared with the anthropic and elevenlabs adapters: New must not panic without
// an API key; the missing-key error surfaces at the first request and names both
// the provider and the configured env-var hint.
func TestNew_NoKey_CompleteReturnsMissingKeyError(t *testing.T) {
	c := openaicompat.New(
		openaicompat.WithProviderName("test"),
		openaicompat.WithAPIKeyEnv("TEST_API_KEY"),
	)
	_, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err == nil {
		t.Fatal("Complete without API key returned nil error")
	}
	for _, must := range []string{"test.Complete", "missing API key", "TEST_API_KEY"} {
		if !strings.Contains(err.Error(), must) {
			t.Errorf("error %q missing required substring %q", err, must)
		}
	}
}

// TestNew_NoBaseURL_DoesNotInheritEnv pins the base-URL half of the "never falls
// back to OPENAI_*" invariant: a client built without a base URL must NOT inherit
// OPENAI_BASE_URL from the environment (which would misroute a BYOK key to the
// wrong vendor). With the base URL pinned unconditionally an empty value fails
// loudly instead, and the env-named server is never contacted.
func TestNew_NoBaseURL_DoesNotInheritEnv(t *testing.T) {
	var hit atomic.Bool
	envSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Store(true)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)))
	}))
	defer envSrv.Close()
	t.Setenv("OPENAI_BASE_URL", envSrv.URL)

	c := openaicompat.New(openaicompat.WithProviderName("test"), openaicompat.WithAPIKey("k"))
	_, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err == nil {
		t.Error("Complete with no base URL returned nil error, want a loud failure")
	}
	if hit.Load() {
		t.Error("request reached the OPENAI_BASE_URL server — base URL was not pinned")
	}
}

// TestComplete_EmptyMessages_ReturnsError pins that a request with no messages
// fails before any network call rather than sending an empty conversation.
func TestComplete_EmptyMessages_ReturnsError(t *testing.T) {
	srv := sseServer(t, nil, sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`))
	defer srv.Close()
	c := newClient(srv.URL)
	if _, err := c.Complete(context.Background(), llm.Request{}); err == nil {
		t.Fatal("Complete with no messages returned nil error")
	}
}

// TestComplete_TextStream_AccumulatesDeltas pins the smallest end-to-end loop: a
// text-only completion streams content deltas that decode to ordered
// [llm.EventText] values, terminated by an [llm.EventDone] carrying the
// finish_reason. The terminal "[DONE]" sentinel must not surface as an event.
func TestComplete_TextStream_AccumulatesDeltas(t *testing.T) {
	srv := sseServer(t, nil,
		sse(`{"choices":[{"delta":{"role":"assistant","content":""}}]}`),
		sse(`{"choices":[{"delta":{"content":"Hello"}}]}`),
		sse(`{"choices":[{"delta":{"content":", traveler."}}]}`),
		sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`),
		"data: [DONE]\n\n",
	)
	defer srv.Close()

	c := newClient(srv.URL)
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Greet me."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var text strings.Builder
	var sawDone bool
	for _, ev := range collect(t, ch) {
		switch ev.Type {
		case llm.EventText:
			text.WriteString(ev.Text)
		case llm.EventDone:
			sawDone = true
			if ev.StopReason != "stop" {
				t.Errorf("stop reason = %q, want stop", ev.StopReason)
			}
		}
	}
	if got := text.String(); got != "Hello, traveler." {
		t.Errorf("accumulated text = %q, want %q", got, "Hello, traveler.")
	}
	if !sawDone {
		t.Error("no EventDone in stream")
	}
}

// TestComplete_ToolUseStream_DecodesCall pins the tool-use decode (the ADR-0028
// seam): a first delta carrying the tool_calls index/id/name, a run of deltas
// appending function.arguments fragments, and the finish_reason "tool_calls"
// produce exactly one [llm.EventToolCall] with the id, name, and reassembled JSON
// input. This is the most important thing to pin per ADR-0021's LLM cassette
// policy — the id is what correlates the later tool result.
func TestComplete_ToolUseStream_DecodesCall(t *testing.T) {
	srv := sseServer(t, nil,
		sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"dice","arguments":""}}]}}]}`),
		sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"notation\""}}]}}]}`),
		sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":":\"1d20\"}"}}]}}]}`),
		sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
		"data: [DONE]\n\n",
	)
	defer srv.Close()

	c := newClient(srv.URL)
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "roll a d20"}},
		Tools: []llm.ToolDef{{
			Name:        "dice",
			Description: "Roll dice",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"notation":{"type":"string"}}}`),
		}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var calls []llm.ToolCall
	var stop string
	for _, ev := range collect(t, ch) {
		switch ev.Type {
		case llm.EventToolCall:
			calls = append(calls, ev.ToolCall)
		case llm.EventDone:
			stop = ev.StopReason
		}
	}
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
	tc := calls[0]
	if tc.ID != "call_9" || tc.Name != "dice" {
		t.Errorf("tool call id/name = %q/%q, want call_9/dice", tc.ID, tc.Name)
	}
	// Assert the JSON parses and round-trips the field, not the raw bytes — the
	// reassembled string must be valid JSON.
	var args struct {
		Notation string `json:"notation"`
	}
	if err := json.Unmarshal(tc.Input, &args); err != nil {
		t.Fatalf("tool input %q is not valid JSON: %v", tc.Input, err)
	}
	if args.Notation != "1d20" {
		t.Errorf("tool input notation = %q, want 1d20", args.Notation)
	}
	if stop != "tool_calls" {
		t.Errorf("stop reason = %q, want tool_calls", stop)
	}
}

// TestComplete_RequestShape_PinsBodyAndHeaders is the adapter↔OpenAI-compat API
// contract: the request must carry the BYOK key in an Authorization Bearer
// header, target /chat/completions, send stream=true, the system prompt as a
// "system"-role message (NOT lifted out, unlike Anthropic), the user text as a
// user message, and the tools array as function tools with tool_choice "auto".
func TestComplete_RequestShape_PinsBodyAndHeaders(t *testing.T) {
	var capture atomic.Value
	var seenAuth atomic.Value
	var seenPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		seenPath.Store(r.URL.Path)
		seenAuth.Store(r.Header.Get("Authorization"))
		body, _ := readBody(r)
		capture.Store(body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)))
	}))
	defer srv.Close()

	c := openaicompat.New(
		openaicompat.WithProviderName("test"),
		openaicompat.WithAPIKey("expected-key"),
		openaicompat.WithBaseURL(srv.URL),
		openaicompat.WithModel("default-model"),
	)
	ch, err := c.Complete(context.Background(), llm.Request{
		Model:     "override-model",
		MaxTokens: 256,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Text: "You are Bart the innkeeper."},
			{Role: llm.RoleUser, Text: "Hello Bart."},
		},
		Tools: []llm.ToolDef{{Name: "dice", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	collect(t, ch)

	if got, _ := seenPath.Load().(string); got != "/chat/completions" {
		t.Errorf("path = %q, want /chat/completions", got)
	}
	if got, _ := seenAuth.Load().(string); got != "Bearer expected-key" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer expected-key")
	}

	raw, _ := capture.Load().([]byte)
	var body struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		Stream    bool   `json:"stream"`
		Messages  []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
		ToolChoice string `json:"tool_choice"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("request body not JSON: %v\nbody: %s", err, raw)
	}
	if body.Model != "override-model" {
		t.Errorf("model = %q, want override-model (per-call wins)", body.Model)
	}
	if body.MaxTokens != 256 {
		t.Errorf("max_tokens = %d, want 256", body.MaxTokens)
	}
	if !body.Stream {
		t.Error("stream = false, want true")
	}
	if len(body.Messages) != 2 {
		t.Fatalf("messages = %+v, want two (system, user)", body.Messages)
	}
	if body.Messages[0].Role != "system" || body.Messages[0].Content != "You are Bart the innkeeper." {
		t.Errorf("messages[0] = %+v, want system role with the Persona text", body.Messages[0])
	}
	if body.Messages[1].Role != "user" || body.Messages[1].Content != "Hello Bart." {
		t.Errorf("messages[1] = %+v, want user role 'Hello Bart.'", body.Messages[1])
	}
	if len(body.Tools) != 1 || body.Tools[0].Type != "function" || body.Tools[0].Function.Name != "dice" {
		t.Errorf("tools = %+v, want one function tool named dice", body.Tools)
	}
	if body.ToolChoice != "auto" {
		t.Errorf("tool_choice = %q, want auto when tools present", body.ToolChoice)
	}
}

// TestComplete_ToolChoice_SerializesModes pins the #398/#399 per-round knob on the
// OpenAI-compat wire: the zero value stays "auto" (byte-identical to pre-#398, so
// every existing turn is unchanged), "none"/"required" serialize as bare strings,
// and the pinned-Tool mode serializes as the named-function object. tool_choice is
// only present when tools are declared.
func TestComplete_ToolChoice_SerializesModes(t *testing.T) {
	reqWith := func(tc llm.ToolChoice) llm.Request {
		return llm.Request{
			Messages:   []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
			Tools:      []llm.ToolDef{{Name: "dice", InputSchema: json.RawMessage(`{"type":"object"}`)}},
			ToolChoice: tc,
		}
	}
	// scalar decodes tool_choice when it is a bare string ("auto"/"none"/"required").
	scalar := func(t *testing.T, raw []byte) string {
		t.Helper()
		var body struct {
			ToolChoice string `json:"tool_choice"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("tool_choice not a scalar string: %v\nbody: %s", err, raw)
		}
		return body.ToolChoice
	}

	if got := scalar(t, captureBody(t, reqWith(llm.ToolChoice{}))); got != "auto" {
		t.Errorf("zero ToolChoice → tool_choice = %q, want auto (unchanged wire)", got)
	}
	if got := scalar(t, captureBody(t, reqWith(llm.ToolChoice{Mode: llm.ToolChoiceNone}))); got != "none" {
		t.Errorf("None → tool_choice = %q, want none", got)
	}
	if got := scalar(t, captureBody(t, reqWith(llm.ToolChoice{Mode: llm.ToolChoiceRequired}))); got != "required" {
		t.Errorf("Required → tool_choice = %q, want required", got)
	}

	// Tool mode: the named-function object union.
	var namedBody struct {
		ToolChoice struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tool_choice"`
	}
	raw := captureBody(t, reqWith(llm.ToolChoice{Mode: llm.ToolChoiceTool, Tool: "dice"}))
	if err := json.Unmarshal(raw, &namedBody); err != nil {
		t.Fatalf("named tool_choice not an object: %v\nbody: %s", err, raw)
	}
	if namedBody.ToolChoice.Type != "function" || namedBody.ToolChoice.Function.Name != "dice" {
		t.Errorf("Tool mode → tool_choice = %+v, want {function, dice}", namedBody.ToolChoice)
	}

	// No tools declared: tool_choice must be absent even if a mode is set.
	noTools := captureBody(t, llm.Request{
		Messages:   []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
		ToolChoice: llm.ToolChoice{Mode: llm.ToolChoiceRequired},
	})
	if strings.Contains(string(noTools), "tool_choice") {
		t.Errorf("tool_choice present with no tools declared; got %s", noTools)
	}
}

// TestComplete_ModelSelection pins the configurable-model contract: with no
// per-call override the body carries the constructor default; a non-empty
// [llm.Request.Model] wins over it.
func TestComplete_ModelSelection(t *testing.T) {
	model := func(t *testing.T, reqModel string) string {
		t.Helper()
		raw := captureBody(t, llm.Request{
			Model:    reqModel,
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
		})
		var body struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("request body not JSON: %v", err)
		}
		return body.Model
	}
	if got := model(t, ""); got != "test-model" {
		t.Errorf("default model = %q, want test-model", got)
	}
	if got := model(t, "per-call"); got != "per-call" {
		t.Errorf("per-call model = %q, want per-call", got)
	}
}

// TestComplete_ToolResultRoundTrip_MapsToToolRoleMessages pins the ADR-0028 return
// path for the OpenAI-compat wire shape: a [llm.RoleTool] message must serialize
// as one tool-role message PER result, each keyed by its tool_call_id — OpenAI's
// shape, where parallel results are SEPARATE messages (in contrast to Anthropic's
// single message with multiple blocks). The id is the correlation key the live
// tool loop depends on.
func TestComplete_ToolResultRoundTrip_MapsToToolRoleMessages(t *testing.T) {
	raw := captureBody(t, llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleUser, Text: "roll a d20 and a d6"},
			{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
				{ID: "call_9", Name: "dice", Input: json.RawMessage(`{"notation":"1d20"}`)},
				{ID: "call_10", Name: "dice", Input: json.RawMessage(`{"notation":"1d6"}`)},
			}},
			{Role: llm.RoleTool, ToolResults: []llm.ToolResult{
				{CallID: "call_9", Content: "17"},
				{CallID: "call_10", Content: "4"},
			}},
		},
	})

	var body struct {
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("request body not JSON: %v", err)
	}
	// user, assistant(tool_calls), tool(call_9), tool(call_10) = 4 messages.
	if len(body.Messages) != 4 {
		t.Fatalf("got %d messages, want 4 (user, assistant, tool, tool)", len(body.Messages))
	}
	asst := body.Messages[1]
	if asst.Role != "assistant" || len(asst.ToolCalls) != 2 {
		t.Fatalf("messages[1] = %+v, want assistant with two tool_calls", asst)
	}
	if asst.ToolCalls[0].ID != "call_9" || asst.ToolCalls[0].Type != "function" || asst.ToolCalls[0].Function.Name != "dice" {
		t.Errorf("assistant tool_calls[0] = %+v, want call_9/function/dice", asst.ToolCalls[0])
	}
	if asst.ToolCalls[0].Function.Arguments != `{"notation":"1d20"}` {
		t.Errorf("assistant tool_calls[0] arguments = %q, want the JSON string", asst.ToolCalls[0].Function.Arguments)
	}
	got := map[string]string{}
	for _, m := range body.Messages[2:] {
		if m.Role != "tool" {
			t.Errorf("message %+v role = %q, want tool", m, m.Role)
		}
		got[m.ToolCallID] = m.Content
	}
	if got["call_9"] != "17" || got["call_10"] != "4" {
		t.Errorf("tool-role messages = %v, want {call_9:17, call_10:4}", got)
	}
}

// TestComplete_ReasoningEffort pins the optional reasoning_effort field (the
// ADR-0035 thinking cap the gemini preset rides on): set when configured,
// omitted otherwise.
func TestComplete_ReasoningEffort(t *testing.T) {
	read := func(raw []byte) (string, bool) {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("request body not JSON: %v", err)
		}
		v, ok := body["reasoning_effort"]
		return string(v), ok
	}

	raw := captureBody(t,
		llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}}},
		openaicompat.WithReasoningEffort("low"))
	if v, ok := read(raw); !ok || v != `"low"` {
		t.Errorf("reasoning_effort = %s (present=%v), want \"low\"", v, ok)
	}

	raw = captureBody(t, llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}}})
	if v, ok := read(raw); ok {
		t.Errorf("reasoning_effort = %s, want omitted when unset", v)
	}
}

// TestComplete_ExtraFields pins the non-standard-body passthrough the gemini
// preset uses for extra_body.google.thinking_config: a configured extra field
// rides verbatim at the top level of the request body.
func TestComplete_ExtraFields(t *testing.T) {
	raw := captureBody(t,
		llm.Request{Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}}},
		openaicompat.WithExtraFields(map[string]any{
			"extra_body": map[string]any{"google": map[string]any{"flag": 7}},
		}))
	var body struct {
		ExtraBody *struct {
			Google struct {
				Flag int `json:"flag"`
			} `json:"google"`
		} `json:"extra_body"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("request body not JSON: %v\nbody: %s", err, raw)
	}
	if body.ExtraBody == nil || body.ExtraBody.Google.Flag != 7 {
		t.Errorf("extra_body = %+v, want google.flag = 7", body.ExtraBody)
	}
}

// TestComplete_Non2xx_WrapsProviderAndStatus pins the error-surface shape: a
// non-2xx response yields an error naming the operation, the HTTP status, and the
// response body so the cause is diagnosable.
func TestComplete_Non2xx_WrapsProviderAndStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Invalid API Key","code":"invalid_api_key"}}`))
	}))
	defer srv.Close()

	c := newClient(srv.URL)
	_, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err == nil {
		t.Fatal("Complete with 401 returned nil error")
	}
	for _, must := range []string{"test.Complete", "401", "invalid_api_key"} {
		if !strings.Contains(err.Error(), must) {
			t.Errorf("error %q missing required substring %q", err, must)
		}
	}
}

// TestComplete_429_TypedHTTPError pins that the adapter converts the SDK's
// *openai.Error into an errors.As-able [*providererr.HTTPError] carrying the
// status code, so the retry helper classifies a 429 as retryable — the plumbing
// #124 relies on for the Groq LLM start-call (ADR-0044). The message still names
// the operation, status, and body for diagnosability.
func TestComplete_429_TypedHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit","code":"rate_limit_exceeded"}}`))
	}))
	defer srv.Close()

	c := newClient(srv.URL)
	_, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	var he *providererr.HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("error %v is not a *providererr.HTTPError", err)
	}
	if he.StatusCode != 429 {
		t.Errorf("StatusCode = %d, want 429", he.StatusCode)
	}
	if !retry.Retryable(err) {
		t.Error("a 429 must be retryable")
	}
	for _, must := range []string{"test.Complete", "429", "rate_limit_exceeded"} {
		if !strings.Contains(err.Error(), must) {
			t.Errorf("error %q missing required substring %q", err, must)
		}
	}
}

// TestComplete_StartToolUseFailed_TypedToolSyntaxError pins #398 detection site
// two: a 400 whose body carries "code":"tool_use_failed" surfaces as a
// [*providererr.ToolSyntaxError] (NOT the generic [*providererr.HTTPError]), so the
// agenttool bridge routes it into the retry / tool-less-fallback path instead of
// treating it as a hard 4xx. A generic 400 with no tool_use_failed code stays a
// plain HTTPError — the regression guard that the new path does not swallow every
// bad request.
func TestComplete_StartToolUseFailed_TypedToolSyntaxError(t *testing.T) {
	t.Run("400 tool_use_failed → ToolSyntaxError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Failed to call a function.","type":"invalid_request_error","code":"tool_use_failed","failed_generation":"<function=dice></function>"}}`))
		}))
		defer srv.Close()
		c := newClient(srv.URL)
		_, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "Roll a d20."}},
			Tools:    []llm.ToolDef{{Name: "dice", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		})
		var tse *providererr.ToolSyntaxError
		if !errors.As(err, &tse) {
			t.Fatalf("error %v is not a *providererr.ToolSyntaxError", err)
		}
		var he *providererr.HTTPError
		if errors.As(err, &he) {
			t.Errorf("a tool_use_failed 400 must NOT also be an HTTPError; got %v", he)
		}
		if retry.Retryable(err) {
			t.Error("a tool_use_failed error must not be retryable by the generic retry helper")
		}
		if !strings.Contains(tse.Error(), "tool_use_failed") {
			t.Errorf("ToolSyntaxError message %q does not preserve the provider body", tse.Error())
		}
	})

	t.Run("generic 400 stays HTTPError", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"missing model","type":"invalid_request_error","code":"invalid_request"}}`))
		}))
		defer srv.Close()
		c := newClient(srv.URL)
		_, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
		})
		var he *providererr.HTTPError
		if !errors.As(err, &he) {
			t.Fatalf("generic 400 error %v is not a *providererr.HTTPError", err)
		}
		if he.StatusCode != 400 {
			t.Errorf("StatusCode = %d, want 400", he.StatusCode)
		}
		var tse *providererr.ToolSyntaxError
		if errors.As(err, &tse) {
			t.Errorf("a generic 400 must NOT be a ToolSyntaxError; got %v", tse)
		}
	})
}

// TestComplete_MalformedFrame_EmitsEventError pins the truncation contract: a
// frame that fails to decode must surface as a terminal [llm.EventError], not a
// silent channel close — consumers would otherwise speak the partial text as a
// complete reply (and `-tags=record` would bake it into a cassette).
func TestComplete_MalformedFrame_EmitsEventError(t *testing.T) {
	srv := sseServer(t, nil,
		sse(`{"choices":[{"delta":{"content":"Half a sen"}}]}`),
		sse(`{not json`),
	)
	defer srv.Close()

	c := newClient(srv.URL)
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Greet me."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	events := collect(t, ch)
	last := events[len(events)-1]
	if last.Type != llm.EventError {
		t.Fatalf("last event type = %v, want EventError", last.Type)
	}
	if last.Err == "" {
		t.Error("EventError carries no message")
	}
	for _, ev := range events {
		if ev.Type == llm.EventDone {
			t.Error("stream emitted EventDone despite the malformed frame")
		}
	}
}

// TestComplete_HostileChunkFlood_EmitsBudgetError pins the stream budget against
// the zero-content flood (issue #152): a hostile WithBaseURL gateway streaming
// choice-less / empty-delta chunks in a tight loop — never a finish_reason, never
// [DONE] — must terminate with a terminal [llm.EventError] in bounded time, not
// spin for as long as the caller's context lives. Every received chunk must count
// against the budget, not only decoded content bytes (which such chunks lack).
func TestComplete_HostileChunkFlood_EmitsBudgetError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// Alternate the two hostile shapes: no choices at all, and a choice whose
		// delta decodes to zero content bytes. Loop until the client hangs up.
		frames := []byte(sse(`{"choices":[]}`) + sse(`{"choices":[{"delta":{}}]}`))
		for {
			if _, err := w.Write(frames); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // unblocks the streaming goroutine if the budget never trips

	c := newClient(srv.URL)
	ch, err := c.Complete(ctx, llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	deadline := time.After(15 * time.Second)
	var last llm.StreamEvent
	var n int
	for open := true; open; {
		select {
		case ev, ok := <-ch:
			if !ok {
				open = false
				break
			}
			last = ev
			n++
		case <-deadline:
			t.Fatal("stream did not terminate within 15s — chunk flood never tripped the budget")
		}
	}
	if last.Type != llm.EventError {
		t.Fatalf("last event = %+v (of %d), want EventError from the stream budget", last, n)
	}
	if !strings.Contains(last.Err, "exceeded") {
		t.Errorf("EventError %q does not name the exceeded budget", last.Err)
	}
}

// TestComplete_DoneThenFlood_TerminatesPromptly pins the post-[DONE] hazard: a
// hostile gateway sends the [DONE] sentinel FIRST and then floods choice-less
// frames forever without closing. openai-go up to v3.43 set done=true on the
// sentinel and silently drained every later event inside Stream.Next — never
// returning to the adapter — so only the raw-byte cap on the transport
// (budgetTransport) ended the stream, as a budget EventError. Since the SDK
// bump Stream.Next finishes and closes the body ON the sentinel, so the flood
// is never read at all: the stream must end in bounded time, cleanly, with no
// event manufactured from the post-sentinel frames. budgetTransport stays as
// the backstop should a future SDK drain again.
func TestComplete_DoneThenFlood_TerminatesPromptly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("data: [DONE]\n\n")); err != nil {
			return
		}
		frame := []byte(sse(`{"choices":[]}`))
		for {
			if _, err := w.Write(frame); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // unblocks the streaming goroutine if the budget never trips

	c := newClient(srv.URL)
	ch, err := c.Complete(ctx, llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	deadline := time.After(15 * time.Second)
	for open := true; open; {
		select {
		case ev, ok := <-ch:
			if !ok {
				open = false
				break
			}
			// Either outcome is bounded and safe: nothing at all (the SDK stops
			// at the sentinel), or the transport budget's terminal error (an SDK
			// that drains). Content conjured from the flood is neither.
			if ev.Type != llm.EventError {
				t.Fatalf("event %+v emitted from a post-[DONE] flood", ev)
			}
			if !strings.Contains(ev.Err, "exceeded") {
				t.Errorf("EventError %q does not name the exceeded budget", ev.Err)
			}
		case <-deadline:
			t.Fatal("stream did not terminate within 15s — post-[DONE] flood was neither ignored nor budgeted")
		}
	}
}

// TestComplete_OversizedContentStream_EmitsBudgetError pins the other half of the
// stream budget: a stream whose decoded content exceeds the byte cap (here 17 MiB
// of content against the 16 MiB budget) terminates with a terminal
// [llm.EventError] and never an [llm.EventDone] — the pre-#152 guard, still live.
func TestComplete_OversizedContentStream_EmitsBudgetError(t *testing.T) {
	content := strings.Repeat("a", 1<<20) // 1 MiB of content per chunk
	frame := []byte(sse(`{"choices":[{"delta":{"content":"` + content + `"}}]}`))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		for i := 0; i < 17; i++ { // 17 MiB decoded content > the 16 MiB budget
			if _, err := w.Write(frame); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	c := newClient(srv.URL)
	ch, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	events := collect(t, ch)
	last := events[len(events)-1]
	if last.Type != llm.EventError {
		t.Fatalf("last event type = %v, want EventError from the stream budget", last.Type)
	}
	if !strings.Contains(last.Err, "exceeded") {
		t.Errorf("EventError %q does not name the exceeded budget", last.Err)
	}
	for _, ev := range events {
		if ev.Type == llm.EventDone {
			t.Error("stream emitted EventDone despite blowing the budget")
		}
	}
}

// TestComplete_ContextCanceled_NoTerminalEvent pins the cancellation contract: a
// ctx cancelled mid-stream closes the channel with NEITHER an EventDone nor an
// EventError — the signal that the accumulated text is truncated, not complete
// (the agent loop treats a missing EventDone as a failed turn).
func TestComplete_ContextCanceled_NoTerminalEvent(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"Hel"}}]}`)))
		if fl != nil {
			fl.Flush()
		}
		<-release // hold the stream open so only the ctx cancel can close it
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	c := newClient(srv.URL)
	ch, err := c.Complete(ctx, llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Greet me."}},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}

	first, ok := <-ch
	if !ok || first.Type != llm.EventText {
		t.Fatalf("first event = %+v (ok=%v), want EventText", first, ok)
	}
	cancel()
	for ev := range ch {
		if ev.Type == llm.EventError {
			t.Errorf("got EventError %q on ctx cancel, want clean close", ev.Err)
		}
		if ev.Type == llm.EventDone {
			t.Error("got EventDone on ctx cancel, want clean close")
		}
	}
}

// TestComplete_InStreamToolUseFailed_ClassifiesToolSyntax pins #398 detection site
// one: Groq surfaces a malformed pseudo-XML tool call as an in-stream error frame
// carrying "code":"tool_use_failed". The adapter must terminate with an
// [llm.EventError] whose ErrClass is [llm.ErrClassToolSyntax] (never an
// [llm.EventDone]), so the agenttool bridge can retry the round rather than
// abandon the turn. A generic in-stream error frame stays [llm.ErrClassNone].
func TestComplete_InStreamToolUseFailed_ClassifiesToolSyntax(t *testing.T) {
	toolFail := sse(`{"error":{"message":"Failed to call a function. Please adjust your prompt.","type":"invalid_request_error","code":"tool_use_failed","failed_generation":"<function=dice{\"sides\":20}</function>"}}`)

	t.Run("tool_use_failed → ErrClassToolSyntax", func(t *testing.T) {
		srv := sseServer(t, nil, toolFail)
		defer srv.Close()
		c := newClient(srv.URL)
		ch, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "Roll a d20."}},
			Tools:    []llm.ToolDef{{Name: "dice", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		events := collect(t, ch)
		last := events[len(events)-1]
		if last.Type != llm.EventError {
			t.Fatalf("last event = %+v, want EventError", last)
		}
		if last.ErrClass != llm.ErrClassToolSyntax {
			t.Errorf("ErrClass = %q, want %q", last.ErrClass, llm.ErrClassToolSyntax)
		}
		for _, ev := range events {
			if ev.Type == llm.EventDone {
				t.Error("stream emitted EventDone despite the tool_use_failed error")
			}
		}
	})

	t.Run("generic in-stream error stays ErrClassNone", func(t *testing.T) {
		srv := sseServer(t, nil, sse(`{"error":{"message":"upstream boom","type":"server_error","code":"internal"}}`))
		defer srv.Close()
		c := newClient(srv.URL)
		ch, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
			Tools:    []llm.ToolDef{{Name: "dice", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		events := collect(t, ch)
		last := events[len(events)-1]
		if last.Type != llm.EventError {
			t.Fatalf("last event = %+v, want EventError", last)
		}
		if last.ErrClass != llm.ErrClassNone {
			t.Errorf("ErrClass = %q, want none for a non-tool-syntax stream error", last.ErrClass)
		}
	})
}

// TestComplete_ToolExtraContent_EchoedVerbatimOnRound1 pins the Gemini 3/4
// OpenAI-compat multi-round tool-call contract: an opaque `extra_content`
// object (carrying `google.thought_signature`) received on a streamed
// `delta.tool_calls[i]` must be echoed back verbatim on the corresponding
// `messages[k].tool_calls[i]` in round 1. Parallel calls that did not receive
// `extra_content` must omit the key.
func TestComplete_ToolExtraContent_EchoedVerbatimOnRound1(t *testing.T) {
	var round atomic.Int32
	var round1Body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if round.Add(1) == 1 {
			_, _ = w.Write([]byte(
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_sig_1","type":"function","function":{"name":"propose_theme","arguments":"{\"mood\":\"gothic\"}"},"extra_content":{"google":{"thought_signature":"Ep0BCpoB_sig_v1"}}}]}}]}`) +
					sse(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_plain_2","type":"function","function":{"name":"dice","arguments":"{\"notation\":\"1d20\"}"}}]}}]}`) +
					sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`) +
					"data: [DONE]\n\n",
			))
			return
		}
		round1Body.Store(body)
		_, _ = w.Write([]byte(
			sse(`{"choices":[{"delta":{"content":"Done."},"finish_reason":"stop"}]}`) +
				"data: [DONE]\n\n",
		))
	}))
	defer srv.Close()

	c := newClient(srv.URL)

	// Round 0: receive tool calls (one with extra_content, one without).
	ch0, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "Propose a gothic theme and roll a d20."}},
	})
	if err != nil {
		t.Fatalf("round 0 Complete: %v", err)
	}
	var calls []llm.ToolCall
	for _, ev := range collect(t, ch0) {
		if ev.Type == llm.EventToolCall {
			calls = append(calls, ev.ToolCall)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("round 0 tool calls = %d, want 2", len(calls))
	}

	// Round 1: replay assistant tool calls + tool results.
	ch1, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleUser, Text: "Propose a gothic theme and roll a d20."},
			{Role: llm.RoleAssistant, ToolCalls: calls},
			{Role: llm.RoleTool, ToolResults: []llm.ToolResult{
				{CallID: "call_sig_1", Content: `{"ok":true}`},
				{CallID: "call_plain_2", Content: "17"},
			}},
		},
	})
	if err != nil {
		t.Fatalf("round 1 Complete: %v", err)
	}
	collect(t, ch1)

	raw, _ := round1Body.Load().([]byte)
	var body struct {
		Messages []struct {
			Role      string            `json:"role"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("round 1 body not JSON: %v\n%s", err, raw)
	}
	if len(body.Messages) < 2 || body.Messages[1].Role != "assistant" || len(body.Messages[1].ToolCalls) != 2 {
		t.Fatalf("unexpected round 1 messages: %s", raw)
	}

	// Tool call 0 must echo extra_content.google.thought_signature verbatim as a JSON object.
	var tc0 struct {
		ID           string `json:"id"`
		ExtraContent *struct {
			Google struct {
				ThoughtSignature string `json:"thought_signature"`
			} `json:"google"`
		} `json:"extra_content"`
	}
	if err := json.Unmarshal(body.Messages[1].ToolCalls[0], &tc0); err != nil {
		t.Fatalf("unmarshal tool_calls[0]: %v\nraw: %s", err, body.Messages[1].ToolCalls[0])
	}
	if tc0.ID != "call_sig_1" || tc0.ExtraContent == nil || tc0.ExtraContent.Google.ThoughtSignature != "Ep0BCpoB_sig_v1" {
		t.Errorf("tool_calls[0] = %s, want extra_content.google.thought_signature == Ep0BCpoB_sig_v1", body.Messages[1].ToolCalls[0])
	}

	// Tool call 1 never received extra_content and must omit the key completely.
	var tc1 map[string]json.RawMessage
	if err := json.Unmarshal(body.Messages[1].ToolCalls[1], &tc1); err != nil {
		t.Fatalf("unmarshal tool_calls[1]: %v", err)
	}
	if _, hasExtra := tc1["extra_content"]; hasExtra {
		t.Errorf("tool_calls[1] unexpectedly carried extra_content: %s", body.Messages[1].ToolCalls[1])
	}
}

// TestComplete_ToolExtraContent_SplitDelta pins that `id` and `extra_content`
// arriving in separate SSE chunks for the same tool call index (in either order)
// are correlated and echoed back on round 1.
func TestComplete_ToolExtraContent_SplitDelta(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		wantID string
		want   string
	}{
		{
			name: "id first then extra_content",
			chunks: []string{
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_split_a","type":"function","function":{"name":"propose_theme","arguments":""}}]}}]}`),
				sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"mood\":\"fog\"}"}}]}}]}`),
				sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"extra_content":{"vertex":{"thought_signature":"vtx_sig_42"}}}]}}]}`),
				sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			},
			wantID: "call_split_a",
			want:   `{"vertex":{"thought_signature":"vtx_sig_42"}}`,
		},
		{
			name: "extra_content first then id",
			chunks: []string{
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"extra_content":{"google":{"thought_signature":"early_sig"}}}]}}]}`),
				sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_split_b","type":"function","function":{"name":"propose_theme","arguments":"{}"}}]}}]}`),
				sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			},
			wantID: "call_split_b",
			want:   `{"google":{"thought_signature":"early_sig"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var round atomic.Int32
			var round1Body atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := readBody(r)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if round.Add(1) == 1 {
					for _, c := range tc.chunks {
						_, _ = w.Write([]byte(c))
					}
					return
				}
				round1Body.Store(body)
				_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)))
			}))
			defer srv.Close()

			c := newClient(srv.URL)
			ch0, err := c.Complete(context.Background(), llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Text: "go"}},
			})
			if err != nil {
				t.Fatalf("round 0 Complete: %v", err)
			}
			var calls []llm.ToolCall
			for _, ev := range collect(t, ch0) {
				if ev.Type == llm.EventToolCall {
					calls = append(calls, ev.ToolCall)
				}
			}
			if len(calls) != 1 || calls[0].ID != tc.wantID {
				t.Fatalf("round 0 calls = %+v, want single call %q", calls, tc.wantID)
			}

			ch1, err := c.Complete(context.Background(), llm.Request{
				Messages: []llm.Message{
					{Role: llm.RoleUser, Text: "go"},
					{Role: llm.RoleAssistant, ToolCalls: calls},
					{Role: llm.RoleTool, ToolResults: []llm.ToolResult{{CallID: tc.wantID, Content: "ok"}}},
				},
			})
			if err != nil {
				t.Fatalf("round 1 Complete: %v", err)
			}
			collect(t, ch1)

			raw, _ := round1Body.Load().([]byte)
			var body struct {
				Messages []struct {
					ToolCalls []struct {
						ExtraContent json.RawMessage `json:"extra_content"`
					} `json:"tool_calls"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("unmarshal round 1: %v", err)
			}
			got := string(body.Messages[1].ToolCalls[0].ExtraContent)
			if got != tc.want {
				t.Errorf("extra_content = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestComplete_NoExtraContent_OmitsKey pins that non-Gemini providers (Groq,
// OpenAI, Ollama) that never emit `extra_content` produce outgoing wire JSON
// with no `extra_content` key at all.
func TestComplete_NoExtraContent_OmitsKey(t *testing.T) {
	var round atomic.Int32
	var round1Body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if round.Add(1) == 1 {
			_, _ = w.Write([]byte(
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_groq_1","type":"function","function":{"name":"dice","arguments":"{\"sides\":20}"}}]}}]}`) +
					sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			))
			return
		}
		round1Body.Store(body)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"17"},"finish_reason":"stop"}]}`)))
	}))
	defer srv.Close()

	c := newClient(srv.URL)
	ch0, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{{Role: llm.RoleUser, Text: "roll"}},
	})
	if err != nil {
		t.Fatalf("round 0: %v", err)
	}
	var calls []llm.ToolCall
	for _, ev := range collect(t, ch0) {
		if ev.Type == llm.EventToolCall {
			calls = append(calls, ev.ToolCall)
		}
	}
	ch1, err := c.Complete(context.Background(), llm.Request{
		Messages: []llm.Message{
			{Role: llm.RoleUser, Text: "roll"},
			{Role: llm.RoleAssistant, ToolCalls: calls},
			{Role: llm.RoleTool, ToolResults: []llm.ToolResult{{CallID: "call_groq_1", Content: "17"}}},
		},
	})
	if err != nil {
		t.Fatalf("round 1: %v", err)
	}
	collect(t, ch1)

	raw, _ := round1Body.Load().([]byte)
	if strings.Contains(string(raw), "extra_content") {
		t.Errorf("wire JSON unexpectedly contains extra_content for non-Gemini call: %s", raw)
	}
}

// TestComplete_ToolExtraContent_ConcurrentRace exercises concurrent multi-round
// tool loops sharing one Client under -race, asserting each goroutine's tool
// call receives its own exact thought_signature without cross-talk.
func TestComplete_ToolExtraContent_ConcurrentRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := readBody(r)
		var req struct {
			Messages []struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID           string `json:"id"`
					ExtraContent *struct {
						Google struct {
							ThoughtSignature string `json:"thought_signature"`
						} `json:"google"`
					} `json:"extra_content"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)

		w.Header().Set("Content-Type", "text/event-stream")
		if len(req.Messages) == 1 {
			// Round 0: echo a call ID and signature unique to this goroutine's prompt.
			tag := req.Messages[0].Content
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_`+tag+`","type":"function","function":{"name":"dice","arguments":"{}"},"extra_content":{"google":{"thought_signature":"sig_`+tag+`"}}}]}}]}`) +
					sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			))
			return
		}
		// Round 1: strictly require the matching thought_signature (like Gemini does).
		tag := req.Messages[0].Content
		wantSig := "sig_" + tag
		gotSig := ""
		if len(req.Messages) >= 2 && len(req.Messages[1].ToolCalls) == 1 && req.Messages[1].ToolCalls[0].ExtraContent != nil {
			gotSig = req.Messages[1].ToolCalls[0].ExtraContent.Google.ThoughtSignature
		}
		if gotSig != wantSig {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`[{"error":{"code":400,"message":"missing thought_signature","status":"INVALID_ARGUMENT"}}]`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"ok_` + tag + `"},"finish_reason":"stop"}]}`)))
	}))
	defer srv.Close()

	c := newClient(srv.URL)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tag := string(rune('a' + id))
			ch0, err := c.Complete(context.Background(), llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Text: tag}},
			})
			if err != nil {
				t.Errorf("worker %s round 0: %v", tag, err)
				return
			}
			var calls []llm.ToolCall
			for _, ev := range collect(t, ch0) {
				if ev.Type == llm.EventToolCall {
					calls = append(calls, ev.ToolCall)
				}
			}
			ch1, err := c.Complete(context.Background(), llm.Request{
				Messages: []llm.Message{
					{Role: llm.RoleUser, Text: tag},
					{Role: llm.RoleAssistant, ToolCalls: calls},
					{Role: llm.RoleTool, ToolResults: []llm.ToolResult{{CallID: calls[0].ID, Content: "ok"}}},
				},
			})
			if err != nil {
				t.Errorf("worker %s round 1: %v", tag, err)
				return
			}
			collect(t, ch1)
		}(i)
	}
	wg.Wait()
}

// TestComplete_GeminiArrayErrorBody_SurfacesInHTTPError pins that non-standard
// error envelopes (such as Gemini's top-level JSON array `[{"error":{...}}]`,
// where openai-go's top-level `"error"` extractor leaves RawJSON() empty) still
// surface cleanly in HTTPError.Body without leaking URLs or headers, and that
// oversized error bodies are bounded.
func TestComplete_GeminiArrayErrorBody_SurfacesInHTTPError(t *testing.T) {
	t.Run("gemini array envelope", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`[{"error":{"code":400,"message":"Function call is missing a thought_signature in functionCall parts.","status":"INVALID_ARGUMENT"}}]`))
		}))
		defer srv.Close()

		c := newClient(srv.URL)
		_, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
		})
		var he *providererr.HTTPError
		if !errors.As(err, &he) {
			t.Fatalf("error %v is not *providererr.HTTPError", err)
		}
		if he.StatusCode != 400 {
			t.Errorf("StatusCode = %d, want 400", he.StatusCode)
		}
		for _, must := range []string{"thought_signature", "INVALID_ARGUMENT"} {
			if !strings.Contains(he.Error(), must) {
				t.Errorf("error %q missing required substring %q", he.Error(), must)
			}
		}
		if strings.Contains(he.Error(), srv.URL) {
			t.Errorf("error %q leaked request URL %q", he.Error(), srv.URL)
		}
	})

	t.Run("oversized body is bounded", func(t *testing.T) {
		huge := `[{"error":{"message":"` + strings.Repeat("x", 10_000) + `"}}]`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(huge))
		}))
		defer srv.Close()

		c := newClient(srv.URL)
		_, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "hi"}},
		})
		if err == nil {
			t.Fatal("expected error")
		}
		if len(err.Error()) > 4500 {
			t.Errorf("error length = %d, expected bounded error text", len(err.Error()))
		}
		if !strings.HasSuffix(err.Error(), "…") {
			t.Errorf("truncated error should end with ellipsis; tail = %q", err.Error()[len(err.Error())-20:])
		}
	})
}

// TestComplete_ParallelToolCalls_CollidingIndex pins the Gemini OpenAI-compat
// streaming quirk where parallel tool calls all report index 0 (or omit index).
// Every call must be decoded as its own EventToolCall with intact JSON
// arguments and its own extra_content, without concatenating JSON payloads or
// leaking the first call's thought_signature onto later calls.
func TestComplete_ParallelToolCalls_CollidingIndex(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
	}{
		{
			name: "separate SSE chunks all index 0",
			chunks: []string{
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_voices","type":"function","function":{"name":"list_voices","arguments":"{}"},"extra_content":{"google":{"thought_signature":"sig_first"}}}]}}]}`),
				sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_search","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"Core Keeper\"}"}}]}}]}`),
				sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			},
		},
		{
			name: "single SSE chunk with omitted indices",
			chunks: []string{
				sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"id":"call_voices","type":"function","function":{"name":"list_voices","arguments":"{}"},"extra_content":{"google":{"thought_signature":"sig_first"}}},{"id":"call_search","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"Core Keeper\"}"}}]}}]}`),
				sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var round atomic.Int32
			var round1Body atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := readBody(r)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if round.Add(1) == 1 {
					for _, chunk := range tc.chunks {
						_, _ = w.Write([]byte(chunk))
					}
					return
				}
				round1Body.Store(body)
				_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"Done."},"finish_reason":"stop"}]}`)))
			}))
			defer srv.Close()

			c := newClient(srv.URL)
			ch0, err := c.Complete(context.Background(), llm.Request{
				Messages: []llm.Message{{Role: llm.RoleUser, Text: "Look up Core Keeper and list voices."}},
			})
			if err != nil {
				t.Fatalf("round 0 Complete: %v", err)
			}
			var calls []llm.ToolCall
			for _, ev := range collect(t, ch0) {
				if ev.Type == llm.EventToolCall {
					calls = append(calls, ev.ToolCall)
				}
			}
			if len(calls) != 2 {
				t.Fatalf("round 0 tool calls = %d (%+v), want 2", len(calls), calls)
			}
			if calls[0].ID != "call_voices" || calls[0].Name != "list_voices" || string(calls[0].Input) != `{}` {
				t.Errorf("calls[0] = %+v, want call_voices/list_voices/{}", calls[0])
			}
			if calls[1].ID != "call_search" || calls[1].Name != "web_search" || string(calls[1].Input) != `{"query":"Core Keeper"}` {
				t.Errorf("calls[1] = %+v, want call_search/web_search/{\"query\":\"Core Keeper\"}", calls[1])
			}

			// Replay round 1 and verify both tool calls carry valid JSON arguments
			// and only call_voices echoes extra_content.
			ch1, err := c.Complete(context.Background(), llm.Request{
				Messages: []llm.Message{
					{Role: llm.RoleUser, Text: "Look up Core Keeper and list voices."},
					{Role: llm.RoleAssistant, ToolCalls: calls},
					{Role: llm.RoleTool, ToolResults: []llm.ToolResult{
						{CallID: "call_voices", Content: "Voice A"},
						{CallID: "call_search", Content: "Core Keeper summary"},
					}},
				},
			})
			if err != nil {
				t.Fatalf("round 1 Complete: %v", err)
			}
			collect(t, ch1)

			raw, _ := round1Body.Load().([]byte)
			var body struct {
				Messages []struct {
					Role      string            `json:"role"`
					ToolCalls []json.RawMessage `json:"tool_calls"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("round 1 body not JSON: %v", err)
			}
			if len(body.Messages) < 2 || len(body.Messages[1].ToolCalls) != 2 {
				t.Fatalf("unexpected round 1 assistant tool_calls: %s", raw)
			}
			var first, second map[string]json.RawMessage
			_ = json.Unmarshal(body.Messages[1].ToolCalls[0], &first)
			_ = json.Unmarshal(body.Messages[1].ToolCalls[1], &second)
			if string(first["extra_content"]) != `{"google":{"thought_signature":"sig_first"}}` {
				t.Errorf("first extra_content = %s, want sig_first", first["extra_content"])
			}
			if _, hasExtra := second["extra_content"]; hasExtra {
				t.Errorf("second call unexpectedly stole extra_content: %s", second["extra_content"])
			}
		})
	}
}

// TestComplete_ParallelToolCalls_CollidingIndex_SameNameAndNoID pins parallel
// calls to the same function name when index collides (with or without IDs), as
// well as distinct-index interleaved streaming and fallback JSON sanitization on
// replay of malformed tool arguments.
func TestComplete_ParallelToolCalls_CollidingIndex_SameNameAndNoID(t *testing.T) {
	t.Run("same tool twice with omitted IDs and index 0", func(t *testing.T) {
		var round atomic.Int32
		var round1Body atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := readBody(r)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if round.Add(1) == 1 {
				_, _ = w.Write([]byte(
					sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"type":"function","function":{"name":"web_search","arguments":"{\"query\":\"Core Keeper bosses\"}"},"extra_content":{"google":{"thought_signature":"sig_noid"}}}]}}]}`) +
						sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"web_search","arguments":"{\"query\":\"Core Keeper biomes\"}"}}]}}]}`) +
						sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
				))
				return
			}
			round1Body.Store(body)
			_, _ = w.Write([]byte(sse(`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`)))
		}))
		defer srv.Close()

		c := newClient(srv.URL)
		ch, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "search twice"}},
		})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		var calls []llm.ToolCall
		for _, ev := range collect(t, ch) {
			if ev.Type == llm.EventToolCall {
				calls = append(calls, ev.ToolCall)
			}
		}
		if len(calls) != 2 {
			t.Fatalf("calls = %d (%+v), want 2", len(calls), calls)
		}
		if calls[0].ID == "" || calls[1].ID == "" || calls[0].ID == calls[1].ID {
			t.Errorf("synthesized IDs must be non-empty and distinct: %q vs %q", calls[0].ID, calls[1].ID)
		}
		if string(calls[0].Input) != `{"query":"Core Keeper bosses"}` {
			t.Errorf("calls[0].Input = %s", calls[0].Input)
		}
		if string(calls[1].Input) != `{"query":"Core Keeper biomes"}` {
			t.Errorf("calls[1].Input = %s", calls[1].Input)
		}

		ch1, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleUser, Text: "search twice"},
				{Role: llm.RoleAssistant, ToolCalls: calls},
				{Role: llm.RoleTool, ToolResults: []llm.ToolResult{
					{CallID: calls[0].ID, Content: "bosses"},
					{CallID: calls[1].ID, Content: "biomes"},
				}},
			},
		})
		if err != nil {
			t.Fatalf("round 1 Complete: %v", err)
		}
		collect(t, ch1)

		raw, _ := round1Body.Load().([]byte)
		var body struct {
			Messages []struct {
				ToolCalls []map[string]json.RawMessage `json:"tool_calls"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("unmarshal round 1: %v", err)
		}
		if got := string(body.Messages[1].ToolCalls[0]["extra_content"]); got != `{"google":{"thought_signature":"sig_noid"}}` {
			t.Errorf("replayed extra_content for synthesized id = %s", got)
		}
		if _, hasExtra := body.Messages[1].ToolCalls[1]["extra_content"]; hasExtra {
			t.Errorf("second call should not carry extra_content")
		}
	})

	t.Run("interleaved distinct indices still reassemble fragments", func(t *testing.T) {
		srv := sseServer(t, nil,
			sse(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"foo","arguments":"{\"x\":"}}]}}]}`),
			sse(`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"bar","arguments":"{\"y\":"}}]}}]}`),
			sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`),
			sse(`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]}}]}`),
			sse(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`),
		)
		defer srv.Close()

		c := newClient(srv.URL)
		ch, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{{Role: llm.RoleUser, Text: "interleaved"}},
		})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		var calls []llm.ToolCall
		for _, ev := range collect(t, ch) {
			if ev.Type == llm.EventToolCall {
				calls = append(calls, ev.ToolCall)
			}
		}
		if len(calls) != 2 || string(calls[0].Input) != `{"x":1}` || string(calls[1].Input) != `{"y":2}` {
			t.Fatalf("unexpected interleaved calls: %+v", calls)
		}
	})

	t.Run("malformed replay arguments fall back to empty JSON object", func(t *testing.T) {
		var capture atomic.Value
		srv := sseServer(t, &capture,
			sse(`{"choices":[{"delta":{"content":"recovered"},"finish_reason":"stop"}]}`),
		)
		defer srv.Close()

		c := newClient(srv.URL)
		ch, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleUser, Text: "hi"},
				{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
					{ID: "call_bad", Name: "web_search", Input: json.RawMessage(`{}{"query":"broken"}`)},
				}},
				{Role: llm.RoleTool, ToolResults: []llm.ToolResult{
					{CallID: "call_bad", Content: "invalid arguments", IsError: true},
				}},
			},
		})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		collect(t, ch)

		raw, _ := capture.Load().([]byte)
		var body struct {
			Messages []struct {
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("unmarshal capture: %v", err)
		}
		got := body.Messages[1].ToolCalls[0].Function.Arguments
		if got != "{}" {
			t.Errorf("replayed arguments = %q, want {}", got)
		}
	})
}

// TestComplete_WithFoldSystemMessages pins opt-in system-message folding:
// default openaicompat keeps positional system messages intact (ADR-0059 prefix
// caching on Groq), while WithFoldSystemMessages(true) collects all non-blank
// RoleSystem messages in order into one leading "system"-role message without
// mutating the caller's slice or disturbing user/assistant/tool turn order.
func TestComplete_WithFoldSystemMessages(t *testing.T) {
	type wireMsg struct {
		Role       string `json:"role"`
		Content    string `json:"content"`
		ToolCallID string `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	decodeMessages := func(t *testing.T, raw []byte) []wireMsg {
		t.Helper()
		var body struct {
			Messages []wireMsg `json:"messages"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("request body not JSON: %v\nbody: %s", err, raw)
		}
		return body.Messages
	}

	t.Run("default preserves positional system messages", func(t *testing.T) {
		req := llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Text: "persona"},
				{Role: llm.RoleUser, Text: "hi"},
				{Role: llm.RoleAssistant, Text: "hey"},
				{Role: llm.RoleUser, Text: "q"},
				{Role: llm.RoleSystem, Text: "volatile tail"},
			},
		}
		msgs := decodeMessages(t, captureBody(t, req))
		if len(msgs) != 5 {
			t.Fatalf("len(messages) = %d, want 5: %+v", len(msgs), msgs)
		}
		want := []struct{ role, content string }{
			{"system", "persona"},
			{"user", "hi"},
			{"assistant", "hey"},
			{"user", "q"},
			{"system", "volatile tail"},
		}
		for i, w := range want {
			if msgs[i].Role != w.role || msgs[i].Content != w.content {
				t.Errorf("messages[%d] = {%q, %q}, want {%q, %q}", i, msgs[i].Role, msgs[i].Content, w.role, w.content)
			}
		}
	})

	t.Run("folds leading and trailing system messages without mutating input", func(t *testing.T) {
		orig := []llm.Message{
			{Role: llm.RoleSystem, Text: "persona"},
			{Role: llm.RoleUser, Text: "hi"},
			{Role: llm.RoleAssistant, Text: "hey"},
			{Role: llm.RoleUser, Text: "q"},
			{Role: llm.RoleSystem, Text: "volatile tail"},
		}
		snapshot := append([]llm.Message(nil), orig...)

		msgs := decodeMessages(t, captureBody(t, llm.Request{Messages: orig}, openaicompat.WithFoldSystemMessages(true)))
		if len(msgs) != 4 {
			t.Fatalf("len(messages) = %d, want 4: %+v", len(msgs), msgs)
		}
		want := []struct{ role, content string }{
			{"system", "persona\n\nvolatile tail"},
			{"user", "hi"},
			{"assistant", "hey"},
			{"user", "q"},
		}
		for i, w := range want {
			if msgs[i].Role != w.role || msgs[i].Content != w.content {
				t.Errorf("messages[%d] = {%q, %q}, want {%q, %q}", i, msgs[i].Role, msgs[i].Content, w.role, w.content)
			}
		}
		// Verify caller's slice was never mutated.
		if len(orig) != len(snapshot) {
			t.Fatalf("caller slice len mutated: %d != %d", len(orig), len(snapshot))
		}
		for i := range snapshot {
			if orig[i].Role != snapshot[i].Role || orig[i].Text != snapshot[i].Text {
				t.Errorf("caller slice[%d] mutated: got %+v, want %+v", i, orig[i], snapshot[i])
			}
		}
	})

	t.Run("zero system messages emits no system message", func(t *testing.T) {
		req := llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleUser, Text: "hi"},
				{Role: llm.RoleAssistant, Text: "hey"},
			},
		}
		msgs := decodeMessages(t, captureBody(t, req, openaicompat.WithFoldSystemMessages(true)))
		if len(msgs) != 2 {
			t.Fatalf("len(messages) = %d, want 2: %+v", len(msgs), msgs)
		}
		if msgs[0].Role != "user" || msgs[0].Content != "hi" || msgs[1].Role != "assistant" || msgs[1].Content != "hey" {
			t.Errorf("unexpected messages: %+v", msgs)
		}
	})

	t.Run("single leading system message is byte-identical", func(t *testing.T) {
		req := llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Text: "  You are Bart.\n"},
				{Role: llm.RoleUser, Text: "hi"},
			},
		}
		unfolded := captureBody(t, req)
		folded := captureBody(t, req, openaicompat.WithFoldSystemMessages(true))
		if string(folded) != string(unfolded) {
			t.Errorf("single leading system message differed:\nfolded:   %s\nunfolded: %s", folded, unfolded)
		}
	})

	t.Run("three or more system messages join in original order", func(t *testing.T) {
		req := llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Text: "part1"},
				{Role: llm.RoleUser, Text: "u1"},
				{Role: llm.RoleSystem, Text: "part2"},
				{Role: llm.RoleAssistant, Text: "a1"},
				{Role: llm.RoleSystem, Text: "part3"},
			},
		}
		msgs := decodeMessages(t, captureBody(t, req, openaicompat.WithFoldSystemMessages(true)))
		if len(msgs) != 3 {
			t.Fatalf("len(messages) = %d, want 3: %+v", len(msgs), msgs)
		}
		if msgs[0].Role != "system" || msgs[0].Content != "part1\n\npart2\n\npart3" {
			t.Errorf("messages[0] = {%q, %q}, want system part1\\n\\npart2\\n\\npart3", msgs[0].Role, msgs[0].Content)
		}
		if msgs[1].Role != "user" || msgs[1].Content != "u1" || msgs[2].Role != "assistant" || msgs[2].Content != "a1" {
			t.Errorf("non-system order = %+v", msgs[1:])
		}
	})

	t.Run("empty and whitespace-only system messages are skipped", func(t *testing.T) {
		reqMixed := llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Text: "persona"},
				{Role: llm.RoleSystem, Text: ""},
				{Role: llm.RoleUser, Text: "u1"},
				{Role: llm.RoleSystem, Text: "  \n\t "},
				{Role: llm.RoleSystem, Text: "tail"},
			},
		}
		msgs := decodeMessages(t, captureBody(t, reqMixed, openaicompat.WithFoldSystemMessages(true)))
		if len(msgs) != 2 {
			t.Fatalf("mixed: len(messages) = %d, want 2: %+v", len(msgs), msgs)
		}
		if msgs[0].Role != "system" || msgs[0].Content != "persona\n\ntail" {
			t.Errorf("mixed: messages[0] = {%q, %q}, want system persona\\n\\ntail", msgs[0].Role, msgs[0].Content)
		}
		if msgs[1].Role != "user" || msgs[1].Content != "u1" {
			t.Errorf("mixed: messages[1] = {%q, %q}, want user u1", msgs[1].Role, msgs[1].Content)
		}

		reqOnlyBlankSys := llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Text: ""},
				{Role: llm.RoleSystem, Text: "   "},
				{Role: llm.RoleUser, Text: "u1"},
			},
		}
		msgs = decodeMessages(t, captureBody(t, reqOnlyBlankSys, openaicompat.WithFoldSystemMessages(true)))
		if len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Content != "u1" {
			t.Errorf("only-blank system: got %+v, want single user u1", msgs)
		}

		// Request with only blank system messages leaves nothing to send.
		srv := sseServer(t, nil, sse(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`))
		defer srv.Close()
		c := newClient(srv.URL, openaicompat.WithFoldSystemMessages(true))
		_, err := c.Complete(context.Background(), llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Text: ""},
				{Role: llm.RoleSystem, Text: " \n "},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "no messages") {
			t.Errorf("only blank system messages: err = %v, want no-messages error", err)
		}
	})

	t.Run("multi-round tool-call history preserves exact turn order", func(t *testing.T) {
		req := llm.Request{
			Messages: []llm.Message{
				{Role: llm.RoleSystem, Text: "persona"},
				{Role: llm.RoleUser, Text: "roll d20 and check the inn"},
				{Role: llm.RoleSystem, Text: "volatile tail"},
				{
					Role: llm.RoleAssistant,
					Text: "Let me check.",
					ToolCalls: []llm.ToolCall{
						{ID: "call_1", Name: "roll", Input: json.RawMessage(`{"expr":"1d20"}`)},
						{ID: "call_2", Name: "kg_query", Input: json.RawMessage(`{"q":"inn"}`)},
					},
				},
				{
					Role: llm.RoleTool,
					ToolResults: []llm.ToolResult{
						{CallID: "call_1", Content: `{"total":17}`},
						{CallID: "call_2", Content: `{"name":"Pony"}`},
					},
				},
				{Role: llm.RoleAssistant, Text: "Seventeen at the Pony."},
				{Role: llm.RoleUser, Text: "great"},
				{Role: llm.RoleSystem, Text: "directive"},
			},
		}
		msgs := decodeMessages(t, captureBody(t, req, openaicompat.WithFoldSystemMessages(true)))
		if len(msgs) != 7 {
			t.Fatalf("len(messages) = %d, want 7: %+v", len(msgs), msgs)
		}
		if msgs[0].Role != "system" || msgs[0].Content != "persona\n\nvolatile tail\n\ndirective" {
			t.Errorf("messages[0] = {%q, %q}", msgs[0].Role, msgs[0].Content)
		}
		if msgs[1].Role != "user" || msgs[1].Content != "roll d20 and check the inn" {
			t.Errorf("messages[1] = %+v", msgs[1])
		}
		if msgs[2].Role != "assistant" || msgs[2].Content != "Let me check." || len(msgs[2].ToolCalls) != 2 ||
			msgs[2].ToolCalls[0].ID != "call_1" || msgs[2].ToolCalls[1].ID != "call_2" {
			t.Errorf("messages[2] = %+v", msgs[2])
		}
		if msgs[3].Role != "tool" || msgs[3].ToolCallID != "call_1" || msgs[3].Content != `{"total":17}` {
			t.Errorf("messages[3] = %+v", msgs[3])
		}
		if msgs[4].Role != "tool" || msgs[4].ToolCallID != "call_2" || msgs[4].Content != `{"name":"Pony"}` {
			t.Errorf("messages[4] = %+v", msgs[4])
		}
		if msgs[5].Role != "assistant" || msgs[5].Content != "Seventeen at the Pony." {
			t.Errorf("messages[5] = %+v", msgs[5])
		}
		if msgs[6].Role != "user" || msgs[6].Content != "great" {
			t.Errorf("messages[6] = %+v", msgs[6])
		}
	})
}
