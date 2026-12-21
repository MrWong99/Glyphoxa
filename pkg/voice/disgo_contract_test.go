package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	botgateway "github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/httpserver"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/sharding"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
	"go.uber.org/goleak"
)

// These contract tests pin every assumption pkg/voice makes about
// github.com/disgoorg/disgo's voice and bot client lifecycles under -race and
// goleak (#823). On any future disgo bump, run:
//
//	CGO_ENABLED=1 go test -race -count=1 -run TestDisgoContract ./pkg/voice
//
// to verify our transport, conn guard, audio sender, and CloseClient invariants
// against the real disgo voice.NewConn / voice.NewManager implementations.

// contractVoiceGateway is a controllable disgo voice.Gateway for contract tests.
type contractVoiceGateway struct {
	ssrc         atomic.Uint32
	status       atomic.Int32
	daveProtoVer atomic.Int32
	sendDelay    time.Duration
	speakingSent atomic.Int32
	lastSpeaking atomic.Uint32
}

func newContractVoiceGateway(ssrc uint32, daveProtoVer int) *contractVoiceGateway {
	g := &contractVoiceGateway{}
	g.ssrc.Store(ssrc)
	g.status.Store(int32(voice.StatusReady))
	g.daveProtoVer.Store(int32(daveProtoVer))
	return g
}

