package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Write helpers for the core tables. They are deliberately thin and generic
// (no voice/agent-domain types) so the control-plane (#6) and the live-NPC seed
// (#5) share one insert path. The auto-Butler trigger (migration 00002) fires
// on CreateCampaign, so a Butler row appears without an explicit insert here.

// CreateTenant inserts a Tenant and returns its generated ID.
func (s *Store) CreateTenant(ctx context.Context, name string) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.db.QueryRow(ctx,
		`INSERT INTO tenant (name) VALUES ($1) RETURNING id`, name).Scan(&id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: create tenant: %w", err)
	}
	return id, nil
}

// NewCampaign is the input to CreateCampaign. GMMemberID is left zero (the
// members table is task #6); the column is nullable.
type NewCampaign struct {
	TenantID   uuid.UUID
	Name       string
	System     string
	Language   string
	RecapStyle string
}

// CreateCampaign inserts a Campaign and returns its generated ID. The
// auto-Butler trigger (ADR-0009) inserts the campaign's 'Glyphoxa' Butler as a
// side effect.
//
// When RecapStyle is empty, the INSERT omits the recap_style column so the
// schema default (”) applies — keeping CreateCampaign compatible with older
// schema versions exercised by historical migration tests before migration 00079.
func (s *Store) CreateCampaign(ctx context.Context, c NewCampaign) (uuid.UUID, error) {
	var id uuid.UUID
	var err error
	if c.RecapStyle == "" {
		err = s.db.QueryRow(ctx,
			`INSERT INTO campaign (tenant_id, name, system, language)
			 VALUES ($1, $2, $3, $4) RETURNING id`,
			c.TenantID, c.Name, c.System, c.Language).Scan(&id)
	} else {
		err = s.db.QueryRow(ctx,
			`INSERT INTO campaign (tenant_id, name, system, language, recap_style)
			 VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			c.TenantID, c.Name, c.System, c.Language, c.RecapStyle).Scan(&id)
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: create campaign: %w", err)
	}
	return id, nil
}

// CampaignUpdate is the input to UpdateCampaign. It carries the operator-editable
// fields only — name/system/language; tenant_id, gm_member_id and the timestamps
// are not settable here. System/Language are written verbatim as opaque free-text
// strings (no validation at this layer), mirroring how they are stored on create.
type CampaignUpdate struct {
	// TenantID is the owning Tenant the write is scoped to (#473): the UPDATE matches
	// (id, tenant_id), so a campaign in another Tenant is invisible and yields
	// ErrNotFound — a cross-tenant rename is refused, never a permission error that
	// would confirm the id exists. The RPC handler fills it from auth.TenantID(ctx).
	TenantID uuid.UUID
	ID       uuid.UUID
	Name     string
	System   string
	Language string
	// TapeArmed, when non-nil, sets the rollover-tape opt-in (#306, ADR-0051); nil
	// leaves the current value unchanged (the proto field is `optional`, so an
	// UpdateCampaign that does not touch the tape must not silently disarm it).
	TapeArmed *bool
	// HighlightBar / HighlightConfirmWindows, when non-nil, set the Session-
	// Highlights tuning knobs (#632 follow-up); nil leaves the current value
	// unchanged. A pointer to 0 is a real write meaning "back to the engine
	// default". Range-validated at the RPC layer, stored verbatim here.
	HighlightBar            *float64
	HighlightConfirmWindows *int
	// RecapStyle, when non-nil, sets the per-campaign free-text Recap style
	// guidance; nil leaves the current value unchanged, and a pointer to ""
	// clears it back to the default Butler style.
	RecapStyle *string
	// SceneDiscordChannelID, when non-nil, sets the Discord text channel
	// snowflake for automatic Scene backdrop announcements; nil leaves the
	// current value unchanged, and a pointer to "" clears (disables) it.
	SceneDiscordChannelID *string
}

// UpdateCampaign writes a campaign's name/system/language (and tape_armed, the
// highlight knobs, recap_style, and scene_discord_channel_id, each when set)
// and bumps updated_at, returning the updated row. It is TENANT-SCOPED (#473):
// the UPDATE matches (id, tenant_id), so a foreign-tenant id is invisible and
// yields ErrNotFound (the RPC layer maps it to Connect CodeNotFound) — a
// cross-tenant write can never land.
func (s *Store) UpdateCampaign(ctx context.Context, c CampaignUpdate) (Campaign, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE campaign SET
		    name = $2,
		    system = $3,
		    language = $4,
		    tape_armed = COALESCE($5, tape_armed),
		    highlight_bar = COALESCE($7, highlight_bar),
		    highlight_confirm_windows = COALESCE($8, highlight_confirm_windows),
		    recap_style = COALESCE($9, recap_style),
		    scene_discord_channel_id = COALESCE($10, scene_discord_channel_id),
		    updated_at = now()
		  WHERE id = $1 AND tenant_id = $6
		 RETURNING `+campaignColumns,
		c.ID, c.Name, c.System, c.Language, c.TapeArmed, c.TenantID,
		c.HighlightBar, c.HighlightConfirmWindows, c.RecapStyle, c.SceneDiscordChannelID)
	updated, err := scanCampaign(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Campaign{}, ErrNotFound
	}
	if err != nil {
		return Campaign{}, fmt.Errorf("storage: update campaign %s in tenant %s: %w", c.ID, c.TenantID, err)
	}
	return updated, nil
}

// NewProviderConfig is the input to CreateProviderConfig. CredentialsCiphertext
// is the AES-GCM-sealed credential (see internal/storage/crypto); for the
// self-host voice path the real key lives in the OS keyring and this carries a
// sealed placeholder with CredentialsLast4="env" (ADR-0004 / #5 seam).
type NewProviderConfig struct {
	TenantID              uuid.UUID
	Component             Component
	Provider              string
	Model                 string
	CredentialsCiphertext []byte
	CredentialsLast4      string
	// IsActive explicitly marks this row as the active choice for its
	// (tenant_id, component), clearing is_active on any sibling row in the same
	// transaction (#712). Ignored on non-LLM components unless explicitly set.
	IsActive bool
	// ActivateIfNone marks this row is_active = true ONLY when the Tenant has
	// no active row for this Component yet (serialized under the per-tenant
	// advisory lock). Used when saving a key for the deployment-default voice
	// LLM provider so a tenant on platform default starts using its own key
	// without ever stealing is_active from another active provider.
	ActivateIfNone bool
}

// lockActiveProviderConfig serializes mutations to provider_config.is_active
// for one (tenant_id, component) inside the caller's transaction so concurrent
// activations cannot collide on provider_config_tenant_component_active_key.
func (s *Store) lockActiveProviderConfig(ctx context.Context, tenantID uuid.UUID, component Component) error {
	if _, err := s.db.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('provider_config_active:' || $1::text || ':' || $2::text, 0))`,
		tenantID, string(component)); err != nil {
		return fmt.Errorf("storage: lock active provider_config (%s): %w", component, err)
	}
	return nil
}

// clearActiveProviderConfig clears is_active on every other provider row for
// (tenant_id, component). Caller must hold lockActiveProviderConfig in the
// same transaction.
func (s *Store) clearActiveProviderConfig(ctx context.Context, tenantID uuid.UUID, component Component, exceptProvider string) error {
	if _, err := s.db.Exec(ctx,
		`UPDATE provider_config
		    SET is_active = false
		  WHERE tenant_id = $1 AND component = $2 AND is_active = true AND provider <> $3`,
		tenantID, component, exceptProvider); err != nil {
		return fmt.Errorf("storage: clear active provider_config (%s): %w", component, err)
	}
	return nil
}

// CreateProviderConfig inserts a Provider Config and returns its generated ID.
func (s *Store) CreateProviderConfig(ctx context.Context, p NewProviderConfig) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.InTx(ctx, func(tx *Store) error {
		if p.IsActive {
			if err := tx.lockActiveProviderConfig(ctx, p.TenantID, p.Component); err != nil {
				return err
			}
			if err := tx.clearActiveProviderConfig(ctx, p.TenantID, p.Component, p.Provider); err != nil {
				return err
			}
		}
		return tx.db.QueryRow(ctx,
			`INSERT INTO provider_config
			   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4, is_active)
			 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`,
			p.TenantID, p.Component, p.Provider, p.Model,
			p.CredentialsCiphertext, p.CredentialsLast4, p.IsActive).Scan(&id)
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: create provider_config: %w", err)
	}
	return id, nil
}

// speakerColorSlots is the size of the web speaker palette (#71). CreateAgent
// assigns a Character a slot round-robin in [0, speakerColorSlots) per Campaign;
// the web tier maps the slot onto its palette so each NPC renders in a stable
// hue. Kept in sync with migration 00004's backfill modulo and the web palette.
const speakerColorSlots = 6

// ErrButlerUndeletable is returned by DeleteAgent when the target Agent is a
// Butler. The Butler is an invariant of a Campaign's existence (ADR-0009): it is
// auto-created and cannot be removed. The RPC layer maps this to Connect
// CodeFailedPrecondition.
var ErrButlerUndeletable = errors.New("storage: butler cannot be deleted")

// UpsertProviderConfigs inserts-or-replaces a batch of Provider Configs in one
// transaction, keyed by (tenant_id, component, provider): a matching row has its
// model + sealed credential + last4 refreshed (the operator replacing a key, or
// the first real key overwriting the seed's "env" placeholder), otherwise a new
// row is inserted. The batch is atomic so a multi-Component provider (ElevenLabs
// → stt + tts share one key, ADR-0004) lands all-or-nothing. Returns the
// resulting rows in input order. Requires the UNIQUE (tenant_id, component,
// provider) key from migration 00005.
func (s *Store) UpsertProviderConfigs(ctx context.Context, configs []NewProviderConfig) ([]ProviderConfig, error) {
	out := make([]ProviderConfig, 0, len(configs))
	err := s.InTx(ctx, func(tx *Store) error {
		for _, c := range configs {
			activate := c.IsActive
			if c.IsActive || c.ActivateIfNone {
				if err := tx.lockActiveProviderConfig(ctx, c.TenantID, c.Component); err != nil {
					return err
				}
			}
			if !activate && c.ActivateIfNone {
				var hasActive bool
				if err := tx.db.QueryRow(ctx,
					`SELECT EXISTS(
					   SELECT 1 FROM provider_config
					    WHERE tenant_id = $1 AND component = $2 AND is_active = true
					 )`, c.TenantID, c.Component).Scan(&hasActive); err != nil {
					return fmt.Errorf("storage: check active provider_config (%s/%s): %w", c.Component, c.Provider, err)
				}
				activate = !hasActive
			}
			var row pgx.Row
			if activate {
				if err := tx.clearActiveProviderConfig(ctx, c.TenantID, c.Component, c.Provider); err != nil {
					return err
				}
				row = tx.db.QueryRow(ctx,
					`INSERT INTO provider_config
					   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4, is_active)
					 VALUES ($1, $2, $3, $4, $5, $6, true)
					 ON CONFLICT (tenant_id, component, provider) DO UPDATE
					   SET model = EXCLUDED.model,
					       credentials_ciphertext = EXCLUDED.credentials_ciphertext,
					       credentials_last4 = EXCLUDED.credentials_last4,
					       is_active = true,
					       updated_at = now()
					 RETURNING `+providerConfigColumns,
					c.TenantID, c.Component, c.Provider, c.Model,
					c.CredentialsCiphertext, c.CredentialsLast4)
			} else {
				// Preserve existing is_active on conflict so saving or replacing
				// a key on an inactive slot never activates it, and replacing
				// the key on the active slot keeps it active (#712).
				row = tx.db.QueryRow(ctx,
					`INSERT INTO provider_config
					   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4, is_active)
					 VALUES ($1, $2, $3, $4, $5, $6, false)
					 ON CONFLICT (tenant_id, component, provider) DO UPDATE
					   SET model = EXCLUDED.model,
					       credentials_ciphertext = EXCLUDED.credentials_ciphertext,
					       credentials_last4 = EXCLUDED.credentials_last4,
					       updated_at = now()
					 RETURNING `+providerConfigColumns,
					c.TenantID, c.Component, c.Provider, c.Model,
					c.CredentialsCiphertext, c.CredentialsLast4)
			}
			pc, err := scanProviderConfig(row)
			if err != nil {
				return fmt.Errorf("storage: upsert provider_config (%s/%s): %w", c.Component, c.Provider, err)
			}
			out = append(out, pc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateProviderConfigSelection updates model (when setModel is true) and/or
// explicitly marks the slot active (when activate is true, clearing is_active
// on sibling rows of the same Component in one transaction) for an existing
// Provider Config without touching credentials_ciphertext or credentials_last4.
// Returns ErrNotFound if any listed Component has no row for provider.
func (s *Store) UpdateProviderConfigSelection(
	ctx context.Context,
	tenantID uuid.UUID,
	components []Component,
	provider, model string,
	setModel, activate bool,
) ([]ProviderConfig, error) {
	out := make([]ProviderConfig, 0, len(components))
	err := s.InTx(ctx, func(tx *Store) error {
		for _, comp := range components {
			if activate {
				if err := tx.lockActiveProviderConfig(ctx, tenantID, comp); err != nil {
					return err
				}
				// Verify the target row exists BEFORE clearing sibling is_active
				// so a concurrent delete cannot leave the tenant with no active row.
				var exists bool
				if err := tx.db.QueryRow(ctx,
					`SELECT EXISTS(
					   SELECT 1 FROM provider_config
					    WHERE tenant_id = $1 AND component = $2 AND provider = $3
					 )`, tenantID, comp, provider).Scan(&exists); err != nil {
					return fmt.Errorf("storage: check provider_config (%s/%s): %w", comp, provider, err)
				}
				if !exists {
					return ErrNotFound
				}
				if err := tx.clearActiveProviderConfig(ctx, tenantID, comp, provider); err != nil {
					return err
				}
			}
			row := tx.db.QueryRow(ctx,
				`UPDATE provider_config
				    SET model = CASE WHEN $4 THEN $5 ELSE model END,
				        is_active = CASE WHEN $6 THEN true ELSE is_active END,
				        updated_at = now()
				  WHERE tenant_id = $1 AND component = $2 AND provider = $3
				 RETURNING `+providerConfigColumns,
				tenantID, comp, provider, setModel, model, activate)
			pc, err := scanProviderConfig(row)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return fmt.Errorf("storage: update provider_config selection (%s/%s): %w", comp, provider, err)
			}
			out = append(out, pc)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SaveChatLLMChoice stores the Tenant's Planning chat model choice as its ONE
// chat_llm Provider Config (ADR-0062 amendment 2026-11-22) and returns the row.
// In one transaction it removes the Tenant's chat_llm rows on any OTHER
// provider, then writes the row for c.Provider in one of three ways:
//
//   - with a key (c.Ciphertext set): model and credential are stored, replacing
//     whatever the row held;
//   - without a key: the row is created keyless ([KeylessLast4]) or, when it
//     exists, only its model changes. The credential columns are NOT in the
//     UPDATE, so a model-only save can never overwrite a saved key, whatever a
//     concurrent save did in between (the #712 item 3 shape);
//   - c.KeepKey: an UPDATE of the model restricted to a row that holds a saved
//     key. No such row is [ErrNotFound] and the whole save, including the
//     removal of the other providers' rows, is rolled back.
//
// No migration backs the single-row invariant: two concurrent saves on
// different providers can still leave two rows, readers take the newest
// ([Store.GetProviderConfigByComponent]) and the next save removes the other.
func (s *Store) SaveChatLLMChoice(ctx context.Context, c ChatLLMChoice) (ProviderConfig, error) {
	var out ProviderConfig
	err := s.InTx(ctx, func(tx *Store) error {
		if _, err := tx.db.Exec(ctx,
			`DELETE FROM provider_config
			  WHERE tenant_id = $1 AND component = $2 AND provider <> $3`,
			c.TenantID, ComponentChatLLM, c.Provider); err != nil {
			return fmt.Errorf("storage: save chat llm choice: drop other providers: %w", err)
		}

		var row pgx.Row
		switch {
		case len(c.Ciphertext) > 0:
			row = tx.db.QueryRow(ctx,
				`INSERT INTO provider_config
				   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4)
				 VALUES ($1, $2, $3, $4, $5, $6)
				 ON CONFLICT (tenant_id, component, provider) DO UPDATE
				   SET model = EXCLUDED.model,
				       credentials_ciphertext = EXCLUDED.credentials_ciphertext,
				       credentials_last4 = EXCLUDED.credentials_last4,
				       updated_at = now()
				 RETURNING `+providerConfigColumns,
				c.TenantID, ComponentChatLLM, c.Provider, c.Model, c.Ciphertext, c.Last4)
		case c.KeepKey:
			row = tx.db.QueryRow(ctx,
				`UPDATE provider_config
				    SET model = $4, updated_at = now()
				  WHERE tenant_id = $1 AND component = $2 AND provider = $3
				    AND credentials_last4 NOT IN ('', $5)
				 RETURNING `+providerConfigColumns,
				c.TenantID, ComponentChatLLM, c.Provider, c.Model, KeylessLast4)
		default:
			row = tx.db.QueryRow(ctx,
				`INSERT INTO provider_config
				   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4)
				 VALUES ($1, $2, $3, $4, ''::bytea, $5)
				 ON CONFLICT (tenant_id, component, provider) DO UPDATE
				   SET model = EXCLUDED.model,
				       updated_at = now()
				 RETURNING `+providerConfigColumns,
				c.TenantID, ComponentChatLLM, c.Provider, c.Model, KeylessLast4)
		}
		pc, err := scanProviderConfig(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: save chat llm choice (%s): %w", c.Provider, err)
		}
		out = pc
		return nil
	})
	if err != nil {
		return ProviderConfig{}, err
	}
	return out, nil
}

// DeleteChatLLMConfig removes the Tenant's Planning chat model choice — every
// chat_llm row it has, and with it a chat-only key — returning it to "same as
// voice". Idempotent: deleting nothing is not an error. A Butler bound to a
// removed row is unbound by the foreign key (ON DELETE SET NULL). No other
// Component's rows are touched.
func (s *Store) DeleteChatLLMConfig(ctx context.Context, tenantID uuid.UUID) error {
	if _, err := s.db.Exec(ctx,
		`DELETE FROM provider_config WHERE tenant_id = $1 AND component = $2`,
		tenantID, ComponentChatLLM); err != nil {
		return fmt.Errorf("storage: delete chat llm config for tenant %s: %w", tenantID, err)
	}
	return nil
}

// SavePlanningVoiceLLMChoice stores the Tenant's Planning Voice Model choice
// as its ONE planning_voice_llm Provider Config (ADR-0074) and returns the
// row. model "" means the provider's planning-voice default. In one
// transaction it removes the Tenant's planning_voice_llm rows on any OTHER
// provider, then creates the row for provider or, when it exists, changes its
// model.
//
// The row is always keyless ([KeylessLast4]): this choice has no key of its
// own, a Planning Call runs on the key the Planning chat would use for that
// provider. It is the keyless branch of [Store.SaveChatLLMChoice], except that
// the update also writes the keyless credential, so no row of this Component
// can hold a key whatever put it there. The single-row caveat is the same: two
// concurrent saves on different providers can leave two rows, readers take the
// newest and the next save removes the other. No other Component's rows are
// touched.
func (s *Store) SavePlanningVoiceLLMChoice(ctx context.Context, tenantID uuid.UUID, provider, model string) (ProviderConfig, error) {
	var out ProviderConfig
	err := s.InTx(ctx, func(tx *Store) error {
		if _, err := tx.db.Exec(ctx,
			`DELETE FROM provider_config
			  WHERE tenant_id = $1 AND component = $2 AND provider <> $3`,
			tenantID, ComponentPlanningVoiceLLM, provider); err != nil {
			return fmt.Errorf("storage: save planning voice llm choice: drop other providers: %w", err)
		}
		row := tx.db.QueryRow(ctx,
			`INSERT INTO provider_config
			   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4)
			 VALUES ($1, $2, $3, $4, ''::bytea, $5)
			 ON CONFLICT (tenant_id, component, provider) DO UPDATE
			   SET model = EXCLUDED.model,
			       credentials_ciphertext = EXCLUDED.credentials_ciphertext,
			       credentials_last4 = EXCLUDED.credentials_last4,
			       updated_at = now()
			 RETURNING `+providerConfigColumns,
			tenantID, ComponentPlanningVoiceLLM, provider, model, KeylessLast4)
		pc, err := scanProviderConfig(row)
		if err != nil {
			return fmt.Errorf("storage: save planning voice llm choice (%s): %w", provider, err)
		}
		out = pc
		return nil
	})
	if err != nil {
		return ProviderConfig{}, err
	}
	return out, nil
}

// DeletePlanningVoiceLLMConfig removes the Tenant's Planning Voice Model
// choice — every planning_voice_llm row it has — returning Planning Calls to
// "same as the Planning chat". Idempotent: deleting nothing is not an error.
// No other Component's rows are touched.
func (s *Store) DeletePlanningVoiceLLMConfig(ctx context.Context, tenantID uuid.UUID) error {
	if _, err := s.db.Exec(ctx,
		`DELETE FROM provider_config WHERE tenant_id = $1 AND component = $2`,
		tenantID, ComponentPlanningVoiceLLM); err != nil {
		return fmt.Errorf("storage: delete planning voice llm config for tenant %s: %w", tenantID, err)
	}
	return nil
}

// InsertKeylessProviderConfig stores a keyless Provider Config — the "ride the
// Platform Key" choice ([KeylessLast4]) a Tenant makes by activating a slot it
// never saved a key for (#702) — ONLY when the Tenant has no row for that
// (component, provider) yet. It never overwrites: a row that appeared after
// the caller decided to activate (a key saved concurrently, #712 item 3) keeps
// its credential and model untouched, with inserted false. When c.IsActive is
// true, any sibling active row for (tenant_id, component) is cleared and the
// target row (newly inserted or concurrently saved) is marked is_active = true
// in the same transaction (#712).
func (s *Store) InsertKeylessProviderConfig(ctx context.Context, c NewProviderConfig) (ProviderConfig, bool, error) {
	var (
		out      ProviderConfig
		inserted bool
	)
	err := s.InTx(ctx, func(tx *Store) error {
		if c.IsActive {
			if err := tx.lockActiveProviderConfig(ctx, c.TenantID, c.Component); err != nil {
				return err
			}
			if err := tx.clearActiveProviderConfig(ctx, c.TenantID, c.Component, c.Provider); err != nil {
				return err
			}
		}
		row := tx.db.QueryRow(ctx,
			`INSERT INTO provider_config
			   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4, is_active)
			 VALUES ($1, $2, $3, $4, ''::bytea, $5, $6)
			 ON CONFLICT (tenant_id, component, provider) DO NOTHING
			 RETURNING `+providerConfigColumns,
			c.TenantID, c.Component, c.Provider, c.Model, KeylessLast4, c.IsActive)
		pc, err := scanProviderConfig(row)
		switch {
		case err == nil:
			out, inserted = pc, true
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("storage: insert keyless provider_config (%s/%s): %w", c.Component, c.Provider, err)
		}
		// The row exists (e.g. a concurrent key save landed in between): keep
		// its credentials and model untouched, only activating if requested.
		if c.IsActive {
			pc, err = scanProviderConfig(tx.db.QueryRow(ctx,
				`UPDATE provider_config
				    SET is_active = true
				  WHERE tenant_id = $1 AND component = $2 AND provider = $3
				 RETURNING `+providerConfigColumns,
				c.TenantID, c.Component, c.Provider))
		} else {
			pc, err = scanProviderConfig(tx.db.QueryRow(ctx,
				`SELECT `+providerConfigColumns+` FROM provider_config
				  WHERE tenant_id = $1 AND component = $2 AND provider = $3`,
				c.TenantID, c.Component, c.Provider))
		}
		if err != nil {
			return fmt.Errorf("storage: read existing provider_config (%s/%s): %w", c.Component, c.Provider, err)
		}
		out = pc
		return nil
	})
	if err != nil {
		return ProviderConfig{}, false, err
	}
	return out, inserted, nil
}

// DeleteTenantLLMConfigs removes the Tenant's voice LLM Provider Configs
// (component 'llm') for the given providers — a saved key or a keyless
// platform choice alike — and reports how many rows went (ADR-0004 amendment
// 2026-11-26). If a deleted row was the active voice LLM (is_active = true) and
// another voice LLM row remains, the newest remaining row is promoted to
// is_active = true in the same transaction; deleting an inactive row leaves
// is_active untouched everywhere (#712). No other Component is touched; an Agent
// bound to a removed row is unbound by the foreign key (ON DELETE SET NULL).
// Idempotent: nothing to delete is 0, nil.
func (s *Store) DeleteTenantLLMConfigs(ctx context.Context, tenantID uuid.UUID, providers []string) (int64, error) {
	var deleted int64
	err := s.InTx(ctx, func(tx *Store) error {
		if err := tx.lockActiveProviderConfig(ctx, tenantID, ComponentLLM); err != nil {
			return err
		}
		var wasActive bool
		if err := tx.db.QueryRow(ctx,
			`WITH deleted AS (
			     DELETE FROM provider_config
			      WHERE tenant_id = $1 AND component = $2 AND provider = ANY($3)
			     RETURNING is_active
			 )
			 SELECT count(*), COALESCE(bool_or(is_active), false) FROM deleted`,
			tenantID, ComponentLLM, providers).Scan(&deleted, &wasActive); err != nil {
			return fmt.Errorf("storage: delete llm provider_config for tenant %s: %w", tenantID, err)
		}
		if wasActive {
			if _, err := tx.db.Exec(ctx,
				`UPDATE provider_config
				    SET is_active = true
				  WHERE id = (
				      SELECT id
				        FROM provider_config
				       WHERE tenant_id = $1 AND component = $2
				       ORDER BY updated_at DESC, id DESC
				       LIMIT 1
				  )`,
				tenantID, ComponentLLM); err != nil {
				return fmt.Errorf("storage: promote remaining llm provider_config for tenant %s: %w", tenantID, err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// SaveDiscordGuildName stores the display name of the Tenant's linked Discord
// server (migration 00061), read by the guild-admin proof at link time. It
// writes only while guildID is still the linked server, so a name read for a
// server that was released or replaced in between is dropped (false, nil).
func (s *Store) SaveDiscordGuildName(ctx context.Context, tenantID uuid.UUID, guildID, name string) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE deployment_config
		    SET guild_name = NULLIF($3, '')
		  WHERE tenant_id = $1 AND guild_id = $2 AND guild_id <> ''`,
		tenantID, guildID, name)
	if err != nil {
		return false, fmt.Errorf("storage: save discord guild name for tenant %s: %w", tenantID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// NewAgent is the input to CreateAgent. Voice is the opaque JSONB blob the voice
// domain serializes its tts.Voice into; storage keeps it vendor-neutral.
// SpeakerColor is NOT an input — it is server-assigned on Character insert.
type NewAgent struct {
	CampaignID            uuid.UUID
	Role                  AgentRole
	Name                  string
	Title                 string
	Persona               string
	Voice                 []byte // JSON; defaults to {} when nil
	VoiceProviderConfigID uuid.NullUUID
	LLMProviderConfigID   uuid.NullUUID
	AddressOnly           bool
	Aliases               []string
}

// CreateAgent inserts an Agent and returns its generated ID. Inserting a second
// Butler in a Campaign violates the partial-unique index (ADR-0009). A Character
// is assigned the next round-robin speaker-colour slot for its Campaign (stable
// once stored); the Butler keeps slot 0.
func (s *Store) CreateAgent(ctx context.Context, a NewAgent) (uuid.UUID, error) {
	voice := a.Voice
	if len(voice) == 0 {
		voice = []byte(`{}`)
	}
	aliases := a.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	var id uuid.UUID
	// $2 is cast to agent_role in BOTH uses so Postgres deduces one consistent
	// type for the parameter. The speaker_color slot is the count of existing
	// Characters in the Campaign (the new row's 0-based roster index) modulo the
	// palette size; non-Characters take slot 0.
	err := s.db.QueryRow(ctx,
		`INSERT INTO agents
		   (campaign_id, agent_role, name, title, persona, voice,
		    voice_provider_config_id, llm_provider_config_id, address_only, aliases,
		    speaker_color)
		 VALUES ($1, $2::agent_role, $3, $4, $5, $6, $7, $8, $9, $10,
		   CASE WHEN $2::agent_role = 'character'
		        THEN ((SELECT count(*) FROM agents
		                WHERE campaign_id = $1 AND agent_role = 'character') % $11)::smallint
		        ELSE 0 END)
		 RETURNING id`,
		a.CampaignID, a.Role, a.Name, a.Title, a.Persona, voice,
		a.VoiceProviderConfigID, a.LLMProviderConfigID, a.AddressOnly, aliases,
		speakerColorSlots).Scan(&id)
	if err != nil {
		return uuid.Nil, fmt.Errorf("storage: create agent: %w", err)
	}
	return id, nil
}

// AgentUpdate is the input to UpdateAgent. It carries the editor-editable fields
// only — the Campaign screen edits name/title/persona/voice/address-only/aliases;
// agent_role and speaker_color are immutable here. CampaignID is the owning
// Campaign the write is scoped to (#342): the UPDATE matches (id, campaign_id), so
// an Agent in another Campaign is invisible and yields ErrNotFound — cross-campaign
// mutation is refused, and an Agent never moves between Campaigns. A Butler's
// address_only is force-kept true regardless of AddressOnly (ADR-0009 / ADR-0024).
type AgentUpdate struct {
	ID                    uuid.UUID
	CampaignID            uuid.UUID
	Name                  string
	Title                 string
	Persona               string
	Voice                 []byte // JSON; defaults to {} when nil
	VoiceProviderConfigID uuid.NullUUID
	LLMProviderConfigID   uuid.NullUUID
	AddressOnly           bool
	Aliases               []string
}

// UpdateAgent updates an Agent's editor fields and returns the updated row.
// It never changes agent_role, and it force-keeps a Butler's address_only true
// (the Butler always waits to be named, ADR-0024) — so editing the Butler can
// neither demote it nor turn off Address-Only. A missing id yields ErrNotFound.
func (s *Store) UpdateAgent(ctx context.Context, a AgentUpdate) (Agent, error) {
	voice := a.Voice
	if len(voice) == 0 {
		voice = []byte(`{}`)
	}
	aliases := a.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	row := s.db.QueryRow(ctx,
		`UPDATE agents SET
		    name = $2,
		    title = $3,
		    persona = $4,
		    voice = $5,
		    voice_provider_config_id = $6,
		    llm_provider_config_id = $7,
		    address_only = CASE WHEN agent_role = 'butler' THEN true ELSE $8 END,
		    aliases = $9,
		    updated_at = now()
		  WHERE id = $1 AND campaign_id = $10
		 RETURNING `+agentColumns,
		a.ID, a.Name, a.Title, a.Persona, voice,
		a.VoiceProviderConfigID, a.LLMProviderConfigID, a.AddressOnly, aliases,
		a.CampaignID)
	updated, err := scanAgent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	if err != nil {
		return Agent{}, fmt.Errorf("storage: update agent %s: %w", a.ID, err)
	}
	return updated, nil
}

// DeleteAgent removes a Character NPC by id, scoped to its owning Campaign (#342):
// every clause matches (id, campaign_id), so an Agent in another Campaign is
// invisible — it neither exists nor deletes — and yields ErrNotFound, refusing a
// cross-campaign delete. Deleting a Butler is rejected with ErrButlerUndeletable
// (ADR-0009): the guarded DELETE leaves a Butler row untouched, and the wrapping
// CTE reports whether the id existed in the Campaign and whether it was a Butler in
// one atomic round-trip — so a missing id yields ErrNotFound and a Butler yields
// ErrButlerUndeletable, distinct from "deleted nothing".
func (s *Store) DeleteAgent(ctx context.Context, campaignID, id uuid.UUID) error {
	var existed, isButler bool
	err := s.db.QueryRow(ctx,
		`WITH found AS (
		     SELECT agent_role FROM agents WHERE id = $1 AND campaign_id = $2
		 ), del AS (
		     DELETE FROM agents WHERE id = $1 AND campaign_id = $2 AND agent_role <> 'butler' RETURNING 1
		 )
		 SELECT
		     EXISTS (SELECT 1 FROM found),
		     COALESCE((SELECT agent_role = 'butler' FROM found), false)`,
		id, campaignID).Scan(&existed, &isButler)
	if err != nil {
		return fmt.Errorf("storage: delete agent %s: %w", id, err)
	}
	if !existed {
		return ErrNotFound
	}
	if isButler {
		return ErrButlerUndeletable
	}
	return nil
}

// CharacterAgents returns the Campaign's Character NPC Agents (agent_role =
// 'character'), excluding the auto-created Butler. The live voice slice has
// exactly one (the seeded NPC); #6's web app lists many.
func (s *Store) CharacterAgents(ctx context.Context, campaignID uuid.UUID) ([]Agent, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+agentColumns+`
		   FROM agents
		  WHERE campaign_id = $1 AND agent_role = 'character'
		  ORDER BY name`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list character agents for campaign %s: %w", campaignID, err)
	}
	defer rows.Close()

	var out []Agent
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan character agent: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list character agents for campaign %s: %w", campaignID, err)
	}
	return out, nil
}

