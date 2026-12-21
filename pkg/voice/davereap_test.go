package voice

import (
	"context"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
)

// fakeDaveSession is a controllable godave.Session for the reap-wrapper tests.
// Only the methods the wrapper and disgo's audio goroutines touch are
// implemented; the embedded nil interface panics loudly on anything else.
type fakeDaveSession struct {
	godave.Session
	ready  atomic.Bool
	closed atomic.Bool
}

func (f *fakeDaveSession) Ready() bool { return f.ready.Load() }
func (f *fakeDaveSession) Close() error {
	f.closed.Store(true)
	return nil
}

// holdingDaveSession adds dave-go's ShouldHoldFrames surface: hold=true models
// a live pending handshake (protocol ≥ 1, no epoch yet), hold=false with
// ready=false models a channel that will never have E2EE (protocol version 0).
type holdingDaveSession struct {
	fakeDaveSession
	hold atomic.Bool
}

func (f *holdingDaveSession) ShouldHoldFrames() bool { return f.hold.Load() }

func wrap(t *testing.T, inner godave.Session) godave.Session {
	t.Helper()
	create := WrapDaveSessionCreate(func(*slog.Logger, godave.UserID, godave.Callbacks) godave.Session {
		return inner
	})
	return create(slog.New(slog.DiscardHandler), godave.UserID("1"), nil)
}

// The wrapper's three-way Ready answer, against a dave-go-shaped inner session
// (has ShouldHoldFrames): a pending handshake holds, a never-E2EE channel and a
// closed session both report ready so disgo's audio goroutines reach their
// terminal I/O.
func TestReapableDaveSessionReady(t *testing.T) {
	t.Parallel()

	inner := &holdingDaveSession{}
	inner.hold.Store(true) // handshake pending: protocol ≥ 1, no epoch yet
	s := wrap(t, inner)

	if s.Ready() {
		t.Fatal("Ready() = true during a live pending handshake; frames must be held")
	}

	// The channel downgrades to protocol version 0: E2EE will never establish,
	// dave-go's own Ready stays false forever — the wrapper must report ready
	// so audio flows in passthrough instead of busy-waiting on a phantom epoch.
	inner.hold.Store(false)
	if !s.Ready() {
		t.Fatal("Ready() = false on a never-E2EE (protocol v0) channel; audio goroutines would spin forever")
	}

	// Epoch established: plain delegation.
	inner.hold.Store(true)
	inner.ready.Store(true)
	if !s.Ready() {
		t.Fatal("Ready() = false with an active inner epoch")
	}

	// Closed while mid-handshake (the <5s Voice Session shape, #586): Ready
	// must flip true so the receiver's next poll reaches ReadPacket and reaps
	// itself on net.ErrClosed.
	inner.ready.Store(false)
	if err := s.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
	if !s.Ready() {
		t.Fatal("Ready() = false after Close; the audio goroutines can never observe teardown")
	}
	if !inner.closed.Load() {
		t.Fatal("Close was not delegated to the inner session")
	}
}

// An inner session without ShouldHoldFrames (not dave-go) keeps conservative
// delegation while open, and still reaps after Close.
func TestReapableDaveSessionReadyWithoutFrameHolder(t *testing.T) {
	t.Parallel()

	inner := &fakeDaveSession{}
	s := wrap(t, inner)
	if s.Ready() {
		t.Fatal("Ready() = true while the inner session reports not ready")
	}
	_ = s.Close()
	if !s.Ready() {
		t.Fatal("Ready() = false after Close")
	}
}

// fakeUDPConn implements disgo's voice.UDPConn: reads block until Close, then
// every read/write reports net.ErrClosed — the shape of a torn-down transport.
type fakeUDPConn struct {
	closed  atomic.Bool
	closeCh chan struct{}
}

func newFakeUDPConn() *fakeUDPConn { return &fakeUDPConn{closeCh: make(chan struct{})} }

func (u *fakeUDPConn) LocalAddr() net.Addr                             { return nil }
func (u *fakeUDPConn) RemoteAddr() net.Addr                            { return nil }
func (u *fakeUDPConn) SetSecretKey(voice.EncryptionMode, []byte) error { return nil }
func (u *fakeUDPConn) SetDeadline(time.Time) error                     { return nil }
func (u *fakeUDPConn) SetReadDeadline(time.Time) error                 { return nil }
func (u *fakeUDPConn) SetWriteDeadline(time.Time) error                { return nil }
func (u *fakeUDPConn) Open(context.Context, string, int, uint32) (string, int, error) {
	return "", 0, nil
}
func (u *fakeUDPConn) Close() error {
	if u.closed.CompareAndSwap(false, true) {
		close(u.closeCh)
	}
	return nil
}
func (u *fakeUDPConn) Read([]byte) (int, error) {
	<-u.closeCh
	return 0, net.ErrClosed
}
func (u *fakeUDPConn) ReadPacket() (*voice.Packet, error) {
	if u.closed.Load() {
		return nil, net.ErrClosed
	}
	<-u.closeCh
	return nil, net.ErrClosed
}
func (u *fakeUDPConn) Write([]byte) (int, error) {
	if u.closed.Load() {
		return 0, net.ErrClosed
	}
	return 0, nil
}

