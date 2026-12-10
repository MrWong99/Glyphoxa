-- +goose Up

-- Scenes (ADR-0072): a prepared place or situation of a Campaign ("the shop",
-- "the pub") with a short GM note and a line-up, the Character NPCs present in
-- it. The GM switches a live Voice Session between Scenes; the live state is a
-- session-local snapshot on the voice worker (like the mute set), so nothing
-- here records which Scene is active.
CREATE TABLE scene (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id uuid NOT NULL REFERENCES campaign (id) ON DELETE CASCADE,
    name        text NOT NULL,
    note        text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT scene_name_not_blank CHECK (btrim(name) <> '')
);

-- One Scene per name per Campaign, case-insensitively: `/scene` and the
-- planning chat's prepare_scene pick a Scene by name. Also serves the
-- campaign's list read.
CREATE UNIQUE INDEX scene_campaign_name_idx ON scene (campaign_id, lower(name));

-- The line-up. Only Character NPCs of the Scene's own Campaign are members;
-- the store checks that in the write's transaction (the agents table has no
-- (id, campaign_id) key a composite FK could reference). Deleting an Agent
-- drops it from every line-up.
CREATE TABLE scene_agent (
    scene_id uuid NOT NULL REFERENCES scene (id) ON DELETE CASCADE,
    agent_id uuid NOT NULL REFERENCES agents (id) ON DELETE CASCADE,
    PRIMARY KEY (scene_id, agent_id)
);

CREATE INDEX scene_agent_agent_idx ON scene_agent (agent_id);

-- +goose Down

DROP TABLE IF EXISTS scene_agent;
DROP TABLE IF EXISTS scene;
