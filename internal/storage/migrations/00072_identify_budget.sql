-- +goose Up

-- Durable per-application Discord gateway IDENTIFY token bucket (#686):
-- Discord allows 1000 IDENTIFYs per bot token per 24 hours and resets the token
-- past that. Keeping the token bucket only in process memory lets a multi-pod
-- voice fleet (voice.replicas > 1) multiply the ceiling by N and lets a
-- Kubernetes crash-backoff restart loop refill the burst on every boot.
--
-- One row per Discord application ID (derived from the bot token's public
-- snowflake prefix, never the token itself). All processes share the row via an
-- atomic INSERT ... ON CONFLICT DO UPDATE ... RETURNING statement clocked by
-- Postgres now(), so concurrent reservations across processes queue behind one
-- another with no lost updates and no cross-pod clock skew.
--
-- An older binary keeps working on this schema: it never reads or writes this
-- table.
CREATE TABLE discord_identify_budget (
    app_id     text             PRIMARY KEY CHECK (app_id <> ''),
    tokens     double precision NOT NULL,
    updated_at timestamptz      NOT NULL DEFAULT now()
);

-- +goose Down

DROP TABLE IF EXISTS discord_identify_budget;
