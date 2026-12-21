package wire_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/wire"
	"go.uber.org/goleak"
)

// ctxIgnoringSynth is a [tts.Synthesizer] whose stream goroutine does BARE sends
// on the chunk channel — it does NOT select on ctx. The [tts.Synthesizer]
// contract permits this (only the returned channel's close is specified, not the
// producer's cancellation behaviour), so the tee must not rely on the inner
// producer noticing ctx itself: it must drain src so a producer parked on a bare
// send is released. It emits a bounded run of chunks then closes (a real synth
// EOFs); the goroutine only terminates if every chunk is consumed. started closes
// once the goroutine is live so a test can be sure there is a producer to leak.
type ctxIgnoringSynth struct {
	chunk   tts.AudioChunk
	count   int
	started chan struct{}
}

func (b *ctxIgnoringSynth) Synthesize(_ context.Context, _ tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	ch := make(chan tts.AudioChunk)
	go func() {
		defer close(ch)
		close(b.started)
		for i := 0; i < b.count; i++ {
			ch <- b.chunk // bare blocking send: no ctx select, by design
		}
	}()
	return ch, nil
}

func (b *ctxIgnoringSynth) AudioMarkupPrompt(tts.Voice) string { return "" }

// TestTee_DrainsInnerOnCancel proves the tee never wedges the wrapped
// Synthesizer's producer goroutine when a turn is cancelled mid-stream (barge-in)
// and the orchestrator stops draining the returned channel. The inner producer
// here does bare blocking sends, so if the tee returned without draining src,
// that goroutine would park forever on a send no one reads — goleak catches it.
func TestTee_DrainsInnerOnCancel(t *testing.T) {
	defer goleak.VerifyNone(t)

	inner := &ctxIgnoringSynth{chunk: chunk(1, 24000), count: 8, started: make(chan struct{})}
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go drainAll(chunks)
	})
	tee := wire.NewTeeSynthesizer(inner, sink, nil)

	ctx, cancel := context.WithCancel(context.Background())
	out, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "barge me"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	<-inner.started // a producer goroutine now exists to potentially leak
	// Read one chunk so the forward goroutine is past its first iteration, then
	// cancel and stop reading: the orchestrator-side drain has gone away mid-turn.
	<-out
	cancel()

	// Drain whatever is already buffered so the forward goroutine reaches its
	// ctx-cancelled return; goleak (deferred) then asserts no goroutine survives.
	go drainAll(out)
}

// fakeSynth is a minimal [tts.Synthesizer]: it streams a fixed list of chunks
// (one per Synthesize call), or returns startErr without opening a stream. It
// records the AudioMarkupPrompt voice so the pass-through can be asserted.
type fakeSynth struct {
	chunks   []tts.AudioChunk
	startErr error

	mu         sync.Mutex
	markupSeen tts.Voice
	markupRet  string
}

