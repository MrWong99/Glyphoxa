// Package agenttool bridges the streaming LLM layer (pkg/voice/llm) to the
// vendor-agnostic tool-use loop (pkg/tool), giving an Agent Tool use without
// either side learning about the other.
//
// It is the one place that imports both pkg/voice/llm (+ a concrete provider
// like anthropic) and pkg/tool. Two pieces:
//
//   - [providerAdapter] satisfies [tool.Provider] over a streaming
//     [llm.Provider]: it drains one completion stream into the single
//     [tool.AssistantMessage] the loop's [tool.Provider.Generate] expects
//     (accumulate text deltas, collect tool calls), so the non-streaming loop
//     drives the streaming adapter (ADR-0028).
//   - [Engine] satisfies [agent.Engine]: it converts the Hot Context the Agent
//     loop assembled ([]llm.Message) into [tool.Message]s, runs [tool.Loop.Run]
//     to completion (Generate → execute granted Tools → feed results back →
//     Generate again), and returns the model's final text.
//
// Wiring it into an Agent: build the [Engine] and pass it as [agent.Config].Engine.
// With empty grants the loop simply does one Generate and returns text, so the
// same path covers the no-tool case; the agent package never imports pkg/tool.
package agenttool

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/providererr"
	"github.com/MrWong99/Glyphoxa/pkg/voice/retry"
)

// roundCounterKey is the context key under which [Engine.Generate] stores a
// fresh per-turn round counter (an *int starting at 0). The adapter reads and
// increments it per [tool.Provider.Generate] call so round_index is scoped to
// one turn — never a field on the shared [providerAdapter], which would bleed
// across the concurrent turns barge-in (ADR-0027, a zero barge confirm window) allows.
type roundCounterKey struct{}

// withRoundCounter returns ctx carrying a fresh per-turn round counter.
func withRoundCounter(ctx context.Context) context.Context {
	n := 0
	return context.WithValue(ctx, roundCounterKey{}, &n)
}

// nextRound returns the 0-based round index for this call and advances the
// per-turn counter. A ctx without a counter (the adapter exercised outside an
// Engine.Generate turn) yields 0 every call rather than panicking.
func nextRound(ctx context.Context) int {
	p, _ := ctx.Value(roundCounterKey{}).(*int)
	if p == nil {
		return 0
	}
	i := *p
	*p++
	return i
}

// forcedChoiceKey is the context key under which [withForcedToolChoice] stores a
// one-shot tool-choice override the adapter applies to the FIRST completion of a
// turn. It is consumed exactly once (later rounds revert to auto), so a caller can
// force e.g. tool_choice "required" on the opening round without pinning every
// subsequent round.
type forcedChoiceKey struct{}

// forcedChoice is the one-shot holder behind [forcedChoiceKey]: the once gate makes
// [consumeForcedChoice] hand the override to the first caller only.
type forcedChoice struct {
	choice llm.ToolChoice
	mu     sync.Mutex
	done   bool
}

// withForcedToolChoice returns ctx carrying a one-shot tool-choice override the
// adapter applies to the FIRST [llm.Provider.Complete] of the turn (#399 consumes
// this to force a tool call on the opening round; #398 ships the seam). Later rounds
// revert to the default auto. Shipped now with adapter consumption wired but unused
// by [Engine.Generate] / [Engine.GenerateStream] themselves.
func withForcedToolChoice(ctx context.Context, choice llm.ToolChoice) context.Context {
	return context.WithValue(ctx, forcedChoiceKey{}, &forcedChoice{choice: choice})
}

