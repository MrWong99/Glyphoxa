-- +goose Up
-- Per-campaign free-text recap style instructions: shapes the tone, framing, and
-- format of session Recaps (humorous, grim, riddle-based, bardic chronicle, etc.)
-- while keeping the Butler as narrator. Empty string means the default Butler
-- recap style. NOT NULL DEFAULT '' migrates existing rows without a backfill.
ALTER TABLE campaign ADD COLUMN recap_style text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE campaign DROP COLUMN IF EXISTS recap_style;