func (f *fakeSynth) Synthesize(ctx context.Context, _ tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	if f.startErr != nil {
		return nil, f.startErr
	}
	ch := make(chan tts.AudioChunk)
	go func() {
		defer close(ch)
		for _, c := range f.chunks {
			select {
			case ch <- c:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (f *fakeSynth) AudioMarkupPrompt(v tts.Voice) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markupSeen = v
	return f.markupRet
}

// drainAll reads every chunk from ch into a slice; used to consume one side of
// the tee concurrently with the other so the lockstep forward does not deadlock.
func drainAll(ch <-chan tts.AudioChunk) []tts.AudioChunk {
	var out []tts.AudioChunk
	for c := range ch {
		out = append(out, c)
	}
	return out
}

func chunk(n byte, rate int) tts.AudioChunk {
	return tts.AudioChunk{PCM: []byte{n, n}, SampleRate: rate, Channels: 1}
}

// TestTee_ForwardsToBothSides pins the core tee behaviour: every chunk reaches
// BOTH the orchestrator-side channel (drained-and-dropped in production) and the
// per-sentence playback sink, in order, and both channels close when the wrapped
// stream ends. This is the contract the outbound path depends on.
func TestTee_ForwardsToBothSides(t *testing.T) {
	want := []tts.AudioChunk{chunk(1, 24000), chunk(2, 24000), chunk(3, 24000)}
	inner := &fakeSynth{chunks: want}

	var sinkChunks []tts.AudioChunk
	var sinkCh <-chan tts.AudioChunk
	var sinkWG sync.WaitGroup
	sinkWG.Add(1)
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		sinkCh = chunks
		go func() {
			defer sinkWG.Done()
			sinkChunks = drainAll(chunks)
		}()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, nil)
	out, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "hello"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if sinkCh == nil {
		t.Fatal("sink was not handed a channel before chunks flowed")
	}

	// Drain the orchestrator side (production: drop). The sink drains concurrently.
	orchChunks := drainAll(out)
	sinkWG.Wait()

	if len(orchChunks) != len(want) {
		t.Fatalf("orchestrator got %d chunks, want %d", len(orchChunks), len(want))
	}
	if len(sinkChunks) != len(want) {
		t.Fatalf("sink got %d chunks, want %d", len(sinkChunks), len(want))
	}
	for i := range want {
		if orchChunks[i].SampleRate != want[i].SampleRate || string(orchChunks[i].PCM) != string(want[i].PCM) {
			t.Errorf("orchestrator chunk %d = %+v, want %+v", i, orchChunks[i], want[i])
		}
		if sinkChunks[i].SampleRate != want[i].SampleRate || string(sinkChunks[i].PCM) != string(want[i].PCM) {
			t.Errorf("sink chunk %d = %+v, want %+v", i, sinkChunks[i], want[i])
		}
	}
}

// TestTee_FreshChannelPerSentence pins the per-Dispatch granularity the codec's
// PlaybackSource consumes: each Synthesize call hands the sink its OWN channel,
// closed at that sentence's end — not one long-lived stream across sentences.
func TestTee_FreshChannelPerSentence(t *testing.T) {
	inner := &fakeSynth{chunks: []tts.AudioChunk{chunk(1, 24000)}}

	var got []<-chan tts.AudioChunk
	var mu sync.Mutex
	var wg sync.WaitGroup
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		mu.Lock()
		got = append(got, chunks)
		mu.Unlock()
		wg.Add(1)
		go func() { defer wg.Done(); drainAll(chunks) }()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, nil)
	for i := 0; i < 2; i++ {
		out, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "s"})
		if err != nil {
			t.Fatalf("Synthesize %d: %v", i, err)
		}
		drainAll(out)
	}
	wg.Wait()

	if len(got) != 2 {
		t.Fatalf("sink handed %d channels, want 2 (one per sentence)", len(got))
	}
	if got[0] == got[1] {
		t.Error("the two sentences shared one channel; each Dispatch must get a fresh channel")
	}
}

// TestTee_BargeInClosesPlayback pins barge-in (ADR-0027): cancelling the
// synthesis context ends the sentence — the playback channel closes so the
// pump's Source ends and Session.Play stops, rather than hanging.
func TestTee_BargeInClosesPlayback(t *testing.T) {
	// A synth that blocks after the first chunk until ctx is cancelled, so the
	// tee is mid-stream when barge-in fires.
	blockUntilCancel := make(chan struct{})
	inner := &blockingSynth{first: chunk(1, 24000), release: blockUntilCancel}

	closed := make(chan struct{})
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go func() {
			drainAll(chunks) // returns when the channel closes
			close(closed)
		}()
	})

	ctx, cancel := context.WithCancel(context.Background())
	tee := wire.NewTeeSynthesizer(inner, sink, nil)
	out, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "interrupt me"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	// Consume the orchestrator side in the background so the lockstep forward can
	// deliver the first chunk and then block on the inner stream.
	go drainAll(out)

	cancel() // barge-in
	close(blockUntilCancel)

	select {
	case <-closed:
		// playback channel closed — Source would end, Play would stop.
	case <-time.After(2 * time.Second):
		t.Fatal("playback channel did not close after barge-in (ctx cancel)")
	}
}

// blockingSynth emits one chunk then blocks the stream goroutine until either
// release is closed or ctx is cancelled, leaving the tee mid-sentence.
type blockingSynth struct {
	first   tts.AudioChunk
	release chan struct{}
}

