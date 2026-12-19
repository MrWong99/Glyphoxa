-- +goose Up

-- Planning Call on the claim plane (ADR-0074 section 11, ADR-0057): a call
-- started on the web tier of a split deployment is offered to the Voice
-- Instances as a row of this table with kind 'planning'. It shares the table
-- with the Voice Session Intents because the Tenant's one voice presence is
-- the partial unique index voice_session_intents_one_live_per_tenant, which
-- this migration does not touch.
--
-- A planning row moves offered -> claimed -> done | failed | dead and never
-- backwards. 'offered' is a status no released binary knows: it is in none of
-- their predicates and not in the one-live index, so an offer holds nothing.
-- 'claimed' is the call's whole life on a Voice Instance and is the Tenant's
-- presence.
--
-- What an older binary can do with a planning row. A Voice Instance of an
-- earlier release claims rows with status 'pending' only and would run what it
-- claimed as a Voice Session, with transcription. The CHECK
-- voice_session_intents_planning_shape makes a planning row in 'pending' or
-- 'live', or one bound to a voice_sessions row, impossible for every writer,
-- so no binary of any release can claim a planning row or run it as a Voice
-- Session. Its reaper marks a claimed call with a stale heartbeat 'dead', which
-- the CHECK allows and which is what should happen to it. Every other write of
-- an older binary is fenced by an id it only holds for rows it claimed.
--
-- An older binary keeps working on this schema: its insert names tenant_id,
-- campaign_id and voice_channel_id and takes kind 'session' and status
-- 'pending' from the defaults, its reads list their columns, and no statement
-- it issues can violate either CHECK.
--
-- Rolling back: roll the binaries back first. Never run Down while a process
-- of this release is running. Down deletes every planning row and drops the
-- columns this release's claim, insert, stop, finish and status statements
-- name, so for such a process those fail from then on, for Voice Sessions as
-- much as Planning Calls (the session heartbeat and the reapers still run):
-- it can start, claim, stop or finish no Voice Session either, and a Voice
-- Instance that still hosts a call loses its row under it.

-- Every statement here takes a lock that conflicts with every read and write
-- of the claim plane. If a long-running transaction holds the table (the
-- backup's pg_dump), give up after five seconds, as 00057 does: the migration
-- fails and is re-run, instead of queueing every heartbeat behind itself.
SET LOCAL lock_timeout = '5s';

ALTER TABLE voice_session_intents
    -- session | planning. Text, not an enum, as status is.
    ADD COLUMN kind          text    NOT NULL DEFAULT 'session',
    -- The Planning Thread the call answers. Set on planning rows only.
    ADD COLUMN thread_id     uuid,
    -- Whether everyone in the voice channel is heard, or only the Game Master.
    ADD COLUMN open_to_all   boolean NOT NULL DEFAULT false,
    -- '' until the hosting Voice Instance reported the call started, then
    -- connecting | waiting | live as it mirrors them. On a terminal row a
    -- non-empty value says the call had started.
    ADD COLUMN call_state    text    NOT NULL DEFAULT '',
    -- '' | idle | thinking | answering, mirrored with call_state.
    ADD COLUMN call_activity text    NOT NULL DEFAULT '';

ALTER TABLE voice_session_intents
    -- The thread must belong to the row's Campaign, and deleting it removes
    -- the row. MATCH SIMPLE: a session row (thread_id NULL) is not checked.
    ADD CONSTRAINT voice_session_intents_thread_fk
        FOREIGN KEY (thread_id, campaign_id)
        REFERENCES planning_thread (id, campaign_id) ON DELETE CASCADE,
    -- A planning row is never 'pending' or 'live' and never bound to a
    -- voice_sessions row: the statuses and the binding by which a Voice
    -- Session is claimed and run.
    ADD CONSTRAINT voice_session_intents_planning_shape CHECK (
        kind <> 'planning'
        OR (status IN ('offered', 'claimed', 'done', 'failed', 'dead')
            AND voice_session_id IS NULL
            AND thread_id IS NOT NULL)),
    -- 'offered' belongs to planning rows alone.
    ADD CONSTRAINT voice_session_intents_offered_is_planning CHECK (
        status <> 'offered' OR kind = 'planning');

-- One call start in flight per Tenant. An offer is outside the one-live index,
-- so this is what keeps a Tenant from queueing a second one.
CREATE UNIQUE INDEX voice_session_intents_one_offer_per_tenant
    ON voice_session_intents (tenant_id)
    WHERE status = 'offered';

-- The status read of a Tenant's call: its running row, else its newest.
CREATE INDEX voice_session_intents_planning_tenant_idx
    ON voice_session_intents (tenant_id, created_at DESC)
    WHERE kind = 'planning';

-- +goose Down

SET LOCAL lock_timeout = '5s';

-- Taken first, so that no planning row can be committed between the DELETE and
-- the DROPs: without its kind column such a row would read as a Voice Session
-- Intent.
LOCK TABLE voice_session_intents IN ACCESS EXCLUSIVE MODE;

DELETE FROM voice_session_intents WHERE kind <> 'session';

DROP INDEX voice_session_intents_planning_tenant_idx;
DROP INDEX voice_session_intents_one_offer_per_tenant;

ALTER TABLE voice_session_intents
    DROP CONSTRAINT voice_session_intents_offered_is_planning,
    DROP CONSTRAINT voice_session_intents_planning_shape,
    DROP CONSTRAINT voice_session_intents_thread_fk,
    DROP COLUMN call_activity,
    DROP COLUMN call_state,
    DROP COLUMN open_to_all,
    DROP COLUMN thread_id,
    DROP COLUMN kind;
