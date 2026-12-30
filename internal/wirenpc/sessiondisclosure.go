package wirenpc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
)

// Voice Session transcription disclosure (#519).
//
// Players at the table are data subjects who may never open the web app: the
// voice channel is the ONLY surface that reaches them. Transcription, however,
// is always-on for every Voice Session (ADR-0011/ADR-0040 — every utterance
// becomes Transcript Lines and Chunks persisted for the Campaign), and until
// now only the OPT-IN Rollover Tape disclosed anything (#306, ADR-0051).
//
// So on Voice Session start the Bot posts one disclosure to the bound text
// surface — the voice channel's own text chat, the same channel the tape
// disclosure uses. When the Campaign is also tape-armed the two are COMBINED
// into a single message (the consent buttons follow the transcription notice)
// rather than posted twice.
//
// Once per Voice Session, not once per reconnect cycle: [connectAndServe] runs
// again on every Discord reconnect (#44), and a channel filling with identical
// notices is its own kind of noise. [sessionOnce] carries that across the
// cycles of one Run.
//
// Best-effort for the session: a failed post is logged (with the remedy) and the
// session continues, and the post is tried again on the next reconnect cycle.
// Transcription is disclosed here, but it is not gated on the disclosure
// landing — the Campaign's GM accepted the terms when they created it.
//
// The legacy standalone paths (-mode voice, -hardcoded) post the same notice
// even though they wire no transcript persistence: an accepted OVER-claim —
// telling a dev channel it is transcribed when nothing is stored is harmless in
// the direction that matters, and those paths are not the SaaS topology.

// transcriptionDisclosureContent is the always-on part of the notice: what is
// captured, why it is kept, and who can read it back.
const transcriptionDisclosureContent = "**This session is being transcribed.** " +
	"Everything spoken in this voice channel is transcribed and stored for this campaign, so the GM can " +
	"search it and get recaps later. " +
	"It is also passed to the AI services that voice this campaign's characters, so they can follow the conversation. " +
	"Speak up if you would rather not be transcribed — the GM can end the session at any time. " +
	"After the session, short automatic notes on where each player character left off are written for the GM and that character's player."

// transcriptionDisclosure renders the notice, appending the deployment's
// privacy-policy URL when one is configured (GLYPHOXA_PRIVACY_POLICY_URL). A
// deployment that has not published a policy posts the notice without a link
// rather than a broken one — the disclosure itself is the point.
func transcriptionDisclosure(privacyPolicyURL string) string {
	if u := strings.TrimSpace(privacyPolicyURL); u != "" {
		return transcriptionDisclosureContent + " Privacy policy: <" + u + ">"
	}
	return transcriptionDisclosureContent
}

// recordingDisclosureContent is the in-channel notice posted when the GM
// starts an audio recording mid-session on a Campaign that did not already
// display the Consent/Revoke buttons at session start (ADR-0081).
const recordingDisclosureContent = "**Session audio recording has started.** " +
	"The GM is recording this voice session's audio (NPC and Butler voices are always included). " +
	"Only players who press **Consent** have their audio recorded — press **Consent** to opt in, or **Revoke** to opt out at any time."

// recordingDisclosure renders the mid-session recording notice, appending the
// deployment's privacy-policy URL when configured.
func recordingDisclosure(privacyPolicyURL string) string {
	if u := strings.TrimSpace(privacyPolicyURL); u != "" {
		return recordingDisclosureContent + " Privacy policy: <" + u + ">"
	}
	return recordingDisclosureContent
}

// sessionDisclosureContent is the ONE message posted at Voice Session start: the
// transcription notice, plus — when the Campaign is tape-armed — the Rollover
// Tape's consent disclosure beneath it (#306). The caller attaches the tape's
// Consent/Revoke buttons under exactly the same condition, so a tape-armed
// session still gets its consent flow, in one message instead of two.
func sessionDisclosureContent(privacyPolicyURL string, tapeArmed bool) string {
	content := transcriptionDisclosure(privacyPolicyURL)
	if tapeArmed {
		content += "\n\n" + tapeDisclosureContent
	}
	return content
}

// disclosurePostTimeout bounds the disclosure's REST call. The cycle posts it
// inline, so a Discord REST that never answers must not pin the cycle.
const disclosurePostTimeout = 10 * time.Second

// NoMentions is the AllowedMentions every Bot message carries: an empty parse
// list and no allowed ids, so nothing in the content pings anyone. Messages
// carry transcript-, LLM- or config-derived text, and an "@everyone" (or a
// user/role mention) in it must not reach the server. Discord parses every
// mention when allowed_mentions is absent, so it must be set explicitly.
func NoMentions() *discord.AllowedMentions {
	return &discord.AllowedMentions{Parse: []discord.AllowedMentionType{}}
}

