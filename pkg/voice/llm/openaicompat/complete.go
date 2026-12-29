package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/packages/ssestream"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/providererr"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
)

// maxStreamBytes caps the raw bytes of one completion's response body. The cap
// is enforced BELOW the SDK, on the HTTP transport (see budgetTransport in
// openaicompat.go): every wire byte counts, whether or not the SDK ever surfaces
// it as a chunk — so a hostile or misbehaving WithBaseURL gateway cannot dodge
// it with zero-content frames, a post-[DONE] flood the SDK drains internally, or
// one endless unterminated data: line. A voice turn's reply is a few KiB; 16 MiB
// is far past any legitimate completion. This restores the raw-byte guard the
// hand-rolled SSE reader had before ADR-0037 handed the framing to the SDK.
// streamEvents additionally counts each decoded chunk's re-serialized JSON
// ([openai.ChatCompletionChunk.RawJSON]) against the same budget as defense in
// depth.
const maxStreamBytes = 16 * 1024 * 1024

// maxStreamChunks caps the number of decoded chunks in one completion so a flood
// of tiny zero-content frames — which would erode the byte budget only slowly —
// terminates promptly with a specific error. A legitimate completion streams
// roughly one chunk per token plus a handful of bookkeeping frames, orders of
// magnitude below this.
const maxStreamChunks = 100_000

// Complete implements [llm.Provider]. It opens a streaming chat/completions
// request via the OpenAI SDK and returns a channel of [llm.StreamEvent]s decoded
// from the SDK's typed chunk stream: content deltas become [llm.EventText],
// completed tool_call deltas become [llm.EventToolCall], and the terminating
// chunk's finish_reason becomes [llm.EventDone].
//
// A non-nil error is returned only when the call cannot be started — a missing
// key, an empty request, or a non-2xx/transport failure the SDK surfaces before
// the first chunk. A mid-stream failure emits a terminal [llm.EventError] and
// closes the channel; a ctx cancellation closes it with neither terminal event —
// so a consumer never mistakes a truncated stream for a complete reply. Callers
// must drain the channel to release the streaming goroutine.
func (c *Client) Complete(ctx context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("%s.Complete: missing API key%s", c.name, c.missingKeyHint())
	}

	messages := toMessages(req.Messages, c.toolExtras, c.foldSystemMessages)
	if len(messages) == 0 {
		return nil, fmt.Errorf("%s.Complete: request has no messages", c.name)
	}

	model := req.Model
	if model == "" {
		model = c.model
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = c.maxTokens
	}

	params := openai.ChatCompletionNewParams{
		Model:     openai.ChatModel(model),
		Messages:  messages,
		MaxTokens: openai.Int(int64(maxTokens)),
	}
	if tools := toTools(req.Tools); len(tools) > 0 {
		params.Tools = tools
		// The per-round tool-choice knob (#398/#399). The zero value maps to "auto"
		// exactly as before — the SDK defaults to auto when tools are present, but we
		// set it explicitly so the wire is stable. tool_choice is only sent when tools
		// are declared (the llm.Request contract: ToolChoice is inert with no tools).
		params.ToolChoice = toToolChoice(req.ToolChoice)
	}
	effort := c.reasoningEffort
	if c.reasoningEffortFor != nil {
		effort = c.reasoningEffortFor(model)
	}
	if effort != "" {
		params.ReasoningEffort = openai.ReasoningEffort(effort)
	}
	if c.includeUsage {
		// Ask for the trailing usage chunk (token metering, #127). Preset-gated: a
		// gateway that rejects stream_options would 400, so only presets that verified
		// the endpoint honours it turn this on.
		params.StreamOptions = openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)}
	}

	// Non-standard body fields (e.g. Gemini's extra_body thinking_config) ride via
	// the SDK's JSON-set escape hatch so nested values serialize verbatim.
	reqOpts := make([]option.RequestOption, 0, len(c.extraFields))
	for k, v := range c.extraFields {
		reqOpts = append(reqOpts, option.WithJSONSet(k, v))
	}

	stream := c.oai.Chat.Completions.NewStreaming(ctx, params, reqOpts...)
	// The SDK surfaces a startup failure (non-2xx, bad request, transport error)
	// on the stream before any chunk is read; return it as the call-cannot-start
	// error rather than a mid-stream EventError.
	if err := stream.Err(); err != nil {
		return nil, c.startError(err)
	}

	ch := make(chan llm.StreamEvent)
	go c.streamEvents(ctx, stream, ch)
	return ch, nil
}

