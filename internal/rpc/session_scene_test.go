package rpc_test

// SessionService and Scenes (ADR-0072): the GM switches the live Voice
// Session to a Scene, and GetSession reports the scene layer.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fakeSceneControl is the live scene seam: it records the switch and answers
// with st / err.
type fakeSceneControl struct {
	mu       sync.Mutex
	st       session.SceneState
	err      error
	tenantID uuid.UUID
	sceneID  string
	calls    int
	// unknown makes the read answer like the split web tier: no layer held.
	unknown bool
}

func (f *fakeSceneControl) SetScene(_ context.Context, tenantID uuid.UUID, sceneID string) (session.SceneState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.tenantID, f.sceneID = tenantID, sceneID
	return f.st, f.err
}

func (f *fakeSceneControl) Scene(uuid.UUID) (session.SceneState, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unknown {
		return session.SceneState{}, false
	}
	return f.st, true
}

func sceneSessionClient(t *testing.T, mgr rpc.SessionManager, ctl rpc.SceneControl, tenantID uuid.UUID) managementv1connect.SessionServiceClient {
	t.Helper()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			return next(auth.WithTenant(ctx, tenantID), req)
		}
	})
	srv := rpc.NewSessionServer(mgr, activeStore(), nil, nil)
	if ctl != nil {
		srv.SetScenes(ctl)
	}
	mux := http.NewServeMux()
	mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)
	return managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
}

func pubState() session.SceneState {
	return session.SceneState{
		Active:      &session.ActiveScene{ID: "s-1", Name: "The pub", Members: []session.SceneMember{{ID: "a-1", Name: "Bart"}}},
		OffAgentIDs: []string{"a-2"},
	}
}

// TestSetScene_SwitchesTheLiveSession: the handler forwards the ctx tenant and
// the canonical scene id and answers with the scene layer.
func TestSetScene_SwitchesTheLiveSession(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	sceneID := uuid.New()
	mgr := &fakeSessionManager{active: true, tenantID: tenantID, current: storage.VoiceSession{ID: uuid.New(), Status: storage.VoiceSessionRunning}}
	ctl := &fakeSceneControl{st: pubState()}
	client := sceneSessionClient(t, mgr, ctl, tenantID)

	resp, err := client.SetScene(context.Background(), connect.NewRequest(&managementv1.SetSceneRequest{
		SceneId: strings.ToUpper(sceneID.String()),
	}))
	if err != nil {
		t.Fatalf("SetScene: %v", err)
	}
	if ctl.tenantID != tenantID || ctl.sceneID != sceneID.String() {
		t.Fatalf("control saw tenant %s scene %q", ctl.tenantID, ctl.sceneID)
	}
	as := resp.Msg.GetActiveScene()
	if as.GetId() != "s-1" || as.GetName() != "The pub" || len(as.GetAgentIds()) != 1 || as.GetAgentIds()[0] != "a-1" {
		t.Fatalf("active scene = %v", as)
	}
	if got := resp.Msg.GetOffSceneAgentIds(); len(got) != 1 || got[0] != "a-2" {
		t.Fatalf("off = %v", got)
	}

	ctl.st = session.SceneState{}
	resp, err = client.SetScene(context.Background(), connect.NewRequest(&managementv1.SetSceneRequest{}))
	if err != nil || resp.Msg.GetActiveScene() != nil || len(resp.Msg.GetOffSceneAgentIds()) != 0 || ctl.sceneID != "" {
		t.Fatalf("clear = %v, %v (control saw %q)", resp, err, ctl.sceneID)
	}
}

// TestSetScene_Refusals pins the codes and reasons the rpc comment promises.
func TestSetScene_Refusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{session.ErrSceneNotFound, connect.CodeNotFound, "scene_not_found"},
		{session.ErrNoActiveSession, connect.CodeFailedPrecondition, "no_active_session"},
		{session.ErrControlPending, connect.CodeUnavailable, "control_pending"},
		{errors.New("session: load scene: connection reset"), connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		mgr := &fakeSessionManager{active: true}
		client := sceneSessionClient(t, mgr, &fakeSceneControl{err: tc.err}, uuid.New())
		_, err := client.SetScene(context.Background(), connect.NewRequest(&managementv1.SetSceneRequest{SceneId: uuid.NewString()}))
		wantRefusal(t, tc.err.Error(), err, tc.code, tc.reason)
	}

	// An id that is no UUID names no Scene; it never reaches the control.
	ctl := &fakeSceneControl{}
	client := sceneSessionClient(t, &fakeSessionManager{active: true}, ctl, uuid.New())
	_, err := client.SetScene(context.Background(), connect.NewRequest(&managementv1.SetSceneRequest{SceneId: "the pub"}))
	wantRefusal(t, "non-uuid", err, connect.CodeNotFound, "scene_not_found")
	if ctl.calls != 0 {
		t.Error("an unparsable id reached the control")
	}

	// Unwired is Unimplemented.
	client = sceneSessionClient(t, &fakeSessionManager{active: true}, nil, uuid.New())
	_, err = client.SetScene(context.Background(), connect.NewRequest(&managementv1.SetSceneRequest{}))
	wantRefusal(t, "unwired", err, connect.CodeUnimplemented, "")
}

