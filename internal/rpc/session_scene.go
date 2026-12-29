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
// satisfy it. Scene's second result says whether the control holds the live
// layer: the in-process Manager does while it hosts the Tenant's session, the
// split web tier never does (the gap the mute set has too), and then the
// state is empty and means "not known", not "no Scene".
type SceneControl interface {
	SetScene(ctx context.Context, tenantID uuid.UUID, sceneID string) (session.SceneState, error)
	Scene(tenantID uuid.UUID) (st session.SceneState, known bool)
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
			return nil, errSceneNotFound()
		}
		sceneID = id.String()
	}
	if err := s.requireSessionInScope(ctx, tenantID); err != nil {
		return nil, err
	}

	st, err := s.scenes.SetScene(ctx, tenantID, sceneID)
	if errors.Is(err, session.ErrSceneNotFound) {
		return nil, errSceneNotFound()
	}
	if err != nil {
		return nil, s.controlErr("SetScene", err)
	}
	return connect.NewResponse(&managementv1.SetSceneResponse{
		ActiveScene:      toProtoActiveScene(st.Active),
		OffSceneAgentIds: st.OffAgentIDs,
	}), nil
}

// sceneLayer is the live scene layer for GetSession and whether it is known.
// Unwired, or read from a control that does not hold the layer, it is the
// zero state and not known.
func (s *SessionServer) sceneLayer(tenantID uuid.UUID) (session.SceneState, bool) {
	if s.scenes == nil {
		return session.SceneState{}, false
	}
	st, known := s.scenes.Scene(tenantID)
	if !known {
		return session.SceneState{}, false
	}
	return st, true
}

func toProtoActiveScene(a *session.ActiveScene) *managementv1.ActiveScene {
	if a == nil {
		return nil
	}
	return &managementv1.ActiveScene{
		Id:          a.ID,
		Name:        a.Name,
		AgentIds:    a.AgentIDs(),
		HasBackdrop: a.HasBackdrop,
		BackdropRev: a.BackdropRev,
	}
}

// toProtoGuestActiveScene returns the spoiler-free ActiveScene view for a
// Campaign Guest with transcripts.read: id, name, has_backdrop, and
// backdrop_rev ONLY (never agent_ids / NPC line-up).
func toProtoGuestActiveScene(a *session.ActiveScene) *managementv1.ActiveScene {
	if a == nil {
		return nil
	}
	return &managementv1.ActiveScene{
		Id:          a.ID,
		Name:        a.Name,
		HasBackdrop: a.HasBackdrop,
		BackdropRev: a.BackdropRev,
	}
}
