package presence

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// /record start|stop|status (ADR-0081): GM-only grouped slash command that
// starts, stops (saving and returning listen + direct .ogg download links), or
// checks the status of a live Voice Session audio recording. Answered
// ephemerally so players aren't interrupted; Defers first so disclosure posting
// and split-mode relay to the hosting voice worker have time to finish cleanly.

const defaultRecordTTL = 7 * 24 * time.Hour

// RecordControl is the live-session recording surface /record needs: checking
// the Tenant's active session and starting, stopping, or inspecting its active
// audio recording. *session.Manager and *session.IntentControl satisfy it.
type RecordControl interface {
	Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error)
	StartRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error)
	StopRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error)
	ActiveRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, bool, error)
}

const (
	recordNotActiveReply     = "No recording is currently active in this voice session."
	recordUnavailableReply   = "Session recording is unavailable on this server (Opus audio encoding is not enabled)."
	recordQuotaExceededReply = "Cannot record right now: your workspace has reached its storage quota. Delete older recordings or highlights to free space."
	recordInactiveStatus     = "Not currently recording. Use /record start to begin recording this voice session."
)

// RecordCommand builds the GM-only `/record start`, `/record stop`, and
// `/record status` slash subcommands (ADR-0081).
//
// pool is the claim-plane relay for a session hosted by another worker (nil in
// -mode all), mirroring /clip and /scene. publicBaseURL is the public web app
// origin (e.g. "https://glyphoxa.com") used to build listen/download links on
// `/record stop`; when empty, `/record stop` directs the GM to Session →
// Recordings in the web app. ttl is the configured recording retention duration
// (defaulting to 7 days if <= 0).
func RecordCommand(mgr RecordControl, pool RecordControl, publicBaseURL string, ttl time.Duration) []Command {
	baseURL := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
	if ttl <= 0 {
		ttl = defaultRecordTTL
	}

	return []Command{
		{
			Path:        recordCommandGroup + " start",
			Description: "Start recording the live voice session audio.",
			GMOnly:      true,
			Handle: func(ctx context.Context, ic *Interaction) error {
				if err := ic.Defer(true); err != nil {
					return fmt.Errorf("presence: defer record start: %w", err)
				}
				ctl, active := recordSession(ctx, mgr, pool, ic.TenantID())
				if !active {
					return ic.ReplyEphemeral(noSessionReply)
				}
				rec, err := ctl.StartRecording(ctx, ic.TenantID())
				switch {
				case errors.Is(err, recording.ErrAlreadyActive), errors.Is(err, storage.ErrRecordingActive):
					existing, ok, _ := ctl.ActiveRecording(ctx, ic.TenantID())
					return ic.ReplyEphemeral(recordAlreadyActiveReply(existing, ok))
				case errors.Is(err, recording.ErrCodecUnavailable):
					return ic.ReplyEphemeral(recordUnavailableReply)
				case errors.Is(err, recording.ErrQuotaExceeded):
					return ic.ReplyEphemeral(recordQuotaExceededReply)
				}
				confirm := recordStartConfirmation(rec, ttl)
				if ctl == pool {
					return replyControlOutcome(ic, err, confirm)
				}
				if err != nil {
					return replyLocalControlError(ic, "record start", err)
				}
				return ic.ReplyEphemeral(confirm)
			},
		},
		{
			Path:        recordCommandGroup + " stop",
			Description: "Stop and save the active voice session recording.",
			GMOnly:      true,
			Handle: func(ctx context.Context, ic *Interaction) error {
				if err := ic.Defer(true); err != nil {
					return fmt.Errorf("presence: defer record stop: %w", err)
				}
				ctl, active := recordSession(ctx, mgr, pool, ic.TenantID())
				if !active {
					return ic.ReplyEphemeral(noSessionReply)
				}
				rec, err := ctl.StopRecording(ctx, ic.TenantID())
				switch {
				case errors.Is(err, recording.ErrNotActive):
					return ic.ReplyEphemeral(recordNotActiveReply)
				case errors.Is(err, recording.ErrCodecUnavailable):
					return ic.ReplyEphemeral(recordUnavailableReply)
				case errors.Is(err, recording.ErrQuotaExceeded):
					return ic.ReplyEphemeral(recordQuotaExceededReply)
				}
				confirm := recordStopConfirmation(rec, baseURL)
				if ctl == pool {
					return replyControlOutcome(ic, err, confirm)
				}
				if err != nil {
					return replyLocalControlError(ic, "record stop", err)
				}
				return ic.ReplyEphemeral(confirm)
			},
		},
		{
			Path:        recordCommandGroup + " status",
			Description: "Check whether the live voice session is currently recording.",
			GMOnly:      true,
			Handle: func(ctx context.Context, ic *Interaction) error {
				if err := ic.Defer(true); err != nil {
					return fmt.Errorf("presence: defer record status: %w", err)
				}
				ctl, active := recordSession(ctx, mgr, pool, ic.TenantID())
				if !active {
					return ic.ReplyEphemeral(noSessionReply)
				}
				rec, recActive, err := ctl.ActiveRecording(ctx, ic.TenantID())
				if err != nil {
					if ctl == pool {
						return replyControlOutcome(ic, err, "")
					}
					return replyLocalControlError(ic, "record status", err)
				}
				if !recActive {
					return ic.ReplyEphemeral(recordInactiveStatus)
				}
				return ic.ReplyEphemeral(recordStatusActiveReply(rec))
			},
		},
	}
}

