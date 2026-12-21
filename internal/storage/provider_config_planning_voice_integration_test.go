//go:build integration

package storage_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// componentRows returns the Tenant's Provider Configs of one Component.
func componentRows(t *testing.T, st *storage.Store, tenantID uuid.UUID, component storage.Component) []storage.ProviderConfig {
	t.Helper()
	all, err := st.ListProviderConfigs(context.Background(), tenantID)
	if err != nil {
		t.Fatalf("ListProviderConfigs: %v", err)
	}
	var out []storage.ProviderConfig
	for _, pc := range all {
		if pc.Component == component {
			out = append(out, pc)
		}
	}
	return out
}

// planningVoiceRows returns the Tenant's planning_voice_llm Provider Configs.
func planningVoiceRows(t *testing.T, st *storage.Store, tenantID uuid.UUID) []storage.ProviderConfig {
	t.Helper()
	return componentRows(t, st, tenantID, storage.ComponentPlanningVoiceLLM)
}

// A Planning Voice Model choice is one row that stores no key (ADR-0074): the
// key resolution reads KeylessLast4 as "use another key". A second save on the
// same provider changes the model of that row, and a row of this Component
// that somehow holds a credential loses it on the next save.
func TestSavePlanningVoiceLLMChoice_IsAlwaysKeyless(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	first, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, "anthropic", "")
	if err != nil {
		t.Fatalf("SavePlanningVoiceLLMChoice: %v", err)
	}
	if first.TenantID != tenantID || first.Component != storage.ComponentPlanningVoiceLLM || first.Provider != "anthropic" || first.Model != "" {
		t.Errorf("row = %+v, want planning_voice_llm/anthropic with no model", first)
	}
	if first.CredentialsLast4 != storage.KeylessLast4 || len(first.CredentialsCiphertext) != 0 {
		t.Errorf("row stores a credential: last4=%q ciphertext=%x", first.CredentialsLast4, first.CredentialsCiphertext)
	}

	second, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, "anthropic", "claude-haiku-5-5")
	if err != nil {
		t.Fatalf("model save: %v", err)
	}
	if second.ID != first.ID {
		t.Errorf("a model save created a new row (%s), want the same row (%s)", second.ID, first.ID)
	}
	if second.Model != "claude-haiku-5-5" || second.CredentialsLast4 != storage.KeylessLast4 {
		t.Errorf("after the model save: %+v, want the model set and the row still keyless", second)
	}

	// Nothing writes a key onto this Component. Should a row ever carry one,
	// the save puts it back to keyless instead of keeping it out of sight.
	if _, err := pool.Exec(ctx,
		`UPDATE provider_config SET credentials_ciphertext = '\x01'::bytea, credentials_last4 = 'abcd' WHERE id = $1`,
		first.ID); err != nil {
		t.Fatalf("plant a credential: %v", err)
	}
	third, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, "anthropic", "")
	if err != nil {
		t.Fatalf("save over a planted credential: %v", err)
	}
	if third.ID != first.ID || third.Model != "" || third.CredentialsLast4 != storage.KeylessLast4 || len(third.CredentialsCiphertext) != 0 {
		t.Errorf("after the save: %+v, want the same row, model cleared, keyless", third)
	}

	rows := planningVoiceRows(t, st, tenantID)
	if len(rows) != 1 {
		t.Fatalf("planning-voice rows = %d, want 1", len(rows))
	}
	// The single-row read agrees with the listed one.
	got, err := st.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentPlanningVoiceLLM)
	if err != nil || got.ID != first.ID {
		t.Errorf("GetProviderConfigByComponent = %+v, err %v; want row %s", got, err, first.ID)
	}
}

// Switching provider replaces the choice: exactly one planning_voice_llm row
// is left. The Planning chat's row, the voice LLM's row and another Tenant's
// choice are not this choice's to touch.
func TestSavePlanningVoiceLLMChoice_SwitchingProviderLeavesOneRow(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	otherTenant, err := st.CreateTenant(ctx, "Other table")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	if _, err := st.SavePlanningVoiceLLMChoice(ctx, otherTenant, "groq", "openai/gpt-oss-20b"); err != nil {
		t.Fatalf("other tenant's choice: %v", err)
	}
	if _, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{{
		TenantID: tenantID, Component: storage.ComponentLLM, Provider: "groq",
		CredentialsCiphertext: []byte{0x01}, CredentialsLast4: "voic", IsActive: true,
	}}); err != nil {
		t.Fatalf("seed llm row: %v", err)
	}
	chatCiphertext := []byte{0xCA, 0xFE}
	chat, err := st.SaveChatLLMChoice(ctx, storage.ChatLLMChoice{
		TenantID: tenantID, Provider: "anthropic", Model: "claude-sonnet-5-5", Ciphertext: chatCiphertext, Last4: "chat",
	})
	if err != nil {
		t.Fatalf("seed chat row: %v", err)
	}

	for i, step := range []struct{ provider, model string }{
		{"groq", ""},
		{"anthropic", "claude-haiku-5-5"},
		// The provider the Planning chat's own row is on: the two rows share
		// (tenant, provider) and differ in Component only.
		{"anthropic", ""},
		{"groq", "openai/gpt-oss-120b"},
	} {
		got, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, step.provider, step.model)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if got.Provider != step.provider || got.Model != step.model {
			t.Errorf("step %d returned %s/%q, want %s/%q", i, got.Provider, got.Model, step.provider, step.model)
		}
		rows := planningVoiceRows(t, st, tenantID)
		if len(rows) != 1 || rows[0].Provider != step.provider || rows[0].Model != step.model {
			t.Fatalf("step %d: planning-voice rows = %+v, want exactly one on %s/%q", i, rows, step.provider, step.model)
		}
		if rows[0].CredentialsLast4 != storage.KeylessLast4 || len(rows[0].CredentialsCiphertext) != 0 {
			t.Errorf("step %d: the row stores a credential: %+v", i, rows[0])
		}
	}

	chatNow := componentRows(t, st, tenantID, storage.ComponentChatLLM)
	if len(chatNow) != 1 || chatNow[0].ID != chat.ID || chatNow[0].Model != "claude-sonnet-5-5" ||
		chatNow[0].CredentialsLast4 != "chat" || !bytes.Equal(chatNow[0].CredentialsCiphertext, chatCiphertext) {
		t.Errorf("the chat_llm row changed: %+v", chatNow)
	}
	voice, err := st.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentLLM)
	if err != nil || voice.CredentialsLast4 != "voic" {
		t.Errorf("the llm row changed: %+v, err %v", voice, err)
	}
	if rows := planningVoiceRows(t, st, otherTenant); len(rows) != 1 || rows[0].Provider != "groq" || rows[0].Model != "openai/gpt-oss-20b" {
		t.Errorf("another tenant's choice changed: %+v", rows)
	}
}

