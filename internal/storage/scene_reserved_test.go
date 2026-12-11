package storage

import (
	"errors"
	"testing"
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
