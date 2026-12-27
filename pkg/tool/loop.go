package tool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
)

// DefaultMaxRounds caps how many tool-call rounds [Loop.Run] will execute
// before giving up, guarding against a misbehaving Provider that emits
// tool_calls forever. A round is one Generate + execute cycle; the final
// text-only Generate does not count against it.
const DefaultMaxRounds = 8

// ErrMaxRoundsExceeded is returned by [Loop.Run] when the forced final-answer
// round produced no prose — the degrade path's hard stop, not its first resort,
// reached from either trigger: the Provider kept emitting tool_calls past
// [Loop.MaxRounds], or the no-progress short-circuit fired after
// [noProgressRounds] consecutive all-error rounds. The wrapping error names the
// actual trigger ("(N rounds)" vs "(no-progress after N all-error rounds)") so
// logs point at the right failure; errors.Is matches both.
var ErrMaxRoundsExceeded = errors.New("tool: max tool-call rounds exceeded")

// noProgressRounds is the no-progress short-circuit bound: after this many
// CONSECUTIVE rounds whose executed ToolResults were ALL errors (a model
// grinding on an unavailable/failing tool — the live 8-round NPC silence), the
// loop stops burning budget and jumps straight to the final-answer round.
const noProgressRounds = 2

// budgetExhaustedNote is the error-ToolResult content fed back for each tool
// call of the round that exhausts [Loop.MaxRounds]: the calls are refused, and
// the model is told to answer in prose on the final-answer round that follows.
const budgetExhaustedNote = "tool budget exhausted; answer in prose without calling tools"

// finalAnswerRoundKey marks the ctx of the loop's ONE forced final-answer
// generation (see [IsFinalAnswerRound]).
type finalAnswerRoundKey struct{}

// withFinalAnswerRound returns ctx carrying the final-answer-round marker for
// the single generation [Loop.finalAnswer] issues; every regular round runs
// under the unmarked parent ctx.
func withFinalAnswerRound(ctx context.Context) context.Context {
	return context.WithValue(ctx, finalAnswerRoundKey{}, true)
}

// IsFinalAnswerRound reports whether ctx carries the loop's final-answer-round
// marker: the ONE forced tool-less generation [Loop.Run]/[Loop.RunStream] issue
// when the round budget is exhausted (or the no-progress short-circuit fires)
// with the model still emitting tool calls. It is the seam the wiring bridge
// (agenttool) reads to send tool_choice none while keeping the Tools DECLARED —
// the conversation holds prior tool_call/tool messages, and stripping the
// declarations risks a provider 400 on the dangling references (#420/#427).
func IsFinalAnswerRound(ctx context.Context) bool {
	marked, _ := ctx.Value(finalAnswerRoundKey{}).(bool)
	return marked
}

