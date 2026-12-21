package wirenpc

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// The opening of a Planning Call (ADR-0074): the Butler greets whoever it will
// be talking to, once, instead of sitting silent in the channel until somebody
// works out that it has to be spoken to first.
//
// The greeting is a GM-/say-style direct speech request on the call's bus
// ([voiceevent.SpeakRequested]): one TTS dispatch in the Butler's voice on the
// shared floor, so a human can barge it and the spend gate can refuse it. What
// this file decides is WHEN to publish it, and the rules are all about not
// speaking into the wrong moment:
//
//   - never into an empty channel: somebody the call hears has to be there;
//   - never before the media path is ready: an end-to-end-encrypted channel the
//     Bot sits in alone has no group yet, and playback into it does not come
//     back until the turn is cancelled — it would hold the floor;
//   - never over somebody: not while a speech segment is open;
//   - never after the conversation has started: once an utterance was routed to
//     the Butler the greeting would cut its answer off;
//   - never twice, however often Discord drops and the cycle is rebuilt.
//
// Whether the greeting was actually HEARD is tracked separately and reported
// through [PlanningCall.OnGreeted]: a greeting can be published and still be
// refused by the spend gate or cut before its first audio, and the brain must
// not be told it introduced itself when nobody heard it.

// openingPace is the opening's timing: how often it looks at the room, and how
// long the room has to stay ready before it speaks. A package var so the tests
// run it in milliseconds.
var openingPace = openingTiming{poll: time.Second, settle: 1500 * time.Millisecond}

// openingTiming is the opening's pace; see [openingPace].
type openingTiming struct {
	// poll is the interval between two looks at the room.
	poll time.Duration
	// settle is how long the room must have been ready without a break. It
	// covers the moments in which "ready" is true but about to stop being so:
	// someone who has just joined and whose client is still connecting its audio,
	// and the gap between the end of a speech segment and its transcript.
	settle time.Duration
}

// openingSpeechStale is how long a speech segment may stay open before the
// opening stops waiting for it. A segment's end can be lost (the endpointing
// signal is a handful of packets); a call must not stay un-greeted forever
// because of one.
const openingSpeechStale = 30 * time.Second

// openingProbe is what the opening asks about the world outside the bus.
type openingProbe struct {
	// occupied reports whether somebody the call hears is in the voice channel
	// right now.
	occupied func() bool
	// mediaReady reports whether audio played now would go out.
	mediaReady func() bool
}

// ready reports whether the room can be spoken into.
func (p openingProbe) ready() bool { return p.mediaReady() && p.occupied() }

// liveOpeningProbe is the production [openingProbe] of one cycle.
//
// Presence comes from the Discord client's voice-state cache: a user in this
// guild's channel, other than the Bot, whom the call hears. The cache is filled
// by the gateway (GUILD_CREATE and VOICE_STATE_UPDATE) and holds entries only
// on a client built with the voice-state cache flag ([clientCacheOpt]). When the
// call is open to all, the voice gateway's own count of other members in the
// channel counts too: it needs no cache, and in an open call anybody present is
// somebody the call hears.
//
// Readiness is the DAVE session's: see [gxvoice.MediaLiveness]. A Session that
// reports no transport monitor (ok=false: the test fakes, a client built without
// the transport option) gives no signal either way and is treated as ready and
// as having no peers.
func liveOpeningProbe(caches cache.Caches, self, guild, channel snowflake.ID, liveness func() (gxvoice.MediaLiveness, bool), run *planningRun) openingProbe {
	return openingProbe{
		occupied: func() bool {
			if allowedOccupant(caches, self, guild, channel, run.allow) {
				return true
			}
			if !run.call.OpenToAll {
				return false
			}
			ml, ok := liveness()
			return ok && ml.DavePeers > 0
		},
		mediaReady: func() bool {
			ml, ok := liveness()
			return !ok || ml.DaveReady
		},
	}
}

