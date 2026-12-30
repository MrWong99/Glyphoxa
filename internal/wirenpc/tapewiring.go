package wirenpc

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/tape"
	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/wire"
)

// ConsentReconciler receives authoritative full-set consent updates for a
// Campaign's live audio capture (Rollover Tape and/or Session Recorder).
// Both *tape.Tape and *recording.Recorder satisfy it.
type ConsentReconciler interface {
	ReconcileConsent(consented []string)
}

var (
	_ ConsentReconciler = (*tape.Tape)(nil)
	_ ConsentReconciler = (*recording.Recorder)(nil)
)

// recordingActivity is an optional interface implemented by capture targets
// whose capture toggles on/off mid-session (*recording.Recorder). When every
// target implements recordingActivity and none is currently recording, the
// cross-pod consent poller skips DB reads until recording becomes active.
type recordingActivity interface {
	IsRecording() bool
}

// consentReconcilers collects the non-nil ConsentReconcilers from tape and
// recorder without introducing typed-nil interface entries.
func consentReconcilers(t *tape.Tape, r *recording.Recorder) []ConsentReconciler {
	var out []ConsentReconciler
	if t != nil {
		out = append(out, t)
	}
	if r != nil {
		out = append(out, r)
	}
	return out
}

// tapeInboundOptions returns the [wire.Pipeline] options that copy every consented
// inbound Speaker frame into the rollover tape (#306). Retained for callers/tests
// that only wire a tape; live Voice Sessions use [audioInboundTapOptions].
func tapeInboundOptions(t *tape.Tape) []wire.Option {
	return audioInboundTapOptions(t, nil)
}

// audioInboundTapOptions returns the [wire.Pipeline] options that fan out
// inbound Speaker Opus frames to the rollover tape (when armed) and/or the
// session audio recorder (when wired). Both targets enforce consent lock-free
// on the caller goroutine before any buffer (ADR-0051, ADR-0081). When t is nil
// and r is idle, the tap returns after a single atomic check with zero
// allocations. When both t and r are nil, returns nil so the pipeline is
// byte-identical to the untapped loop.
func audioInboundTapOptions(t *tape.Tape, r *recording.Recorder) []wire.Option {
	if t == nil && r == nil {
		return nil
	}
	return []wire.Option{
		wire.WithInboundTap(func(f gxvoice.Frame) {
			recActive := r != nil && r.IsRecording()
			if t == nil && !recActive {
				return
			}
			now := time.Now()
			uid := f.UserID.String()
			if t != nil {
				t.AppendInbound(uid, f.Opus, now)
			}
			if recActive {
				r.AppendInbound(uid, f.Opus, now)
			}
		}),
	}
}

// tapePumpOptions returns the [wire.PlaybackPump] options that copy every agent
// Opus frame pulled to the wire into the rollover tape's always-on agent lane
// (#306, ADR-0051). Live Voice Sessions use [audioPumpTapOptions].
func tapePumpOptions(t *tape.Tape) []wire.PumpOption {
	return audioPumpTapOptions(t, nil)
}

// audioPumpTapOptions returns the [wire.PlaybackPump] options that fan out
// outbound agent Opus frames to the rollover tape (when armed) and/or the
// session audio recorder (when wired). When both t and r are nil, returns nil.
func audioPumpTapOptions(t *tape.Tape, r *recording.Recorder) []wire.PumpOption {
	if t == nil && r == nil {
		return nil
	}
	return []wire.PumpOption{
		wire.WithOutboundOpusTap(func(opus []byte) {
			recActive := r != nil && r.IsRecording()
			if t == nil && !recActive {
				return
			}
			now := time.Now()
			if t != nil {
				t.AppendAgent(opus, now)
			}
			if recActive {
				r.AppendAgent(opus, now)
			}
		}),
	}
}

// TapeConsentReader is the authoritative consent read capture targets reseed
// from (#306, ADR-0081): the durable tape_consent rows for a Campaign.
// *storage.Store satisfies it.
type TapeConsentReader interface {
	ListTapeConsent(ctx context.Context, campaignID uuid.UUID) ([]string, error)
}

// defaultTapeConsentReconcileInterval is the poller cadence when
// GLYPHOXA_TAPE_CONSENT_RECONCILE_INTERVAL is unset or non-positive (#492).
const defaultTapeConsentReconcileInterval = 5 * time.Second

// tapeConsentOpTimeout caps one reconcile read's DB time: min(interval, this),
// mirroring the presence elector's per-op bound (#483) so a stuck connection
// cannot pin the consent poller for the life of the cycle.
const tapeConsentOpTimeout = 3 * time.Second

