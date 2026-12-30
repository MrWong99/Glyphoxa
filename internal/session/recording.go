package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// recordingDisclosureTimeout bounds the best-effort Discord channel disclosure
// posted on mid-session recording start when the session has not yet posted
// Consent/Revoke buttons (ADR-0081).
const recordingDisclosureTimeout = 2500 * time.Millisecond

// RecordingStore is the narrow persistence surface needed by session audio
// recordings (ADR-0081): the Recorder's own write/read methods, authoritative
// campaign consent seeding, and active-recording lookup. *storage.Store
// satisfies it.
type RecordingStore interface {
	recording.RecorderStore
	ListTapeConsent(ctx context.Context, campaignID uuid.UUID) ([]string, error)
	GetActiveRecordingForSession(ctx context.Context, voiceSessionID uuid.UUID) (storage.VoiceSessionRecording, error)
}

var _ RecordingStore = (*storage.Store)(nil)

// publishRecordingStarted publishes RecordingStateChanged{Active: true} on
// this session's bus.
func (as *activeSession) publishRecordingStarted(recID uuid.UUID, startedAt time.Time) {
	if as.bus == nil || recID == uuid.Nil {
		return
	}
	as.bus.Publish(voiceevent.RecordingStateChanged{
		At:          time.Now(),
		RecordingID: recID.String(),
		Active:      true,
		StartedAt:   startedAt,
		SessionID:   as.sessionID.String(),
	})
}

// publishRecordingStopped publishes RecordingStateChanged{Active: false} at
// most once per recording ID so explicit StopRecording publishes synchronously
// before returning while quota auto-stop still emits via WithOnStateChanged
// without ever double-publishing.
func (as *activeSession) publishRecordingStopped(recID uuid.UUID) {
	if as.bus == nil || recID == uuid.Nil {
		return
	}
	as.recPubMu.Lock()
	if _, already := as.stoppedRecordings[recID]; already {
		as.recPubMu.Unlock()
		return
	}
	as.stoppedRecordings[recID] = struct{}{}
	as.recPubMu.Unlock()

	as.bus.Publish(voiceevent.RecordingStateChanged{
		At:          time.Now(),
		RecordingID: recID.String(),
		Active:      false,
		SessionID:   as.sessionID.String(),
	})
}

// StartRecording starts GM-controlled Ogg/Opus audio recording for this live
// Voice Session (ADR-0081).
//
// Authoritative speaker consent is loaded from ListTapeConsent BEFORE arming
// capture (ADR-0051 fail-closed). If the session has not yet posted the
// in-channel Consent/Revoke buttons (for example when campaign.TapeArmed is
// false), a best-effort recording disclosure is posted with a bounded 2.5 s
// timeout; posting failure is logged as a warning and never aborts the
// strictly consent-gated capture.
func (l *LiveSession) StartRecording(ctx context.Context) (storage.VoiceSessionRecording, error) {
	var (
		rec            *recording.Recorder
		campaignID     uuid.UUID
		tenantID       uuid.UUID
		sessionID      uuid.UUID
		postDisclosure func(context.Context) error
	)
	if err := l.revalidate(func() {
		rec = l.as.recorder
		campaignID = l.as.campaignID
		tenantID = l.as.tenantID
		sessionID = l.as.sessionID
		postDisclosure = l.as.postRecordingDisclosure
		if l.as.idle != nil {
			l.as.idle.Mark()
		}
	}); err != nil {
		return storage.VoiceSessionRecording{}, err
	}
	if rec == nil || l.m.recordingStore == nil {
		return storage.VoiceSessionRecording{}, recording.ErrCodecUnavailable
	}
	if rec.IsRecording() {
		return storage.VoiceSessionRecording{}, recording.ErrAlreadyActive
	}

	started, err := rec.Start(ctx, recording.StartParams{
		TenantID:       tenantID,
		CampaignID:     campaignID,
		VoiceSessionID: sessionID,
		LoadConsent: func(lctx context.Context) ([]string, error) {
			consented, lerr := l.m.recordingStore.ListTapeConsent(lctx, campaignID)
			if lerr != nil {
				return nil, fmt.Errorf("session: load recording consent: %w", lerr)
			}
			// Revalidate after the DB round-trip so we never start a recorder
			// on a session that ended while loading consent.
			if rerr := l.revalidate(func() {
				postDisclosure = l.as.postRecordingDisclosure
			}); rerr != nil {
				return nil, rerr
			}
			return consented, nil
		},
		TTL: l.m.recordingTTL,
	})
	if err != nil {
		return storage.VoiceSessionRecording{}, err
	}

	// Best-effort in-channel consent disclosure when Consent/Revoke buttons
	// have not been posted yet in this session (e.g. TapeArmed == false).
	if !l.as.consentDisclosed.Load() {
		if postDisclosure == nil {
			l.m.log.Warn("session: recording started before Discord disclosure poster was bound; capture stays strictly consent-gated",
				"voice_session", sessionID, "campaign", campaignID, "recording", started.ID)
		} else {
			dctx, cancel := context.WithTimeout(ctx, recordingDisclosureTimeout)
			derr := postDisclosure(dctx)
			cancel()
			if derr != nil {
				l.m.log.Warn("session: post recording disclosure failed; capture stays strictly consent-gated",
					"err", derr, "voice_session", sessionID, "campaign", campaignID, "recording", started.ID)
			} else {
				l.as.consentDisclosed.Store(true)
			}
		}
	}

	return started, nil
}

