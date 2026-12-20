package orchestrator

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/voice/retry"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TTS is the orchestrator stage that hands one sentence at a time to a
// [tts.Synthesizer] and republishes the dispatch as a [voiceevent.TTSInvoked]
// on the shared bus.
//
// Per ADR-0021's TTS cassette policy this stage's observable contract is the
// dispatch signal, not the audio: the chunks it sees are drained and dropped
// here. Live playback rides on the synthesizer itself — wire.TeeSynthesizer
// forwards each chunk to the playback pump in lockstep with this drain.
type TTS struct {
	bus         *voiceevent.Bus
	synthesizer tts.Synthesizer

	// rec/provider carry the #125 instrumentation: one tts_total span per
	// successful [Dispatch] (the full Synthesize-through-drain synthesis) and a
	// provider-call/error counter per Dispatch. Both default to no-ops
	// (observe.Discard, empty provider label) so the keyless path stays silent —
	// the mirror of [STT]'s stt_request wiring.
	rec      observe.StageRecorder
	provider observe.Provider
	// modelOf resolves the synthesis model of a voice for usage metering (#702):
	// the spend meter and the Usage Ledger price TTS characters per model. Nil
	// meters under "" (the provider rate); [WithTTSModel] sets it.
	modelOf func(tts.Voice) string

	// retry bounds transient-failure retries around the Synthesize START call
	// (#124, ADR-0044): a single 429/5xx or net.Error is retried with backoff,
	// a non-retryable error fails fast, and a barge cutting ctx aborts at once.
	// ONLY the start is retried — a mid-stream failure (a chunk-drain error) is
	// never retried because audio may already have been dispatched (re-speak risk).
	// Zero value is a valid retries-on policy; [WithTTSRetry] threads the shared one.
	retry retry.Policy
}

// TTSOption configures a [TTS] at construction. [WithTTSMetrics] opts the
// tts_total / provider-call instrumentation in.
type TTSOption func(*TTS)

// WithTTSMetrics injects the #125 instrumentation: rec receives one
// [observe.StageRecorder.TTSTotal] span per successful [Dispatch] plus the
// provider-call/error counters, labelled with provider (the bounded provider enum
// for the wired synthesizer). A nil rec leaves the no-op default in place. It is
// the TTS mirror of [WithSTTMetrics].
func WithTTSMetrics(rec observe.StageRecorder, provider observe.Provider) TTSOption {
	return func(s *TTS) {
		if rec != nil {
			s.rec = rec
		}
		s.provider = provider
	}
}

// WithTTSModel sets how the stage resolves the synthesis model of the voice it
// dispatches, so each metered sentence carries the model it was synthesized on
// (#702): the provider adapter owns that resolution (e.g. elevenlabs.ModelOf —
// the voice's model_id or the adapter default), the core tts package keeps
// Voice.Settings opaque (ADR-0022). Unset, sentences meter under "" and are
// priced at the provider rate.
func WithTTSModel(modelOf func(tts.Voice) string) TTSOption {
	return func(s *TTS) { s.modelOf = modelOf }
}

// WithTTSRetry sets the [retry.Policy] wrapping the Synthesize start call (#124):
// a transient 429/5xx or net.Error is retried with backoff before first audio, a
// non-retryable error fails fast, and a barge cutting ctx aborts at once. Only
// the start is retried — never a mid-stream chunk failure. Its injected Sleep/Rand
// keep cassette runs deterministic (ADR-0021). Unset leaves the zero-value policy.
func WithTTSRetry(p retry.Policy) TTSOption {
	return func(s *TTS) { s.retry = p }
}

