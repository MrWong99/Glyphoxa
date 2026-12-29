package storage

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestSceneInput_ReservesNone: "none" is the word that ends the Scene on
// Discord and in the Table Action, so a Scene of that name could never be
// switched to. The refusal is its own sentinel and still an invalid Scene.
func TestSceneInput_ReservesNone(t *testing.T) {
	for _, name := range []string{"none", "None", "  NONE\t"} {
		err := SceneInput{Name: name}.Validate()
		if !errors.Is(err, ErrSceneNameReserved) || !errors.Is(err, ErrInvalidScene) {
			t.Errorf("Validate(%q) = %v, want ErrSceneNameReserved wrapping ErrInvalidScene", name, err)
		}
	}
	for _, name := range []string{"none of them", "Nonesuch", "The pub"} {
		if err := (SceneInput{Name: name}).Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", name, err)
		}
	}
	if err := (SceneInput{Name: " "}).Validate(); !errors.Is(err, ErrInvalidScene) || errors.Is(err, ErrSceneNameReserved) {
		t.Errorf("blank name = %v, want plain ErrInvalidScene", err)
	}
}

func TestSceneInput_BackdropMutualExclusion(t *testing.T) {
	mapID := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	nodeID := uuid.NullUUID{UUID: uuid.New(), Valid: true}
	if err := (SceneInput{Name: "Pub", BackdropMapID: mapID}).Validate(); err != nil {
		t.Errorf("map-only backdrop = %v, want nil", err)
	}
	if err := (SceneInput{Name: "Pub", BackdropNodeID: nodeID}).Validate(); err != nil {
		t.Errorf("node-only backdrop = %v, want nil", err)
	}
	err := SceneInput{Name: "Pub", BackdropMapID: mapID, BackdropNodeID: nodeID}.Validate()
	if !errors.Is(err, ErrSceneBackdropInvalid) || !errors.Is(err, ErrInvalidScene) {
		t.Errorf("both backdrops = %v, want ErrSceneBackdropInvalid wrapping ErrInvalidScene", err)
	}
}

func TestSceneWriteErr_OnlyBackdropConstraintsMapToInvalidBackdrop(t *testing.T) {
	for _, constraint := range []string{"scene_backdrop_map_fk", "scene_backdrop_node_fk", "scene_backdrop_exclusive"} {
		code := pgForeignKeyViolation
		if constraint == "scene_backdrop_exclusive" {
			code = pgCheckViolation
		}
		got := sceneWriteErr("create", &pgconn.PgError{Code: code, ConstraintName: constraint})
		if !errors.Is(got, ErrSceneBackdropInvalid) {
			t.Errorf("constraint %q: got %v, want ErrSceneBackdropInvalid", constraint, got)
		}
	}
	// A missing/deleted campaign FK must NOT be misclassified as an invalid backdrop.
	campFK := sceneWriteErr("create", &pgconn.PgError{Code: pgForeignKeyViolation, ConstraintName: "scene_campaign_id_fkey"})
	if errors.Is(campFK, ErrSceneBackdropInvalid) {
		t.Errorf("scene_campaign_id_fkey misclassified as ErrSceneBackdropInvalid: %v", campFK)
	}
}
