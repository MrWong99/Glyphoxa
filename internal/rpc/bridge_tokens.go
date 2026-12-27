package rpc

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/bridge"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

const (
	maxMachineTokenNameRunes = 120
	maxTokenExpiryDays       = 365
)

// bridgeTokens is the GM-only CampaignService module for managing campaign-scoped
// machine tokens (glx_<random>) and 10-minute single-use pairing codes (ADR-0016
// amendment, #729). Every handler enforces GM-only access (no Campaign Guest
// may view, mint, or revoke machine credentials).
type bridgeTokens struct {
	bridgeStore  bridgeTokenStore
	bridgeActive *activeCampaignSource
	bridgeNow    func() time.Time
	bridgeMint   func() (raw, hash, lastFour string, err error)
	bridgePair   func() (displayCode, hash string, err error)
}

type bridgeTokenStore interface {
	ListMachineTokens(ctx context.Context, campaignID uuid.UUID) ([]storage.MachineToken, error)
	CreateMachineToken(ctx context.Context, n storage.NewMachineToken) (storage.MachineToken, error)
	RevokeMachineToken(ctx context.Context, campaignID, id uuid.UUID) error
	CreateBridgePairingCode(ctx context.Context, n storage.NewBridgePairingCode) (storage.BridgePairingCode, error)
	ListActiveBridgePairingCodes(ctx context.Context, campaignID uuid.UUID) ([]storage.BridgePairingCode, error)
	RevokeBridgePairingCode(ctx context.Context, campaignID, id uuid.UUID) error
}

func newBridgeTokens(store bridgeTokenStore, active *activeCampaignSource) *bridgeTokens {
	return &bridgeTokens{
		bridgeStore:  store,
		bridgeActive: active,
		bridgeNow:    time.Now,
		bridgeMint:   bridge.NewMachineToken,
		bridgePair:   bridge.NewPairingCode,
	}
}

func (s *bridgeTokens) requireGM(ctx context.Context) (storage.User, uuid.UUID, error) {
	u, ok := auth.CurrentUser(ctx)
	if !ok {
		return storage.User{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	if _, guest := auth.Guest(ctx); guest {
		return storage.User{}, uuid.Nil, connect.NewError(connect.CodePermissionDenied, errors.New("only the GM manages campaign bridge tokens"))
	}
	tenantID, ok := auth.TenantID(ctx)
	if !ok {
		return storage.User{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, errors.New("no tenant"))
	}
	return u, tenantID, nil
}

func machineTokenPB(t storage.MachineToken) *managementv1.MachineToken {
	out := &managementv1.MachineToken{
		Id:         t.ID.String(),
		Name:       t.Name,
		LastFour:   t.LastFour,
		Visibility: t.Visibility,
		Scopes:     t.Scopes,
		CreatedAt:  timestamppb.New(t.CreatedAt),
	}
	if t.ExpiresAt != nil {
		out.ExpiresAt = timestamppb.New(*t.ExpiresAt)
	}
	if t.RevokedAt != nil {
		out.RevokedAt = timestamppb.New(*t.RevokedAt)
	}
	if t.LastUsedAt != nil {
		out.LastUsedAt = timestamppb.New(*t.LastUsedAt)
	}
	return out
}

func pairingCodePB(p storage.BridgePairingCode) *managementv1.BridgePairingCode {
	out := &managementv1.BridgePairingCode{
		Id:         p.ID.String(),
		Name:       p.Name,
		Visibility: p.Visibility,
		Scopes:     p.Scopes,
		CreatedAt:  timestamppb.New(p.CreatedAt),
		ExpiresAt:  timestamppb.New(p.ExpiresAt),
	}
	if p.TokenExpiresAt != nil {
		out.TokenExpiresAt = timestamppb.New(*p.TokenExpiresAt)
	}
	return out
}

func validateTokenInputs(rawName, rawVis string, rawScopes []string, expiresInDays int32, now time.Time) (name, vis string, scopes []string, exp *time.Time, err error) {
	name = strings.TrimSpace(rawName)
	if name == "" {
		return "", "", nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("token name is required"))
	}
	if utf8.RuneCountInString(name) > maxMachineTokenNameRunes {
		return "", "", nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("token name is too long"))
	}
	vis = strings.TrimSpace(rawVis)
	if !storage.ValidTokenVisibility(vis) {
		return "", "", nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("visibility must be 'gm' or 'player'"))
	}
	scopes, serr := storage.NormalizeTokenScopes(rawScopes)
	if serr != nil {
		return "", "", nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("at least one valid scope is required (campaign:write, cast:write, glyphoxa:read, kg:read, kg:write, map:write, recap:read, session:write)"))
	}
	if expiresInDays < 0 || expiresInDays > maxTokenExpiryDays {
		return "", "", nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("expires_in_days must be between 0 and 365"))
	}
	if expiresInDays > 0 {
		t := now.UTC().Add(time.Duration(expiresInDays) * 24 * time.Hour)
		exp = &t
	}
	return name, vis, scopes, exp, nil
}

// ListMachineTokens lists the Campaign's machine tokens and active pairing codes.
func (s *bridgeTokens) ListMachineTokens(
	ctx context.Context, _ *connect.Request[managementv1.ListMachineTokensRequest],
) (*connect.Response[managementv1.ListMachineTokensResponse], error) {
	if _, _, err := s.requireGM(ctx); err != nil {
		return nil, err
	}
	c, err := s.bridgeActive.campaignFor(ctx, "ListMachineTokens")
	if err != nil {
		return nil, err
	}
	tokens, err := s.bridgeStore.ListMachineTokens(ctx, c.ID)
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "ListMachineTokens: list tokens failed", err, "campaign_id", c.ID)
	}
	codes, err := s.bridgeStore.ListActiveBridgePairingCodes(ctx, c.ID)
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "ListMachineTokens: list pairing codes failed", err, "campaign_id", c.ID)
	}
	return connect.NewResponse(&managementv1.ListMachineTokensResponse{
		Tokens:       mapSlice(tokens, machineTokenPB),
		PairingCodes: mapSlice(codes, pairingCodePB),
	}), nil
}

