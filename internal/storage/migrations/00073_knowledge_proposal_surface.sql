-- +goose Up

-- Knowledge Proposal surface (ADR-0052, ADR-0062, ADR-0074, #646): record which
-- surface filed each pending proposal so Adapter.ExistingKnowledge only echoes
-- a caller's own pending rows from the SAME surface. Typed planning chat and
-- GM-only Planning Calls stamp 'chat' (GM-private); live Voice Sessions stamp
-- 'voice'; Open Planning Calls (open_to_all = true) stamp 'open_planning_call'.
--
-- Default 'chat' is fail-closed: legacy rows created before this migration (and
-- any row inserted by an older binary during a rolling upgrade, or by the
-- Session Journal job) default to 'chat', so they are never echoed into
-- player-audible voice surfaces ('voice' or 'open_planning_call').
--
-- An older binary keeps working on this schema: its INSERT names its columns
-- and takes the 'chat' default, and its SELECTs list their columns explicitly.
--
-- Rolling back: roll binaries back first so no live process selects or inserts
-- the dropped column.
SET LOCAL lock_timeout = '5s';

ALTER TABLE knowledge_proposal
    ADD COLUMN surface text NOT NULL DEFAULT 'chat'
        CHECK (surface IN ('voice', 'chat', 'open_planning_call'));

-- +goose Down

SET LOCAL lock_timeout = '5s';

ALTER TABLE knowledge_proposal
    DROP COLUMN IF EXISTS surface;