// Loop is the generic tool-use loop (ADR-0028): it drives an LLM [Provider]
// through tool calls — Generate → tool_call → execute → feed the tool-role
// result back → Generate again — until the model returns final text. It is the
// reusable building block, identical for one Tool or fifty and independent of
// any specific Tool or of the voice orchestrator; the Agent loop (task #2)
// assembles the prompt and calls [Loop.Run].
//
// Least-privilege (ADR-0029) and side-effect timing (ADR-0030) are both
// enforced here: only Tools the Agent is granted are declared and executable,
// and only read-only — or [ProposalMediated] (ADR-0052) — Tools run inline. A
// non-read-only Tool that is not proposal-mediated is refused because v1.0 does
// not build the deferred-to-turn-commit path.
type Loop struct {
	provider Provider
	grants   *GrantSet

	// MaxRounds caps tool-call rounds; zero means [DefaultMaxRounds].
	MaxRounds int

	// OnPseudoCall fires once per pseudo-XML tool call (issue #410) found in an
	// assistant message's text — the malformed `<function=…>…</function>` syntax
	// some models emit as plain content instead of a real tool_call. recovered is
	// true when the call parsed, named a granted Tool, AND the round still had
	// budget (it will run as a real round); false when it was stripped without
	// executing — ungranted, unparseable, ineligible, or found on a round whose
	// calls are budget-refused / dropped (the over-budget and final-answer
	// rounds), where nothing can run. nil is a no-op. It is the observability seam kept OUT of this
	// vendor/metric-agnostic package (ADR-0028): the wiring layer supplies a
	// callback that increments a counter. ctx is the turn's context.Context (the
	// same one Run/RunStream execute under), so a wiring-layer callback can also
	// reach any per-turn value it stashed there — e.g. #399's "dice actually
	// called" recorder must learn about a RECOVERED pseudo-dice call, which never
	// surfaced as a provider-native ToolCall.
	OnPseudoCall func(ctx context.Context, name string, recovered bool)

	// OnToolResult fires once per executed tool call with the [ToolResult] fed
	// back to the model: name is the Tool's name, content the result text, isErr
	// whether it is an error result. nil is a no-op. Like OnPseudoCall it is a
	// wiring seam kept OUT of this vendor-agnostic package (ADR-0028): the
	// agenttool bridge uses it to record the dice Tool's ACTUAL result so the
	// invented-roll guard can verify a regenerated narration against what was
	// really rolled (#438).
	OnToolResult func(ctx context.Context, name, content string, isErr bool)

	// EndOnReplyComplete makes the loop declare the optional [ReplyCompleteArg]
	// on every granted [ProposalMediated] Tool and end the turn, without a
	// follow-up generation, on a round the model marked complete (#687): the
	// round has prose, every call is a marked proposal Tool, at least one call
	// says true, and no result is an error. Set at construction only. false (the
	// default) is the pre-#687 behaviour with byte-identical declarations — the
	// planning chat never sets it (its follow-up round is the persisted answer,
	// ADR-0062).
	EndOnReplyComplete bool

	// LogUnmarkedFollowUps makes [Loop.RunStream] log, at INFO, the #687
	// double-answer shape the mark can remove: a round that spoke prose and
	// filed only proposal calls with non-error results, without marking the
	// reply complete, followed by a round that spoke again. Set at construction
	// only, by the Voice Session Engine (agenttool), whether or not the mark is
	// declared. false (the default) logs nothing: in the planning chat that
	// follow-up round is the persisted answer (ADR-0062), not a second one.
	LogUnmarkedFollowUps bool

	// AllowWritesAfterUntrusted relaxes the ADR-0071 taint block on
	// non-read-only Tools when true. Default false: in live Voice Sessions,
	// Campaign Guest exchanges, and Open Planning Calls, a web_search result
	// strictly blocks every writing Tool for the remainder of the run. Set true
	// ONLY on GM-authorized planning chat exchanges so the GM can ask the
	// Butler to research a topic online and immediately configure campaign
	// entities in one turn (web text remains sanitised and quoted as untrusted,
	// and pseudo-XML tool call promotion stays unconditionally disabled).
	AllowWritesAfterUntrusted bool

	// AllowButlerDirectWrite allows [DirectWrite] Tools to run inline despite
	// ReadOnly=false (ADR-0030 amendment 2026-12-27). Default false: Character
	// NPCs and Stand-ins must keep this strictly false so they stay read-only
	// plus proposal-mediated. Set true ONLY on GM-authorized planning chats/calls
	// and the campaign Butler's voice loop (where tool handlers additionally
	// enforce fail-closed IsGM checks on every turn).
	AllowButlerDirectWrite bool
}

// declarations returns the Decls the loop advertises and the names whose Decl
// carries [ReplyCompleteArg]. With [Loop.EndOnReplyComplete] off, or no granted
// proposal-mediated Tool, it is grants.Declarations() untouched and a nil map.
// A Tool whose schema cannot take the arg is declared unchanged and left out of
// the map: declared iff honored.
func (l *Loop) declarations() ([]Decl, map[string]bool) {
	decls := l.grants.Declarations()
	if !l.EndOnReplyComplete {
		return decls, nil
	}
	var marked map[string]bool
	for i, d := range decls {
		if !l.proposalMediated(d.Name) {
			continue
		}
		schema, ok := withReplyCompleteArg(d.InputSchema)
		if !ok {
			continue
		}
		decls[i].InputSchema = schema
		decls[i].Description += replyCompleteToolHint
		if marked == nil {
			marked = make(map[string]bool)
		}
		marked[d.Name] = true
	}
	return decls, marked
}

