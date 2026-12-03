//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// max_guests at redemption (ADR-0069 S3): redemption runs in the OAuth
// callback, so the redeem transaction counts the host Tenant's guests itself.
func TestRedeemCampaignInvitation_GuestLimit(t *testing.T) {
	w := newGuestWorld(t)
	ctx := context.Background()
	// One guest already, in the OTHER Campaign: the limit is per Tenant.
	w.addGuest(t, w.beta, otherDiscordID, "wiki.read")
	w.mintCampaign(t, w.alpha, "full-link", nil)
	usersBefore := countAccessRows(t, w.pool, `SELECT count(*) FROM users`)

	p := redemption(guestDiscordID, "Mika")
	p.MaxGuests = 1
	_, err := w.st.RedeemCampaignInvitation(ctx, "full-link", p)
	if !errors.Is(err, storage.ErrGuestLimit) {
		t.Fatalf("err = %v, want ErrGuestLimit", err)
	}
	if n := countAccessRows(t, w.pool, `SELECT count(*) FROM users`); n != usersBefore {
		t.Errorf("a refused redemption wrote a users row (%d -> %d)", usersBefore, n)
	}
	if invitationUses(t, w.st, "full-link") != 0 {
		t.Error("a refused redemption counted a use")
	}
	// Room for one more: admitted.
	p.MaxGuests = 2
	if _, err := w.st.RedeemCampaignInvitation(ctx, "full-link", p); err != nil {
		t.Fatalf("under the limit: %v", err)
	}
}

func TestRedeemCampaignInvitation_GuestLimitExistingGuestUnaffected(t *testing.T) {
	w := newGuestWorld(t)
	ctx := context.Background()
	w.mintCampaign(t, w.alpha, "link", nil)
	if _, err := w.st.RedeemCampaignInvitation(ctx, "link", redemption(guestDiscordID, "Mika")); err != nil {
		t.Fatal(err)
	}
	// The Tenant is now at a limit of 1; the guest reopening their link is a
	// sign-in, not a new guest.
	p := redemption(guestDiscordID, "Mika")
	p.MaxGuests = 1
	if _, err := w.st.RedeemCampaignInvitation(ctx, "link", p); err != nil {
		t.Fatalf("existing guest refused: %v", err)
	}
}