// tapeConsentReconcileInterval reads the cross-pod consent poller cadence from
// GLYPHOXA_TAPE_CONSENT_RECONCILE_INTERVAL (#492), falling back to 5s on a blank,
// unparsable, or non-positive value. Parsed in the composition root (RunFromDB) so
// the cadence stays a deployment knob.
func tapeConsentReconcileInterval(getenv func(string) string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(getenv("GLYPHOXA_TAPE_CONSENT_RECONCILE_INTERVAL")))
	if err != nil || d <= 0 {
		return defaultTapeConsentReconcileInterval
	}
	return d
}

// wireTapeConsent keeps all capture targets (Rollover Tape and/or Session
// Recorder) converged to the DURABLE consent truth (#306, ADR-0051, ADR-0081),
// the exact discipline the mute wiring uses (wireMutes): it re-reads the
// authoritative consent rows rather than trusting an event payload, so two
// out-of-order events can't leave capture granted while the DB says revoked.
//
//   - On every TapeConsentChanged it filters e.CampaignID to THIS session's campaign
//     — a press against a stale disclosure for another campaign (a reused channel)
//     must not arm a lane here — then re-reads the store and reconciles every
//     target. This is the same-pod fast path: instant when the consent handler
//     and the capture loop share a process bus.
//   - Whenever any always-on target (such as *tape.Tape) is present OR an
//     on-demand target (*recording.Recorder) is currently recording, it reseeds
//     from ListTapeConsent at cycle start and runs a cross-pod poller every
//     `interval` until ctx (the cycle ctx) is done (#492). When only an idle
//     Recorder is wired, the poller skips DB reads until IsRecording() turns true.
//
// It returns the unsubscribe func for the caller to defer; the poller stops on
// ctx done (the cycle ctx), so it dies with the cycle. No targets does nothing.
func wireTapeConsent(ctx context.Context, bus *voiceevent.Bus, targets []ConsentReconciler, campaignID uuid.UUID, store TapeConsentReader, interval time.Duration, log *slog.Logger) func() {
	activeTargets := make([]ConsentReconciler, 0, len(targets))
	for _, tgt := range targets {
		if tgt != nil {
			activeTargets = append(activeTargets, tgt)
		}
	}
	if len(activeTargets) == 0 {
		return func() {}
	}
	if store == nil {
		// A wiring bug: capture is wired but no consent reader was threaded through
		// (RunFromDB sets it). Refuse to reconcile against a nil store — which
		// would panic — and log loudly; targets keep their construction-time seed
		// rather than crashing the session.
		log.Error("tape: capture wired but no consent reader available; live consent changes will not apply", "campaign", campaignID)
		return func() {}
	}
	if interval <= 0 {
		interval = defaultTapeConsentReconcileInterval
	}
	// Per-op DB bound (#483, the elector's opTimeout discipline): each reconcile
	// read runs under min(interval, 3s) so a hung connection cannot pin the poller
	// past its tick — the raw cycle ctx has no deadline of its own.
	opTimeout := interval
	if opTimeout > tapeConsentOpTimeout {
		opTimeout = tapeConsentOpTimeout
	}
	shouldPoll := func() bool {
		for _, tgt := range activeTargets {
			ra, isOptional := tgt.(recordingActivity)
			if !isOptional || ra.IsRecording() {
				return true
			}
		}
		return false
	}
	reconcile := func() {
		octx, cancel := context.WithTimeout(ctx, opTimeout)
		consented, err := store.ListTapeConsent(octx, campaignID)
		cancel()
		if err != nil {
			log.Warn("tape: reconcile consent from store", "campaign", campaignID, "err", err)
			return
		}
		for _, tgt := range activeTargets {
			tgt.ReconcileConsent(consented)
		}
	}
	// Subscribe BEFORE the seed reconcile so an event landing in the seed window is
	// not lost (the wireMutes precedent): worst case is one extra idempotent
	// reconcile, never a dropped consent change.
	unsub := voiceevent.On(bus, func(e voiceevent.TapeConsentChanged) {
		if e.CampaignID != campaignID.String() {
			return // a consent press for a different campaign — not ours
		}
		reconcile() // re-read the durable truth; ignore the (possibly stale/reordered) payload
	})
	if shouldPoll() {
		reconcile() // authoritative reseed at cycle start (catches changes during a reconnect gap)
	}
	// Cross-pod poller (#492): reconcile every interval while capture is active
	// until the cycle ctx is done. A reconcile error is logged inside reconcile
	// and the ticker keeps going.
	safego.Go(safego.WithLogger(ctx, log), safego.ComponentWireNPC, func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if shouldPoll() {
					reconcile()
				}
			}
		}
	})
	return unsub
}