// allowedOccupant reports whether the voice-state cache holds a user in guild's
// channel, other than self, whom allow admits. It reads the cache only — no
// REST call — so it can be asked once a second for the length of a call. The
// Bot's own id is taken from the cache's self user when that is known and from
// self (the application id, which is the Bot's user id) otherwise: under an
// open predicate the Bot would otherwise count as its own audience.
func allowedOccupant(caches cache.Caches, self, guild, channel snowflake.ID, allow func(speakerID string) bool) bool {
	if caches == nil {
		return false
	}
	if me, ok := caches.SelfUser(); ok {
		self = me.ID
	}
	for guildID, vs := range caches.VoiceStateCache().All() {
		if guildID != guild || vs.ChannelID == nil || *vs.ChannelID != channel || vs.UserID == self {
			continue
		}
		if allow(vs.UserID.String()) {
			return true
		}
	}
	return false
}

// openingWatch is one cycle's view of the bus for the opening: which speakers
// have a speech segment open, and when a segment last started or ended.
type openingWatch struct {
	mu   sync.Mutex
	open map[string]time.Time // speaker → when their open segment started
	last time.Time            // the latest segment start or end; zero before any
}

// quiet reports whether no speech segment started or ended in the last d. The
// poll alone cannot tell: a short "hallo?" can open and close between two
// looks, and its transcript is still on its way when the next look finds
// nobody speaking.
func (w *openingWatch) quiet(now time.Time, d time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last.IsZero() || now.Sub(w.last) >= d
}

// speechOpen reports whether anybody is mid-utterance at now. A segment open
// for longer than [openingSpeechStale] has lost its end and is forgotten.
func (w *openingWatch) speechOpen(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for speaker, since := range w.open {
		if now.Sub(since) > openingSpeechStale {
			delete(w.open, speaker)
		}
	}
	return len(w.open) > 0
}

func (w *openingWatch) started(speaker string, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.open[speaker] = at
	w.last = at
}

func (w *openingWatch) ended(speaker string, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.open, speaker)
	w.last = at
}

// wireOpening subscribes one cycle to what the opening has to know from the
// bus, and returns the cycle's watch and the unsubscribe. A call whose opening
// is already settled still gets the subscriptions that report a greeting heard —
// its audio can land on the cycle after the one that published it only in
// theory, but the bookkeeping is the same either way.
//
// It MUST be called before the cycle's Conversation registers its reactors.
// The bus delivers in subscription order, so this handler sees a routed
// utterance before the Replier takes the floor for it; together with openMu,
// held here and across the greeting's publish, that gives the two a strict
// order. Either the utterance comes first and the greeting is never published,
// or the greeting is published first and the utterance's turn then supersedes
// it. What can no longer happen is the greeting taking the floor from an answer
// that had already started.
func (p *planningRun) wireOpening(bus *voiceevent.Bus) (w *openingWatch, unwire func()) {
	w = &openingWatch{open: map[string]time.Time{}}
	offRouted := voiceevent.On(bus, func(voiceevent.AddressRouted) {
		// Somebody is already talking to the Butler: the opening is over before
		// it began. The call's speaker predicate gates routing, so a routed
		// utterance is always one of somebody the call hears.
		p.openMu.Lock()
		p.opened.Store(true)
		p.openMu.Unlock()
	})
	offStart := voiceevent.On(bus, func(e voiceevent.VADSpeechStart) { w.started(e.SpeakerID, time.Now()) })
	offEnd := voiceevent.On(bus, func(e voiceevent.VADSpeechEnd) { w.ended(e.SpeakerID, time.Now()) })
	offAudio := voiceevent.On(bus, func(e voiceevent.FirstAudio) { p.heard(e.TurnID) })
	offTurn := voiceevent.On(bus, func(e voiceevent.TurnEnded) {
		if e.Reason == voiceevent.TurnEndCompleted {
			p.heard(e.TurnID)
		}
	})
	return w, func() {
		offRouted()
		offStart()
		offEnd()
		offAudio()
		offTurn()
	}
}

