# Encryption at rest: an encrypted disk, sealed blobs and encrypted dumps

Until now the application encrypted only BYOK credentials (ADR-0004).
Transcripts, Highlight clips, account data and the nightly dumps were as
readable as the disk they sat on, and nothing asked the operator to encrypt it.
Discord's Developer Terms (section 5c) require encryption at rest for API Data,
and recorded voices and table talk are the most sensitive data Glyphoxa holds
under the GDPR (#793).

## What this decides

Three layers, because no single one covers everything.

### 1. The disk under Postgres is encrypted, by the operator

Transcript text must stay readable inside Postgres: full-text search, vector
search and recaps work on it, and the `fts` and embedding columns would leak the
content of a sealed text column anyway. Transcripts are therefore encrypted
**below** Postgres. The application cannot do or verify this, so it is a stated
**requirement** for every deployment that holds other people's data, with the
procedure in [encryption-at-rest.md](../deploy/encryption-at-rest.md).

The documented default for a home server is LUKS2 on the hypervisor under the
whole VM disk, unlocked by the host's TPM. This covers the database, WAL, dumps,
cluster Secrets and logs at once, and the server comes back by itself after a
power cut. The accepted limit: it protects a disk that is removed, sold or
discarded, **not** a thief who takes the whole running machine. An operator who
needs that enters a passphrase after each reboot instead.

### 2. Blobs are sealed by the application

The blob backend encrypts every payload with AES-256-GCM before it reaches SQL
and opens it on `Get`. Clips stay unreadable in a dump, in a raw database read
and in a later S3 backend (ADR-0048).

- **Format:** `GXB\x01`, an 8-byte key id, then the ADR-0004 envelope. The
  marker is in the bytes, not in a column: it needs no migration, moves with the
  payload to another backend, and an older binary that overwrites a row leaves
  readable plaintext rather than a row whose column lies about it.
- **Binding:** the blob key is authenticated data. A payload copied to another
  key, and so to another Tenant, does not open.
- **Accounting:** `size` and the quota (ADR-0069) count the plaintext, unchanged.
- **Keys:** `GLYPHOXA_BLOB_KEY` when set, else a key derived (HKDF-SHA256) from
  `GLYPHOXA_SECRET`. Every existing deployment is encrypted without new
  configuration, and an operator who wants independent rotation sets one
  variable. `GLYPHOXA_BLOB_KEY_PREVIOUS` holds replaced keys, which only open.
- **Existing rows:** the web tier re-seals everything not under the current key
  in the background at boot and every 15 minutes, because a voice pod of the
  previous release or key keeps writing until it has drained. Rotation is the
  same sweep.
- **No key at all** stores plaintext with a warning, the keyless posture of
  ADR-0004. A malformed blob key stops the boot instead.

### 3. Dumps are written encrypted

The backup CronJob pipes `pg_dump` through [age](https://age-encryption.org)
encryption to the operator's **public** key. Plaintext never reaches the backup
volume or the off-site bucket, and nothing in the cluster can open a dump. The
recipient is mandatory: `backup.enabled` without one fails the render, and the
install script refuses.

Only post-quantum recipients (`age1pq1…`) are accepted. An off-site dump is the
textbook case of data copied today and decrypted later.

The encryption runs in the app binary (`glyphoxa backup encrypt`), copied into
the Postgres container by an init container. The Postgres image has no
encryption tool and the app image no shell; the alternative was a third image to
trust and pin.

## Considered and rejected

- **Sealing transcript columns** — breaks search and recaps, or leaks through
  the index columns.
- **`pgcrypto`** — the key travels in SQL statements and can land in logs.
- **Reusing `GLYPHOXA_SECRET` directly for blobs** — one key for two purposes,
  and rotating one would force the other.
- **A symmetric dump passphrase in the cluster** — whoever reads the cluster
  reads every old dump.

## Consequences

- Losing the app secret (and any blob key) loses every clip; losing the backup
  private key loses every dump. Both belong in a password manager.
- A binary from before this ADR serves sealed blobs as noise. Rolling back needs
  the pre-upgrade dump, as any downgrade does.
- After the first sweep the old plaintext stays in freed database pages until
  they are reused; the guide covers clearing it.

## Relationship to other ADRs

ADR-0004 (the cipher and the app secret), ADR-0034 (deployment shapes),
ADR-0048 (the blob seam), ADR-0051 (Highlight retention), ADR-0069 (quota).
