//go:build integration

package storage_test

import (
	"context"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00069_PlanningVoiceLLM pins the one schema change of the
// Planning Call (ADR-0074): 00069 makes 'planning_voice_llm' a storable
// Component, its Down removes exactly the rows of that Component (the enum
// value stays, Postgres cannot drop one), and a second Up over the leftover
// value is a no-op that leaves the choice storable again.
func TestMigration00069_PlanningVoiceLLM(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 68); err != nil {
		t.Fatalf("migrate up to 00068: %v", err)
	}
	tenantID, err := st.CreateTenant(ctx, "Seeded Co")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	// Raw SQL against the 00068/00069 schema: current Store methods reference
	// columns added by later migrations (e.g. provider_config.is_active in 00074).
	insertRow := func(component, prov, model string) error {
		_, err := pool.Exec(ctx,
			`INSERT INTO provider_config
			   (tenant_id, component, provider, model, credentials_ciphertext, credentials_last4)
			 VALUES ($1, $2, $3, $4, ''::bytea, 'env')`,
			tenantID, component, prov, model)
		return err
	}
	if err := insertRow("chat_llm", "anthropic", ""); err != nil {
		t.Fatalf("seed chat row: %v", err)
	}
	// Before 00069 the Component does not exist: this is the migration's job.
	if err := insertRow("planning_voice_llm", "groq", ""); err == nil {
		t.Fatal("inserting planning_voice_llm succeeded on a schema without 00069")
	}

	if _, err := provider.UpTo(ctx, 69); err != nil {
		t.Fatalf("apply 00069: %v", err)
	}
	if err := insertRow("planning_voice_llm", "groq", ""); err != nil {
		t.Fatalf("insert planning_voice_llm after 00069: %v", err)
	}

	if _, err := provider.DownTo(ctx, 68); err != nil {
		t.Fatalf("roll 00069 back: %v", err)
	}
	rows, err := pool.Query(ctx, `SELECT component FROM provider_config WHERE tenant_id = $1`, tenantID)
	if err != nil {
		t.Fatalf("query provider_config after down: %v", err)
	}
	defer rows.Close()
	var comps []storage.Component
	for rows.Next() {
		var c storage.Component
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scan component: %v", err)
		}
		comps = append(comps, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate components: %v", err)
	}
	if len(comps) != 1 || comps[0] != storage.ComponentChatLLM {
		t.Errorf("components after down = %+v, want only [chat_llm]", comps)
	}

	if _, err := provider.UpTo(ctx, 69); err != nil {
		t.Fatalf("re-apply 00069 over the leftover enum value: %v", err)
	}
	if err := insertRow("planning_voice_llm", "anthropic", "claude-haiku-5-5"); err != nil {
		t.Fatalf("insert planning_voice_llm after the second up: %v", err)
	}
}
