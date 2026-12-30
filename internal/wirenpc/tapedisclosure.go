package wirenpc

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TapeConsentStore is the durable consent surface behind the buttons (#306): a row
// per (Campaign, Speaker) is the source of truth for consent. *storage.Store
// satisfies it. It embeds the read the tape reseeds from.
type TapeConsentStore interface {
	TapeConsentReader
	UpsertTapeConsent(ctx context.Context, campaignID uuid.UUID, discordUserID string) error
	DeleteTapeConsent(ctx context.Context, campaignID uuid.UUID, discordUserID string) error
}

// CandidateRevoker is an optional extension of [TapeConsentStore] (#694,
// ADR-0051 amendment): when a Speaker revokes Rollover Tape consent, still-
// unpromoted Highlight Candidates containing that Speaker's audio are removed
// immediately. Promoted Highlights are untouched. *storage.Store satisfies it.
type CandidateRevoker interface {
	TakeSpeakerCandidates(ctx context.Context, campaignID uuid.UUID, speakerID string) (keys []string, deleted int, err error)
}

// BlobDeleter deletes blob objects for revoked Highlight Candidates (#694).
// blob.Store satisfies it.
type BlobDeleter interface {
	Delete(ctx context.Context, key string) error
}

// Tape consent button custom-id scheme (#306, ADR-0051). The disclosure message
// wirenpc posts carries a Consent and a Revoke button; each button's custom id
// encodes the action and the Campaign it applies to, so the presence layer's
// component handler knows which Campaign to write consent for without any
// per-message state. Format: "gx:tape:{grant|revoke}:<campaign-uuid>".
const (
	tapeConsentCustomPrefix = "gx:tape:"
	tapeConsentGrant        = "grant"
	tapeConsentRevoke       = "revoke"
)

// tapeGrantCustomID / tapeRevokeCustomID build a button custom id for a Campaign.
func tapeGrantCustomID(campaignID uuid.UUID) string {
	return tapeConsentCustomPrefix + tapeConsentGrant + ":" + campaignID.String()
}

func tapeRevokeCustomID(campaignID uuid.UUID) string {
	return tapeConsentCustomPrefix + tapeConsentRevoke + ":" + campaignID.String()
}

// ParseTapeConsentCustomID parses a tape-consent button custom id, returning the
// Campaign it applies to and whether it is a grant (true) or revoke (false). ok is
// false for any custom id that is not a well-formed tape-consent id — the presence
// component handler ignores those (they belong to other component interactions).
func ParseTapeConsentCustomID(customID string) (campaignID uuid.UUID, granted, ok bool) {
	rest, found := strings.CutPrefix(customID, tapeConsentCustomPrefix)
	if !found {
		return uuid.Nil, false, false
	}
	action, idStr, found := strings.Cut(rest, ":")
	if !found {
		return uuid.Nil, false, false
	}
	switch action {
	case tapeConsentGrant:
		granted = true
	case tapeConsentRevoke:
		granted = false
	default:
		return uuid.Nil, false, false
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return uuid.Nil, false, false
	}
	return id, granted, true
}

// tapeDisclosureContent is the in-channel consent notice (ADR-0051): it tells the
// table the session may be recorded into a short rolling buffer for highlights,
// and that only speakers who press Consent are captured — nothing is recorded from
// anyone who does not opt in.
const tapeDisclosureContent = "**Session Highlights are enabled.** With your consent, this session's audio is " +
	"kept in a short (~2 minute) rolling buffer so memorable moments can be clipped for the GM's review. " +
	"Only players who press **Consent** have their audio kept — press it to opt in, or **Revoke** to opt out at any time. " +
	"No clip is shared anywhere unless the GM chooses to share it."

// The tape disclosure is no longer posted on its own: since #519 it rides the
// single session-start disclosure message (sessiondisclosure.go), which carries
// the always-on transcription notice and — for a tape-armed Campaign — this text
// plus the Consent/Revoke buttons.

// Consent reply text (#306, ADR-0081). Centralised here so both the all-mode
// presence handler and the voice-mode listener reply identically, covering both
// Session Recordings and Session Highlights.
const (
	tapeConsentGrantedReply = "You're now included in Session Recordings and Session Highlights for this campaign. You can press **Revoke** any time to opt out."
	tapeConsentRevokedReply = "You've opted out of Session Recordings and Session Highlights. Your audio won't be recorded going forward, anything already buffered is discarded, and any unpromoted highlight clips including your voice have been removed."
	tapeConsentFailedReply  = "Sorry — could not update your choice. Please try again."
)

// TapeConsentTimeout bounds a consent button's storage write. Both handlers
// (the all-mode presence and the voice-mode listener) reply only after the write,
// and Discord drops an interaction not answered within 3s, so the write gets
// the same 2.5s the slash-command dispatch allows a handler.
const TapeConsentTimeout = 2500 * time.Millisecond

// TapeConsentPublisher routes a consent event to the live Voice Session running a
// Campaign (#487): the presence/all-web topology wires *session.Registry so the
// event lands on THAT session's own bus — where the session-local tape wiring
// reconciles, and from where [voiceevent.Forward] stamps it onto the process bus.
// PublishToCampaign returns false when no live session runs the campaign (nothing
// to reconcile — the durable row still changed). The standalone voice-mode client
// wires [BusPublisher] over its single per-cycle session bus.
type TapeConsentPublisher interface {
	PublishToCampaign(campaignID uuid.UUID, e voiceevent.Event) bool
}

// BusPublisher adapts a single [voiceevent.Bus] to [TapeConsentPublisher] for the
// topologies that have exactly one session bus (the standalone voice-mode client,
// tests): it publishes onto the bus regardless of campaign and reports true. A nil
// bus reports false.
type BusPublisher struct{ Bus *voiceevent.Bus }

// PublishToCampaign publishes e onto the wrapped bus (campaign ignored — the bus
// IS the one session's bus) and reports whether a bus was present.
func (b BusPublisher) PublishToCampaign(_ uuid.UUID, e voiceevent.Event) bool {
	if b.Bus == nil {
		return false
	}
	b.Bus.Publish(e)
	return true
}

// revokedCandidateBlobDropTimeout bounds blob drops that follow deleting
// unpromoted Highlight Candidates on consent revocation (#694).
const revokedCandidateBlobDropTimeout = 10 * time.Second

// ApplyTapeConsent is the transport-agnostic core behind a consent button press
// (#306, ADR-0051), shared by the all-mode presence handler and the voice-mode
// client listener so both topologies behave identically. It parses the custom id,
// writes (or deletes) the Speaker's durable consent row, then publishes
// [voiceevent.TapeConsentChanged] via pub so the live tape reconciles — the DB
// write happens BEFORE the event (the MuteChanged ordering precedent), so a
// reactor that re-reads storage on the event always sees the change. pub routes
// the event to the session running the button's Campaign (#487); a nil pub, or no
// live session for the campaign, publishes nothing (the durable row still changed).
//
// On revocation, if store also implements [CandidateRevoker], still-unpromoted
// Highlight Candidates containing userID are deleted immediately (ADR-0051
// amendment, #694). Use [ApplyTapeConsentWithBlobs] (or [ApplyTapeConsentPress]
// + [DropRevokedCandidateBlobs]) when a [BlobDeleter] is wired so their backing
// blobs are removed promptly rather than waiting for the boot orphan sweep.
//
// ok is false for a custom id that is not a tape-consent button (the caller ignores
// it). A storage failure returns ok=true (the button WAS ours) with an apologetic
// reply and publishes nothing — the durable state did not change, so neither must
// the live tape — and is LOGGED here (the presser only sees "try again"; the
// operator needs the cause). A nil logger discards.
func ApplyTapeConsent(ctx context.Context, store TapeConsentStore, pub TapeConsentPublisher, now func() time.Time, log *slog.Logger, customID, userID string) (reply string, ok bool) {
	reply, _, _, ok = applyTapeConsent(ctx, store, pub, now, log, customID, userID)
	return reply, ok
}

// ApplyTapeConsentWithBlobs runs [ApplyTapeConsent] and, on revocation, drops
// the backing blobs of any deleted unpromoted Highlight Candidates (#694).
func ApplyTapeConsentWithBlobs(ctx context.Context, store TapeConsentStore, blobs BlobDeleter, pub TapeConsentPublisher, now func() time.Time, log *slog.Logger, customID, userID string) (reply string, ok bool) {
	reply, keys, campaignID, ok := applyTapeConsent(ctx, store, pub, now, log, customID, userID)
	if ok && len(keys) > 0 {
		DropRevokedCandidateBlobs(ctx, blobs, keys, campaignID, userID, log)
	}
	return reply, ok
}

func applyTapeConsent(ctx context.Context, store TapeConsentStore, pub TapeConsentPublisher, now func() time.Time, log *slog.Logger, customID, userID string) (reply string, blobKeys []string, campaignID uuid.UUID, ok bool) {
	campaignID, granted, ok := ParseTapeConsentCustomID(customID)
	if !ok {
		return "", nil, uuid.Nil, false
	}
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	if granted {
		if err := store.UpsertTapeConsent(ctx, campaignID, userID); err != nil {
			log.Error("tape: upsert consent", "campaign", campaignID, "speaker", userID, "err", err)
			return tapeConsentFailedReply, nil, campaignID, true
		}
	} else {
		if err := store.DeleteTapeConsent(ctx, campaignID, userID); err != nil {
			log.Error("tape: delete consent", "campaign", campaignID, "speaker", userID, "err", err)
			return tapeConsentFailedReply, nil, campaignID, true
		}
	}

	if pub != nil {
		pub.PublishToCampaign(campaignID, voiceevent.TapeConsentChanged{
			At:         now(),
			CampaignID: campaignID.String(),
			SpeakerID:  userID,
			Granted:    granted,
		})
	}
	if granted {
		return tapeConsentGrantedReply, nil, campaignID, true
	}

	// ADR-0051 amendment (#694): remove still-unpromoted Highlight Candidates
	// containing the revoking Speaker immediately. Promoted Highlights remain
	// untouched. Failure here is logged but does not undo the revocation: live
	// tape capture is already stopped and cleared.
	if revoker, hasRevoker := store.(CandidateRevoker); hasRevoker {
		keys, n, err := revoker.TakeSpeakerCandidates(ctx, campaignID, userID)
		if err != nil {
			log.Error("tape: revoke speaker highlight candidates", "campaign", campaignID, "speaker", userID, "err", err)
		} else if n > 0 {
			log.Info("tape: deleted unpromoted highlight candidates on consent revoke",
				"campaign", campaignID, "speaker", userID, "count", n)
			blobKeys = keys
		}
	}
	return tapeConsentRevokedReply, blobKeys, campaignID, true
}

// DropRevokedCandidateBlobs removes blob keys returned when revoking a
// Speaker's unpromoted Highlight Candidates (#694). Runs under a cancel-immune
// bounded timeout so a shutdown or interaction deadline does not strand blobs;
// any failed delete is logged and reclaimed by the boot orphan sweep.
func DropRevokedCandidateBlobs(ctx context.Context, blobs BlobDeleter, keys []string, campaignID uuid.UUID, userID string, log *slog.Logger) {
	if blobs == nil || len(keys) == 0 {
		return
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokedCandidateBlobDropTimeout)
	defer cancel()
	for _, k := range keys {
		if err := blobs.Delete(dropCtx, k); err != nil {
			log.Error("tape: delete revoked candidate blob failed; row is gone, boot orphan sweep will reclaim it",
				"campaign", campaignID, "speaker", userID, "key", k, "err", err)
		}
	}
}

// ApplyTapeConsentPress is [ApplyTapeConsent] for a live button press: the
// storage write runs under [TapeConsentTimeout], so a slow DB cannot outlive
// Discord's 3s interaction deadline (past it the reply fails and the presser
// sees "interaction failed"). A timed-out write answers with the apologetic
// reply like any other storage failure.
func ApplyTapeConsentPress(store TapeConsentStore, pub TapeConsentPublisher, log *slog.Logger, customID, userID string) (reply string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), TapeConsentTimeout)
	defer cancel()
	return ApplyTapeConsent(ctx, store, pub, time.Now, log, customID, userID)
}

