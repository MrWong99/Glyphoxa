package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// Postgres is the v1 blob backend: bytea rows in the shared Postgres (ADR-0048).
// Every ADR-0034 deployment shape already shares Postgres, so a Voice Instance
// writes and a Web Instance serves with zero new configuration. bytea is scanned
// straight to []byte via pgx (no large-object API); the MaxSize cap keeps that
// honest.
type Postgres struct {
	pool *pgxpool.Pool
	// quota, when set ([Postgres.WithTenantQuota]), returns a Tenant's
	// max_blob_bytes Plan Limit (ADR-0069); 0 is unlimited.
	quota func(ctx context.Context, tenantID uuid.UUID) (int64, error)
	// keys seals payloads before they reach SQL and opens them on Get
	// (ADR-0073, [Postgres.WithKeyring]); nil stores plaintext.
	keys *Keyring
	// quotaMetrics, when set ([Postgres.WithQuotaMetrics]), counts
	// max_blob_bytes refusals (#780).
	quotaMetrics limits.QuotaMetrics
}

// NewPostgres builds a Postgres-backed Store over an existing pool. A nil pool
// is permitted (the Put pre-checks — size and key validation — run before any
// pool method is touched), which keeps the guard unit-testable without a DB.
func NewPostgres(pool *pgxpool.Pool) *Postgres {
	return &Postgres{pool: pool}
}

var _ Store = (*Postgres)(nil)

// WithTenantQuota returns a copy of the store whose Put holds each Tenant to
// the max_blob_bytes Plan Limit fn returns (ADR-0069): exact, inside one
// transaction that locks the Tenant row, sums the Tenant's other blobs and
// upserts. A limit of 0 is unlimited; an error from fn fails the Put closed.
// The operator CLI paths (seed, export) use a store without it.
func (p *Postgres) WithTenantQuota(fn func(ctx context.Context, tenantID uuid.UUID) (maxBytes int64, err error)) *Postgres {
	return &Postgres{pool: p.pool, quota: fn, keys: p.keys, quotaMetrics: p.quotaMetrics}
}

// WithQuotaMetrics returns a copy of the store that counts max_blob_bytes
// refusals through m (#780). A nil m leaves counting off.
func (p *Postgres) WithQuotaMetrics(m limits.QuotaMetrics) *Postgres {
	return &Postgres{pool: p.pool, quota: p.quota, keys: p.keys, quotaMetrics: m}
}

// WithKeyring returns a copy of the store that seals every payload with keys'
// primary key and opens sealed rows with any key it holds (ADR-0073). A nil
// Keyring stores plaintext and cannot read sealed rows. The size column, and so
// the quota, always counts the plaintext.
func (p *Postgres) WithKeyring(keys *Keyring) *Postgres {
	return &Postgres{pool: p.pool, quota: p.quota, keys: keys, quotaMetrics: p.quotaMetrics}
}

// Put stores the blob, upserting on key conflict (ADR-0048 semantics). It
// validates size and key BEFORE reading r or touching the DB, then reads
// EXACTLY size bytes plus one probe byte — a short or over-long stream is an
// error and no row is written. The tenant_id column is derived from the key. An
// upsert preserves the original created_at (so Meta.CreatedAt is birth time, not
// last-write time — ADR-0051 retention math depends on it).
func (p *Postgres) Put(ctx context.Context, key, contentType string, r io.Reader, size int64) error {
	if size < 0 {
		return fmt.Errorf("blob: negative size %d", size)
	}
	if size > MaxSize {
		return ErrTooLarge
	}
	tenantID, err := ValidateKey(key)
	if err != nil {
		return err
	}

	buf := make([]byte, size)
	if _, err := io.ReadFull(r, buf); err != nil {
		// io.EOF (zero read) or io.ErrUnexpectedEOF (partial) both mean the
		// stream was shorter than the declared size.
		return fmt.Errorf("blob: read payload for %s: %w", key, err)
	}
	// Probe one more byte: a non-EOF read means the stream was longer than
	// declared, which we reject rather than silently truncate.
	var probe [1]byte
	if _, perr := io.ReadFull(r, probe[:]); perr == nil {
		return fmt.Errorf("blob: payload for %s exceeds declared size %d", key, size)
	} else if !errors.Is(perr, io.EOF) {
		return fmt.Errorf("blob: probe payload for %s: %w", key, perr)
	}

	if buf, err = p.keys.seal(key, buf); err != nil {
		return err
	}

	if p.quota != nil {
		maxBytes, err := p.quota(ctx, tenantID)
		if err != nil {
			return fmt.Errorf("blob: quota for %s: %w", key, err)
		}
		if maxBytes > 0 {
			return p.putWithinQuota(ctx, key, contentType, tenantID, size, buf, maxBytes)
		}
	}
	_, err = p.pool.Exec(ctx, upsertSQL, key, tenantID, contentType, size, buf)
	if err != nil {
		return fmt.Errorf("blob: put %s: %w", key, err)
	}
	return nil
}

