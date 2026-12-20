//go:build integration

// These tests stand up a real Postgres (via internal/pgtest) and are
// tag-isolated behind `integration` so a plain `go test ./...` stays
// Docker-free (ADR-0021 / ADR-0033). Run with `go test -tags=integration ./internal/bundle/...`.
package bundle_test

import (
	"crypto/rand"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/pgtest"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Cleanup()
	os.Exit(code)
}

// migratedPool returns a migrated pgx pool against a fresh, isolated Postgres
// database via internal/pgtest.
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return pgtest.MigratedPool(t)
}

// testCipher builds a random-key AES-GCM cipher for the seed's sealed placeholders.
func testCipher(t *testing.T) *crypto.Cipher {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	c, err := crypto.New(key)
	if err != nil {
		t.Fatalf("crypto.New: %v", err)
	}
	return c
}
