-- +goose Up

-- NPC memory detachment and session-wide memory exclusion (#902):
-- Transcripts stay intact for reading, recaps, and human Transcript Search
-- (SearchChunksByCampaign). These two columns gate NPC and Stand-in Hot
-- Context recall without deleting or altering transcript rows:
--
--   - excluded_agent_ids: NPCs detached from this chunk; prevents a detached
--     chunk from rebounding into that NPC's World Hot Context after its
--     agent_id is removed from participated_agent_ids.
--   - recall_excluded: session-wide memory forget flag; excludes the chunk
--     from all NPC Personal/World recall and Stand-in recall while keeping
--     the transcript readable and searchable by humans.
ALTER TABLE transcript_chunk
    ADD COLUMN excluded_agent_ids uuid[] NOT NULL DEFAULT '{}',
    ADD COLUMN recall_excluded    boolean NOT NULL DEFAULT false;

CREATE INDEX transcript_chunk_campaign_session_idx
    ON transcript_chunk (campaign_id, voice_session_id)
    WHERE voice_session_id IS NOT NULL;

-- +goose Down

DROP INDEX IF EXISTS transcript_chunk_campaign_session_idx;

ALTER TABLE transcript_chunk
    DROP COLUMN IF EXISTS recall_excluded,
    DROP COLUMN IF EXISTS excluded_agent_ids;
