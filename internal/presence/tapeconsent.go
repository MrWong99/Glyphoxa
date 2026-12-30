package presence

import (
	"log/slog"

	"github.com/disgoorg/disgo/events"

	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

// ConsentButtons handles the audio-capture disclosure's Consent/Revoke buttons
// (covering both Session Recordings and Session Highlights) in the all/web
// topology (#306, ADR-0051, ADR-0081). A press writes (or deletes) the
// interacting Speaker's consent row, then routes [voiceevent.TapeConsentChanged]
// into the live Voice Session running the button's Campaign (#487) so that
// session's tape and active recorder reconcile, and confirms with an ephemeral
// reply. It delegates to [wirenpc.ApplyTapeConsentPressWithCleanup] so the
// standalone voice-mode client (which has no presence) answers the same buttons
// identically.
type ConsentButtons struct {
	store wirenpc.TapeConsentStore
	blobs wirenpc.BlobDeleter
	pub   wirenpc.TapeConsentPublisher
	log   *slog.Logger
}

// NewConsentButtons builds the handler over the consent store, optional blob
// deleter (for removing unpromoted Highlight Candidate blobs on revoke, #694),
// and the session-routing publisher (#487): pub is the *session.Registry, which
// routes the consent event onto the bus of whichever live session runs the
// button's Campaign (and, via Forward, onto the process bus stamped). A nil
// logger discards logs.
func NewConsentButtons(store wirenpc.TapeConsentStore, blobs wirenpc.BlobDeleter, pub wirenpc.TapeConsentPublisher, log *slog.Logger) *ConsentButtons {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &ConsentButtons{store: store, blobs: blobs, pub: pub, log: log}
}

// HandleComponent is the disgo component-interaction listener. It applies the
// consent change and, for a tape-consent button, replies ephemerally. A non-tape
// button is ignored (another component handler owns it), never answered here.
func (c *ConsentButtons) HandleComponent(e *events.ComponentInteractionCreate) {
	reply, cleanup, ok := wirenpc.ApplyTapeConsentPressWithCleanup(c.store, c.blobs, c.pub, c.log, e.Data.CustomID(), e.User().ID.String())
	if !ok {
		return // not a tape-consent button — leave it for whoever owns it
	}
	if err := e.CreateMessage(ephemeralMessage(reply, true)); err != nil {
		c.log.Warn("presence: reply to tape consent button", "err", err)
	}
	if cleanup != nil {
		cleanup()
	}
}