// consumeForcedChoice returns the one-shot forced tool choice and true the first
// time it is called on a ctx carrying one, then (zero, false) forever after — so
// only the turn's first completion is forced. A ctx without an override yields
// (zero, false) immediately.
func consumeForcedChoice(ctx context.Context) (llm.ToolChoice, bool) {
	f, _ := ctx.Value(forcedChoiceKey{}).(*forcedChoice)
	if f == nil {
		return llm.ToolChoice{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done {
		return llm.ToolChoice{}, false
	}
	f.done = true
	return f.choice, true
}

// calledToolsKey is the context key under which [withCalledTools] stores the
// per-turn recorder of Tool-call activity. The invented-roll guard (#399) reads
// back the EXECUTED results (#438) to answer "did the dice Tool really run this
// turn" — the signal the post-hoc regeneration hinges on. Requested-call names
// are recorded alongside for observability only: a requested name proves
// nothing about execution (the degrade path refuses an over-budget round's
// calls and drops the final-answer round's, and an errored execution yields no
// legitimate roll).
type calledToolsKey struct{}

// calledTools is the per-turn recorder behind [calledToolsKey]: the adapter
// marks every Tool the model emitted a call for on rounds whose calls can still
// execute (names — observability), and the loop's OnToolResult wiring records
// each successfully executed Tool's result content (#438) so the regen guard
// can verify a narration against what was actually rolled. The guard answers
// "did dice run" with [resultsFor], never [has]: a name alone cannot tell a
// refused, dropped, or errored call from a real roll (the #399 degrade-path
// leak). Safe for the loop's single goroutine plus the race detector.
type calledTools struct {
	mu      sync.Mutex
	names   map[string]bool
	results map[string][]string
}

// newCalledTools builds an empty per-turn called-Tools recorder.
func newCalledTools() *calledTools {
	return &calledTools{names: map[string]bool{}, results: map[string][]string{}}
}

// withCalledTools returns ctx carrying c, so the adapter records executed tool-call
// names into it as the turn runs.
func withCalledTools(ctx context.Context, c *calledTools) context.Context {
	return context.WithValue(ctx, calledToolsKey{}, c)
}

// has reports whether a call for name was REQUESTED this turn on a round that
// could still execute it — observability only (the guard's regen log); whether
// anything actually ran is answered by [resultsFor].
func (c *calledTools) has(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.names[name]
}

// resultsFor returns the executed-result contents recorded for name this turn
// (#438) — the dice Tool's actual result lines the regen consistency check
// verifies the narration against.
func (c *calledTools) resultsFor(name string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.results[name]...)
}

// recordCalledTools marks every tool-call name in calls on the per-turn recorder
// ctx carries, if any (a ctx without one is a silent no-op — the pre-#399 path and
// the forced regeneration round both run without a recorder). The loop's marked
// final-answer round is skipped entirely: [tool.Loop] drops that round's calls
// un-executed in favour of its prose, so recording them would mark a never-run
// Tool as called for the rest of the turn (the #399 degrade-path leak).
func recordCalledTools(ctx context.Context, calls []tool.ToolCall) {
	if tool.IsFinalAnswerRound(ctx) {
		return
	}
	c, _ := ctx.Value(calledToolsKey{}).(*calledTools)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tc := range calls {
		c.names[tc.Name] = true
	}
}

// markCalledTool marks a single Tool name on the per-turn recorder ctx carries, if
// any (a no-op otherwise). It is the seam for a call the adapter never saw as a
// provider-native ToolCall — a pkg/tool-recovered pseudo-XML call (#410/#399).
func markCalledTool(ctx context.Context, name string) {
	c, _ := ctx.Value(calledToolsKey{}).(*calledTools)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names[name] = true
}

// markToolResult records one executed Tool's result content on the per-turn
// recorder ctx carries, if any (#438). An executed result implies the Tool was
// called, so the name is marked too — the loop's OnToolResult wiring feeds this
// regardless of whether the call was provider-native or pseudo-recovered.
func markToolResult(ctx context.Context, name, content string) {
	c, _ := ctx.Value(calledToolsKey{}).(*calledTools)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names[name] = true
	c.results[name] = append(c.results[name], content)
}

// providerAdapter makes a streaming [llm.Provider] usable as the non-streaming
// [tool.Provider] the tool-use loop drives. model and maxTokens are baked in
// here because [tool.Provider.Generate] carries no generation knobs — the
// per-Agent LLM config lives on the bridge, not in the loop.
//
// rec/provName carry the A3 instrumentation: one [observe.StageRecorder.LLMRound]
// span per [llm.Provider.Complete] (with round_index/had_tool_call, separating
// H1 thinking from H2 extra rounds) plus a provider-call counter per call. Both
// default to no-ops (observe.Discard, empty provider label) so the keyless path
// and any caller that did not opt in stay silent.
type providerAdapter struct {
	provider  llm.Provider
	model     string
	maxTokens int

	rec      observe.StageRecorder
	provName observe.Provider

	// retry bounds transient-failure retries around the LLM START call (#124,
	// ADR-0044): a single 429/5xx or net.Error is retried with backoff before the
	// stream is drained, a non-retryable error fails fast, and a barge cutting ctx
	// aborts at once — bounded by the Replier's per-turn deadline. ONLY the start is
	// retried; a mid-stream failure is never retried (deltas may already be spoken).
	// Zero value is a valid retries-on policy; [WithRetry] threads the shared one.
	retry retry.Policy
}

// Generate implements [tool.Provider]. It issues one streaming completion for
// the conversation and declared Tools, drains the stream, and returns the
// accumulated assistant text plus any tool calls the model requested. A
// Provider start error propagates. A stream that ends without an
// [llm.EventDone] — an [llm.EventError], a ctx cancellation, or a silent
// truncation — is an error, never a partial answer presented as complete.
//
// It records one LLMRound span around the Complete+drain (the H1/H2 cut) and a
// ProviderCall/ProviderError counter for the call. round_index comes from the
// per-turn counter in ctx (see [withRoundCounter]); had_tool_call is known once
// the stream is drained.
func (a providerAdapter) Generate(ctx context.Context, messages []tool.Message, tools []tool.Decl) (tool.AssistantMessage, error) {
	return a.complete(ctx, messages, tools, nil)
}

// GenerateStream implements [tool.StreamingProvider]: same as [Generate], but it
// forwards each prose delta to onText as it streams (B1) — tool-call arguments
// are not forwarded. The A3 per-round instrumentation is identical to Generate's
// (see [complete]), so the streaming production path does not lose the LLMRound /
// provider-call metrics.
func (a providerAdapter) GenerateStream(ctx context.Context, messages []tool.Message, tools []tool.Decl, onText func(delta string) error) (tool.AssistantMessage, error) {
	return a.complete(ctx, messages, tools, onText)
}

// attemptKind classifies how one [providerAdapter.attempt] ended, so [complete]
// records the round's final-outcome metrics (LLMRound / ProviderCall, ADR-0044) and
// meters usage (ADR-0045) in one place rather than duplicating the rules per branch.
type attemptKind int

const (
	kindSuccess   attemptKind = iota // clean EventDone
	kindBarge                        // onText returned an error mid-drain (the consumer stopped generation)
	kindStartErr                     // Complete could not start (retry.Do exhausted / non-retryable)
	kindStreamErr                    // terminal EventError (may carry a tool-syntax class)
	kindTruncated                    // stream ended without EventDone, ctx still live
	kindCtxErr                       // stream ended without EventDone because ctx was cancelled
)

// attemptResult is one [providerAdapter.attempt]'s outcome, drained but not yet
// metered — [complete] inspects kind to record the final-outcome span/counter and
// the reported-or-estimate usage exactly once for the whole round.
type attemptResult struct {
	msg            tool.AssistantMessage
	forwardedDelta bool // a prose delta was forwarded to onText before the outcome
	haveUsage      bool
	usage          llm.Usage
	err            error // nil only on kindSuccess
	kind           attemptKind
}

// complete issues one logical round (one requested choice, with an in-turn retry
// and a tool-less fallback for the tool-syntax failure class) and records the A3
// per-round span + provider-call counter + usage on the FINAL outcome only
// (ADR-0044/0045). When onText is non-nil each [llm.EventText] delta is forwarded as
// it arrives (the streaming path); an error onText returns aborts the drain and
// propagates.
//
// Tool-syntax policy (#398, tool-armed rounds only): a round that fails with the
// provider's tool_use_failed class and has NOT yet forwarded any prose is retried
// once with the same tools+choice (no backoff); a second failure of the same class
// regenerates tool-less (tools stay DECLARED, tool_choice none — the conversation
// may hold prior tool_call/tool messages). If the tool-less attempt ALSO fails with
// the same class (#427: some models call a tool despite tool_choice none) and the
// conversation holds no prior tool messages, one final attempt strips the tool
// declarations entirely; with prior tool messages the failure propagates. A round
// that already forwarded a delta is never retried (ADR-0044 mid-stream rule), and a
// ctx cancellation between attempts aborts. Every malformed generation increments
// MalformedToolGen so provider flake stays visible even when the turn fully
// recovers.
func (a providerAdapter) complete(ctx context.Context, messages []tool.Message, tools []tool.Decl, onText func(delta string) error) (tool.AssistantMessage, error) {
	round := nextRound(ctx)
	start := time.Now()

	// The requested tool choice: a one-shot forced override on the turn's first
	// completion (#399 seam), else the default auto. Consumed here so later rounds
	// revert to auto.
	choice := a.requestedChoice(ctx)
	if tool.IsFinalAnswerRound(ctx) {
		// The loop's forced final-answer round (tool budget exhausted / no
		// progress): disarm tool use for this generation while keeping the
		// Tools DECLARED — the conversation holds prior tool_call/tool
		// messages, and stripping the declarations risks a provider 400 on the
		// dangling references (the #420/#427 rule). If the provider rejects
		// even the none-choice attempt, the #427 strip-tools escape below still
		// applies under its usual no-tool-history guard.
		choice = llm.ToolChoice{Mode: llm.ToolChoiceNone}
	}

	res := a.attempt(ctx, messages, tools, choice, onText)

	// Tool-syntax retry + tool-less fallback — tool-armed rounds only (a no-tool round
	// can never emit a tool_use_failed, and never retries per ADR-0044).
	if len(tools) > 0 {
		if a.isToolSyntax(res) {
			// Attempt 2: immediate retry, same tools + choice (no backoff).
			a.rec.MalformedToolGen(a.provName, observe.MalformedStreamError)
			// The failed attempt is being discarded; meter any usage it already
			// reported so a retried round's provider-REPORTED tokens are not dropped
			// (reported-only, never an estimate — ADR-0045).
			a.recordReportedUsage(res.haveUsage, res.usage)
			if err := ctx.Err(); err != nil {
				return a.abortBetweenAttempts(ctx, err) // barge between attempts aborts
			}
			res = a.attempt(ctx, messages, tools, choice, onText)

			if a.isToolSyntax(res) {
				// Attempt 3: regenerate tool-less. Tools stay declared; tool_choice none.
				a.rec.MalformedToolGen(a.provName, observe.MalformedStreamError)
				a.recordReportedUsage(res.haveUsage, res.usage)
				slog.Warn("agenttool: repeated tool_use_failed; regenerating tool-less",
					"provider", string(a.provName), "round", round)
				if err := ctx.Err(); err != nil {
					return a.abortBetweenAttempts(ctx, err)
				}
				res = a.attempt(ctx, messages, tools, llm.ToolChoice{Mode: llm.ToolChoiceNone}, onText)

				if a.isToolSyntax(res) {
					// Attempt 4 (#427): some models ignore tool_choice none and call a
					// tool anyway, which the provider rejects at the wire — so the #398
					// fallback itself failed. The third malformed generation is counted
					// either way. When the conversation holds NO prior tool_call/tool
					// messages, ONE final attempt is made with the tool declarations
					// stripped entirely: with nothing declared there is nothing to call,
					// so this failure class is impossible. With prior tool messages the
					// error propagates as before — stripping the declarations there
					// risks a provider 400 on the now-dangling tool references (the
					// reason #420 kept tools declared on the none-attempt).
					a.rec.MalformedToolGen(a.provName, observe.MalformedStreamError)
					a.recordReportedUsage(res.haveUsage, res.usage)
					if !hasToolHistory(messages) {
						slog.Warn("agenttool: tool-less fallback still failed tool-syntax; regenerating with tools stripped",
							"provider", string(a.provName), "round", round)
						if err := ctx.Err(); err != nil {
							return a.abortBetweenAttempts(ctx, err)
						}
						res = a.attempt(ctx, messages, nil, llm.ToolChoice{}, onText)
					}
				}
			}
		}
	}

	// Record which Tools the resolved round asked to run (observability for the
	// #399 invented-roll guard's log; the guard itself keys on EXECUTED results,
	// fed by the loop's OnToolResult). A no-op unless this turn installed a
	// [calledTools] set, and skipped on the final-answer round, whose calls the
	// loop drops un-executed.
	recordCalledTools(ctx, res.msg.ToolCalls)
	return a.recordOutcome(ctx, round, start, messages, res)
}

// hasToolHistory reports whether the conversation already carries a tool_call or
// tool-result message — the #427 guard condition: only a tool-history-free
// conversation may have its tool declarations stripped on the final degrade
// attempt (a prior tool reference with no matching declaration risks a provider
// 400).
func hasToolHistory(messages []tool.Message) bool {
	for _, m := range messages {
		if len(m.ToolCalls) > 0 || len(m.ToolResults) > 0 {
			return true
		}
	}
	return false
}

// isToolSyntax reports whether res failed with the provider's tool-syntax class AND
// had not yet forwarded a prose delta — the two conditions the #398 retry / fallback
// requires (a mid-stream failure after audio already went out is never re-driven,
// ADR-0044).
func (a providerAdapter) isToolSyntax(res attemptResult) bool {
	if res.forwardedDelta {
		return false
	}
	var tse *providererr.ToolSyntaxError
	return errors.As(res.err, &tse)
}

// abortBetweenAttempts records the provider-call outcome for a ctx cancellation
// that lands between tool-syntax attempts, then returns the ctx error. Without
// this the between-attempts abort bypassed [recordOutcome] entirely, silently
// dropping the provider_call the other cancel paths (kindStartErr, kindCtxErr)
// record — so a barge here went uncounted. It classifies via the shared
// [observe.CallOutcome] rule (a barge cancel is OutcomeCanceled, not a fault; a
// deadline is a timeout fault), matching kindStartErr.
func (a providerAdapter) abortBetweenAttempts(ctx context.Context, err error) (tool.AssistantMessage, error) {
	outcome := observe.CallOutcome(ctx, err)
	a.rec.ProviderCall(observe.StageLLM, a.provName, outcome)
	if outcome.IsFault() {
		a.rec.ProviderError(observe.StageLLM, a.provName)
	}
	return tool.AssistantMessage{}, err
}

// requestedChoice returns the tool choice for this round: the one-shot forced
// override on the turn's first completion (#399 seam), consumed here, else the
// zero-value auto.
func (a providerAdapter) requestedChoice(ctx context.Context) llm.ToolChoice {
	if tc, ok := consumeForcedChoice(ctx); ok {
		return tc
	}
	return llm.ToolChoice{}
}

// attempt issues ONE streaming completion for the round and drains it, classifying
// the outcome without recording any final-outcome metric (its caller [complete]
// owns those, once per round). It still bounds a transient START failure (429/5xx/
// net) with the injected retry backoff (#124, ADR-0044): only the start is retried,
// never a mid-stream delta failure (re-speak risk). A terminal EventError carrying
// [llm.ErrClassToolSyntax] is surfaced as a typed [*providererr.ToolSyntaxError] so
// [complete] can drive the tool-syntax policy.
func (a providerAdapter) attempt(ctx context.Context, messages []tool.Message, tools []tool.Decl, choice llm.ToolChoice, onText func(delta string) error) attemptResult {
	stream, err := retry.Do(ctx, a.retry, func(ctx context.Context) (<-chan llm.StreamEvent, error) {
		return a.provider.Complete(ctx, llm.Request{
			Model:      a.model,
			MaxTokens:  a.maxTokens,
			Messages:   toLLMMessages(messages),
			Tools:      toLLMToolDefs(tools),
			ToolChoice: choice,
		})
	})
	if err != nil {
		return attemptResult{err: err, kind: kindStartErr}
	}

	var out tool.AssistantMessage
	var text []byte
	var done bool
	var streamErr error
	var forwarded bool
	// usage/haveUsage stash the provider-reported token accounting from the additive
	// EventUsage (#127, ADR-0045); draining to close captures it whether it arrives
	// before or after EventDone.
	var usage llm.Usage
	var haveUsage bool
	for ev := range stream {
		switch ev.Type {
		case llm.EventText:
			text = append(text, ev.Text...)
			if onText != nil {
				if err := onText(ev.Text); err != nil {
					out.Text = string(text)
					return attemptResult{msg: out, forwardedDelta: forwarded, haveUsage: haveUsage, usage: usage, err: err, kind: kindBarge}
				}
				forwarded = true
			}
		case llm.EventToolCall:
			out.ToolCalls = append(out.ToolCalls, tool.ToolCall{
				ID:    ev.ToolCall.ID,
				Name:  ev.ToolCall.Name,
				Input: ev.ToolCall.Input,
			})
		case llm.EventUsage:
			usage, haveUsage = ev.Usage, true
		case llm.EventDone:
			done = true
		case llm.EventError:
			// A tool_use_failed is surfaced as a typed ToolSyntaxError so complete can
			// retry/fallback; an unclassified failure stays a plain error (propagates).
			switch ev.ErrClass {
			case llm.ErrClassToolSyntax:
				streamErr = &providererr.ToolSyntaxError{Op: "agenttool.complete", Msg: ev.Err}
			case llm.ErrClassRefusal:
				// A provider decline (#702): typed so the caller can tell it from a
				// transport fault. It takes no retry path — the tool-syntax policy
				// keys on its own type, and the same prompt is declined again.
				streamErr = &providererr.RefusalError{Op: "agenttool.complete", Msg: ev.Err}
			default:
				streamErr = errors.New(ev.Err)
			}
		}
	}
	if streamErr != nil {
		return attemptResult{forwardedDelta: forwarded, haveUsage: haveUsage, usage: usage, err: streamErr, kind: kindStreamErr}
	}
	if !done {
		if err := ctx.Err(); err != nil {
			return attemptResult{forwardedDelta: forwarded, haveUsage: haveUsage, usage: usage, err: err, kind: kindCtxErr}
		}
		return attemptResult{forwardedDelta: forwarded, haveUsage: haveUsage, usage: usage,
			err:  errors.New("agenttool: completion stream ended without done event (truncated response)"),
			kind: kindTruncated}
	}
	out.Text = string(text)
	return attemptResult{msg: out, forwardedDelta: forwarded, haveUsage: haveUsage, usage: usage, kind: kindSuccess}
}

// recordOutcome records the round's FINAL-outcome metrics (ADR-0044) and meters its
// usage (ADR-0045) from the resolved attempt, then returns the message/error the
// loop consumes. The per-kind rules preserve the pre-#398 behaviour exactly: a
// success or barge records one LLMRound + provider_call(ok); a start failure records
// provider_call with the shared [observe.CallOutcome] classification (a barge cancel
// is not a fault); a mid-stream / truncation failure records no provider_call
// (ADR-0044 does not meter mid-stream faults) but meters any reported usage.
func (a providerAdapter) recordOutcome(ctx context.Context, round int, start time.Time, messages []tool.Message, res attemptResult) (tool.AssistantMessage, error) {
	switch res.kind {
	case kindSuccess:
		a.rec.LLMRound(a.provName, round, len(res.msg.ToolCalls) > 0, time.Since(start))
		a.rec.ProviderCall(observe.StageLLM, a.provName, observe.OutcomeOK)
		a.recordUsage(res.haveUsage, res.usage, messages, res.msg.Text)
		return res.msg, nil

	case kindBarge:
		// The round produced output before its consumer stopped it: record it, and
		// meter only the provider-reported usage if it already arrived (never an
		// estimate). This is the rare path since the Replier drains generation
		// independently of playback (agent.Replier.streamTurn): a turn barged or
		// superseded while it is being SPOKEN has normally finished generating, so
		// its round ended kindSuccess and its real usage is metered in full. What
		// still lands here or in kindCtxErr is a turn cut while the provider was
		// still generating — the request is cancelled, the trailing usage chunk is
		// never sent, and ADR-0045 forbids inventing one.
		a.rec.LLMRound(a.provName, round, len(res.msg.ToolCalls) > 0, time.Since(start))
		a.rec.ProviderCall(observe.StageLLM, a.provName, observe.OutcomeOK)
		a.recordReportedUsage(res.haveUsage, res.usage)
		return res.msg, res.err

	case kindStartErr:
		// No completion happened; attribute to the LLM stage via the shared outcome
		// rule so a barge cancel is OutcomeCanceled (not a fault) while a vendor start
		// failure is OutcomeError (a fault), matching STT/TTS (#239 review).
		outcome := observe.CallOutcome(ctx, res.err)
		a.rec.ProviderCall(observe.StageLLM, a.provName, outcome)
		if outcome.IsFault() {
			a.rec.ProviderError(observe.StageLLM, a.provName)
		}
		return tool.AssistantMessage{}, res.err

	default: // kindStreamErr, kindTruncated, kindCtxErr
		// A mid-stream / truncation / cancel failure meters reported usage if it
		// arrived, else nothing (ADR-0045), and records no provider_call (ADR-0044).
		a.recordReportedUsage(res.haveUsage, res.usage)
		return tool.AssistantMessage{}, res.err
	}
}

// recordReportedUsage records provider-reported token usage if it arrived, else
// nothing — the error/barge rule (ADR-0045): a partial or failed turn is metered
// only by what the provider actually reported, never by a fabricated estimate.
func (a providerAdapter) recordReportedUsage(have bool, u llm.Usage) {
	if have {
		a.rec.LLMTokens(a.provName, a.model, u.InputTokens, u.OutputTokens)
	}
}

// recordUsage meters a completed round: the provider-reported counts, or a
// documented ceil(chars/4) estimate per direction over the sent conversation and
// the received text when the provider reported none — never zero (AC, ADR-0045).
// model rides only to the spend meter (ADR-0046); Prometheus drops it.
func (a providerAdapter) recordUsage(have bool, u llm.Usage, sent []tool.Message, received string) {
	if have {
		a.rec.LLMTokens(a.provName, a.model, u.InputTokens, u.OutputTokens)
		return
	}
	a.rec.LLMTokens(a.provName, a.model, textnorm.EstimateTokens(sentRunes(sent)), textnorm.EstimateTokens(utf8.RuneCountInString(received)))
}

// sentRunes sums the prose runes across the sent conversation — the input side of
// the estimate. It counts message text only (an approximation, as documented on the
// estimate path); tool-call arguments and results are not separately weighed.
func sentRunes(msgs []tool.Message) int {
	total := 0
	for _, m := range msgs {
		total += utf8.RuneCountInString(m.Text)
	}
	return total
}

// Engine is the [agent.Engine] that drives the tool-use loop. Build with
// [NewEngine] and pass as [agent.Config].Engine.
//
// It holds two pre-built loops over the same provider adapter: full (every
// granted Tool declared) and gated (the dice Tool dropped). Per turn it picks
// gated unless the latest user utterance shows dice intent ([needsDice]) — so a
// plain conversational turn never declares dice and is structurally a single LLM
// round, removing the empty tool-call round before first audio (latency
// investigation baseline finding #4). If the grants never included dice the two
// loops are identical and the pick is a no-op.
//
// web_search is gated the same way, by lookup intent ([needsLookup], ADR-0071):
// full and gated NEVER declare it, and an Agent granted it gets a second pair,
// fullSearch and gatedSearch, that do. A turn uses that pair only when the
// latest utterance asks for a lookup. Without the grant the second pair does
// not exist and full is built from the grants as given, so such an Engine
// behaves exactly as it did before the gate existed.
type Engine struct {
	full  *tool.Loop // every granted Tool declared, except web_search
	gated *tool.Loop // full minus the dice Tool
	// fullSearch and gatedSearch are full and gated WITH web_search declared;
	// nil unless webSearchGranted.
	fullSearch  *tool.Loop
	gatedSearch *tool.Loop
	// diceGranted records whether the dice Tool is among the grants at all; the
	// dice gate only arms the hardened path when it is (see [Engine.generate]).
	diceGranted bool
	// webSearchGranted records whether web_search is among the grants; the
	// lookup gate is consulted only when webSearchLookupGate is also true.
	webSearchGranted    bool
	webSearchLookupGate bool

	// agentID is this Agent's stable identity, stamped onto the turn ctx once per
	// Generate/GenerateStream via [tool.WithCaller] (S2, #296). A scope-narrowing
	// Tool handler (kg_query own_node) reads it back with [tool.CallerID] to scope
	// the read to THIS Agent's neighbourhood — the caller comes from here, never
	// the LLM's args, so the model cannot widen its scope. "" (a standalone bench
	// Agent, or a Persona with no persisted id) stamps an empty caller, which an
	// own-node handler treats as "no neighbourhood" rather than a wider fallback.
	agentID string

	// language is the gate language the dice keyword set is selected by (#226):
	// the Campaign Language, subtag-normalized via [gateLanguage] once at
	// construction ([WithLanguage]), so an arbitrary campaign string is parsed
	// once and the per-turn gate only does a cheap table lookup on the result.
	// The zero value "" selects the English keyword set ([needsDice] maps it to
	// "en") — the default when no Campaign Language is wired.
	language string

	// rec/provName carry the #125 full-turn instrumentation: one
	// [observe.StageRecorder.LLMTurn] span per Generate/GenerateStream (the whole
	// tool loop — all rounds + tool exec), distinct from the per-round LLMRound the
	// adapter records. Recorded on the success AND error path so a failed turn's
	// latency is still visible. Default no-ops (observe.Discard, empty provider
	// label), so the keyless path stays silent.
	rec      observe.StageRecorder
	provName observe.Provider
}

// EngineOption configures a [NewEngine]: [WithMetrics] opts the per-round LLM
// instrumentation in, and [WithLanguage] selects the dice gate's keyword set.
// Without either, the Engine records nothing and gates dice in English (the
// keyless, pre-#226 default).
type EngineOption func(*engineConfig)

// engineConfig collects the optional [NewEngine] settings before the adapter is
// built. The zero value is the no-op recorder + empty provider label + the
// English dice gate ("" normalizes to "en" in [needsDice]).
type engineConfig struct {
	rec      observe.StageRecorder
	provName observe.Provider
	language string
	retry    retry.Policy
	// replyMark is [WithReplyCompleteMark]: the Engine's loops declare and
	// honor the reply_complete mark (#687). Off by default.
	replyMark bool
	// onToolExecuted, when non-nil, is invoked after a Tool succeeds (#694)
	// with the tool name and result content.
	onToolExecuted func(name, content string)
	// webSearchUngated disables the ADR-0071 lookup-intent gate so web_search
	// is declared on every turn when granted (used for opted-in Character NPCs).
	webSearchUngated bool
	// allowButlerDirectWrite enables [tool.Loop.AllowButlerDirectWrite] on the
	// Engine's tool loops (ADR-0030 amendment 2026-12-27). Strictly true only
	// for the campaign Butler; Character NPCs and Stand-ins keep it false.
	allowButlerDirectWrite bool
}

// WithMetrics injects the A3 per-round instrumentation: rec receives one
// [observe.StageRecorder.LLMRound] span per [llm.Provider.Complete] inside the
// loop (round_index/had_tool_call) plus a provider-call counter, labelled with
// provName (the bounded provider enum for the wired [llm.Provider]). A nil rec
// leaves the no-op default in place. Benchmarks inject their own recorder to
// capture per-round numbers (C1); the live binary injects the Prometheus
// adapter (A2).
func WithMetrics(rec observe.StageRecorder, provName observe.Provider) EngineOption {
	return func(c *engineConfig) {
		if rec != nil {
			c.rec = rec
		}
		c.provName = provName
	}
}

// WithRetry sets the [retry.Policy] wrapping the LLM start call inside the loop
// (#124): a transient 429/5xx or net.Error start-error is retried with backoff,
// a non-retryable error fails fast, and a barge cutting ctx aborts at once. Only
// the start is retried — never a mid-stream delta failure. Its injected Sleep/Rand
// keep cassette runs deterministic (ADR-0021). Without this option the zero-value
// policy applies (retries on with defaults).
func WithRetry(p retry.Policy) EngineOption {
	return func(c *engineConfig) { c.retry = p }
}

// WithLanguage selects the dice gate's keyword set by Campaign Language (#226):
// lang is subtag-normalized here via [gateLanguage] ("de-DE" → "de"; an unknown
// language degrades to "en", ADR-0024), so the arbitrary campaign string is
// parsed once and the per-turn gate only does a cheap table lookup. Without this
// option the gate defaults to the English keyword set.
func WithLanguage(lang string) EngineOption {
	return func(c *engineConfig) {
		c.language = gateLanguage(lang)
	}
}

// WithReplyCompleteMark makes the Engine's tool loops declare and honor the
// reply_complete mark (#687, [tool.Loop.EndOnReplyComplete]): a round whose
// prose is the complete reply and whose proposal calls say so ends the Turn
// without a follow-up generation that would answer a second time. Off without
// it. Ignored by [NewToolProvider], which builds no Loop.
func WithReplyCompleteMark() EngineOption {
	return func(c *engineConfig) { c.replyMark = true }
}

// WithOnToolExecuted registers a non-blocking callback invoked whenever a
// granted Tool succeeds inside the Engine's tool loop (#694). Used by wirenpc
// to publish notable tool results (such as dice rolls) onto the session event
// bus for Session Highlights context.
func WithOnToolExecuted(fn func(name, content string)) EngineOption {
	return func(c *engineConfig) { c.onToolExecuted = fn }
}

// WithWebSearchLookupGate controls whether web_search is gated behind explicit
// lookup-intent phrases ([needsLookup], ADR-0071). Default is true (used for
// the Butler, which has web_search granted by default). Passing false declares
// web_search on every turn when granted (used for Character NPCs that have
// explicitly opted into web_search).
func WithWebSearchLookupGate(enabled bool) EngineOption {
	return func(c *engineConfig) { c.webSearchUngated = !enabled }
}

// WithAllowButlerDirectWrite sets [tool.Loop.AllowButlerDirectWrite] on the
// Engine's tool loops (ADR-0030 amendment 2026-12-27). Must only be true for
// the campaign Butler; Character NPCs and Stand-ins must keep it false.
func WithAllowButlerDirectWrite(enabled bool) EngineOption {
	return func(c *engineConfig) { c.allowButlerDirectWrite = enabled }
}

// NewToolProvider exposes the battle-tested [llm.Provider] → [tool.Provider]
// bridge (retry policy, ADR-0044/0045 metering rules, tool-syntax fallback,
// stream-drain discipline) for consumers that drive a [tool.Loop] directly
// instead of through the voice [Engine] — the Butler planning chat (#592,
// ADR-0062) is the first. The returned provider implements
// [tool.StreamingProvider], so [tool.Loop.RunStream] streams prose deltas
// through it. Options are the same as [NewEngine]'s ([WithMetrics],
// [WithRetry]); the voice-only dice gate, invented-roll guard and
// [WithReplyCompleteMark] live on the Engine, not here.
func NewToolProvider(provider llm.Provider, model string, maxTokens int, opts ...EngineOption) tool.StreamingProvider {
	cfg := engineConfig{rec: observe.Discard{}}
	for _, o := range opts {
		o(&cfg)
	}
	return providerAdapter{
		provider:  provider,
		model:     model,
		maxTokens: maxTokens,
		rec:       cfg.rec,
		provName:  cfg.provName,
		retry:     cfg.retry,
	}
}

// NewEngine builds an [Engine] over a streaming [llm.Provider] and the Agent's
// tool grants. model/maxTokens are the per-Agent LLM config used for every
// generation step. provider and grants must be non-nil ([tool.NewLoop] panics
// otherwise) — they are wiring requirements. maxRounds caps tool-call rounds;
// zero uses [tool.DefaultMaxRounds]. Pass [WithMetrics] to enable the A3 per-
// round instrumentation; without it the adapter records nothing. Pass
// [WithReplyCompleteMark] to let a proposal round end the Turn (#687).
func NewEngine(provider llm.Provider, grants *tool.GrantSet, agentID, model string, maxTokens, maxRounds int, opts ...EngineOption) *Engine {
	cfg := engineConfig{rec: observe.Discard{}}
	for _, o := range opts {
		o(&cfg)
	}
	adapter := providerAdapter{
		provider:  provider,
		model:     model,
		maxTokens: maxTokens,
		rec:       cfg.rec,
		provName:  cfg.provName,
		retry:     cfg.retry,
	}
	newLoop := func(g *tool.GrantSet) *tool.Loop {
		l := tool.NewLoop(adapter, g)
		l.MaxRounds = maxRounds
		l.EndOnReplyComplete = cfg.replyMark
		l.AllowButlerDirectWrite = cfg.allowButlerDirectWrite
		// #687: log the double-answer shape on every Voice Session loop, mark
		// declared or not; the planning chat's Loop leaves it off (ADR-0062).
		l.LogUnmarkedFollowUps = true
		// #410: every pseudo-XML tool call the model emitted as plain text —
		// recovered or stripped — is a malformed generation. Count it on the same
		// counter family as #398 with the text_leak path so provider flake stays
		// visible. The scrub itself lives in pkg/tool (vendor/metric-agnostic,
		// ADR-0028); this callback is the observability wiring.
		l.OnPseudoCall = func(ctx context.Context, name string, recovered bool) {
			cfg.rec.MalformedToolGen(cfg.provName, observe.MalformedTextLeak)
			// #399: a RECOVERED pseudo-XML dice call is promoted to a real executed
			// ToolCall downstream in pkg/tool, so it never reached the adapter as a
			// provider-native ToolCall — mark it in the turn's requested set to keep
			// the recorder complete. recovered=true only fires for calls that will
			// genuinely run (the loop strips, rather than promotes, pseudo-calls on
			// its budget-refused rounds), and the invented-roll guard itself keys on
			// the EXECUTED result that run's OnToolResult records — so a stripped
			// pseudo-dice call can never vouch for a narrated number.
			if recovered {
				markCalledTool(ctx, name)
			}
		}
		// #438: record every executed Tool's result on the turn's recorder (a
		// no-op without one) so the invented-roll guard can verify a forced
		// regeneration's narration against the dice Tool's ACTUAL result. Error
		// results are skipped — a refused roll yields no legitimate number.
		l.OnToolResult = func(ctx context.Context, name, content string, isErr bool) {
			if !isErr {
				markToolResult(ctx, name, content)
				if cfg.onToolExecuted != nil {
					cfg.onToolExecuted(name, content)
				}
			}
		}
		return l
	}
	// Two loops over the same adapter: full grants, and grants with dice dropped.
	// Per turn (Generate/GenerateStream) the dice gate picks between them so a
	// non-dice utterance never declares the dice Tool — one round, not two.
	decls := grants.Declarations()
	granted := func(name string) bool {
		return slices.ContainsFunc(decls, func(d tool.Decl) bool { return d.Name == name })
	}
	e := &Engine{
		diceGranted:         granted(diceToolName),
		webSearchGranted:    granted(tool.WebSearchName),
		webSearchLookupGate: !cfg.webSearchUngated,
		agentID:             agentID,
		language:            cfg.language,
		rec:                 cfg.rec,
		provName:            cfg.provName,
	}
	// The lookup gate (ADR-0071): when enabled (the Butler default), the
	// everyday pair never declares web_search and fullSearch/gatedSearch carry
	// it on lookup-intent turns. When disabled (opted-in Character NPCs),
	// web_search stays directly on base so the NPC decides when to search.
	base := grants
	if e.webSearchGranted && e.webSearchLookupGate {
		base = grants.Without(tool.WebSearchName)
		e.fullSearch = newLoop(grants)
		e.gatedSearch = newLoop(grants.Without(diceToolName))
	}
	e.full = newLoop(base)
	e.gated = newLoop(base.Without(diceToolName))
	return e
}

// Generate implements [agent.Engine]. It converts the assembled Hot Context to
// [tool.Message]s and runs the loop to its final text (see [Engine.generate]).
func (e *Engine) Generate(ctx context.Context, messages []llm.Message) (string, error) {
	start := time.Now()
	out, err := e.generate(ctx, messages, nil)
	// #125: one full-turn span per Generate, spanning every round, recorded on the
	// success AND error path so a turn that fails mid-loop is still measured.
	e.rec.LLMTurn(e.provName, time.Since(start))
	return out, err
}

// GenerateStream implements [agent.StreamingEngine] (B1): it runs the same
// tool-use loop but streams the final answer's prose deltas to onText as they
// arrive, so the voice loop can segment and dispatch sentences before the
// completion finishes. On a dice-armed turn the reply is BUFFERED and the whole
// text is pushed once after the invented-roll guard clears (#399, ADR-0012: a
// spoken invented number cannot be unsaid, so an armed turn must not stream live);
// the caller's sentence splitter handles the whole-text push exactly as the
// non-streaming RunStream fallback does. Returns the full final text.
func (e *Engine) GenerateStream(ctx context.Context, messages []llm.Message, onText func(delta string) error) (string, error) {
	start := time.Now()
	out, err := e.generate(ctx, messages, onText)
	// #125: the streaming production path records the same one-per-turn LLMTurn span
	// Generate does, on success and error alike.
	e.rec.LLMTurn(e.provName, time.Since(start))
	return out, err
}

// generate is the shared body of [Engine.Generate] and [Engine.GenerateStream]. It
// computes the dice-arming decision ONCE (replacing the old double-call loop
// selection), then:
//
//   - Unarmed turn: the dice-less loop runs, streaming straight through to onText
//     when the caller wants it (byte-identical to the pre-#399 path).
//   - Armed turn: the system prompt is hardened on a COPIED slice (#399 Option B),
//     the turn runs BUFFERED through the full loop — even on the streaming path —
//     while a [calledTools] recorder tracks whether the dice Tool was actually
//     executed, and the post-hoc invented-roll guard (Option C) runs before any
//     prose is handed to onText.
//
// onText nil selects the non-streaming Generate path. It always stamps the caller
// identity (S2) and a fresh per-turn round counter so LLMRound spans index from 0.
func (e *Engine) generate(ctx context.Context, messages []llm.Message, onText func(delta string) error) (string, error) {
	// Stamp the caller identity once per turn (S2): a scope-narrowing Tool handler
	// resolves the Agent from ctx, never the LLM args.
	ctx = tool.WithCaller(ctx, e.agentID)

	// The lookup gate (ADR-0071): when enabled (Butler default), web_search is
	// declared on this turn only when the latest utterance asks for a lookup.
	// When disabled (opted-in Character NPCs), web_search is already in full/gated.
	full, gated := e.full, e.gated
	if e.webSearchGranted && e.webSearchLookupGate && needsLookup(e.language, messages) {
		full, gated = e.fullSearch, e.gatedSearch
	}

	if !e.diceGranted || !needsDice(e.language, messages) {
		// Plain turn: dice-less loop, no hardening, stream straight through. This
		// path is byte-identical to the pre-#399 behaviour. An Agent WITHOUT the
		// dice grant always takes it, whatever the utterance says: the hardened
		// path's invented-roll guard forces the dice Tool on regeneration, which
		// a loop that never declared the Tool cannot satisfy — every regen would
		// fail the consistency check and the turn would die after three LLM
		// calls for narrating a number the Agent was never able to roll.
		msgs := toToolMessages(messages)
		if onText != nil {
			return gated.RunStream(withRoundCounter(ctx), msgs, onText)
		}
		return gated.Run(withRoundCounter(ctx), msgs)
	}

	// Armed turn: harden the system prompt (copied slice) and run BUFFERED so the
	// guard can rewrite the whole reply before a single number is spoken.
	msgs := toToolMessages(withDiceHardening(e.language, messages))
	called := newCalledTools()
	text, err := full.Run(withCalledTools(withRoundCounter(ctx), called), msgs)
	if err != nil {
		return "", err
	}

	// Post-hoc guard (Option C): dice was armed, no dice roll actually EXECUTED
	// this turn, and the reply narrates a numeric roll result → the model
	// invented it. The guard keys on executed results — fed only by the loop's
	// OnToolResult, which never fires for the calls the degrade path refused
	// (over-budget round) or dropped (final-answer round) and records no errored
	// execution — never on requested call names: a requested-but-never-run dice
	// call must not vouch for a narrated number (the #399 degrade-path leak).
	// Regenerate with the dice Tool forced and the narration VERIFIED against the
	// Tool's actual result (#438, see [Engine.regenWithForcedDice]); the forced
	// rounds' provider failures flow into the #398 policy (no new retry). The
	// discarded draft is NEVER delivered — on a regeneration error the turn fails
	// rather than speak the invented number (ADR-0030: a discarded draft must not
	// surface). The armed user utterance rides along so a quantity the user asked
	// a roll of ("wie viel Gold") is not waved through as a unit noun (#690).
	//
	// A number this turn's web search returned is not an invented roll
	// (ADR-0071, [claimsInventedRoll]): on a turn where the lookup gate armed too
	// and the search ran, relaying "the DC is 10" must not discard the answer the
	// table waited and paid for in favour of a die nobody asked to roll.
	userText := stripSpeakerPrefix(latestUserText(messages))
	if len(called.resultsFor(diceToolName)) == 0 && claimsInventedRoll(text, userText, called.resultsFor(tool.WebSearchName)) {
		e.rec.MalformedToolGen(e.provName, observe.MalformedRollClaim)
		slog.Warn("agenttool: dice armed but model narrated an unrolled result; regenerating with forced dice tool",
			"provider", string(e.provName), "dice_requested", called.has(diceToolName))
		regen, rerr := e.regenWithForcedDice(ctx, msgs, userText)
		if rerr != nil {
			return "", rerr
		}
		text = regen
	}

	// Deliver the (possibly regenerated) whole text once — same whole-text push the
	// non-streaming RunStream fallback performs, so the caller's sentence splitter
	// behaves identically.
	if onText != nil && text != "" {
		if err := onText(text); err != nil {
			return "", err
		}
	}
	return text, nil
}

// maxForcedRegens bounds the invented-roll escalation: the #399 forced
// regeneration plus ONE #438 consistency retry — never an unbounded loop.
const maxForcedRegens = 2

// regenWithForcedDice re-runs the buffered turn with the dice Tool forced on the
// opening round (#399) and verifies the regenerated narration against the dice
// Tool's ACTUAL result (#438): a regen that claims a roll value contradicting
// what the Tool returned — or that claims a value without the Tool having run at
// all — is discarded and retried once; a second contradiction fails the turn
// (ADR-0012/ADR-0030: a contradicting number must never be spoken, a discarded
// draft must never surface). A claim-free regen, or one whose claim matches the
// rolled result, is returned unchanged. Each attempt runs with a fresh
// [calledTools] recorder so the consistency check sees only THAT attempt's rolls,
// and each mismatch is counted on the bounded regen_mismatch label. userText is
// the armed user utterance the claim extraction needs for quantity rolls (#690).
//
// A regeneration always runs the loop WITHOUT web_search, even on a turn the
// lookup gate armed (ADR-0071): each attempt is a fresh loop run with its own
// one-search allowance, and a turn that has already searched must not wait and
// pay again for a retry that is about a die.
func (e *Engine) regenWithForcedDice(ctx context.Context, msgs []tool.Message, userText string) (string, error) {
	for attempt := 1; ; attempt++ {
		called := newCalledTools()
		forced := withForcedToolChoice(withCalledTools(withRoundCounter(ctx), called),
			llm.ToolChoice{Mode: llm.ToolChoiceTool, Tool: diceToolName})
		regen, err := e.full.Run(forced, msgs)
		if err != nil {
			return "", err
		}
		if rollClaimConsistent(regen, userText, called.resultsFor(diceToolName)) {
			return regen, nil
		}
		e.rec.MalformedToolGen(e.provName, observe.MalformedRegenMismatch)
		slog.Warn("agenttool: forced regen narrated a roll contradicting the dice result; draft discarded",
			"provider", string(e.provName), "attempt", attempt)
		if attempt >= maxForcedRegens {
			return "", errors.New("agenttool: regenerated reply kept contradicting the actual dice result")
		}
	}
}

// withDiceHardening returns messages with the gate language's
// [diceHardeningInstruction] appended to the system prompt, on a COPIED slice so
// the caller's Hot Context is untouched (#399 Option B). If messages[0] is the
// system message its text is extended; otherwise a system message carrying the
// instruction is prepended. Applied only on dice-armed turns.
func withDiceHardening(lang string, messages []llm.Message) []llm.Message {
	instruction := diceHardeningInstruction(lang)
	if len(messages) > 0 && messages[0].Role == llm.RoleSystem {
		out := make([]llm.Message, len(messages))
		copy(out, messages)
		out[0].Text = out[0].Text + "\n\n" + instruction
		return out
	}
	return append([]llm.Message{{Role: llm.RoleSystem, Text: instruction}}, messages...)
}

// toToolMessages converts the agent loop's [llm.Message]s into [tool.Message]s.
// The two vocabularies are field-identical by design (the seam agreed in tasks
// #2/#3), so this is a mechanical copy; it lives here so neither package
// depends on the other.
func toToolMessages(msgs []llm.Message) []tool.Message {
	out := make([]tool.Message, len(msgs))
	for i, m := range msgs {
		tm := tool.Message{Role: tool.Role(m.Role), Text: m.Text}
		if len(m.ToolCalls) > 0 {
			tm.ToolCalls = make([]tool.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tm.ToolCalls[j] = tool.ToolCall{ID: tc.ID, Name: tc.Name, Input: tc.Input}
			}
		}
		if len(m.ToolResults) > 0 {
			tm.ToolResults = make([]tool.ToolResult, len(m.ToolResults))
			for j, tr := range m.ToolResults {
				tm.ToolResults[j] = tool.ToolResult{CallID: tr.CallID, Content: tr.Content, IsError: tr.IsError}
			}
		}
		out[i] = tm
	}
	return out
}

// toLLMMessages is the reverse of [toToolMessages]: the loop hands the adapter
// [tool.Message]s (the conversation it has grown with tool turns), which the
// adapter sends to the streaming provider as [llm.Message]s.
func toLLMMessages(msgs []tool.Message) []llm.Message {
	out := make([]llm.Message, len(msgs))
	for i, m := range msgs {
		lm := llm.Message{Role: llm.Role(m.Role), Text: m.Text}
		if len(m.ToolCalls) > 0 {
			lm.ToolCalls = make([]llm.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				lm.ToolCalls[j] = llm.ToolCall{ID: tc.ID, Name: tc.Name, Input: tc.Input}
			}
		}
		if len(m.ToolResults) > 0 {
			lm.ToolResults = make([]llm.ToolResult, len(m.ToolResults))
			for j, tr := range m.ToolResults {
				lm.ToolResults[j] = llm.ToolResult{CallID: tr.CallID, Content: tr.Content, IsError: tr.IsError}
			}
		}
		out[i] = lm
	}
	return out
}

// toLLMToolDefs converts the loop's grant-stripped [tool.Decl]s into the
// [llm.ToolDef]s the provider advertises to the model. Same fields, different
// package — the only non-mechanical part of the seam.
func toLLMToolDefs(decls []tool.Decl) []llm.ToolDef {
	if len(decls) == 0 {
		return nil
	}
	out := make([]llm.ToolDef, len(decls))
	for i, d := range decls {
		out[i] = llm.ToolDef{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema}
	}
	return out
}