// putWithinQuota is Put's exact quota path: the Tenant row lock serialises
// concurrent Puts of one Tenant (across processes, unlike the web tier's
// in-process lock), and the sum leaves out the key being replaced, so a
// replacement is charged its new size only.
func (p *Postgres) putWithinQuota(ctx context.Context, key, contentType string, tenantID uuid.UUID, size int64, buf []byte, maxBytes int64) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("blob: put %s: begin: %w", key, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tenant WHERE id = $1 FOR NO KEY UPDATE`, tenantID); err != nil {
		return fmt.Errorf("blob: put %s: lock tenant: %w", key, err)
	}
	var used int64
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(SUM(size), 0) FROM blob WHERE tenant_id = $1 AND key <> $2`,
		tenantID, key).Scan(&used); err != nil {
		return fmt.Errorf("blob: put %s: sum: %w", key, err)
	}
	if used+size > maxBytes {
		if p.quotaMetrics != nil {
			p.quotaMetrics.PlanLimitRefused(string(limits.MaxBlobBytes))
		}
		return &limits.ExceededError{Resource: limits.MaxBlobBytes, Limit: maxBytes, Used: used}
	}
	if _, err := tx.Exec(ctx, upsertSQL, key, tenantID, contentType, size, buf); err != nil {
		return fmt.Errorf("blob: put %s: %w", key, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("blob: put %s: commit: %w", key, err)
	}
	return nil
}

// upsertSQL writes one blob row, keeping the original created_at.
const upsertSQL = `INSERT INTO blob (key, tenant_id, content_type, size, bytes)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (key) DO UPDATE SET
		     tenant_id    = EXCLUDED.tenant_id,
		     content_type = EXCLUDED.content_type,
		     size         = EXCLUDED.size,
		     bytes        = EXCLUDED.bytes`

// Get returns the blob's bytes and Meta, or ErrNotFound. bytea arrives as one
// []byte, so the body is a [Reader] over exactly that slice — seekable, which
// lets [Serve] stream it with no second copy. An invalid key is ErrInvalidKey
// and never reaches SQL.
func (p *Postgres) Get(ctx context.Context, key string) (io.ReadCloser, Meta, error) {
	if _, err := ValidateKey(key); err != nil {
		return nil, Meta{}, err
	}
	var (
		contentType string
		size        int64
		createdAt   time.Time
		raw         []byte
	)
	err := p.pool.QueryRow(ctx,
		`SELECT content_type, size, bytes, created_at FROM blob WHERE key = $1`, key).
		Scan(&contentType, &size, &raw, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, Meta{}, ErrNotFound
	}
	if err != nil {
		return nil, Meta{}, fmt.Errorf("blob: get %s: %w", key, err)
	}
	if raw, err = p.keys.open(key, raw); err != nil {
		return nil, Meta{}, err
	}
	meta := Meta{ContentType: contentType, Size: size, CreatedAt: createdAt}
	return NewReader(raw), meta, nil
}

// List returns the keys of every blob whose key begins with prefix, ascending.
// It scans the key column ONLY (never bytea), so a whole-store walk stays cheap.
// starts_with keeps the prefix a literal (no LIKE metacharacter surprises). The
// prefix is not key-validated: it is a partial key by design (a bare owner-kind
// cannot be prefix-isolated because the tenant segment comes first), and callers
// filter the results by owner-kind/name via blob.ParseKey.
func (p *Postgres) List(ctx context.Context, prefix string) ([]string, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT key FROM blob WHERE starts_with(key, $1) ORDER BY key`, prefix)
	if err != nil {
		return nil, fmt.Errorf("blob: list %q: %w", prefix, err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, fmt.Errorf("blob: scan key: %w", err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("blob: list %q: %w", prefix, err)
	}
	return out, nil
}

// Delete removes the blob at key. Deleting an absent key returns nil
// (idempotent) — the deterministic Key() plus this Delete are the lifecycle
// mechanism owning rows use (ADR-0048; wiring is E8's). An invalid key is
// ErrInvalidKey and never reaches SQL.
func (p *Postgres) Delete(ctx context.Context, key string) error {
	if _, err := ValidateKey(key); err != nil {
		return err
	}
	if _, err := p.pool.Exec(ctx, `DELETE FROM blob WHERE key = $1`, key); err != nil {
		return fmt.Errorf("blob: delete %s: %w", key, err)
	}
	return nil
}
