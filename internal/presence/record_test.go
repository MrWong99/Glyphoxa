package presence

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeRecordControl struct {
	active       bool
	tenantID     uuid.UUID
	startRec     storage.VoiceSessionRecording
	startErr     error
	stopRec      storage.VoiceSessionRecording
	stopErr      error
	activeRec    storage.VoiceSessionRecording
	activeRecOK  bool
	activeRecErr error

	startHits  int
	stopHits   int
	statusHits int
}

func (f *fakeRecordControl) Active(_ context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	if !f.active || tenantID != f.tenantID {
		return storage.VoiceSession{}, false, nil
	}
	return storage.VoiceSession{ID: uuid.New()}, true, nil
}

func (f *fakeRecordControl) StartRecording(_ context.Context, _ uuid.UUID) (storage.VoiceSessionRecording, error) {
	f.startHits++
	return f.startRec, f.startErr
}

func (f *fakeRecordControl) StopRecording(_ context.Context, _ uuid.UUID) (storage.VoiceSessionRecording, error) {
	f.stopHits++
	return f.stopRec, f.stopErr
}

func (f *fakeRecordControl) ActiveRecording(_ context.Context, _ uuid.UUID) (storage.VoiceSessionRecording, bool, error) {
	f.statusHits++
	return f.activeRec, f.activeRecOK, f.activeRecErr
}

func recordIC(tenantID uuid.UUID, resp *fakeResponder) *Interaction {
	return &Interaction{
		guildID:  testGuild,
		userID:   operatorID,
		tenantID: tenantID,
		opts:     fakeOpts{},
		resp:     resp,
	}
}

func findRecordCmd(t *testing.T, cmds []Command, path string) Command {
	t.Helper()
	for _, c := range cmds {
		if c.Path == path {
			return c
		}
	}
	t.Fatalf("command %q not found in %+v", path, cmds)
	return Command{}
}

func TestRecordCommand_SurfaceAndStartStopStatusHappyPaths(t *testing.T) {
	now := time.Now().UTC()
	recID := uuid.New()
	campaignID := uuid.New()
	sessionID := uuid.New()
	ended := now.Add(3*time.Minute + 42*time.Second)
	expires := time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC)

	ctl := &fakeRecordControl{
		active:   true,
		tenantID: tenantA,
		startRec: storage.VoiceSessionRecording{
			ID:             recID,
			CampaignID:     campaignID,
			VoiceSessionID: sessionID,
			Status:         storage.RecordingStatusRecording,
			StartedAt:      now,
			ExpiresAt:      now.Add(7 * 24 * time.Hour),
		},
		stopRec: storage.VoiceSessionRecording{
			ID:             recID,
			CampaignID:     campaignID,
			VoiceSessionID: sessionID,
			Status:         storage.RecordingStatusReady,
			StartedAt:      now,
			EndedAt:        &ended,
			DurationMs:     (3*time.Minute + 42*time.Second).Milliseconds(),
			SizeBytes:      1_572_864, // 1.5 MB
			ExpiresAt:      expires,
		},
		activeRec: storage.VoiceSessionRecording{
			ID:        recID,
			StartedAt: now.Add(-5 * time.Minute),
			Status:    storage.RecordingStatusRecording,
		},
		activeRecOK: true,
	}

	cmds := RecordCommand(ctl, nil, "https://glyphoxa.com/", 7*24*time.Hour)
	if len(cmds) != 3 {
		t.Fatalf("len(RecordCommand) = %d, want 3", len(cmds))
	}
	for _, c := range cmds {
		if !c.GMOnly {
			t.Errorf("command %q must be GMOnly", c.Path)
		}
	}

	// /record start
	startCmd := findRecordCmd(t, cmds, "record start")
	startResp := &fakeResponder{}
	if err := startCmd.Handle(context.Background(), recordIC(tenantA, startResp)); err != nil {
		t.Fatalf("record start: %v", err)
	}
	r := sceneReply(t, startResp)
	if !r.ephemeral {
		t.Errorf("record start reply must be ephemeral")
	}
	for _, want := range []string{"Recording started", "Consent", "NPC/Butler", "7 days", "/record stop"} {
		if !strings.Contains(r.content, want) {
			t.Errorf("record start reply missing %q: %q", want, r.content)
		}
	}

	// /record status (active)
	statusCmd := findRecordCmd(t, cmds, "record status")
	statusResp := &fakeResponder{}
	if err := statusCmd.Handle(context.Background(), recordIC(tenantA, statusResp)); err != nil {
		t.Fatalf("record status active: %v", err)
	}
	sr := sceneReply(t, statusResp)
	if !sr.ephemeral || !strings.Contains(sr.content, "Recording is active") || !strings.Contains(sr.content, "ago") {
		t.Errorf("record status active reply = %+v", sr)
	}

	// /record status (inactive)
	ctl.activeRecOK = false
	statusResp2 := &fakeResponder{}
	if err := statusCmd.Handle(context.Background(), recordIC(tenantA, statusResp2)); err != nil {
		t.Fatalf("record status inactive: %v", err)
	}
	sr2 := sceneReply(t, statusResp2)
	if !sr2.ephemeral || !strings.Contains(sr2.content, "Not currently recording") {
		t.Errorf("record status inactive reply = %+v", sr2)
	}

	// /record stop (with publicBaseURL -> BOTH web UI link and direct .ogg download link)
	stopCmd := findRecordCmd(t, cmds, "record stop")
	stopResp := &fakeResponder{}
	if err := stopCmd.Handle(context.Background(), recordIC(tenantA, stopResp)); err != nil {
		t.Fatalf("record stop: %v", err)
	}
	st := sceneReply(t, stopResp)
	if !st.ephemeral {
		t.Errorf("record stop reply must be ephemeral")
	}
	wantUI := "https://glyphoxa.com/c/" + campaignID.String() + "/session?session=" + sessionID.String() + "&tab=recordings"
	wantDL := "https://glyphoxa.com/api/v1/recordings/" + recID.String() + "/audio?campaign=" + campaignID.String() + "&download=1"
	for _, want := range []string{"3m 42s", "1.5 MB", "expires 2026-12-31", wantUI, wantDL} {
		if !strings.Contains(st.content, want) {
			t.Errorf("record stop reply missing %q: %q", want, st.content)
		}
	}

	// /record stop without publicBaseURL omits URLs and directs to web app.
	cmdsNoURL := RecordCommand(ctl, nil, "", 7*24*time.Hour)
	stopRespNoURL := &fakeResponder{}
	if err := findRecordCmd(t, cmdsNoURL, "record stop").Handle(context.Background(), recordIC(tenantA, stopRespNoURL)); err != nil {
		t.Fatalf("record stop no URL: %v", err)
	}
	stNoURL := sceneReply(t, stopRespNoURL)
	if strings.Contains(stNoURL.content, "https://") || !strings.Contains(stNoURL.content, "Session → Recordings") {
		t.Errorf("record stop no URL reply = %q", stNoURL.content)
	}
}

