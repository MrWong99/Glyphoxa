package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/session"
)

// SceneControl is the live Scene seam (ADR-0072): the switch, and the scene
// layer GetSession reports. *session.Manager and *session.IntentControl both
// satisfy it; the split web tier's read is the known gap the mute set has
// too (it reports no Scene).
type SceneControl interface {
	SetScene(ctx context.Context, tenantID uuid.UUID, sceneID string) (session.SceneState, error)
	Scene(tenantID uuid.UUID) session.SceneState
}

var (
	_ SceneControl = (*session.Manager)(nil)
	_ SceneControl = (*session.IntentControl)(nil)
)

// SetScenes wires the live Scene control behind SetScene and the scene layer
// GetSession reports. Unwired, SetScene reports CodeUnimplemented and
// GetSession reports no Scene.
func (s *SessionServer) SetScenes(ctl SceneControl) { s.scenes = ctl }

// SetScene switches the live Voice Session to one of the Campaign's Scenes,
// or ends the Scene for an empty scene_id: the web form of `/scene`. An id
// that is no Scene of the session's Campaign is CodeNotFound; no live session
// is CodeFailedPrecondition (no_active_session); an unconfirmed relay is
// CodeUnavailable (control_pending).
func (s *SessionServer) SetScene(
	ctx context.Context,
	req *connect.Request[managementv1.SetSceneRequest],
) (*connect.Response[managementv1.SetSceneResponse], error) {
	tenantID, err := s.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if s.scenes == nil {
		return nil, errActionUnwired("scenes")
	}
	sceneID := ""
	if raw := req.Msg.GetSceneId(); raw != "" {
		id, perr := uuid.Parse(raw)
		if perr != nil {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("scene not found"))
		}
		sceneID = id.String()
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	st, err := s.scenes.SetScene(ctx, tenantID, sceneID)
	if errors.Is(err, session.ErrSceneNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("scene not found"))
	}
	if err != nil {
		return nil, s.controlErr("SetScene", err)
	}
	return connect.NewResponse(&managementv1.SetSceneResponse{
		ActiveScene:      toProtoActiveScene(st.Active),
		OffSceneAgentIds: st.OffAgentIDs,
	}), nil
}

// sceneLayer is the live scene layer for GetSession, the zero state when the
// seam is unwired.
func (s *SessionServer) sceneLayer(tenantID uuid.UUID) session.SceneState {
	if s.scenes == nil {
		return session.SceneState{}
	}
	return s.scenes.Scene(tenantID)
}

func toProtoActiveScene(a *session.ActiveScene) *managementv1.ActiveScene {
	if a == nil {
		return nil
	}
	return &managementv1.ActiveScene{Id: a.ID, Name: a.Name, AgentIds: a.AgentIDs()}
}
