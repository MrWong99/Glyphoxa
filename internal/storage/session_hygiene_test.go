//go:build integration

package storage_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// migratedWithPool is migrated plus the raw pool, for tests that must reach
// behind the store (backdating a timestamp, reading a system column).
func migratedWithPool(t *testing.T) (*storage.Store, *pgxpool.Pool) {
	t.Helper()
	dsn := startPostgres(t)
	if err := storage.MigrateUp(context.Background(), openSQL(t, dsn)); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	pool := openPool(t, dsn)
	return storage.New(pool), pool
}

func tokenDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// TestAuthenticateSession_DoesNotWriteOnEveryRequest is the R7 regression.
// AuthenticateSession used to UPDATE last_seen_at on every call, so every
// authenticated request — each read RPC, SSE reconnect and image fetch — wrote
// a new version of the session row. xmin (the id of the transaction that wrote
// the current row version) is the direct observable: it must NOT move across
// back-to-back authentications of a freshly seen session, and MUST move once
// last_seen_at has gone stale.
func TestAuthenticateSession_DoesNotWriteOnEveryRequest(t *testing.T) {
	st, pool := migratedWithPool(t)
	ctx := context.Background()

	u, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "u-seen", Name: "Op"})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := st.CreateSession(ctx, storage.NewSession{
		UserID: u.ID, Token: "seen-token", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	rowVersion := func() (xmin string, lastSeen time.Time) {
		t.Helper()
		if err := pool.QueryRow(ctx,
			`SELECT xmin::text, last_seen_at FROM sessions WHERE token = $1`, tokenDigest("seen-token")).
			Scan(&xmin, &lastSeen); err != nil {
			t.Fatalf("read session row version: %v", err)
		}
		return xmin, lastSeen
	}

	created, _ := rowVersion()
	for i := 0; i < 3; i++ {
		got, err := st.AuthenticateSession(ctx, "seen-token")
		if err != nil || got.ID != u.ID {
			t.Fatalf("AuthenticateSession #%d = (%v, %v), want the owner", i, got.ID, err)
		}
	}
	if after, _ := rowVersion(); after != created {
		t.Errorf("session row was rewritten (xmin %s -> %s) by authenticating a freshly seen session — "+
			"last_seen_at must only be bumped once it is older than SessionSeenGranularity", created, after)
	}

	// Once last_seen_at is stale, the next authentication refreshes it — once.
	stale := storage.SessionSeenGranularity + time.Minute
	if _, err := pool.Exec(ctx,
		`UPDATE sessions SET last_seen_at = now() - make_interval(secs => $2) WHERE token = $1`,
		tokenDigest("seen-token"), stale.Seconds()); err != nil {
		t.Fatalf("backdate last_seen_at: %v", err)
	}
	backdated, _ := rowVersion()
	if _, err := st.AuthenticateSession(ctx, "seen-token"); err != nil {
		t.Fatalf("AuthenticateSession(stale last_seen_at): %v", err)
	}
	bumped, lastSeen := rowVersion()
	if bumped == backdated {
		t.Error("a stale last_seen_at was not refreshed")
	}
	if age := time.Since(lastSeen); age > time.Minute || age < -time.Minute {
		t.Errorf("last_seen_at = %v (%v ago), want ~now", lastSeen, age)
	}
	if _, err := st.AuthenticateSession(ctx, "seen-token"); err != nil {
		t.Fatalf("AuthenticateSession(after bump): %v", err)
	}
	if again, _ := rowVersion(); again != bumped {
		t.Error("the row was rewritten again right after its last_seen_at was refreshed")
	}
}

// TestAuthenticateSession_SuspendedAndExpiredStillRefused guards the rewrite of
// the lookup query: the read-mostly form must keep every refusal the old
// UPDATE … RETURNING form had.
func TestAuthenticateSession_SuspendedAndExpiredStillRefused(t *testing.T) {
	st, pool := migratedWithPool(t)
	ctx := context.Background()

	u, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "u-susp", Name: "Op"})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	for token, ttl := range map[string]time.Duration{"live": time.Hour, "expired": -time.Minute} {
		if _, err := st.CreateSession(ctx, storage.NewSession{UserID: u.ID, Token: token, ExpiresAt: time.Now().Add(ttl)}); err != nil {
			t.Fatalf("CreateSession(%s): %v", token, err)
		}
	}
	if _, err := st.AuthenticateSession(ctx, "expired"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("expired session: err = %v, want ErrNotFound", err)
	}
	if _, err := st.AuthenticateSession(ctx, "live"); err != nil {
		t.Fatalf("live session: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET suspended_at = now() WHERE id = $1`, u.ID); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	if _, err := st.AuthenticateSession(ctx, "live"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("suspended owner: err = %v, want ErrNotFound", err)
	}
}