func TestRecordCommand_ErrorHandlingAndPoolRelay(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name     string
		cmdPath  string
		active   bool
		startErr error
		stopErr  error
		activeOK bool
		wantText string
	}{
		{"start no session", "record start", false, nil, nil, false, noSessionReply},
		{"stop no session", "record stop", false, nil, nil, false, noSessionReply},
		{"status no session", "record status", false, nil, nil, false, noSessionReply},
		{"start already active", "record start", true, recording.ErrAlreadyActive, nil, true, "already running"},
		{"start codec unavailable", "record start", true, recording.ErrCodecUnavailable, nil, false, "unavailable"},
		{"start quota exceeded", "record start", true, recording.ErrQuotaExceeded, nil, false, "storage quota"},
		{"stop not active", "record stop", true, nil, recording.ErrNotActive, false, "No recording is currently active"},
		{"stop codec unavailable", "record stop", true, nil, recording.ErrCodecUnavailable, false, "unavailable"},
		{"stop quota exceeded", "record stop", true, nil, recording.ErrQuotaExceeded, false, "storage quota"},
		{"start unexpected err", "record start", true, errors.New("boom"), nil, false, controlFailedReply},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctl := &fakeRecordControl{
				active:      tc.active,
				tenantID:    tenantA,
				startErr:    tc.startErr,
				stopErr:     tc.stopErr,
				activeRec:   storage.VoiceSessionRecording{StartedAt: now.Add(-90 * time.Second)},
				activeRecOK: tc.activeOK,
			}
			cmds := RecordCommand(ctl, nil, "https://glyphoxa.com", 7*24*time.Hour)
			resp := &fakeResponder{}
			if err := findRecordCmd(t, cmds, tc.cmdPath).Handle(context.Background(), recordIC(tenantA, resp)); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			r := sceneReply(t, resp)
			if !r.ephemeral || !strings.Contains(r.content, tc.wantText) {
				t.Errorf("reply = %+v, want ephemeral containing %q", r, tc.wantText)
			}
		})
	}

	// Split-mode pool relay fallback and ErrControlPending.
	local := &fakeRecordControl{active: false, tenantID: tenantA}
	pool := &fakeRecordControl{
		active:   true,
		tenantID: tenantA,
		startErr: session.ErrControlPending,
	}
	cmds := RecordCommand(local, pool, "https://glyphoxa.com", 48*time.Hour)
	resp := &fakeResponder{}
	if err := findRecordCmd(t, cmds, "record start").Handle(context.Background(), recordIC(tenantA, resp)); err != nil {
		t.Fatalf("pool start pending: %v", err)
	}
	if pool.startHits != 1 || local.startHits != 0 {
		t.Fatalf("pool hits=%d local hits=%d, want 1/0", pool.startHits, local.startHits)
	}
	if !strings.Contains(sceneReply(t, resp).content, "not confirmed yet") {
		t.Errorf("expected pending reply, got %+v", sceneReply(t, resp))
	}

	// Pool stop success with custom 48h TTL confirmation on start.
	pool.startErr = nil
	resp2 := &fakeResponder{}
	if err := findRecordCmd(t, cmds, "record start").Handle(context.Background(), recordIC(tenantA, resp2)); err != nil {
		t.Fatalf("pool start ok: %v", err)
	}
	if !strings.Contains(sceneReply(t, resp2).content, "2 days") {
		t.Errorf("expected 2 days TTL in reply, got %q", sceneReply(t, resp2).content)
	}
}
