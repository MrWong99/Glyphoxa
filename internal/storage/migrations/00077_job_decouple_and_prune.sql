-- +goose Up
-- Decouple highlight/purge correctness markers from job.status='done' and index
-- terminal job rows for periodic pruning (#827).
--
-- Previously, three boot-reconciliation queries in internal/storage/highlight.go
-- treated job.status='done' as a durable "already handled" marker, preventing
-- old terminal job rows from ever being pruned. This migration moves those
-- durability markers onto voice_sessions and highlight, backfills them from
-- existing rows and 'done' jobs, and adds a partial index on terminal job rows
-- so periodic housekeeping (Store.PruneTerminalJobsBefore) can drop old
-- done/dead jobs cheaply.
SET LOCAL lock_timeout = '5s';

ALTER TABLE voice_sessions
    ADD COLUMN IF NOT EXISTS candidates_purged_at timestamptz;

ALTER TABLE highlight
    ADD COLUMN IF NOT EXISTS image_enrichment_status text NOT NULL DEFAULT 'pending'
        CHECK (image_enrichment_status IN ('pending', 'done', 'failed', 'skipped')),
    ADD COLUMN IF NOT EXISTS image_enriched_at timestamptz,
    ADD COLUMN IF NOT EXISTS sound_enrichment_status text NOT NULL DEFAULT 'pending'
        CHECK (sound_enrichment_status IN ('pending', 'done', 'failed', 'skipped')),
    ADD COLUMN IF NOT EXISTS sound_enriched_at timestamptz;

-- Backfill voice_sessions.candidates_purged_at from existing completed purge jobs.
UPDATE voice_sessions vs
   SET candidates_purged_at = j.done_at
  FROM (
        SELECT payload->>'voice_session_id' AS vs_id,
               max(updated_at) AS done_at
          FROM job
         WHERE kind = 'highlight.purge_candidates'
           AND status = 'done'
           AND payload ? 'voice_session_id'
         GROUP BY payload->>'voice_session_id'
       ) j
 WHERE vs.id::text = j.vs_id
   AND vs.candidates_purged_at IS NULL;

-- Backfill highlight.image_enrichment_status: rows that already have an image
-- are 'done'; imageless rows with a completed image-enrichment job were
-- intentionally skipped (unconfigured, allowance exhausted, refused, or over
-- blob cap) and must not be re-swept on boot once old jobs are pruned.
UPDATE highlight
   SET image_enrichment_status = 'done',
       image_enriched_at = COALESCE(promoted_at, created_at)
 WHERE image_key <> ''
   AND image_enrichment_status = 'pending';

UPDATE highlight h
   SET image_enrichment_status = 'skipped',
       image_enriched_at = j.done_at
  FROM (
        SELECT payload->>'highlight_id' AS h_id,
               max(updated_at) AS done_at
          FROM job
         WHERE kind = 'highlight.enrich_image'
           AND status = 'done'
           AND payload ? 'highlight_id'
         GROUP BY payload->>'highlight_id'
       ) j
 WHERE h.id::text = j.h_id
   AND h.image_key = ''
   AND h.image_enrichment_status = 'pending';

-- Backfill highlight.sound_enrichment_status: rows with a landed sound are
-- 'done'; rows with a requested-but-unlanded sound whose matching-kind job
-- completed for the current request (created_at >= sound_requested_at) are
-- 'skipped'.
UPDATE highlight
   SET sound_enrichment_status = 'done',
       sound_enriched_at = COALESCE(sound_requested_at, promoted_at, created_at)
 WHERE sound_key <> ''
   AND sound_enrichment_status = 'pending';

UPDATE highlight h
   SET sound_enrichment_status = 'skipped',
       sound_enriched_at = j.done_at
  FROM (
        SELECT payload->>'highlight_id' AS h_id,
               payload->>'kind' AS s_kind,
               max(created_at) AS max_created_at,
               max(updated_at) AS done_at
          FROM job
         WHERE kind = 'highlight.enrich_sound'
           AND status = 'done'
           AND payload ? 'highlight_id'
           AND payload ? 'kind'
         GROUP BY payload->>'highlight_id', payload->>'kind'
       ) j
 WHERE h.id::text = j.h_id
   AND h.sound_kind = j.s_kind
   AND h.sound_kind <> ''
   AND h.sound_key = ''
   AND (h.sound_requested_at IS NULL OR j.max_created_at >= h.sound_requested_at)
   AND h.sound_enrichment_status = 'pending';

-- Partial index supporting periodic pruning of old terminal job rows
-- (Store.PruneTerminalJobsBefore).
CREATE INDEX IF NOT EXISTS job_terminal_updated_idx
    ON job (updated_at)
    WHERE status IN ('done', 'dead');

-- +goose Down
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS job_terminal_updated_idx;

ALTER TABLE highlight
    DROP COLUMN IF EXISTS sound_enriched_at,
    DROP COLUMN IF EXISTS sound_enrichment_status,
    DROP COLUMN IF EXISTS image_enriched_at,
    DROP COLUMN IF EXISTS image_enrichment_status;

ALTER TABLE voice_sessions
    DROP COLUMN IF EXISTS candidates_purged_at;