// TestGetSession_ReportsTheSceneLayer: while live, GetSession carries the
// active Scene and the off-scene ids, separate from the manual mutes.
func TestGetSession_ReportsTheSceneLayer(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	mgr := &fakeSessionManager{active: true, tenantID: tenantID, current: storage.VoiceSession{ID: uuid.New(), Status: storage.VoiceSessionRunning}}
	client := sceneSessionClient(t, mgr, &fakeSceneControl{st: pubState()}, tenantID)
	resp, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if resp.Msg.GetActiveScene().GetName() != "The pub" || len(resp.Msg.GetOffSceneAgentIds()) != 1 {
		t.Fatalf("scene layer = %v / %v", resp.Msg.GetActiveScene(), resp.Msg.GetOffSceneAgentIds())
	}
	if !resp.Msg.GetSceneKnown() {
		t.Error("scene_known = false though the control holds the layer")
	}

	idle := sceneSessionClient(t, &fakeSessionManager{}, &fakeSceneControl{st: pubState()}, tenantID)
	resp, err = idle.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil || resp.Msg.GetActiveScene() != nil || len(resp.Msg.GetOffSceneAgentIds()) != 0 || resp.Msg.GetSceneKnown() {
		t.Fatalf("idle = %v, %v", resp, err)
	}
}

// TestGetSession_SceneKnown: scene_known is true exactly when the answer
// carries the live scene layer. A live session with no Scene is known; the
// split web tier, whose control holds no layer, and an unwired seam are not.
func TestGetSession_SceneKnown(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	live := func() *fakeSessionManager {
		return &fakeSessionManager{active: true, tenantID: tenantID,
			current: storage.VoiceSession{ID: uuid.New(), CampaignID: uuid.New(), Status: storage.VoiceSessionRunning}}
	}
	get := func(c managementv1connect.SessionServiceClient) *managementv1.GetSessionResponse {
		t.Helper()
		resp, err := c.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		return resp.Msg
	}

	if msg := get(sceneSessionClient(t, live(), &fakeSceneControl{}, tenantID)); !msg.GetSceneKnown() || msg.GetActiveScene() != nil {
		t.Errorf("live without a Scene: known %v, scene %v", msg.GetSceneKnown(), msg.GetActiveScene())
	}
	if msg := get(sceneSessionClient(t, live(), &fakeSceneControl{st: pubState(), unknown: true}, tenantID)); msg.GetSceneKnown() || msg.GetActiveScene() != nil {
		t.Errorf("split web tier: known %v, scene %v", msg.GetSceneKnown(), msg.GetActiveScene())
	}
	if msg := get(sceneSessionClient(t, live(), nil, tenantID)); msg.GetSceneKnown() {
		t.Error("unwired seam: scene_known = true")
	}
}

type fakeGuestSessionStore struct {
	*fakeSessionStore
	activeSceneID uuid.NullUUID
	scenes        map[uuid.UUID]storage.Scene
	sceneErr      error
}

func (f *fakeGuestSessionStore) GetVoiceSessionActiveScene(context.Context, uuid.UUID) (uuid.NullUUID, error) {
	return f.activeSceneID, nil
}

func (f *fakeGuestSessionStore) GetScene(_ context.Context, campaignID, id uuid.UUID) (storage.Scene, error) {
	if f.sceneErr != nil {
		return storage.Scene{}, f.sceneErr
	}
	sc, ok := f.scenes[id]
	if !ok || sc.CampaignID != campaignID {
		return storage.Scene{}, storage.ErrNotFound
	}
	return sc, nil
}

