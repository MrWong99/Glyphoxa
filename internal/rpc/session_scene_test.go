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