// NewLoop builds a Loop over provider and the Agent's grants. Both must be
// non-nil; passing nil for either panics — they are wiring requirements, not
// runtime conditions.
func NewLoop(provider Provider, grants *GrantSet) *Loop {
	if provider == nil {
		panic("tool: NewLoop: nil provider")
	}
	if grants == nil {
		panic("tool: NewLoop: nil grants")
	}
	return &Loop{provider: provider, grants: grants}
}

// StreamingProvider is the optional streaming extension of [Provider]: a
// provider that implements it can forward the assistant's prose deltas to onText
// as they arrive, while still returning the same complete [AssistantMessage]
// Generate would. [Loop.RunStream] uses it to stream the final answer round to
// TTS (B1) without changing the non-streaming [Provider] contract every existing
// caller relies on (ADR-0028).
//
// GenerateStream must call onText in order on the calling goroutine for each
// prose delta; an error onText returns (a downstream barge-in cancel) aborts the
// completion promptly and is returned. Tool-call arguments are NOT forwarded to
// onText — only spoken prose.
type StreamingProvider interface {
	Provider
	GenerateStream(ctx context.Context, messages []Message, tools []Decl, onText func(delta string) error) (AssistantMessage, error)
}

// RunStream is the streaming counterpart of [Loop.Run] (B1): it drives the same
// tool-use rounds, but when the provider implements [StreamingProvider] it
// forwards the assistant's prose deltas to onText as they stream, so the caller
// can segment and dispatch sentences before the completion finishes. It returns
// the model's final text, identical to [Loop.Run].
//
// onText receives prose deltas from every round in order. Because the loop
// cannot know in advance whether a round will end in a tool call (that is only
// certain at the end of the round), a round's prose is forwarded live; for the
// granted dice Tool the model emits the call with no prose preamble, so in
// practice only the final answer's prose is spoken. A round that emits a
// COMPLETE sentence before its tool call would have that sentence forwarded —
// the caller's sentence splitter only emits on a terminator, so partial
// preambles are never spoken; a fully-terminated preamble is the documented
// residual. If the provider does not implement [StreamingProvider], RunStream
// falls back to [Loop.Run] and forwards the whole final text once.
//
// With [Loop.EndOnReplyComplete] set, a round whose prose is the complete
// reply and whose proposal calls marked it so ([ReplyCompleteArg]) ends the
// turn right after its calls ran: its text is the return value and no
// follow-up round is generated, so the answer is not spoken twice (#687).
// The decision is made before any follow-up speech exists (ADR-0012).
//
// ctx governs generation and tool execution exactly as [Loop.Run]; cancelling it
// (barge-in) aborts the in-flight generation and the loop.
func (l *Loop) RunStream(ctx context.Context, messages []Message, onText func(delta string) error) (string, error) {
	streamer, ok := l.provider.(StreamingProvider)
	if !ok {
		// Non-streaming provider: run to completion, then forward the whole answer.
		full, err := l.run(ctx, messages, nil, nil)
		if err != nil {
			return "", err
		}
		if onText != nil && full != "" {
			if err := onText(full); err != nil {
				return "", err
			}
		}
		return full, nil
	}
	return l.run(ctx, messages, streamer, onText)
}

