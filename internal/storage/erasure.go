package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TenantErasureTarget describes a Tenant and its bound operator (if any) before
// GDPR Art. 17 erasure (#829), so the RPC layer can enforce confirmation and
// Platform Admin protection before stopping live sessions or deleting data.
type TenantErasureTarget struct {
	TenantID              uuid.UUID
	TenantName            string
	OperatorUserID        *uuid.UUID
	OperatorDiscordUserID string
}

// EraseTenantResult reports what EraseTenant removed.
type EraseTenantResult struct {
	TenantID              uuid.UUID
	OperatorUserID        *uuid.UUID
	OperatorDiscordUserID string
	UserDeleted           bool
	SessionsRevoked       int64
}

// GetTenantErasureTarget loads the Tenant's display name and bound operator
// identity (if any), or ErrNotFound when the Tenant does not exist.
func (s *Store) GetTenantErasureTarget(ctx context.Context, tenantID uuid.UUID) (TenantErasureTarget, error) {
	var t TenantErasureTarget
	err := s.db.QueryRow(ctx,
		`SELECT t.id, t.name, t.operator_user_id, COALESCE(u.discord_user_id, '')
		   FROM tenant t
		   LEFT JOIN users u ON u.id = t.operator_user_id
		  WHERE t.id = $1`, tenantID).
		Scan(&t.TenantID, &t.TenantName, &t.OperatorUserID, &t.OperatorDiscordUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantErasureTarget{}, ErrNotFound
	}
	if err != nil {
		return TenantErasureTarget{}, fmt.Errorf("storage: get tenant erasure target %s: %w", tenantID, err)
	}
	return t, nil
}

// EraseTenant atomically deletes a Tenant and all cascading rows (Campaigns,
// Agents, Characters, Knowledge Graph Nodes/Edges, Maps, Voice Sessions,
// Transcripts, Highlights, Blobs, Provider Configs, Deployment Config,
// Subscriptions, Usage Ledger, Intents, etc.), revokes active login sessions
// for the Tenant's operator, and deletes the operator's users row (along with
// any Access Grant and invitation refusals for their Discord ID) when they no
// longer operate any Tenant. Non-FK audit_event rows are intentionally
// preserved (ADR-0068). Returns ErrNotFound when the Tenant does not exist.
func (s *Store) EraseTenant(ctx context.Context, tenantID uuid.UUID) (EraseTenantResult, error) {
	return s.eraseTenant(ctx, tenantID, "", nil)
}

// EraseTenantWithJob atomically runs [Store.EraseTenant] AND enqueues a
// follow-up job (typically a durable blob-sweep backstop) in the SAME
// transaction, mirroring [Store.DeleteCampaignWithJob]. The job exists if and
// only if the erasure committed.
func (s *Store) EraseTenantWithJob(ctx context.Context, tenantID uuid.UUID, jobKind string, jobPayload []byte) (EraseTenantResult, error) {
	if jobKind == "" || len(jobPayload) == 0 {
		return EraseTenantResult{}, errors.New("storage: erase tenant with job: job kind and payload are required")
	}
	return s.eraseTenant(ctx, tenantID, jobKind, jobPayload)
}

