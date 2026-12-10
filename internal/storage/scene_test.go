//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Scenes (ADR-0072): a prepared place or situation of a Campaign with the
// Character NPCs present in it.

func mkCharacter(t *testing.T, st *storage.Store, campaignID uuid.UUID, name string) uuid.UUID {
	t.Helper()
	id, err := st.CreateAgent(context.Background(), storage.NewAgent{
		CampaignID: campaignID, Role: storage.AgentRoleCharacter, Name: name,
	})
	if err != nil {
		t.Fatalf("CreateAgent %q: %v", name, err)
	}
	return id
}

func butlerOf(t *testing.T, st *storage.Store, campaignID uuid.UUID) uuid.UUID {
	t.Helper()
	agents, err := st.ListAgents(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	for _, a := range agents {
		if a.Role == storage.AgentRoleButler {
			return a.ID
		}
	}
	t.Fatal("campaign has no Butler")
	return uuid.Nil
}

func sameIDs(got, want []uuid.UUID) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestScene_CreateAndList: a created Scene lists with its note and its line-up
// in agent-name order, and Scenes list in case-insensitive name order.
func TestScene_CreateAndList(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	zed := mkCharacter(t, st, campaignID, "Zed")
	anna := mkCharacter(t, st, campaignID, "anna")
	mkCharacter(t, st, campaignID, "Bart")

	shop, err := st.CreateScene(ctx, campaignID, storage.SceneInput{
		Name: "  The shop ", Note: "Dusty shelves.", AgentIDs: []uuid.UUID{zed, anna, zed},
	})
	if err != nil {
		t.Fatalf("CreateScene: %v", err)
	}
	if shop.Name != "The shop" || shop.Note != "Dusty shelves." {
		t.Fatalf("created = %+v", shop)
	}
	if !sameIDs(shop.AgentIDs, []uuid.UUID{anna, zed}) {
		t.Fatalf("created line-up = %v, want [anna zed]", shop.AgentIDs)
	}
	if _, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "an alley"}); err != nil {
		t.Fatalf("CreateScene alley: %v", err)
	}

	scenes, err := st.ListScenes(ctx, campaignID)
	if err != nil {
		t.Fatalf("ListScenes: %v", err)
	}
	if len(scenes) != 2 || scenes[0].Name != "an alley" || scenes[1].Name != "The shop" {
		t.Fatalf("scenes = %+v", scenes)
	}
	if len(scenes[0].AgentIDs) != 0 || scenes[0].AgentIDs == nil {
		t.Fatalf("empty line-up must be an empty, non-nil slice: %#v", scenes[0].AgentIDs)
	}
	if !sameIDs(scenes[1].AgentIDs, []uuid.UUID{anna, zed}) {
		t.Fatalf("listed line-up = %v", scenes[1].AgentIDs)
	}

	got, err := st.GetScene(ctx, campaignID, shop.ID)
	if err != nil || got.Name != "The shop" || !sameIDs(got.AgentIDs, []uuid.UUID{anna, zed}) {
		t.Fatalf("GetScene = %+v, %v", got, err)
	}
	byName, err := st.SceneByName(ctx, campaignID, "THE SHOP")
	if err != nil || byName.ID != shop.ID {
		t.Fatalf("SceneByName = %+v, %v", byName, err)
	}
}

// TestScene_RejectsButlerAndForeignAgents: only Character NPCs of the same
// Campaign may be members.
func TestScene_RejectsButlerAndForeignAgents(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	_, _, otherCampaign := seedCampaign(t, dsn)

	butler := butlerOf(t, st, campaignID)
	foreign := mkCharacter(t, st, otherCampaign, "Spy")

	for name, id := range map[string]uuid.UUID{"butler": butler, "foreign": foreign, "unknown": uuid.New()} {
		_, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "Pub " + name, AgentIDs: []uuid.UUID{id}})
		if !errors.Is(err, storage.ErrInvalidScene) {
			t.Fatalf("%s member: err = %v, want ErrInvalidScene", name, err)
		}
	}
	if _, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "   "}); !errors.Is(err, storage.ErrInvalidScene) {
		t.Fatalf("blank name: err = %v", err)
	}
	scenes, err := st.ListScenes(ctx, campaignID)
	if err != nil || len(scenes) != 0 {
		t.Fatalf("refused writes landed: %+v, %v", scenes, err)
	}
}