// Run drives the conversation to completion and returns the model's final text.
// messages is the prompt the Agent loop assembled (system/user/...); Run
// appends the assistant tool_call turns and the tool-role result turns as it
// goes, leaving the caller's slice untouched.
//
// On each round Run declares only the granted Tools (grant-stripping), calls
// [Provider.Generate], and if the model emitted tool_calls, executes each and
// feeds the results back as one tool-role [Message] before the next Generate.
// When Generate returns no tool_calls, its Text is the answer. With
// [Loop.EndOnReplyComplete] set, so is the Text of a round the model marked
// complete ([ReplyCompleteArg]) once its proposal calls ran.
//
// ctx governs Generate and every [Tool.Execute]; cancelling it (barge-in) tears
// down an in-flight call. A Provider error aborts the loop. A tool execution
// error does not abort: it is fed back to the model as an error [ToolResult] so
// the model can recover — the only hard stops are ctx cancellation, a Provider
// error, and [ErrMaxRoundsExceeded].
//
// Degrade path (the tool-budget silence fix): a model that keeps tool-calling
// to the round budget — or that burns [noProgressRounds] consecutive rounds
// whose executed results were ALL errors — no longer fails the turn outright.
// The loop forces ONE extra, marked generation (see [IsFinalAnswerRound]) whose
// prose is the answer; only an EMPTY final answer returns ErrMaxRoundsExceeded.
func (l *Loop) Run(ctx context.Context, messages []Message) (string, error) {
	return l.run(ctx, messages, nil, nil)
}

// run is the unified tool-round loop behind [Loop.Run] (streamer == nil) and
// [Loop.RunStream] (streamer != nil).
func (l *Loop) run(ctx context.Context, messages []Message, streamer StreamingProvider, onText func(delta string) error) (string, error) {
	// Per-run state (ADR-0071): one-call caps and the untrusted-content taint.
	ctx = withRunState(ctx)

	maxRounds := l.MaxRounds
	if maxRounds <= 0 {
		maxRounds = DefaultMaxRounds
	}

	// Copy so we never mutate the caller's slice as we append turns.
	convo := make([]Message, len(messages), len(messages)+2*maxRounds)
	copy(convo, messages)

	decls, marked := l.declarations()

	failedRounds := 0 // consecutive all-error rounds (no-progress tracker)
	prevMark := markNone
	for round := 0; ; round++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		var asst AssistantMessage
		var err error
		if streamer != nil {
			// Wrap onText in a streamScrubber so pseudo-XML tool-call syntax (issue
			// #410) never reaches TTS live. Extraction/recovery is driven off the
			// accumulated asst.Text below (single source of truth) — the scrubber only
			// suppresses. A nil onText streams nothing, so no scrubber is needed.
			var sc *streamScrubber
			streamText := onText
			if onText != nil {
				sc = &streamScrubber{out: onText}
				streamText = sc.Write
			}

			asst, err = streamer.GenerateStream(ctx, convo, decls, streamText)
			if err != nil {
				return "", fmt.Errorf("tool: provider generate stream (round %d): %w", round, err)
			}
			if sc != nil {
				if err := sc.Flush(); err != nil {
					return "", err
				}
			}
		} else {
			asst, err = l.provider.Generate(ctx, convo, decls)
			if err != nil {
				return "", fmt.Errorf("tool: provider generate (round %d): %w", round, err)
			}
		}

		// Scrub + recover any pseudo-XML tool calls the model emitted as text
		// (issue #410): clean the spoken text and promote parseable granted calls
		// to real ToolCalls before the tool-round decision below.
		l.recoverPseudoCalls(ctx, round, maxRounds, &asst)

		if len(asst.ToolCalls) == 0 {
			if streamer != nil && l.LogUnmarkedFollowUps && (prevMark == markAbsent || prevMark == markDeclined) && strings.TrimSpace(asst.Text) != "" {
				// The #687 shape on a Voice Session loop: a prose round whose
				// proposal calls did not mark it complete, followed by a round
				// that spoke again. Logged with the mark off too
				// (mark_declared=false). Blind to a repeat after an errored or
				// prose-less round in between: the mark cannot end those either.
				slog.Info("tool: follow-up round spoke after a prose round whose proposal calls did not mark the reply complete",
					"round", round, "mark", prevMark.String(), "mark_declared", len(marked) > 0)
			}
			return asst.Text, nil
		}

		// Prose streamed in a tool-calling round ("Let me check.") is followed
		// by the NEXT round's prose with nothing in between, so a consumer that
		// segments the stream would read "Let me check.The dragon sleeps." as
		// one sentence. One space marks the round boundary.
		if onText != nil && strings.TrimSpace(asst.Text) != "" {
			if err := onText(" "); err != nil {
				return "", err
			}
		}

		if round >= maxRounds {
			convo = appendBudgetExhausted(convo, asst)
			return l.finalAnswer(ctx, round+1, maxRounds, 0, convo, decls, streamer, onText)
		}

		// Record the assistant's tool_call turn, then the tool-role results.
		convo = append(convo, Message{
			Role:      RoleAssistant,
			Text:      asst.Text,
			ToolCalls: asst.ToolCalls,
		})

		results, allErrors, mark := l.executeRound(ctx, asst, marked)
		if mark == markComplete {
			logReplyComplete(round, asst)
			return asst.Text, nil
		}
		prevMark = mark
		convo = append(convo, Message{Role: RoleTool, ToolResults: results})

		if !allErrors {
			failedRounds = 0
			continue
		}
		if failedRounds++; failedRounds >= noProgressRounds {
			l.warnNoProgress(failedRounds)
			return l.finalAnswer(ctx, round+1, maxRounds, failedRounds, convo, decls, streamer, onText)
		}
	}
}

