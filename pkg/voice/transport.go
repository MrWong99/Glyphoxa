package voice

import (
	"log/slog"
	"sync"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
)

// TransportOption returns the [bot.ConfigOpt] that hardens the Discord voice
// media transport: it swaps disgo's stock UDP connection for this package's
// [keepaliveUDPConn] (a keepalive datagram every ~5s for the whole connection
// lifetime — without it Discord's voice server silently stops routing inbound
// RTP to a non-speaking Bot after ~13–15 minutes — and a lifecycle that keeps
// audio flowing across disgo's in-place voice-session recovery), builds every
// conn through [guardedConnCreate], and registers the voice-gateway event
// observer that timestamps remote Speaking announcements (the media watchdog's
// "audio should be flowing" evidence).
//
// Pass it to disgo.New alongside [DaveOption] at EVERY client build site — the
// per-cycle wirenpc client and the standing shared presence client both open
// voice connections, and a site without this option runs the stock,
// keepalive-less transport. Unlike DaveOption it is build-tag-free and must be
// applied unconditionally.
//
// A nil logger discards transport logs; a nil rec discards the keepalive
// counters (glyphoxa_voice_udp_keepalives_total and friends).
func TransportOption(logger *slog.Logger, rec MetricsRecorder) bot.ConfigOpt {
	return bot.WithVoiceManagerConfigOpts(
		// The guard and the transport are one mechanism: the transport treats a
		// Close as a pause so disgo's in-place recovery keeps its audio, and the
		// guard is what tells it when a Close was final (connguard.go).
		voice.WithConnCreateFunc(guardedConnCreate),
		voice.WithConnConfigOpts(
			voice.WithUDPConnCreateFunc(transportUDPConnCreate(logger, rec)),
			voice.WithConnEventHandlerFunc(noteSpeakingEvent),
		),
	)
}

// transportUDPConnCreate is the [voice.UDPConnCreateFunc] TransportOption
// installs, named so a test can pin that it yields the keepalive transport and
// not some inert stand-in. The opts disgo forwards configure only the stock
// impl's logger/dialer (an unexported config we cannot apply); nothing in this
// repo sets them.
func transportUDPConnCreate(logger *slog.Logger, rec MetricsRecorder) voice.UDPConnCreateFunc {
	if logger == nil {
		logger = discardLogger()
	}
	if rec == nil {
		rec = DiscardMetrics{}
	}
	return func(daveSession godave.Session, ssrcLookup voice.SsrcLookupFunc, _ ...voice.UDPConnConfigOpt) voice.UDPConn {
		return newKeepaliveUDPConn(daveSession, ssrcLookup, logger, rec)
	}
}

// MediaLiveness is a point-in-time view of one Session's inbound media
// transport, for the wirenpc media watchdog and its liveness log. Packets is a
// COUNTER, not a timestamp: the reader derives recency by diffing it on its
// own tick (the idleclose marks discipline), so the packet hot path reads no
// clock.
type MediaLiveness struct {
	// Packets counts parsed inbound RTP voice packets on the current socket,
	// stamped before decryption — an undecryptable packet still proves the
	// media path is alive. Reset to zero when the connection re-opens.
	Packets uint64
	// Delivered counts non-silence decrypted inbound Opus frames delivered to
	// the Session's inboundDispatcher (packets that cleared both transport and
	// DAVE decryption; excludes 0xF8FFFE silence frames which DAVE passes
	// through in plaintext). Monotonic over one Session; comparing it against
	// Packets surfaces persistent DAVE desync where RTP arrives on the socket
	// while nothing decrypts (#688).
	Delivered uint64
	// SilenceDelivered counts inbound Opus silence frames (0xF8FFFE) delivered
	// to the inboundDispatcher. Tracked separately from Delivered so SFU-
	// synthesized plaintext silence frames neither mask persistent DAVE desync
	// nor falsely arm undecrypted_rtp on a quiet table (#688).
	SilenceDelivered uint64
	// Echoes counts keepalive echoes on the current socket (reset on re-open):
	// the voice server reflects our 8-byte keepalives back, so on a healthy
	// socket this moves ~every 5s whether or not anyone speaks. Their
	// cessation is the watchdog's speech-independent dead-socket signal; a
	// server that never echoes simply never arms it.
	Echoes uint64
	// Keepalives counts keepalive datagrams written since the connection was
	// first opened.
	Keepalives uint64
	// LastSpeaking is when a REMOTE participant last announced ACTIVE speaking
	// on the voice gateway (opcode 5 with non-empty flags), zero if never.
	// Stop announcements (flags 0) are excluded — they legitimately PRECEDE
	// silence — and so is the Bot's own speaking echo, otherwise an NPC
	// talking into a quiet room would look like evidence that inbound audio
	// should be flowing.
	LastSpeaking time.Time
	// DaveReady is whether disgo's receiver is currently allowed to read: the
	// DAVE session's Ready(), which through reapableDaveSession is also true on
	// a never-E2EE channel and after Close. While it is false NOTHING is read
	// off the socket, so Packets and Echoes are frozen and their standing still
	// is not evidence of a dead path. False is either a pending MLS handshake
	// or — just as legitimately, and for as long as it lasts — the Bot sitting
	// alone in an E2EE channel whose group Discord has not established yet;
	// DavePeers tells the two apart.
	DaveReady bool
	// DavePeers is how many OTHER members the voice gateway has announced in
	// the channel (clients_connect minus client_disconnect), counted by
	// reapableDaveSession. Zero also when the DAVE session does not track them
	// (the noop session, which is always ready anyway). It can run stale across
	// an in-place gateway reconnect that swallowed a disconnect; a rebuilt
	// connection starts from a fresh count.
	DavePeers int
	// ServerDeaf is true when Discord's latest VOICE_STATE_UPDATE for the Bot
	// in this guild marked it server-deafened (GuildDeaf). While true, Discord
	// withholds remote inbound RTP, so the media watchdog skips the
	// speaking_without_audio tier rather than churning reconnects (#688).
	ServerDeaf bool
}

