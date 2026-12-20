package wire

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/transcript"
	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// failingNthCodec fails PlaybackSource on the 1-indexed call matching failAt
// (or on every call when failAll is true), delegating all other calls to frameCodec.
type failingNthCodec struct {
	mu      sync.Mutex
	calls   int
	failAt  int
	failAll bool
	err     error
}

func (c *failingNthCodec) DecodeInbound(gxvoice.Frame) ([]audio.Frame, error) { return nil, nil }
func (c *failingNthCodec) PlaybackSource(chunks <-chan tts.AudioChunk) (gxvoice.Source, error) {
	c.mu.Lock()
	c.calls++
	n := c.calls
	c.mu.Unlock()
	if c.failAll || (c.failAt > 0 && n == c.failAt) {
		return nil, c.err
	}
	return frameCodec{}.PlaybackSource(chunks)
}

// failingNthPlayer fails Play on the 1-indexed call matching failAt (or every
// call when failAll is true), delegating all other calls to senderPlayer.
type failingNthPlayer struct {
	mu      sync.Mutex
	calls   int
	failAt  int
	failAll bool
	err     error
}

func (p *failingNthPlayer) Play(ctx context.Context, src gxvoice.Source) (playback, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()
	if p.failAll || (p.failAt > 0 && n == p.failAt) {
		return nil, p.err
	}
	return senderPlayer{}.Play(ctx, src)
}

func TestTeePump_CodecAndPlayErrorsEmitErrPlaybackFailedAndNoFirstAudio(t *testing.T) {
	cases := []struct {
		name      string
		lookahead bool
		codec     Codec
		player    sessionPlayer
		wantCause error
	}{
		{
			name:      "ordinary codec PlaybackSource error",
			codec:     &failingNthCodec{failAll: true, err: ErrCodecUnavailable},
			player:    senderPlayer{},
			wantCause: ErrCodecUnavailable,
		},
		{
			name:      "ordinary Play error",
			codec:     frameCodec{},
			player:    &failingNthPlayer{failAll: true, err: errors.New("udp down")},
			wantCause: nil,
		},
		{
			name:      "lookahead codec PlaybackSource error",
			lookahead: true,
			codec:     &failingNthCodec{failAll: true, err: ErrCodecUnavailable},
			player:    senderPlayer{},
			wantCause: ErrCodecUnavailable,
		},
		{
			name:      "lookahead Play error",
			lookahead: true,
			codec:     frameCodec{},
			player:    &failingNthPlayer{failAll: true, err: errors.New("session closed")},
			wantCause: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := voiceevent.NewBus()
			var faCount atomic.Int32
			unsub := voiceevent.On(bus, func(voiceevent.FirstAudio) { faCount.Add(1) })
			defer unsub()

			pump := newPump(tc.player, tc.codec, nil, bus)
			defer pump.Close()

			tee := NewTeeSynthesizer(oneChunkSynth{}, pump, bus)
			ctx := voiceevent.WithTurnID(context.Background(), "T761")
			if tc.lookahead {
				ctx = voiceevent.WithPlaybackLookahead(voiceevent.WithLookaheadKey(ctx, "T761#1"))
			}

			ch, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "Unheard."})
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			if tc.lookahead {
				pump.ReleaseLookahead("T761#1")
			}

			var termErr error
			for c := range ch {
				if c.Err != nil {
					termErr = c.Err
				}
			}
			if !errors.Is(termErr, tts.ErrPlaybackFailed) {
				t.Fatalf("terminal chunk Err = %v, want errors.Is tts.ErrPlaybackFailed", termErr)
			}
			if tc.wantCause != nil && !errors.Is(termErr, tc.wantCause) {
				t.Fatalf("terminal chunk Err = %v, want wrapped %v", termErr, tc.wantCause)
			}
			if got := faCount.Load(); got != 0 {
				t.Fatalf("FirstAudio count = %d, want 0 (chunks never reached the wire)", got)
			}
		})
	}
}

func TestTeePump_CancelledCtxStaysSilentOnCodecError(t *testing.T) {
	bus := voiceevent.NewBus()
	pump := newPump(senderPlayer{}, &failingNthCodec{failAll: true, err: ErrCodecUnavailable}, nil, bus)
	defer pump.Close()

	tee := NewTeeSynthesizer(oneChunkSynth{}, pump, bus)
	ctx, cancel := context.WithCancel(voiceevent.WithTurnID(context.Background(), "T761-cut"))
	cancel()

	ch, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "Barged."})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	for c := range ch {
		if c.Err != nil {
			t.Fatalf("cancelled sentence emitted chunk Err = %v, want silent cut", c.Err)
		}
	}
}

