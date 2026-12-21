package voice

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
)

// fakeVoiceGateway is the minimal disgo voice.Gateway the speaking-event tests
// need: a stable identity for the speakingEvents map plus our own SSRC.
type fakeVoiceGateway struct {
	ssrc         uint32
	status       atomic.Int32
	daveProtoVer atomic.Int32
}

func (g *fakeVoiceGateway) SSRC() uint32                            { return g.ssrc }
func (g *fakeVoiceGateway) Open(context.Context, voice.State) error { return nil }
func (g *fakeVoiceGateway) Close()                                  {}
func (g *fakeVoiceGateway) CloseWithCode(int, string)               {}
func (g *fakeVoiceGateway) Status() voice.Status {
	if s := g.status.Load(); s != 0 {
		return voice.Status(s)
	}
	return voice.StatusReady
}
func (g *fakeVoiceGateway) Send(context.Context, voice.Opcode, voice.GatewayMessageData) error {
	return nil
}
func (g *fakeVoiceGateway) Latency() time.Duration   { return 0 }
func (g *fakeVoiceGateway) DaveProtocolVersion() int { return int(g.daveProtoVer.Load()) }

var _ voice.Gateway = (*fakeVoiceGateway)(nil)

func TestNoteSpeakingEventRecordsRemoteSpeakersOnly(t *testing.T) {
	gw := &fakeVoiceGateway{ssrc: 42}

	// A non-Speaking opcode records nothing.
	noteSpeakingEvent(gw, voice.OpcodeHeartbeatACK, 0, nil)
	if !speakingEvents.last(gw).IsZero() {
		t.Fatal("non-Speaking opcode was recorded")
	}

	// Our own speaking relayed back is not remote evidence: an NPC talking into
	// a quiet room must not arm the watchdog against that room.
	noteSpeakingEvent(gw, voice.OpcodeSpeaking, 0, voice.GatewayMessageDataSpeaking{SSRC: 42, Speaking: voice.SpeakingFlagMicrophone})
	if !speakingEvents.last(gw).IsZero() {
		t.Fatal("our own speaking echo was recorded as remote evidence")
	}

	// A STOP announcement (flags 0) legitimately precedes silence and must not
	// count as evidence that audio should be flowing.
	noteSpeakingEvent(gw, voice.OpcodeSpeaking, 0, voice.GatewayMessageDataSpeaking{SSRC: 7, Speaking: voice.SpeakingFlagNone})
	if !speakingEvents.last(gw).IsZero() {
		t.Fatal("a stop announcement was recorded as active-speaking evidence")
	}

	noteSpeakingEvent(gw, voice.OpcodeSpeaking, 0, voice.GatewayMessageDataSpeaking{SSRC: 7, Speaking: voice.SpeakingFlagMicrophone})
	if speakingEvents.last(gw).IsZero() {
		t.Fatal("remote speaking was not recorded")
	}

	// Entries are per gateway: another connection's evidence is invisible here.
	other := &fakeVoiceGateway{ssrc: 42}
	if !speakingEvents.last(other).IsZero() {
		t.Fatal("speaking evidence leaked across gateways")
	}
}

func TestSpeakingLogPrunesStaleEntries(t *testing.T) {
	l := &speakingLog{entries: map[voice.Gateway]time.Time{}}
	base := time.Date(2026, 8, 29, 20, 0, 0, 0, time.UTC)

	// Fill past the prune threshold with entries already stale relative to the
	// write that triggers pruning.
	var gws []*fakeVoiceGateway
	for range 70 {
		gw := &fakeVoiceGateway{}
		gws = append(gws, gw)
		l.note(gw, base)
	}
	fresh := &fakeVoiceGateway{}
	l.note(fresh, base.Add(speakingStaleAfter+time.Minute))

	if got := l.last(fresh); got.IsZero() {
		t.Fatal("fresh entry was pruned")
	}
	pruned := 0
	for _, gw := range gws {
		if l.last(gw).IsZero() {
			pruned++
		}
	}
	if pruned != len(gws) {
		t.Fatalf("pruned %d of %d stale gateway entries, want all of them; a long-lived shared client would otherwise leak one per session", pruned, len(gws))
	}
}

// livenessConn satisfies the voiceConn seam AND the narrow transport assertion
// MediaLiveness makes — the shape of the real disgo conn.
type livenessConn struct {
	udp voice.UDPConn
	gw  voice.Gateway
}

func (c *livenessConn) Open(context.Context, snowflake.ID, bool, bool) error { return nil }
func (c *livenessConn) SetOpusFrameProvider(voice.OpusFrameProvider)         {}
func (c *livenessConn) SetOpusFrameReceiver(voice.OpusFrameReceiver)         {}
func (c *livenessConn) Close(context.Context)                                {}
func (c *livenessConn) UDP() voice.UDPConn                                   { return c.udp }
func (c *livenessConn) Gateway() voice.Gateway                               { return c.gw }

// pendingDave is a DAVE session that is not ready — a pending handshake, or a
// group Discord has not established yet: everything is the noop session except
// Ready.
type pendingDave struct{ godave.Session }

func (pendingDave) Ready() bool { return false }