func (b *blockingSynth) Synthesize(ctx context.Context, _ tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	ch := make(chan tts.AudioChunk)
	go func() {
		defer close(ch)
		select {
		case ch <- b.first:
		case <-ctx.Done():
			return
		}
		select {
		case <-b.release:
		case <-ctx.Done():
		}
	}()
	return ch, nil
}

func (b *blockingSynth) AudioMarkupPrompt(tts.Voice) string { return "" }

// TestTee_StartErrorOpensNoPlayback pins that a failed Synthesize start returns
// the error untouched and does NOT hand the sink a channel — the sentence never
// speaks, and no goroutine/channel leaks.
func TestTee_StartErrorOpensNoPlayback(t *testing.T) {
	wantErr := errors.New("synth boom")
	inner := &fakeSynth{startErr: wantErr}

	var handed bool
	sink := wire.PlaybackSinkFunc(func(context.Context, <-chan tts.AudioChunk) { handed = true })

	tee := wire.NewTeeSynthesizer(inner, sink, nil)
	out, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "x"})
	if !errors.Is(err, wantErr) {
		t.Errorf("err = %v, want %v", err, wantErr)
	}
	if out != nil {
		t.Error("returned a non-nil channel on start error")
	}
	if handed {
		t.Error("sink was handed a channel despite the synth failing to start")
	}
}

// TestTee_AudioMarkupPromptPassesThrough pins that the decorator only intercepts
// Synthesize — AudioMarkupPrompt (used to build the Persona/system prompt)
// delegates to the wrapped Synthesizer unchanged.
func TestTee_AudioMarkupPromptPassesThrough(t *testing.T) {
	inner := &fakeSynth{markupRet: "use [brackets]"}
	sink := wire.PlaybackSinkFunc(func(context.Context, <-chan tts.AudioChunk) {})
	tee := wire.NewTeeSynthesizer(inner, sink, nil)

	v := tts.Voice{ProviderID: "elevenlabs", VoiceID: "george"}
	if got := tee.AudioMarkupPrompt(v); got != "use [brackets]" {
		t.Errorf("AudioMarkupPrompt = %q, want the inner value", got)
	}
	inner.mu.Lock()
	defer inner.mu.Unlock()
	if inner.markupSeen.VoiceID != "george" {
		t.Errorf("inner saw voice %+v, want the one passed through", inner.markupSeen)
	}
}

type vocabFakeSynth struct {
	*fakeSynth
	tags []string
}

func (v vocabFakeSynth) AllowedAudioTags(tts.Voice) []string { return v.tags }

func TestTee_AllowedAudioTagsPassesThrough(t *testing.T) {
	sink := wire.PlaybackSinkFunc(func(context.Context, <-chan tts.AudioChunk) {})
	v := tts.Voice{ProviderID: "elevenlabs", VoiceID: "george"}

	// Inner without AudioTagVocabulary returns nil (pass-through).
	plainTee := wire.NewTeeSynthesizer(&fakeSynth{}, sink, nil)
	if got := plainTee.AllowedAudioTags(v); got != nil {
		t.Errorf("plain inner AllowedAudioTags = %#v, want nil", got)
	}

	// Inner implementing AudioTagVocabulary forwards its tags.
	vocabTee := wire.NewTeeSynthesizer(vocabFakeSynth{fakeSynth: &fakeSynth{}, tags: []string{"laughs", "sighs"}}, sink, nil)
	got := vocabTee.AllowedAudioTags(v)
	if len(got) != 2 || got[0] != "laughs" || got[1] != "sighs" {
		t.Errorf("vocab inner AllowedAudioTags = %#v, want [laughs sighs]", got)
	}
}