func TestTeePump_CloseDrainReportsErrPlaybackFailed(t *testing.T) {
	bus := voiceevent.NewBus()
	pump := newPump(senderPlayer{}, frameCodec{}, nil, bus)
	tee := NewTeeSynthesizer(oneChunkSynth{}, pump, bus)

	// Hold a look-ahead sentence with a live ctx, then Close the pump.
	ctx := voiceevent.WithTurnID(context.Background(), "T761-close")
	ctx = voiceevent.WithPlaybackLookahead(voiceevent.WithLookaheadKey(ctx, "T761-close#1"))
	ch, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "Held."})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Give the tee a moment to prime the lane before Close drains it.
	time.Sleep(10 * time.Millisecond)
	pump.Close()

	var termErr error
	for c := range ch {
		if c.Err != nil {
			termErr = c.Err
		}
	}
	if !errors.Is(termErr, tts.ErrPlaybackFailed) {
		t.Fatalf("Close-drained live-ctx sentence Err = %v, want errors.Is tts.ErrPlaybackFailed", termErr)
	}
}

// TestTeePump_PlaybackErrorNotPairedWithNext pins #761 end-to-end across the
// tee/pump seam, orchestrator turn state, Agent commit hook (OnDelivered), and
// Transcript Relay (Line): when either codec.PlaybackSource or Play fails on
// sentence 1 (ordinary), 2 (held look-ahead mid), or 3 (held look-ahead tail),
// no phantom FirstAudio fires, TTSStreamFailed lands between the failed
// sentence's TTSInvoked and the next sentence's (or TurnEnded), Agent history
// and Relay Line agree that the failed sentence was not spoken, and the turn
// ends TurnEndTTSError. (The Chunker counterpart is pinned in
// internal/transcript.TestChunker_PlaybackFailedDropsUnheardSentence because
// Chunker's process-lifetime writer queue trips goleak in this package.)
func TestTeePump_PlaybackErrorNotPairedWithNext(t *testing.T) {
	sentences := []string{"One.", "Two.", "Three."}
	failedName := voiceevent.TTSStreamFailed{}.EventName()
	endedName := voiceevent.TurnEnded{}.EventName()
	faName := voiceevent.FirstAudio{}.EventName()
	agentID := uuid.NewString()

	modes := []string{"codec", "play"}
	for _, mode := range modes {
		for pos, dropped := range sentences {
			t.Run(mode+"/"+dropped, func(t *testing.T) {
				var heard []string
				for _, s := range sentences {
					if s != dropped {
						heard = append(heard, s)
					}
				}
				wantLine := strings.Join(heard, " ")

				bus := voiceevent.NewBus()
				proc := voiceevent.NewBus()
				sid := uuid.New()
				unfwd := voiceevent.Forward(bus, proc, sid.String())
				defer unfwd()

				relay := transcript.NewRelay(proc, oneSession{id: sid}, nil, nil)

				var codec Codec = frameCodec{}
				var player sessionPlayer = senderPlayer{}
				if mode == "codec" {
					codec = &failingNthCodec{failAt: pos + 1, err: ErrCodecUnavailable}
				} else {
					player = &failingNthPlayer{failAt: pos + 1, err: errors.New("play failed")}
				}
				pump := newPump(player, codec, nil, bus)
				defer pump.Close()

				ttsStage := orchestrator.NewTTS(bus, NewTeeSynthesizer(oneChunkSynth{}, pump, bus))

				var histMu sync.Mutex
				var committed []string
				reply := func(_ context.Context, _ voiceevent.AddressRouted, dispatch func(orchestrator.Reply) error) error {
					for _, s := range sentences {
						sent := s
						err := dispatch(orchestrator.Reply{
							Sentence: sent,
							OnDelivered: func() {
								histMu.Lock()
								committed = append(committed, sent)
								histMu.Unlock()
							},
						})
						if orchestrator.OutcomeOf(err) == orchestrator.SentenceCut {
							return err
						}
					}
					return nil
				}

				conv, err := orchestrator.NewConversation(bus,
					orchestrator.NewVAD(bus, silentVAD{}),
					orchestrator.NewSTT(bus, stubRecognizer{}),
					ttsStage,
					orchestrator.WithReply(orchestrator.ReplyStrategy{Stream: reply}),
					orchestrator.WithBargeIn(orchestrator.Barge{Confirm: time.Second, Lookahead: pump}),
				)
				if err != nil {
					t.Fatalf("NewConversation: %v", err)
				}

				var logMu sync.Mutex
				var seen []string
				unlog := bus.Subscribe(func(e voiceevent.Event) {
					switch ev := e.(type) {
					case voiceevent.TTSInvoked:
						logMu.Lock()
						seen = append(seen, "invoked:"+ev.Sentence)
						logMu.Unlock()
					case voiceevent.FirstAudio, voiceevent.TurnEnded, voiceevent.TTSStreamFailed:
						logMu.Lock()
						seen = append(seen, e.EventName())
						logMu.Unlock()
					}
				})
				defer unlog()
				snapshot := func() []string { logMu.Lock(); defer logMu.Unlock(); return append([]string(nil), seen...) }

				ended := make(chan voiceevent.TurnEnded, 4)
				unsub := voiceevent.On(bus, func(e voiceevent.TurnEnded) { ended <- e })
				defer unsub()
				unreg := conv.Register(t.Context())
				defer unreg()

				bus.Publish(voiceevent.AddressRouted{
					TurnID: "t1",
					Text:   "Bart?",
					Target: voiceevent.AddressTarget{AgentID: agentID, AgentRole: "character", Name: "Bart"},
				})

				select {
				case e := <-ended:
					if e.Reason != voiceevent.TurnEndTTSError {
						t.Fatalf("terminal = %q, want %q; events: %v", e.Reason, voiceevent.TurnEndTTSError, snapshot())
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("reply never ended; events: %v", snapshot())
				}

				// Wait for the two heard sentences' FirstAudio events.
				for deadline := time.Now().Add(2 * time.Second); ; {
					n := 0
					for _, ev := range snapshot() {
						if ev == faName {
							n++
						}
					}
					if n == len(heard) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("FirstAudio count = %d, want %d; events: %v", n, len(heard), snapshot())
					}
					time.Sleep(time.Millisecond)
				}

				trace := snapshot()
				failed, at := 0, -1
				for j, ev := range trace {
					if ev == failedName {
						failed++
						at = j
					}
				}
				if failed != 1 {
					t.Fatalf("TTSStreamFailed count = %d, want 1; events: %v", failed, trace)
				}
				inv := -1
				for j, ev := range trace {
					if ev == "invoked:"+dropped {
						inv = j
					}
				}
				next := endedName
				if pos+1 < len(sentences) {
					next = "invoked:" + sentences[pos+1]
				}
				nxt := -1
				for j := inv + 1; j < len(trace); j++ {
					if trace[j] == next {
						nxt = j
						break
					}
				}
				if inv < 0 || nxt < 0 || at <= inv || at >= nxt {
					t.Fatalf("TTSStreamFailed at %d, want between invoked:%s (%d) and %s (%d); events: %v", at, dropped, inv, next, nxt, trace)
				}

				// Agent history agrees.
				histMu.Lock()
				gotHist := strings.Join(committed, " ")
				histMu.Unlock()
				if gotHist != wantLine {
					t.Fatalf("Agent history = %q, want %q; events: %v", gotHist, wantLine, trace)
				}

				// Transcript Line (Relay) agrees.
				var got transcript.View
				for deadline := time.Now().Add(2 * time.Second); ; {
					got = relay.View(sid.String())
					if len(got.Lines) == 1 && got.Lines[0].Text == wantLine || time.Now().After(deadline) {
						break
					}
					time.Sleep(time.Millisecond)
				}
				if len(got.Lines) != 1 || got.Lines[0].Text != wantLine {
					t.Fatalf("relay line = %+v, want %q; events: %v", got.Lines, wantLine, trace)
				}
			})
		}
	}
}

