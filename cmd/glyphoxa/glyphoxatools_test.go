package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type stubSessionControl struct {
	activeVS      storage.VoiceSession
	active        bool
	activeErr     error
	setSceneSt    session.SceneState
	activeRec     storage.VoiceSessionRecording
	hasActiveRec  bool
	startRec      storage.VoiceSessionRecording
	startRecErr   error
	stopRec       storage.VoiceSessionRecording
	stopRecErr    error
	startRecCalls *int
	stopRecCalls  *int
}

func (s stubSessionControl) Start(context.Context, uuid.UUID, uuid.UUID, string) (storage.VoiceSession, error) {
	return storage.VoiceSession{}, nil
}
func (s stubSessionControl) Stop(context.Context, uuid.UUID) (storage.VoiceSession, error) {
	return storage.VoiceSession{}, nil
}
func (s stubSessionControl) Active(context.Context, uuid.UUID) (storage.VoiceSession, bool, error) {
	return s.activeVS, s.active, s.activeErr
}
func (s stubSessionControl) SetAgentMute(context.Context, uuid.UUID, string, bool) ([]string, error) {
	return nil, nil
}
func (s stubSessionControl) SetAllMute(context.Context, uuid.UUID, bool) ([]string, error) {
	return nil, nil
}
func (s stubSessionControl) MutedAgentIDs(uuid.UUID) []string { return nil }
func (s stubSessionControl) Spend(uuid.UUID) spend.Status     { return spend.Status{} }
func (s stubSessionControl) IsCampaignLive(uuid.UUID) bool    { return false }
func (s stubSessionControl) ReplayHighlight(context.Context, uuid.UUID, string) error {
	return nil
}
func (s stubSessionControl) SetStandIn(context.Context, uuid.UUID, string, bool) ([]string, error) {
	return nil, nil
}
func (s stubSessionControl) SayAs(context.Context, uuid.UUID, string, string) error { return nil }
func (s stubSessionControl) DirectAs(context.Context, uuid.UUID, string, string, int) error {
	return nil
}
func (s stubSessionControl) SpeakAsButler(context.Context, uuid.UUID, string) error { return nil }
func (s stubSessionControl) SetScene(context.Context, uuid.UUID, string) (session.SceneState, error) {
	return s.setSceneSt, nil
}
func (s stubSessionControl) Scene(uuid.UUID) (session.SceneState, bool) {
	return session.SceneState{}, false
}
func (s stubSessionControl) ClipHighlight(context.Context, uuid.UUID, int) (session.ClipResult, error) {
	return session.ClipResult{}, nil
}
func (s stubSessionControl) StartRecording(context.Context, uuid.UUID) (storage.VoiceSessionRecording, error) {
	if s.startRecCalls != nil {
		*s.startRecCalls++
	}
	return s.startRec, s.startRecErr
}
func (s stubSessionControl) StopRecording(context.Context, uuid.UUID) (storage.VoiceSessionRecording, error) {
	if s.stopRecCalls != nil {
		*s.stopRecCalls++
	}
	return s.stopRec, s.stopRecErr
}
func (s stubSessionControl) ActiveRecording(context.Context, uuid.UUID) (storage.VoiceSessionRecording, bool, error) {
	return s.activeRec, s.hasActiveRec, nil
}
func (s stubSessionControl) ActiveVoiceChannelID(uuid.UUID) (string, bool) { return "", false }
func (s stubSessionControl) BoundCampaign(context.Context, uuid.UUID) (uuid.UUID, bool, error) {
	return uuid.Nil, false, nil
}

func TestSessionControlAdapter_SplitModeSwitchSceneAndActiveErr(t *testing.T) {
	tenantID, campaignID, sceneID := uuid.New(), uuid.New(), uuid.New()
	ctl := stubSessionControl{
		activeVS: storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID},
		active:   true,
		setSceneSt: session.SceneState{
			Active: &session.ActiveScene{ID: sceneID.String(), Name: "Harbour"},
		},
	}
	adapter := newSessionControlAdapter(nil, ctl)
	st, err := adapter.SwitchScene(context.Background(), tenantID, campaignID, uuid.NullUUID{UUID: sceneID, Valid: true})
	if err != nil {
		t.Fatalf("SwitchScene: %v", err)
	}
	if st.SceneID != sceneID.String() || st.SceneName != "Harbour" {
		t.Fatalf("SwitchScene backfilled state = %+v, want scene %s / Harbour", st, sceneID)
	}

	boom := errors.New("db unreachable")
	errAdapter := newSessionControlAdapter(nil, stubSessionControl{activeErr: boom})
	if _, err := errAdapter.GetSessionState(context.Background(), tenantID, campaignID); !errors.Is(err, boom) {
		t.Fatalf("GetSessionState error = %v, want %v", err, boom)
	}
}

