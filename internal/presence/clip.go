package presence

import (
	"context"
	"errors"
	"fmt"

	"github.com/disgoorg/disgo/discord"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// /clip [seconds] (#694): GM-only flat slash command that cuts the last 15–120
// seconds (default 45s) of consented audio from the live Rollover Tape as a
// Highlight Candidate. Answered ephemerally so players aren't interrupted;
// Defers first so split-mode relay to the hosting voice worker has time to
// finish cleanly.

// ClipControl is the live half /clip needs: the Tenant's active session and
// manual highlight clipping. *session.Manager and *session.IntentControl
// satisfy it.
type ClipControl interface {
	Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error)
	ClipHighlight(ctx context.Context, tenantID uuid.UUID, seconds int) (session.ClipResult, error)
}

var (
	_ ClipControl = (*session.Manager)(nil)
	_ ClipControl = (*session.IntentControl)(nil)
)

const (
	clipTapeDisabledReply = "Session Highlights rollover tape is disabled for this campaign. Enable it in Campaign settings to clip moments."
	clipNoAudioReply      = "No consented audio is buffered in that window yet. Players must press Consent on the session disclosure message first."
)

// ClipCommand builds the flat GM-only /clip [seconds] slash command (#694).
// pool is the claim-plane relay for a session another worker hosts (nil in
// -mode all), mirroring /scene and /standin.
func ClipCommand(mgr ClipControl, pool ClipControl) Command {
	minVal := highlight.MinClipSeconds
	maxVal := highlight.MaxClipSeconds
	return Command{
		Path:        "clip",
		Description: "Clip the last 15–120 seconds of consented audio as a Highlight Candidate.",
		GMOnly:      true,
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionInt{
				Name:        "seconds",
				Description: "Seconds of recent audio to clip (15–120, default 45).",
				Required:    false,
				MinValue:    &minVal,
				MaxValue:    &maxVal,
			},
		},
		Handle: func(ctx context.Context, ic *Interaction) error {
			if err := ic.Defer(true); err != nil {
				return fmt.Errorf("presence: defer clip: %w", err)
			}
			ctl, active := clipSession(ctx, mgr, pool, ic.TenantID())
			if !active {
				return ic.ReplyEphemeral(noSessionReply)
			}
			seconds := 0
			if v, ok := ic.Int("seconds"); ok {
				seconds = int(v)
			}
			res, err := ctl.ClipHighlight(ctx, ic.TenantID(), seconds)
			switch {
			case errors.Is(err, session.ErrTapeDisabled):
				return ic.ReplyEphemeral(clipTapeDisabledReply)
			case errors.Is(err, session.ErrNoConsentedAudio):
				return ic.ReplyEphemeral(clipNoAudioReply)
			}
			if ctl == pool {
				return replyControlOutcome(ic, err, clipConfirmation(res.Seconds))
			}
			if err != nil {
				return replyLocalControlError(ic, "clip", err)
			}
			return ic.ReplyEphemeral(clipConfirmation(res.Seconds))
		},
	}
}

func clipSession(ctx context.Context, local, pool ClipControl, tenantID uuid.UUID) (ClipControl, bool) {
	if local != nil {
		if _, active, err := local.Active(ctx, tenantID); err == nil && active {
			return local, true
		}
	}
	if pool == nil {
		return nil, false
	}
	if _, active, err := pool.Active(ctx, tenantID); err == nil && active {
		return pool, true
	}
	return nil, false
}

func clipConfirmation(seconds int) string {
	return fmt.Sprintf("Clipped the last %d seconds as a Highlight Candidate. Review it in the Session screen.", seconds)
}
