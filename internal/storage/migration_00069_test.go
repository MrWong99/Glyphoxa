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
	if _, err := st.SaveChatLLMChoice(ctx, storage.ChatLLMChoice{TenantID: tenantID, Provider: "anthropic"}); err != nil {
		t.Fatalf("seed chat row: %v", err)
	}
	// Before 00069 the Component does not exist: this is the migration's job.
	if _, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, "groq", ""); err == nil {
		t.Fatal("SavePlanningVoiceLLMChoice succeeded on a schema without 00069")
	}

	if _, err := provider.UpTo(ctx, 69); err != nil {
		t.Fatalf("apply 00069: %v", err)
	}
	if _, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, "groq", ""); err != nil {
		t.Fatalf("SavePlanningVoiceLLMChoice after 00069: %v", err)
	}

	if _, err := provider.DownTo(ctx, 68); err != nil {
		t.Fatalf("roll 00069 back: %v", err)
	}
	rows, err := st.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		t.Fatalf("ListProviderConfigs after down: %v", err)
	}
	if len(rows) != 1 || rows[0].Component != storage.ComponentChatLLM {
		t.Errorf("rows after down = %+v, want only the chat_llm row", rows)
	}

	if _, err := provider.UpTo(ctx, 69); err != nil {
		t.Fatalf("re-apply 00069 over the leftover enum value: %v", err)
	}
	if _, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, "anthropic", "claude-haiku-5-5"); err != nil {
		t.Fatalf("SavePlanningVoiceLLMChoice after the second up: %v", err)
	}
}
