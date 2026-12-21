package voice

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
	"go.uber.org/goleak"
)

type captureHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) errorRecords() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []slog.Record
	for _, r := range h.records {
		if r.Level >= slog.LevelError {
			out = append(out, r)
		}
	}
	return out
}

// teardownGateway flips closed when Close is called and returns
// discord.ErrShardNotReady on Send thereafter — matching disgo's gatewayImpl.
type teardownGateway struct {
	closed     atomic.Bool
	failSend   atomic.Bool
	sendErr    error
	sendCalls  atomic.Int64
	sendOnDead atomic.Int64
	onClose    func()
	sentCh     chan struct{}
	sentOnce   sync.Once
}

func newTeardownGateway(sendErr error) *teardownGateway {
	return &teardownGateway{
		sendErr: sendErr,
		sentCh:  make(chan struct{}),
	}
}

func (g *teardownGateway) SSRC() uint32                            { return 42 }
func (g *teardownGateway) Open(context.Context, voice.State) error { return nil }
func (g *teardownGateway) Close() {
	g.closed.Store(true)
	if g.onClose != nil {
		g.onClose()
	}
}
func (g *teardownGateway) CloseWithCode(int, string) { g.Close() }
func (g *teardownGateway) Status() voice.Status {
	if g.closed.Load() {
		return voice.StatusDisconnected
	}
	return voice.StatusReady
}
func (g *teardownGateway) Send(context.Context, voice.Opcode, voice.GatewayMessageData) error {
	g.sendCalls.Add(1)
	g.sentOnce.Do(func() { close(g.sentCh) })
	if g.closed.Load() {
		g.sendOnDead.Add(1)
		return discord.ErrShardNotReady
	}
	if g.failSend.Load() {
		return g.sendErr
	}
	return nil
}
func (g *teardownGateway) Latency() time.Duration   { return 0 }
func (g *teardownGateway) DaveProtocolVersion() int { return 0 }

var _ voice.Gateway = (*teardownGateway)(nil)

// TestGuardedConnClose_StopsSenderBeforeGatewayTeardown verifies #747:
// stopping a guarded connection stops the outbound audio sender BEFORE the
// gateway closes, so clean teardown emits zero ERROR records, zero "failed to
// send audio" records, and never calls Gateway.Send after gateway.Close.
func TestGuardedConnClose_StopsSenderBeforeGatewayTeardown(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	logs := &captureHandler{}
	logger := slog.New(logs)
	gw := newTeardownGateway(discord.ErrShardNotReady)
	fc := newFakePacketConn()
	ticks := make(chan time.Time)
	var rec stateRecorder
	var removed atomic.Int32
	var ku *keepaliveUDPConn

	conn := guardedConnCreate(1, 2, rec.update, func() { removed.Add(1) },
		voice.WithConnLogger(logger),
		voice.WithConnGatewayCreateFunc(func(godave.Session, voice.EventHandlerFunc, voice.CloseHandlerFunc, ...voice.GatewayConfigOpt) voice.Gateway {
			return gw
		}),
		voice.WithUDPConnCreateFunc(func(godave.Session, voice.SsrcLookupFunc, ...voice.UDPConnConfigOpt) voice.UDPConn {
			ku = newTestUDPConn(t, nil, ticks, fc)
			return ku
		}),
	)
	open(t, ku, fc, 42)
	if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
		t.Fatalf("SetSecretKey: %v", err)
	}

	provider := &switchingProvider{}
	conn.SetOpusFrameProvider(provider)

	// Wait until the sender has actively polled and written at least one frame.
	if !eventually(func() bool { return rtpWrites(fc) > 0 }) {
		t.Fatal("sender never wrote any frame before Close")
	}

	conn.Close(context.Background())

	// Give the 20ms cadence time to reveal any surviving sender goroutine.
	time.Sleep(60 * time.Millisecond)

	if got := gw.sendOnDead.Load(); got != 0 {
		t.Fatalf("Gateway.Send called %d time(s) after gateway Close; sender was not stopped first", got)
	}
	if errs := logs.errorRecords(); len(errs) != 0 {
		t.Fatalf("clean Close emitted %d ERROR log record(s): %+v", len(errs), errs)
	}
	if !provider.closed.Load() {
		t.Fatal("Close did not close the opus provider")
	}
}