// NewTTS wires synthesizer into bus. Both must be non-nil; passing nil panics.
// Pass [WithTTSMetrics] to record the synthesis round-trip and provider health;
// without it the stage records nothing (the keyless default).
func NewTTS(bus *voiceevent.Bus, synthesizer tts.Synthesizer, opts ...TTSOption) *TTS {
	if bus == nil {
		panic("orchestrator.NewTTS: bus must not be nil")
	}
	if synthesizer == nil {
		panic("orchestrator.NewTTS: synthesizer must not be nil")
	}
	s := &TTS{bus: bus, synthesizer: synthesizer, rec: observe.Discard{}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Dispatch hands one sentence to the configured synthesizer and publishes a
// [voiceevent.TTSInvoked] event identifying the sentence and its turn.
//
// TTSInvoked is published BEFORE the [tts.Synthesizer.Synthesize] call — it
// announces the dispatch attempt, not a success. A sentence whose Synthesize
// start-errors (empty VoiceID, auth failure, bad request) therefore still emits
// TTSInvoked, so the failed sentence is visible as invoked-but-never-spoke rather
// than vanishing with no per-sentence signal (#20); the start error is then
// wrapped and returned. (A FirstAudio for the sentence is what marks it actually
// spoken — see [voiceevent.FirstAudio].)
//
// Per ADR-0022 callers must drain the returned audio channel to release the
// implementation's goroutines; this stage drains and discards the chunks
// itself (per ADR-0021's TTS cassette policy the audio is not observable to
// tests). In production the synthesizer is the wire tee, so the drain is paced
// by playback: Dispatch returns when the sentence has been delivered (or cut).
// A barge cancels ctx, the synthesizer closes the channel mid-stream, and
// ADR-0012's deliver-then-commit boundary (the turn module) decides which
// sentences count as delivered. Under a live ctx Dispatch fails (and publishes
// [voiceevent.TTSStreamFailed]) when synthesis start-errors, when the stream
// ends with a terminal Err chunk (#436), when it ended without producing any
// audio chunk (tts.ErrNoAudio, emitted by the wire tee — #690), or when the
// playback pump drained the chunks without writing them to the wire
// (tts.ErrPlaybackFailed, emitted by the wire tee — #761). The zero-chunk and
// pump-drain judgements deliberately live in the wire layer, not here: a bare
// synthesizer that closes with zero chunks (ADR-0021 cassette replay) still
// dispatches nil.
func (s *TTS) Dispatch(ctx context.Context, sentence string, voice tts.Voice) error {
	// Look-ahead pre-render (#626): a sentence held in the pump's look-ahead lane
	// must NOT announce itself yet — TTSInvoked at pre-render time would make the relay
	// persist, and the chunker buffer, text a barge could still discard (ADR-0040: no
	// Line for audio the room never heard). So skip the publish here; the pipelined
	// turn announces the sentence at release via [TTS.PublishInvoked]. Everything else — retry, synthesis, drain, char
	// metering (ADR-0045), tts_total — is byte-identical.
	if !voiceevent.IsPlaybackLookahead(ctx) {
		s.bus.Publish(voiceevent.TTSInvoked{
			At:       time.Now(),
			Sentence: sentence,
			TurnID:   voiceevent.TurnIDFrom(ctx),
		})
	}

	start := time.Now()
	// Retry a transient START failure (429/5xx/net) with backoff before first audio
	// (#124, ADR-0044); a non-retryable error fails fast and a barge cutting ctx
	// aborts at once. Wrapping ONLY the start keeps the one-TTSInvoked-per-Dispatch
	// contract (published above, never per attempt) and never re-speaks a
	// mid-stream failure. Metrics below fire on the final outcome only (#125).
	ch, err := retry.Do(ctx, s.retry, func(ctx context.Context) (<-chan tts.AudioChunk, error) {
		return s.synthesizer.Synthesize(ctx, tts.SynthesizeRequest{
			Sentence: sentence,
			Voice:    voice,
		})
	})
	if err != nil {
		// A start error at the TTS stage (#125): count the call with its outcome and
		// bump the error-only sibling ONLY on a fault (error/timeout). A barge-in that
		// cuts the ctx before Synthesize returns is OutcomeCanceled — a caller cancel,
		// not a vendor error — so it does not inflate the error ratio (#239 review).
		// No tts_total — there was no synthesis to time.
		outcome := observe.CallOutcome(ctx, err)
		s.rec.ProviderCall(observe.StageTTS, s.provider, outcome)
		if outcome.IsFault() {
			s.rec.ProviderError(observe.StageTTS, s.provider)
		}
		// Announce the never-started sentence as failed (under a live ctx — a cut
		// is the cutter's), so the transcript consumers drop its optimistic text
		// explicitly instead of guessing from a missing FirstAudio (#641 review).
		s.publishFailed(ctx)
		return fmt.Errorf("orchestrator.TTS.Dispatch: %w", err)
	}
	// Usage metering (#127, ADR-0045): Synthesize accepted the request, so bill the
	// submitted characters as utf8 runes (ElevenLabs bills submitted characters, not
	// bytes). Counted here, before the drain, so a later barge cutting the audio still
	// bills what was submitted. An atomic counter add; it never blocks or fails the turn.
	s.rec.TTSCharacters(s.provider, s.model(voice), utf8.RuneCountInString(sentence))
	// Drain to close, capturing a terminal Err chunk (#436): an adapter that fails
	// MID-STREAM emits one final chunk with Err set before closing, so an abnormal
	// termination is distinguishable from clean completion at this seam.
	var streamErr error
	for chunk := range ch {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	// Mid-stream failure under a LIVE ctx (#436): the room heard at most a fragment
	// of the sentence, so it must NOT commit as delivered. Count the vendor fault
	// (bounded labels, the #430 discipline), announce the failed sentence so the
	// Transcript Chunker retracts it (parity with Agent history), and return an
	// error — the turn module classifies it like a start-error: the sentence is
	// skipped, ttsFailed is sticky, and the turn terminates tts_error instead of a
	// silent success. A cancelled ctx takes the barge branch below unchanged: the
	// caller cut the stream, #401's sentence-grain commit semantics own that case.
	if streamErr != nil && ctx.Err() == nil {
		s.rec.ProviderCall(observe.StageTTS, s.provider, observe.OutcomeError)
		s.rec.ProviderError(observe.StageTTS, s.provider)
		s.publishFailed(ctx)
		return fmt.Errorf("orchestrator.TTS.Dispatch: synthesis stream failed mid-delivery: %w", streamErr)
	}
	// The channel closed: record the DELIVER span and count the call OK. tts_total is
	// NOT synthesis time — under the lockstep TeeSynthesizer the drain is paced by the
	// playback pump, so it measures synthesis plus paced delivery of the sentence
	// (ADR-0044 amendment, #239 review); the provider-latency signal is tts_ttfb. A
	// mid-stream barge (ctx cancel closing the channel early) is NOT a provider error
	// — the vendor call itself succeeded — so it still counts OK, mirroring agenttool.
	// For a held look-ahead sentence (#375) tts_total ADDITIONALLY spans the lane HOLD
	// (release-to-playback): its Dispatch does not return until the coordinator releases
	// it and the pump drains it, so this measures synthesis + hold + paced delivery. That
	// is acceptable under the ADR-0044 amendment (tts_total is delivery, not TTFB).
	s.rec.TTSTotal(s.provider, time.Since(start))
	s.rec.ProviderCall(observe.StageTTS, s.provider, observe.OutcomeOK)
	return nil
}

// model is the synthesis model voice is metered under ("" when unresolved).
func (s *TTS) model(voice tts.Voice) string {
	if s.modelOf == nil {
		return ""
	}
	return s.modelOf(voice)
}

// publishFailed announces the sentence Dispatch is failing as
// [voiceevent.TTSStreamFailed] — unless ctx is cut (the cutter owns the
// terminal) or the sentence is a held look-ahead one: that one may fail BEFORE
// its own TTSInvoked is announced at release, so its coordinator publishes the
// failure once it is known to follow the announcement ([TTS.PublishFailed]).
func (s *TTS) publishFailed(ctx context.Context) {
	if ctx.Err() != nil || voiceevent.IsPlaybackLookahead(ctx) {
		return
	}
	s.PublishFailed(voiceevent.TurnIDFrom(ctx))
}

// PublishFailed announces that the turn's most recently announced sentence
// failed (start-error or mid-stream) — the [voiceevent.TTSStreamFailed] the
// pipelined turn publishes for a held sentence after its release.
func (s *TTS) PublishFailed(turnID string) {
	s.bus.Publish(voiceevent.TTSStreamFailed{At: time.Now(), TurnID: turnID})
}

// PublishInvoked announces a look-ahead sentence's [voiceevent.TTSInvoked] at the
// moment it is RELEASED to play (#626), not when it was pre-rendered — so the
// relay and the chunker see its text only once it is committed to play.
func (s *TTS) PublishInvoked(turnID, sentence string) {
	s.bus.Publish(voiceevent.TTSInvoked{
		At:       time.Now(),
		Sentence: sentence,
		TurnID:   turnID,
	})
}