// warnNoProgress logs the no-progress short-circuit: without it the burned
// rounds left ZERO log lines (the live 8-round silent turns).
func (l *Loop) warnNoProgress(failedRounds int) {
	slog.Warn("tool: consecutive all-error tool rounds; forcing a tool-less final answer",
		"rounds", failedRounds)
}

// appendBudgetExhausted records the over-budget assistant tool-call turn plus
// one [budgetExhaustedNote] error result per call — the calls are refused, NOT
// executed, so [Loop.OnToolResult] does not fire for them. The returned convo
// is what the final-answer round generates under.
func appendBudgetExhausted(convo []Message, asst AssistantMessage) []Message {
	convo = append(convo, Message{
		Role:      RoleAssistant,
		Text:      asst.Text,
		ToolCalls: asst.ToolCalls,
	})
	results := make([]ToolResult, len(asst.ToolCalls))
	for i, call := range asst.ToolCalls {
		results[i] = errResult(call.ID, budgetExhaustedNote)
	}
	return append(convo, Message{Role: RoleTool, ToolResults: results})
}

// finalAnswer issues the loop's ONE forced final-answer generation: the ctx is
// marked ([IsFinalAnswerRound]) so the wiring layer can disarm tool_choice while
// keeping the Tools declared, and any tool calls the model STILL emits are
// dropped un-executed in favour of its prose. Only an empty final answer
// returns [ErrMaxRoundsExceeded] — the pre-degrade hard stop, worded by the
// trigger that got here: failedRounds > 0 is the no-progress short-circuit
// (that many consecutive all-error rounds), 0 is round-budget exhaustion —
// so the surfaced error never claims the full budget was burned when the loop
// stopped after 2 rounds. streamer/onText select the streaming path
// ([Loop.RunStream]); both nil is the batch path.
func (l *Loop) finalAnswer(ctx context.Context, round, maxRounds, failedRounds int, convo []Message, decls []Decl, streamer StreamingProvider, onText func(delta string) error) (string, error) {
	ctx = withFinalAnswerRound(ctx)

	var asst AssistantMessage
	var err error
	if streamer != nil {
		// Same scrubber discipline as the regular streaming rounds: pseudo-XML
		// tool-call syntax never reaches TTS live.
		var sc *streamScrubber
		streamText := onText
		if onText != nil {
			sc = &streamScrubber{out: onText}
			streamText = sc.Write
		}
		asst, err = streamer.GenerateStream(ctx, convo, decls, streamText)
		if err == nil && sc != nil {
			err = sc.Flush()
		}
	} else {
		asst, err = l.provider.Generate(ctx, convo, decls)
	}
	if err != nil {
		return "", fmt.Errorf("tool: provider generate (final-answer round %d): %w", round, err)
	}

	// Strip-only pseudo-XML scrub: nothing executes on this round, so a granted
	// pseudo-call is NOT promoted (recovered=false keeps the metric honest —
	// OnPseudoCall's recovered=true promises the call will actually run).
	if clean, matches := ExtractPseudoCalls(asst.Text); len(matches) > 0 {
		asst.Text = clean
		for _, m := range matches {
			l.firePseudoCall(ctx, m.Name, false)
			slog.Warn("tool: stripped pseudo-XML tool call from the final-answer round",
				"tool", m.Name, "recovered", false)
		}
	}

	if len(asst.ToolCalls) > 0 {
		slog.Warn("tool: final-answer round still emitted tool calls; dropping them for its prose",
			"calls", len(asst.ToolCalls))
	}
	if strings.TrimSpace(asst.Text) == "" {
		if failedRounds > 0 {
			return "", fmt.Errorf("%w (no-progress after %d all-error rounds)", ErrMaxRoundsExceeded, failedRounds)
		}
		return "", fmt.Errorf("%w (%d rounds)", ErrMaxRoundsExceeded, maxRounds)
	}
	return asst.Text, nil
}

