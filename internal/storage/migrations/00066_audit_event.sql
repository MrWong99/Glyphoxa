-- +goose Up

-- audit_event (ADR-0068): the append-only Audit Trail. One row per
-- state-changing request — every non-read Connect procedure, every
-- state-changing plain mount, every sign-in outcome and every Discord slash
-- command — recording WHO did WHAT, WHEN, from WHERE, and how it ended.
--
-- Deliberately WITHOUT foreign keys: an audit row must outlive the user,
-- Tenant and Campaign it names (deleting a campaign is exactly the kind of
-- event someone later asks about), so ids are copied, not referenced, and the
-- actor's Discord id and display name are snapshotted at the time.
--
-- No request payloads are stored. `targets` holds only the identifier fields
-- of the request (`id`, `*_id`, one level deep), so an event can be joined
-- back to the rows it touched — or to a nightly dump — without ever copying
-- secrets (provider keys, invitation tokens) into the trail.
--
-- ip / ua are personal data: rows are purged after GLYPHOXA_AUDIT_RETENTION
-- (default 180 days) by the web tier's daily housekeeping pass.
CREATE TABLE audit_event (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at               timestamptz NOT NULL DEFAULT now(),
    -- web (Connect RPC) | http (plain mount) | auth (sign-in) | discord (slash command)
    source           text NOT NULL,
    -- the Connect procedure, "METHOD /pattern", "login.<route>" or the slash command
    action           text NOT NULL,
    -- "ok", a Connect code ("not_found", "permission_denied", …), an HTTP status, or a denial reason
    outcome          text NOT NULL,
    actor_user_id    uuid,
    actor_discord_id text,
    actor_name       text,
    tenant_id        uuid,
    -- the guest Campaign for a Campaign Guest, else the actor's Active Campaign at the time
    campaign_id      uuid,
    guest            boolean NOT NULL DEFAULT false,
    targets          jsonb,
    ip               text,
    ua               text,
    duration_ms      integer
);

CREATE INDEX audit_event_at_idx ON audit_event (at);
CREATE INDEX audit_event_actor_at_idx ON audit_event (actor_user_id, at);
CREATE INDEX audit_event_tenant_at_idx ON audit_event (tenant_id, at);

-- +goose Down

DROP TABLE IF EXISTS audit_event;
