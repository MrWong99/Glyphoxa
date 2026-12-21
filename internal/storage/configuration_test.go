//go:build integration

package storage_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestUpsertProviderConfigsInsertThenReplace asserts the (tenant, component,
// provider) upsert: a first save inserts, a second save with the same key
// replaces the credential + last4 + model in place (no duplicate row), and the
// updated_at advances — the Configuration "Replace" flow at the storage layer.
func TestUpsertProviderConfigsInsertThenReplace(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	first, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID:              tenantID,
		Component:             storage.ComponentLLM,
		Provider:              "groq",
		Model:                 "llama-3.3-70b-versatile",
		CredentialsCiphertext: []byte{0x01, 0xAA},
		CredentialsLast4:      "aaaa",
	}})
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if len(first) != 1 || first[0].CredentialsLast4 != "aaaa" {
		t.Fatalf("first upsert = %+v, want one row last4=aaaa", first)
	}

	second, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID:              tenantID,
		Component:             storage.ComponentLLM,
		Provider:              "groq",
		Model:                 "llama-3.1-8b-instant",
		CredentialsCiphertext: []byte{0x02, 0xBB},
		CredentialsLast4:      "bbbb",
	}})
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if second[0].ID != first[0].ID {
		t.Errorf("replace created a new row (id %s != %s); want in-place upsert", second[0].ID, first[0].ID)
	}
	if second[0].CredentialsLast4 != "bbbb" || second[0].Model != "llama-3.1-8b-instant" {
		t.Errorf("replace did not update last4/model: %+v", second[0])
	}
	if !second[0].UpdatedAt.After(first[0].UpdatedAt) {
		t.Errorf("updated_at did not advance on replace: %v !> %v", second[0].UpdatedAt, first[0].UpdatedAt)
	}

	// Exactly one row for (tenant, llm, groq) — the replace did not duplicate.
	all, err := st.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	groqRows := 0
	for _, c := range all {
		if c.Component == storage.ComponentLLM && c.Provider == "groq" {
			groqRows++
		}
	}
	if groqRows != 1 {
		t.Fatalf("groq rows = %d, want 1 (upsert must not duplicate)", groqRows)
	}
}

