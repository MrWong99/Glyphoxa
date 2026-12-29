package rpc

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/scenebackdrop"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// campaignScenes is the Scenes feature module (ADR-0072): the GM prepares
// places or situations of a Campaign with the Character NPCs present in each,
// and later switches a live Voice Session between them (SessionService.SetScene).
// GM-only: the guest gate offers none of it to a Campaign Guest.
type campaignScenes struct {
	store  sceneStore
	active *activeCampaignSource
}

// sceneStore is the narrow surface the module needs; *storage.Store satisfies
// it. Every method is campaign-scoped.
type sceneStore interface {
	ListScenes(ctx context.Context, campaignID uuid.UUID) ([]storage.Scene, error)
	CreateScene(ctx context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error)
	UpdateScene(ctx context.Context, campaignID, id uuid.UUID, in storage.SceneInput) (storage.Scene, error)
	DeleteScene(ctx context.Context, campaignID, id uuid.UUID) error
}

// ListScenes returns the Campaign's Scenes in name order.
func (s *campaignScenes) ListScenes(
	ctx context.Context,
	_ *connect.Request[managementv1.ListScenesRequest],
) (*connect.Response[managementv1.ListScenesResponse], error) {
	c, err := s.active.campaignFor(ctx, "ListScenes")
	if err != nil {
		return nil, err
	}
	scenes, err := s.store.ListScenes(ctx, c.ID)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ListScenes: store read failed", err, "campaign_id", c.ID)
	}
	out := &managementv1.ListScenesResponse{Scenes: make([]*managementv1.Scene, 0, len(scenes))}
	for _, sc := range scenes {
		out.Scenes = append(out.Scenes, toProtoScene(sc))
	}
	return connect.NewResponse(out), nil
}

// CreateScene prepares a Scene.
func (s *campaignScenes) CreateScene(
	ctx context.Context,
	req *connect.Request[managementv1.CreateSceneRequest],
) (*connect.Response[managementv1.CreateSceneResponse], error) {
	in, err := sceneInput(
		req.Msg.GetName(),
		req.Msg.GetNote(),
		req.Msg.GetAgentIds(),
		req.Msg.GetBackdropMapId(),
		req.Msg.GetBackdropNodeId(),
	)
	if err != nil {
		return nil, err
	}
	c, err := s.active.campaignFor(ctx, "CreateScene")
	if err != nil {
		return nil, err
	}
	sc, err := s.store.CreateScene(ctx, c.ID, in)
	if err != nil {
		return nil, s.writeErr("CreateScene", err, "campaign_id", c.ID)
	}
	return connect.NewResponse(&managementv1.CreateSceneResponse{Scene: toProtoScene(sc)}), nil
}

// UpdateScene replaces a Scene's name, note and line-up. A Scene active in a
// live Voice Session keeps the snapshot it was switched to with.
func (s *campaignScenes) UpdateScene(
	ctx context.Context,
	req *connect.Request[managementv1.UpdateSceneRequest],
) (*connect.Response[managementv1.UpdateSceneResponse], error) {
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid scene id"))
	}
	in, err := sceneInput(
		req.Msg.GetName(),
		req.Msg.GetNote(),
		req.Msg.GetAgentIds(),
		req.Msg.GetBackdropMapId(),
		req.Msg.GetBackdropNodeId(),
	)
	if err != nil {
		return nil, err
	}
	c, err := s.active.campaignFor(ctx, "UpdateScene")
	if err != nil {
		return nil, err
	}
	sc, err := s.store.UpdateScene(ctx, c.ID, id, in)
	if err != nil {
		return nil, s.writeErr("UpdateScene", err, "scene_id", id)
	}
	return connect.NewResponse(&managementv1.UpdateSceneResponse{Scene: toProtoScene(sc)}), nil
}

// DeleteScene removes a Scene. Its NPCs are untouched.
func (s *campaignScenes) DeleteScene(
	ctx context.Context,
	req *connect.Request[managementv1.DeleteSceneRequest],
) (*connect.Response[managementv1.DeleteSceneResponse], error) {
	id, err := uuid.Parse(req.Msg.GetId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid scene id"))
	}
	c, err := s.active.campaignFor(ctx, "DeleteScene")
	if err != nil {
		return nil, err
	}
	if err := s.store.DeleteScene(ctx, c.ID, id); err != nil {
		return nil, s.writeErr("DeleteScene", err, "scene_id", id)
	}
	return connect.NewResponse(&managementv1.DeleteSceneResponse{}), nil
}