// ApplyTapeConsentPressWithCleanup runs the live consent button write under
// [TapeConsentTimeout] and returns a post-reply cleanup callback that deletes
// any revoked candidate blobs AFTER the caller replies to Discord — keeping
// blob storage latency off Discord's 3-second interaction deadline (#694).
func ApplyTapeConsentPressWithCleanup(store TapeConsentStore, blobs BlobDeleter, pub TapeConsentPublisher, log *slog.Logger, customID, userID string) (reply string, cleanup func(), ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), TapeConsentTimeout)
	defer cancel()
	reply, keys, campaignID, ok := applyTapeConsent(ctx, store, pub, time.Now, log, customID, userID)
	if !ok {
		return "", nil, false
	}
	cleanup = func() {
		DropRevokedCandidateBlobs(context.Background(), blobs, keys, campaignID, userID, log)
	}
	return reply, cleanup, true
}

// tapeConsentListener builds the component-interaction listener the STANDALONE
// voice-mode client carries (#306, finding 5): with no boot-owned presence in that
// topology, the per-cycle client itself must answer the disclosure's buttons, or
// every press fails "interaction failed". It applies the consent change (write +
// publish on the same per-cycle bus the tape subscribes to) and replies ephemerally.
// A non-tape component is ignored. A nil store disables it (returns nil).
func tapeConsentListener(store TapeConsentStore, blobs BlobDeleter, bus *voiceevent.Bus, log *slog.Logger) func(*events.ComponentInteractionCreate) {
	if store == nil {
		return nil
	}
	return func(e *events.ComponentInteractionCreate) {
		defer safego.Recover(safego.WithLogger(context.Background(), log), safego.ComponentWireNPC)
		reply, cleanup, ok := ApplyTapeConsentPressWithCleanup(store, blobs, BusPublisher{Bus: bus}, log, e.Data.CustomID(), e.User().ID.String())
		if !ok {
			return
		}
		msg := discord.MessageCreate{Content: reply, Flags: discord.MessageFlagEphemeral, AllowedMentions: NoMentions()}
		if err := e.CreateMessage(msg); err != nil && log != nil {
			log.Warn("wirenpc: reply to tape consent button", "err", err)
		}
		if cleanup != nil {
			cleanup()
		}
	}
}
