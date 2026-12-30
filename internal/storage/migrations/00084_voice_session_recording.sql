-- +goose Up

-- GM-controlled Voice Session Audio Recordings:
--   1. Create voice_session_recording and voice_session_recording_chunk tables
--      with ON DELETE CASCADE FKs to tenant, campaign, and voice_sessions
--      (preserving GDPR Art. 17 EraseTenant and DeleteCampaign cascades).
--      No FK to blob: blob deletion goes through blob.Store.Delete (ADR-0048).
--   2. Update create_campaign_butler() (based on 00081_glyphoxa_tools_and_scopes.sql)
--      so newly created campaigns automatically grant the Butler the voice-surface
--      'set_recording' tool grant alongside the existing 28 voice grants and 7 chat grants.
--   3. Idempotently backfill the 'set_recording' voice-surface grant for every
--      existing Butler (agent_role = 'butler').
--
-- Additive and zero-downtime compatible: older binaries ignore the new tables
-- and extra grant rows.
SET LOCAL lock_timeout = '5s';

CREATE TABLE voice_session_recording (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id         uuid NOT NULL REFERENCES tenant (id) ON DELETE CASCADE,
    campaign_id       uuid NOT NULL REFERENCES campaign (id) ON DELETE CASCADE,
    voice_session_id  uuid NOT NULL REFERENCES voice_sessions (id) ON DELETE CASCADE,
    status            text NOT NULL DEFAULT 'recording' CHECK (status IN ('recording', 'ready', 'failed')),
    started_at        timestamptz NOT NULL DEFAULT now(),
    ended_at          timestamptz,
    duration_ms       bigint NOT NULL DEFAULT 0,
    size_bytes        bigint NOT NULL DEFAULT 0,
    chunk_count       int NOT NULL DEFAULT 0,
    ogg_serial        bigint NOT NULL DEFAULT 0, -- uint32 Ogg bitstream serial (enables crash-recovery EOS)
    ogg_next_page_seq int NOT NULL DEFAULT 0,    -- next Ogg page_seqno after last persisted chunk
    content_type      text NOT NULL DEFAULT 'audio/ogg',
    speaker_ids       text[] NOT NULL DEFAULT '{}',
    last_error        text NOT NULL DEFAULT '',
    expires_at        timestamptz NOT NULL,      -- started_at + TTL on insert; refreshed to ended_at + TTL on finalize
    created_at        timestamptz NOT NULL DEFAULT now()
);

-- At most one active recording per live Voice Session.
CREATE UNIQUE INDEX voice_session_recording_one_active_per_session
    ON voice_session_recording (voice_session_id) WHERE status = 'recording';
CREATE INDEX voice_session_recording_campaign_idx
    ON voice_session_recording (campaign_id, started_at DESC);
CREATE INDEX voice_session_recording_session_idx
    ON voice_session_recording (voice_session_id, started_at DESC);
CREATE INDEX voice_session_recording_expires_idx
    ON voice_session_recording (expires_at) WHERE status IN ('ready', 'failed');

CREATE TABLE voice_session_recording_chunk (
    recording_id uuid NOT NULL REFERENCES voice_session_recording (id) ON DELETE CASCADE,
    seq          int NOT NULL,
    blob_key     text NOT NULL,                  -- blob.Key(tenantID, "recording", recordingID, fmt.Sprintf("chunk-%06d.ogg", seq))
    byte_offset  bigint NOT NULL,                -- cumulative byte offset in concatenated .ogg stream (O(log N) HTTP Range seek)
    size_bytes   bigint NOT NULL,
    granule_end  bigint NOT NULL DEFAULT 0,      -- last 48 kHz Ogg granule_position in this chunk
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (recording_id, seq)
);

-- Trigger body based on 00081_glyphoxa_tools_and_scopes.sql with 'set_recording' added.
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
           (butler_id, 'set_party_marker'),
           (butler_id, 'set_recording');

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

-- Backfill: existing Butlers receive the 'set_recording' voice-surface grant.
-- Idempotent via UNIQUE (agent_id, tool_name, surface).
INSERT INTO tool_agent_grant (agent_id, tool_name, surface, config)
SELECT a.id, 'set_recording', 'voice', NULL
  FROM agents a
 WHERE a.agent_role = 'butler'
ON CONFLICT (agent_id, tool_name, surface) DO NOTHING;

-- +goose Down

SET LOCAL lock_timeout = '5s';

-- Restore the 00081 trigger body.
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

DELETE FROM tool_agent_grant
 WHERE surface = 'voice'
   AND tool_name = 'set_recording';

DROP TABLE IF EXISTS voice_session_recording_chunk;
DROP TABLE IF EXISTS voice_session_recording;
