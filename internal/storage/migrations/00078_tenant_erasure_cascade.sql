-- +goose Up
-- GDPR Art. 17 Tenant erasure cascade (#829): ensure deleting a tenant row is
-- never blocked by referential integrity on blob or highlight rows. Physical
-- blob bytes are also removed through the blob.Store seam (ADR-0048/0073) so
-- future non-Postgres backends leave zero orphans; these CASCADE constraints
-- guarantee the database delete itself is atomic and never fails on leftover
-- or concurrently written rows.
SET LOCAL lock_timeout = '5s';

ALTER TABLE blob
    DROP CONSTRAINT IF EXISTS blob_tenant_id_fkey,
    ADD CONSTRAINT blob_tenant_id_fkey
        FOREIGN KEY (tenant_id) REFERENCES tenant (id) ON DELETE CASCADE;

ALTER TABLE highlight
    DROP CONSTRAINT IF EXISTS highlight_tenant_id_fkey,
    ADD CONSTRAINT highlight_tenant_id_fkey
        FOREIGN KEY (tenant_id) REFERENCES tenant (id) ON DELETE CASCADE,
    DROP CONSTRAINT IF EXISTS highlight_voice_session_id_fkey,
    ADD CONSTRAINT highlight_voice_session_id_fkey
        FOREIGN KEY (voice_session_id) REFERENCES voice_sessions (id) ON DELETE CASCADE;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE highlight
    DROP CONSTRAINT IF EXISTS highlight_voice_session_id_fkey,
    ADD CONSTRAINT highlight_voice_session_id_fkey
        FOREIGN KEY (voice_session_id) REFERENCES voice_sessions (id) ON DELETE RESTRICT,
    DROP CONSTRAINT IF EXISTS highlight_tenant_id_fkey,
    ADD CONSTRAINT highlight_tenant_id_fkey
        FOREIGN KEY (tenant_id) REFERENCES tenant (id);

ALTER TABLE blob
    DROP CONSTRAINT IF EXISTS blob_tenant_id_fkey,
    ADD CONSTRAINT blob_tenant_id_fkey
        FOREIGN KEY (tenant_id) REFERENCES tenant (id);
