-- +goose Up

-- Planning Call (ADR-0074): the Planning Voice Model, the Tenant's choice of
-- provider and model for the exchanges of a Planning Call. It is stored like
-- the Planning chat model choice (00053's 'chat_llm'): one keyless
-- provider_config row of its own Component. No row means "same as the Planning
-- chat".
--
-- This is the feature's whole schema footprint. A Planning Call writes no
-- voice_sessions row and no intent row, and what is said in it is stored as
-- ordinary planning_message rows.
--
-- Same ALTER TYPE pattern as 00028's 'image' and 00053's 'chat_llm': safe in
-- goose's transaction because nothing in THIS migration stores the new value,
-- and a re-run is a no-op via IF NOT EXISTS. An older binary on this schema
-- reads provider_config by a named Component, so a row of this one is
-- invisible to it.
ALTER TYPE provider_component ADD VALUE IF NOT EXISTS 'planning_voice_llm';

-- +goose Down

-- 'planning_voice_llm' stays in the provider_component enum on down-migration:
-- Postgres cannot remove an enum value, and an orphaned value is harmless
-- (00028 and 00053 set the precedent). Rows using it are removed so nothing
-- references it.
DELETE FROM provider_config WHERE component = 'planning_voice_llm';
