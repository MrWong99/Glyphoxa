package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Machine token visibility levels (ADR-0016 amendment, #729).
const (
	TokenVisibilityGM     = "gm"
	TokenVisibilityPlayer = "player"
)

// Machine token scopes (ADR-0016 amendment, #729, #731).
const (
	TokenScopeMapWrite      = "map:write"
	TokenScopeKGRead        = "kg:read"
	TokenScopeKGWrite       = "kg:write"
	TokenScopeRecapRead     = "recap:read"
	TokenScopeGlyphoxaRead  = "glyphoxa:read"
	TokenScopeCastWrite     = "cast:write"
	TokenScopeCampaignWrite = "campaign:write"
	TokenScopeSessionWrite  = "session:write"
)

// AllTokenScopes is the canonical sorted list of supported machine token scopes.
var AllTokenScopes = []string{
	TokenScopeCampaignWrite,
	TokenScopeCastWrite,
	TokenScopeGlyphoxaRead,
	TokenScopeKGRead,
	TokenScopeKGWrite,
	TokenScopeMapWrite,
	TokenScopeRecapRead,
	TokenScopeSessionWrite,
}

// ValidTokenVisibility reports whether v is a supported visibility level.
func ValidTokenVisibility(v string) bool {
	return v == TokenVisibilityGM || v == TokenVisibilityPlayer
}

// ValidTokenScope reports whether s is a supported machine token scope.
func ValidTokenScope(s string) bool {
	switch s {
	case TokenScopeMapWrite, TokenScopeKGRead, TokenScopeKGWrite, TokenScopeRecapRead,
		TokenScopeGlyphoxaRead, TokenScopeCastWrite, TokenScopeCampaignWrite, TokenScopeSessionWrite:
		return true
	default:
		return false
	}
}

// NormalizeTokenScopes validates, deduplicates, and sorts a non-empty scope list.
func NormalizeTokenScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("storage: at least one token scope is required")
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		s := strings.TrimSpace(raw)
		if !ValidTokenScope(s) {
			return nil, fmt.Errorf("storage: unknown token scope %q", raw)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out, nil
}

// MachineToken is one persisted campaign-scoped bearer token (ADR-0016 amendment, #729).
// TokenHash is never returned to clients; LastFour identifies the token in the UI.
type MachineToken struct {
	ID         uuid.UUID
	TenantID   uuid.UUID
	CampaignID uuid.UUID
	CreatedBy  uuid.NullUUID
	Name       string
	LastFour   string
	Visibility string
	Scopes     []string
	CreatedAt  time.Time
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
	LastUsedAt *time.Time
}

// HasScope reports whether the token carries the named scope.
func (t MachineToken) HasScope(scope string) bool {
	return slices.Contains(t.Scopes, scope)
}

// NewMachineToken is the input to CreateMachineToken.
type NewMachineToken struct {
	TenantID   uuid.UUID
	CampaignID uuid.UUID
	CreatedBy  uuid.NullUUID
	Name       string
	TokenHash  string
	LastFour   string
	Visibility string
	Scopes     []string
	ExpiresAt  *time.Time
}

// BridgePairingCode is a short-lived single-use code a GM creates in the web UI
// and an external VTT client exchanges at POST /api/bridge/v1/pair for a glx_ token.
type BridgePairingCode struct {
	ID             uuid.UUID
	TenantID       uuid.UUID
	CampaignID     uuid.UUID
	CreatedBy      uuid.NullUUID
	Name           string
	Visibility     string
	Scopes         []string
	TokenExpiresAt *time.Time
	CreatedAt      time.Time
	ExpiresAt      time.Time
	RedeemedAt     *time.Time
}

// NewBridgePairingCode is the input to CreateBridgePairingCode.
type NewBridgePairingCode struct {
	TenantID       uuid.UUID
	CampaignID     uuid.UUID
	CreatedBy      uuid.NullUUID
	Name           string
	CodeHash       string
	Visibility     string
	Scopes         []string
	TokenExpiresAt *time.Time
	ExpiresAt      time.Time
}

const machineTokenColumns = `
	id, tenant_id, campaign_id, created_by, name, last_four,
	visibility, scopes, created_at, expires_at, revoked_at, last_used_at`

func scanMachineToken(row pgx.Row) (MachineToken, error) {
	var t MachineToken
	err := row.Scan(
		&t.ID, &t.TenantID, &t.CampaignID, &t.CreatedBy, &t.Name, &t.LastFour,
		&t.Visibility, &t.Scopes, &t.CreatedAt, &t.ExpiresAt, &t.RevokedAt, &t.LastUsedAt,
	)
	return t, err
}

const bridgePairingCodeColumns = `
	id, tenant_id, campaign_id, created_by, name, visibility,
	scopes, token_expires_at, created_at, expires_at, redeemed_at`

func scanBridgePairingCode(row pgx.Row) (BridgePairingCode, error) {
	var p BridgePairingCode
	err := row.Scan(
		&p.ID, &p.TenantID, &p.CampaignID, &p.CreatedBy, &p.Name, &p.Visibility,
		&p.Scopes, &p.TokenExpiresAt, &p.CreatedAt, &p.ExpiresAt, &p.RedeemedAt,
	)
	return p, err
}

// CreateMachineToken inserts a hashed campaign-scoped machine token and returns
// its persisted metadata.
func (s *Store) CreateMachineToken(ctx context.Context, n NewMachineToken) (MachineToken, error) {
	if !ValidTokenVisibility(n.Visibility) {
		return MachineToken{}, fmt.Errorf("storage: invalid token visibility %q", n.Visibility)
	}
	scopes, err := NormalizeTokenScopes(n.Scopes)
	if err != nil {
		return MachineToken{}, err
	}
	name := strings.TrimSpace(n.Name)
	if name == "" {
		return MachineToken{}, fmt.Errorf("storage: machine token name must not be empty")
	}
	if n.TokenHash == "" {
		return MachineToken{}, fmt.Errorf("storage: machine token hash must not be empty")
	}
	row := s.db.QueryRow(ctx,
		`INSERT INTO machine_tokens
		     (tenant_id, campaign_id, created_by, name, token_hash, last_four, visibility, scopes, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING `+machineTokenColumns,
		n.TenantID, n.CampaignID, n.CreatedBy, name, n.TokenHash, n.LastFour, n.Visibility, scopes, n.ExpiresAt)
	t, err := scanMachineToken(row)
	if err != nil {
		return MachineToken{}, fmt.Errorf("storage: create machine token: %w", err)
	}
	return t, nil
}

// tokenLastUsedInterval mirrors ADR-0016's coarse session last_seen_at cadence:
// authenticating a valid token refreshes last_used_at at most once per 5 minutes
// so steady bridge traffic stays a read rather than a write per request.
const tokenLastUsedInterval = 5 * time.Minute

// AuthenticateMachineToken resolves a live (unrevoked, unexpired) machine token
// by its SHA-256 hash. Returns ErrNotFound if unknown, revoked, or expired.
func (s *Store) AuthenticateMachineToken(ctx context.Context, tokenHash string) (MachineToken, error) {
	if tokenHash == "" {
		return MachineToken{}, ErrNotFound
	}
	row := s.db.QueryRow(ctx,
		`SELECT `+machineTokenColumns+`
		   FROM machine_tokens
		  WHERE token_hash = $1
		    AND revoked_at IS NULL
		    AND (expires_at IS NULL OR expires_at > now())`, tokenHash)
	t, err := scanMachineToken(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return MachineToken{}, ErrNotFound
	}
	if err != nil {
		return MachineToken{}, fmt.Errorf("storage: authenticate machine token: %w", err)
	}
	// Coarsely refresh last_used_at (best-effort audit column; never fails auth).
	if t.LastUsedAt == nil || time.Since(*t.LastUsedAt) >= tokenLastUsedInterval {
		_, _ = s.db.Exec(ctx,
			`UPDATE machine_tokens SET last_used_at = now()
			  WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '5 minutes')`,
			t.ID)
	}
	return t, nil
}

// ListMachineTokens returns all machine tokens for one Campaign, newest first.
func (s *Store) ListMachineTokens(ctx context.Context, campaignID uuid.UUID) ([]MachineToken, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+machineTokenColumns+`
		   FROM machine_tokens
		  WHERE campaign_id = $1
		  ORDER BY created_at DESC, id DESC`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list machine tokens: %w", err)
	}
	defer rows.Close()

	out := make([]MachineToken, 0)
	for rows.Next() {
		t, err := scanMachineToken(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan machine token: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list machine tokens: %w", err)
	}
	return out, nil
}

// RevokeMachineToken immediately revokes one machine token scoped to campaignID.
// A missing, already-revoked, or foreign-campaign token yields ErrNotFound.
func (s *Store) RevokeMachineToken(ctx context.Context, campaignID, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE machine_tokens
		    SET revoked_at = now()
		  WHERE id = $1 AND campaign_id = $2 AND revoked_at IS NULL`,
		id, campaignID)
	if err != nil {
		return fmt.Errorf("storage: revoke machine token %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateBridgePairingCode inserts a short-lived single-use pairing code hash.
func (s *Store) CreateBridgePairingCode(ctx context.Context, n NewBridgePairingCode) (BridgePairingCode, error) {
	if !ValidTokenVisibility(n.Visibility) {
		return BridgePairingCode{}, fmt.Errorf("storage: invalid pairing visibility %q", n.Visibility)
	}
	scopes, err := NormalizeTokenScopes(n.Scopes)
	if err != nil {
		return BridgePairingCode{}, err
	}
	name := strings.TrimSpace(n.Name)
	if name == "" {
		return BridgePairingCode{}, fmt.Errorf("storage: pairing code name must not be empty")
	}
	if n.CodeHash == "" {
		return BridgePairingCode{}, fmt.Errorf("storage: pairing code hash must not be empty")
	}
	row := s.db.QueryRow(ctx,
		`INSERT INTO bridge_pairing_codes
		     (tenant_id, campaign_id, created_by, name, code_hash, visibility, scopes, token_expires_at, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING `+bridgePairingCodeColumns,
		n.TenantID, n.CampaignID, n.CreatedBy, name, n.CodeHash, n.Visibility, scopes, n.TokenExpiresAt, n.ExpiresAt)
	p, err := scanBridgePairingCode(row)
	if err != nil {
		return BridgePairingCode{}, fmt.Errorf("storage: create bridge pairing code: %w", err)
	}
	return p, nil
}

// ListActiveBridgePairingCodes returns unredeemed, unexpired pairing codes for
// one Campaign, newest first.
func (s *Store) ListActiveBridgePairingCodes(ctx context.Context, campaignID uuid.UUID) ([]BridgePairingCode, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+bridgePairingCodeColumns+`
		   FROM bridge_pairing_codes
		  WHERE campaign_id = $1 AND redeemed_at IS NULL AND expires_at > now()
		  ORDER BY created_at DESC, id DESC`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list bridge pairing codes: %w", err)
	}
	defer rows.Close()

	out := make([]BridgePairingCode, 0)
	for rows.Next() {
		p, err := scanBridgePairingCode(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan bridge pairing code: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list bridge pairing codes: %w", err)
	}
	return out, nil
}

// RevokeBridgePairingCode deletes an unredeemed pairing code in campaignID.
func (s *Store) RevokeBridgePairingCode(ctx context.Context, campaignID, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx,
		`DELETE FROM bridge_pairing_codes
		  WHERE id = $1 AND campaign_id = $2 AND redeemed_at IS NULL`,
		id, campaignID)
	if err != nil {
		return fmt.Errorf("storage: revoke bridge pairing code %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RedeemBridgePairingCode atomically marks an unredeemed, unexpired pairing
// code as redeemed and inserts the corresponding machine token in ONE
// transaction. Concurrent attempts on the same code race on the row lock; only
// one succeeds and all others receive ErrNotFound.
func (s *Store) RedeemBridgePairingCode(ctx context.Context, codeHash, newTokenHash, lastFour string) (MachineToken, error) {
	if codeHash == "" || newTokenHash == "" {
		return MachineToken{}, ErrNotFound
	}
	var out MachineToken
	err := s.InTx(ctx, func(tx *Store) error {
		row := tx.db.QueryRow(ctx,
			`UPDATE bridge_pairing_codes
			    SET redeemed_at = now()
			  WHERE code_hash = $1
			    AND redeemed_at IS NULL
			    AND expires_at > now()
			 RETURNING `+bridgePairingCodeColumns,
			codeHash)
		code, err := scanBridgePairingCode(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: redeem bridge pairing code: %w", err)
		}
		created, err := tx.CreateMachineToken(ctx, NewMachineToken{
			TenantID:   code.TenantID,
			CampaignID: code.CampaignID,
			CreatedBy:  code.CreatedBy,
			Name:       code.Name,
			TokenHash:  newTokenHash,
			LastFour:   lastFour,
			Visibility: code.Visibility,
			Scopes:     code.Scopes,
			ExpiresAt:  code.TokenExpiresAt,
		})
		if err != nil {
			return err
		}
		out = created
		return nil
	})
	if err != nil {
		return MachineToken{}, err
	}
	return out, nil
}

// PurgeExpiredPairingCodes deletes pairing codes that expired or were redeemed
// more than 24 hours ago.
func (s *Store) PurgeExpiredPairingCodes(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx,
		`DELETE FROM bridge_pairing_codes
		  WHERE expires_at < now() - interval '24 hours'
		     OR (redeemed_at IS NOT NULL AND redeemed_at < now() - interval '24 hours')`)
	if err != nil {
		return 0, fmt.Errorf("storage: purge expired bridge pairing codes: %w", err)
	}
	return tag.RowsAffected(), nil
}