// The Glyphoxa-Error-Reason values of the Scene refusals (ADR-0072), so the
// web branches on a reason instead of the message text.
const (
	reasonSceneNameBlank       = "scene_name_blank"       // InvalidArgument
	reasonSceneNameReserved    = "scene_name_reserved"    // InvalidArgument: "none" ends the Scene
	reasonSceneNameTaken       = "scene_name_taken"       // AlreadyExists
	reasonSceneAgentInvalid    = "scene_agent_invalid"    // InvalidArgument: not a Character NPC of the Campaign
	reasonSceneBackdropInvalid = "scene_backdrop_invalid" // InvalidArgument: invalid, mutually exclusive, or cross-campaign backdrop ref
	reasonSceneNotFound        = "scene_not_found"        // NotFound, also SetScene
)

// errSceneNotFound is the one NotFound shape every Scene rpc answers.
func errSceneNotFound() error {
	return reasonErr(connect.CodeNotFound, reasonSceneNotFound, "scene not found")
}

// writeErr maps a store error to the codes the rpc comments promise.
func (s *campaignScenes) writeErr(op string, err error, kv ...any) error {
	switch {
	case errors.Is(err, storage.ErrSceneAgentInvalid):
		return reasonErr(connect.CodeInvalidArgument, reasonSceneAgentInvalid, gmText(err.Error()))
	case errors.Is(err, storage.ErrSceneBackdropInvalid):
		return reasonErr(connect.CodeInvalidArgument, reasonSceneBackdropInvalid, gmText(err.Error()))
	case errors.Is(err, storage.ErrSceneNameReserved):
		return reasonErr(connect.CodeInvalidArgument, reasonSceneNameReserved, gmText(err.Error()))
	case errors.Is(err, storage.ErrInvalidScene):
		return connect.NewError(connect.CodeInvalidArgument, gmError(err))
	case errors.Is(err, storage.ErrSceneLimit):
		return connect.NewError(connect.CodeResourceExhausted, gmError(err))
	case errors.Is(err, storage.ErrConflict):
		return reasonErr(connect.CodeAlreadyExists, reasonSceneNameTaken, "this campaign already has a scene of that name")
	case errors.Is(err, storage.ErrNotFound):
		return errSceneNotFound()
	default:
		return internalErr(s.active.logger(), op+": store write failed", err, kv...)
	}
}

// sceneInput validates the wire fields every write carries.
func sceneInput(name, note string, rawIDs []string, rawMapID, rawNodeID string) (storage.SceneInput, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return storage.SceneInput{}, reasonErr(connect.CodeInvalidArgument, reasonSceneNameBlank, "name must not be empty")
	}
	ids := make([]uuid.UUID, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			return storage.SceneInput{}, reasonErr(connect.CodeInvalidArgument, reasonSceneAgentInvalid, "invalid agent id")
		}
		ids = append(ids, id)
	}
	rawMapID = strings.TrimSpace(rawMapID)
	rawNodeID = strings.TrimSpace(rawNodeID)
	if rawMapID != "" && rawNodeID != "" {
		return storage.SceneInput{}, reasonErr(connect.CodeInvalidArgument, reasonSceneBackdropInvalid,
			"backdrop_map_id and backdrop_node_id are mutually exclusive")
	}
	var backdropMapID, backdropNodeID uuid.NullUUID
	if rawMapID != "" {
		id, err := uuid.Parse(rawMapID)
		if err != nil {
			return storage.SceneInput{}, reasonErr(connect.CodeInvalidArgument, reasonSceneBackdropInvalid, "invalid backdrop_map_id")
		}
		backdropMapID = uuid.NullUUID{UUID: id, Valid: true}
	}
	if rawNodeID != "" {
		id, err := uuid.Parse(rawNodeID)
		if err != nil {
			return storage.SceneInput{}, reasonErr(connect.CodeInvalidArgument, reasonSceneBackdropInvalid, "invalid backdrop_node_id")
		}
		backdropNodeID = uuid.NullUUID{UUID: id, Valid: true}
	}
	return storage.SceneInput{
		Name:           name,
		Note:           note,
		AgentIDs:       ids,
		BackdropMapID:  backdropMapID,
		BackdropNodeID: backdropNodeID,
	}, nil
}

func toProtoScene(sc storage.Scene) *managementv1.Scene {
	pb := &managementv1.Scene{
		Id:          sc.ID.String(),
		Name:        sc.Name,
		Note:        sc.Note,
		HasBackdrop: sc.HasBackdrop(),
		BackdropRev: scenebackdrop.Rev(sc.BackdropBlobKey, sc.BackdropUpdatedAt),
	}
	if sc.BackdropMapID.Valid {
		pb.BackdropMapId = sc.BackdropMapID.UUID.String()
	}
	if sc.BackdropNodeID.Valid {
		pb.BackdropNodeId = sc.BackdropNodeID.UUID.String()
	}
	for _, id := range sc.AgentIDs {
		pb.AgentIds = append(pb.AgentIds, id.String())
	}
	return pb
}