// TestGetSession_GuestRedactionAndIsolation pins Campaign Guest live session
// visibility: guests with transcripts.read receive ONLY active status, redacted
// session metadata (no end_reason), and active Scene {id, name, has_backdrop,
// backdrop_rev} with NO agent_ids and NO GM-only fields. Guests never see
// another Campaign's live session even on an unscoped request.
func TestGetSession_GuestRedactionAndIsolation(t *testing.T) {
	t.Parallel()
	tenantID, guestCampaign, otherCampaign := uuid.New(), uuid.New(), uuid.New()
	endReason := "provider error: secret key invalid"
	liveVS := storage.VoiceSession{
		ID: uuid.New(), CampaignID: guestCampaign,
		Status: storage.VoiceSessionRunning, EndReason: &endReason,
	}
	lastVS := storage.VoiceSession{
		ID: uuid.New(), CampaignID: guestCampaign,
		Status: storage.VoiceSessionFailed, EndReason: &endReason,
	}

	makeGuestClient := func(mgr rpc.SessionManager, st rpc.SessionStore, ctl rpc.SceneControl) managementv1connect.SessionServiceClient {
		inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
				ctx = auth.WithTenant(ctx, tenantID)
				ctx = auth.WithGuest(ctx, auth.GuestScope{
					CampaignID: guestCampaign,
					Rights:     auth.NewRightSet(auth.RightTranscriptsRead),
				})
				if r, ok := req.Any().(*managementv1.GetSessionRequest); ok && r.GetCampaignId() != "" {
					if cid, perr := uuid.Parse(r.GetCampaignId()); perr == nil {
						ctx = auth.WithCampaignScope(ctx, auth.NewCampaignScope(cid))
					}
				} else {
					ctx = auth.WithCampaignScope(ctx, auth.NewCampaignScope(uuid.Nil))
				}
				return next(ctx, req)
			}
		})
		srv := rpc.NewSessionServer(mgr, st, nil, nil)
		if ctl != nil {
			srv.SetScenes(ctl)
		}
		mux := http.NewServeMux()
		mux.Handle(srv.Handler(connect.WithInterceptors(inject)))
		httpSrv := httptest.NewServer(mux)
		t.Cleanup(httpSrv.Close)
		return managementv1connect.NewSessionServiceClient(http.DefaultClient, httpSrv.URL, connect.WithProtoJSON())
	}

	t.Run("live session in guest campaign is strictly redacted", func(t *testing.T) {
		mgr := &fakeSessionManager{
			active:   true,
			tenantID: tenantID,
			current:  liveVS,
			muted:    map[string]struct{}{"npc-muted": {}},
		}
		ctl := &fakeSceneControl{
			st: session.SceneState{
				Active: &session.ActiveScene{
					ID: "scene-1", Name: "The Tavern",
					Members:     []session.SceneMember{{ID: "npc-1", Name: "Bart"}},
					HasBackdrop: true, BackdropRev: "rev123",
				},
				OffAgentIDs: []string{"npc-off"},
			},
		}
		st := activeStore()
		st.standInIDs = map[uuid.UUID][]uuid.UUID{liveVS.ID: {uuid.New()}}

		resp, err := makeGuestClient(mgr, st, ctl).GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
		if err != nil {
			t.Fatalf("GetSession(guest live): %v", err)
		}
		msg := resp.Msg
		if !msg.GetActive() || msg.GetSession().GetId() != liveVS.ID.String() {
			t.Fatalf("guest live active/session = %v / %v", msg.GetActive(), msg.GetSession())
		}
		if msg.GetSession().GetEndReason() != "" {
			t.Errorf("guest leaked end_reason = %q", msg.GetSession().GetEndReason())
		}
		if len(msg.GetMutedAgentIds()) != 0 || len(msg.GetOffSceneAgentIds()) != 0 ||
			len(msg.GetStandinCharacterIds()) != 0 || msg.GetSpendCapState() != "" ||
			msg.GetEstimatedSpendUsd() != 0 || msg.GetPartyMarker() != nil {
			t.Errorf("guest response leaked GM-only fields: %+v", msg)
		}
		as := msg.GetActiveScene()
		if as == nil || as.GetId() != "scene-1" || as.GetName() != "The Tavern" || !as.GetHasBackdrop() || as.GetBackdropRev() != "rev123" {
			t.Fatalf("guest active_scene = %+v", as)
		}
		if len(as.GetAgentIds()) != 0 {
			t.Errorf("guest active_scene leaked agent_ids: %v", as.GetAgentIds())
		}
		if !msg.GetSceneKnown() {
			t.Errorf("guest scene_known = false, want true")
		}
	})

	t.Run("live session in ANOTHER host campaign never leaks to guest", func(t *testing.T) {
		mgr := &fakeSessionManager{
			active:   true,
			tenantID: tenantID,
			current:  storage.VoiceSession{ID: uuid.New(), CampaignID: otherCampaign, Status: storage.VoiceSessionRunning},
		}
		st := activeStore()
		st.latest = lastVS
		st.latestErr = nil

		resp, err := makeGuestClient(mgr, st, &fakeSceneControl{st: pubState()}).GetSession(
			context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
		if err != nil {
			t.Fatalf("GetSession(other campaign live): %v", err)
		}
		msg := resp.Msg
		if msg.GetActive() || msg.GetLiveCampaignId() != "" || msg.GetActiveScene() != nil {
			t.Fatalf("guest leaked foreign live campaign: active=%v live_campaign_id=%q scene=%v",
				msg.GetActive(), msg.GetLiveCampaignId(), msg.GetActiveScene())
		}
		if msg.GetSession().GetId() != lastVS.ID.String() || msg.GetSession().GetEndReason() != "" {
			t.Fatalf("guest idle session = %+v", msg.GetSession())
		}
	})

	t.Run("split-mode fallback resolves guest active_scene from read model", func(t *testing.T) {
		sceneID := uuid.New()
		mgr := &fakeSessionManager{active: true, tenantID: tenantID, current: liveVS}
		gst := &fakeGuestSessionStore{
			fakeSessionStore: activeStore(),
			activeSceneID:    uuid.NullUUID{UUID: sceneID, Valid: true},
			scenes: map[uuid.UUID]storage.Scene{
				sceneID: {
					ID: sceneID, CampaignID: guestCampaign, Name: "Split Tavern",
					BackdropBlobKey: "t/x/map/y/image",
				},
			},
		}
		resp, err := makeGuestClient(mgr, gst, &fakeSceneControl{unknown: true}).GetSession(
			context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
		if err != nil {
			t.Fatalf("GetSession(split guest): %v", err)
		}
		as := resp.Msg.GetActiveScene()
		if !resp.Msg.GetSceneKnown() || as == nil || as.GetId() != sceneID.String() || as.GetName() != "Split Tavern" || !as.GetHasBackdrop() || as.GetBackdropRev() == "" {
			t.Fatalf("split guest active_scene = known:%v %+v", resp.Msg.GetSceneKnown(), as)
		}
		if len(as.GetAgentIds()) != 0 {
			t.Errorf("split guest active_scene leaked agent_ids: %v", as.GetAgentIds())
		}
	})

	t.Run("foreign campaign_id scope returns empty idle without leaking guest live session", func(t *testing.T) {
		mgr := &fakeSessionManager{active: true, tenantID: tenantID, current: liveVS}
		st := activeStore()
		st.latest = lastVS
		st.latestErr = nil
		resp, err := makeGuestClient(mgr, st, &fakeSceneControl{st: pubState()}).GetSession(
			context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{CampaignId: otherCampaign.String()}))
		if err != nil {
			t.Fatalf("GetSession(foreign scope): %v", err)
		}
		msg := resp.Msg
		if msg.GetActive() || msg.GetSession() != nil || msg.GetActiveScene() != nil || msg.GetLiveCampaignId() != "" {
			t.Fatalf("foreign scope leaked guest session: %+v", msg)
		}
	})

	t.Run("split-mode transient GetScene error keeps scene_known false", func(t *testing.T) {
		sceneID := uuid.New()
		mgr := &fakeSessionManager{active: true, tenantID: tenantID, current: liveVS}
		gst := &fakeGuestSessionStore{
			fakeSessionStore: activeStore(),
			activeSceneID:    uuid.NullUUID{UUID: sceneID, Valid: true},
			sceneErr:         errors.New("db timeout"),
		}
		resp, err := makeGuestClient(mgr, gst, &fakeSceneControl{unknown: true}).GetSession(
			context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
		if err != nil {
			t.Fatalf("GetSession(split transient error): %v", err)
		}
		if resp.Msg.GetSceneKnown() || resp.Msg.GetActiveScene() != nil {
			t.Fatalf("transient GetScene error should leave scene_known=false: known=%v scene=%+v",
				resp.Msg.GetSceneKnown(), resp.Msg.GetActiveScene())
		}
	})
}