// startError converts a stream-start failure into the call-cannot-start error.
// A vendor HTTP status error — the SDK's *openai.Error, which carries the status
// code — becomes a typed [*providererr.HTTPError] so the retry helper can
// classify it (a 429/5xx is retryable) via errors.As, exactly like the
// hand-rolled adapters (#124, ADR-0044). The Op/status/body preserve the
// operation name, HTTP status, and the provider's response body (see
// [apiErrorText]) so the surface stays diagnosable. Any non-HTTP startup failure
// (transport, empty request) keeps the plain prose wrap — it is not retryable and
// needs no status.
func (c *Client) startError(err error) error {
	// A tool_use_failed 400 is a per-round policy signal, not a transient HTTP
	// fault: surface it as a distinct [*providererr.ToolSyntaxError] so the agenttool
	// bridge retries the round tool-less rather than the generic retry helper failing
	// fast on a 4xx (#398). Byte-preserve the SDK message for diagnosability.
	if isToolSyntaxErr(err) {
		return &providererr.ToolSyntaxError{Op: c.name + ".Complete", Msg: apiErrorText(err)}
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode != 0 {
		return &providererr.HTTPError{
			Op:         c.name + ".Complete",
			StatusCode: apiErr.StatusCode,
			Status:     http.StatusText(apiErr.StatusCode),
			Body:       apiErrorText(err),
		}
	}
	return fmt.Errorf("%s.Complete: %w", c.name, err)
}

// maxErrorBodyBytes caps raw HTTP error response bodies read off an
// [*openai.Error] fallback when RawJSON() is empty (for instance, Gemini's
// OpenAI-compat endpoint wraps errors in a top-level JSON array `[{"error":…}]`
// that openai-go's top-level `"error"` gjson lookup skips). Bounding the body
// keeps error messages concise and diagnosable even if an upstream proxy
// returns a large HTML error page.
const maxErrorBodyBytes = 4096

// apiErrorText renders err for the typed provider errors, restoring the
// provider's response body to the message. openai-go's [*openai.Error].Error()
// carried it at v3.43; by v3.105 it is a bare status summary ("OpenAI API
// error: 401 Unauthorized") and the body must be read off RawJSON (or, when
// RawJSON is empty because the provider's error JSON is not a top-level
// `{"error":…}` object, off Response.Body) explicitly. The body is what makes
// a BYOK or protocol failure diagnosable (invalid_api_key vs model_not_found
// vs missing thought_signature), and it carries no request URL or
// Authorization header.
func apiErrorText(err error) string {
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		if body := apiErrorBody(apiErr); body != "" {
			return err.Error() + ": " + body
		}
	}
	return err.Error()
}

// apiErrorBody extracts a bounded, trimmed error body from apiErr: RawJSON()
// first, falling back to apiErr.Response.Body (non-destructively re-buffered)
// when the SDK's `"error"` extractor returned empty (e.g. Gemini's JSON-array
// error envelope `[{"error": {...}}]`).
func apiErrorBody(apiErr *openai.Error) string {
	if apiErr == nil {
		return ""
	}
	if raw := strings.TrimSpace(apiErr.RawJSON()); raw != "" {
		return truncateErrorBody(raw)
	}
	if apiErr.Response == nil || apiErr.Response.Body == nil {
		return ""
	}
	orig := apiErr.Response.Body
	buf, _ := io.ReadAll(io.LimitReader(orig, maxErrorBodyBytes+1))
	apiErr.Response.Body = struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(buf), orig),
		Closer: orig,
	}
	return truncateErrorBody(strings.TrimSpace(string(buf)))
}

// truncateErrorBody bounds s to maxErrorBodyBytes without splitting a UTF-8
// rune.
func truncateErrorBody(s string) string {
	if len(s) <= maxErrorBodyBytes {
		return s
	}
	n := maxErrorBodyBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n]) + "…"
}

// missingKeyHint renders the actionable tail of the missing-key error, naming the
// provider env var when the preset supplied one.
func (c *Client) missingKeyHint() string {
	if c.apiKeyEnvHint == "" {
		return " (pass it to New)"
	}
	return fmt.Sprintf(" (set %s or pass it to New)", c.apiKeyEnvHint)
}

