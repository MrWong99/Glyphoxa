package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Theme is a Tenant-owned declarative UI Theme (ADR-0076, migration 00080).
type Theme struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	Name         string
	Description  string
	Mode         string
	ManifestJSON json.RawMessage
	CreatedAt    time.Time
	UpdatedAt    time.Time
	Assets       []ThemeAsset
}

// ThemeAsset is one stored wallpaper asset attached to a Theme on one of the
// three authenticated surfaces (app, session, planning).
type ThemeAsset struct {
	ThemeID     uuid.UUID
	Surface     string
	BlobKey     string
	ContentType string
	ByteSize    int64
	SHA256      string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ThemeAssetInput carries one wallpaper asset metadata record to persist in
// theme_assets alongside a Theme write. The caller writes the bytes to the blob
// seam first (ADR-0048) and deletes any superseded/removed keys after commit.
type ThemeAssetInput struct {
	Surface     string
	BlobKey     string
	ContentType string
	ByteSize    int64
	SHA256      string
}

// NewTheme is the input to [Store.CreateTheme]. ID may be pre-assigned by the
// caller so deterministic blob keys (t/<tenant_id>/theme/<theme_id>/<surface>.<ext>)
// can be written to the blob seam before the DB row is inserted.
type NewTheme struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	Name         string
	Description  string
	Mode         string
	ManifestJSON json.RawMessage
	Assets       []ThemeAssetInput
}

// ThemeUpdate is the input to [Store.UpdateTheme]. Assets holds the COMPLETE
// desired set of wallpaper asset rows for this Theme after the update:
//   - Any surface present in Assets is upserted (preserving created_at when
//     re-written).
//   - Any existing surface NOT present in Assets is deleted, and its previous
//     blob_key is returned in removedBlobKeys so the caller deletes it through
//     blob.Delete.
//   - Any existing surface whose blob_key changed (e.g. .png -> .svg) also has
//     its previous blob_key returned in removedBlobKeys.
type ThemeUpdate struct {
	ID           uuid.UUID
	TenantID     uuid.UUID
	Name         string
	Description  string
	Mode         string
	ManifestJSON json.RawMessage
	Assets       []ThemeAssetInput
}

const themeColumns = `id, tenant_id, name, description, mode, manifest_json, created_at, updated_at`
const themeAssetColumns = `theme_id, surface, blob_key, content_type, byte_size, sha256, created_at, updated_at`

func scanTheme(row pgx.Row) (Theme, error) {
	var t Theme
	err := row.Scan(
		&t.ID, &t.TenantID, &t.Name, &t.Description, &t.Mode,
		&t.ManifestJSON, &t.CreatedAt, &t.UpdatedAt,
	)
	return t, err
}

func scanThemeAsset(row pgx.Row) (ThemeAsset, error) {
	var a ThemeAsset
	err := row.Scan(
		&a.ThemeID, &a.Surface, &a.BlobKey, &a.ContentType,
		&a.ByteSize, &a.SHA256, &a.CreatedAt, &a.UpdatedAt,
	)
	return a, err
}

