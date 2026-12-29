package rpc_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fakeSceneStore fakes the Scenes slice (ADR-0072): it keeps Scenes in a map,
// records the campaign every call was scoped to, and returns err when set.
type fakeSceneStore struct {
	*fakeActive

	scenes   map[uuid.UUID]storage.Scene
	scopedTo uuid.UUID
	lastIn   storage.SceneInput
	err      error
}

func newFakeSceneStore() *fakeSceneStore {
	f := &fakeSceneStore{fakeActive: newFakeActive(), scenes: map[uuid.UUID]storage.Scene{}}
	f.campaign = storage.Campaign{ID: uuid.New()}
	return f
}

func (f *fakeSceneStore) ListScenes(_ context.Context, campaignID uuid.UUID) ([]storage.Scene, error) {
	f.scopedTo = campaignID
	out := make([]storage.Scene, 0, len(f.scenes))
	for _, s := range f.scenes {
		out = append(out, s)
	}
	return out, f.err
}

func (f *fakeSceneStore) CreateScene(_ context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error) {
	f.scopedTo, f.lastIn = campaignID, in
	if f.err != nil {
		return storage.Scene{}, f.err
	}
	s := storage.Scene{
		ID: uuid.New(), CampaignID: campaignID, Name: in.Name, Note: in.Note, AgentIDs: in.AgentIDs,
		BackdropMapID: in.BackdropMapID, BackdropNodeID: in.BackdropNodeID,
	}
	if in.BackdropMapID.Valid {
		s.BackdropBlobKey = "t/fake/map/" + in.BackdropMapID.UUID.String() + "/image"
	} else if in.BackdropNodeID.Valid {
		s.BackdropBlobKey = "t/fake/node/" + in.BackdropNodeID.UUID.String() + "/portrait"
	}
	f.scenes[s.ID] = s
	return s, nil
}

func (f *fakeSceneStore) UpdateScene(_ context.Context, campaignID, id uuid.UUID, in storage.SceneInput) (storage.Scene, error) {
	f.scopedTo, f.lastIn = campaignID, in
	if f.err != nil {
		return storage.Scene{}, f.err
	}
	s := storage.Scene{
		ID: id, CampaignID: campaignID, Name: in.Name, Note: in.Note, AgentIDs: in.AgentIDs,
		BackdropMapID: in.BackdropMapID, BackdropNodeID: in.BackdropNodeID,
	}
	if in.BackdropMapID.Valid {
		s.BackdropBlobKey = "t/fake/map/" + in.BackdropMapID.UUID.String() + "/image"
	} else if in.BackdropNodeID.Valid {
		s.BackdropBlobKey = "t/fake/node/" + in.BackdropNodeID.UUID.String() + "/portrait"
	}
	f.scenes[id] = s
	return s, nil
}

func (f *fakeSceneStore) DeleteScene(_ context.Context, campaignID, id uuid.UUID) error {
	f.scopedTo = campaignID
	if f.err != nil {
		return f.err
	}
	delete(f.scenes, id)
	return nil
}

func sceneClient(t *testing.T, store *fakeSceneStore) managementv1connect.CampaignServiceClient {
	t.Helper()
	return campaignClient(t, rpc.CampaignStores{Active: store, Scenes: store})
}

// TestScenesRoundTrip: create, list, update and delete reach the store scoped
// to the Active Campaign and map the Scene to the wire 1:1.
func TestScenesRoundTrip(t *testing.T) {
	t.Parallel()
	store := newFakeSceneStore()
	client := sceneClient(t, store)
	ctx := context.Background()
	bart := uuid.New()

	created, err := client.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{
		Name: "The pub", Note: "Loud.", AgentIds: []string{bart.String()},
	}))
	if err != nil {
		t.Fatalf("CreateScene: %v", err)
	}
	sc := created.Msg.GetScene()
	if sc.GetName() != "The pub" || sc.GetNote() != "Loud." || len(sc.GetAgentIds()) != 1 || sc.GetAgentIds()[0] != bart.String() {
		t.Fatalf("created = %v", sc)
	}
	if store.scopedTo != store.campaign.ID {
		t.Fatalf("create scoped to %s, want the active campaign", store.scopedTo)
	}

	list, err := client.ListScenes(ctx, connect.NewRequest(&managementv1.ListScenesRequest{}))
	if err != nil || len(list.Msg.GetScenes()) != 1 {
		t.Fatalf("ListScenes = %v, %v", list, err)
	}
	if got := list.Msg.GetScenes()[0].GetAgentIds(); len(got) != 1 {
		t.Fatalf("listed line-up = %v", got)
	}

	up, err := client.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{
		Id: sc.GetId(), Name: "Tavern",
	}))
	if err != nil || up.Msg.GetScene().GetName() != "Tavern" || len(up.Msg.GetScene().GetAgentIds()) != 0 {
		t.Fatalf("UpdateScene = %v, %v", up, err)
	}

	if _, err := client.DeleteScene(ctx, connect.NewRequest(&managementv1.DeleteSceneRequest{Id: sc.GetId()})); err != nil {
		t.Fatalf("DeleteScene: %v", err)
	}
	if len(store.scenes) != 0 {
		t.Fatalf("scene not deleted")
	}
}