// toMessages maps the [llm] conversation onto OpenAI chat messages. Unlike
// Anthropic, the system prompt stays in the list as a "system"-role message. An
// assistant turn that requested tools renders its [llm.ToolCall]s as the
// tool_calls array (arguments as a JSON string). Each [llm.RoleTool] message
// expands to one tool-role message PER result, correlated by tool_call_id — the
// OpenAI shape, where parallel results are separate messages rather than blocks
// on one message (ADR-0028).
//
// When foldSystem is true, every non-blank [llm.RoleSystem] message (wherever
// it sits — e.g. the leading Persona plus ADR-0059's trailing volatile tail) is
// collected in original order, joined with "\n\n", and emitted as a single
// leading "system"-role message ahead of all non-system messages. This prevents
// gateways whose OpenAI-compat layer maps multiple system messages onto one
// systemInstruction by keeping only the last (notably Gemini) from silently
// dropping earlier system messages. Input msgs is never mutated.
func toMessages(msgs []llm.Message, extras *toolExtraStore, foldSystem bool) []openai.ChatCompletionMessageParamUnion {
	if !foldSystem {
		out := make([]openai.ChatCompletionMessageParamUnion, 0, len(msgs))
		for _, m := range msgs {
			switch m.Role {
			case llm.RoleSystem:
				out = append(out, openai.SystemMessage(m.Text))
			case llm.RoleAssistant:
				out = append(out, assistantMessage(m, extras))
			case llm.RoleTool:
				out = append(out, toolResultMessages(m)...)
			default: // RoleUser and any unknown role
				out = append(out, openai.UserMessage(m.Text))
			}
		}
		return out
	}

	var systemParts []string
	nonSystem := make([]openai.ChatCompletionMessageParamUnion, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case llm.RoleSystem:
			if strings.TrimSpace(m.Text) != "" {
				systemParts = append(systemParts, m.Text)
			}
		case llm.RoleAssistant:
			nonSystem = append(nonSystem, assistantMessage(m, extras))
		case llm.RoleTool:
			nonSystem = append(nonSystem, toolResultMessages(m)...)
		default: // RoleUser and any unknown role
			nonSystem = append(nonSystem, openai.UserMessage(m.Text))
		}
	}
	if len(systemParts) == 0 {
		return nonSystem
	}
	out := make([]openai.ChatCompletionMessageParamUnion, 0, 1+len(nonSystem))
	out = append(out, openai.SystemMessage(strings.Join(systemParts, "\n\n")))
	out = append(out, nonSystem...)
	return out
}

// assistantMessage renders an assistant [llm.Message]. A turn that only spoke
// uses the SDK's plain helper; a turn that requested tools carries its spoken
// text (if any) plus one tool_call per [llm.ToolCall], the arguments travelling
// as a JSON string per the OpenAI wire shape. When extras holds a stored
// `extra_content` payload for a tool call's ID (e.g. Gemini's
// `google.thought_signature`), it is reattached verbatim via SetExtraFields;
// calls without stored extra_content stay byte-identical on the wire.
func assistantMessage(m llm.Message, extras *toolExtraStore) openai.ChatCompletionMessageParamUnion {
	if len(m.ToolCalls) == 0 {
		return openai.AssistantMessage(m.Text)
	}
	am := openai.ChatCompletionAssistantMessageParam{}
	if m.Text != "" {
		am.Content.OfString = openai.String(m.Text)
	}
	am.ToolCalls = make([]openai.ChatCompletionMessageToolCallUnionParam, 0, len(m.ToolCalls))
	for _, tc := range m.ToolCalls {
		args := string(tc.Input)
		if args == "" || !json.Valid([]byte(args)) {
			// A no-argument call — or a malformed argument string that already
			// surfaced as an error ToolResult on round 0 — still needs valid JSON
			// here; strict OpenAI-compat gateways (e.g. Gemini) parse
			// function.arguments as JSON on replay and reject invalid strings with
			// HTTP 400 INVALID_ARGUMENT, preventing the model from recovering.
			args = "{}"
		}
		fnCall := &openai.ChatCompletionMessageFunctionToolCallParam{
			ID: tc.ID,
			Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{
				Name:      tc.Name,
				Arguments: args,
			},
		}
		if extra := extras.get(tc.ID); len(extra) > 0 {
			fnCall.SetExtraFields(map[string]any{
				"extra_content": extra,
			})
		}
		am.ToolCalls = append(am.ToolCalls, openai.ChatCompletionMessageToolCallUnionParam{
			OfFunction: fnCall,
		})
	}
	return openai.ChatCompletionMessageParamUnion{OfAssistant: &am}
}

