-- +goose Up
-- Tenant Theme library, blob-backed wallpaper assets, per-Campaign bound Theme,
-- and per-User default Theme preference (ADR-0076, #874).
SET LOCAL lock_timeout = '5s';

CREATE TABLE themes (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid        NOT NULL REFERENCES tenant(id) ON DELETE CASCADE,
    name          text        NOT NULL,
    description   text        NOT NULL DEFAULT '',
    mode          text        NOT NULL CHECK (mode IN ('dark', 'light')),
    manifest_json jsonb       NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX themes_tenant_lower_name_key
    ON themes (tenant_id, lower(name));

CREATE INDEX themes_tenant_id_idx
    ON themes (tenant_id);

CREATE TABLE theme_assets (
    theme_id     uuid        NOT NULL REFERENCES themes(id) ON DELETE CASCADE,
    surface      text        NOT NULL CHECK (surface IN ('app', 'session', 'planning')),
    blob_key     text        NOT NULL,
    content_type text        NOT NULL,
    byte_size    bigint      NOT NULL CHECK (byte_size >= 0),
    sha256       text        NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (theme_id, surface)
);

ALTER TABLE campaign
    ADD COLUMN theme_id uuid REFERENCES themes(id) ON DELETE SET NULL;

CREATE INDEX campaign_theme_id_idx
    ON campaign (theme_id)
    WHERE theme_id IS NOT NULL;

ALTER TABLE users
    ADD COLUMN default_theme_id text;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE users
    DROP COLUMN IF EXISTS default_theme_id;

DROP INDEX IF EXISTS campaign_theme_id_idx;

ALTER TABLE campaign
    DROP COLUMN IF EXISTS theme_id;

DROP TABLE IF EXISTS theme_assets;
DROP TABLE IF EXISTS themes;