// StopRecording cleanly stops the live Voice Session's active audio recording,
// flushes the final Ogg/Opus chunk with EOS, and emits
// RecordingStateChanged{Active: false} on the session bus.
func (l *LiveSession) StopRecording(ctx context.Context) (storage.VoiceSessionRecording, error) {
	var rec *recording.Recorder
	if err := l.revalidate(func() {
		rec = l.as.recorder
		if l.as.idle != nil {
			l.as.idle.Mark()
		}
	}); err != nil {
		return storage.VoiceSessionRecording{}, err
	}
	if rec == nil {
		return storage.VoiceSessionRecording{}, recording.ErrNotActive
	}

	stopped, err := rec.Stop(ctx)
	if stopped.ID != uuid.Nil {
		l.as.publishRecordingStopped(stopped.ID)
	}
	if err != nil {
		return stopped, err
	}
	return stopped, nil
}

// ActiveRecording returns this live Voice Session's currently active recording
// row, or false when no recording is active.
func (l *LiveSession) ActiveRecording(ctx context.Context) (storage.VoiceSessionRecording, bool, error) {
	var (
		rec       *recording.Recorder
		tenantID  uuid.UUID
		sessionID uuid.UUID
	)
	if err := l.revalidate(func() {
		rec = l.as.recorder
		tenantID = l.as.tenantID
		sessionID = l.as.sessionID
	}); err != nil {
		return storage.VoiceSessionRecording{}, false, nil
	}
	if rec == nil {
		return storage.VoiceSessionRecording{}, false, nil
	}
	recID, active := rec.ActiveRecordingID()
	if !active {
		return storage.VoiceSessionRecording{}, false, nil
	}
	if l.m.recordingStore == nil {
		return storage.VoiceSessionRecording{
			ID:             recID,
			TenantID:       tenantID,
			VoiceSessionID: sessionID,
			Status:         storage.RecordingStatusRecording,
		}, true, nil
	}
	row, err := l.m.recordingStore.GetRecording(ctx, tenantID, recID)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.VoiceSessionRecording{}, false, nil
	}
	if err != nil {
		return storage.VoiceSessionRecording{}, false, fmt.Errorf("session: load active recording %s: %w", recID, err)
	}
	if row.Status != storage.RecordingStatusRecording {
		return storage.VoiceSessionRecording{}, false, nil
	}
	return row, true, nil
}

// StartRecording routes to [LiveSession.StartRecording] on tenantID's active
// Voice Session; no live session returns [ErrNoActiveSession].
func (m *Manager) StartRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error) {
	l := m.Live(tenantID)
	if l == nil {
		return storage.VoiceSessionRecording{}, ErrNoActiveSession
	}
	return l.StartRecording(ctx)
}

// StopRecording routes to [LiveSession.StopRecording] on tenantID's active
// Voice Session; no live session returns [ErrNoActiveSession].
func (m *Manager) StopRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, error) {
	l := m.Live(tenantID)
	if l == nil {
		return storage.VoiceSessionRecording{}, ErrNoActiveSession
	}
	return l.StopRecording(ctx)
}

// ActiveRecording returns tenantID's currently active Voice Session recording,
// or false when no session or recording is active.
func (m *Manager) ActiveRecording(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSessionRecording, bool, error) {
	l := m.Live(tenantID)
	if l == nil {
		return storage.VoiceSessionRecording{}, false, nil
	}
	return l.ActiveRecording(ctx)
}