// toolResultMessages expands a [llm.RoleTool] message into one tool-role message
// per result, each keyed by its tool_call_id — OpenAI's shape, where parallel
// results are separate messages (ADR-0028).
func toolResultMessages(m llm.Message) []openai.ChatCompletionMessageParamUnion {
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(m.ToolResults))
	for _, tr := range m.ToolResults {
		out = append(out, openai.ToolMessage(tr.Content, tr.CallID))
	}
	return out
}

// toToolChoice maps the [llm.ToolChoice] knob onto the OpenAI tool_choice union
// (#398/#399): Auto (the zero value) and None/Required serialize as the bare
// strings "auto"/"none"/"required"; Tool serializes as the named-function object
// pinning the model to one tool. The Auto default keeps the pre-#398 wire
// byte-identical for every turn that never sets a choice.
func toToolChoice(tc llm.ToolChoice) openai.ChatCompletionToolChoiceOptionUnionParam {
	switch tc.Mode {
	case llm.ToolChoiceNone:
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: openai.String("none")}
	case llm.ToolChoiceRequired:
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: openai.String("required")}
	case llm.ToolChoiceTool:
		return openai.ChatCompletionToolChoiceOptionUnionParam{
			OfFunctionToolChoice: &openai.ChatCompletionNamedToolChoiceParam{
				Function: openai.ChatCompletionNamedToolChoiceFunctionParam{Name: tc.Tool},
			},
		}
	default: // ToolChoiceAuto / zero
		return openai.ChatCompletionToolChoiceOptionUnionParam{OfAuto: openai.String("auto")}
	}
}

// toTools maps the [llm.ToolDef]s onto the OpenAI function-tools array. Returns
// nil for an empty input so the request omits the field. The input JSON Schema is
// decoded into the SDK's parameters map; a malformed schema (it never is in
// practice — the registry builds it) sends the tool without parameters rather
// than failing the turn.
func toTools(defs []llm.ToolDef) []openai.ChatCompletionToolUnionParam {
	if len(defs) == 0 {
		return nil
	}
	tools := make([]openai.ChatCompletionToolUnionParam, 0, len(defs))
	for _, d := range defs {
		fn := openai.FunctionDefinitionParam{Name: d.Name}
		if d.Description != "" {
			fn.Description = openai.String(d.Description)
		}
		if len(d.InputSchema) > 0 {
			var params openai.FunctionParameters
			if err := json.Unmarshal(d.InputSchema, &params); err == nil {
				fn.Parameters = params
			}
		}
		tools = append(tools, openai.ChatCompletionFunctionTool(fn))
	}
	return tools
}

// streamEvents drains the SDK chunk stream and emits the corresponding
// [llm.StreamEvent]s on ch. It closes ch on stream end (after an [llm.EventDone]),
// ctx cancellation, or the first read/parse error. A parse/transport failure or a
// response exceeding the stream budget (maxStreamBytes raw chunk-JSON bytes or
// maxStreamChunks chunks) emits a terminal [llm.EventError] first so
// consumers never mistake a truncated stream for a complete reply; a ctx
// cancellation closes with neither terminal event. The stream is closed before
// return so the connection is released.
//
// Tool calls stream incrementally: the first delta for a given tool_calls index
// carries the id and function.name; later deltas with the same index append
// function.arguments fragments. A completed call is flushed as one
// [llm.EventToolCall] when finish_reason arrives (OpenAI emits no per-call stop,
// so the finish chunk closes out all pending calls in arrival order).
// pendingTool accumulates one streamed tool_call across SSE chunks until
// finish_reason flushes it as an [llm.EventToolCall].
type pendingTool struct {
	id           string
	name         string
	args         strings.Builder
	extraContent json.RawMessage
}

// isNewToolCall reports whether an incoming tool_call delta starts a brand-new
// call rather than continuing the active pending call at the same tc.Index.
//
// Spec-compliant OpenAI streams increment tc.Index for each parallel tool call
// (0, 1, 2, …) and omit id/name on subsequent argument-fragment deltas.
// Google's OpenAI-compatible Gemini endpoint, however, frequently emits
// parallel tool calls with a hardcoded or omitted index (every call decodes to
// index 0). Without this check, parallel calls collide into one pendingTool:
// the later call overwrites id/name, concatenates its JSON arguments onto the
// earlier call's JSON (`{}{"query":"..."}`), and steals the first call's
// extra_content (thought_signature) — breaking tool argument decoding AND
// triggering a round-1 HTTP 400 INVALID_ARGUMENT from Gemini.
func isNewToolCall(pt *pendingTool, tc openai.ChatCompletionChunkChoiceDeltaToolCall) bool {
	// Distinct non-empty IDs on the same index always denote separate calls
	// (including parallel calls to the same tool name).
	if tc.ID != "" && pt.id != "" && tc.ID != pt.id {
		return true
	}
	// When a gateway omits (or repeats) the call ID on colliding indices, a
	// different function name — or a repeated function name after the previous
	// call already holds complete JSON arguments — signals a new call.
	if tc.Function.Name != "" && pt.name != "" {
		if tc.Function.Name != pt.name {
			return true
		}
		if tc.Function.Arguments != "" && pt.args.Len() > 0 && json.Valid([]byte(pt.args.String())) {
			return true
		}
	}
	return false
}