// TestGuardedConn_LiveSendErrorStillLogsError verifies #747's safety invariant:
// a real send error during a LIVE session (not teardown) MUST still log at
// ERROR with message "failed to send audio" and an "err" attribute so
// observe.NewDisgoFilterHandler still counts glyphoxa_voice_audio_send_errors_total.
func TestGuardedConn_LiveSendErrorStillLogsError(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	logs := &captureHandler{}
	logger := slog.New(logs)
	gw := newTeardownGateway(discord.ErrShardNotReady)
	gw.failSend.Store(true)

	fc := newFakePacketConn()
	ticks := make(chan time.Time)
	var rec stateRecorder
	var removed atomic.Int32
	var ku *keepaliveUDPConn

	conn := guardedConnCreate(1, 2, rec.update, func() { removed.Add(1) },
		voice.WithConnLogger(logger),
		voice.WithConnGatewayCreateFunc(func(godave.Session, voice.EventHandlerFunc, voice.CloseHandlerFunc, ...voice.GatewayConfigOpt) voice.Gateway {
			return gw
		}),
		voice.WithUDPConnCreateFunc(func(godave.Session, voice.SsrcLookupFunc, ...voice.UDPConnConfigOpt) voice.UDPConn {
			ku = newTestUDPConn(t, nil, ticks, fc)
			return ku
		}),
	)
	open(t, ku, fc, 42)
	if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
		t.Fatalf("SetSecretKey: %v", err)
	}

	provider := &switchingProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Non-empty frame triggers SetSpeaking(SpeakingFlagMicrophone) immediately.
	provider.swap(&playSlot{pb: newPlayback(cancel), src: endlessSource{}, ctx: ctx})
	conn.SetOpusFrameProvider(provider)

	if !eventually(func() bool { return len(logs.errorRecords()) > 0 }) {
		t.Fatal("live send error did not emit an ERROR log record")
	}

	conn.Close(context.Background())

	errs := logs.errorRecords()
	found := false
	for _, r := range errs {
		if r.Message != "failed to send audio" {
			continue
		}
		hasErr := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "err" {
				hasErr = true
			}
			return true
		})
		if hasErr {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected ERROR record with msg=%q and attr=err, got %+v", "failed to send audio", errs)
	}
}

// TestTrackedAudioSender_DiscardSuppressesErrorAndStops verifies that when
// disgo tears down a conn internally (setting guard.discarded via removeConnFunc
// without calling guardedConn.Close), subsequent send errors are downgraded to
// Debug and stop the sender without emitting ERROR or leaking goroutines.
func TestTrackedAudioSender_DiscardSuppressesErrorAndStops(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	logs := &captureHandler{}
	g := &connGuard{}
	gw := newTeardownGateway(errors.New("transient"))
	gw.closed.Store(true)
	fc := newFakePacketConn()
	ticks := make(chan time.Time)
	ku := newTestUDPConn(t, nil, ticks, fc)

	fakeConn := &stubSenderConn{gw: gw, udp: ku, dave: godave.NewNoopSession(discardLogger(), "", nil)}
	provider := &switchingProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider.swap(&playSlot{pb: newPlayback(cancel), src: endlessSource{}, ctx: ctx})

	// Simulate disgo's internal discard before the sender hits SetSpeaking.
	g.discarded.Store(true)
	s := newTrackedAudioSender(slog.New(logs), provider, fakeConn, g)
	s.Open()
	defer s.closeAndWait()

	if !eventually(func() bool { return provider.closed.Load() }) {
		t.Fatal("discarded sender did not self-stop and close provider")
	}
	if errs := logs.errorRecords(); len(errs) != 0 {
		t.Fatalf("discarded sender emitted ERROR log(s): %+v", errs)
	}
}

// TestTrackedAudioSender_CloseIdempotentAndBeforeOpen verifies Close never
// panics or deadlocks if called before Open or multiple times.
func TestTrackedAudioSender_CloseIdempotentAndBeforeOpen(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	s := newTrackedAudioSender(nil, &switchingProvider{}, nil, &connGuard{})
	s.Close()
	s.Close()
}

// blockingSource signals entered on its first NextFrame call and then blocks
// until ctx is cancelled, simulating a playbackSource waiting on TTS chunks.
type blockingSource struct {
	entered     chan struct{}
	enteredOnce sync.Once
}

