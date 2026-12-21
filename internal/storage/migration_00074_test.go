//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00074_ProviderConfigIsActive pins migration 00074 (#712):
//   - adds provider_config.is_active (NOT NULL DEFAULT false);
//   - backfills is_active = true on each Tenant's currently effective voice LLM
//     row (component = 'llm', ordered by updated_at DESC, id DESC) while leaving
//     sibling llm rows and all non-llm components is_active = false;
//   - enforces at most one is_active = true row per (tenant_id, component) via
//     the partial unique index;
//   - rolls back cleanly on Down and re-applies on Up.
func TestMigration00074_ProviderConfigIsActive(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 73); err != nil {
		t.Fatalf("migrate up to 00073: %v", err)
	}

	st := storage.New(pool)
	tenantA, err := st.CreateTenant(ctx, "Tenant A")
	if err != nil {
		t.Fatalf("CreateTenant A: %v", err)
	}
	tenantB, err := st.CreateTenant(ctx, "Tenant B")
	if err != nil {
		t.Fatalf("CreateTenant B: %v", err)
	}
	tenantC, err := st.CreateTenant(ctx, "Tenant C")
	if err != nil {
		t.Fatalf("CreateTenant C: %v", err)
	}

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)

	// Insert rows using pre-00074 schema (no is_active column yet).
	insertRow := func(id, tenantID uuid.UUID, comp, prov, model string, updatedAt time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO provider_config
			   (id, tenant_id, component, provider, model, credentials_ciphertext, credentials_last4, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, ''::bytea, 'env', $6, $6)`,
			id, tenantID, comp, prov, model, updatedAt); err != nil {
			t.Fatalf("insert pre-00074 row (%s/%s): %v", comp, prov, err)
		}
	}

	// Tenant A: older groq, newer anthropic, plus tts and chat_llm.
	groqA := uuid.New()
	anthA := uuid.New()
	ttsA := uuid.New()
	chatA := uuid.New()
	insertRow(groqA, tenantA, "llm", "groq", "openai/gpt-oss-120b", t0)
	insertRow(anthA, tenantA, "llm", "anthropic", "claude-haiku-4-5", t1)
	insertRow(ttsA, tenantA, "tts", "elevenlabs", "", t1)
	insertRow(chatA, tenantA, "chat_llm", "anthropic", "claude-sonnet-5-5", t1)

	// Tenant B: two llm rows with identical updated_at — tie-breaks on id DESC.
	lowB := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	highB := uuid.MustParse("ffffffff-0000-0000-0000-000000000001")
	insertRow(lowB, tenantB, "llm", "groq", "", t0)
	insertRow(highB, tenantB, "llm", "anthropic", "", t0)

	// Tenant C: only tts, no llm rows.
	ttsC := uuid.New()
	insertRow(ttsC, tenantC, "tts", "elevenlabs", "", t0)

	if _, err := provider.UpTo(ctx, 74); err != nil {
		t.Fatalf("migrate up to 00074: %v", err)
	}

	// Verify backfill results via Store.
	gotA, err := st.GetProviderConfigByComponent(ctx, tenantA, storage.ComponentLLM)
	if err != nil || gotA.ID != anthA || !gotA.IsActive {
		t.Fatalf("Tenant A active llm = (%+v, %v), want anthropic %s with IsActive=true", gotA, err, anthA)
	}
	groqRowA, err := st.GetProviderConfig(ctx, groqA)
	if err != nil || groqRowA.IsActive {
		t.Errorf("Tenant A groq row = (%+v, %v), want IsActive=false", groqRowA, err)
	}
	for _, id := range []uuid.UUID{ttsA, chatA, ttsC} {
		row, err := st.GetProviderConfig(ctx, id)
		if err != nil || row.IsActive {
			t.Errorf("non-llm row %s = (IsActive=%v, err=%v), want IsActive=false", id, row.IsActive, err)
		}
	}

	gotB, err := st.GetProviderConfigByComponent(ctx, tenantB, storage.ComponentLLM)
	if err != nil || gotB.ID != highB || !gotB.IsActive {
		t.Fatalf("Tenant B active llm = (%+v, %v), want higher id %s with IsActive=true", gotB, err, highB)
	}
	lowRowB, err := st.GetProviderConfig(ctx, lowB)
	if err != nil || lowRowB.IsActive {
		t.Errorf("Tenant B lower id row = (%+v, %v), want IsActive=false", lowRowB, err)
	}

	if _, err := st.GetProviderConfigByComponent(ctx, tenantC, storage.ComponentLLM); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Tenant C llm = %v, want ErrNotFound", err)
	}
	if gotTTS, err := st.GetProviderConfigByComponent(ctx, tenantC, storage.ComponentTTS); err != nil || gotTTS.ID != ttsC {
		t.Errorf("Tenant C tts = (%+v, %v), want %s (non-llm fallback)", gotTTS, err, ttsC)
	}

	// Partial unique index must reject a second is_active = true llm row for the same tenant.
	if _, err := pool.Exec(ctx, `UPDATE provider_config SET is_active = true WHERE id = $1`, groqA); err == nil {
		t.Fatal("partial unique index allowed two is_active=true llm rows for Tenant A")
	}

	// Multiple is_active = false llm rows for the same tenant are allowed.
	if _, err := st.CreateProviderConfig(ctx, storage.NewProviderConfig{
		TenantID: tenantA, Component: storage.ComponentLLM, Provider: "gemini",
		CredentialsCiphertext: []byte{}, CredentialsLast4: storage.KeylessLast4,
	}); err != nil {
		t.Fatalf("insert second inactive llm row: %v", err)
	}

	// Down migration drops index + column cleanly, and re-Up succeeds.
	if _, err := provider.DownTo(ctx, 73); err != nil {
		t.Fatalf("migrate down to 00073: %v", err)
	}
	if _, err := provider.UpTo(ctx, 74); err != nil {
		t.Fatalf("re-migrate up to 00074: %v", err)
	}
}