func (c *Client) streamEvents(ctx context.Context, stream *ssestream.Stream[openai.ChatCompletionChunk], ch chan<- llm.StreamEvent) {
	defer close(ch)
	defer stream.Close()
	defer safego.Recover(ctx, safego.ComponentProvider)

	byIndex := map[int64]*pendingTool{}
	var ordered []*pendingTool

	send := func(ev llm.StreamEvent) bool {
		select {
		case <-ctx.Done():
			return false
		case ch <- ev:
			return true
		}
	}
	fail := func(msg string) { send(llm.StreamEvent{Type: llm.EventError, Err: msg}) }

	// flushTools emits an EventToolCall for every accumulated call, in arrival
	// order. Returns false if the context was cancelled mid-flush.
	flushTools := func() bool {
		for _, pt := range ordered {
			if pt == nil {
				continue
			}
			args := pt.args.String()
			if args == "" {
				args = "{}" // a no-argument tool streams no argument fragments
			}
			id := pt.id
			if id == "" {
				id = fmt.Sprintf("call_synth_%d", c.synthID.Add(1))
			}
			if len(pt.extraContent) > 0 {
				// Store BEFORE sending EventToolCall so a consumer that
				// immediately starts round 1 on receipt sees the cached
				// extra_content with a happens-before edge.
				c.toolExtras.put(id, pt.extraContent)
			}
			if !send(llm.StreamEvent{
				Type:     llm.EventToolCall,
				ToolCall: llm.ToolCall{ID: id, Name: pt.name, Input: json.RawMessage(args)},
			}) {
				return false
			}
		}
		ordered = ordered[:0]
		clear(byIndex)
		return true
	}

	// Defense in depth behind the transport-level raw-byte cap (budgetTransport,
	// which bounds even streams the SDK drains without surfacing chunks): every
	// decoded chunk also counts — its re-serialized JSON against maxStreamBytes
	// and its count against maxStreamChunks — so a zero-content chunk flood trips
	// a specific budget error here long before the transport cap.
	var totalBytes, totalChunks int
	// lastUsage / hasUsage track the latest non-zero chunk.Usage across the whole
	// stream (#127, #804, ADR-0045). OpenAI and Groq send usage only on a trailing
	// empty-choices chunk, while Gemini's OpenAI-compatible endpoint sends
	// cumulative usage on every chunk; overwriting on each non-zero update and
	// emitting once at stream end handles both.
	var lastUsage llm.Usage
	var hasUsage bool
	// doneReason / hasDone defer EventDone until after the loop so the single
	// EventUsage always precedes EventDone, including when a trailing empty-choices
	// usage chunk arrives after finish_reason.
	var doneReason string
	var hasDone bool
	emitUsage := func() bool {
		if !hasUsage {
			return true
		}
		hasUsage = false
		return send(llm.StreamEvent{Type: llm.EventUsage, Usage: lastUsage})
	}

	for stream.Next() {
		if ctx.Err() != nil {
			return
		}
		chunk := stream.Current()
		if totalChunks++; totalChunks > maxStreamChunks {
			if !emitUsage() {
				return
			}
			fail(fmt.Sprintf("%s: response stream exceeded %d chunks", c.name, maxStreamChunks))
			return
		}
		if totalBytes += len(chunk.RawJSON()); totalBytes > maxStreamBytes {
			if !emitUsage() {
				return
			}
			fail(fmt.Sprintf("%s: response stream exceeded %d bytes", c.name, maxStreamBytes))
			return
		}
		// Capture usage BEFORE the empty-choices skip below: the trailing usage chunk
		// (include_usage) arrives with an empty choices array, so the continue guard
		// would otherwise swallow it silently (#127, ADR-0045). Overwrite on every
		// non-zero prompt/completion count so Gemini-style cumulative usage updates
		// keep the final totals rather than latching on the first chunk (#804).
		if u := chunk.Usage; u.PromptTokens > 0 || u.CompletionTokens > 0 {
			if u.PromptTokens > 0 {
				lastUsage.InputTokens = int(u.PromptTokens)
			}
			if u.CompletionTokens > 0 {
				lastUsage.OutputTokens = int(u.CompletionTokens)
			}
			hasUsage = true
		}
		if len(chunk.Choices) == 0 {
			continue // usage-only or otherwise choice-less trailing chunk
		}
		choice := chunk.Choices[0]

		if delta := choice.Delta.Content; delta != "" {
			if !send(llm.StreamEvent{Type: llm.EventText, Text: delta}) {
				return
			}
		}

		for _, tc := range choice.Delta.ToolCalls {
			pt := byIndex[tc.Index]
			if pt == nil || isNewToolCall(pt, tc) {
				pt = &pendingTool{}
				byIndex[tc.Index] = pt
				ordered = append(ordered, pt)
			}
			if tc.ID != "" {
				pt.id = tc.ID
			}
			if tc.Function.Name != "" {
				pt.name = tc.Function.Name
			}
			if args := tc.Function.Arguments; args != "" {
				pt.args.WriteString(args)
			}
			// Untyped ExtraFields in openai-go carry status=invalid (no typed
			// destination field exists), so read Raw() directly rather than
			// checking Valid(). Ignore empty or JSON null values so a later
			// delta cannot clobber an earlier extra_content.
			if f, ok := tc.JSON.ExtraFields["extra_content"]; ok {
				if raw := strings.TrimSpace(f.Raw()); raw != "" && raw != "null" {
					pt.extraContent = json.RawMessage(raw)
				}
			}
		}

		if choice.FinishReason != "" {
			if !flushTools() {
				return
			}
			hasDone = true
			doneReason = choice.FinishReason
		}
	}

	if err := stream.Err(); err != nil {
		if ctx.Err() != nil {
			return // cancellation closes cleanly; not a stream failure
		}
		if !emitUsage() {
			return
		}
		// A provider tool_use_failed surfaces here as an in-stream error frame
		// (the SDK sets stream.Err() from a data: {"error":{…}} chunk). Classify it
		// so the agenttool bridge retries the round rather than abandon the turn
		// (#398); any other stream failure stays the default unclassified error.
		msg := fmt.Sprintf("%s: read stream: %s", c.name, err.Error())
		if isToolSyntaxErr(err) {
			send(llm.StreamEvent{Type: llm.EventError, Err: msg, ErrClass: llm.ErrClassToolSyntax})
			return
		}
		fail(msg)
		return
	}
	if ctx.Err() != nil {
		return
	}
	if !emitUsage() {
		return
	}
	if hasDone {
		send(llm.StreamEvent{Type: llm.EventDone, StopReason: doneReason})
	}
}