// execute runs one tool_call under the Agent's grants and returns the
// [ToolResult] to feed back. Every failure mode — ungranted/unknown Tool, a
// non-read-only Tool reaching the inline path, ctx cancellation, or a handler
// error — becomes an error ToolResult keyed to the call's ID rather than
// aborting the loop, except ctx cancellation which the caller also observes via
// ctx.Err() on the next round. The grant config is resolved here and handed to
// [Tool.Execute]; scope narrowing is the handler's job (ADR-0029).
func (l *Loop) execute(ctx context.Context, call ToolCall) ToolResult {
	t, config, ok := l.grants.resolve(call.Name)
	if !ok {
		// The model named a Tool it is not granted (or that is unregistered).
		// It should never happen since we only declare granted Tools, but a
		// hallucinated name is fed back as an error, not trusted — and logged:
		// a model grinding rounds on an unavailable name used to burn the whole
		// budget with ZERO log lines.
		slog.Warn("tool: model called an unavailable tool; feeding back an error result",
			"tool", call.Name)
		return errResult(call.ID, fmt.Sprintf("tool %q is not available", call.Name))
	}

	if !t.ReadOnly() {
		// ADR-0030: side-effecting Tools must defer to turn-commit; that path
		// is not built in v1.0, so refuse rather than mutate state inline from
		// a draft that may be discarded. ADR-0052 carves out ONE exception: a
		// proposal-mediated Tool (remember_knowledge) whose only effect is a
		// GM-reviewed proposal row is safe to run inline, so it falls through.
		// ADR-0072 adds a second: a direct write of prep data on the GM-only
		// planning chat (prepare_scene), where no draft is ever discarded.
		if !l.inlineEligible(t) {
			return errResult(call.ID, fmt.Sprintf(
				"tool %q is not read-only; side-effecting tools are not supported in this version", call.Name))
		}
	}

	// ADR-0071 taint rule: once untrusted web content is in this run, nothing
	// the model says may invoke a writing Tool unless explicitly permitted for
	// this surface (GM-only planning chat). The sanitiser already strips
	// tool-call markup from the web text; this is the deterministic backstop for
	// a model that was talked into the call anyway.
	if runUntrusted(ctx) && !l.AllowWritesAfterUntrusted {
		if !t.ReadOnly() {
			slog.Warn("tool: refused a writing tool after a web search in the same run",
				"tool", call.Name)
			return errResult(call.ID, fmt.Sprintf(
				"tool %q is not available after a web search in the same turn", call.Name))
		}
	}

	out, err := t.Execute(ctx, call.Input, config)
	if err != nil {
		return errResult(call.ID, err.Error())
	}
	return ToolResult{CallID: call.ID, Content: out}
}

func errResult(callID, msg string) ToolResult {
	return ToolResult{CallID: callID, Content: msg, IsError: true}
}