// TestTee_PublishesFirstAudioOncePerSentence pins A3 hook 1: a sentence with
// several chunks publishes exactly ONE voiceevent.FirstAudio, carrying the turn
// id installed on the synthesis context, at the moment the first chunk crosses
// to the sink — not one per chunk.
func TestTee_PublishesFirstAudioOncePerSentence(t *testing.T) {
	inner := &fakeSynth{chunks: []tts.AudioChunk{chunk(1, 24000), chunk(2, 24000), chunk(3, 24000)}}
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go drainAll(chunks)
	})

	bus := voiceevent.NewBus()
	var mu sync.Mutex
	var got []voiceevent.FirstAudio
	voiceevent.On(bus, func(e voiceevent.FirstAudio) {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, bus)
	ctx := voiceevent.WithTurnID(context.Background(), "turn-abc")
	out, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "three chunks"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	drainAll(out) // run the forward goroutine to completion

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("published %d FirstAudio events, want exactly 1 per sentence", len(got))
	}
	if got[0].TurnID != "turn-abc" {
		t.Errorf("FirstAudio.TurnID = %q, want the ctx turn id", got[0].TurnID)
	}
	if got[0].At.IsZero() {
		t.Error("FirstAudio.At is zero, want the first-chunk timestamp")
	}
}

// TestTee_NoFirstAudioWhenNoChunks pins that a sentence whose stream yields no
// chunk publishes NO FirstAudio, so a turn that never produced audio never
// reports a response latency. (Under a live ctx the orchestrator side carries a
// tts.ErrNoAudio signal instead, #690 — see TestTee_ZeroChunkStreamEmitsErrNoAudio.)
func TestTee_NoFirstAudioWhenNoChunks(t *testing.T) {
	inner := &fakeSynth{chunks: nil} // empty stream, closes immediately
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go drainAll(chunks)
	})

	bus := voiceevent.NewBus()
	var count int
	var mu sync.Mutex
	voiceevent.On(bus, func(voiceevent.FirstAudio) {
		mu.Lock()
		count++
		mu.Unlock()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, bus)
	out, err := tee.Synthesize(voiceevent.WithTurnID(context.Background(), "turn-x"), tts.SynthesizeRequest{Sentence: "silent"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	drainAll(out)

	mu.Lock()
	defer mu.Unlock()
	if count != 0 {
		t.Errorf("published %d FirstAudio events for a chunkless sentence, want 0", count)
	}
}

// TestTee_NilBusPublishesNothing pins that the no-metrics path (nil bus) is
// inert: the tee still tees audio but publishes no FirstAudio and does not panic.
func TestTee_NilBusPublishesNothing(t *testing.T) {
	inner := &fakeSynth{chunks: []tts.AudioChunk{chunk(1, 24000)}}
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go drainAll(chunks)
	})
	tee := wire.NewTeeSynthesizer(inner, sink, nil)
	out, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "no bus"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	drainAll(out) // must not panic on a nil bus
}

// Compile-time assertion: the decorator is a drop-in [tts.Synthesizer].
var _ tts.Synthesizer = (*wire.TeeSynthesizer)(nil)

// TestTee_LookaheadPublishesNoFirstAudio pins #375: the tee publishes NO FirstAudio
// for a look-ahead sentence — its delivery-aligned signal is owned by the playback
// source, not the availability boundary here. Even a consumer that fully drains the
// play channel (the sentence "available at the pump") must not make the tee emit it.
func TestTee_LookaheadPublishesNoFirstAudio(t *testing.T) {
	inner := &fakeSynth{chunks: []tts.AudioChunk{chunk(1, 24000), chunk(2, 24000)}}
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go drainAll(chunks) // consumer fully consumes the play channel
	})

	bus := voiceevent.NewBus()
	var mu sync.Mutex
	var fa int
	voiceevent.On(bus, func(voiceevent.FirstAudio) {
		mu.Lock()
		fa++
		mu.Unlock()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, bus)
	ctx := voiceevent.WithPlaybackLookahead(voiceevent.WithTurnID(context.Background(), "R"))
	out, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "held"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	drainAll(out) // run the forward goroutine to completion (both chunks consumed)

	mu.Lock()
	defer mu.Unlock()
	if fa != 0 {
		t.Fatalf("tee published %d FirstAudio for a look-ahead sentence, want 0 (owned by the playback source)", fa)
	}
}

