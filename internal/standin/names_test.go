package standin_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/standin"
)

// TestMatchNames is the activation rail: a Stand-in is addressed by name, so a
// name that would route everyday speech, or another voice's turns, to it is
// refused; a bad alias is merely left out.
func TestMatchNames(t *testing.T) {
	taken := []string{"Bart", "the Barkeep", "Flo"}

	t.Run("free name and aliases are kept", func(t *testing.T) {
		kept, err := standin.MatchNames("Kira", []string{"Kiki", "Kira the Bold"}, taken, "en")
		if err != nil {
			t.Fatalf("unexpected refusal: %v", err)
		}
		if want := []string{"Kiki", "Kira the Bold"}; !slices.Equal(kept, want) {
			t.Errorf("kept = %q, want %q", kept, want)
		}
	})

	t.Run("common-word name is refused", func(t *testing.T) {
		_, err := standin.MatchNames("Wolf", nil, taken, "en")
		if !errors.Is(err, standin.ErrNameCollision) {
			t.Errorf("err = %v, want ErrNameCollision", err)
		}
	})

	t.Run("name equal to an Agent alias is refused", func(t *testing.T) {
		// Compared in normalized form: case and punctuation do not make it free.
		_, err := standin.MatchNames("The Barkeep!", nil, taken, "en")
		if !errors.Is(err, standin.ErrNameCollision) {
			t.Errorf("err = %v, want ErrNameCollision", err)
		}
	})

	t.Run("name with nothing to say is refused", func(t *testing.T) {
		_, err := standin.MatchNames(" — ", nil, nil, "en")
		if !errors.Is(err, standin.ErrNameCollision) {
			t.Errorf("err = %v, want ErrNameCollision", err)
		}
	})

	t.Run("colliding and common-word aliases are dropped", func(t *testing.T) {
		kept, err := standin.MatchNames("Kira",
			[]string{"flo", "Wolf", "Kiki", "  ", "KIKI", "kira"}, taken, "en")
		if err != nil {
			t.Fatalf("a bad alias must not refuse the name: %v", err)
		}
		if want := []string{"Kiki"}; !slices.Equal(kept, want) {
			t.Errorf("kept = %q, want %q", kept, want)
		}
	})
}