// CreateMachineToken mints a campaign-scoped glx_ bearer token directly and
// returns its plaintext secret ONCE.
func (s *bridgeTokens) CreateMachineToken(
	ctx context.Context, req *connect.Request[managementv1.CreateMachineTokenRequest],
) (*connect.Response[managementv1.CreateMachineTokenResponse], error) {
	caller, tenantID, err := s.requireGM(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.bridgeActive.campaignFor(ctx, "CreateMachineToken")
	if err != nil {
		return nil, err
	}
	name, vis, scopes, exp, err := validateTokenInputs(
		req.Msg.GetName(), req.Msg.GetVisibility(), req.Msg.GetScopes(), req.Msg.GetExpiresInDays(), s.bridgeNow(),
	)
	if err != nil {
		return nil, err
	}
	raw, hash, lastFour, err := s.bridgeMint()
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "CreateMachineToken: mint failed", err, "campaign_id", c.ID)
	}
	created, err := s.bridgeStore.CreateMachineToken(ctx, storage.NewMachineToken{
		TenantID:   tenantID,
		CampaignID: c.ID,
		CreatedBy:  uuid.NullUUID{UUID: caller.ID, Valid: caller.ID != uuid.Nil},
		Name:       name,
		TokenHash:  hash,
		LastFour:   lastFour,
		Visibility: vis,
		Scopes:     scopes,
		ExpiresAt:  exp,
	})
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "CreateMachineToken: store create failed", err, "campaign_id", c.ID)
	}
	return connect.NewResponse(&managementv1.CreateMachineTokenResponse{
		Token:    machineTokenPB(created),
		RawToken: raw,
	}), nil
}

// RevokeMachineToken immediately revokes one machine token of the Campaign.
func (s *bridgeTokens) RevokeMachineToken(
	ctx context.Context, req *connect.Request[managementv1.RevokeMachineTokenRequest],
) (*connect.Response[managementv1.RevokeMachineTokenResponse], error) {
	if _, _, err := s.requireGM(ctx); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.Msg.GetId()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid token id"))
	}
	c, err := s.bridgeActive.campaignFor(ctx, "RevokeMachineToken")
	if err != nil {
		return nil, err
	}
	err = s.bridgeStore.RevokeMachineToken(ctx, c.ID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("token not found"))
	}
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "RevokeMachineToken: store revoke failed", err, "token_id", id)
	}
	return connect.NewResponse(&managementv1.RevokeMachineTokenResponse{}), nil
}

// CreateBridgePairingCode mints a 10-minute single-use pairing code for the
// Campaign and returns the raw display code ONCE.
func (s *bridgeTokens) CreateBridgePairingCode(
	ctx context.Context, req *connect.Request[managementv1.CreateBridgePairingCodeRequest],
) (*connect.Response[managementv1.CreateBridgePairingCodeResponse], error) {
	caller, tenantID, err := s.requireGM(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.bridgeActive.campaignFor(ctx, "CreateBridgePairingCode")
	if err != nil {
		return nil, err
	}
	now := s.bridgeNow()
	name, vis, scopes, tokExp, err := validateTokenInputs(
		req.Msg.GetName(), req.Msg.GetVisibility(), req.Msg.GetScopes(), req.Msg.GetTokenExpiresInDays(), now,
	)
	if err != nil {
		return nil, err
	}
	rawCode, codeHash, err := s.bridgePair()
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "CreateBridgePairingCode: mint failed", err, "campaign_id", c.ID)
	}
	created, err := s.bridgeStore.CreateBridgePairingCode(ctx, storage.NewBridgePairingCode{
		TenantID:       tenantID,
		CampaignID:     c.ID,
		CreatedBy:      uuid.NullUUID{UUID: caller.ID, Valid: caller.ID != uuid.Nil},
		Name:           name,
		CodeHash:       codeHash,
		Visibility:     vis,
		Scopes:         scopes,
		TokenExpiresAt: tokExp,
		ExpiresAt:      now.UTC().Add(bridge.PairingCodeTTL),
	})
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "CreateBridgePairingCode: store create failed", err, "campaign_id", c.ID)
	}
	return connect.NewResponse(&managementv1.CreateBridgePairingCodeResponse{
		PairingCode: pairingCodePB(created),
		RawCode:     rawCode,
	}), nil
}

// RevokeBridgePairingCode cancels an unredeemed pairing code of the Campaign.
func (s *bridgeTokens) RevokeBridgePairingCode(
	ctx context.Context, req *connect.Request[managementv1.RevokeBridgePairingCodeRequest],
) (*connect.Response[managementv1.RevokeBridgePairingCodeResponse], error) {
	if _, _, err := s.requireGM(ctx); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(req.Msg.GetId()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid pairing code id"))
	}
	c, err := s.bridgeActive.campaignFor(ctx, "RevokeBridgePairingCode")
	if err != nil {
		return nil, err
	}
	err = s.bridgeStore.RevokeBridgePairingCode(ctx, c.ID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("pairing code not found"))
	}
	if err != nil {
		return nil, internalErr(s.bridgeActive.logger(), "RevokeBridgePairingCode: store revoke failed", err, "pairing_code_id", id)
	}
	return connect.NewResponse(&managementv1.RevokeBridgePairingCodeResponse{}), nil
}