// TestPurgeExpiredSessions is the #643 purge: a row expired past the grace
// period is deleted, while a live session and one that expired only moments
// ago (still inside the grace) survive. Before it, nothing ever removed an
// expired session and the table kept every login's IP and user agent forever.
func TestPurgeExpiredSessions(t *testing.T) {
	st, pool := migratedWithPool(t)
	ctx := context.Background()

	u, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "u-purge", Name: "Op"})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	for token, expiresIn := range map[string]time.Duration{
		"live":              time.Hour,
		"just-expired":      -time.Minute,
		"long-expired":      -(storage.ExpiredSessionGrace + time.Hour),
		"very-long-expired": -40 * 24 * time.Hour,
	} {
		if _, err := st.CreateSession(ctx, storage.NewSession{
			UserID: u.ID, Token: token, ExpiresAt: time.Now().Add(expiresIn), IP: "203.0.113.7", UA: "agent",
		}); err != nil {
			t.Fatalf("CreateSession(%s): %v", token, err)
		}
	}

	purged, err := st.PurgeExpiredSessions(ctx)
	if err != nil {
		t.Fatalf("PurgeExpiredSessions: %v", err)
	}
	if purged != 2 {
		t.Errorf("purged = %d, want 2 (the two rows expired past the grace)", purged)
	}
	remaining := map[string]bool{}
	rows, err := pool.Query(ctx, `SELECT token FROM sessions`)
	if err != nil {
		t.Fatalf("list sessions: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			t.Fatalf("scan: %v", err)
		}
		remaining[h] = true
	}
	for token, want := range map[string]bool{"live": true, "just-expired": true, "long-expired": false, "very-long-expired": false} {
		if remaining[tokenDigest(token)] != want {
			t.Errorf("session %q present = %v, want %v", token, remaining[tokenDigest(token)], want)
		}
	}
	if _, err := st.AuthenticateSession(ctx, "live"); err != nil {
		t.Errorf("the live session no longer authenticates after the purge: %v", err)
	}

	// Idempotent: nothing left to purge.
	if again, err := st.PurgeExpiredSessions(ctx); err != nil || again != 0 {
		t.Errorf("second purge = (%d, %v), want (0, nil)", again, err)
	}
}