// TestScene_DuplicateNameIsConflict: names are unique per Campaign,
// case-insensitively; another Campaign may reuse the name.
func TestScene_DuplicateNameIsConflict(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	_, _, otherCampaign := seedCampaign(t, dsn)

	if _, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "The Pub"}); err != nil {
		t.Fatalf("CreateScene: %v", err)
	}
	if _, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "the pub"}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("duplicate: err = %v, want ErrConflict", err)
	}
	if _, err := st.CreateScene(ctx, otherCampaign, storage.SceneInput{Name: "The Pub"}); err != nil {
		t.Fatalf("other campaign reuse: %v", err)
	}
}

// TestScene_UpdateReplacesLineUpAtomically: an update replaces name, note and
// line-up in one transaction; a refused member leaves the Scene as it was.
func TestScene_UpdateReplacesLineUpAtomically(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	bart := mkCharacter(t, st, campaignID, "Bart")
	greta := mkCharacter(t, st, campaignID, "Greta")
	sc, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "Pub", AgentIDs: []uuid.UUID{bart}})
	if err != nil {
		t.Fatalf("CreateScene: %v", err)
	}

	up, err := st.UpdateScene(ctx, campaignID, sc.ID, storage.SceneInput{Name: "Tavern", Note: "Loud.", AgentIDs: []uuid.UUID{greta}})
	if err != nil {
		t.Fatalf("UpdateScene: %v", err)
	}
	if up.Name != "Tavern" || up.Note != "Loud." || !sameIDs(up.AgentIDs, []uuid.UUID{greta}) {
		t.Fatalf("updated = %+v", up)
	}

	_, err = st.UpdateScene(ctx, campaignID, sc.ID, storage.SceneInput{Name: "Inn", AgentIDs: []uuid.UUID{butlerOf(t, st, campaignID)}})
	if !errors.Is(err, storage.ErrInvalidScene) {
		t.Fatalf("butler member: err = %v", err)
	}
	got, err := st.GetScene(ctx, campaignID, sc.ID)
	if err != nil || got.Name != "Tavern" || !sameIDs(got.AgentIDs, []uuid.UUID{greta}) {
		t.Fatalf("refused update half-applied: %+v, %v", got, err)
	}

	if _, err := st.UpdateScene(ctx, campaignID, uuid.New(), storage.SceneInput{Name: "X"}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("unknown id: err = %v", err)
	}
	other, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "Shop"})
	if err != nil {
		t.Fatalf("CreateScene shop: %v", err)
	}
	if _, err := st.UpdateScene(ctx, campaignID, other.ID, storage.SceneInput{Name: "TAVERN"}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("rename onto existing: err = %v", err)
	}
}

// TestScene_DeleteAndCascade: delete is campaign-scoped; deleting an Agent
// drops it from every line-up; deleting the Campaign drops its Scenes.
func TestScene_DeleteAndCascade(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	_, _, otherCampaign := seedCampaign(t, dsn)

	bart := mkCharacter(t, st, campaignID, "Bart")
	greta := mkCharacter(t, st, campaignID, "Greta")
	sc, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "Pub", AgentIDs: []uuid.UUID{bart, greta}})
	if err != nil {
		t.Fatalf("CreateScene: %v", err)
	}

	if err := st.DeleteScene(ctx, otherCampaign, sc.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("foreign delete: err = %v", err)
	}
	if _, err := st.GetScene(ctx, otherCampaign, sc.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("foreign get: err = %v", err)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM agents WHERE id = $1`, bart); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	got, err := st.GetScene(ctx, campaignID, sc.ID)
	if err != nil || !sameIDs(got.AgentIDs, []uuid.UUID{greta}) {
		t.Fatalf("after agent delete: %+v, %v", got, err)
	}

	if err := st.DeleteScene(ctx, campaignID, sc.ID); err != nil {
		t.Fatalf("DeleteScene: %v", err)
	}
	if _, err := st.GetScene(ctx, campaignID, sc.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("after delete: err = %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM scene_agent WHERE scene_id = $1`, sc.ID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("scene_agent rows left: %d, %v", n, err)
	}
}

// TestScene_PerCampaignCap: a Campaign holds at most MaxScenesPerCampaign
// Scenes. Scenes are not a Plan Limit of their own; this cap times the
// campaign limit bounds a Tenant.
func TestScene_PerCampaignCap(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	if _, err := pool.Exec(ctx,
		`INSERT INTO scene (campaign_id, name) SELECT $1, 'S' || g FROM generate_series(1, $2::int) g`,
		campaignID, storage.MaxScenesPerCampaign); err != nil {
		t.Fatalf("seed scenes: %v", err)
	}
	if _, err := st.CreateScene(ctx, campaignID, storage.SceneInput{Name: "One more"}); !errors.Is(err, storage.ErrSceneLimit) {
		t.Fatalf("over the cap: err = %v, want ErrSceneLimit", err)
	}
}