// multiChunkSynth emits n chunks on an unbuffered channel so any early consumer
// exit that fails to drain play deadlocks TeeSynthesizer's forward goroutine on
// play <- chunk under a live ctx.
type multiChunkSynth struct{ n int }

func (m multiChunkSynth) Synthesize(ctx context.Context, _ tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	ch := make(chan tts.AudioChunk)
	go func() {
		defer close(ch)
		for range m.n {
			select {
			case ch <- tts.AudioChunk{}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}
func (multiChunkSynth) AudioMarkupPrompt(tts.Voice) string { return "" }

// earlyExitPlayer pulls pullN frames from src and then either finishes pb with
// finishErr or leaves pb running until externally stopped (when blockAfterPull
// is true).
type earlyExitPlayer struct {
	pullN          int
	finishErr      error
	blockAfterPull bool
	pulled         chan struct{}
	started        chan *fakePlayback
}

func (p *earlyExitPlayer) Play(ctx context.Context, src gxvoice.Source) (playback, error) {
	pb := &fakePlayback{done: make(chan struct{})}
	if p.started != nil {
		p.started <- pb
	}
	go func() {
		for range p.pullN {
			if _, err := src.NextFrame(ctx); err != nil {
				pb.finish(err)
				return
			}
		}
		if p.pulled != nil {
			close(p.pulled)
		}
		if p.blockAfterPull {
			<-pb.Done()
			return
		}
		pb.finish(p.finishErr)
	}()
	return pb, nil
}

// TestTeePump_MultiChunkEarlyExitDrainsWithoutDeadlock is the regression test
// for the multi-chunk TeeSynthesizer deadlock when playback exits early
// (encode/playback error, Session.Close pb.Stop, or PlaybackPump.Close) under a
// live caller ctx.
func TestTeePump_MultiChunkEarlyExitDrainsWithoutDeadlock(t *testing.T) {
	t.Run("mid-playback error", func(t *testing.T) {
		wantErr := errors.New("opus encode failed")
		player := &earlyExitPlayer{pullN: 1, finishErr: wantErr}
		pump := newPump(player, frameCodec{}, nil, nil)
		defer pump.Close()

		tee := NewTeeSynthesizer(multiChunkSynth{n: 5}, pump, nil)
		ch, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "Multi chunk error."})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			var termErr error
			for c := range ch {
				if c.Err != nil {
					termErr = c.Err
				}
			}
			done <- termErr
		}()

		select {
		case termErr := <-done:
			if !errors.Is(termErr, tts.ErrPlaybackFailed) || !errors.Is(termErr, wantErr) {
				t.Fatalf("terminal err = %v, want wrapped tts.ErrPlaybackFailed and %v", termErr, wantErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("TeeSynthesizer deadlocked on multi-chunk mid-playback error")
		}
	})

	t.Run("session stop under live ctx", func(t *testing.T) {
		player := &earlyExitPlayer{
			pullN:          1,
			blockAfterPull: true,
			pulled:         make(chan struct{}),
			started:        make(chan *fakePlayback, 1),
		}
		pump := newPump(player, frameCodec{}, nil, nil)
		defer pump.Close()

		tee := NewTeeSynthesizer(multiChunkSynth{n: 5}, pump, nil)
		ch, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "Session closed mid-flight."})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			var termErr error
			for c := range ch {
				if c.Err != nil {
					termErr = c.Err
				}
			}
			done <- termErr
		}()

		pb := <-player.started
		<-player.pulled
		pb.Stop() // simulates Session.Close() interrupting active playback

		select {
		case termErr := <-done:
			if !errors.Is(termErr, tts.ErrPlaybackFailed) {
				t.Fatalf("terminal err = %v, want errors.Is tts.ErrPlaybackFailed", termErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("TeeSynthesizer deadlocked when pb.Stop() fired mid-sentence")
		}
	})

	t.Run("pump close under live ctx", func(t *testing.T) {
		player := &earlyExitPlayer{
			pullN:          1,
			blockAfterPull: true,
			pulled:         make(chan struct{}),
			started:        make(chan *fakePlayback, 1),
		}
		pump := newPump(player, frameCodec{}, nil, nil)

		tee := NewTeeSynthesizer(multiChunkSynth{n: 5}, pump, nil)
		ch, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "Pump closed mid-flight."})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			var termErr error
			for c := range ch {
				if c.Err != nil {
					termErr = c.Err
				}
			}
			done <- termErr
		}()

		<-player.started
		<-player.pulled
		pump.Close()

		select {
		case termErr := <-done:
			if !errors.Is(termErr, tts.ErrPlaybackFailed) {
				t.Fatalf("terminal err = %v, want errors.Is tts.ErrPlaybackFailed", termErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("TeeSynthesizer deadlocked when PlaybackPump.Close() fired mid-sentence")
		}
	})
}