// MediaLiveness reports transport-level liveness for this Session's voice
// connection. ok is false when the transport monitor is not installed — a
// client built without [TransportOption], or the test fakes — and callers must
// treat that as "no signal", not "no traffic".
func (s *Session) MediaLiveness() (MediaLiveness, bool) {
	// The voiceConn seam deliberately hides the transport; the real disgo conn
	// carries it. A narrow assertion here keeps the seam (and every fake) as-is.
	tc, ok := s.conn.(interface {
		UDP() voice.UDPConn
		Gateway() voice.Gateway
	})
	if !ok {
		return MediaLiveness{}, false
	}
	ku, ok := tc.UDP().(*keepaliveUDPConn)
	if !ok {
		return MediaLiveness{}, false
	}
	// daveSession is set once at construction and never reassigned, and both
	// reads are safe from this goroutine: dave-go's Ready() takes its session
	// read lock, the wrapper's own state is an atomic and a mutex.
	peers := 0
	if pc, ok := ku.daveSession.(davePeerCounter); ok {
		peers = pc.peerCount()
	}
	// Load Packets BEFORE Delivered/SilenceDelivered: udpconn increments
	// packets before inboundDispatcher increments delivered/silence, so reading
	// in the same order prevents a mid-flight packet from looking like
	// packetsDelta=1, deliveredDelta=0 (#688).
	packets := ku.packets.Load()
	var delivered, silence uint64
	if s.dispatcher != nil {
		delivered = s.dispatcher.deliveredCount()
		silence = s.dispatcher.silenceCount()
	}
	deaf := false
	if sd, ok := s.conn.(interface{ serverDeaf() bool }); ok {
		deaf = sd.serverDeaf()
	}
	return MediaLiveness{
		Packets:          packets,
		Delivered:        delivered,
		SilenceDelivered: silence,
		Echoes:           ku.echoes.Load(),
		Keepalives:       ku.keepalives.Load(),
		LastSpeaking:     speakingEvents.last(tc.Gateway()),
		DaveReady:        ku.daveSession.Ready(),
		DavePeers:        peers,
		ServerDeaf:       deaf,
	}, true
}

// speakingEvents timestamps, per voice gateway, the last REMOTE Speaking
// announcement. It is package-level because disgo's event handler is
// registered per client (shared across every guild conn the client hosts)
// while the readers are per-Session; the gateway instance — one per voice
// connection — is the correlation key both sides can reach. A gateway is
// unreachable once its conn is discarded, so [connGuard] forgets its entry
// then; the age-based prune on write is the backstop for a conn built without
// the guard, so a long-lived shared client never accumulates one stale entry
// per session ever hosted.
var speakingEvents = &speakingLog{entries: map[voice.Gateway]time.Time{}}

// speakingStaleAfter is how long a gateway's entry survives without a new
// Speaking event before pruning may drop it. Comfortably above any watchdog
// window so pruning can never erase live evidence.
const speakingStaleAfter = time.Hour

type speakingLog struct {
	mu      sync.Mutex
	entries map[voice.Gateway]time.Time
}

func (l *speakingLog) note(gw voice.Gateway, at time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries[gw] = at
	if len(l.entries) > 64 {
		for k, v := range l.entries {
			if at.Sub(v) > speakingStaleAfter {
				delete(l.entries, k)
			}
		}
	}
}

// forget drops gw's entry: its conn was discarded.
func (l *speakingLog) forget(gw voice.Gateway) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.entries, gw)
}

func (l *speakingLog) last(gw voice.Gateway) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.entries[gw]
}

// noteSpeakingEvent observes every voice-gateway message (disgo invokes it
// after its own handling, synchronously on the websocket read goroutine — it
// must stay non-blocking) and timestamps remote Speaking announcements. During
// the silent-media failure mode the websocket stays healthy, so these events
// keep arriving while RTP does not — the exact discriminator between a dead
// media path and a genuinely quiet table.
func noteSpeakingEvent(gw voice.Gateway, op voice.Opcode, _ int, data voice.GatewayMessageData) {
	if op != voice.OpcodeSpeaking {
		return
	}
	d, ok := data.(voice.GatewayMessageDataSpeaking)
	if !ok {
		return
	}
	if d.SSRC == gw.SSRC() {
		return // our own speaking relayed back is not remote evidence
	}
	if d.Speaking == voice.SpeakingFlagNone {
		// A stop announcement legitimately precedes silence; counting it would
		// let an ordinary end-of-utterance convict a healthy-but-now-quiet room.
		return
	}
	speakingEvents.note(gw, time.Now())
}