// ListThemes returns all Themes owned by tenantID ordered by case-insensitive
// name (then id), with each Theme's wallpaper assets populated.
func (s *Store) ListThemes(ctx context.Context, tenantID uuid.UUID) ([]Theme, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+themeColumns+`
		   FROM themes
		  WHERE tenant_id = $1
		  ORDER BY lower(name), id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("storage: list themes for tenant %s: %w", tenantID, err)
	}
	defer rows.Close()

	var themes []Theme
	idx := map[uuid.UUID]int{}
	for rows.Next() {
		t, err := scanTheme(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan theme: %w", err)
		}
		idx[t.ID] = len(themes)
		themes = append(themes, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list themes for tenant %s: %w", tenantID, err)
	}
	if len(themes) == 0 {
		return themes, nil
	}

	arows, err := s.db.Query(ctx,
		`SELECT ta.theme_id, ta.surface, ta.blob_key, ta.content_type,
		        ta.byte_size, ta.sha256, ta.created_at, ta.updated_at
		   FROM theme_assets ta
		   JOIN themes t ON t.id = ta.theme_id
		  WHERE t.tenant_id = $1
		  ORDER BY ta.theme_id, ta.surface`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("storage: list theme assets for tenant %s: %w", tenantID, err)
	}
	defer arows.Close()

	for arows.Next() {
		a, err := scanThemeAsset(arows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan theme asset: %w", err)
		}
		if pos, ok := idx[a.ThemeID]; ok {
			themes[pos].Assets = append(themes[pos].Assets, a)
		}
	}
	if err := arows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list theme assets for tenant %s: %w", tenantID, err)
	}
	return themes, nil
}

// GetTheme loads one Theme owned by tenantID (with its assets), or ErrNotFound.
func (s *Store) GetTheme(ctx context.Context, tenantID, themeID uuid.UUID) (Theme, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+themeColumns+`
		   FROM themes
		  WHERE id = $1 AND tenant_id = $2`, themeID, tenantID)
	t, err := scanTheme(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Theme{}, ErrNotFound
	}
	if err != nil {
		return Theme{}, fmt.Errorf("storage: get theme %s in tenant %s: %w", themeID, tenantID, err)
	}
	assets, err := s.listThemeAssets(ctx, t.ID)
	if err != nil {
		return Theme{}, err
	}
	t.Assets = assets
	return t, nil
}

// GetThemeByID loads one Theme by ID without filtering by tenant (with its
// assets), or ErrNotFound. Callers MUST have already authorized access (for
// example, resolving the bound theme_id of a Campaign the caller is authorized
// to view as a Campaign Guest).
func (s *Store) GetThemeByID(ctx context.Context, themeID uuid.UUID) (Theme, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+themeColumns+`
		   FROM themes
		  WHERE id = $1`, themeID)
	t, err := scanTheme(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Theme{}, ErrNotFound
	}
	if err != nil {
		return Theme{}, fmt.Errorf("storage: get theme %s: %w", themeID, err)
	}
	assets, err := s.listThemeAssets(ctx, t.ID)
	if err != nil {
		return Theme{}, err
	}
	t.Assets = assets
	return t, nil
}

func (s *Store) listThemeAssets(ctx context.Context, themeID uuid.UUID) ([]ThemeAsset, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+themeAssetColumns+`
		   FROM theme_assets
		  WHERE theme_id = $1
		  ORDER BY surface`, themeID)
	if err != nil {
		return nil, fmt.Errorf("storage: list assets for theme %s: %w", themeID, err)
	}
	defer rows.Close()
	var out []ThemeAsset
	for rows.Next() {
		a, err := scanThemeAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan theme asset: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list assets for theme %s: %w", themeID, err)
	}
	return out, nil
}

// GetThemeAssetInTenant loads one wallpaper asset for a Theme owned by
// tenantID, or ErrNotFound. Used by the guarded byte mount for Tenant Members.
func (s *Store) GetThemeAssetInTenant(ctx context.Context, tenantID, themeID uuid.UUID, surface string) (ThemeAsset, error) {
	row := s.db.QueryRow(ctx,
		`SELECT ta.theme_id, ta.surface, ta.blob_key, ta.content_type,
		        ta.byte_size, ta.sha256, ta.created_at, ta.updated_at
		   FROM theme_assets ta
		   JOIN themes t ON t.id = ta.theme_id
		  WHERE t.tenant_id = $1 AND ta.theme_id = $2 AND ta.surface = $3`,
		tenantID, themeID, surface)
	a, err := scanThemeAsset(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return ThemeAsset{}, ErrNotFound
	}
	if err != nil {
		return ThemeAsset{}, fmt.Errorf("storage: get theme asset %s/%s in tenant %s: %w", themeID, surface, tenantID, err)
	}
	return a, nil
}

// GetCampaignThemeAsset loads one wallpaper asset ONLY when the non-archived
// Campaign campaignID is bound to themeID (campaign.theme_id = themeID), or
// ErrNotFound. Used by the guarded byte mount for Campaign Guests so a guest
// can never read assets of any other Theme in the host Tenant (ADR-0076 §6).
func (s *Store) GetCampaignThemeAsset(ctx context.Context, campaignID, themeID uuid.UUID, surface string) (ThemeAsset, error) {
	row := s.db.QueryRow(ctx,
		`SELECT ta.theme_id, ta.surface, ta.blob_key, ta.content_type,
		        ta.byte_size, ta.sha256, ta.created_at, ta.updated_at
		   FROM campaign c
		   JOIN theme_assets ta ON ta.theme_id = c.theme_id
		  WHERE c.id = $1 AND c.theme_id = $2 AND ta.surface = $3 AND c.archived_at IS NULL`,
		campaignID, themeID, surface)
	a, err := scanThemeAsset(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return ThemeAsset{}, ErrNotFound
	}
	if err != nil {
		return ThemeAsset{}, fmt.Errorf("storage: get campaign %s theme asset %s/%s: %w", campaignID, themeID, surface, err)
	}
	return a, nil
}

// CreateTheme inserts a new Tenant Theme and its wallpaper asset metadata rows
// atomically. Duplicate (tenant_id, lower(name)) yields [ErrConflict].
func (s *Store) CreateTheme(ctx context.Context, in NewTheme) (Theme, error) {
	id := in.ID
	if id == uuid.Nil {
		id = uuid.New()
	}
	var created Theme
	err := s.InTx(ctx, func(tx *Store) error {
		row := tx.db.QueryRow(ctx,
			`INSERT INTO themes (id, tenant_id, name, description, mode, manifest_json)
			 VALUES ($1, $2, $3, $4, $5, $6)
			 RETURNING `+themeColumns,
			id, in.TenantID, in.Name, in.Description, in.Mode, []byte(in.ManifestJSON))
		t, err := scanTheme(row)
		if err != nil {
			if code, ok := pgErrCode(err); ok && code == pgUniqueViolation {
				return ErrConflict
			}
			return fmt.Errorf("storage: create theme: %w", err)
		}
		for _, a := range in.Assets {
			arow := tx.db.QueryRow(ctx,
				`INSERT INTO theme_assets (theme_id, surface, blob_key, content_type, byte_size, sha256)
				 VALUES ($1, $2, $3, $4, $5, $6)
				 RETURNING `+themeAssetColumns,
				t.ID, a.Surface, a.BlobKey, a.ContentType, a.ByteSize, a.SHA256)
			asset, err := scanThemeAsset(arow)
			if err != nil {
				return fmt.Errorf("storage: insert theme asset %s/%s: %w", t.ID, a.Surface, err)
			}
			t.Assets = append(t.Assets, asset)
		}
		created = t
		return nil
	})
	if err != nil {
		return Theme{}, err
	}
	return created, nil
}

// UpdateTheme atomically updates a Tenant Theme's metadata, manifest, and
// wallpaper asset rows, returning the updated Theme and the blob keys of any
// removed or superseded assets so the caller deletes them through blob.Delete
// (ADR-0048 / ADR-0076 §6). Duplicate (tenant_id, lower(name)) yields
// [ErrConflict]; missing or cross-Tenant Theme yields [ErrNotFound].
func (s *Store) UpdateTheme(ctx context.Context, in ThemeUpdate) (updated Theme, removedBlobKeys []string, err error) {
	err = s.InTx(ctx, func(tx *Store) error {
		// Lock the Theme row scoped to tenant_id first.
		var locked uuid.UUID
		if err := tx.db.QueryRow(ctx,
			`SELECT id FROM themes WHERE id = $1 AND tenant_id = $2 FOR UPDATE`,
			in.ID, in.TenantID).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("storage: lock theme %s: %w", in.ID, err)
		}

		// Snapshot existing assets so we know which blob keys are removed or replaced.
		existing, err := tx.listThemeAssets(ctx, in.ID)
		if err != nil {
			return err
		}
		existingBySurface := make(map[string]ThemeAsset, len(existing))
		for _, a := range existing {
			existingBySurface[a.Surface] = a
		}

		row := tx.db.QueryRow(ctx,
			`UPDATE themes
			    SET name = $3,
			        description = $4,
			        mode = $5,
			        manifest_json = $6,
			        updated_at = now()
			  WHERE id = $1 AND tenant_id = $2
			 RETURNING `+themeColumns,
			in.ID, in.TenantID, in.Name, in.Description, in.Mode, []byte(in.ManifestJSON))
		t, err := scanTheme(row)
		if err != nil {
			if code, ok := pgErrCode(err); ok && code == pgUniqueViolation {
				return ErrConflict
			}
			return fmt.Errorf("storage: update theme %s: %w", in.ID, err)
		}

		desired := make(map[string]ThemeAssetInput, len(in.Assets))
		for _, a := range in.Assets {
			desired[a.Surface] = a
		}

		// Delete removed surfaces and collect their old blob keys.
		for surface, old := range existingBySurface {
			if next, keep := desired[surface]; !keep {
				if _, err := tx.db.Exec(ctx,
					`DELETE FROM theme_assets WHERE theme_id = $1 AND surface = $2`,
					in.ID, surface); err != nil {
					return fmt.Errorf("storage: delete theme asset %s/%s: %w", in.ID, surface, err)
				}
				removedBlobKeys = append(removedBlobKeys, old.BlobKey)
			} else if next.BlobKey != old.BlobKey {
				// Extension/key changed: old blob key is superseded.
				removedBlobKeys = append(removedBlobKeys, old.BlobKey)
			}
		}

		// Upsert desired assets. Only bump updated_at when the asset actually
		// changed (blob_key, sha256, content_type, or byte_size differs) so
		// untouched wallpaper ETags stay cache-warm across color-only edits.
		for _, a := range in.Assets {
			if old, exists := existingBySurface[a.Surface]; exists &&
				old.BlobKey == a.BlobKey &&
				old.SHA256 == a.SHA256 &&
				old.ContentType == a.ContentType &&
				old.ByteSize == a.ByteSize {
				continue
			}
			if _, err := tx.db.Exec(ctx,
				`INSERT INTO theme_assets (theme_id, surface, blob_key, content_type, byte_size, sha256)
				 VALUES ($1, $2, $3, $4, $5, $6)
				 ON CONFLICT (theme_id, surface) DO UPDATE
				   SET blob_key = EXCLUDED.blob_key,
				       content_type = EXCLUDED.content_type,
				       byte_size = EXCLUDED.byte_size,
				       sha256 = EXCLUDED.sha256,
				       updated_at = now()`,
				in.ID, a.Surface, a.BlobKey, a.ContentType, a.ByteSize, a.SHA256); err != nil {
				return fmt.Errorf("storage: upsert theme asset %s/%s: %w", in.ID, a.Surface, err)
			}
		}

		assets, err := tx.listThemeAssets(ctx, in.ID)
		if err != nil {
			return err
		}
		t.Assets = assets
		updated = t
		return nil
	})
	if err != nil {
		return Theme{}, nil, err
	}
	return updated, removedBlobKeys, nil
}

// DeleteTheme removes a Tenant Theme, clears any users.default_theme_id
// referencing it in the same transaction (campaign.theme_id clears via ON
// DELETE SET NULL), and returns the Theme's asset blob keys so the caller
// deletes them explicitly via blob.Delete (ADR-0048 / ADR-0076 §6).
func (s *Store) DeleteTheme(ctx context.Context, tenantID, themeID uuid.UUID) ([]string, error) {
	var blobKeys []string
	err := s.InTx(ctx, func(tx *Store) error {
		var locked uuid.UUID
		if err := tx.db.QueryRow(ctx,
			`SELECT id FROM themes WHERE id = $1 AND tenant_id = $2 FOR UPDATE`,
			themeID, tenantID).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("storage: lock theme %s for delete: %w", themeID, err)
		}

		assets, err := tx.listThemeAssets(ctx, themeID)
		if err != nil {
			return err
		}
		for _, a := range assets {
			blobKeys = append(blobKeys, a.BlobKey)
		}

		// Explicitly clear users.default_theme_id references in the same tx
		// (the column is TEXT so it can also hold built-in IDs without an FK).
		if _, err := tx.db.Exec(ctx,
			`UPDATE users SET default_theme_id = NULL, updated_at = now()
			  WHERE default_theme_id = $1`, themeID.String()); err != nil {
			return fmt.Errorf("storage: clear users default_theme_id for theme %s: %w", themeID, err)
		}

		tag, err := tx.db.Exec(ctx,
			`DELETE FROM themes WHERE id = $1 AND tenant_id = $2`, themeID, tenantID)
		if err != nil {
			return fmt.Errorf("storage: delete theme %s: %w", themeID, err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return blobKeys, nil
}

// SetCampaignTheme binds or clears (when themeID is nil) a Campaign's Theme.
// Both the Campaign and any non-nil Theme must belong to tenantID; otherwise
// ErrNotFound is returned (preventing cross-Tenant theme binding).
func (s *Store) SetCampaignTheme(ctx context.Context, tenantID, campaignID uuid.UUID, themeID *uuid.UUID) (Campaign, error) {
	var updated Campaign
	err := s.InTx(ctx, func(tx *Store) error {
		if themeID != nil {
			var exists int
			err := tx.db.QueryRow(ctx,
				`SELECT 1 FROM themes WHERE id = $1 AND tenant_id = $2`,
				*themeID, tenantID).Scan(&exists)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return fmt.Errorf("storage: verify theme %s in tenant %s: %w", *themeID, tenantID, err)
			}
		}
		row := tx.db.QueryRow(ctx,
			`UPDATE campaign
			    SET theme_id = $3, updated_at = now()
			  WHERE id = $1 AND tenant_id = $2
			 RETURNING `+campaignColumns,
			campaignID, tenantID, themeID)
		c, err := scanCampaign(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: set campaign %s theme: %w", campaignID, err)
		}
		updated = c
		return nil
	})
	if err != nil {
		return Campaign{}, err
	}
	return updated, nil
}

// SetUserDefaultTheme writes or clears (when themeID is empty) a user's
// personal default Theme preference (users.default_theme_id). Authorization
// (built-in ID vs custom Theme owned by the user's own Tenant) is enforced by
// the caller before calling this method.
func (s *Store) SetUserDefaultTheme(ctx context.Context, userID uuid.UUID, themeID string) error {
	var val *string
	if themeID != "" {
		v := themeID
		val = &v
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE users SET default_theme_id = $2, updated_at = now() WHERE id = $1`,
		userID, val)
	if err != nil {
		return fmt.Errorf("storage: set user %s default theme: %w", userID, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