// disclosureMessage builds the session-start disclosure message.
// withConsentButtons attaches the tape's Consent/Revoke action row (#306) — the
// buttons are stateless (the Campaign rides their custom ids), so the single
// message stays interactive for the whole session, including across reconnects.
//
// nonce, when set, is sent with enforce_nonce: Discord then answers a repeat
// of the same nonce from the Bot with the message it already created instead
// of posting a second one, so a retry after a post whose response was lost
// (it landed, we never heard) does not double the notice.
func disclosureMessage(campaignID uuid.UUID, content string, withConsentButtons bool, nonce string) discord.MessageCreate {
	msg := discord.MessageCreate{Content: content, AllowedMentions: NoMentions(), Nonce: nonce, EnforceNonce: nonce != ""}
	if withConsentButtons {
		msg.Components = []discord.LayoutComponent{
			discord.NewActionRow(
				discord.NewPrimaryButton("Consent", tapeGrantCustomID(campaignID)),
				discord.NewDangerButton("Revoke", tapeRevokeCustomID(campaignID)),
			),
		}
	}
	return msg
}

// postSessionDisclosure posts the session-start disclosure to the voice
// channel's text chat, bounded by ctx.
//
// It is a package var so tests substitute a spy and connectAndServe stays free
// of a live Discord REST.
var postSessionDisclosure = func(ctx context.Context, client *bot.Client, channel snowflake.ID, campaignID uuid.UUID, content string, withConsentButtons bool, nonce string) error {
	if _, err := client.Rest.CreateMessage(channel, disclosureMessage(campaignID, content, withConsentButtons, nonce), rest.WithCtx(ctx)); err != nil {
		return fmt.Errorf("wirenpc: post session disclosure: %w", err)
	}
	return nil
}

// disclosureFailureRemedy is the operator-facing next step for a failed
// disclosure post. A permission rejection (403, or Discord's 50001 Missing
// Access / 50013 Missing Permissions) is the common one: the Bot was added with
// an invite that predates Send Messages, or the channel denies it.
func disclosureFailureRemedy(err error) string {
	var restErr *rest.Error
	if errors.As(err, &restErr) {
		forbidden := restErr.Response != nil && restErr.Response.StatusCode == http.StatusForbidden
		if forbidden || restErr.Code == rest.JSONErrorCodeMissingAccess || restErr.Code == rest.JSONErrorCodeLackPermissionsToPerformAction {
			return "give the Bot the View Channel and Send Messages permissions on this voice channel's text chat " +
				"(or re-add it with the invite link on the Configuration screen); retried on the next reconnect"
		}
	}
	return "retried on the next reconnect"
}

// discloseSession posts the session-start disclosure ONCE per Voice Session
// (#519): the always-on transcription notice, plus the Rollover Tape's consent
// disclosure and buttons when the Campaign is armed (#306), as a single message
// on the voice channel's text chat. Best-effort for the session — a failed post
// is logged and the session continues serving; capture stays consent-gated
// either way — but the guard arms only once a post LANDS, so a failure is tried
// again on the next reconnect cycle.
//
// A Planning Call ([Config.planning], ADR-0074) posts its own notice through the
// same guard instead ([planningDisclosure]): nothing it hears becomes a
// Transcript, so the transcription notice would be false, and it has no tape, so
// there are never consent buttons.
func discloseSession(ctx context.Context, client *bot.Client, channel snowflake.ID, cfg Config, disclosed *sessionOnce, log *slog.Logger) {
	disclosed.do(func() bool {
		tapeArmed := cfg.Tape != nil
		content := sessionDisclosureContent(cfg.PrivacyPolicyURL, tapeArmed)
		failure := "players were not shown the transcription notice: posting it to the voice channel's text chat failed"
		if cfg.planning != nil {
			tapeArmed = false
			content = planningDisclosure(cfg.PrivacyPolicyURL, cfg.planning.call.OpenToAll)
			failure = "the voice channel was not shown the planning call notice: posting it to the channel's text chat failed"
		}
		postCtx, cancel := context.WithTimeout(ctx, disclosurePostTimeout)
		defer cancel()
		if err := postSessionDisclosure(postCtx, client, channel, cfg.CampaignID, content, tapeArmed, disclosed.nonceValue()); err != nil {
			log.Error(failure,
				"err", err, "channel", channel, "campaign", cfg.CampaignID, "tape_armed", tapeArmed,
				"remedy", disclosureFailureRemedy(err))
			return false
		}
		if tapeArmed {
			if disclosed != nil {
				disclosed.consentDisclosed.Store(true)
			}
			if cfg.OnConsentDisclosed != nil {
				cfg.OnConsentDisclosed()
			}
		}
		return true
	})
}