func (b *blockingSource) NextFrame(ctx context.Context) ([]byte, error) {
	b.enteredOnce.Do(func() { close(b.entered) })
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestTrackedAudioSender_DiscardViaCancelSenderClosesProvider verifies that
// disgo's internal discard path (connGuard.discard -> cancelSender -> stopAsync)
// closes the opusProvider, retires any active playback, runs provider.onClose,
// and stops the sender goroutine without leaking.
func TestTrackedAudioSender_DiscardViaCancelSenderClosesProvider(t *testing.T) {
	t.Run("discard via connGuard cancelSender closes provider", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

		g := &connGuard{}
		gw := newTeardownGateway(nil)
		fc := newFakePacketConn()
		ticks := make(chan time.Time)
		ku := newTestUDPConn(t, nil, ticks, fc)
		open(t, ku, fc, 42)
		if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
			t.Fatalf("SetSecretKey: %v", err)
		}
		defer ku.terminate()

		var onCloseCalled atomic.Bool
		provider := &switchingProvider{onClose: func() { onCloseCalled.Store(true) }}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pb := newPlayback(cancel)
		provider.swap(&playSlot{pb: pb, src: endlessSource{}, ctx: ctx})

		fakeConn := &stubSenderConn{gw: gw, udp: ku, dave: godave.NewNoopSession(discardLogger(), "", nil)}
		s := g.newAudioSender(discardLogger(), provider, fakeConn).(*trackedAudioSender)
		s.Open()

		// Wait until sender is actively polling/writing, then trigger discard
		// the same way disgo's connImpl.Close -> removeConnFunc does.
		if !eventually(func() bool { return rtpWrites(fc) > 0 }) {
			t.Fatal("sender never wrote any frame before discard")
		}
		discard := g.discard(func() {})
		discard()

		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
			t.Fatal("sender goroutine did not exit after discard")
		}
		if !provider.closed.Load() {
			t.Fatal("discard via cancelSender/stopAsync did not close opusProvider")
		}
		if !onCloseCalled.Load() {
			t.Fatal("provider.onClose did not run on discard")
		}
		select {
		case <-pb.Done():
			if !errors.Is(pb.Err(), ErrInterrupted) {
				t.Fatalf("pb.Err() = %v, want ErrInterrupted", pb.Err())
			}
		default:
			t.Fatal("active playback was not retired on discard")
		}
	})

	t.Run("open defer closes provider on ctx cancel alone", func(t *testing.T) {
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

		g := &connGuard{}
		gw := newTeardownGateway(nil)
		fc := newFakePacketConn()
		ticks := make(chan time.Time)
		ku := newTestUDPConn(t, nil, ticks, fc)
		open(t, ku, fc, 42)
		if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
			t.Fatalf("SetSecretKey: %v", err)
		}
		defer ku.terminate()

		provider := &switchingProvider{}
		fakeConn := &stubSenderConn{gw: gw, udp: ku, dave: godave.NewNoopSession(discardLogger(), "", nil)}
		s := newTrackedAudioSender(discardLogger(), provider, fakeConn, g)
		s.Open()
		if !eventually(func() bool { return rtpWrites(fc) > 0 }) {
			t.Fatal("sender never wrote any frame")
		}
		// Cancel s.ctx directly so open() exits via <-s.ctx.Done() / s.ctx.Err() != nil.
		s.cancel()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
			t.Fatal("sender goroutine did not exit after cancel")
		}
		if !provider.closed.Load() {
			t.Fatal("open() exit did not close opusProvider before closing s.done")
		}
	})
}

// TestTrackedAudioSender_CloseUnblocksBlockedProvideOpusFrame verifies that
// Close() closes opusProvider before waiting on <-s.done, so a voice kick
// (HandleVoiceStateUpdate holding stateMu) cannot stall while open() is blocked
// inside ProvideOpusFrame() waiting for TTS chunks.
func TestTrackedAudioSender_CloseUnblocksBlockedProvideOpusFrame(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	g := &connGuard{}
	gw := newTeardownGateway(nil)
	fc := newFakePacketConn()
	ticks := make(chan time.Time)
	ku := newTestUDPConn(t, nil, ticks, fc)
	defer ku.terminate()

	src := &blockingSource{entered: make(chan struct{})}
	provider := &switchingProvider{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pb := newPlayback(cancel)
	provider.swap(&playSlot{pb: pb, src: src, ctx: ctx})

	fakeConn := &stubSenderConn{gw: gw, udp: ku, dave: godave.NewNoopSession(discardLogger(), "", nil)}
	s := newTrackedAudioSender(discardLogger(), provider, fakeConn, g)
	s.Open()

	select {
	case <-src.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("sender never entered ProvideOpusFrame")
	}

	closed := make(chan struct{})
	go func() {
		s.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() stalled while ProvideOpusFrame() was blocked")
	}
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("sender goroutine did not exit after Close() unblocked ProvideOpusFrame")
	}
	if !provider.closed.Load() {
		t.Fatal("Close() did not close opusProvider")
	}
	select {
	case <-pb.Done():
		if !errors.Is(pb.Err(), ErrInterrupted) {
			t.Fatalf("pb.Err() = %v, want ErrInterrupted", pb.Err())
		}
	default:
		t.Fatal("active playback was not retired by Close()")
	}
}

type stubSenderConn struct {
	voice.Conn
	gw   voice.Gateway
	udp  voice.UDPConn
	dave godave.Session
}

func (c *stubSenderConn) Gateway() voice.Gateway           { return c.gw }
func (c *stubSenderConn) UDP() voice.UDPConn               { return c.udp }
func (c *stubSenderConn) DAVE() godave.Session             { return c.dave }
func (c *stubSenderConn) GuildID() snowflake.ID            { return 1 }
func (c *stubSenderConn) ChannelID() *snowflake.ID         { return nil }
func (c *stubSenderConn) UserIDBySSRC(uint32) snowflake.ID { return 0 }
func (c *stubSenderConn) SetSpeaking(ctx context.Context, flags voice.SpeakingFlags) error {
	return c.gw.Send(ctx, voice.OpcodeSpeaking, voice.GatewayMessageDataSpeaking{
		SSRC:     c.gw.SSRC(),
		Speaking: flags,
	})
}