// TestTee_ErrTerminalChunkReachesOrchestratorOnly pins the #436 tee routing: a
// terminal Err chunk (the mid-stream failure signal) is forwarded to the
// orchestrator-side channel — so the dispatch layer sees the abnormal
// termination — but is NEVER handed to the playback sink (it is a signal, not
// audio) and never counts as the sentence's FirstAudio.
func TestTee_ErrTerminalChunkReachesOrchestratorOnly(t *testing.T) {
	streamErr := errors.New("provider dropped the socket")
	inner := &fakeSynth{chunks: []tts.AudioChunk{chunk(1, 24000), {Err: streamErr}}}

	played := make(chan []tts.AudioChunk, 1)
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go func() { played <- drainAll(chunks) }()
	})

	bus := voiceevent.NewBus()
	var mu sync.Mutex
	var firstAudio int
	voiceevent.On(bus, func(voiceevent.FirstAudio) {
		mu.Lock()
		firstAudio++
		mu.Unlock()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, bus)
	out, err := tee.Synthesize(voiceevent.WithTurnID(context.Background(), "turn-err"), tts.SynthesizeRequest{Sentence: "dies mid-stream"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	got := drainAll(out)

	if len(got) != 2 || got[1].Err == nil || !errors.Is(got[1].Err, streamErr) {
		t.Fatalf("orchestrator side got %+v, want the audio chunk then the terminal Err chunk", got)
	}
	select {
	case p := <-played:
		if len(p) != 1 || p[0].Err != nil {
			t.Fatalf("playback sink got %+v, want only the one real audio chunk (never the Err signal)", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("playback sink never drained")
	}
	mu.Lock()
	defer mu.Unlock()
	if firstAudio != 1 {
		t.Errorf("FirstAudio published %d times, want 1 (for the real chunk only)", firstAudio)
	}
}

// TestTee_ErrTerminalAsFirstChunkPublishesNoFirstAudio pins that a stream dying
// BEFORE any real audio (its only element is the terminal Err chunk) publishes
// NO FirstAudio — a turn that produced no audio must not read as having spoken —
// and hands the sink an empty (immediately closed) channel.
func TestTee_ErrTerminalAsFirstChunkPublishesNoFirstAudio(t *testing.T) {
	inner := &fakeSynth{chunks: []tts.AudioChunk{{Err: errors.New("died before first byte")}}}

	played := make(chan []tts.AudioChunk, 1)
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go func() { played <- drainAll(chunks) }()
	})

	bus := voiceevent.NewBus()
	var mu sync.Mutex
	var firstAudio int
	voiceevent.On(bus, func(voiceevent.FirstAudio) {
		mu.Lock()
		firstAudio++
		mu.Unlock()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, bus)
	out, err := tee.Synthesize(voiceevent.WithTurnID(context.Background(), "turn-dead"), tts.SynthesizeRequest{Sentence: "never speaks"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	got := drainAll(out)
	if len(got) != 1 || got[0].Err == nil {
		t.Fatalf("orchestrator side got %+v, want only the terminal Err chunk", got)
	}
	// #690: the inner error is already the terminal signal — the tee must not
	// add a second tts.ErrNoAudio chunk after it.
	if errors.Is(got[0].Err, tts.ErrNoAudio) || got[0].Err.Error() != "died before first byte" {
		t.Fatalf("orchestrator side Err = %v, want the inner error, not tts.ErrNoAudio", got[0].Err)
	}
	select {
	case p := <-played:
		if len(p) != 0 {
			t.Fatalf("playback sink got %+v, want no chunks", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("playback sink never drained")
	}
	mu.Lock()
	defer mu.Unlock()
	if firstAudio != 0 {
		t.Errorf("FirstAudio published %d times for an audio-less failed stream, want 0", firstAudio)
	}
}

// zeroChunkRun drives one Synthesize through the tee over an inner stream that
// yields no chunk at all, returning what reached the orchestrator side, what
// reached the playback sink, and how many FirstAudio events were published.
func zeroChunkRun(t *testing.T, ctx context.Context) (orch, played []tts.AudioChunk, firstAudio int) {
	t.Helper()
	inner := &fakeSynth{chunks: nil} // closes immediately, clean, no Err chunk

	playedCh := make(chan []tts.AudioChunk, 1)
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go func() { playedCh <- drainAll(chunks) }()
	})

	bus := voiceevent.NewBus()
	var mu sync.Mutex
	voiceevent.On(bus, func(voiceevent.FirstAudio) {
		mu.Lock()
		firstAudio++
		mu.Unlock()
	})

	tee := wire.NewTeeSynthesizer(inner, sink, bus)
	out, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "silent"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	orch = drainAll(out)
	select {
	case played = <-playedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("playback sink channel never closed")
	}
	mu.Lock()
	defer mu.Unlock()
	return orch, played, firstAudio
}

// TestTee_ZeroChunkStreamEmitsErrNoAudio pins #690: a synthesis that ends
// cleanly under a live ctx without producing one chunk is a FAILURE, not a
// silent success — the tee hands the orchestrator exactly one terminal
// tts.ErrNoAudio chunk (so Dispatch signals TTSStreamFailed and the sentence is
// not committed, ADR-0012), the sink gets nothing, and no FirstAudio is published.
func TestTee_ZeroChunkStreamEmitsErrNoAudio(t *testing.T) {
	orch, played, fa := zeroChunkRun(t, voiceevent.WithTurnID(context.Background(), "turn-z"))
	if len(orch) != 1 || !errors.Is(orch[0].Err, tts.ErrNoAudio) {
		t.Fatalf("orchestrator side got %+v, want exactly one tts.ErrNoAudio chunk", orch)
	}
	if len(played) != 0 {
		t.Fatalf("playback sink got %+v, want no chunks", played)
	}
	if fa != 0 {
		t.Errorf("FirstAudio published %d times for a zero-chunk sentence, want 0", fa)
	}
}

// TestTee_ZeroChunkLookaheadEmitsErrNoAudio pins that a held look-ahead
// sentence (#375) that synthesizes to zero chunks is signalled the same way as
// an ordinary one: the orchestrator gets exactly one tts.ErrNoAudio chunk.
func TestTee_ZeroChunkLookaheadEmitsErrNoAudio(t *testing.T) {
	ctx := voiceevent.WithPlaybackLookahead(voiceevent.WithTurnID(context.Background(), "turn-zl"))
	orch, played, fa := zeroChunkRun(t, ctx)
	if len(orch) != 1 || !errors.Is(orch[0].Err, tts.ErrNoAudio) {
		t.Fatalf("orchestrator side got %+v, want exactly one tts.ErrNoAudio chunk", orch)
	}
	if len(played) != 0 {
		t.Fatalf("playback sink got %+v, want no chunks", played)
	}
	if fa != 0 {
		t.Errorf("FirstAudio published %d times, want 0", fa)
	}
}

// ctxCloseSynth yields no chunk: its stream blocks until ctx is cancelled, then
// closes cleanly (no Err chunk) — the shape of a barge-in before first audio.
type ctxCloseSynth struct{}

func (ctxCloseSynth) Synthesize(ctx context.Context, _ tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	ch := make(chan tts.AudioChunk)
	go func() {
		defer close(ch)
		<-ctx.Done()
	}()
	return ch, nil
}

func (ctxCloseSynth) AudioMarkupPrompt(tts.Voice) string { return "" }

// TestTee_ZeroChunkAfterCancelEmitsNothing pins that a barge-in (ctx cancelled)
// before the first chunk is NOT reported as tts.ErrNoAudio: the cut was
// deliberate, so the orchestrator side simply closes with no chunk.
func TestTee_ZeroChunkAfterCancelEmitsNothing(t *testing.T) {
	sink := wire.PlaybackSinkFunc(func(_ context.Context, chunks <-chan tts.AudioChunk) {
		go drainAll(chunks)
	})
	tee := wire.NewTeeSynthesizer(ctxCloseSynth{}, sink, nil)
	ctx, cancel := context.WithCancel(voiceevent.WithTurnID(context.Background(), "turn-cut"))
	out, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "cut"})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	cancel()
	if got := drainAll(out); len(got) != 0 {
		t.Fatalf("orchestrator side got %+v after cancel, want no chunk", got)
	}
}
