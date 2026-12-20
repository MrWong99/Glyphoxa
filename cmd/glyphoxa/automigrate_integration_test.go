//go:build integration

// These tests stand up a real Postgres (testcontainers) and are tag-isolated
// behind `integration` so the default `go test ./...` stays Docker-free and
// fast (ADR-0033). Run them with `go test -tags=integration`.

package main

import (
	"context"
	"os"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/pgtest"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Cleanup()
	os.Exit(code)
}

// startPostgres returns a DSN to a fresh, empty, isolated Postgres database
// (via internal/pgtest). Auto-migrate and boot-preflight tests expect an
// unmigrated schema.
func startPostgres(t *testing.T) string {
	t.Helper()
	return pgtest.FreshDB(t)
}

// TestAutoMigrate is the ADR-0031/ADR-0034 self-host contract that makes a bare
// `glyphoxa -mode all` (and thus `docker compose up` / `systemctl start`) reach a
// migrated DB with no manual `migrate up` step (issue #282): a fresh, empty DB
// starts BEHIND the embedded schema (EnsureSchemaCurrent errors), autoMigrate
// brings it current (EnsureSchemaCurrent then passes), and a second call is a
// no-op (idempotent under the advisory lock).
func TestAutoMigrate(t *testing.T) {
	dsn := startPostgres(t)
	ctx := context.Background()

	// Before: a fresh DB has no schema, so the fail-fast guard rejects it.
	if err := wirenpc.EnsureSchemaCurrent(ctx, dsn); err == nil {
		t.Fatal("EnsureSchemaCurrent on a fresh, unmigrated DB returned nil, want a stale-schema error")
	}

	if err := autoMigrate(ctx, dsn); err != nil {
		t.Fatalf("autoMigrate on a fresh DB: %v", err)
	}

	// After: the schema is current, so the guard every serving Mode runs passes.
	if err := wirenpc.EnsureSchemaCurrent(ctx, dsn); err != nil {
		t.Fatalf("EnsureSchemaCurrent after autoMigrate: %v, want nil (schema should be current)", err)
	}

	// Idempotent: re-running against an already-current DB is a clean no-op.
	if err := autoMigrate(ctx, dsn); err != nil {
		t.Fatalf("autoMigrate second run (already current): %v, want nil", err)
	}
}

// TestEnsureSchemaReady pins the boot schema-preflight branch on withVoice (the
// conditional finding #3 flagged as untested): `all` Mode (withVoice=true)
// auto-migrates a fresh DB, but a web-only replica (withVoice=false) must NOT
// migrate — per ADR-0031 it assumes a current schema and fails fast with the
// actionable error, so N replicas never race the migration. Flipping the guard
// breaks one half of this test.
func TestEnsureSchemaReady(t *testing.T) {
	dsn := startPostgres(t)
	ctx := context.Background()

	// Web-only against a fresh, unmigrated DB: fail fast, and DO NOT migrate.
	if err := ensureSchemaReady(ctx, dsn, false); err == nil {
		t.Fatal("ensureSchemaReady(web-only) on an unmigrated DB returned nil, want a fail-fast error")
	}
	if err := wirenpc.EnsureSchemaCurrent(ctx, dsn); err == nil {
		t.Fatal("web-only preflight migrated the DB; it must assume a current schema, never apply migrations")
	}

	// All-mode against the same fresh DB: auto-migrate to current.
	if err := ensureSchemaReady(ctx, dsn, true); err != nil {
		t.Fatalf("ensureSchemaReady(all) on a fresh DB: %v, want nil (auto-migrate)", err)
	}
	if err := wirenpc.EnsureSchemaCurrent(ctx, dsn); err != nil {
		t.Fatalf("after all-mode preflight the schema should be current: %v", err)
	}

	// Web-only against the now-current DB: clean pass (schema is current).
	if err := ensureSchemaReady(ctx, dsn, false); err != nil {
		t.Fatalf("ensureSchemaReady(web-only) on a current DB: %v, want nil", err)
	}
}
