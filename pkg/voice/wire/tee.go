package wire

import (
	"context"
	"sync"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// deliverySink is implemented by [PlaybackSink]s that report per-sentence
// delivery outcomes back to [TeeSynthesizer] and own [voiceevent.FirstAudio]
// on the wire ([PlaybackPump], #761). Plain PlaybackSinks keep the existing
// tee-side FirstAudio and no-result behaviour.
type deliverySink interface {
	handleSentenceWithResult(ctx context.Context, chunks <-chan tts.AudioChunk, report func(error))
}

// PlaybackSink receives the audio chunks of one synthesized sentence so the
// outbound path (codec → Opus → Session.Play) can speak it. The wire layer hands
// it a fresh channel per sentence — see [TeeSynthesizer] and the per-Dispatch
// granularity the codec's PlaybackSource consumes.
//
// HandleSentence is called once at the start of each sentence's synthesis, on
// the goroutine that invoked Synthesize (the orchestrator's reply reactor). The
// supplied channel delivers that sentence's [tts.AudioChunk]s in order and is
// closed when the sentence is fully synthesized or its context is cancelled
// (barge-in). The handler must not block the caller: it should hand the channel
// to its own consumer goroutine and return promptly, then drain the channel to
// completion (draining is required — see [TeeSynthesizer] on back-pressure).
type PlaybackSink interface {
	HandleSentence(ctx context.Context, chunks <-chan tts.AudioChunk)
}

// PlaybackSinkFunc adapts a function to a [PlaybackSink].
type PlaybackSinkFunc func(ctx context.Context, chunks <-chan tts.AudioChunk)

// HandleSentence implements [PlaybackSink].
func (f PlaybackSinkFunc) HandleSentence(ctx context.Context, chunks <-chan tts.AudioChunk) {
	f(ctx, chunks)
}

// TeeSynthesizer decorates a [tts.Synthesizer] so the orchestrator's TTS stage
// can keep draining-and-dropping its audio (ADR-0021: audio is not observable to
// the orchestrator or its tests) while the wire layer simultaneously receives a
// copy of every chunk for playback. It is a true decorator: the wrapped
// Synthesizer and the orchestrator's drain loop are unchanged; the tee lives
// entirely here.
//
// Per [tts.Synthesizer]'s ADR-0022 lifecycle each Synthesize call renders one
// sentence, so the tee opens one playback channel per call (the per-Dispatch
// granularity the codec's PlaybackSource expects) and hands it to the
// [PlaybackSink] before any chunk flows. Each chunk read from the wrapped stream
// is forwarded to BOTH the orchestrator (via the returned channel) and the sink
// channel; the sink channel is closed only after the wrapped stream is fully
// drained or ctx is cancelled, so ADR-0012's deliver-then-commit boundary — "the
// utterance may commit once the last frame has been forwarded" — stays aligned
// with the close.
//
// Back-pressure: the forward goroutine writes to the sink channel and the
// orchestrator's channel in lockstep, so a slow playback consumer would stall
// the orchestrator's drain. The sink (the playback pump) MUST drain promptly to
// avoid throttling synthesis; the pump's real-time 20 ms pacing is the intended
// rate, which matches the synthesizer's own streaming cadence.
type TeeSynthesizer struct {
	inner tts.Synthesizer
	sink  PlaybackSink
	bus   *voiceevent.Bus // optional; when set, publishes FirstAudio (A3 hook 1)
}

// NewTeeSynthesizer wraps inner so that every synthesized chunk is also
// delivered to sink, one fresh channel per sentence. inner is the real audio
// Synthesizer handed to [orchestrator.NewTTS]; sink is the playback path. Both
// must be non-nil. bus is optional: when non-nil, the tee publishes a
// [voiceevent.FirstAudio] the moment the first chunk of each sentence crosses to
// the sink (A3 hook 1, the headline SLO boundary); a nil bus disables it (the
// keyless / no-metrics path).
//
// AudioMarkupPrompt and every other part of the Synthesizer contract pass
// through to inner unchanged — only Synthesize is decorated — so the wrapper is
// safe to use anywhere a [tts.Synthesizer] is expected.
func NewTeeSynthesizer(inner tts.Synthesizer, sink PlaybackSink, bus *voiceevent.Bus) *TeeSynthesizer {
	if inner == nil {
		panic("wire.NewTeeSynthesizer: inner Synthesizer must not be nil")
	}
	if sink == nil {
		panic("wire.NewTeeSynthesizer: sink must not be nil")
	}
	return &TeeSynthesizer{inner: inner, sink: sink, bus: bus}
}

// Synthesize delegates to the wrapped Synthesizer and tees the resulting chunk
// stream: it returns a channel to the orchestrator (which drains and drops it,
// unchanged) while forwarding a copy of every chunk to a fresh per-sentence
// playback channel handed to the [PlaybackSink].
//
// If the wrapped Synthesize fails to start, the error is returned directly and
// no playback channel is opened (the sentence never speaks). The returned
// channel closes when the wrapped stream ends or ctx is cancelled; the sink
// channel closes at the same moment. On a ctx-cancelled early exit the wrapped
// stream may still be mid-send, so it is drained on a goroutine to release its
// producer — the tee never wedges an inner Synthesizer goroutine, even one that
// does not itself select on ctx when sending.
//
// A wrapped stream that ends cleanly under a live ctx without producing one
// chunk is reported to the orchestrator as a terminal [tts.ErrNoAudio] chunk
// (#690), so the silent sentence is not committed as spoken (ADR-0012). When
// the sink is a [PlaybackPump], chunks consumed/drained without reaching the
// wire are reported as a terminal [tts.ErrPlaybackFailed] chunk (#761).
func (t *TeeSynthesizer) Synthesize(ctx context.Context, req tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	src, err := t.inner.Synthesize(ctx, req)
	if err != nil {
		return nil, err
	}

	// One fresh playback channel per sentence (ADR-0022 lifecycle). Hand it to
	// the sink before any chunk flows so the pump is ready; HandleSentence must
	// return promptly (it spawns its own consumer).
	play := make(chan tts.AudioChunk)
	var (
		res            chan error
		ownsFirstAudio bool
	)
	if ds, ok := t.sink.(deliverySink); ok {
		res = make(chan error, 1)
		var reportOnce sync.Once
		report := func(err error) {
			reportOnce.Do(func() { res <- err })
		}
		ownsFirstAudio = true
		ds.handleSentenceWithResult(ctx, play, report)
	} else {
		t.sink.HandleSentence(ctx, play)
	}

	// Recover the turn correlation id installed by the reply reactor so the
	// FirstAudio (A3 hook 1) joins this sentence to its turn.
	turnID := voiceevent.TurnIDFrom(ctx)
	// A held look-ahead sentence (#375) is synthesized eagerly but NOT yet on the wire —
	// its audio waits in the pump lane until the coordinator releases it, so the tee's
	// "available at the pump" boundary is the WRONG moment for its FirstAudio. Likewise,
	// when the sink is a PlaybackPump (ownsFirstAudio, #761), the playback source owns
	// FirstAudio for ordinary sentences too, so a codec/Play failure never publishes a
	// phantom FirstAudio before failing. Plain PlaybackSinks keep the tee-side boundary.
	lookahead := voiceevent.IsPlaybackLookahead(ctx)

	out := make(chan tts.AudioChunk)
	go func() {
		var closePlayOnce sync.Once
		closePlay := func() { closePlayOnce.Do(func() { close(play) }) }
		defer close(out)
		defer closePlay() // ADR-0012: close marks the sentence delivered/committable.
		defer func() {
			if val := recover(); val != nil {
				safego.HandlePanic(ctx, safego.ComponentWire, val)
				go drain(src)
			}
		}()
		first := true
		sawErr := false
		for chunk := range src {
			// Forward to the orchestrator's drain. If the orchestrator stops
			// reading (only on its own teardown), honour ctx so we don't leak.
			select {
			case out <- chunk:
			case <-ctx.Done():
				go drain(src) // src is not yet exhausted; release its producer
				return
			}
			// A terminal Err chunk (#436) is a failure SIGNAL, not audio: it reaches
			// the orchestrator's drain (above) so the dispatch layer sees the
			// abnormal termination, but it is never audio for the pump and never
			// counts as the sentence's FirstAudio — a stream that dies before its
			// first real chunk must not read as "this turn produced audio".
			if chunk.Err != nil {
				sawErr = true
				continue
			}
			// First chunk crossing to the sink is the headline SLO boundary
			// ("first audio handed to the pump", A3 hook 1): stamp and publish it
			// before the (possibly blocking) send so the moment measured is when
			// audio became available to the pump, not when the pump drained it. A
			// barge-cancelled sentence that never produces a chunk never publishes.
			// A look-ahead sentence or a PlaybackPump-backed sentence is skipped —
			// the playback source owns its FirstAudio.
			if first {
				first = false
				if !lookahead && !ownsFirstAudio {
					t.publishFirstAudio(turnID)
				}
			}
			// Forward the same chunk to playback. A cancelled ctx (barge-in) ends
			// the sentence; the deferred closes unwind both channels.
			select {
			case play <- chunk:
			case <-ctx.Done():
				go drain(src) // src is not yet exhausted; release its producer
				return
			}
		}
		// Close play before waiting for the pump's outcome: on a healthy playback,
		// pb.Done() only closes after chunks reaches EOF.
		closePlay()
		var playErr error
		if res != nil {
			select {
			case playErr = <-res:
			case <-ctx.Done():
				return
			}
		}
		// #690: the wrapped stream ended cleanly under a live ctx without one
		// chunk. That is a failure, not a silent success — hand the orchestrator a
		// terminal tts.ErrNoAudio so Dispatch signals TTSStreamFailed and the
		// sentence is NOT committed (ADR-0012). Judged by chunk COUNT, not PCM
		// bytes; applies to ordinary and look-ahead sentences alike. The signal
		// goes to the orchestrator only (never the pump) and is never FirstAudio.
		// A ctx-cancelled stream (barge-in) stays silent: the cut was deliberate.
		if first && !sawErr && ctx.Err() == nil {
			select {
			case out <- tts.AudioChunk{Err: tts.ErrNoAudio}:
			case <-ctx.Done():
			}
			return
		}
		// #761: chunks were produced and handed to the pump, which drained them
		// without writing them to the wire (codec/Play/playback fault, or pump
		// closed/superseded before playing). Surface tts.ErrPlaybackFailed so
		// Dispatch takes the same #436/#690 path and Agent history, Transcript
		// Line, and Transcript Chunk all agree the sentence was not spoken.
		if playErr != nil && !sawErr && ctx.Err() == nil {
			select {
			case out <- tts.AudioChunk{Err: playErr}:
			case <-ctx.Done():
			}
		}
	}()
	return out, nil
}

// publishFirstAudio emits the [voiceevent.FirstAudio] for a sentence's first
// chunk, if a bus is configured. It runs on the tee's forward goroutine — the
// first bus publish off the reply/audio goroutine — so a metrics subscriber may
// receive it concurrently with other turns.
func (t *TeeSynthesizer) publishFirstAudio(turnID string) {
	if t.bus == nil {
		return
	}
	t.bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: turnID})
}

// AudioMarkupPrompt passes through to the wrapped Synthesizer unchanged.
func (t *TeeSynthesizer) AudioMarkupPrompt(voice tts.Voice) string {
	return t.inner.AudioMarkupPrompt(voice)
}

// AllowedAudioTags implements [tts.AudioTagVocabulary], forwarding to the
// wrapped Synthesizer when it provides a vocabulary and returning nil
// (pass-through) otherwise.
func (t *TeeSynthesizer) AllowedAudioTags(voice tts.Voice) []string {
	if v, ok := t.inner.(tts.AudioTagVocabulary); ok {
		return v.AllowedAudioTags(voice)
	}
	return nil
}