// TestScenesErrorCodes pins the codes the rpc comments promise, and the
// Glyphoxa-Error-Reason the web keys on instead of the message text.
func TestScenesErrorCodes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := uuid.New().String()

	cases := []struct {
		name   string
		err    error
		call   func(c managementv1connect.CampaignServiceClient) error
		want   connect.Code
		reason string
	}{
		{"blank name", nil, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{Name: "  "}))
			return err
		}, connect.CodeInvalidArgument, "scene_name_blank"},
		{"blank name on update", nil, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{Id: id, Name: ""}))
			return err
		}, connect.CodeInvalidArgument, "scene_name_blank"},
		{"bad agent id", nil, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{Name: "Pub", AgentIds: []string{"x"}}))
			return err
		}, connect.CodeInvalidArgument, "scene_agent_invalid"},
		{"not a character of the campaign", storage.ErrSceneAgentInvalid, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{Name: "Pub"}))
			return err
		}, connect.CodeInvalidArgument, "scene_agent_invalid"},
		{"reserved name", storage.ErrSceneNameReserved, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{Name: "None"}))
			return err
		}, connect.CodeInvalidArgument, "scene_name_reserved"},
		{"reserved name on update", storage.ErrSceneNameReserved, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{Id: id, Name: "none"}))
			return err
		}, connect.CodeInvalidArgument, "scene_name_reserved"},
		{"other invalid scene", storage.ErrInvalidScene, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{Name: "Pub"}))
			return err
		}, connect.CodeInvalidArgument, ""},
		{"duplicate on create", storage.ErrConflict, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{Name: "Pub"}))
			return err
		}, connect.CodeAlreadyExists, "scene_name_taken"},
		{"campaign full", storage.ErrSceneLimit, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{Name: "Pub"}))
			return err
		}, connect.CodeResourceExhausted, ""},
		{"duplicate on update", storage.ErrConflict, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{Id: id, Name: "Pub"}))
			return err
		}, connect.CodeAlreadyExists, "scene_name_taken"},
		{"unknown on update", storage.ErrNotFound, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{Id: id, Name: "Pub"}))
			return err
		}, connect.CodeNotFound, "scene_not_found"},
		{"bad id on update", nil, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{Id: "nope", Name: "Pub"}))
			return err
		}, connect.CodeInvalidArgument, ""},
		{"unknown on delete", storage.ErrNotFound, func(c managementv1connect.CampaignServiceClient) error {
			_, err := c.DeleteScene(ctx, connect.NewRequest(&managementv1.DeleteSceneRequest{Id: id}))
			return err
		}, connect.CodeNotFound, "scene_not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeSceneStore()
			store.err = tc.err
			err := tc.call(sceneClient(t, store))
			wantRefusal(t, tc.name, err, tc.want, tc.reason)
			if strings.HasPrefix(tc.reason, "scene_name_") && tc.reason != "scene_name_taken" && !strings.Contains(err.Error(), "name") {
				t.Errorf("name refusal message %q lost the word name the web keys on", err)
			}
		})
	}
}

func TestScenesBackdropLinkAndRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newFakeSceneStore()
	c := sceneClient(t, store)

	mapID, nodeID := uuid.NewString(), uuid.NewString()

	// Create with map backdrop.
	cr, err := c.CreateScene(ctx, connect.NewRequest(&managementv1.CreateSceneRequest{
		Name:          "Harbor",
		BackdropMapId: mapID,
	}))
	if err != nil {
		t.Fatalf("CreateScene(map): %v", err)
	}
	sc := cr.Msg.GetScene()
	if sc.GetBackdropMapId() != mapID || sc.GetBackdropNodeId() != "" || !sc.GetHasBackdrop() || sc.GetBackdropRev() == "" {
		t.Fatalf("created scene backdrop = %+v", sc)
	}

	// Update to node backdrop.
	up, err := c.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{
		Id:             sc.GetId(),
		Name:           "Harbor",
		BackdropNodeId: nodeID,
	}))
	if err != nil {
		t.Fatalf("UpdateScene(node): %v", err)
	}
	if up.Msg.GetScene().GetBackdropNodeId() != nodeID || up.Msg.GetScene().GetBackdropMapId() != "" || !up.Msg.GetScene().GetHasBackdrop() {
		t.Fatalf("updated scene backdrop = %+v", up.Msg.GetScene())
	}

	// Clear backdrop back to none.
	cl, err := c.UpdateScene(ctx, connect.NewRequest(&managementv1.UpdateSceneRequest{
		Id:   sc.GetId(),
		Name: "Harbor",
	}))
	if err != nil {
		t.Fatalf("UpdateScene(clear): %v", err)
	}
	if cl.Msg.GetScene().GetBackdropMapId() != "" || cl.Msg.GetScene().GetBackdropNodeId() != "" || cl.Msg.GetScene().GetHasBackdrop() || cl.Msg.GetScene().GetBackdropRev() != "" {
		t.Fatalf("cleared scene backdrop = %+v", cl.Msg.GetScene())
	}

	// Refusals carry scene_backdrop_invalid.
	refusals := []struct {
		name  string
		store error
		req   *managementv1.CreateSceneRequest
	}{
		{"both map and node set", nil, &managementv1.CreateSceneRequest{Name: "X", BackdropMapId: mapID, BackdropNodeId: nodeID}},
		{"invalid map uuid", nil, &managementv1.CreateSceneRequest{Name: "X", BackdropMapId: "not-a-uuid"}},
		{"invalid node uuid", nil, &managementv1.CreateSceneRequest{Name: "X", BackdropNodeId: "not-a-uuid"}},
		{"store rejects cross-campaign backdrop", storage.ErrSceneBackdropInvalid, &managementv1.CreateSceneRequest{Name: "X", BackdropMapId: mapID}},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeSceneStore()
			st.err = tc.store
			_, err := sceneClient(t, st).CreateScene(ctx, connect.NewRequest(tc.req))
			wantRefusal(t, tc.name, err, connect.CodeInvalidArgument, "scene_backdrop_invalid")
		})
	}
}
