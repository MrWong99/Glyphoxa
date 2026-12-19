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
	s := storage.Scene{ID: uuid.New(), CampaignID: campaignID, Name: in.Name, Note: in.Note,
		AgentIDs: append([]uuid.UUID{}, in.AgentIDs...)}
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
