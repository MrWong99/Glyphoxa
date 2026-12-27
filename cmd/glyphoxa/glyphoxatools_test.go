package main

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type stubSessionControl struct {
	activeVS   storage.VoiceSession
	active     bool
	activeErr  error
	setSceneSt session.SceneState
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