// PostRecordingDisclosure posts the in-channel audio recording consent
// disclosure (with the campaign's Consent and Revoke buttons) to the voice
// channel's text chat. If consentDisclosed is non-nil and already true, it is a
// no-op; on success it marks consentDisclosed true.
func PostRecordingDisclosure(ctx context.Context, client *bot.Client, channel snowflake.ID, campaignID uuid.UUID, privacyPolicyURL string, consentDisclosed *atomic.Bool, log *slog.Logger) error {
	return postRecordingDisclosureWithNonce(ctx, client, channel, campaignID, privacyPolicyURL, "", consentDisclosed, log)
}

func postRecordingDisclosureWithNonce(ctx context.Context, client *bot.Client, channel snowflake.ID, campaignID uuid.UUID, privacyPolicyURL, nonce string, consentDisclosed *atomic.Bool, log *slog.Logger) error {
	if consentDisclosed != nil && consentDisclosed.Load() {
		return nil
	}
	content := recordingDisclosure(privacyPolicyURL)
	if err := postSessionDisclosure(ctx, client, channel, campaignID, content, true, nonce); err != nil {
		if log != nil {
			log.Warn("players were not shown the recording consent notice: posting it to the voice channel's text chat failed",
				"err", err, "channel", channel, "campaign", campaignID,
				"remedy", disclosureFailureRemedy(err))
		}
		return err
	}
	if consentDisclosed != nil {
		consentDisclosed.Store(true)
	}
	return nil
}

// bindRecordingDisclosure returns a cycle-scoped closure that posts the
// recording consent disclosure over this cycle's borrowed Discord client and
// voice channel text chat, deduplicated per session via disclosed.
func bindRecordingDisclosure(client *bot.Client, channel snowflake.ID, cfg Config, disclosed *sessionOnce, log *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		var flag *atomic.Bool
		var nonce string
		if disclosed != nil {
			flag = &disclosed.consentDisclosed
			nonce = disclosed.recordingNonceValue()
		}
		if err := postRecordingDisclosureWithNonce(ctx, client, channel, cfg.CampaignID, cfg.PrivacyPolicyURL, nonce, flag, log); err != nil {
			return err
		}
		if cfg.OnConsentDisclosed != nil {
			cfg.OnConsentDisclosed()
		}
		return nil
	}
}

// sessionOnce guards a once-per-Voice-Session side effect across the reconnect
// cycles of one [Run] (#519). Run owns the value and hands a pointer to each
// cycle; cycles are strictly sequential on one goroutine (runWithReconnect), so
// no lock is needed for done/nonce. consentDisclosed and recNonce are also
// accessed from StartRecording on another goroutine, so they are synchronized.
// A nil receiver never fires — the paths that build a cycle outside Run stay
// unchanged.
type sessionOnce struct {
	done  bool
	nonce string // one per Voice Session, shared by every retry (see disclosureMessage)

	consentDisclosed atomic.Bool
	recNonceMu       sync.Mutex
	recNonce         string
}

// recordingNonceValue mints a dedicated nonce for the mid-session recording
// disclosure (distinct from nonceValue so Discord's enforce_nonce never
// deduplicates it against the session-start transcription notice).
func (o *sessionOnce) recordingNonceValue() string {
	if o == nil {
		return ""
	}
	o.recNonceMu.Lock()
	defer o.recNonceMu.Unlock()
	if o.recNonce == "" {
		var b [10]byte
		_, _ = rand.Read(b[:])
		o.recNonce = hex.EncodeToString(b[:])
	}
	return o.recNonce
}

// nonceValue is this session's disclosure nonce, minted on first use: 20 hex
// characters, inside Discord's 25-character nonce limit. A nil guard has none.
func (o *sessionOnce) nonceValue() string {
	if o == nil {
		return ""
	}
	if o.nonce == "" {
		var b [10]byte
		_, _ = rand.Read(b[:])
		o.nonce = hex.EncodeToString(b[:])
	}
	return o.nonce
}

// do runs f until it reports success, once per reconnect cycle at most: the
// guard arms only when f returns true, so a disclosure Discord rejected is
// retried on the next cycle (players must see it), while one that landed is
// never repeated. Cycles are backed off, so a persistent rejection costs one
// attempt per reconnect, not a spam loop. A post that landed but whose answer
// was lost is retried with the same nonce, which Discord deduplicates for a
// few minutes; only a reconnect later than that could still post it twice.
func (o *sessionOnce) do(f func() bool) {
	if o == nil || o.done {
		return
	}
	o.done = f()
}
