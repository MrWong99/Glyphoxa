// Package gemini adapts the v2 LLM provider surface ([llm.Provider]) to Google's
// Gemini by preconfiguring the shared OpenAI-compatible adapter
// ([github.com/MrWong99/Glyphoxa/pkg/voice/llm/openaicompat]) for Gemini's
// OpenAI-compatibility endpoint
// (generativelanguage.googleapis.com/v1beta/openai/chat/completions) rather than
// the native generativelanguage surface.
//
// Two reasons for the compat endpoint (ADR-0036): (1) the deployment already
// drives Gemini through it for embeddings with the same key, so the live NPC
// reuses one auth path; (2) the compat endpoint correlates a tool result to its
// call by an opaque id — which maps 1:1 onto [llm.ToolResult.CallID] — whereas
// the native API matches function responses by name, which would force the
// adapter to recover each call's name from the prior assistant turn. The compat
// shape is the clean fit for the existing tool-use seam (ADR-0028); the endpoint
// choice is an internal detail. The adapter is therefore a thin preset over the
// SDK-backed core (ADR-0037) plus the Gemini-only thinking-cap knobs.
//
// Authentication is BYOK per ADR-0004: callers either pass the API key to [New]
// or set GEMINI_API_KEY. [New] never fails so that cassette-replay test binaries
// can link this package without an API key configured — missing-key errors
// surface at request time instead, matching the anthropic and stt/tts elevenlabs
// adapters' posture.
package gemini

import (
	"os"
	"strings"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/openaicompat"
)

const (
	// DefaultBaseURL is the Gemini OpenAI-compatibility API root. The SDK appends
	// /chat/completions at request time. This matches the deployment's
	// providers.embeddings.base_url for the same key.
	DefaultBaseURL = "https://generativelanguage.googleapis.com/v1beta/openai"

	// APIKeyEnv is the environment variable [New] consults when its apiKey
	// argument is empty. The keyring entry is service=glyphoxa key=gemini; the
	// manual-run path exports it into this var (see docs/agents/live-npc-run.md).
	APIKeyEnv = "GEMINI_API_KEY"

	// ProviderID is the stable string identifying this LLM adapter; it matches
	// the Provider Config's provider name (providers.llm.name: "gemini").
	ProviderID = "gemini"

	// DefaultModel is used when [llm.Request.Model] is empty (voice turns,
	// Planning Calls, recap, assist, and off-session jobs). Optimized for
	// low-latency, high-volume spoken turns.
	DefaultModel = "gemini-3.5-flash-lite"

	// ChatModel is the Planning chat default on Gemini (ADR-0062): stronger
	// reasoning and long-context quality for GM prep between sessions.
	ChatModel = "gemini-4-hydrogen"

	// DefaultMaxTokens caps a completion when [llm.Request.MaxTokens] is zero.
	// Gemini thinking models count reasoning tokens against this ceiling, so the
	// headroom is generous to keep a short spoken NPC turn from being truncated
	// by thinking.
	DefaultMaxTokens = 2048

	// DefaultReasoningEffort caps Gemini's dynamic "thinking" by default for
	// voice turns (ADR-0035). "low" is supported across every current Gemini
	// 3.5 / 4 model and bounds tail latency while preserving tool reliability;
	// override with [WithReasoningEffort] / [WithThinkingBudget].
	//
	// Accepted values (compat endpoint, model-dependent): "none", "minimal",
	// "low", "medium", "high". "" lets the model choose its default.
	DefaultReasoningEffort = "low"

	// ChatReasoningEffort is the thinking effort for Planning chat turns
	// ([llmbuild.NewChat]), giving prep chat deeper reasoning than live voice.
	ChatReasoningEffort = "medium"
)

// Client is the Gemini LLM adapter: the shared [openaicompat.Client]
// preconfigured by [New] against Gemini's OpenAI-compat endpoint. Construct with
// [New]; the zero value is not usable. Safe for concurrent use across goroutines.
type Client = openaicompat.Client

// Option customises the Gemini [Client]. Gemini carries its own Option type
// (rather than re-exporting [openaicompat.Option]) because the thinking-cap knobs
// are resolved into the shared adapter's config with mutual-exclusivity rules.
type Option func(*settings)

// settings accumulates [Option] state before [New] resolves it into
// [openaicompat.Option]s.
type settings struct {
	baseURL string

	// reasoningEffort, when non-empty, is sent as the OpenAI-compat
	// reasoning_effort field to bound thinking wall-time. Mutually exclusive with
	// thinkingBudget: if thinkingBudget is set (non-nil) it wins and
	// reasoning_effort is omitted, since the endpoint rejects both at once.
	reasoningEffort string
	// thinkingBudget, when non-nil, is sent as the explicit 2.5 thinking-token cap
	// under extra_body.google.thinking_config.thinking_budget (0 = thinking off,
	// -1 = dynamic/unbounded, N = at most N reasoning tokens). Takes precedence
	// over reasoningEffort.
	thinkingBudget *int
}