func (s *Store) eraseTenant(ctx context.Context, tenantID uuid.UUID, jobKind string, jobPayload []byte) (EraseTenantResult, error) {
	var res EraseTenantResult
	err := s.InTx(ctx, func(tx *Store) error {
		// Peek operator_user_id first so we acquire row locks in the same
		// canonical order as ResolveOperatorTenant (users -> tenant) and
		// never deadlock against a concurrent login.
		var opID *uuid.UUID
		err := tx.db.QueryRow(ctx,
			`SELECT operator_user_id FROM tenant WHERE id = $1`, tenantID).Scan(&opID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: read tenant %s operator: %w", tenantID, err)
		}

		var discordID string
		if opID != nil {
			err := tx.db.QueryRow(ctx,
				`SELECT discord_user_id FROM users WHERE id = $1 FOR UPDATE`, *opID).Scan(&discordID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: lock operator user %s: %w", *opID, err)
			}
		}

		// Lock the tenant row and re-read operator_user_id in case a concurrent
		// first claim bound it between the unlocked peek and this lock
		// (operator_user_id is write-once after initial claim, so locking the
		// newly-bound user row here only occurs on a rare first-login race).
		var lockedOpID *uuid.UUID
		err = tx.db.QueryRow(ctx,
			`SELECT operator_user_id FROM tenant WHERE id = $1 FOR UPDATE`, tenantID).Scan(&lockedOpID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock tenant %s: %w", tenantID, err)
		}
		if lockedOpID != nil && (opID == nil || *lockedOpID != *opID) {
			opID = lockedOpID
			discordID = ""
			err := tx.db.QueryRow(ctx,
				`SELECT discord_user_id FROM users WHERE id = $1 FOR UPDATE`, *opID).Scan(&discordID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: lock reassigned operator user %s: %w", *opID, err)
			}
		} else if lockedOpID == nil {
			opID = nil
			discordID = ""
		}

		res = EraseTenantResult{
			TenantID:              tenantID,
			OperatorUserID:        opID,
			OperatorDiscordUserID: discordID,
		}

		// Revoke active login sessions of the Tenant's operator before deleting
		// the Tenant so any concurrent request is immediately unauthenticated.
		if opID != nil {
			tag, err := tx.db.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, *opID)
			if err != nil {
				return fmt.Errorf("storage: revoke sessions for operator %s: %w", *opID, err)
			}
			res.SessionsRevoked = tag.RowsAffected()
		}

		// Clear any users.default_theme_id pointing at a Theme belonging to
		// this Tenant before cascading themes away (ADR-0076 §6: users.default_theme_id
		// is TEXT to support built-in IDs without an FK).
		if _, err := tx.db.Exec(ctx,
			`UPDATE users SET default_theme_id = NULL, updated_at = now()
			  WHERE default_theme_id IN (SELECT id::text FROM themes WHERE tenant_id = $1)`, tenantID); err != nil {
			return fmt.Errorf("storage: clear users default_theme_id for tenant %s: %w", tenantID, err)
		}

		// Delete the Tenant; ON DELETE CASCADE (including migration 00078 on
		// blob and highlight, and migration 00080 on themes/theme_assets)
		// removes all Tenant-owned rows atomically.
		tag, err := tx.db.Exec(ctx, `DELETE FROM tenant WHERE id = $1`, tenantID)
		if err != nil {
			return fmt.Errorf("storage: delete tenant %s: %w", tenantID, err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}

		// When the former operator no longer operates any Tenant, erase their
		// user row and non-audit access metadata (Access Grant + invitation
		// refusals). Non-FK audit_event rows remain intact per ADR-0068.
		if opID != nil {
			var remainingTenants int
			if err := tx.db.QueryRow(ctx,
				`SELECT count(*) FROM tenant WHERE operator_user_id = $1`, *opID).Scan(&remainingTenants); err != nil {
				return fmt.Errorf("storage: count remaining tenants for user %s: %w", *opID, err)
			}
			if remainingTenants == 0 {
				if discordID != "" {
					if _, err := tx.db.Exec(ctx,
						`DELETE FROM access_grant WHERE discord_user_id = $1`, discordID); err != nil {
						return fmt.Errorf("storage: delete access grant for %q: %w", discordID, err)
					}
					if _, err := tx.db.Exec(ctx,
						`DELETE FROM invitation_refusal WHERE discord_user_id = $1`, discordID); err != nil {
						return fmt.Errorf("storage: delete invitation refusals for %q: %w", discordID, err)
					}
				}
				utag, err := tx.db.Exec(ctx, `DELETE FROM users WHERE id = $1`, *opID)
				if err != nil {
					return fmt.Errorf("storage: delete user %s: %w", *opID, err)
				}
				res.UserDeleted = utag.RowsAffected() > 0
			}
		}

		if jobKind != "" {
			if _, err := tx.EnqueueJob(ctx, jobKind, jobPayload, 0); err != nil {
				return fmt.Errorf("storage: enqueue tenant-erasure job: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return EraseTenantResult{}, err
	}
	return res, nil
}