func recordSession(ctx context.Context, local, pool RecordControl, tenantID uuid.UUID) (RecordControl, bool) {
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

func recordStartConfirmation(rec storage.VoiceSessionRecording, ttl time.Duration) string {
	effectiveTTL := ttl
	if !rec.ExpiresAt.IsZero() && !rec.StartedAt.IsZero() && rec.ExpiresAt.After(rec.StartedAt) {
		effectiveTTL = rec.ExpiresAt.Sub(rec.StartedAt)
	}
	return fmt.Sprintf(
		"Recording started. Only participants who pressed Consent on the channel disclosure (plus NPC/Butler voices) are recorded. Stop anytime with /record stop — recordings are kept for %s.",
		formatRecordTTL(effectiveTTL),
	)
}

func recordAlreadyActiveReply(rec storage.VoiceSessionRecording, ok bool) string {
	if ok && !rec.StartedAt.IsZero() {
		return fmt.Sprintf(
			"A recording is already running in this voice session (started %s ago). Use /record stop to finish and save it.",
			formatRecordDuration(time.Since(rec.StartedAt)),
		)
	}
	return "A recording is already running in this voice session. Use /record stop to finish and save it."
}

func recordStatusActiveReply(rec storage.VoiceSessionRecording) string {
	if !rec.StartedAt.IsZero() {
		return fmt.Sprintf(
			"Recording is active (started %s ago). Use /record stop to finish and save it.",
			formatRecordDuration(time.Since(rec.StartedAt)),
		)
	}
	return "Recording is active. Use /record stop to finish and save it."
}

func recordStopConfirmation(rec storage.VoiceSessionRecording, baseURL string) string {
	if rec.Status == storage.RecordingStatusFailed {
		if rec.LastError != "" {
			return fmt.Sprintf("Recording stopped, but no playable audio could be saved (%s).", rec.LastError)
		}
		return "Recording stopped, but no playable audio could be saved."
	}

	var dur time.Duration
	if rec.DurationMs > 0 {
		dur = time.Duration(rec.DurationMs) * time.Millisecond
	} else if rec.EndedAt != nil && !rec.StartedAt.IsZero() && rec.EndedAt.After(rec.StartedAt) {
		dur = rec.EndedAt.Sub(rec.StartedAt)
	}

	meta := []string{
		formatRecordDuration(dur),
		formatRecordBytes(rec.SizeBytes),
	}
	if !rec.ExpiresAt.IsZero() {
		meta = append(meta, "expires "+rec.ExpiresAt.UTC().Format("2006-01-02"))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Recording saved (%s).", strings.Join(meta, ", "))
	if baseURL != "" && rec.ID != uuid.Nil && rec.CampaignID != uuid.Nil {
		uiURL := fmt.Sprintf("%s/c/%s/session?session=%s&tab=recordings", baseURL, rec.CampaignID, rec.VoiceSessionID)
		dlURL := fmt.Sprintf("%s/api/v1/recordings/%s/audio?campaign=%s&download=1", baseURL, rec.ID, rec.CampaignID)
		fmt.Fprintf(&b, "\n• Listen & manage: %s", uiURL)
		fmt.Fprintf(&b, "\n• Direct download (.ogg): %s", dlURL)
	} else {
		b.WriteString(" Open Session → Recordings in the web app to listen, download, or manage it.")
	}
	if rec.LastError != "" {
		fmt.Fprintf(&b, "\nNote: %s", rec.LastError)
	}
	return b.String()
}

func formatRecordTTL(d time.Duration) string {
	if d <= 0 {
		d = defaultRecordTTL
	}
	if d >= 24*time.Hour && d%(24*time.Hour) == 0 {
		days := int(d / (24 * time.Hour))
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
	if d >= time.Hour && d%time.Hour == 0 {
		hours := int(d / time.Hour)
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	}
	return formatRecordDuration(d)
}

func formatRecordDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if d < time.Second {
		return "0s"
	}
	h := d / time.Hour
	d -= h * time.Hour
	m := d / time.Minute
	d -= m * time.Minute
	s := d / time.Second
	switch {
	case h > 0:
		return fmt.Sprintf("%dh %dm %ds", h, m, s)
	case m > 0:
		return fmt.Sprintf("%dm %ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

func formatRecordBytes(n int64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	if n < 0 {
		n = 0
	}
	switch {
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