// Delete returns the Tenant to "same as the Planning chat": every
// planning_voice_llm row goes, the call is idempotent, and no other Component
// and no other Tenant loses a row. The reverse holds too: removing the chat
// choice or the voice LLM rows leaves the Planning Voice Model choice alone.
func TestDeletePlanningVoiceLLMConfig(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	otherTenant, err := st.CreateTenant(ctx, "Other table")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	if _, err := st.SavePlanningVoiceLLMChoice(ctx, otherTenant, "anthropic", ""); err != nil {
		t.Fatalf("other tenant's choice: %v", err)
	}
	if _, err := st.UpsertProviderConfigs(ctx, []storage.NewProviderConfig{
		{TenantID: tenantID, Component: storage.ComponentLLM, Provider: "groq", CredentialsCiphertext: []byte{0x01}, CredentialsLast4: "voic"},
		{TenantID: tenantID, Component: storage.ComponentTTS, Provider: "elevenlabs", CredentialsCiphertext: []byte{0x02}, CredentialsLast4: "ttsk"},
	}); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	if _, err := st.SaveChatLLMChoice(ctx, storage.ChatLLMChoice{TenantID: tenantID, Provider: "anthropic", Ciphertext: []byte{0xCC}, Last4: "chat"}); err != nil {
		t.Fatalf("SaveChatLLMChoice: %v", err)
	}
	if _, err := st.SavePlanningVoiceLLMChoice(ctx, tenantID, "anthropic", "claude-haiku-5-5"); err != nil {
		t.Fatalf("SavePlanningVoiceLLMChoice: %v", err)
	}

	// The neighbours' removals do not reach this Component.
	if err := st.DeleteChatLLMConfig(ctx, tenantID); err != nil {
		t.Fatalf("DeleteChatLLMConfig: %v", err)
	}
	if _, err := st.DeleteTenantLLMConfigs(ctx, tenantID, []string{"anthropic"}); err != nil {
		t.Fatalf("DeleteTenantLLMConfigs: %v", err)
	}
	if rows := planningVoiceRows(t, st, tenantID); len(rows) != 1 || rows[0].Model != "claude-haiku-5-5" {
		t.Fatalf("removing the chat choice or a voice LLM slot changed the planning-voice choice: %+v", rows)
	}

	// A second planning-voice row, as a race between two saves could leave behind.
	if _, err := pool.Exec(ctx,
		`INSERT INTO provider_config (tenant_id, component, provider, credentials_ciphertext, credentials_last4)
		 VALUES ($1, 'planning_voice_llm', 'groq', ''::bytea, 'env')`, tenantID); err != nil {
		t.Fatalf("insert second planning-voice row: %v", err)
	}

	for range 2 { // the second call deletes nothing and is still not an error
		if err := st.DeletePlanningVoiceLLMConfig(ctx, tenantID); err != nil {
			t.Fatalf("DeletePlanningVoiceLLMConfig: %v", err)
		}
	}
	if rows := planningVoiceRows(t, st, tenantID); len(rows) != 0 {
		t.Errorf("planning-voice rows left: %+v", rows)
	}

	left := map[string]bool{}
	all, err := st.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		t.Fatalf("ListProviderConfigs: %v", err)
	}
	for _, r := range all {
		left[string(r.Component)+"/"+r.Provider] = true
	}
	for _, want := range []string{"llm/groq", "tts/elevenlabs"} {
		if !left[want] {
			t.Errorf("row %s is gone, want it kept", want)
		}
	}
	if len(all) != 2 {
		t.Errorf("rows left = %v, want exactly llm/groq and tts/elevenlabs", left)
	}
	if rows := planningVoiceRows(t, st, otherTenant); len(rows) != 1 {
		t.Errorf("another tenant's choice was removed: %+v", rows)
	}
}