// TestTeePump_InFlightKilledByCloseReportsErrPlaybackFailed pins that an
// in-flight sentence killed before its first frame (e.g. DAVE-gated) by
// PlaybackPump.Close or Session.Close (pb.Stop) under a live job.ctx reports
// tts.ErrPlaybackFailed — never nil — while a cancelled job.ctx (barge-in)
// stays a silent cut.
func TestTeePump_InFlightKilledByCloseReportsErrPlaybackFailed(t *testing.T) {
	t.Run("pump close before first frame", func(t *testing.T) {
		p := newFakePlayer()
		pump := newPump(p, fakeCodec{}, nil, nil)
		tee := NewTeeSynthesizer(oneChunkSynth{}, pump, nil)

		ch, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "DAVE gated."})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			var termErr error
			for c := range ch {
				if c.Err != nil {
					termErr = c.Err
				}
			}
			done <- termErr
		}()

		p.waitPlay(t)
		pump.Close()

		select {
		case termErr := <-done:
			if !errors.Is(termErr, tts.ErrPlaybackFailed) {
				t.Fatalf("terminal err = %v, want errors.Is tts.ErrPlaybackFailed", termErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ch to close after pump.Close")
		}
	})

	t.Run("session stop before first frame", func(t *testing.T) {
		p := newFakePlayer()
		pump := newPump(p, fakeCodec{}, nil, nil)
		defer pump.Close()
		tee := NewTeeSynthesizer(oneChunkSynth{}, pump, nil)

		ch, err := tee.Synthesize(context.Background(), tts.SynthesizeRequest{Sentence: "Session stopped."})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			var termErr error
			for c := range ch {
				if c.Err != nil {
					termErr = c.Err
				}
			}
			done <- termErr
		}()

		pb := p.waitPlay(t)
		pb.Stop()

		select {
		case termErr := <-done:
			if !errors.Is(termErr, tts.ErrPlaybackFailed) {
				t.Fatalf("terminal err = %v, want errors.Is tts.ErrPlaybackFailed", termErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ch to close after pb.Stop")
		}
	})

	t.Run("barge-in cancelled job ctx stays silent", func(t *testing.T) {
		p := newFakePlayer()
		pump := newPump(p, fakeCodec{}, nil, nil)
		defer pump.Close()
		tee := NewTeeSynthesizer(oneChunkSynth{}, pump, nil)

		ctx, cancel := context.WithCancel(context.Background())
		ch, err := tee.Synthesize(ctx, tts.SynthesizeRequest{Sentence: "Barged mid-flight."})
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			var termErr error
			for c := range ch {
				if c.Err != nil {
					termErr = c.Err
				}
			}
			done <- termErr
		}()

		p.waitPlay(t)
		cancel()

		select {
		case termErr := <-done:
			if termErr != nil {
				t.Fatalf("barge-in terminal err = %v, want nil (silent cut)", termErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for ch to close after ctx cancel")
		}
	})
}

// TestPlaybackPump_PrimeAfterCloseDrainsAndReportsErr pins the prime() vs
// Close() race fix: if prime() acquires laneMu after Close() has already closed
// stop and swept the lane, it must report playbackClosedErr(), drain chunks,
// and never park the job in laneJob.
func TestPlaybackPump_PrimeAfterCloseDrainsAndReportsErr(t *testing.T) {
	p := newFakePlayer()
	pump := newPump(p, fakeCodec{}, nil, nil)
	pump.Close()

	chunks := make(chan tts.AudioChunk)
	reported := make(chan error, 1)
	pump.prime(playJob{
		ctx:    context.Background(),
		chunks: chunks,
		report: func(err error) { reported <- err },
	}, "T-late#1")

	select {
	case err := <-reported:
		if !errors.Is(err, tts.ErrPlaybackFailed) {
			t.Fatalf("reported err = %v, want errors.Is tts.ErrPlaybackFailed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("prime after Close did not report error")
	}

	sent := make(chan struct{})
	go func() {
		chunks <- tts.AudioChunk{}
		close(chunks)
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("prime after Close did not drain chunks")
	}

	pump.laneMu.Lock()
	held := pump.laneJob
	pump.laneMu.Unlock()
	if held != nil {
		t.Fatal("prime after Close left a job parked in laneJob")
	}
}
