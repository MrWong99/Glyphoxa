-- +goose Up

-- VTT live bridge (ADR-0016 amendment, #729):
--   1. machine_tokens: campaign-scoped bearer tokens (Authorization: Bearer
--      glx_<random>), stored SHA-256 hashed with visibility ('gm' | 'player')
--      and narrow scopes ('map:write', 'kg:read', 'kg:write', 'recap:read').
--   2. bridge_pairing_codes: short-lived single-use pairing codes (10 min TTL),
--      stored SHA-256 hashed and atomically redeemed at POST /api/bridge/v1/pair.
--   3. external_source / external_id columns (nullable, paired, campaign-indexed)
--      on campaign_map, map_pin, and kg_node so external VTT clients (e.g.
--      Foundry VTT) can address imported entities without inventing a parallel
--      mapping table.
--
-- Additive and zero-downtime compatible: older binaries do not name the new
-- tables or columns and continue reading/writing existing columns unchanged.
-- Rolling back: roll binaries back first so no live process queries the dropped
-- tables or columns.
SET LOCAL lock_timeout = '5s';

CREATE TABLE machine_tokens (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    uuid NOT NULL REFERENCES tenant (id) ON DELETE CASCADE,
    campaign_id  uuid NOT NULL REFERENCES campaign (id) ON DELETE CASCADE,
    created_by   uuid REFERENCES users (id) ON DELETE SET NULL,
    name         text NOT NULL CHECK (btrim(name) <> ''),
    token_hash   text NOT NULL UNIQUE,
    last_four    text NOT NULL,
    visibility   text NOT NULL CHECK (visibility IN ('gm', 'player')),
    scopes       text[] NOT NULL CHECK (
        cardinality(scopes) > 0
        AND scopes <@ ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]
    ),
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz,
    revoked_at   timestamptz,
    last_used_at timestamptz
);

CREATE INDEX machine_tokens_campaign_idx
    ON machine_tokens (campaign_id, created_at DESC);
CREATE INDEX machine_tokens_tenant_idx
    ON machine_tokens (tenant_id);

CREATE TABLE bridge_pairing_codes (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        uuid NOT NULL REFERENCES tenant (id) ON DELETE CASCADE,
    campaign_id      uuid NOT NULL REFERENCES campaign (id) ON DELETE CASCADE,
    created_by       uuid REFERENCES users (id) ON DELETE SET NULL,
    name             text NOT NULL CHECK (btrim(name) <> ''),
    code_hash        text NOT NULL UNIQUE,
    visibility       text NOT NULL CHECK (visibility IN ('gm', 'player')),
    scopes           text[] NOT NULL CHECK (
        cardinality(scopes) > 0
        AND scopes <@ ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]
    ),
    token_expires_at timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    expires_at       timestamptz NOT NULL,
    redeemed_at      timestamptz
);

CREATE INDEX bridge_pairing_codes_campaign_idx
    ON bridge_pairing_codes (campaign_id, created_at DESC);
CREATE INDEX bridge_pairing_codes_expires_idx
    ON bridge_pairing_codes (expires_at);

ALTER TABLE campaign_map
    ADD COLUMN external_source text,
    ADD COLUMN external_id     text,
    ADD CONSTRAINT campaign_map_external_pair CHECK (
        (external_source IS NULL) = (external_id IS NULL)
    );

CREATE INDEX campaign_map_external_idx
    ON campaign_map (campaign_id, external_source, external_id)
    WHERE external_source IS NOT NULL AND external_id IS NOT NULL;

ALTER TABLE map_pin
    ADD COLUMN external_source text,
    ADD COLUMN external_id     text,
    ADD CONSTRAINT map_pin_external_pair CHECK (
        (external_source IS NULL) = (external_id IS NULL)
    );

CREATE INDEX map_pin_external_idx
    ON map_pin (campaign_id, external_source, external_id)
    WHERE external_source IS NOT NULL AND external_id IS NOT NULL;

ALTER TABLE kg_node
    ADD COLUMN external_source text,
    ADD COLUMN external_id     text,
    ADD CONSTRAINT kg_node_external_pair CHECK (
        (external_source IS NULL) = (external_id IS NULL)
    );

CREATE INDEX kg_node_external_idx
    ON kg_node (campaign_id, external_source, external_id)
    WHERE external_source IS NOT NULL AND external_id IS NOT NULL;

-- +goose Down

SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS kg_node_external_idx;
ALTER TABLE kg_node
    DROP CONSTRAINT IF EXISTS kg_node_external_pair,
    DROP COLUMN IF EXISTS external_id,
    DROP COLUMN IF EXISTS external_source;

DROP INDEX IF EXISTS map_pin_external_idx;
ALTER TABLE map_pin
    DROP CONSTRAINT IF EXISTS map_pin_external_pair,
    DROP COLUMN IF EXISTS external_id,
    DROP COLUMN IF EXISTS external_source;

DROP INDEX IF EXISTS campaign_map_external_idx;
ALTER TABLE campaign_map
    DROP CONSTRAINT IF EXISTS campaign_map_external_pair,
    DROP COLUMN IF EXISTS external_id,
    DROP COLUMN IF EXISTS external_source;

DROP TABLE IF EXISTS bridge_pairing_codes;
DROP TABLE IF EXISTS machine_tokens;