// FindTenantByName returns the Tenant with the given name, or ErrNotFound. Used
// by the idempotent seed to detect an already-seeded database.
func (s *Store) FindTenantByName(ctx context.Context, name string) (Tenant, error) {
	var t Tenant
	err := s.db.QueryRow(ctx,
		`SELECT id, name, created_at, updated_at FROM tenant WHERE name = $1`, name).
		Scan(&t.ID, &t.Name, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, fmt.Errorf("storage: find tenant %q: %w", name, err)
	}
	return t, nil
}

// GetTenant returns the Tenant with the given id, or ErrNotFound. The
// AuthService's GetCurrentUser uses it to serve the bound Tenant's display name
// (ADR-0055).
func (s *Store) GetTenant(ctx context.Context, id uuid.UUID) (Tenant, error) {
	var t Tenant
	err := s.db.QueryRow(ctx,
		`SELECT id, name, created_at, updated_at FROM tenant WHERE id = $1`, id).
		Scan(&t.ID, &t.Name, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, fmt.Errorf("storage: get tenant %s: %w", id, err)
	}
	return t, nil
}

// RenameTenant sets the Tenant's display name — the ADR-0055 onboarding step
// ("name your Tenant") for a freshly signed-up founder. Validation (non-empty,
// 200-character cap) lives at the RPC (AuthServer.RenameTenant); storage stays
// faithful. ErrNotFound for an unknown tenant.
func (s *Store) RenameTenant(ctx context.Context, id uuid.UUID, name string) (Tenant, error) {
	var t Tenant
	err := s.db.QueryRow(ctx,
		`UPDATE tenant SET name = $2, updated_at = now() WHERE id = $1
		 RETURNING id, name, created_at, updated_at`, id, name).
		Scan(&t.ID, &t.Name, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, fmt.Errorf("storage: rename tenant %s: %w", id, err)
	}
	return t, nil
}