func TestSessionMediaLiveness(t *testing.T) {
	// No transport monitor (a stock or mock conn): explicitly NOT ok, so the
	// watchdog stays inert instead of reading zeros as a dead path.
	bare := &Session{conn: bareConn{}}
	if _, ok := bare.MediaLiveness(); ok {
		t.Fatal("MediaLiveness reported ok without a transport monitor")
	}

	gw := &fakeVoiceGateway{ssrc: 42}
	ku := newKeepaliveUDPConn(noopDave(), nil, discardLogger(), DiscardMetrics{})
	ku.packets.Store(5)
	ku.echoes.Store(4)
	ku.keepalives.Store(9)
	noteSpeakingEvent(gw, voice.OpcodeSpeaking, 0, voice.GatewayMessageDataSpeaking{SSRC: 7, Speaking: voice.SpeakingFlagMicrophone})

	s := &Session{conn: &livenessConn{udp: ku, gw: gw}}
	ml, ok := s.MediaLiveness()
	if !ok {
		t.Fatal("MediaLiveness not ok with the keepalive transport installed")
	}
	if ml.Packets != 5 || ml.Echoes != 4 || ml.Keepalives != 9 {
		t.Fatalf("counters = %d/%d/%d, want 5/4/9", ml.Packets, ml.Echoes, ml.Keepalives)
	}
	if ml.LastSpeaking.IsZero() {
		t.Fatal("LastSpeaking not surfaced from the speaking log")
	}
	if !ml.DaveReady {
		t.Fatal("DaveReady false over a ready DAVE session")
	}

	// A not-ready DAVE session gates disgo's receiver, so the frozen counters
	// must come labelled as such. A session that does not track peers reports
	// none.
	pending := &Session{conn: &livenessConn{udp: newKeepaliveUDPConn(pendingDave{noopDave()}, nil, discardLogger(), DiscardMetrics{}), gw: gw}}
	if ml, ok := pending.MediaLiveness(); !ok || ml.DaveReady || ml.DavePeers != 0 {
		t.Fatalf("not-ready session: ok=%v DaveReady=%v DavePeers=%d, want true/false/0", ok, ml.DaveReady, ml.DavePeers)
	}

	// The production wrapper counts the other members the voice gateway
	// announced — never the Bot itself — which is what tells a pending
	// handshake from sitting alone in an unestablished group.
	wrapped := WrapDaveSessionCreate(func(*slog.Logger, godave.UserID, godave.Callbacks) godave.Session {
		return pendingDave{noopDave()}
	})(discardLogger(), "bot", nil)
	alone := &Session{conn: &livenessConn{udp: newKeepaliveUDPConn(wrapped, nil, discardLogger(), DiscardMetrics{}), gw: gw}}
	wrapped.AddUser("bot")
	if ml, _ := alone.MediaLiveness(); ml.DaveReady || ml.DavePeers != 0 {
		t.Fatalf("alone: DaveReady=%v DavePeers=%d, want false/0", ml.DaveReady, ml.DavePeers)
	}
	wrapped.AddUser("alice")
	wrapped.AddUser("alice")
	wrapped.AddUser("bob")
	if ml, _ := alone.MediaLiveness(); ml.DavePeers != 2 {
		t.Fatalf("DavePeers = %d after two members joined, want 2", ml.DavePeers)
	}
	wrapped.RemoveUser("alice")
	wrapped.RemoveUser("bob")
	wrapped.RemoveUser("carol") // never announced: a no-op, not a negative count
	if ml, _ := alone.MediaLiveness(); ml.DavePeers != 0 {
		t.Fatalf("DavePeers = %d after everyone left, want 0", ml.DavePeers)
	}

	// The transport option installed but a foreign UDPConn behind it (a future
	// refactor swapping implementations): still not ok, never a false signal.
	s2 := &Session{conn: &livenessConn{udp: nil, gw: gw}}
	if _, ok := s2.MediaLiveness(); ok {
		t.Fatal("MediaLiveness reported ok over a non-keepalive UDPConn")
	}
}

// bareConn is a voiceConn without the transport assertion surface.
type bareConn struct{}

func (bareConn) Open(context.Context, snowflake.ID, bool, bool) error { return nil }
func (bareConn) SetOpusFrameProvider(voice.OpusFrameProvider)         {}
func (bareConn) SetOpusFrameReceiver(voice.OpusFrameReceiver)         {}
func (bareConn) Close(context.Context)                                {}

// TestTransportUDPConnCreateYieldsKeepaliveTransport pins that the create func
// TransportOption installs builds THIS package's keepalive transport — a
// refactor swapping in something inert would otherwise ship the stock
// keepalive-less transport that goes deaf after ~15 minutes (#633). The option
// itself must also be a real bot.ConfigOpt, unlike the dave stub's no-op.
func TestTransportUDPConnCreateYieldsKeepaliveTransport(t *testing.T) {
	t.Parallel()
	u := transportUDPConnCreate(nil, nil)(noopDave(), func(uint32) snowflake.ID { return 0 })
	if _, ok := u.(*keepaliveUDPConn); !ok {
		t.Fatalf("create func yielded %T, want *keepaliveUDPConn", u)
	}
	if TransportOption(nil, nil) == nil {
		t.Fatal("TransportOption returned a nil bot.ConfigOpt")
	}
}