func (g *contractVoiceGateway) SSRC() uint32                            { return g.ssrc.Load() }
func (g *contractVoiceGateway) Open(context.Context, voice.State) error { return nil }
func (g *contractVoiceGateway) Close()                                  { g.status.Store(int32(voice.StatusDisconnected)) }
func (g *contractVoiceGateway) CloseWithCode(int, string)               { g.Close() }
func (g *contractVoiceGateway) Status() voice.Status                    { return voice.Status(g.status.Load()) }
func (g *contractVoiceGateway) Latency() time.Duration                  { return 0 }
func (g *contractVoiceGateway) DaveProtocolVersion() int                { return int(g.daveProtoVer.Load()) }
func (g *contractVoiceGateway) Send(ctx context.Context, op voice.Opcode, data voice.GatewayMessageData) error {
	if g.sendDelay > 0 {
		select {
		case <-time.After(g.sendDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if op == voice.OpcodeSpeaking {
		if d, ok := data.(voice.GatewayMessageDataSpeaking); ok {
			g.speakingSent.Add(1)
			g.lastSpeaking.Store(uint32(d.Speaking))
		}
	}
	return nil
}

var _ voice.Gateway = (*contractVoiceGateway)(nil)

// TestDisgoContract_ConnCloseLifecycle pins the permanent teardown sequence of
// disgo's real connImpl behind guardedConnCreate:
//   - Close sends LEAVE (voiceStateUpdateFunc channel=nil) BEFORE removeConnFunc
//   - Close terminates keepaliveUDPConn (refuses future Open, returns net.ErrClosed)
//   - Close stops both audio sender and receiver, closing the inbound stream and provider
//   - Close forgets the gateway's entry in speakingEvents
//   - Any late Close / voiceStateUpdateFunc after discard is fenced
func TestDisgoContract_ConnCloseLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	ticks := make(chan time.Time)
	fc := newFakePacketConn()
	gw := newContractVoiceGateway(42, 0)

	var (
		mu    sync.Mutex
		order []string
	)
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	var ku *keepaliveUDPConn
	conn := guardedConnCreate(1, 2,
		func(_ context.Context, _ snowflake.ID, ch *snowflake.ID, _, _ bool) error {
			if ch == nil {
				record("leave")
			} else {
				record("join")
			}
			return nil
		},
		func() { record("remove") },
		voice.WithConnLogger(discardLogger()),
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
	noteSpeakingEvent(gw, voice.OpcodeSpeaking, 0, voice.GatewayMessageDataSpeaking{
		SSRC:     99,
		Speaking: voice.SpeakingFlagMicrophone,
	})
	if speakingEvents.last(gw).IsZero() {
		t.Fatal("speakingEvents did not record remote speaking before Close")
	}

	provider := &switchingProvider{}
	dispatcher := newInboundDispatcher("1", 16, DiscardMetrics{})
	provider.onClose = dispatcher.Close
	conn.SetOpusFrameProvider(provider)
	conn.SetOpusFrameReceiver(dispatcher)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider.swap(&playSlot{pb: newPlayback(cancel), src: endlessSource{}, ctx: ctx})

	if !eventually(func() bool { return rtpWrites(fc) > 0 }) {
		t.Fatal("sender never wrote an RTP frame before Close")
	}

	conn.Close(context.Background())
	provider.Close()
	dispatcher.Close()

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if len(gotOrder) != 2 || gotOrder[0] != "leave" || gotOrder[1] != "remove" {
		t.Fatalf("teardown order = %v, want [leave remove]", gotOrder)
	}
	if !ku.isTerminated() {
		t.Fatal("keepaliveUDPConn was not terminated by conn.Close")
	}
	if _, _, err := ku.Open(context.Background(), "127.0.0.1", 1234, 42); !errors.Is(err, errTransportTerminated) {
		t.Fatalf("Open after Close = %v, want errTransportTerminated", err)
	}
	if _, err := ku.Write([]byte{1, 2, 3}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Write after Close = %v, want net.ErrClosed", err)
	}
	if _, err := ku.ReadPacket(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("ReadPacket after Close = %v, want net.ErrClosed", err)
	}
	if !speakingEvents.last(gw).IsZero() {
		t.Fatal("speakingEvents entry was not forgotten on discard")
	}

	// Second Close simulates a timed-out recovery goroutine: its LEAVE must be fenced.
	conn.Close(context.Background())
	mu.Lock()
	gotAfter := append([]string(nil), order...)
	mu.Unlock()
	if len(gotAfter) != 2 {
		t.Fatalf("second Close leaked calls after discard: %v", gotAfter)
	}
}

// TestDisgoContract_VoiceKickDiscardsWithoutDeadlock pins the disgo v0.21.0
// stateMu lock-ordering invariant:
//
// In disgo v0.21.0, HandleVoiceStateUpdate(ChannelID == nil) acquires
// connImpl.stateMu and calls closeAudioLocked() -> audioSender.Close() WHILE
// holding stateMu, and connImpl.SetSpeaking ALSO acquires stateMu.
// trackedAudioSender.Close MUST therefore be non-blocking (not wait on s.done),
// otherwise an in-flight SetSpeaking deadlocks AB-BA against HandleVoiceStateUpdate.
func TestDisgoContract_VoiceKickDiscardsWithoutDeadlock(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	for round := range 10 {
		ticks := make(chan time.Time)
		fc := newFakePacketConn()
		gw := newContractVoiceGateway(42, 0)
		gw.sendDelay = 2 * time.Millisecond

		var rec stateRecorder
		var removed atomic.Int32
		var ku *keepaliveUDPConn

		conn := guardedConnCreate(1, 2, rec.update, func() { removed.Add(1) },
			voice.WithConnLogger(discardLogger()),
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
			t.Fatalf("round %d SetSecretKey: %v", round, err)
		}

		provider := &switchingProvider{}
		dispatcher := newInboundDispatcher("1", 16, DiscardMetrics{})
		provider.onClose = dispatcher.Close
		conn.SetOpusFrameProvider(provider)
		conn.SetOpusFrameReceiver(dispatcher)

		ctx, cancel := context.WithCancel(context.Background())
		provider.swap(&playSlot{pb: newPlayback(cancel), src: endlessSource{}, ctx: ctx})

		// Drive concurrent SetSpeaking calls while delivering a voice kick
		// (ChannelID == nil) that acquires connImpl.stateMu and calls
		// audioSender.Close() under that lock.
		kickDone := make(chan struct{})
		speakingStop := make(chan struct{})
		var speakWG sync.WaitGroup
		speakWG.Add(1)
		go func() {
			defer speakWG.Done()
			for {
				select {
				case <-speakingStop:
					return
				default:
					_ = conn.SetSpeaking(context.Background(), voice.SpeakingFlagMicrophone)
				}
			}
		}()

		time.Sleep(5 * time.Millisecond)
		go func() {
			defer close(kickDone)
			conn.HandleVoiceStateUpdate(botgateway.EventVoiceStateUpdate{
				VoiceState: discord.VoiceState{
					GuildID:   1,
					UserID:    2,
					ChannelID: nil,
				},
			})
		}()

		select {
		case <-kickDone:
		case <-time.After(3 * time.Second):
			close(speakingStop)
			cancel()
			t.Fatalf("round %d: HandleVoiceStateUpdate(ChannelID==nil) deadlocked against SetSpeaking", round)
		}
		close(speakingStop)
		speakWG.Wait()
		cancel()

		if removed.Load() != 1 {
			t.Fatalf("round %d: removeConnFunc ran %d times on kick, want 1", round, removed.Load())
		}
		if !ku.isTerminated() {
			t.Fatalf("round %d: transport not terminated on kick", round)
		}
		select {
		case _, ok := <-dispatcher.inbound():
			if ok {
				t.Fatalf("round %d: unexpected inbound frame after kick", round)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: inbound stream did not close after kick", round)
		}
		if !provider.closed.Load() {
			t.Fatalf("round %d: provider not closed after kick", round)
		}
		// Late conn.Close after kick must be fenced (zero LEAVEs).
		conn.Close(context.Background())
		if got := rec.leaves.Load(); got != 0 {
			t.Fatalf("round %d: late Close after kick sent %d LEAVE(s), want 0", round, got)
		}
	}
}

// TestDisgoContract_ChannelMovePreservesAudioWithoutLeave pins disgo v0.21.0's
// channel-move semantics: when the voice gateway disconnects with 4014/4022 and
// udp.Close() pauses the transport while moving channels, audio goroutines stay
// alive (no LEAVE, no removeConnFunc, no inbound close), outbound frames are
// held while DaveProtocolVersion() == -1, and both directions resume seamlessly
// after the new UDP socket opens and SessionDescription arrives.
func TestDisgoContract_ChannelMovePreservesAudioWithoutLeave(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	ticks := make(chan time.Time)
	fc1, fc2 := newFakePacketConn(), newFakePacketConn()
	gw := newContractVoiceGateway(42, 0)
	var rec stateRecorder
	var removed atomic.Int32
	var ku *keepaliveUDPConn

	conn := guardedConnCreate(1, 2, rec.update, func() { removed.Add(1) },
		voice.WithConnLogger(discardLogger()),
		voice.WithConnGatewayCreateFunc(func(godave.Session, voice.EventHandlerFunc, voice.CloseHandlerFunc, ...voice.GatewayConfigOpt) voice.Gateway {
			return gw
		}),
		voice.WithUDPConnCreateFunc(func(godave.Session, voice.SsrcLookupFunc, ...voice.UDPConnConfigOpt) voice.UDPConn {
			ku = newTestUDPConn(t, nil, ticks, fc1, fc2)
			return ku
		}),
	)

	open(t, ku, fc1, 42)
	if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
		t.Fatalf("SetSecretKey: %v", err)
	}

	provider := &switchingProvider{}
	dispatcher := newInboundDispatcher("1", 16, DiscardMetrics{})
	provider.onClose = dispatcher.Close
	conn.SetOpusFrameProvider(provider)
	conn.SetOpusFrameReceiver(dispatcher)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	provider.swap(&playSlot{pb: newPlayback(cancel), src: endlessSource{}, ctx: ctx})

	if !eventually(func() bool { return rtpWrites(fc1) > 0 }) {
		t.Fatal("before move: sender wrote no audio")
	}
	speakingBefore := gw.speakingSent.Load()

	// Channel move begins: gateway disconnects, DAVE protocol version resets to
	// -1 (awaiting new SessionDescription), UDP transport pauses.
	gw.status.Store(int32(voice.StatusDisconnected))
	gw.daveProtoVer.Store(-1)
	if err := ku.Close(); err != nil {
		t.Fatalf("pause UDP on move: %v", err)
	}
	time.Sleep(60 * time.Millisecond)

	if removed.Load() != 0 {
		t.Fatalf("channel move invoked removeConnFunc (%d times)", removed.Load())
	}
	if rec.leaves.Load() != 0 {
		t.Fatalf("channel move sent %d LEAVE(s)", rec.leaves.Load())
	}
	if provider.closed.Load() {
		t.Fatal("channel move closed the opus provider")
	}

	// New voice server connects: UDP re-opens with new SSRC, key arrives,
	// gateway transitions back to StatusReady with DaveProtocolVersion == 0.
	gw.ssrc.Store(99)
	open(t, ku, fc2, 99)
	if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
		t.Fatalf("SetSecretKey after move: %v", err)
	}
	// While DaveProtocolVersion is still -1, writes must be held (no plaintext leak).
	gw.status.Store(int32(voice.StatusReady))
	time.Sleep(50 * time.Millisecond)
	if got := rtpWrites(fc2); got != 0 {
		t.Fatalf("outbound RTP leaked while DaveProtocolVersion == -1 (%d writes)", got)
	}

	// SessionDescription arrives: audio resumes on fc2 with SSRC 99 and a fresh Speaking announcement.
	gw.daveProtoVer.Store(0)
	if !eventually(func() bool { return rtpWrites(fc2) > 0 }) {
		t.Fatal("after move: sender never resumed writing on new socket")
	}
	if got := gw.speakingSent.Load(); got <= speakingBefore {
		t.Fatalf("after move: sender did not re-announce Speaking (before=%d after=%d)", speakingBefore, got)
	}
	sent := lastRTPWrite(fc2)
	if ssrc := binary.BigEndian.Uint32(sent[8:12]); ssrc != 99 {
		t.Fatalf("after move: outbound SSRC = %d, want 99", ssrc)
	}

	payload := []byte{0xAA, 0xBB, 0xCC, 0xDD}
	fc2.reads <- sealRTP(t, 7, 1920, 55, payload)
	select {
	case f, ok := <-dispatcher.inbound():
		if !ok {
			t.Fatal("after move: inbound stream closed")
		}
		if !bytes.Equal(f.Opus, payload) {
			t.Fatalf("after move: inbound Opus = %x, want %x", f.Opus, payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("after move: receiver did not deliver inbound packet on new socket")
	}

	conn.Close(context.Background())
	provider.Close()
	dispatcher.Close()
}

// TestDisgoContract_CanSendAudioGuardsUnencryptedWrite pins that
// keepaliveUDPConn wired through guardedConnCreate mirrors disgo v0.21.0's
// canSendAudio gate: drops frames when DaveProtocolVersion == -1 or when E2EE
// is required (version >= 1) and DAVE is not yet ready, allows frames on
// version 0 or ready E2EE, and always returns net.ErrClosed once terminated.
func TestDisgoContract_CanSendAudioGuardsUnencryptedWrite(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	ticks := make(chan time.Time)
	fc := newFakePacketConn()
	gw := newContractVoiceGateway(42, -1)
	innerDave := &holdingDaveSession{}
	innerDave.hold.Store(true) // E2EE handshake pending (Ready == false)

	var ku *keepaliveUDPConn
	conn := guardedConnCreate(1, 2,
		func(context.Context, snowflake.ID, *snowflake.ID, bool, bool) error { return nil },
		func() {},
		voice.WithConnLogger(discardLogger()),
		voice.WithConnGatewayCreateFunc(func(godave.Session, voice.EventHandlerFunc, voice.CloseHandlerFunc, ...voice.GatewayConfigOpt) voice.Gateway {
			return gw
		}),
		voice.WithConnDaveSessionCreateFunc(WrapDaveSessionCreate(func(*slog.Logger, godave.UserID, godave.Callbacks) godave.Session {
			return innerDave
		})),
		voice.WithUDPConnCreateFunc(func(_ godave.Session, _ voice.SsrcLookupFunc, _ ...voice.UDPConnConfigOpt) voice.UDPConn {
			ku = newTestUDPConn(t, nil, ticks, fc)
			return ku
		}),
	)

	open(t, ku, fc, 42)
	if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
		t.Fatalf("SetSecretKey: %v", err)
	}
	frame := []byte{0xF8, 0xFF, 0xFE}

	// 1. DaveProtocolVersion == -1 (before SessionDescription): dropped silently.
	if n, err := ku.Write(frame); err != nil || n != len(frame) {
		t.Fatalf("Write(proto=-1) = (%d, %v), want (%d, nil)", n, err, len(frame))
	}
	if got := rtpWrites(fc); got != 0 {
		t.Fatalf("proto=-1 leaked %d RTP write(s)", got)
	}

	// 2. DaveProtocolVersion == 1, DAVE not ready: dropped silently.
	gw.daveProtoVer.Store(1)
	if n, err := ku.Write(frame); err != nil || n != len(frame) {
		t.Fatalf("Write(proto=1, unready) = (%d, %v), want (%d, nil)", n, err, len(frame))
	}
	if got := rtpWrites(fc); got != 0 {
		t.Fatalf("proto=1 unready leaked %d RTP write(s)", got)
	}

	// 3. DaveProtocolVersion == 0 (transport-only): allowed.
	gw.daveProtoVer.Store(0)
	if n, err := ku.Write(frame); err != nil || n != len(frame) {
		t.Fatalf("Write(proto=0) = (%d, %v), want (%d, nil)", n, err, len(frame))
	}
	if got := rtpWrites(fc); got != 1 {
		t.Fatalf("proto=0 wrote %d RTP packet(s), want 1", got)
	}

	// 4. DaveProtocolVersion == 1, DAVE ready: allowed.
	gw.daveProtoVer.Store(1)
	innerDave.ready.Store(true)
	if n, err := ku.Write(frame); err != nil || n != len(frame) {
		t.Fatalf("Write(proto=1, ready) = (%d, %v), want (%d, nil)", n, err, len(frame))
	}
	if got := rtpWrites(fc); got != 2 {
		t.Fatalf("proto=1 ready wrote %d RTP packet(s), want 2", got)
	}

	// 5. After terminate, net.ErrClosed wins even if canSend is false.
	gw.daveProtoVer.Store(-1)
	conn.Close(context.Background())
	if _, err := ku.Write(frame); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Write(terminated, proto=-1) = %v, want net.ErrClosed", err)
	}
}

// TestDisgoContract_UDPKeepaliveDecryptPaddingAndLargeFrame pins the transport
// wire contracts in keepaliveUDPConn:
//   - Keepalive echoes (8 bytes) increment echoes without incrementing RTP packets
//   - RTP padding bit strips trailing padding octets after AEAD decryption
//   - Large (>512-byte) Opus frames encrypt and decrypt without truncation
func TestDisgoContract_UDPKeepaliveDecryptPaddingAndLargeFrame(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	ticks := make(chan time.Time)
	fc := newFakePacketConn()
	ku := newTestUDPConn(t, nil, ticks, fc)
	defer ku.terminate()

	open(t, ku, fc, 77)
	if err := ku.SetSecretKey(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey); err != nil {
		t.Fatalf("SetSecretKey: %v", err)
	}

	// Drive one keepalive tick and feed an 8-byte echo followed by a padded
	// large (>512-byte) RTP packet.
	ticks <- time.Now()
	if !eventually(func() bool { return ku.keepalives.Load() >= 2 }) {
		t.Fatalf("keepalives = %d, want >= 2", ku.keepalives.Load())
	}

	echo := make([]byte, keepalivePacketSize)
	binary.LittleEndian.PutUint64(echo, 1)
	fc.reads <- echo

	largePayload := bytes.Repeat([]byte{0x42, 0x99, 0x13}, 250) // 750 bytes (> 512)
	paddedPlaintext := append(append([]byte(nil), largePayload...), 0x00, 0x00, 0x00, 0x04)

	enc, err := voice.NewEncrypter(voice.EncryptionModeAEADAES256GCMRTPSize, testSecretKey)
	if err != nil {
		t.Fatalf("NewEncrypter: %v", err)
	}
	var hdr [voice.RTPHeaderSize]byte
	hdr[0] = voice.RTPVersionPadExtend | rtpPaddingBit
	hdr[1] = voice.RTPPayloadType
	binary.BigEndian.PutUint16(hdr[2:4], 12)
	binary.BigEndian.PutUint32(hdr[4:8], 9600)
	binary.BigEndian.PutUint32(hdr[8:12], 55)
	fc.reads <- enc.Encrypt(hdr, paddedPlaintext)

	pkt, err := ku.ReadPacket()
	if err != nil {
		t.Fatalf("ReadPacket: %v", err)
	}
	if !bytes.Equal(pkt.Opus, largePayload) {
		t.Fatalf("decrypted large padded payload len=%d, want %d", len(pkt.Opus), len(largePayload))
	}
	if got := ku.echoes.Load(); got != 1 {
		t.Fatalf("echoes = %d, want 1", got)
	}
	if got := ku.packets.Load(); got != 1 {
		t.Fatalf("packets = %d, want 1", got)
	}

	// Outbound large (>512-byte) frame must also encrypt and write intact.
	if n, err := ku.Write(largePayload); err != nil || n != len(largePayload) {
		t.Fatalf("Write(largePayload) = (%d, %v), want (%d, nil)", n, err, len(largePayload))
	}
	wire := lastRTPWrite(fc)
	dec, err := enc.Decrypt(voice.RTPHeaderSize, wire)
	if err != nil {
		t.Fatalf("decrypt outbound large frame: %v", err)
	}
	if !bytes.Equal(dec, largePayload) {
		t.Fatalf("outbound large frame len=%d, want %d", len(dec), len(largePayload))
	}
}

type closeTrackGateway struct {
	botgateway.Gateway
	closed atomic.Int32
}

func (g *closeTrackGateway) Close(context.Context) { g.closed.Add(1) }

type closeTrackRest struct {
	rest.Rest
	closed atomic.Int32
}

func (r *closeTrackRest) Close(context.Context) { r.closed.Add(1) }

type closeTrackShardManager struct {
	sharding.ShardManager
	closed atomic.Int32
}

func (s *closeTrackShardManager) Close(context.Context) { s.closed.Add(1) }

type closeTrackHTTPServer struct {
	httpserver.Server
	closed atomic.Int32
}

func (h *closeTrackHTTPServer) Close(context.Context) { h.closed.Add(1) }

// TestDisgoContract_CloseClientMirrorsBotClientClose pins that CloseClient
// closes every subsystem disgo's bot.Client.Close closes (VoiceManager via
// vm.Conns() under clientLock, then Gateway, Rest, ShardManager, HTTPServer)
// without hitting disgo v0.21.0's still-racy voice.Manager.Close (#799).
func TestDisgoContract_CloseClientMirrorsBotClientClose(t *testing.T) {
	var connClosed atomic.Int32
	vm := voice.NewManager(nil, 1, voice.WithConnCreateFunc(
		func(_, _ snowflake.ID, _ voice.StateUpdateFunc, remove func(), _ ...voice.ConnConfigOpt) voice.Conn {
			return &closeRaceConn{remove: func() {
				connClosed.Add(1)
				remove()
			}}
		},
	))
	vm.CreateConn(101)
	vm.CreateConn(102)

	gw := &closeTrackGateway{}
	rs := &closeTrackRest{}
	sm := &closeTrackShardManager{}
	hs := &closeTrackHTTPServer{}

	client := &bot.Client{
		VoiceManager: vm,
		Gateway:      gw,
		Rest:         rs,
		ShardManager: sm,
		HTTPServer:   hs,
	}

	CloseClient(context.Background(), client)

	if got := connClosed.Load(); got != 2 {
		t.Fatalf("voice conns closed = %d, want 2", got)
	}
	if gw.closed.Load() != 1 || rs.closed.Load() != 1 || sm.closed.Load() != 1 || hs.closed.Load() != 1 {
		t.Fatalf("subsystem closes = gw:%d rest:%d shard:%d http:%d, want all 1",
			gw.closed.Load(), rs.closed.Load(), sm.closed.Load(), hs.closed.Load())
	}
}
