-- +goose Up

-- Expand machine token / pairing code scopes and auto-Butler default voice tool
-- grants for Glyphoxa's self-knowledge, read/info, management, and live-session
-- tools.
--
--   1. Widen the CHECK constraints on machine_tokens.scopes and
--      bridge_pairing_codes.scopes to allow:
--        'map:write', 'kg:read', 'kg:write', 'recap:read',
--        'glyphoxa:read', 'cast:write', 'campaign:write', 'session:write'.
--   2. Update create_campaign_butler() (based on the 00068 body) so newly
--      created campaigns automatically grant the Butler the 23 new default
--      voice-surface tool grants alongside the existing 5 voice grants and
--      7 chat grants.
--   3. Idempotently backfill those same 23 voice-surface grants for every
--      existing Butler (agent_role = 'butler').
--
-- Additive and zero-downtime compatible: older binaries ignore the extra grant
-- rows and never mint the new scopes.
SET LOCAL lock_timeout = '5s';

ALTER TABLE machine_tokens
    DROP CONSTRAINT IF EXISTS machine_tokens_scopes_check,
    ADD CONSTRAINT machine_tokens_scopes_check CHECK (
        cardinality(scopes) > 0
        AND scopes <@ ARRAY[
            'map:write', 'kg:read', 'kg:write', 'recap:read',
            'glyphoxa:read', 'cast:write', 'campaign:write', 'session:write'
        ]::text[]
    );

ALTER TABLE bridge_pairing_codes
    DROP CONSTRAINT IF EXISTS bridge_pairing_codes_scopes_check,
    ADD CONSTRAINT bridge_pairing_codes_scopes_check CHECK (
        cardinality(scopes) > 0
        AND scopes <@ ARRAY[
            'map:write', 'kg:read', 'kg:write', 'recap:read',
            'glyphoxa:read', 'cast:write', 'campaign:write', 'session:write'
        ]::text[]
    );

-- Trigger body based on 00068_scene.sql with the 23 new voice grants added.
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
           (butler_id, 'web_search'),
           -- Safe read/help
           (butler_id, 'glyphoxa_help'),
           (butler_id, 'list_agents'),
           (butler_id, 'list_characters'),
           (butler_id, 'list_scenes'),
           (butler_id, 'get_campaign'),
           (butler_id, 'get_session_state'),
           (butler_id, 'list_proposals'),
           (butler_id, 'list_highlights'),
           -- Butler-only management & live-session (non-destructive)
           (butler_id, 'create_npc'),
           (butler_id, 'update_agent'),
           (butler_id, 'set_tool_grant'),
           (butler_id, 'list_voices'),
           (butler_id, 'create_character'),
           (butler_id, 'update_character'),
           (butler_id, 'update_campaign'),
           (butler_id, 'prepare_scene'),
           (butler_id, 'create_node'),
           (butler_id, 'update_node'),
           (butler_id, 'manage_edge'),
           (butler_id, 'switch_scene'),
           (butler_id, 'set_agent_mute'),
           (butler_id, 'set_standin'),
           (butler_id, 'set_party_marker');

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

-- Backfill: existing Butlers receive the 23 new voice-surface grants.
-- Idempotent via UNIQUE (agent_id, tool_name, surface).
INSERT INTO tool_agent_grant (agent_id, tool_name, surface, config)
SELECT a.id, t.tool_name, 'voice', NULL
  FROM agents a
 CROSS JOIN (VALUES
    ('glyphoxa_help'),
    ('list_agents'),
    ('list_characters'),
    ('list_scenes'),
    ('get_campaign'),
    ('get_session_state'),
    ('list_proposals'),
    ('list_highlights'),
    ('create_npc'),
    ('update_agent'),
    ('set_tool_grant'),
    ('list_voices'),
    ('create_character'),
    ('update_character'),
    ('update_campaign'),
    ('prepare_scene'),
    ('create_node'),
    ('update_node'),
    ('manage_edge'),
    ('switch_scene'),
    ('set_agent_mute'),
    ('set_standin'),
    ('set_party_marker')
 ) AS t (tool_name)
 WHERE a.agent_role = 'butler'
ON CONFLICT (agent_id, tool_name, surface) DO NOTHING;

-- +goose Down

SET LOCAL lock_timeout = '5s';

-- Restore the 00068 trigger body.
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

-- Remove only the 23 newly added voice grants; chat grants and the original
-- 5 voice grants stay intact.
DELETE FROM tool_agent_grant
 WHERE surface = 'voice'
   AND tool_name IN (
       'glyphoxa_help', 'list_agents', 'list_characters', 'list_scenes',
       'get_campaign', 'get_session_state', 'list_proposals', 'list_highlights',
       'create_npc', 'update_agent', 'set_tool_grant', 'list_voices',
       'create_character', 'update_character', 'update_campaign', 'prepare_scene',
       'create_node', 'update_node', 'manage_edge', 'switch_scene',
       'set_agent_mute', 'set_standin', 'set_party_marker'
   );

-- Narrow existing rows back to the pre-00081 scope set before restoring the
-- stricter CHECK constraint; rows holding only new scopes are removed so
-- cardinality(scopes) > 0 remains satisfied.
DELETE FROM machine_tokens
 WHERE NOT (scopes && ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]);
UPDATE machine_tokens
   SET scopes = ARRAY(
       SELECT s FROM unnest(scopes) AS s
        WHERE s = ANY(ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[])
   )
 WHERE NOT (scopes <@ ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]);

ALTER TABLE machine_tokens
    DROP CONSTRAINT IF EXISTS machine_tokens_scopes_check,
    ADD CONSTRAINT machine_tokens_scopes_check CHECK (
        cardinality(scopes) > 0
        AND scopes <@ ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]
    );

DELETE FROM bridge_pairing_codes
 WHERE NOT (scopes && ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]);
UPDATE bridge_pairing_codes
   SET scopes = ARRAY(
       SELECT s FROM unnest(scopes) AS s
        WHERE s = ANY(ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[])
   )
 WHERE NOT (scopes <@ ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]);

ALTER TABLE bridge_pairing_codes
    DROP CONSTRAINT IF EXISTS bridge_pairing_codes_scopes_check,
    ADD CONSTRAINT bridge_pairing_codes_scopes_check CHECK (
        cardinality(scopes) > 0
        AND scopes <@ ARRAY['map:write', 'kg:read', 'kg:write', 'recap:read']::text[]
    );
