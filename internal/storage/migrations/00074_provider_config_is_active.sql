-- +goose Up

SET LOCAL lock_timeout = '5s';

-- Explicit active voice-LLM marker (#712): replaces the implicit "newest
-- updated_at" heuristic so saving or replacing an API key on a non-active LLM
-- slot never silently switches the Tenant's active voice LLM.
--
--   1. Add is_active (default false) to provider_config.
--   2. Backfill the currently effective voice LLM row per Tenant
--      (component = 'llm', ordered by updated_at DESC, id DESC) so existing
--      Tenants keep their current voice model without interruption.
--   3. Enforce at most one active row per (tenant_id, component) with a
--      partial unique index. Non-LLM components leave is_active = false and
--      are unaffected.

ALTER TABLE provider_config
    ADD COLUMN is_active boolean NOT NULL DEFAULT false;

UPDATE provider_config pc
   SET is_active = true
  FROM (
      SELECT DISTINCT ON (tenant_id) id
        FROM provider_config
       WHERE component = 'llm'
       ORDER BY tenant_id, updated_at DESC, id DESC
  ) active
 WHERE pc.id = active.id;

CREATE UNIQUE INDEX provider_config_tenant_component_active_key
    ON provider_config (tenant_id, component)
    WHERE is_active = true;

-- +goose Down

SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS provider_config_tenant_component_active_key;
ALTER TABLE provider_config
    DROP COLUMN IF EXISTS is_active;