// TestUpsertProviderConfigsBatchAtomic asserts the ElevenLabs case: one save
// upserts the stt + tts rows together so a per-Component read resolves the same
// key for both (ADR-0004 shared key).
func TestUpsertProviderConfigsBatchAtomic(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	sealed := []byte{0x01, 0xDE, 0xAD}
	rows, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{
		{TenantID: tenantID, Component: storage.ComponentTTS, Provider: "elevenlabs", CredentialsCiphertext: sealed, CredentialsLast4: "9zZ8"},
		{TenantID: tenantID, Component: storage.ComponentSTT, Provider: "elevenlabs", CredentialsCiphertext: sealed, CredentialsLast4: "9zZ8"},
	})
	if err != nil {
		t.Fatalf("batch upsert: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}

	for _, comp := range []storage.Component{storage.ComponentTTS, storage.ComponentSTT} {
		got, err := st.GetProviderConfigByComponent(ctx, tenantID, comp)
		if err != nil {
			t.Fatalf("get by component %s: %v", comp, err)
		}
		if got.Provider != "elevenlabs" || got.CredentialsLast4 != "9zZ8" {
			t.Errorf("component %s resolved to %+v, want elevenlabs/9zZ8", comp, got)
		}
	}
}

// TestGetProviderConfigByComponentNotFound asserts the empty case maps to
// ErrNotFound (the RPC layer renders that slot as key-needed).
func TestGetProviderConfigByComponentNotFound(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	st := storage.New(pool)
	if _, err := st.GetProviderConfigByComponent(context.Background(), tenantID, storage.ComponentEmbeddings); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

// TestDeploymentConfigTokenAndChannels asserts the deployment_config upserts are
// column-isolated: saving the Bot token leaves the IDs untouched and vice versa,
// so the screen's separate Save buttons never clobber each other.
func TestDeploymentConfigTokenAndChannels(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	// No row yet → ErrNotFound.
	if _, err := st.GetDeploymentConfig(ctx, tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("get empty: got %v, want ErrNotFound", err)
	}

	// Save the IDs first.
	if _, err := st.SaveDiscordChannels(ctx, tenantID, "472093001100", "472093774421"); err != nil {
		t.Fatalf("save channels: %v", err)
	}
	// Then the token — must not wipe the IDs.
	tokRow, err := st.SaveDiscordBotToken(ctx, tenantID, []byte{0x01, 0x99}, "tok9")
	if err != nil {
		t.Fatalf("save token: %v", err)
	}
	if tokRow.GuildID != "472093001100" || tokRow.VoiceChannelID != "472093774421" {
		t.Errorf("token save clobbered IDs: %+v", tokRow)
	}
	if tokRow.DiscordBotTokenLast4 != "tok9" {
		t.Errorf("token last4 = %q, want tok9", tokRow.DiscordBotTokenLast4)
	}

	// Re-saving the IDs must not wipe the token.
	idRow, err := st.SaveDiscordChannels(ctx, tenantID, "999", "888")
	if err != nil {
		t.Fatalf("re-save channels: %v", err)
	}
	if idRow.DiscordBotTokenLast4 != "tok9" {
		t.Errorf("channels save clobbered token: last4 = %q, want tok9", idRow.DiscordBotTokenLast4)
	}
	if idRow.GuildID != "999" || idRow.VoiceChannelID != "888" {
		t.Errorf("channels not updated: %+v", idRow)
	}
}

// TestListDeploymentConfigs asserts the per-tenant client registry's boot seed
// read (#489, ADR-0010): an empty table yields no rows (not an error), a single
// saved config is returned, and every tenant's row appears — oldest-updated
// first — so EnsureAll can stand up one standing client per distinct Bot token.
func TestListDeploymentConfigs(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	// Empty → no rows, no error.
	got, err := st.ListDeploymentConfigs(ctx)
	if err != nil {
		t.Fatalf("list on empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("list on empty = %d rows, want 0", len(got))
	}

	// One tenant's config.
	if _, err := st.SaveDiscordChannels(ctx, tenantID, "472093001100", "472093774421"); err != nil {
		t.Fatalf("save channels: %v", err)
	}
	if _, err := st.SaveDiscordBotToken(ctx, tenantID, []byte{0x01, 0x99}, "tok1"); err != nil {
		t.Fatalf("save token: %v", err)
	}
	got, err = st.ListDeploymentConfigs(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 || got[0].TenantID != tenantID || got[0].GuildID != "472093001100" || got[0].DiscordBotTokenLast4 != "tok1" {
		t.Fatalf("list = %+v, want the saved single-tenant config", got)
	}

	// A second tenant's row must also appear, ordered oldest-updated first.
	var tenant2 uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name) VALUES ('Beta TTRPG') RETURNING id`).Scan(&tenant2); err != nil {
		t.Fatalf("insert tenant2: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO deployment_config (tenant_id, guild_id, voice_channel_id, updated_at)
		 VALUES ($1, '888888888888', '777777777777', now() + interval '1 second')`,
		tenant2); err != nil {
		t.Fatalf("insert tenant2 deployment_config: %v", err)
	}
	got, err = st.ListDeploymentConfigs(ctx)
	if err != nil {
		t.Fatalf("list after second tenant: %v", err)
	}
	if len(got) != 2 || got[0].TenantID != tenantID || got[1].TenantID != tenant2 {
		t.Errorf("list = %+v, want both tenants oldest-first", got)
	}
}

// TestDeploymentConfigCascade asserts the tenant FK cascade so a deleted tenant
// takes its deployment_config with it (no orphan secret rows).
func TestDeploymentConfigCascade(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	if _, err := st.SaveDiscordBotToken(ctx, tenantID, []byte{0x01}, "x"); err != nil {
		t.Fatalf("save token: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM tenant WHERE id = $1`, tenantID); err != nil {
		t.Fatalf("delete tenant: %v", err)
	}
	if _, err := st.GetDeploymentConfig(ctx, tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("deployment_config survived tenant delete: %v", err)
	}
}

// TestProviderConfig_ExplicitIsActive exercises the #712 storage contract
// against real Postgres: inactive LLM rows never satisfy
// GetProviderConfigByComponent(ComponentLLM), replacing a key preserves
// is_active, UpdateProviderConfigSelection switches is_active without touching
// credentials, InsertKeylessProviderConfig activates on conflict without
// overwriting a saved key, DeleteTenantLLMConfigs promotes only when an active
// row is deleted, and concurrent activations serialize cleanly.
func TestProviderConfig_ExplicitIsActive(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	// 1. Saving an inactive LLM row does not make it active.
	saved, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "anthropic",
		Model: "claude-haiku-4-5", CredentialsCiphertext: []byte{0xAA}, CredentialsLast4: "1111",
	}})
	if err != nil {
		t.Fatalf("upsert inactive anthropic: %v", err)
	}
	if saved[0].IsActive {
		t.Fatal("new non-active upsert returned IsActive=true")
	}
	if _, err := st.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentLLM); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetProviderConfigByComponent with only inactive row = %v, want ErrNotFound", err)
	}

	// 2. ActivateIfNone activates when no llm row is active yet.
	gem, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "gemini",
		Model: "gemini-3.5-flash-lite", CredentialsCiphertext: []byte{0xBB}, CredentialsLast4: "2222",
		ActivateIfNone: true,
	}})
	if err != nil {
		t.Fatalf("upsert gemini ActivateIfNone: %v", err)
	}
	if !gem[0].IsActive {
		t.Fatal("ActivateIfNone with no active row did not activate gemini")
	}
	active, err := st.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentLLM)
	if err != nil || active.Provider != "gemini" || !active.IsActive {
		t.Fatalf("active llm = (%+v, %v), want gemini", active, err)
	}

	// 3. Replacing a key on inactive anthropic (even with ActivateIfNone=true)
	//    never steals is_active from gemini; replacing gemini keeps it active.
	anth2, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "anthropic",
		Model: "claude-haiku-5-5", CredentialsCiphertext: []byte{0xCC}, CredentialsLast4: "3333",
		ActivateIfNone: true,
	}})
	if err != nil {
		t.Fatalf("replace inactive anthropic: %v", err)
	}
	if anth2[0].IsActive {
		t.Fatal("replacing inactive anthropic with ActivateIfNone stole is_active")
	}
	gem2, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "gemini",
		Model: "gemini-3.5-flash-lite", CredentialsCiphertext: []byte{0xDD}, CredentialsLast4: "4444",
	}})
	if err != nil {
		t.Fatalf("replace active gemini: %v", err)
	}
	if !gem2[0].IsActive {
		t.Fatal("replacing active gemini cleared is_active")
	}

	// 4. UpdateProviderConfigSelection updates model on inactive without activating,
	//    then explicitly activates anthropic without touching its sealed ciphertext.
	sel, err := st.UpdateProviderConfigSelection(ctx, tenantID, []storage.Component{storage.ComponentLLM}, "anthropic", "claude-opus-5-5", true, false)
	if err != nil {
		t.Fatalf("model-only update on inactive: %v", err)
	}
	if sel[0].IsActive || sel[0].Model != "claude-opus-5-5" || !bytes.Equal(sel[0].CredentialsCiphertext, []byte{0xCC}) {
		t.Fatalf("model-only update = %+v, want inactive with updated model and kept ciphertext", sel[0])
	}
	sel, err = st.UpdateProviderConfigSelection(ctx, tenantID, []storage.Component{storage.ComponentLLM}, "anthropic", "", false, true)
	if err != nil {
		t.Fatalf("explicit activate anthropic: %v", err)
	}
	if !sel[0].IsActive || sel[0].Model != "claude-opus-5-5" || !bytes.Equal(sel[0].CredentialsCiphertext, []byte{0xCC}) {
		t.Fatalf("explicit activate = %+v, want active with kept model and ciphertext", sel[0])
	}
	active, err = st.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentLLM)
	if err != nil || active.Provider != "anthropic" {
		t.Fatalf("active llm after switch = (%+v, %v), want anthropic", active, err)
	}

	// 5. InsertKeylessProviderConfig with IsActive=true activates a new slot,
	//    and on conflict activates an existing keyed slot without clobbering its key.
	groq, inserted, err := st.InsertKeylessProviderConfig(ctx, storage.NewProviderConfig{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "groq",
		Model: "openai/gpt-oss-120b", IsActive: true,
	})
	if err != nil || !inserted || !groq.IsActive || groq.CredentialsLast4 != storage.KeylessLast4 {
		t.Fatalf("insert keyless groq = (%+v, inserted=%v, err=%v)", groq, inserted, err)
	}
	gemConflict, inserted, err := st.InsertKeylessProviderConfig(ctx, storage.NewProviderConfig{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "gemini",
		Model: "should-not-overwrite", IsActive: true,
	})
	if err != nil || inserted || !gemConflict.IsActive || gemConflict.CredentialsLast4 != "4444" || !bytes.Equal(gemConflict.CredentialsCiphertext, []byte{0xDD}) {
		t.Fatalf("keyless conflict on keyed gemini = (%+v, inserted=%v, err=%v), want activated with key untouched", gemConflict, inserted, err)
	}

	// 6. Deleting an inactive row (groq) keeps gemini active; deleting the active
	//    row (gemini) promotes the remaining row (anthropic) to active.
	if n, err := st.DeleteTenantLLMConfigs(ctx, tenantID, []string{"groq"}); err != nil || n != 1 {
		t.Fatalf("delete inactive groq = (%d, %v)", n, err)
	}
	if active, err := st.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentLLM); err != nil || active.Provider != "gemini" {
		t.Fatalf("after deleting inactive groq, active = (%+v, %v), want gemini", active, err)
	}
	if n, err := st.DeleteTenantLLMConfigs(ctx, tenantID, []string{"gemini"}); err != nil || n != 1 {
		t.Fatalf("delete active gemini = (%d, %v)", n, err)
	}
	if active, err := st.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentLLM); err != nil || active.Provider != "anthropic" || !active.IsActive {
		t.Fatalf("after deleting active gemini, active = (%+v, %v), want anthropic promoted", active, err)
	}

	// 7. Concurrent activations serialize cleanly without partial-unique-index violations.
	if _, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "groq",
		CredentialsCiphertext: []byte{0xEE}, CredentialsLast4: "5555",
	}}); err != nil {
		t.Fatalf("re-add groq: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 12 {
		wg.Add(1)
		prov := "groq"
		if i%2 == 0 {
			prov = "anthropic"
		}
		go func(p string) {
			defer wg.Done()
			_, err := st.UpdateProviderConfigSelection(ctx, tenantID, []storage.Component{storage.ComponentLLM}, p, "", false, true)
			if err != nil {
				errs <- err
			}
		}(prov)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent activation failed: %v", err)
	}
	all, err := st.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		t.Fatalf("list after concurrent activations: %v", err)
	}
	activeCount := 0
	for _, c := range all {
		if c.Component == storage.ComponentLLM && c.IsActive {
			activeCount++
		}
	}
	if activeCount != 1 {
		t.Fatalf("active llm rows after concurrent activations = %d, want 1", activeCount)
	}
}