// startOpening runs one cycle's opening: it makes the subscriptions
// ([planningRun.wireOpening] — so it MUST be called before the cycle's
// Conversation registers) and starts the loop, bound to ctx. The returned stop
// ends the loop, waits for it and removes the subscriptions; the cycle calls it
// when it stops serving, so a greeting is never published at a pipeline that is
// already gone.
func (p *planningRun) startOpening(ctx context.Context, bus *voiceevent.Bus, log *slog.Logger, target voiceevent.AddressTarget, probe openingProbe) (stop func()) {
	watch, unwire := p.wireOpening(bus)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer safego.Recover(safego.WithLogger(ctx, log), safego.ComponentWireNPC)
		p.runOpening(ctx, bus, log, target, probe, watch)
	}()
	return func() {
		cancel()
		<-done
		unwire()
	}
}

// heard records that turnID produced audio the room heard (or ran to its end).
// When that turn is the greeting it reports the call greeted, once.
func (p *planningRun) heard(turnID string) {
	p.mu.Lock()
	hit := turnID != "" && turnID == p.greetingTurn && !p.greeted
	if hit {
		p.greeted = true
	}
	p.mu.Unlock()
	if hit && p.call.OnGreeted != nil {
		p.call.OnGreeted()
	}
}

// runOpening is one cycle's opening loop: it watches the room until the
// greeting can be spoken, publishes it, and returns. It returns at once when
// the call's opening is already settled, and when ctx (the cycle) ends — the
// next cycle then picks the wait up again, unless the greeting went out.
func (p *planningRun) runOpening(ctx context.Context, bus *voiceevent.Bus, log *slog.Logger, target voiceevent.AddressTarget, probe openingProbe, w *openingWatch) {
	if p.call.Greeting == nil {
		p.opened.Store(true)
		return
	}
	pace := openingPace
	ticker := time.NewTicker(pace.poll)
	defer ticker.Stop()
	// since is when the room last BECAME ready; zero while it is not.
	var since time.Time
	for {
		if p.opened.Load() {
			return
		}
		now := time.Now()
		switch {
		case !probe.ready() || w.speechOpen(now):
			since = time.Time{}
		case since.IsZero():
			since = now
		}
		if !since.IsZero() && now.Sub(since) >= pace.settle && w.quiet(now, pace.settle) {
			if p.greet(ctx, bus, log, target, probe, w) {
				return
			}
			// The room changed while the greeting was being fetched: wait for it
			// to settle again.
			since = time.Time{}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// greet fetches the greeting and publishes it, reporting whether the opening
// loop is done. It is not done when the room stopped being ready in the
// meantime — the person left, or started to speak — and then nothing was
// published.
func (p *planningRun) greet(ctx context.Context, bus *voiceevent.Bus, log *slog.Logger, target voiceevent.AddressTarget, probe openingProbe, w *openingWatch) (done bool) {
	text := strings.TrimSpace(p.call.Greeting(ctx))
	if ctx.Err() != nil {
		return true
	}
	if text == "" {
		p.opened.Store(true)
		return true
	}
	// Fetching the greeting may have taken a while. Look again, right before
	// speaking: is there still somebody to greet, and are they still quiet?
	if now := time.Now(); !probe.ready() || w.speechOpen(now) || !w.quiet(now, openingPace.settle) {
		return false
	}

	p.openMu.Lock()
	defer p.openMu.Unlock()
	if ctx.Err() != nil {
		return true // the cycle ended; the next one takes the wait up again
	}
	if !p.opened.CompareAndSwap(false, true) {
		return true // an utterance was routed first
	}
	turnID := uuid.NewString()
	p.mu.Lock()
	p.greetingTurn = turnID
	p.mu.Unlock()
	log.Info("planning call: the Butler opens the call", "turn", turnID, "open_to_all", p.call.OpenToAll)
	bus.Publish(voiceevent.SpeakRequested{At: time.Now(), TurnID: turnID, Target: target, Text: text})
	return true
}
