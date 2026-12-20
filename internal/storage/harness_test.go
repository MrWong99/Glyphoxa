//go:build integration

// These tests stand up a real Postgres (via internal/pgtest) and are
// tag-isolated behind `integration` so the default `go test ./...` stays
// Docker-free and fast (ADR-0021 / ADR-0033). Run them with
// `go test -tags=integration`.

package storage_test

import (
	"database/sql"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Cleanup()
	os.Exit(code)
}

// startPostgres returns a DSN to a fresh, isolated, already-migrated Postgres
// database cloned from the package's template database. Use startEmptyPostgres
// for tests that exercise migrations from an empty schema.
func startPostgres(t *testing.T) string {
	t.Helper()
	return pgtest.MigratedDB(t)
}

// startEmptyPostgres returns a DSN to a fresh, empty, isolated Postgres
// database for migration up/down and schema-preflight tests.
func startEmptyPostgres(t *testing.T) string {
	t.Helper()
	return pgtest.FreshDB(t)
}

// openSQL opens a database/sql handle on the pgx driver (for goose).
func openSQL(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	return pgtest.OpenSQL(t, dsn)
}

// openPool opens a pgx pool (for the Store).
func openPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	return pgtest.OpenPool(t, dsn)
}