func TestMapSessionControlErr(t *testing.T) {
	cases := []struct {
		in   error
		want error
	}{
		{session.ErrNoActiveSession, glyphoxatools.ErrNoLiveSession},
		{session.ErrAgentNotInCampaign, glyphoxatools.ErrNotFound},
		{session.ErrSceneNotFound, glyphoxatools.ErrNotFound},
		{session.ErrCharacterNotInCampaign, glyphoxatools.ErrNotFound},
		{session.ErrStandInNoConsent, glyphoxatools.ErrConsentRequired},
		{session.ErrStandInVoiceless, glyphoxatools.ErrInvalidArgs},
		{session.ErrStandInNoEntry, glyphoxatools.ErrInvalidArgs},
		{session.ErrStandInNameCollision, glyphoxatools.ErrInvalidArgs},
		{session.ErrStandInNoticeFailed, glyphoxatools.ErrSessionControlUnavailable},
		{session.ErrControlPending, glyphoxatools.ErrSessionControlUnavailable},
	}
	for _, tc := range cases {
		if got := mapSessionControlErr(tc.in); !errors.Is(got, tc.want) {
			t.Errorf("mapSessionControlErr(%v) = %v, want errors.Is %v", tc.in, got, tc.want)
		}
	}
}

func TestSessionControlAdapter_SetRecordingAndGetSessionState(t *testing.T) {
	tenantID, campaignID, recID := uuid.New(), uuid.New(), uuid.New()
	startedAt := time.Date(2026, 6, 1, 18, 0, 0, 0, time.UTC)
	endedAt := startedAt.Add(25 * time.Minute)
	expiresAt := endedAt.Add(7 * 24 * time.Hour)

	var starts, stops int
	ctl := stubSessionControl{
		activeVS: storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID, StartedAt: startedAt},
		active:   true,
		activeRec: storage.VoiceSessionRecording{
			ID:        recID,
			StartedAt: startedAt,
		},
		hasActiveRec: true,
		startRec: storage.VoiceSessionRecording{
			ID:        recID,
			StartedAt: startedAt,
			ExpiresAt: startedAt.Add(7 * 24 * time.Hour),
		},
		stopRec: storage.VoiceSessionRecording{
			ID:         recID,
			StartedAt:  startedAt,
			EndedAt:    &endedAt,
			DurationMs: int64((25 * time.Minute).Milliseconds()),
			SizeBytes:  1_234_567,
			ExpiresAt:  expiresAt,
		},
		startRecCalls: &starts,
		stopRecCalls:  &stops,
	}
	adapter := newSessionControlAdapter(nil, ctl)

	state, err := adapter.GetSessionState(context.Background(), tenantID, campaignID)
	if err != nil {
		t.Fatalf("GetSessionState: %v", err)
	}
	if !state.RecordingActive || state.RecordingID != recID.String() || state.RecordingStartedAt == nil || !state.RecordingStartedAt.Equal(startedAt) {
		t.Fatalf("GetSessionState recording fields = %+v, want active %s at %v", state, recID, startedAt)
	}

	gotStart, err := adapter.SetRecording(context.Background(), tenantID, campaignID, true)
	if err != nil {
		t.Fatalf("SetRecording(true): %v", err)
	}
	if starts != 1 || stops != 0 || !gotStart.Active || gotStart.RecordingID != recID.String() || gotStart.StartedAt == nil || !gotStart.StartedAt.Equal(startedAt) {
		t.Fatalf("SetRecording(true) = %+v (starts=%d stops=%d)", gotStart, starts, stops)
	}

	gotStop, err := adapter.SetRecording(context.Background(), tenantID, campaignID, false)
	if err != nil {
		t.Fatalf("SetRecording(false): %v", err)
	}
	if starts != 1 || stops != 1 || gotStop.Active || gotStop.RecordingID != recID.String() ||
		gotStop.DurationMs != int64((25*time.Minute).Milliseconds()) || gotStop.SizeBytes != 1_234_567 ||
		gotStop.EndedAt == nil || !gotStop.EndedAt.Equal(endedAt) ||
		gotStop.ExpiresAt == nil || !gotStop.ExpiresAt.Equal(expiresAt) {
		t.Fatalf("SetRecording(false) = %+v (starts=%d stops=%d)", gotStop, starts, stops)
	}

	t.Run("no live session returns ErrNoLiveSession", func(t *testing.T) {
		idleAdapter := newSessionControlAdapter(nil, stubSessionControl{active: false})
		if _, err := idleAdapter.SetRecording(context.Background(), tenantID, campaignID, true); !errors.Is(err, glyphoxatools.ErrNoLiveSession) {
			t.Fatalf("SetRecording idle error = %v, want ErrNoLiveSession", err)
		}
	})

	t.Run("recording errors preserve sentinel identity", func(t *testing.T) {
		for _, want := range []error{recording.ErrAlreadyActive, recording.ErrNotActive, recording.ErrCodecUnavailable, recording.ErrQuotaExceeded} {
			errCtl := stubSessionControl{
				activeVS:    storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID},
				active:      true,
				startRecErr: want,
			}
			if _, err := newSessionControlAdapter(nil, errCtl).SetRecording(context.Background(), tenantID, campaignID, true); !errors.Is(err, want) {
				t.Errorf("SetRecording error = %v, want errors.Is %v", err, want)
			}
		}
		pendingCtl := stubSessionControl{
			activeVS:   storage.VoiceSession{ID: uuid.New(), CampaignID: campaignID},
			active:     true,
			stopRecErr: session.ErrControlPending,
		}
		if _, err := newSessionControlAdapter(nil, pendingCtl).SetRecording(context.Background(), tenantID, campaignID, false); !errors.Is(err, glyphoxatools.ErrSessionControlUnavailable) {
			t.Errorf("SetRecording control_pending error = %v, want ErrSessionControlUnavailable", err)
		}
	})
}