// recoverPseudoCalls scrubs pseudo-XML tool-call syntax (issue #410) out of an
// assistant message's Text and, for each occurrence, either promotes it to a
// real [ToolCall] (parseable args AND a granted Tool) or drops it. It mutates
// asst in place: Text becomes the clean speech/transcript text, and any recovered
// call is appended to ToolCalls so the existing loop runs it as a REAL round —
// grant + ADR-0030 side-effect enforcement in [Loop.execute] apply unchanged. It
// fires [Loop.OnPseudoCall] and logs once per occurrence so provider flake stays
// visible (same observability family as #398).
//
// round seeds the synthetic ToolCall IDs ("pseudo-<round>-<i>") so a recovered
// call correlates to its tool-role result exactly like a provider-issued call.
//
// A round at or past maxRounds is strip-only: that round's tool calls are about
// to be budget-refused ([appendBudgetExhausted]), never executed, so promoting a
// pseudo-call there would break OnPseudoCall's recovered=true promise that the
// call will actually run — and would let a never-run Tool look "called" to the
// wiring layer's per-turn recorder (the #399 invented-roll leak). Same
// discipline as [Loop.finalAnswer]'s own strip-only scrub.
//
// A run that holds untrusted web content ([runUntrusted], ADR-0071) is
// strip-only too: text the model writes after reading a web page is never
// promoted to a real call, whatever Tool it names.
func (l *Loop) recoverPseudoCalls(ctx context.Context, round, maxRounds int, asst *AssistantMessage) {
	clean, matches := ExtractPseudoCalls(asst.Text)
	if len(matches) == 0 {
		return
	}
	asst.Text = clean
	promote := round < maxRounds && !runUntrusted(ctx)
	for i, m := range matches {
		if promote && m.Args != nil {
			// Recover only if the call will ACTUALLY execute: granted, registered,
			// and eligible for inline execution (read-only or proposal-mediated,
			// ADR-0030/0052). A granted-but-refused call is metered as NOT
			// recovered so the metric never overcounts recoveries execute rejects.
			if t, _, ok := l.grants.resolve(m.Name); ok && l.inlineEligible(t) {
				asst.ToolCalls = append(asst.ToolCalls, ToolCall{
					ID:    fmt.Sprintf("pseudo-%d-%d", round, i),
					Name:  m.Name,
					Input: m.Args,
				})
				l.firePseudoCall(ctx, m.Name, true)
				continue
			}
		}
		// Ungranted, unparseable, ineligible, over-budget, or after untrusted web
		// content: strip-only. The
		// intent is lost but the leak is contained, and the occurrence is
		// logged + metered.
		l.firePseudoCall(ctx, m.Name, false)
		slog.Warn("tool: stripped un-recoverable pseudo-XML tool call from assistant text",
			"tool", m.Name, "recovered", false)
	}
}

// inlineEligible reports whether t may run inline during generation (ADR-0030):
// a read-only Tool, a [ProposalMediated] one (ADR-0052), or a [DirectWrite] one
// when [Loop.AllowButlerDirectWrite] is set (ADR-0072, ADR-0030 amendment
// 2026-12-27). It is the gate in [Loop.execute] so recovery and the
// OnPseudoCall recovered=true signal agree on which pseudo-calls will genuinely
// execute.
func (l *Loop) inlineEligible(t Tool) bool {
	if t.ReadOnly() {
		return true
	}
	if pm, ok := t.(ProposalMediated); ok && pm.ProposalMediated() {
		return true
	}
	if !l.AllowButlerDirectWrite {
		return false
	}
	dw, ok := t.(DirectWrite)
	return ok && dw.DirectWrite()
}

func (l *Loop) firePseudoCall(ctx context.Context, name string, recovered bool) {
	if l.OnPseudoCall != nil {
		l.OnPseudoCall(ctx, name, recovered)
	}
}

func (l *Loop) fireToolResult(ctx context.Context, name string, r ToolResult) {
	if l.OnToolResult != nil {
		l.OnToolResult(ctx, name, r.Content, r.IsError)
	}
}
