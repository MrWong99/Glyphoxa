-- +goose Up

-- Scene Backdrop links (ADR-0072 amendment): a prepared Scene can optionally
-- link EITHER an existing Campaign Map (backdrop_map_id) OR an existing
-- Knowledge Graph Node (backdrop_node_id) whose image/portrait serves as the
-- Scene's backdrop. Composite FKs with campaign_id enforce same-campaign
-- ownership declaratively (the ADR-0008 / 00043_campaign_map pattern), and
-- column-scoped ON DELETE SET NULL clears only the backdrop reference when the
-- linked Map or Node is deleted (never touching campaign_id).
ALTER TABLE scene
    ADD COLUMN backdrop_map_id  uuid NULL,
    ADD COLUMN backdrop_node_id uuid NULL,
    ADD CONSTRAINT scene_backdrop_exclusive
        CHECK (backdrop_map_id IS NULL OR backdrop_node_id IS NULL),
    ADD CONSTRAINT scene_backdrop_map_fk
        FOREIGN KEY (backdrop_map_id, campaign_id)
        REFERENCES campaign_map (id, campaign_id)
        ON DELETE SET NULL (backdrop_map_id),
    ADD CONSTRAINT scene_backdrop_node_fk
        FOREIGN KEY (backdrop_node_id, campaign_id)
        REFERENCES kg_node (id, campaign_id)
        ON DELETE SET NULL (backdrop_node_id);

CREATE INDEX scene_backdrop_map_idx ON scene (backdrop_map_id) WHERE backdrop_map_id IS NOT NULL;
CREATE INDEX scene_backdrop_node_idx ON scene (backdrop_node_id) WHERE backdrop_node_id IS NOT NULL;

-- Per-Campaign Discord text channel for automatic Scene backdrop announcements.
-- Empty string disables automatic posting. Plain text snowflake with no FK,
-- matching highlight_share_channel_id (migration 00031).
ALTER TABLE campaign ADD COLUMN scene_discord_channel_id text NOT NULL DEFAULT '';

-- Lightweight split-mode read-model pointer for the currently active Scene of
-- a live Voice Session (ADR-0072 amendment, mirroring voice_session_standin):
-- written only on GM scene switches, never read on the voice audio/LLM hot
-- path. Lets a split web tier verify a Campaign Guest's active-scene backdrop
-- request without holding the voice worker's in-memory snapshot.
ALTER TABLE voice_sessions
    ADD COLUMN active_scene_id uuid NULL REFERENCES scene (id) ON DELETE SET NULL;

-- +goose Down

ALTER TABLE voice_sessions DROP COLUMN IF EXISTS active_scene_id;
ALTER TABLE campaign DROP COLUMN IF EXISTS scene_discord_channel_id;

DROP INDEX IF EXISTS scene_backdrop_node_idx;
DROP INDEX IF EXISTS scene_backdrop_map_idx;

ALTER TABLE scene
    DROP CONSTRAINT IF EXISTS scene_backdrop_node_fk,
    DROP CONSTRAINT IF EXISTS scene_backdrop_map_fk,
    DROP CONSTRAINT IF EXISTS scene_backdrop_exclusive,
    DROP COLUMN IF EXISTS backdrop_node_id,
    DROP COLUMN IF EXISTS backdrop_map_id;