// TestMigration00056_PurgesExpiredSessions covers the #643 schema step against
// rows written before it: expired rows are deleted, and a session that was live
// before the migration still authenticates after it. The column is deliberately
// NOT renamed (a rename would make the release non-rollbackable); it gains a
// comment saying it holds a digest. Down leaves the schema usable.
func TestMigration00056_PurgesExpiredSessions(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 55); err != nil {
		t.Fatalf("migrate up to 00055: %v", err)
	}

	st := storage.New(pool)
	// Raw SQL, not UpsertUser: the store returns columns later migrations add
	// (users.default_theme_id, 00080), which do not exist at schema 00055.
	var userID uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO users (discord_user_id, name) VALUES ($1, $2) RETURNING id`,
		"u-mig", "Op").Scan(&userID); err != nil {
		t.Fatalf("seed pre-migration user: %v", err)
	}
	for token, ttl := range map[string]time.Duration{"live-before": time.Hour, "expired-before": -time.Hour} {
		// Raw SQL, not CreateSession: the store writes columns later
		// migrations add (sessions.guest_campaign_id, 00063), which do not
		// exist at schema 00055.
		sum := sha256.Sum256([]byte(token))
		if _, err := pool.Exec(ctx, `INSERT INTO sessions (user_id, token, expires_at) VALUES ($1, $2, $3)`,
			userID, base64.RawURLEncoding.EncodeToString(sum[:]), time.Now().Add(ttl)); err != nil {
			t.Fatalf("seed pre-migration session %q: %v", token, err)
		}
	}

	if _, err := provider.UpTo(ctx, 56); err != nil {
		t.Fatalf("migrate up to 00056: %v", err)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if n != 1 {
		t.Errorf("sessions after 00056 = %d, want 1 (the expired row deleted, the live one kept)", n)
	}
	// Raw SQL at schema 00056: AuthenticateSession reads users.default_theme_id
	// (00080); we verify the full Store.AuthenticateSession path once migrated
	// to current below.
	var liveOwner uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT user_id FROM sessions WHERE token = $1 AND expires_at > now()`, tokenDigest("live-before")).Scan(&liveOwner); err != nil || liveOwner != userID {
		t.Errorf("session live before the migration: lookup at 00056 = (%v, %v), want %v", liveOwner, err, userID)
	}
	// Rollback safety: the column an older binary reads is still there, under
	// the same name, and now documented.
	var comment *string
	if err := pool.QueryRow(ctx,
		`SELECT col_description('sessions'::regclass, attnum) FROM pg_attribute
		  WHERE attrelid = 'sessions'::regclass AND attname = 'token'`).Scan(&comment); err != nil {
		t.Fatalf("sessions.token is gone or unreadable — an older binary could not authenticate anyone: %v", err)
	}
	if comment == nil || !strings.Contains(*comment, "SHA-256") {
		t.Errorf("sessions.token comment = %v, want it to say the column holds a SHA-256 digest", comment)
	}

	if _, err := provider.DownTo(ctx, 55); err != nil {
		t.Fatalf("migrate down to 00055: %v", err)
	}
	var kept uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT user_id FROM sessions WHERE token = $1`, tokenDigest("live-before")).Scan(&kept); err != nil || kept != userID {
		t.Errorf("after Down: surviving session lookup = (%v, %v), want its owner", kept, err)
	}
	if err := storage.MigrateUp(ctx, db); err != nil {
		t.Fatalf("migrate to current: %v", err)
	}
	if got, err := st.AuthenticateSession(ctx, "live-before"); err != nil || got.ID != userID {
		t.Errorf("session live before 00056: AuthenticateSession at current schema = (%v, %v), want %v", got.ID, err, userID)
	}
}

// TestMigrations_OutOfOrderIsAppliedAndDetected covers what parallel PRs do to
// the migration sequence: a higher-numbered migration merges and is applied
// first, then a lower-numbered one arrives. goose's default refuses that
// outright, and EnsureCurrent used to compare only the highest version — so a
// web/voice process (which never auto-migrates) booted "current" against a
// schema missing the late migration. EnsureCurrent must report the gap, and
// `migrate up` must close it.
func TestMigrations_OutOfOrderIsAppliedAndDetected(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	ctx := context.Background()

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	// The database a deployment has when 00058 shipped before 00056: everything
	// through 55, then 58, with 56 never applied.
	if _, err := provider.UpTo(ctx, 55); err != nil {
		t.Fatalf("migrate up to 00055: %v", err)
	}
	if _, err := provider.ApplyVersion(ctx, 58, true); err != nil {
		t.Fatalf("apply 00058 ahead of 00056: %v", err)
	}
	if v, err := storage.Version(ctx, db); err != nil || v != 58 {
		t.Fatalf("db version = (%d, %v), want 58", v, err)
	}

	err = storage.EnsureCurrent(ctx, db)
	if err == nil {
		t.Fatal("EnsureCurrent passed with migration 00056 unapplied — the highest version alone is not 'current'")
	}
	if !strings.Contains(err.Error(), "schema out of date") || !strings.Contains(err.Error(), "56") {
		t.Errorf("EnsureCurrent error = %q, want it to say the schema is out of date and name 56", err)
	}

	if err := storage.MigrateUp(ctx, db); err != nil {
		t.Fatalf("MigrateUp with a lower-numbered migration pending: %v", err)
	}
	statuses, err := storage.Status(ctx, db)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, s := range statuses {
		if !s.Applied {
			t.Errorf("migration %d still pending after MigrateUp", s.Version)
		}
	}
	if err := storage.EnsureCurrent(ctx, db); err != nil {
		t.Errorf("EnsureCurrent after MigrateUp: %v", err)
	}
}
