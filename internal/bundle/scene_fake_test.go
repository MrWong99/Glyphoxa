package bundle_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Scenes in the bundle (ADR-0072, format v5): a Scene travels with its name,
// note and line-up, the members as Agent refs the import remaps.

func (f *fakeStore) ListScenes(_ context.Context, campaignID uuid.UUID) ([]storage.Scene, error) {
	var out []storage.Scene
	for _, s := range f.scenes {
		if s.CampaignID == campaignID {
			out = append(out, s)
		}
	}
	return out, nil
}

// CreateScene emulates the real adapter's rule: members are Character NPCs of
// the same Campaign.
func (f *fakeStore) CreateScene(_ context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error) {
	if err := in.Validate(); err != nil {
		return storage.Scene{}, err
	}
	for _, id := range in.AgentIDs {
		ok := false
		for _, a := range f.agents {
			if a.ID == id && a.CampaignID == campaignID && a.Role == storage.AgentRoleCharacter {
				ok = true
			}
		}
		if !ok {
			return storage.Scene{}, storage.ErrSceneAgentInvalid
		}
	}
	s := storage.Scene{
		ID: uuid.New(), CampaignID: campaignID, Name: in.Name, Note: in.Note,
		AgentIDs:       append([]uuid.UUID{}, in.AgentIDs...),
		BackdropMapID:  in.BackdropMapID,
		BackdropNodeID: in.BackdropNodeID,
	}
	f.scenes = append(f.scenes, s)
	return s, nil
}

func seedScene(t *testing.T, f *fakeStore, campaignID, bartID uuid.UUID) {
	t.Helper()
	if _, err := f.CreateScene(context.Background(), campaignID, storage.SceneInput{
		Name: "The pub", Note: "Smoky.", AgentIDs: []uuid.UUID{bartID},
	}); err != nil {
		t.Fatalf("seed scene: %v", err)
	}
}

func TestExportImport_ScenesRoundTripWithRemappedMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src := newFakeStore()
	campaignID, bartID := seedFakeCampaign(t, src)
	seedScene(t, src, campaignID, bartID)

	b, err := bundle.Export(ctx, src, campaignID, bundle.ExportOptions{})
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if b.FormatVersion != bundle.FormatVersion {
		t.Errorf("format_version = %d, want %d", b.FormatVersion, bundle.FormatVersion)
	}
	if len(b.Campaign.Scenes) != 1 {
		t.Fatalf("scenes = %+v, want the pub", b.Campaign.Scenes)
	}
	sc := b.Campaign.Scenes[0]
	if sc.Name != "The pub" || sc.Note != "Smoky." || !slices.Equal(sc.AgentIDs, []string{bartID.String()}) {
		t.Fatalf("exported scene = %+v", sc)
	}

	dst := newFakeStore()
	res, err := bundle.Import(ctx, dst, uuid.New(), b)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Scenes != 1 {
		t.Errorf("res.Scenes = %d, want 1", res.Scenes)
	}
	got, _ := dst.ListScenes(ctx, res.CampaignID)
	newBart := res.AgentIDs[bartID.String()]
	if len(got) != 1 || got[0].Name != "The pub" || !slices.Equal(got[0].AgentIDs, []uuid.UUID{newBart}) || newBart == bartID {
		t.Fatalf("imported scenes = %+v (bart remapped to %s)", got, newBart)
	}
}

func TestImport_SceneRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src := newFakeStore()
	campaignID, bartID := seedFakeCampaign(t, src)
	seedScene(t, src, campaignID, bartID)
	b, err := bundle.Export(ctx, src, campaignID, bundle.ExportOptions{})
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	// An Agent ref the bundle does not carry.
	b.Campaign.Scenes[0].AgentIDs = []string{"nobody"}
	if _, err := bundle.Import(ctx, newFakeStore(), uuid.New(), b); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Errorf("unknown member: err = %v, want ErrInvalidBundle", err)
	}

	// The Butler is never in a Scene.
	var butlerRef string
	for _, a := range b.Campaign.Agents {
		if a.Role == string(storage.AgentRoleButler) {
			butlerRef = a.ID
		}
	}
	b.Campaign.Scenes[0].AgentIDs = []string{butlerRef}
	if _, err := bundle.Import(ctx, newFakeStore(), uuid.New(), b); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Errorf("butler member: err = %v, want ErrInvalidBundle", err)
	}

	// "none" ends the Scene, so a Scene of that name is invalid like any other.
	b.Campaign.Scenes[0].AgentIDs = nil
	b.Campaign.Scenes[0].Name = " None "
	if _, err := bundle.Import(ctx, newFakeStore(), uuid.New(), b); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Errorf("reserved name: err = %v, want ErrInvalidBundle", err)
	}

	// A v4 bundle (no scenes) still imports.
	b.Campaign.Scenes = nil
	b.FormatVersion = 4
	if _, err := bundle.Import(ctx, newFakeStore(), uuid.New(), b); err != nil {
		t.Errorf("v4 bundle: %v", err)
	}
}

