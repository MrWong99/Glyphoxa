-- +goose Up

-- Butler web search (ADR-0071): the web_search Tool exists, a Butler-only
-- built-in that answers "look it up" with one short web search. It joins the
-- auto-Butler's default VOICE Grant set, seeded the way every other default is:
-- as a Campaign-existence invariant in the auto-Butler trigger, so no
-- application call site can forget it. It carries a NULL config (web_search
-- takes no scope).
--
-- Default-on is safe to seed here because the grant alone searches nothing: the
-- Tool is offered only when a Search Backend resolves for the Tenant, it is
-- declared to the model only on a turn where the Game Master asks for a lookup,
-- and a Game Master can untick it in the Agent editor.
--
-- Grant rows only: no enum, no column, fully reversible. The trigger body is
-- the 00053 body with the one added voice grant.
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

-- Backfill: Butlers created before this migration get the web_search grant they
-- are now meant to have. Idempotent via UNIQUE (agent_id, tool_name, surface),
-- so re-running is a no-op and a Butler already holding it keeps it. Voice
-- surface only: the planning chat does not search the web.
INSERT INTO tool_agent_grant (agent_id, tool_name, surface, config)
SELECT id, 'web_search', 'voice', NULL FROM agents WHERE agent_role = 'butler'
ON CONFLICT (agent_id, tool_name, surface) DO NOTHING;

-- +goose Down

-- Restore the 00053 trigger body (voice defaults without web_search, plus the
-- chat tool belt), so a future auto-created Butler gets exactly the pre-ADR-0071
-- default set again.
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
           (butler_id, 'recap');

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

-- Every web_search voice grant goes, on every Agent: the Tool is Butler-only,
-- so any such row on another Agent was never valid.
DELETE FROM tool_agent_grant WHERE tool_name = 'web_search' AND surface = 'voice';