// WithBaseURL overrides the API base URL. Useful for tests (httptest server) and
// self-hosted gateways.
func WithBaseURL(u string) Option { return func(s *settings) { s.baseURL = u } }

// WithReasoningEffort overrides the reasoning_effort sent to the compat endpoint
// (bound thinking wall-time). Accepted: "none", "minimal", "low", "medium",
// "high"; "" disables the cap (model chooses, the old time-unbounded behaviour).
// Setting a non-empty effort clears any [WithThinkingBudget] (the two are
// mutually exclusive on the wire); pass "" to fall back to a budget instead.
func WithReasoningEffort(effort string) Option {
	return func(s *settings) {
		s.reasoningEffort = effort
		s.thinkingBudget = nil
	}
}

// WithThinkingBudget pins the explicit 2.5 thinking-token cap
// (extra_body.google.thinking_config.thinking_budget): 0 turns thinking off, -1
// restores dynamic/unbounded thinking, N caps reasoning at N tokens. The precise
// alternative to [WithReasoningEffort]'s coarse buckets; it takes precedence and
// suppresses reasoning_effort, since the endpoint rejects both at once.
func WithThinkingBudget(tokens int) Option {
	return func(s *settings) {
		t := tokens
		s.thinkingBudget = &t
	}
}

// New constructs a Gemini [Client]. If apiKey is empty it falls back to the
// GEMINI_API_KEY environment variable; if that is also empty, the returned client
// still links — calls return a "missing API key" error rather than panicking on
// construction, so cassette-replay test binaries can import this package
// unconditionally.
func New(apiKey string, opts ...Option) *Client {
	if apiKey == "" {
		apiKey = os.Getenv(APIKeyEnv)
	}
	s := &settings{
		baseURL:         DefaultBaseURL,
		reasoningEffort: DefaultReasoningEffort,
	}
	for _, opt := range opts {
		opt(s)
	}

	base := []openaicompat.Option{
		openaicompat.WithProviderName(ProviderID),
		openaicompat.WithAPIKey(apiKey),
		openaicompat.WithAPIKeyEnv(APIKeyEnv),
		openaicompat.WithBaseURL(s.baseURL),
		openaicompat.WithModel(DefaultModel),
		openaicompat.WithDefaultMaxTokens(DefaultMaxTokens),
		openaicompat.WithIncludeUsage(true),
		// Gemini's OpenAI-compat endpoint maps role:"system" messages onto a
		// single systemInstruction by keeping only the last one, silently
		// dropping earlier system messages (e.g. the leading Persona whenever
		// ADR-0059 appends a trailing volatile tail). Fold them into one
		// leading system message, matching the Anthropic adapter.
		openaicompat.WithFoldSystemMessages(true),
	}

	// Apply the thinking cap (ADR-0035). thinking_budget and reasoning_effort
	// overlap and the endpoint rejects both, so an explicit budget wins and
	// suppresses reasoning_effort; otherwise the configured effort (default "low")
	// rides as the top-level field, and an empty effort sends neither.
	switch {
	case s.thinkingBudget != nil:
		base = append(base, openaicompat.WithExtraFields(map[string]any{
			"extra_body": map[string]any{
				"google": map[string]any{
					"thinking_config": map[string]any{
						"thinking_budget": *s.thinkingBudget,
					},
				},
			},
		}))
	case s.reasoningEffort != "":
		base = append(base, openaicompat.WithReasoningEffort(s.reasoningEffort))
	}

	return openaicompat.New(base...)
}

// NormalizeModelID strips the "models/" resource prefix that Gemini's
// OpenAI-compatible GET /models endpoint includes on every id, returning the
// bare model code used in requests and price-table lookups.
func NormalizeModelID(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "models/")
}

// IsTextLLMModel reports whether a normalized Gemini model id is a text chat
// completion model rather than an image, audio, video, embedding, live, or
// specialized non-chat model. Used to filter GET /models output for the LLM
// model selects so image models (such as gemini-nano-banana-2.1, which also
// carry rows in the LLM price table) never appear as voice/chat LLMs.
func IsTextLLMModel(id string) bool {
	m := strings.ToLower(NormalizeModelID(id))
	if m == "" {
		return false
	}
	if !strings.HasPrefix(m, "gemini-") && !strings.HasPrefix(m, "gemma-") {
		return false
	}
	for _, excluded := range []string{
		"image", "nano-banana", "imagen",
		"-tts", "transcribe", "embedding",
		"lyria", "veo", "genie", "omni",
		"live", "decision", "robotics", "aqa",
		"vision", "computer-use",
	} {
		if strings.Contains(m, excluded) {
			return false
		}
	}
	return true
}