// toolUseFailedCode is the provider error code Groq (and other OpenAI-compat
// gateways) return when the model emitted malformed pseudo-XML instead of a native
// tool call. Detecting it is what lets the agenttool bridge retry the round and, on
// a repeat, regenerate tool-less rather than abandon the voice turn (#398).
const toolUseFailedCode = "tool_use_failed"

// isToolSyntaxErr reports whether err carries the provider's tool_use_failed code,
// on either detection path: the SDK's typed [*openai.Error] (a 400 start error,
// whose Code / RawJSON body carries it) or the in-stream [ssestream.StreamError]
// (whose message embeds the error-object JSON). It reads the typed Code first, then
// falls back to extracting the first embedded JSON object and reading its "code" —
// so neither path relies on brittle whole-string substring matching.
func isToolSyntaxErr(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		if apiErr.Code == toolUseFailedCode {
			return true
		}
		if codeInJSON(apiErrorBody(apiErr)) == toolUseFailedCode {
			return true
		}
	}
	return codeInJSON(err.Error()) == toolUseFailedCode
}

// codeInJSON extracts the first '{'-delimited JSON object embedded in s and returns
// its error code — either a top-level "code" or a nested "error":{"code"} — or ""
// if nothing parses. A [json.Decoder] is used so trailing text after the object
// (the StreamError's prefix leaves none, but a defensive parse costs nothing) does
// not defeat the decode.
func codeInJSON(s string) string {
	i := strings.IndexByte(s, '{')
	if i < 0 {
		return ""
	}
	var probe struct {
		Code  string `json:"code"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&probe); err != nil {
		return ""
	}
	if probe.Code != "" {
		return probe.Code
	}
	return probe.Error.Code
}
