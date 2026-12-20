//go:build integration

package storage_test

import (
	"context"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigrateUp_DatabaseAheadOfBinary is the rollback guarantee of ADR-0031:
// a binary started on a database a LATER release migrated must still boot.
// `all` Mode runs MigrateUp at startup and web/voice Modes run EnsureCurrent;
// both must treat a version table that holds a version higher than every
// embedded migration as "nothing to do", not as an error.
//
// The later release is simulated by recording a version this binary does not
// embed, which is exactly what the previous image sees after a rollback: the
// row of a migration it has no file for.
func TestMigrateUp_DatabaseAheadOfBinary(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	ctx := context.Background()

	if err := storage.MigrateUp(ctx, db); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	head, err := storage.Version(ctx, db)
	if err != nil {
		t.Fatalf("version after up: %v", err)
	}

	// Far above anything the repository will number, so the test keeps meaning
	// "ahead" as migrations are added.
	const later = int64(999001)
	if head >= later {
		t.Fatalf("embedded head %d is not below %d", head, later)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, true)`, later); err != nil {
		t.Fatalf("record a later release's migration: %v", err)
	}
	t.Cleanup(func() {
		// Only matters on a shared GLYPHOXA_TEST_DSN database.
		_, _ = db.ExecContext(context.Background(), `DELETE FROM goose_db_version WHERE version_id = $1`, later)
	})
	if v, err := storage.Version(ctx, db); err != nil || v != later {
		t.Fatalf("version = %d, err %v; want %d (the database is not ahead, so the test would prove nothing)", v, err, later)
	}

	if err := storage.MigrateUp(ctx, db); err != nil {
		t.Errorf("MigrateUp on a database ahead of the binary: %v, want nil", err)
	}
	if err := storage.EnsureCurrent(ctx, db); err != nil {
		t.Errorf("EnsureCurrent on a database ahead of the binary: %v, want nil", err)
	}

	// Nothing was applied or reverted on the way: every embedded migration is
	// still applied and the later release's row is still there.
	statuses, err := storage.Status(ctx, db)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, s := range statuses {
		if !s.Applied {
			t.Errorf("migration %d (%s) is no longer applied", s.Version, s.Source)
		}
	}
	if v, err := storage.Version(ctx, db); err != nil || v != later {
		t.Errorf("version after MigrateUp = %d, err %v; want %d untouched", v, err, later)
	}
}