func TestExportImport_SceneBackdropRefsRemappedAndValidated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src := newFakeStore()
	campaignID, bartID := seedFakeCampaign(t, src)
	// Configure a guild-specific Discord channel and verify it is NEVER exported.
	for i := range src.campaigns {
		if src.campaigns[i].ID == campaignID {
			src.campaigns[i].SceneDiscordChannelID = "123456789012345678"
		}
	}

	m, err := src.CreateMap(ctx, storage.NewCampaignMap{
		CampaignID: campaignID, Name: "City Map", WidthPx: 100, HeightPx: 100,
	})
	if err != nil {
		t.Fatalf("CreateMap: %v", err)
	}
	n, err := src.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campaignID, Type: storage.KGNodeLocation, Name: "Old Mill",
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if _, err := src.CreateScene(ctx, campaignID, storage.SceneInput{
		Name: "Market", AgentIDs: []uuid.UUID{bartID},
		BackdropMapID: uuid.NullUUID{UUID: m.ID, Valid: true},
	}); err != nil {
		t.Fatalf("CreateScene(map): %v", err)
	}
	if _, err := src.CreateScene(ctx, campaignID, storage.SceneInput{
		Name: "Mill", AgentIDs: []uuid.UUID{bartID},
		BackdropNodeID: uuid.NullUUID{UUID: n.ID, Valid: true},
	}); err != nil {
		t.Fatalf("CreateScene(node): %v", err)
	}

	b, err := bundle.Export(ctx, src, campaignID, bundle.ExportOptions{})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(b.Campaign.Scenes) != 2 {
		t.Fatalf("exported scenes = %d, want 2", len(b.Campaign.Scenes))
	}

	dst := newFakeStore()
	res, err := bundle.Import(ctx, dst, uuid.New(), b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	importedScenes, _ := dst.ListScenes(ctx, res.CampaignID)
	importedMaps, _ := dst.ListMaps(ctx, res.CampaignID)
	importedNodes, _ := dst.ListNodes(ctx, res.CampaignID)
	if len(importedScenes) != 2 {
		t.Fatalf("imported scenes = %d, want 2", len(importedScenes))
	}
	var newMapID, newNodeID uuid.UUID
	for _, mp := range importedMaps {
		if mp.Name == "City Map" {
			newMapID = mp.ID
		}
	}
	for _, nd := range importedNodes {
		if nd.Name == "Old Mill" {
			newNodeID = nd.ID
		}
	}
	if newMapID == uuid.Nil || newMapID == m.ID || newNodeID == uuid.Nil || newNodeID == n.ID {
		t.Fatalf("expected fresh UUIDs for map (%s) and node (%s)", newMapID, newNodeID)
	}
	for _, sc := range importedScenes {
		switch sc.Name {
		case "Market":
			if !sc.BackdropMapID.Valid || sc.BackdropMapID.UUID != newMapID || sc.BackdropNodeID.Valid {
				t.Errorf("Market backdrop = map:%v node:%v, want map:%s", sc.BackdropMapID, sc.BackdropNodeID, newMapID)
			}
		case "Mill":
			if !sc.BackdropNodeID.Valid || sc.BackdropNodeID.UUID != newNodeID || sc.BackdropMapID.Valid {
				t.Errorf("Mill backdrop = map:%v node:%v, want node:%s", sc.BackdropMapID, sc.BackdropNodeID, newNodeID)
			}
		}
	}
	// Guild-specific Discord channel is never carried onto the imported campaign.
	for _, camp := range dst.campaigns {
		if camp.ID == res.CampaignID && camp.SceneDiscordChannelID != "" {
			t.Errorf("imported campaign carried guild-specific scene_discord_channel_id = %q", camp.SceneDiscordChannelID)
		}
	}

	// Refusals: both set, unknown map ref, unknown node ref.
	badBoth := *b
	badBoth.Campaign.Scenes = []bundle.Scene{{Name: "Bad", BackdropMapID: m.ID.String(), BackdropNodeID: n.ID.String()}}
	if _, err := bundle.Import(ctx, newFakeStore(), uuid.New(), &badBoth); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Errorf("both backdrop refs: err = %v, want ErrInvalidBundle", err)
	}
	badMap := *b
	badMap.Campaign.Scenes = []bundle.Scene{{Name: "Bad", BackdropMapID: "missing-map"}}
	if _, err := bundle.Import(ctx, newFakeStore(), uuid.New(), &badMap); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Errorf("unknown map ref: err = %v, want ErrInvalidBundle", err)
	}
	badNode := *b
	badNode.Campaign.Scenes = []bundle.Scene{{Name: "Bad", BackdropNodeID: "missing-node"}}
	if _, err := bundle.Import(ctx, newFakeStore(), uuid.New(), &badNode); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Errorf("unknown node ref: err = %v, want ErrInvalidBundle", err)
	}
}