// FirstTenant returns the earliest-created Tenant, or ErrNotFound when the DB
// holds none. The `glyphoxa seed -bundle` path uses it to land a bundle beside
// an already-provisioned Tenant instead of minting a duplicate one (ADR-0053):
// the ordering is deterministic (created_at then id) so a multi-tenant DB always
// resolves the same Tenant.
func (s *Store) FirstTenant(ctx context.Context) (Tenant, error) {
	var t Tenant
	err := s.db.QueryRow(ctx,
		`SELECT id, name, created_at, updated_at
		   FROM tenant ORDER BY created_at, id LIMIT 1`).
		Scan(&t.ID, &t.Name, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Tenant{}, ErrNotFound
	}
	if err != nil {
		return Tenant{}, fmt.Errorf("storage: first tenant: %w", err)
	}
	return t, nil
}

// FindCampaignByName returns the Tenant's Campaign with the given name, or
// ErrNotFound. It returns the full row rather than just the ID so a caller
// wiring a Voice Session gets the Campaign Language (the matcher's phonetic
// scheme, #199) from the same lookup.
func (s *Store) FindCampaignByName(ctx context.Context, tenantID uuid.UUID, name string) (Campaign, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+campaignColumns+`
		   FROM campaign WHERE tenant_id = $1 AND name = $2`, tenantID, name)
	c, err := scanCampaign(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Campaign{}, ErrNotFound
	}
	if err != nil {
		return Campaign{}, fmt.Errorf("storage: find campaign %q: %w", name, err)
	}
	return c, nil
}
