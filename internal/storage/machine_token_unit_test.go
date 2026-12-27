package storage_test

import (
	"slices"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestTokenScopesCanonical(t *testing.T) {
	want := []string{
		storage.TokenScopeCampaignWrite,
		storage.TokenScopeCastWrite,
		storage.TokenScopeGlyphoxaRead,
		storage.TokenScopeKGRead,
		storage.TokenScopeKGWrite,
		storage.TokenScopeMapWrite,
		storage.TokenScopeRecapRead,
		storage.TokenScopeSessionWrite,
	}
	if !slices.Equal(storage.AllTokenScopes, want) {
		t.Fatalf("AllTokenScopes = %v, want %v", storage.AllTokenScopes, want)
	}
	if !slices.IsSorted(storage.AllTokenScopes) {
		t.Fatalf("AllTokenScopes is not sorted: %v", storage.AllTokenScopes)
	}
	for _, s := range want {
		if !storage.ValidTokenScope(s) {
			t.Errorf("ValidTokenScope(%q) = false, want true", s)
		}
	}
	for _, bad := range []string{"", "admin", "glyphoxa:write", "cast:read", "campaign:read", "session:read"} {
		if storage.ValidTokenScope(bad) {
			t.Errorf("ValidTokenScope(%q) = true, want false", bad)
		}
	}
}

func TestNormalizeTokenScopesExpanded(t *testing.T) {
	got, err := storage.NormalizeTokenScopes([]string{
		" " + storage.TokenScopeSessionWrite + " ",
		storage.TokenScopeGlyphoxaRead,
		storage.TokenScopeCampaignWrite,
		storage.TokenScopeCastWrite,
		storage.TokenScopeGlyphoxaRead,
	})
	if err != nil {
		t.Fatalf("NormalizeTokenScopes: %v", err)
	}
	want := []string{
		storage.TokenScopeCampaignWrite,
		storage.TokenScopeCastWrite,
		storage.TokenScopeGlyphoxaRead,
		storage.TokenScopeSessionWrite,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("NormalizeTokenScopes = %v, want %v", got, want)
	}
	if _, err := storage.NormalizeTokenScopes(nil); err == nil {
		t.Error("expected error for empty scope list")
	}
	if _, err := storage.NormalizeTokenScopes([]string{"unknown:scope"}); err == nil {
		t.Error("expected error for unknown scope")
	}
}
