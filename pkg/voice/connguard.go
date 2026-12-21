package voice

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/godave"
	"github.com/disgoorg/snowflake/v2"
)

// errConnDiscarded is what a discarded conn's voice-state updates are refused
// with (see [guardedConnCreate]).
var errConnDiscarded = errors.New("voice: conn was discarded; voice-state update refused")

// canSendAudio mirrors disgo v0.21.0's voice/conn.go canSendAudio: frames may
// flow only once the voice gateway's SessionDescription has negotiated a DAVE
// protocol version — version 0 allows transport-only audio, version >= 1
// requires an active DAVE epoch, and -1 (not yet negotiated, e.g. right after
// joining or moving channels) holds frames so plaintext audio is never leaked.
func canSendAudio(gw voice.Gateway, dave godave.Session) bool {
	if gw == nil {
		return dave == nil || dave.Ready()
	}
	switch gw.DaveProtocolVersion() {
	case -1:
		return false
	case 0:
		return true
	default:
		return dave == nil || dave.Ready()
	}
}

// guardedConnCreate is the [voice.ConnCreateFunc] [TransportOption] installs.
// It builds disgo's stock conn but stands between that conn and the two
// functions the voice manager hands it, because disgo gives no other signal
// for "this conn is finished":
//
//   - removeConnFunc is called only on permanent teardown — the last step of
//     conn.Close (whether [Session.Close] asked for it or disgo gave up on its
//     own recovery) or HandleVoiceStateUpdate with a nil ChannelID (bot kicked
//     or channel deleted, since disgo v0.21.0). The guard uses it as the
//     discard signal: it terminates the transport ([keepaliveUDPConn.terminate]),
//     so the audio goroutines see net.ErrClosed and reap, the Session's
//     inbound stream closes, and the wirenpc cycle rebuilds. Without this a
//     conn disgo closed behind our back would leave a paused transport and a
//     Session waiting forever for a re-Open that is never coming.
//
//   - voiceStateUpdateFunc is how a conn joins and leaves on the main gateway.
//     Once discarded, the conn is fenced off from it. disgo's recovery runs on
//     its own goroutine with a 30s timeout and ENDS in a Close — a LEAVE for
//     the whole guild. If the Session was closed meanwhile (the operator
//     stopped it, or the cycle was rebuilt) that late LEAVE would land on
//     whichever conn serves the guild by then and kick the Bot out of a
//     session that is working. A guild has one voice state; a conn that no
//     longer owns it must not be able to change it.
//
// The Close that discards the conn sends its own LEAVE first — the fence only
// drops into place at that Close's final step — so a normal teardown is
// unchanged.
func guardedConnCreate(guildID, userID snowflake.ID, voiceStateUpdateFunc voice.StateUpdateFunc, removeConnFunc func(), opts ...voice.ConnConfigOpt) voice.Conn {
	g := &connGuard{guildID: guildID, userID: userID}
	// Install our tracked audio sender before caller opts so Close can stop
	// outbound sending synchronously BEFORE tearing down the voice gateway and
	// shard (#747).
	opts = append([]voice.ConnConfigOpt{voice.WithConnAudioSenderCreateFunc(g.newAudioSender)}, opts...)
	conn := voice.NewConn(guildID, userID, g.fence(voiceStateUpdateFunc), g.discard(removeConnFunc), opts...)
	// The transport only exists once NewConn has run its UDPConnCreateFunc;
	// discard cannot fire before NewConn returns the conn to anyone.
	if ku, ok := conn.UDP().(*keepaliveUDPConn); ok {
		// Mirror disgo v0.21.0's unexported withUDPConnCanSendFunc so our
		// custom transport also drops outbound frames before SessionDescription
		// or while an E2EE handshake is pending.
		gw, dave := conn.Gateway(), conn.DAVE()
		ku.setCanSend(func() bool { return canSendAudio(gw, dave) })
		g.transport.Store(ku)
	}
	// The gateway is fixed for the conn's life; remember it so discard can drop
	// its entry from the process-global speakingEvents.
	g.gateway.Store(&gatewayRef{conn.Gateway()})
	return &guardedConn{Conn: conn, guard: g}
}

// guardedConn wraps disgo's voice.Conn so Close stops the outbound audio sender
// before tearing down the gateway/UDP/shard (#747).
type guardedConn struct {
	voice.Conn
	guard *connGuard
}

func (c *guardedConn) Close(ctx context.Context) {
	c.guard.stopSender()
	c.Conn.Close(ctx)
}

// HandleVoiceStateUpdate intercepts the Bot's own guild voice-state updates to
// record whether Discord currently marks the Bot server-deafened (GuildDeaf),
// so the media watchdog skips speaking_without_audio while deafened (#688).
func (c *guardedConn) HandleVoiceStateUpdate(update gateway.EventVoiceStateUpdate) {
	if update.GuildID == c.guard.guildID && update.UserID == c.guard.userID {
		c.guard.serverDeaf.Store(update.GuildDeaf)
	}
	c.Conn.HandleVoiceStateUpdate(update)
}

func (c *guardedConn) serverDeaf() bool {
	return c.guard.serverDeaf.Load()
}

// connGuard is the per-conn state behind [guardedConnCreate].
type connGuard struct {
	guildID    snowflake.ID
	userID     snowflake.ID
	discarded  atomic.Bool
	serverDeaf atomic.Bool
	transport  atomic.Pointer[keepaliveUDPConn]
	gateway    atomic.Pointer[gatewayRef]

	mu     sync.Mutex
	sender *trackedAudioSender
}

func (g *connGuard) newAudioSender(logger *slog.Logger, provider voice.OpusFrameProvider, conn voice.Conn) voice.AudioSender {
	s := newTrackedAudioSender(logger, provider, conn, g)
	g.mu.Lock()
	g.sender = s
	discarded := g.discarded.Load()
	g.mu.Unlock()
	if discarded {
		s.stopAsync()
	}
	return s
}

func (g *connGuard) stopSender() {
	g.mu.Lock()
	s := g.sender
	g.mu.Unlock()
	if s != nil {
		s.closeAndWait()
	}
}

func (g *connGuard) cancelSender() {
	g.mu.Lock()
	s := g.sender
	g.mu.Unlock()
	if s != nil {
		s.stopAsync()
	}
}

// gatewayRef boxes the conn's voice gateway (an interface) for atomic storage.
type gatewayRef struct{ gw voice.Gateway }

// fence wraps the conn's voice-state update func: it passes through until the
// conn is discarded and refuses afterwards.
func (g *connGuard) fence(update voice.StateUpdateFunc) voice.StateUpdateFunc {
	return func(ctx context.Context, guildID snowflake.ID, channelID *snowflake.ID, selfMute, selfDeaf bool) error {
		if g.discarded.Load() {
			return errConnDiscarded
		}
		return update(ctx, guildID, channelID, selfMute, selfDeaf)
	}
}

// discard wraps the conn's remove func: the conn is being closed for good.
// Idempotent: a second Close after an internal discard (e.g. voice kick
// followed by Session.Close) is a no-op and never re-invokes remove.
func (g *connGuard) discard(remove func()) func() {
	return func() {
		if !g.discarded.CompareAndSwap(false, true) {
			return
		}
		g.cancelSender()
		if ku := g.transport.Load(); ku != nil {
			ku.terminate()
		}
		// The gateway is unreachable from here on: forget its Speaking
		// timestamp now instead of leaving it to the age-based prune.
		if ref := g.gateway.Load(); ref != nil {
			speakingEvents.forget(ref.gw)
		}
		remove()
	}
}