// closeSignal signals the receiver goroutine's own exit: disgo's audio
// receiver calls its OpusFrameReceiver's Close as it shuts down.
type closeSignal struct {
	closed chan struct{}
	once   atomic.Bool
}

func (r *closeSignal) ReceiveOpusFrame(snowflake.ID, *voice.Packet) error { return nil }
func (r *closeSignal) CleanupUser(snowflake.ID)                           {}
func (r *closeSignal) Close() {
	if r.once.CompareAndSwap(false, true) {
		close(r.closed)
	}
}

// The #586 regression: a Voice Session that ends while its DAVE session never
// became ready must not leave disgo's audio goroutines behind. This drives
// disgo's REAL connImpl (with its real audio receiver + sender) against the
// wrapped DAVE session and an E2EE voice gateway (DaveProtocolVersion == 1),
// verifies the goroutines hold while DAVE is unready, and then asserts that
// conn.Close cleanly closes the sink, stops both goroutines, and returns DAVE
// poll activity to zero.
func TestAudioGoroutinesQuiesceAfterUnreadyTeardown(t *testing.T) {
	t.Parallel()

	inner := &holdingDaveSession{}
	inner.hold.Store(true) // mid-handshake for the whole (short) session: never ready
	var daveCalls atomic.Int64
	wrappedCreate := WrapDaveSessionCreate(func(*slog.Logger, godave.UserID, godave.Callbacks) godave.Session {
		return &countingDaveSession{Session: inner, calls: &daveCalls}
	})

	gw := &fakeVoiceGateway{ssrc: 42}
	gw.daveProtoVer.Store(1) // E2EE channel: gates audio on DAVE().Ready()
	udp := newFakeUDPConn()

	conn := voice.NewConn(1, 2,
		func(context.Context, snowflake.ID, *snowflake.ID, bool, bool) error { return nil },
		func() {},
		voice.WithConnLogger(slog.New(slog.DiscardHandler)),
		voice.WithConnGatewayCreateFunc(func(godave.Session, voice.EventHandlerFunc, voice.CloseHandlerFunc, ...voice.GatewayConfigOpt) voice.Gateway {
			return gw
		}),
		voice.WithUDPConnCreateFunc(func(godave.Session, voice.SsrcLookupFunc, ...voice.UDPConnConfigOpt) voice.UDPConn {
			return udp
		}),
		voice.WithConnDaveSessionCreateFunc(wrappedCreate),
	)

	sink := &closeSignal{closed: make(chan struct{})}
	conn.SetOpusFrameReceiver(sink)

	provider := &switchingProvider{}
	conn.SetOpusFrameProvider(provider)

	// Both goroutines are live and polling the DAVE gate. Without this
	// pre-check a broken Open would make the quiescence assertion pass vacuously.
	waitFor(t, "audio goroutines to start polling DAVE.Ready()", func() bool {
		return daveCalls.Load() > 5
	})

	// Session end, in Session.Close's order: conn.Close (which closes audio
	// sender/receiver, gateway, udp, dave, and removeConnFunc) then provider.Close.
	conn.Close(context.Background())
	provider.Close()

	// The receiver must exit and close our sink.
	select {
	case <-sink.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("audio receiver goroutine did not exit after teardown; it is stuck behind the DAVE gate")
	}

	// And the whole loop activity must return to baseline: once both goroutines
	// are gone, DAVE.Ready() is never polled again.
	waitFor(t, "audio goroutine tick activity to stop", func() bool {
		before := daveCalls.Load()
		time.Sleep(150 * time.Millisecond)
		return daveCalls.Load() == before
	})
}

type countingDaveSession struct {
	godave.Session
	calls *atomic.Int64
}

func (c *countingDaveSession) Ready() bool {
	c.calls.Add(1)
	return c.Session.Ready()
}

// waitFor polls cond until true or a 5s deadline, failing the test with what it
// was waiting on. The generous deadline keeps slow CI green; the happy path is
// milliseconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
