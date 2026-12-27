//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestMachineTokenAndPairingCodeLifecycle(t *testing.T) {
	ctx := context.Background()
	st, _ := migratedWithPool(t)

	tenantID, err := st.CreateTenant(ctx, "Token Test Co")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	campA, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Camp A", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign A: %v", err)
	}
	campB, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Camp B", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign B: %v", err)
	}

	// Create valid token and expired token.
	future := time.Now().UTC().Add(24 * time.Hour)
	past := time.Now().UTC().Add(-time.Minute)
	tok, err := st.CreateMachineToken(ctx, storage.NewMachineToken{
		TenantID:   tenantID,
		CampaignID: campA,
		Name:       "Foundry Main",
		TokenHash:  "hash-valid-1",
		LastFour:   "abcd",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     []string{storage.TokenScopeMapWrite, storage.TokenScopeKGWrite},
		ExpiresAt:  &future,
	})
	if err != nil {
		t.Fatalf("CreateMachineToken valid: %v", err)
	}
	if _, err := st.CreateMachineToken(ctx, storage.NewMachineToken{
		TenantID:   tenantID,
		CampaignID: campA,
		Name:       "Expired Token",
		TokenHash:  "hash-expired-1",
		LastFour:   "9999",
		Visibility: storage.TokenVisibilityPlayer,
		Scopes:     []string{storage.TokenScopeKGRead},
		ExpiresAt:  &past,
	}); err != nil {
		t.Fatalf("CreateMachineToken expired: %v", err)
	}

	// Valid token authenticates and populates last_used_at.
	authed, err := st.AuthenticateMachineToken(ctx, "hash-valid-1")
	if err != nil {
		t.Fatalf("AuthenticateMachineToken valid: %v", err)
	}
	if authed.ID != tok.ID || authed.CampaignID != campA {
		t.Fatalf("unexpected authed token: %+v", authed)
	}
	listed, err := st.ListMachineTokens(ctx, campA)
	if err != nil {
		t.Fatalf("ListMachineTokens: %v", err)
	}
	var sawLastUsed bool
	for _, item := range listed {
		if item.ID == tok.ID && item.LastUsedAt != nil {
			sawLastUsed = true
		}
	}
	if !sawLastUsed {
		t.Error("expected AuthenticateMachineToken to update last_used_at in storage")
	}

	// Expired token is rejected.
	if _, err := st.AuthenticateMachineToken(ctx, "hash-expired-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired token err = %v, want ErrNotFound", err)
	}

	// Cross-campaign revoke fails with ErrNotFound.
	if err := st.RevokeMachineToken(ctx, campB, tok.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("cross-campaign revoke err = %v, want ErrNotFound", err)
	}

	// Revoke in owning campaign succeeds and blocks subsequent authentication.
	if err := st.RevokeMachineToken(ctx, campA, tok.ID); err != nil {
		t.Fatalf("RevokeMachineToken: %v", err)
	}
	if _, err := st.AuthenticateMachineToken(ctx, "hash-valid-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("revoked token err = %v, want ErrNotFound", err)
	}

	// Concurrent single-use pairing code redemption: exactly 1 of N wins.
	codeHash := "pair-code-hash-race"
	if _, err := st.CreateBridgePairingCode(ctx, storage.NewBridgePairingCode{
		TenantID:   tenantID,
		CampaignID: campA,
		Name:       "Foundry Race",
		CodeHash:   codeHash,
		Visibility: storage.TokenVisibilityGM,
		Scopes:     []string{storage.TokenScopeMapWrite},
		ExpiresAt:  time.Now().UTC().Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateBridgePairingCode: %v", err)
	}

	const racers = 8
	var wins atomic.Int32
	var wg sync.WaitGroup
	wg.Add(racers)
	for i := range racers {
		go func(idx int) {
			defer wg.Done()
			_, rerr := st.RedeemBridgePairingCode(ctx, codeHash, fmt.Sprintf("redeemed-hash-%d", idx), fmt.Sprintf("000%d", idx))
			if rerr == nil {
				wins.Add(1)
			} else if !errors.Is(rerr, storage.ErrNotFound) {
				t.Errorf("racer %d unexpected error: %v", idx, rerr)
			}
		}(i)
	}
	wg.Wait()
	if got := wins.Load(); got != 1 {
		t.Fatalf("concurrent RedeemBridgePairingCode wins = %d, want exactly 1", got)
	}

	// Expired pairing code is rejected on redeem and cleaned up by PurgeExpiredPairingCodes.
	if _, err := st.CreateBridgePairingCode(ctx, storage.NewBridgePairingCode{
		TenantID:   tenantID,
		CampaignID: campA,
		Name:       "Expired Pair",
		CodeHash:   "pair-expired",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     []string{storage.TokenScopeMapWrite},
		ExpiresAt:  time.Now().UTC().Add(-25 * time.Hour),
	}); err != nil {
		t.Fatalf("CreateBridgePairingCode expired: %v", err)
	}
	if _, err := st.RedeemBridgePairingCode(ctx, "pair-expired", "tok-exp", "eeee"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expired pairing code redeem err = %v, want ErrNotFound", err)
	}
	purged, err := st.PurgeExpiredPairingCodes(ctx)
	if err != nil || purged < 1 {
		t.Fatalf("PurgeExpiredPairingCodes = (%d, %v), want >=1, nil", purged, err)
	}

	// All canonical scopes (including the four 00081 additions) round-trip on
	// both machine_tokens and bridge_pairing_codes.
	expTok, err := st.CreateMachineToken(ctx, storage.NewMachineToken{
		TenantID:   tenantID,
		CampaignID: campA,
		Name:       "Full Scope Token",
		TokenHash:  "hash-full-scopes",
		LastFour:   "f001",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     storage.AllTokenScopes,
	})
	if err != nil {
		t.Fatalf("CreateMachineToken full scopes: %v", err)
	}
	for _, sc := range []string{
		storage.TokenScopeGlyphoxaRead,
		storage.TokenScopeCastWrite,
		storage.TokenScopeCampaignWrite,
		storage.TokenScopeSessionWrite,
	} {
		if !expTok.HasScope(sc) {
			t.Errorf("full-scope token missing scope %q: %v", sc, expTok.Scopes)
		}
	}
	expCode, err := st.CreateBridgePairingCode(ctx, storage.NewBridgePairingCode{
		TenantID:   tenantID,
		CampaignID: campA,
		Name:       "Full Scope Pair",
		CodeHash:   "pair-full-scopes",
		Visibility: storage.TokenVisibilityGM,
		Scopes:     storage.AllTokenScopes,
		ExpiresAt:  time.Now().UTC().Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateBridgePairingCode full scopes: %v", err)
	}
	if len(expCode.Scopes) != len(storage.AllTokenScopes) {
		t.Fatalf("pairing code scopes = %v, want %v", expCode.Scopes, storage.AllTokenScopes)
	}
}

func TestExternalIDResolvers(t *testing.T) {
	ctx := context.Background()
	st, _ := migratedWithPool(t)

	tenantID, err := st.CreateTenant(ctx, "ExtID Co")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	campID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "ExtID Camp", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}

	node, err := st.CreateNode(ctx, storage.NewKGNode{
		CampaignID:     campID,
		Type:           storage.KGNodeLocation,
		Name:           "Yawning Portal",
		Body:           "Famous tavern.",
		ExternalSource: "foundry",
		ExternalID:     "JournalEntry.yp01",
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}

	gotNode, err := st.ResolveNodeByExternalID(ctx, campID, "foundry", "JournalEntry.yp01")
	if err != nil || gotNode.ID != node.ID {
		t.Fatalf("ResolveNodeByExternalID = (%v, %v), want %v", gotNode.ID, err, node.ID)
	}
	if _, err := st.ResolveNodeByExternalID(ctx, campID, "foundry", "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing node err = %v, want ErrNotFound", err)
	}

	// Duplicate external_id triggers ErrConflict rather than guessing.
	if _, err := st.CreateNode(ctx, storage.NewKGNode{
		CampaignID:     campID,
		Type:           storage.KGNodeLocation,
		Name:           "Duplicate Portal",
		Body:           "Dup.",
		ExternalSource: "foundry",
		ExternalID:     "JournalEntry.yp01",
	}); err != nil {
		t.Fatalf("CreateNode duplicate: %v", err)
	}
	if _, err := st.ResolveNodeByExternalID(ctx, campID, "foundry", "JournalEntry.yp01"); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("duplicate node err = %v, want ErrConflict", err)
	}

	// Map + Pin external ID resolution.
	m, err := st.CreateMap(ctx, storage.NewCampaignMap{
		CampaignID:     campID,
		Name:           "Waterdeep",
		BlobKey:        "maps/waterdeep.png",
		WidthPx:        800,
		HeightPx:       600,
		ExternalSource: "foundry",
		ExternalID:     "Scene.wd01",
	})
	if err != nil {
		t.Fatalf("CreateMap: %v", err)
	}
	gotMap, err := st.ResolveMapByExternalID(ctx, campID, "foundry", "Scene.wd01")
	if err != nil || gotMap.ID != m.ID {
		t.Fatalf("ResolveMapByExternalID = (%v, %v), want %v", gotMap.ID, err, m.ID)
	}

	pin, err := st.CreatePin(ctx, storage.NewMapPin{
		MapID:          m.ID,
		CampaignID:     campID,
		NodeID:         node.ID,
		X:              0.5,
		Y:              0.5,
		LabelOverride:  "Portal",
		ExternalSource: "foundry",
		ExternalID:     "Note.p01",
	})
	if err != nil {
		t.Fatalf("CreatePin: %v", err)
	}
	gotPin, err := st.ResolvePinByExternalID(ctx, campID, m.ID, "foundry", "Note.p01")
	if err != nil || gotPin.ID != pin.ID {
		t.Fatalf("ResolvePinByExternalID = (%v, %v), want %v", gotPin.ID, err, pin.ID)
	}
}
