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

-- The planning chat drafts Scenes (ADR-0072): list_scenes and prepare_scene
-- join the auto-Butler's default CHAT Grant set, seeded in the auto-Butler
-- trigger like every other default (the 00067 precedent). The trigger body is
-- the 00067 body with the two added chat grants. The RPC layer keeps both
-- tools away from a Campaign Guest's exchange, whatever the grant rows say.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION create_campaign_butler() RETURNS trigger AS $$
DECLARE
    butler_id uuid;
BEGIN
    INSERT INTO agents (campaign_id, agent_role, name, address_only)
    VALUES (NEW.id, 'butler', 'Glyphoxa', true)
    RETURNING id INTO butler_id;

    INSERT INTO tool_agent_grant (agent_id, tool_name)
    VALUES (butler_id, 'dice'),
           (butler_id, 'transcript_search'),
           (butler_id, 'kg_query'),
           (butler_id, 'recap'),
           (butler_id, 'web_search');

    INSERT INTO tool_agent_grant (agent_id, tool_name, surface, config)
    VALUES (butler_id, 'search_transcripts', 'chat', NULL),
           (butler_id, 'find_node', 'chat', NULL),
           (butler_id, 'appearances_of', 'chat', NULL),
           (butler_id, 'propose_knowledge', 'chat', '{"scope": "campaign"}'::jsonb),
           (butler_id, 'recap', 'chat', NULL),
           (butler_id, 'list_scenes', 'chat', NULL),
           (butler_id, 'prepare_scene', 'chat', NULL);

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- Backfill: Butlers created before this migration get the two chat grants.
-- Idempotent via UNIQUE (agent_id, tool_name, surface).
INSERT INTO tool_agent_grant (agent_id, tool_name, surface, config)
SELECT a.id, t.tool_name, 'chat', NULL
  FROM agents a
 CROSS JOIN (VALUES ('list_scenes'), ('prepare_scene')) AS t (tool_name)
 WHERE a.agent_role = 'butler'
ON CONFLICT (agent_id, tool_name, surface) DO NOTHING;

-- +goose Down

-- Restore the 00067 trigger body and drop the two chat grants everywhere.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION create_campaign_butler() RETURNS trigger AS $$
DECLARE
    butler_id uuid;
BEGIN
    INSERT INTO agents (campaign_id, agent_role, name, address_only)
    VALUES (NEW.id, 'butler', 'Glyphoxa', true)
    RETURNING id INTO butler_id;

    INSERT INTO tool_agent_grant (agent_id, tool_name)
    VALUES (butler_id, 'dice'),
           (butler_id, 'transcript_search'),
           (butler_id, 'kg_query'),
           (butler_id, 'recap'),
           (butler_id, 'web_search');

    INSERT INTO tool_agent_grant (agent_id, tool_name, surface, config)
    VALUES (butler_id, 'search_transcripts', 'chat', NULL),
           (butler_id, 'find_node', 'chat', NULL),
           (butler_id, 'appearances_of', 'chat', NULL),
           (butler_id, 'propose_knowledge', 'chat', '{"scope": "campaign"}'::jsonb),
           (butler_id, 'recap', 'chat', NULL);

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

DELETE FROM tool_agent_grant
 WHERE surface = 'chat' AND tool_name IN ('list_scenes', 'prepare_scene');

DROP TABLE IF EXISTS scene_agent;
DROP TABLE IF EXISTS scene;
