package rpc

import (
	"context"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The two derived Character flags the panels gate on reach the wire as stored.
func TestToProtoCharacter_CarriesGuestAndEntryFlags(t *testing.T) {
	for _, c := range []storage.Character{
		{Name: "Kira", PlayerHasAccount: true, PlayerIsGuest: true, EntryReadable: true},
		{Name: "Vex", PlayerHasAccount: true},
	} {
		pc := toProtoCharacter(context.Background(), c)
		if pc.GetPlayerIsGuest() != c.PlayerIsGuest || pc.GetEntryReadable() != c.EntryReadable {
			t.Errorf("%s: wire (guest=%v, readable=%v), stored (guest=%v, readable=%v)",
				c.Name, pc.GetPlayerIsGuest(), pc.GetEntryReadable(), c.PlayerIsGuest, c.EntryReadable)
		}
	}
}
