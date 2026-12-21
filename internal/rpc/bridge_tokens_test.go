package rpc_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/bridge"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeBridgeTokenStore struct {
	tokens map[uuid.UUID]storage.MachineToken
	codes  map[uuid.UUID]storage.BridgePairingCode
}

func newFakeBridgeTokenStore() *fakeBridgeTokenStore {
	return &fakeBridgeTokenStore{
		tokens: map[uuid.UUID]storage.MachineToken{},
		codes:  map[uuid.UUID]storage.BridgePairingCode{},
	}
}

func (f *fakeBridgeTokenStore) ListMachineTokens(_ context.Context, campaignID uuid.UUID) ([]storage.MachineToken, error) {
	var out []storage.MachineToken
	for _, t := range f.tokens {
		if t.CampaignID == campaignID {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakeBridgeTokenStore) CreateMachineToken(_ context.Context, n storage.NewMachineToken) (storage.MachineToken, error) {
	tok := storage.MachineToken{
		ID:         uuid.New(),
		TenantID:   n.TenantID,
		CampaignID: n.CampaignID,
		CreatedBy:  n.CreatedBy,
		Name:       n.Name,
		LastFour:   n.LastFour,
		Visibility: n.Visibility,
		Scopes:     append([]string(nil), n.Scopes...),
		ExpiresAt:  n.ExpiresAt,
		CreatedAt:  time.Now().UTC(),
	}
	f.tokens[tok.ID] = tok
	return tok, nil
}

func (f *fakeBridgeTokenStore) RevokeMachineToken(_ context.Context, campaignID, id uuid.UUID) error {
	tok, ok := f.tokens[id]
	if !ok || tok.CampaignID != campaignID || tok.RevokedAt != nil {
		return storage.ErrNotFound
	}
	now := time.Now().UTC()
	tok.RevokedAt = &now
	f.tokens[id] = tok
	return nil
}

func (f *fakeBridgeTokenStore) CreateBridgePairingCode(_ context.Context, n storage.NewBridgePairingCode) (storage.BridgePairingCode, error) {
	code := storage.BridgePairingCode{
		ID:             uuid.New(),
		TenantID:       n.TenantID,
		CampaignID:     n.CampaignID,
		CreatedBy:      n.CreatedBy,
		Name:           n.Name,
		Visibility:     n.Visibility,
		Scopes:         append([]string(nil), n.Scopes...),
		TokenExpiresAt: n.TokenExpiresAt,
		ExpiresAt:      n.ExpiresAt,
		CreatedAt:      time.Now().UTC(),
	}
	f.codes[code.ID] = code
	return code, nil
}

func (f *fakeBridgeTokenStore) ListActiveBridgePairingCodes(_ context.Context, campaignID uuid.UUID) ([]storage.BridgePairingCode, error) {
	var out []storage.BridgePairingCode
	for _, c := range f.codes {
		if c.CampaignID == campaignID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeBridgeTokenStore) RevokeBridgePairingCode(_ context.Context, campaignID, id uuid.UUID) error {
	c, ok := f.codes[id]
	if !ok || c.CampaignID != campaignID {
		return storage.ErrNotFound
	}
	delete(f.codes, id)
	return nil
}

func TestBridgeTokenRPCs(t *testing.T) {
	w := newHostWorld()
	w.active.campaign = w.guestCampaign
	w.active.forUser = w.guestCampaign
	gmUser := storage.User{ID: uuid.New(), DiscordUserID: "1001", Name: "GM"}

	bridgeStore := newFakeBridgeTokenStore()
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{
		Active: w.active,
		Bridge: bridgeStore,
	})

	gmCtx := auth.WithTenant(auth.WithUser(context.Background(), gmUser), w.tenant)
	guestCtx := asGuest(w.tenant, w.guestCampaign.ID, auth.RightWikiEdit, auth.RightMapsEdit)

	// Guest is refused on every bridge token RPC.
	if _, err := srv.ListMachineTokens(guestCtx, connect.NewRequest(&managementv1.ListMachineTokensRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("guest ListMachineTokens err = %v, want PermissionDenied", err)
	}
	if _, err := srv.CreateMachineToken(guestCtx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		Name: "Sneaky", Visibility: "gm", Scopes: []string{"map:write"},
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("guest CreateMachineToken err = %v, want PermissionDenied", err)
	}
	if _, err := srv.CreateBridgePairingCode(guestCtx, connect.NewRequest(&managementv1.CreateBridgePairingCodeRequest{
		Name: "Sneaky", Visibility: "gm", Scopes: []string{"map:write"},
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("guest CreateBridgePairingCode err = %v, want PermissionDenied", err)
	}

	// Unauthenticated is refused.
	if _, err := srv.ListMachineTokens(context.Background(), connect.NewRequest(&managementv1.ListMachineTokensRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("anon ListMachineTokens err = %v, want Unauthenticated", err)
	}

	// Validation rejects bad inputs.
	if _, err := srv.CreateMachineToken(gmCtx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		Name: "", Visibility: "gm", Scopes: []string{"map:write"},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty name err = %v, want InvalidArgument", err)
	}
	if _, err := srv.CreateMachineToken(gmCtx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		Name: "BadVis", Visibility: "admin", Scopes: []string{"map:write"},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad visibility err = %v, want InvalidArgument", err)
	}
	if _, err := srv.CreateMachineToken(gmCtx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		Name: "NoScope", Visibility: "gm", Scopes: nil,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty scopes err = %v, want InvalidArgument", err)
	}

	// GM creates a machine token directly.
	createResp, err := srv.CreateMachineToken(gmCtx, connect.NewRequest(&managementv1.CreateMachineTokenRequest{
		Name: "MCP Server", Visibility: "player", Scopes: []string{"kg:read", "recap:read"}, ExpiresInDays: 30,
	}))
	if err != nil {
		t.Fatalf("CreateMachineToken: %v", err)
	}
	if !strings.HasPrefix(createResp.Msg.GetRawToken(), bridge.TokenPrefix) {
		t.Fatalf("raw token %q missing glx_ prefix", createResp.Msg.GetRawToken())
	}
	if createResp.Msg.GetToken().GetVisibility() != "player" {
		t.Errorf("visibility = %q, want player", createResp.Msg.GetToken().GetVisibility())
	}

	// GM creates a 10-minute pairing code.
	pairResp, err := srv.CreateBridgePairingCode(gmCtx, connect.NewRequest(&managementv1.CreateBridgePairingCodeRequest{
		Name: "Foundry VTT", Visibility: "gm", Scopes: []string{"map:write", "kg:write"},
	}))
	if err != nil {
		t.Fatalf("CreateBridgePairingCode: %v", err)
	}
	if len(pairResp.Msg.GetRawCode()) != 14 {
		t.Errorf("raw pairing code = %q, want XXXX-XXXX-XXXX", pairResp.Msg.GetRawCode())
	}

	// List returns both.
	listResp, err := srv.ListMachineTokens(gmCtx, connect.NewRequest(&managementv1.ListMachineTokensRequest{}))
	if err != nil {
		t.Fatalf("ListMachineTokens: %v", err)
	}
	if len(listResp.Msg.GetTokens()) != 1 || len(listResp.Msg.GetPairingCodes()) != 1 {
		t.Fatalf("list counts = (%d tokens, %d codes), want (1, 1)", len(listResp.Msg.GetTokens()), len(listResp.Msg.GetPairingCodes()))
	}

	// Revoke token and pairing code.
	if _, err := srv.RevokeMachineToken(gmCtx, connect.NewRequest(&managementv1.RevokeMachineTokenRequest{
		Id: createResp.Msg.GetToken().GetId(),
	})); err != nil {
		t.Fatalf("RevokeMachineToken: %v", err)
	}
	if _, err := srv.RevokeMachineToken(gmCtx, connect.NewRequest(&managementv1.RevokeMachineTokenRequest{
		Id: createResp.Msg.GetToken().GetId(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("second RevokeMachineToken err = %v, want NotFound", err)
	}
	if _, err := srv.RevokeBridgePairingCode(gmCtx, connect.NewRequest(&managementv1.RevokeBridgePairingCodeRequest{
		Id: pairResp.Msg.GetPairingCode().GetId(),
	})); err != nil {
		t.Fatalf("RevokeBridgePairingCode: %v", err)
	}
}
