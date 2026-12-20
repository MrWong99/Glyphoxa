//go:build integration

package pgtest

import (
	"context"
	"os"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestMain(m *testing.M) {
	code := m.Run()
	Cleanup()
	os.Exit(code)
}

func TestFreshAndMigratedDBIsolation(t *testing.T) {
	ctx := context.Background()

	// FreshDB starts unmigrated.
	freshDSN := FreshDB(t)
	freshDB := OpenSQL(t, freshDSN)
	if err := storage.EnsureCurrent(ctx, freshDB); err == nil {
		t.Fatal("EnsureCurrent on FreshDB returned nil, want stale-schema error")
	}

	// MigratedDB is already at head and isolated per call.
	poolA := MigratedPool(t)
	poolB := MigratedPool(t)

	if _, err := poolA.Exec(ctx, `INSERT INTO tenant (name) VALUES ('Tenant A')`); err != nil {
		t.Fatalf("insert into poolA: %v", err)
	}
	var countB int
	if err := poolB.QueryRow(ctx, `SELECT count(*) FROM tenant`).Scan(&countB); err != nil {
		t.Fatalf("count in poolB: %v", err)
	}
	if countB != 0 {
		t.Fatalf("poolB saw %d tenants inserted into poolA; databases are not isolated", countB)
	}
}
