package rpc_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
)

// fakeProviderStore is an in-memory providerStore: it mimics the (tenant,
// component, provider) upsert and the column-isolated deployment_config saves so
// the handler can be unit-tested keyless.
type fakeProviderStore struct {
	configs     map[string]storage.ProviderConfig // key: component|provider
	dep         *storage.DeploymentConfig
	tick        int
	caps        storage.SpendCaps // per-Tenant spend caps (#130)
	capsSet     bool
	channelsErr error // scripted SaveDiscordChannels failure (#483 guild collision)

	// channelsCalls counts SaveDiscordChannels invocations so #504 tests assert
	// a failed guild-admin proof never reaches the binding write.
	channelsCalls int

	// chatSaves / chatDeletes record the Planning chat model choice writes, so a
	// test can assert a refused save reached neither and what a save carried.
	chatSaves   []storage.ChatLLMChoice
	chatDeletes int

	// planningVoiceSaves / planningVoiceDeletes count the Planning Voice Model
	// choice writes (ADR-0074), for the same assertions.
	planningVoiceSaves   int
	planningVoiceDeletes int

	// beforeInsert runs inside InsertKeylessProviderConfig before it looks for
	// an existing row: a test uses it to land a concurrent key save there.
	beforeInsert func()

	auditEvents []storage.AuditEvent
	auditFilter storage.AuditFilter
	auditCalls  int
	auditErr    error
}

func newFakeProviderStore() *fakeProviderStore {
	return &fakeProviderStore{configs: map[string]storage.ProviderConfig{}}
}

// now returns a strictly-increasing timestamp so updated_at advances on replace.
func (f *fakeProviderStore) now() time.Time {
	f.tick++
	return time.Date(2026, 6, 25, 12, 0, f.tick, 0, time.UTC)
}

func (f *fakeProviderStore) ListProviderConfigs(_ context.Context, _ uuid.UUID) ([]storage.ProviderConfig, error) {
	out := make([]storage.ProviderConfig, 0, len(f.configs))
	for _, c := range f.configs {
		out = append(out, c)
	}
	return out, nil
}

// GetProviderConfigByComponent mirrors the real query: for ComponentLLM, only
// the explicitly active row (is_active = true, #712); for every other
// Component, the most recently updated row.
func (f *fakeProviderStore) GetProviderConfigByComponent(_ context.Context, _ uuid.UUID, component storage.Component) (storage.ProviderConfig, error) {
	var (
		latest storage.ProviderConfig
		found  bool
	)
	for _, c := range f.configs {
		if c.Component != component {
			continue
		}
		if component == storage.ComponentLLM && !c.IsActive {
			continue
		}
		if !found || (c.IsActive && !latest.IsActive) || (c.IsActive == latest.IsActive && c.UpdatedAt.After(latest.UpdatedAt)) {
			latest, found = c, true
		}
	}
	if found {
		return latest, nil
	}
	return storage.ProviderConfig{}, storage.ErrNotFound
}

func (f *fakeProviderStore) clearActive(component storage.Component, exceptProvider string) {
	for k, c := range f.configs {
		if c.Component == component && c.IsActive && c.Provider != exceptProvider {
			c.IsActive = false
			f.configs[k] = c
		}
	}
}

func (f *fakeProviderStore) hasActive(component storage.Component) bool {
	for _, c := range f.configs {
		if c.Component == component && c.IsActive {
			return true
		}
	}
	return false
}

func (f *fakeProviderStore) UpsertProviderConfigs(_ context.Context, configs []storage.NewProviderConfig) ([]storage.ProviderConfig, error) {
	out := make([]storage.ProviderConfig, 0, len(configs))
	for _, n := range configs {
		activate := n.IsActive || (n.ActivateIfNone && !f.hasActive(n.Component))
		if activate {
			f.clearActive(n.Component, n.Provider)
		}
		key := string(n.Component) + "|" + n.Provider
		row, ok := f.configs[key]
		if !ok {
			row = storage.ProviderConfig{ID: uuid.New(), TenantID: n.TenantID, Component: n.Component, Provider: n.Provider, CreatedAt: f.now()}
		}
		row.Model = n.Model
		row.CredentialsCiphertext = n.CredentialsCiphertext
		row.CredentialsLast4 = n.CredentialsLast4
		if activate {
			row.IsActive = true
		}
		row.UpdatedAt = f.now()
		f.configs[key] = row
		out = append(out, row)
	}
	return out, nil
}

func (f *fakeProviderStore) UpdateProviderConfigSelection(_ context.Context, _ uuid.UUID, components []storage.Component, provider, model string, setModel, activate bool) ([]storage.ProviderConfig, error) {
	for _, comp := range components {
		if _, ok := f.configs[string(comp)+"|"+provider]; !ok {
			return nil, storage.ErrNotFound
		}
	}
	out := make([]storage.ProviderConfig, 0, len(components))
	for _, comp := range components {
		if activate {
			f.clearActive(comp, provider)
		}
		key := string(comp) + "|" + provider
		row := f.configs[key]
		if setModel {
			row.Model = model
		}
		if activate {
			row.IsActive = true
		}
		row.UpdatedAt = f.now()
		f.configs[key] = row
		out = append(out, row)
	}
	return out, nil
}

// SaveChatLLMChoice mirrors the real writer (storage.SaveChatLLMChoice): the
// Tenant's chat rows on any other provider go, then the row for c.Provider is
// written with a key, keyless/model-only, or — KeepKey — only onto a row that
// holds a saved key (else ErrNotFound and NOTHING changes).
func (f *fakeProviderStore) SaveChatLLMChoice(_ context.Context, c storage.ChatLLMChoice) (storage.ProviderConfig, error) {
	f.chatSaves = append(f.chatSaves, c)
	key := string(storage.ComponentChatLLM) + "|" + c.Provider
	row, ok := f.configs[key]
	keyed := ok && row.CredentialsLast4 != "" && row.CredentialsLast4 != storage.KeylessLast4
	if len(c.Ciphertext) == 0 && c.KeepKey && !keyed {
		return storage.ProviderConfig{}, storage.ErrNotFound
	}
	for k, cfg := range f.configs {
		if cfg.Component == storage.ComponentChatLLM && cfg.Provider != c.Provider {
			delete(f.configs, k)
		}
	}
	if !ok {
		row = storage.ProviderConfig{
			ID: uuid.New(), TenantID: c.TenantID, Component: storage.ComponentChatLLM, Provider: c.Provider,
			CredentialsCiphertext: []byte{}, CredentialsLast4: storage.KeylessLast4, CreatedAt: f.now(),
		}
	}
	row.Model = c.Model
	if len(c.Ciphertext) > 0 {
		row.CredentialsCiphertext, row.CredentialsLast4 = c.Ciphertext, c.Last4
	}
	row.UpdatedAt = f.now()
	f.configs[key] = row
	return row, nil
}

func (f *fakeProviderStore) DeleteChatLLMConfig(_ context.Context, _ uuid.UUID) error {
	f.chatDeletes++
	for k, cfg := range f.configs {
		if cfg.Component == storage.ComponentChatLLM {
			delete(f.configs, k)
		}
	}
	return nil
}

// SavePlanningVoiceLLMChoice mirrors the real writer
// (storage.SavePlanningVoiceLLMChoice): the Tenant's planning-voice rows on
// any other provider go, then the row for provider is written — always
// keyless, whatever it held before.
func (f *fakeProviderStore) SavePlanningVoiceLLMChoice(_ context.Context, tenantID uuid.UUID, provider, model string) (storage.ProviderConfig, error) {
	f.planningVoiceSaves++
	for k, cfg := range f.configs {
		if cfg.Component == storage.ComponentPlanningVoiceLLM && cfg.Provider != provider {
			delete(f.configs, k)
		}
	}
	key := string(storage.ComponentPlanningVoiceLLM) + "|" + provider
	row, ok := f.configs[key]
	if !ok {
		row = storage.ProviderConfig{
			ID: uuid.New(), TenantID: tenantID, Component: storage.ComponentPlanningVoiceLLM, Provider: provider,
			CreatedAt: f.now(),
		}
	}
	row.Model = model
	row.CredentialsCiphertext, row.CredentialsLast4 = []byte{}, storage.KeylessLast4
	row.UpdatedAt = f.now()
	f.configs[key] = row
	return row, nil
}

func (f *fakeProviderStore) DeletePlanningVoiceLLMConfig(_ context.Context, _ uuid.UUID) error {
	f.planningVoiceDeletes++
	for k, cfg := range f.configs {
		if cfg.Component == storage.ComponentPlanningVoiceLLM {
			delete(f.configs, k)
		}
	}
	return nil
}

func (f *fakeProviderStore) GetDeploymentConfig(_ context.Context, _ uuid.UUID) (storage.DeploymentConfig, error) {
	if f.dep == nil {
		return storage.DeploymentConfig{}, storage.ErrNotFound
	}
	return *f.dep, nil
}

func (f *fakeProviderStore) SaveDiscordBotToken(_ context.Context, tenantID uuid.UUID, ciphertext []byte, last4 string) (storage.DeploymentConfig, error) {
	if f.dep == nil {
		f.dep = &storage.DeploymentConfig{TenantID: tenantID, CreatedAt: f.now()}
	}
	f.dep.DiscordBotTokenCiphertext = ciphertext
	f.dep.DiscordBotTokenLast4 = last4
	f.dep.UpdatedAt = f.now()
	return *f.dep, nil
}

func (f *fakeProviderStore) SaveDiscordChannels(_ context.Context, tenantID uuid.UUID, guildID, voiceChannelID string) (storage.DeploymentConfig, error) {
	f.channelsCalls++
	if f.channelsErr != nil {
		return storage.DeploymentConfig{}, f.channelsErr
	}
	if f.dep == nil {
		f.dep = &storage.DeploymentConfig{TenantID: tenantID, CreatedAt: f.now()}
	}
	f.dep.GuildID = guildID
	f.dep.VoiceChannelID = voiceChannelID
	f.dep.UpdatedAt = f.now()
	return *f.dep, nil
}

// SaveDiscordGuild mirrors the guild-only upsert: the stored Default Voice
// Channel survives a re-save of the SAME guild and is cleared when the guild
// changes (it belonged to the old guild). Shares channelsErr/channelsCalls with
// SaveDiscordChannels — both are binding writes.
func (f *fakeProviderStore) SaveDiscordGuild(_ context.Context, tenantID uuid.UUID, guildID string) (storage.DeploymentConfig, error) {
	f.channelsCalls++
	if f.channelsErr != nil {
		return storage.DeploymentConfig{}, f.channelsErr
	}
	if f.dep == nil {
		f.dep = &storage.DeploymentConfig{TenantID: tenantID, CreatedAt: f.now()}
	}
	if f.dep.GuildID != guildID {
		f.dep.VoiceChannelID = ""
	}
	f.dep.GuildID = guildID
	f.dep.UpdatedAt = f.now()
	return *f.dep, nil
}

// SaveDefaultVoiceChannel mirrors the storage guard: the Default Voice Channel
// only sets against an already-linked guild; no binding is ErrNotFound.
func (f *fakeProviderStore) SaveDefaultVoiceChannel(_ context.Context, _ uuid.UUID, voiceChannelID string) (storage.DeploymentConfig, error) {
	if f.dep == nil || f.dep.GuildID == "" {
		return storage.DeploymentConfig{}, storage.ErrNotFound
	}
	f.dep.VoiceChannelID = voiceChannelID
	f.dep.UpdatedAt = f.now()
	return *f.dep, nil
}

// ReleaseDiscordGuild mirrors the storage compare-and-clear (#504): only a
// matching tenant-held binding clears; anything else is ErrNotFound.
func (f *fakeProviderStore) ReleaseDiscordGuild(_ context.Context, _ uuid.UUID, guildID string) (storage.DeploymentConfig, error) {
	if f.dep == nil || f.dep.GuildID == "" || f.dep.GuildID != guildID {
		return storage.DeploymentConfig{}, storage.ErrNotFound
	}
	f.dep.GuildID = ""
	f.dep.GuildName = ""
	f.dep.VoiceChannelID = ""
	f.dep.UpdatedAt = f.now()
	return *f.dep, nil
}

// SaveDiscordGuildName mirrors the storage write: only onto the linked guild.
func (f *fakeProviderStore) SaveDiscordGuildName(_ context.Context, _ uuid.UUID, guildID, name string) (bool, error) {
	if f.dep == nil || f.dep.GuildID == "" || f.dep.GuildID != guildID {
		return false, nil
	}
	f.dep.GuildName = name
	return true, nil
}

// InsertKeylessProviderConfig mirrors the insert-only write (#712 item 3): a
// row that exists keeps its credentials and model untouched (activating only if
// c.IsActive is true). beforeInsert, when set, runs first, standing in for a
// save that lands between the handler's read and this write.
func (f *fakeProviderStore) InsertKeylessProviderConfig(_ context.Context, c storage.NewProviderConfig) (storage.ProviderConfig, bool, error) {
	if f.beforeInsert != nil {
		f.beforeInsert()
	}
	if c.IsActive {
		f.clearActive(c.Component, c.Provider)
	}
	key := string(c.Component) + "|" + c.Provider
	if row, ok := f.configs[key]; ok {
		if c.IsActive {
			row.IsActive = true
			f.configs[key] = row
		}
		return row, false, nil
	}
	row := storage.ProviderConfig{
		ID: uuid.New(), TenantID: c.TenantID, Component: c.Component, Provider: c.Provider, Model: c.Model,
		CredentialsCiphertext: []byte{}, CredentialsLast4: storage.KeylessLast4, IsActive: c.IsActive, CreatedAt: f.now(),
	}
	row.UpdatedAt = f.now()
	f.configs[key] = row
	return row, true, nil
}

// DeleteTenantLLMConfigs mirrors the storage delete of llm rows by provider:
// if an active row is deleted and another llm row remains, the newest remaining
// row is promoted to is_active = true (#712).
func (f *fakeProviderStore) DeleteTenantLLMConfigs(_ context.Context, _ uuid.UUID, providers []string) (int64, error) {
	var (
		n         int64
		wasActive bool
	)
	for k, cfg := range f.configs {
		if cfg.Component != storage.ComponentLLM {
			continue
		}
		for _, p := range providers {
			if cfg.Provider == p {
				if cfg.IsActive {
					wasActive = true
				}
				delete(f.configs, k)
				n++
			}
		}
	}
	if wasActive {
		var (
			bestKey string
			best    storage.ProviderConfig
			found   bool
		)
		for k, cfg := range f.configs {
			if cfg.Component != storage.ComponentLLM {
				continue
			}
			if !found || cfg.UpdatedAt.After(best.UpdatedAt) {
				bestKey, best, found = k, cfg, true
			}
		}
		if found {
			best.IsActive = true
			f.configs[bestKey] = best
		}
	}
	return n, nil
}

func (f *fakeProviderStore) GetTenantSpendCaps(context.Context, uuid.UUID) (storage.SpendCaps, error) {
	if !f.capsSet {
		return storage.SpendCaps{}, nil
	}
	return f.caps, nil
}

func (f *fakeProviderStore) SetTenantSpendCaps(_ context.Context, _ uuid.UUID, caps storage.SpendCaps) error {
	f.caps = caps
	f.capsSet = true
	return nil
}

func (f *fakeProviderStore) ListAuditEvents(_ context.Context, filter storage.AuditFilter) ([]storage.AuditEvent, error) {
	f.auditCalls++
	f.auditFilter = filter
	if f.auditErr != nil {
		return nil, f.auditErr
	}
	return f.auditEvents, nil
}

func testCipher(t *testing.T) *crypto.Cipher {
	t.Helper()
	c, err := crypto.New(make([]byte, 32))
	if err != nil {
		t.Fatalf("crypto.New: %v", err)
	}
	return c
}

// newProviderClient mounts a ProviderServer behind a server-side interceptor
// that injects a fixed tenant (the auth stack's job, faked here), and returns a
// Connect-JSON client. WithProtoJSON also asserts the RPCs work over JSON.
func newProviderClient(t *testing.T, store *fakeProviderStore, cipher *crypto.Cipher) (managementv1connect.ProviderServiceClient, uuid.UUID) {
	t.Helper()
	return clientForServer(t, rpc.NewProviderServer(store, cipher, nil))
}

// testSaverDiscordID is the Discord snowflake of the fixed operator the test
// interceptor injects — the saver identity the #504 guild-admin proof checks.
const testSaverDiscordID = "555000000000000000"

// clientForServer mounts a PRE-BUILT ProviderServer behind the fixed-tenant +
// fixed-user interceptor and returns a Connect-JSON client + the injected
// tenant. Callers that must configure the server before it serves (e.g.
// SetDiscordApplicationID, #110) build it and pass it in; newProviderClient is
// the common store+cipher shortcut over this.
//
// The guild-admin proof (#504) is stubbed to always-pass so pre-#504 ID-save
// tests stay green and never dial Discord; tests exercising the proof override
// it via SetGuildProofForTest AFTER this call (requests only start later).
func clientForServer(t *testing.T, server *rpc.ProviderServer) (managementv1connect.ProviderServiceClient, uuid.UUID) {
	t.Helper()
	server.SetGuildProofForTest(func(context.Context, string, string, string) error { return nil })
	// Likewise the R9 channel-in-guild check: every channel belongs.
	server.SetVoiceChannelCheckForTest(func(context.Context, string, string, string) (bool, error) { return true, nil })
	return mountProviderServer(t, server, true)
}

// clientForServerNoUser mounts a server whose interceptor injects a tenant but
// NO authenticated user — the #504 missing-principal path.
func clientForServerNoUser(t *testing.T, server *rpc.ProviderServer) (managementv1connect.ProviderServiceClient, uuid.UUID) {
	t.Helper()
	server.SetGuildProofForTest(func(context.Context, string, string, string) error { return nil })
	// Likewise the R9 channel-in-guild check: every channel belongs.
	server.SetVoiceChannelCheckForTest(func(context.Context, string, string, string) (bool, error) { return true, nil })
	return mountProviderServer(t, server, false)
}

func mountProviderServer(t *testing.T, server *rpc.ProviderServer, withUser bool) (managementv1connect.ProviderServiceClient, uuid.UUID) {
	t.Helper()
	tenantID := uuid.New()
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithTenant(ctx, tenantID)
			if withUser {
				ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), DiscordUserID: testSaverDiscordID})
			}
			return next(ctx, req)
		}
	})
	mux := http.NewServeMux()
	mux.Handle(server.Handler(connect.WithInterceptors(inject)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return managementv1connect.NewProviderServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON()), tenantID
}

// TestProviderList_IntegrationStatus pins #489: the Configuration read surfaces
// THIS tenant's standing Discord client health from the per-tenant registry —
// "failed" with the classified detail after a terminal token death — so a
// BYOK-token revocation is visible to the tenant. Without a source wired (web-only
// mode) it reads empty.
func TestProviderList_IntegrationStatus(t *testing.T) {
	t.Parallel()

	srv := rpc.NewProviderServer(newFakeProviderStore(), testCipher(t), nil)
	srv.SetIntegrationStatusSource(func(_ uuid.UUID) (string, string) {
		return "failed", "invalid_bot_token: gateway rejected identify (close 4004)"
	})
	client, _ := clientForServer(t, srv)

	resp, err := client.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := resp.Msg.GetIntegrationState(); got != "failed" {
		t.Errorf("integration_state = %q, want failed", got)
	}
	if got := resp.Msg.GetIntegrationDetail(); got == "" {
		t.Errorf("integration_detail = empty, want the classified reason")
	}

	// No source wired (web-only) reads empty.
	bare := rpc.NewProviderServer(newFakeProviderStore(), testCipher(t), nil)
	bareClient, _ := clientForServer(t, bare)
	bareResp, err := bareClient.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("List (bare): %v", err)
	}
	if got := bareResp.Msg.GetIntegrationState(); got != "" {
		t.Errorf("integration_state without a source = %q, want empty", got)
	}
}

// credByProvider finds a credential in a list by its provider slot.
func credByProvider(creds []*managementv1.ProviderCredential, provider string) *managementv1.ProviderCredential {
	for _, c := range creds {
		if c.GetProvider() == provider {
			return c
		}
	}
	return nil
}

// credByComponent finds a slot by its wire component.
func credByComponent(creds []*managementv1.ProviderCredential, component string) *managementv1.ProviderCredential {
	for _, c := range creds {
		if c.GetComponent() == component {
			return c
		}
	}
	return nil
}

// TestProviderList_DiscordApplicationID pins #110: the configured Discord
// application (client) id — the same app that backs operator login (ADR-0016) —
// is exposed on the read so the SPA composes the bot-authorization URL without
// hardcoding anything. Without the setter wired it reads empty, the fallback the
// SPA renders as a disabled action + note.
func TestProviderList_DiscordApplicationID(t *testing.T) {
	t.Parallel()

	srv := rpc.NewProviderServer(newFakeProviderStore(), testCipher(t), nil)
	srv.SetDiscordApplicationID("123456789012345678")
	client, _ := clientForServer(t, srv)

	resp, err := client.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got := resp.Msg.GetDiscordApplicationId(); got != "123456789012345678" {
		t.Errorf("discord_application_id = %q, want 123456789012345678", got)
	}

	// No setter → empty on the wire (the missing-app-id fallback).
	bare, _ := newProviderClient(t, newFakeProviderStore(), testCipher(t))
	resp2, err := bare.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("List (bare): %v", err)
	}
	if got := resp2.Msg.GetDiscordApplicationId(); got != "" {
		t.Errorf("discord_application_id without setter = %q, want empty", got)
	}
}

func TestProviderList_EmptyShowsKeyNeeded(t *testing.T) {
	t.Parallel()
	client, _ := newProviderClient(t, newFakeProviderStore(), testCipher(t))

	resp, err := client.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	creds := resp.Msg.GetCredentials()
	if len(creds) != 6 {
		t.Fatalf("credentials = %d, want 6 (discord, llm/gemini, llm/groq, llm/anthropic, tts/elevenlabs, image/gemini)", len(creds))
	}
	for _, want := range []struct {
		component string
		provider  string
	}{
		{"discord", "discord"},
		{"llm", "gemini"},
		{"llm", "groq"},
		{"llm", "anthropic"},
		{"tts", "elevenlabs"},
		{"image", "gemini"},
	} {
		var c *managementv1.ProviderCredential
		for _, cand := range creds {
			if cand.GetComponent() == want.component && cand.GetProvider() == want.provider {
				c = cand
				break
			}
		}
		if c == nil {
			t.Fatalf("missing credential slot %s/%s", want.component, want.provider)
		}
		if c.GetEverSaved() || c.GetShowMasked() || c.GetLast4() != "" {
			t.Errorf("%s/%s should be key-needed on an empty store: %+v", want.component, want.provider, c)
		}
	}
	// The Planning chat is a choice, not a key slot (ADR-0062 amendment
	// 2026-11-22): it has no credential entry and is reported in
	// effective_chat_llm instead — one source of truth.
	if chat := credByComponent(creds, "chat_llm"); chat != nil {
		t.Errorf("the planning chat still has a credential entry: %+v", chat)
	}
	if resp.Msg.GetEffectiveChatLlm() == nil {
		t.Error("effective_chat_llm is missing from the Configuration read")
	}
	if resp.Msg.GetGuildId() != "" || resp.Msg.GetVoiceChannelId() != "" {
		t.Errorf("guild/voice should be empty: %q / %q", resp.Msg.GetGuildId(), resp.Msg.GetVoiceChannelId())
	}
}

func TestProviderSave_SealStoreLast4_WriteOnly(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	cipher := testCipher(t)
	client, _ := newProviderClient(t, store, cipher)

	const secret = "test-groq-secret-value-1111"
	resp, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "groq",
		Secret:   secret,
		Model:    "llama-3.3-70b-versatile",
	}))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	cred := resp.Msg.GetCredential()
	if !cred.GetEverSaved() || !cred.GetShowMasked() {
		t.Errorf("saved credential should be ever_saved + show_masked: %+v", cred)
	}
	if cred.GetComponent() != "llm" || cred.GetProvider() != "groq" {
		t.Errorf("component/provider = %q/%q, want llm/groq", cred.GetComponent(), cred.GetProvider())
	}
	if cred.GetLast4() != crypto.Last4(secret) {
		t.Errorf("last4 = %q, want %q", cred.GetLast4(), crypto.Last4(secret))
	}

	// Write-only contract: the plaintext must not appear anywhere in the response.
	if strings.Contains(cred.String(), secret) {
		t.Fatal("response leaked the plaintext secret")
	}

	// Seal → store round-trip: the stored ciphertext opens back to the plaintext,
	// proving the handler sealed it (and stored ciphertext, never plaintext).
	stored := store.configs["llm|groq"]
	if string(stored.CredentialsCiphertext) == secret {
		t.Fatal("stored ciphertext is the raw plaintext")
	}
	opened, err := cipher.Open(stored.CredentialsCiphertext)
	if err != nil {
		t.Fatalf("open stored ciphertext: %v", err)
	}
	if string(opened) != secret {
		t.Errorf("round-trip = %q, want %q", opened, secret)
	}
}

func TestProviderSave_GeminiUpsertsImage(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	cipher := testCipher(t)
	client, _ := newProviderClient(t, store, cipher)

	const secret = "test-gemini-secret-3333"
	resp, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "gemini", Secret: secret,
	}))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	cred := resp.Msg.GetCredential()
	if cred.GetComponent() != "image" || cred.GetProvider() != "gemini" {
		t.Errorf("component/provider = %q/%q, want image/gemini", cred.GetComponent(), cred.GetProvider())
	}
	// The image Component row was upserted with the sealed key.
	row, ok := store.configs["image|gemini"]
	if !ok {
		t.Fatalf("missing upserted image|gemini row")
	}
	if row.CredentialsLast4 != crypto.Last4(secret) {
		t.Errorf("image last4 = %q, want %q", row.CredentialsLast4, crypto.Last4(secret))
	}
}

func TestProviderSave_ElevenLabsUpsertsSttAndTts(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	cipher := testCipher(t)
	client, _ := newProviderClient(t, store, cipher)

	const secret = "test-elevenlabs-secret-2222"
	if _, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "elevenlabs", Secret: secret,
	})); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// One save wrote both Components, sharing the ciphertext + last4.
	for _, comp := range []string{"tts|elevenlabs", "stt|elevenlabs"} {
		row, ok := store.configs[comp]
		if !ok {
			t.Fatalf("missing upserted row %q", comp)
		}
		if row.CredentialsLast4 != crypto.Last4(secret) {
			t.Errorf("%s last4 = %q, want %q", comp, row.CredentialsLast4, crypto.Last4(secret))
		}
	}

	// List collapses the two rows into one ElevenLabs slot.
	resp, _ := client.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	c := credByProvider(resp.Msg.GetCredentials(), "elevenlabs")
	if c == nil || !c.GetEverSaved() || c.GetComponent() != "tts" {
		t.Errorf("elevenlabs slot = %+v, want one saved tts-labelled credential", c)
	}
}

func TestProviderSave_ReplaceUpdatesLast4AndTimestamp(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client, _ := newProviderClient(t, store, testCipher(t))
	ctx := context.Background()

	first, err := client.SaveProviderConfig(ctx, connect.NewRequest(&managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "first_keyAAAA"}))
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	second, err := client.SaveProviderConfig(ctx, connect.NewRequest(&managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "second_keyBBBB"}))
	if err != nil {
		t.Fatalf("replace save: %v", err)
	}

	if first.Msg.GetCredential().GetLast4() == second.Msg.GetCredential().GetLast4() {
		t.Errorf("replace did not change last4 (%q)", second.Msg.GetCredential().GetLast4())
	}
	if !second.Msg.GetCredential().GetUpdatedAt().AsTime().After(first.Msg.GetCredential().GetUpdatedAt().AsTime()) {
		t.Errorf("replace did not advance updated_at: %v !> %v",
			second.Msg.GetCredential().GetUpdatedAt().AsTime(), first.Msg.GetCredential().GetUpdatedAt().AsTime())
	}
}

func TestProviderSave_UnknownProviderAndEmptySecret(t *testing.T) {
	t.Parallel()
	client, _ := newProviderClient(t, newFakeProviderStore(), testCipher(t))
	ctx := context.Background()

	_, err := client.SaveProviderConfig(ctx, connect.NewRequest(&managementv1.SaveProviderConfigRequest{Provider: "openai", Secret: "x"}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("unknown provider code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	_, err = client.SaveProviderConfig(ctx, connect.NewRequest(&managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: ""}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("empty secret code = %v, want InvalidArgument", connect.CodeOf(err))
	}
}

func TestProviderSave_NoCipherFailsPrecondition(t *testing.T) {
	t.Parallel()
	client, _ := newProviderClient(t, newFakeProviderStore(), nil) // nil cipher
	ctx := context.Background()

	_, err := client.SaveProviderConfig(ctx, connect.NewRequest(&managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "x"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Errorf("save without cipher code = %v, want FailedPrecondition", connect.CodeOf(err))
	}
	// Reads still work without a cipher.
	if _, err := client.ListProviderConfigs(ctx, connect.NewRequest(&managementv1.ListProviderConfigsRequest{})); err != nil {
		t.Errorf("List without cipher: %v", err)
	}
}

func TestProviderDiscordSettings_TokenAndChannels(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client, _ := newProviderClient(t, store, testCipher(t))
	ctx := context.Background()

	const token = "test-discord-bot-token-3333"
	saveTok, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		BotToken:       &[]string{token}[0],
		GuildId:        strPtr("472093001100"),
		VoiceChannelId: strPtr("472093774421"),
	}))
	if err != nil {
		t.Fatalf("save discord: %v", err)
	}
	cred := saveTok.Msg.GetCredential()
	if !cred.GetEverSaved() || cred.GetProvider() != "discord" || cred.GetLast4() != crypto.Last4(token) {
		t.Errorf("discord credential = %+v, want saved/discord/last4=%q", cred, crypto.Last4(token))
	}
	if strings.Contains(cred.String(), token) {
		t.Fatal("discord response leaked the bot token")
	}
	if saveTok.Msg.GetGuildId() != "472093001100" || saveTok.Msg.GetVoiceChannelId() != "472093774421" {
		t.Errorf("ids not stored: %q / %q", saveTok.Msg.GetGuildId(), saveTok.Msg.GetVoiceChannelId())
	}

	// IDs-only save (no bot_token) must not wipe the token.
	if _, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		GuildId: strPtr("999"), VoiceChannelId: strPtr("888"),
	})); err != nil {
		t.Fatalf("save ids: %v", err)
	}
	resp, _ := client.ListProviderConfigs(ctx, connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	discord := credByProvider(resp.Msg.GetCredentials(), "discord")
	if discord == nil || !discord.GetEverSaved() || discord.GetLast4() != crypto.Last4(token) {
		t.Errorf("token wiped by ids-only save: %+v", discord)
	}
	if resp.Msg.GetGuildId() != "999" || resp.Msg.GetVoiceChannelId() != "888" {
		t.Errorf("ids not updated: %q / %q", resp.Msg.GetGuildId(), resp.Msg.GetVoiceChannelId())
	}
}

// TestProviderDiscordSettings_GuildOwnedByOtherTenant pins the #483 guild-collision
// fix (full guild-permission proof is #504): saving a guild_id already bound by a
// DIFFERENT Tenant (storage.ErrGuildTaken from the first-registrar-wins unique
// index) must surface as CodeFailedPrecondition with an actionable message — never
// silently rebind the victim's guild (a cross-tenant PII leak: the newest-wins read
// would hand the attacker the victim's voice-channel members + command routing).
func TestProviderDiscordSettings_GuildOwnedByOtherTenant(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	store.channelsErr = storage.ErrGuildTaken
	client, _ := newProviderClient(t, store, testCipher(t))

	// Since #504 the guild-admin proof runs first; the always-pass test stub
	// stands in for a proven admin, and the request token feeds the check —
	// ErrGuildTaken must still surface for a PROVEN admin of a taken guild.
	_, err := client.SaveDiscordSettings(context.Background(), connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		BotToken: strPtr("test-discord-bot-token-3333"),
		GuildId:  strPtr("472093001100"), VoiceChannelId: strPtr("472093774421"),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("save owned guild code = %v (err %v), want CodeFailedPrecondition", connect.CodeOf(err), err)
	}
	if err == nil || !strings.Contains(err.Error(), "another tenant") {
		t.Errorf("save owned guild err = %v, want a message naming the other-tenant binding", err)
	}
	// A refused guild leaves NOTHING changed — the riding token included: it
	// used to be written before the guild and survived the refusal.
	if store.dep != nil && store.dep.DiscordBotTokenLast4 != "" {
		t.Errorf("refused guild save replaced the bot token (last4 %q)", store.dep.DiscordBotTokenLast4)
	}
}

// TestProviderDiscordSettings_ChannelMustBeInGuild pins R9 on the durable
// Default Voice Channel: a channel that is not one of the guild's voice
// channels is a GM-readable InvalidArgument and nothing is written — for the
// guild+channel link and for the channel-only save (checked against the
// already-linked guild).
func TestProviderDiscordSettings_ChannelMustBeInGuild(t *testing.T) {
	t.Parallel()
	type call struct{ guild, channel string }
	var calls []call
	check := func(_ context.Context, _, guildID, channelID string) (bool, error) {
		calls = append(calls, call{guildID, channelID})
		return channelID == "472093774421", nil
	}

	store := newFakeProviderStore()
	srv := rpc.NewProviderServer(store, testCipher(t), nil)
	srv.SetEnvBotToken("central-token")
	client, _ := clientForServer(t, srv)
	srv.SetVoiceChannelCheckForTest(check)

	_, err := client.SaveDiscordSettings(context.Background(), connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		GuildId: strPtr("472093001100"), VoiceChannelId: strPtr("999999999999"),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "not in your linked Discord server") {
		t.Fatalf("foreign channel with guild = %v, want GM-readable CodeInvalidArgument", err)
	}
	if store.channelsCalls != 0 || store.dep != nil {
		t.Fatalf("a refused channel wrote (calls %d, dep %+v)", store.channelsCalls, store.dep)
	}

	// Link the guild, then a channel-only save is checked against it.
	store.dep = &storage.DeploymentConfig{GuildID: "472093001100"}
	_, err = client.SaveDiscordSettings(context.Background(), connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		VoiceChannelId: strPtr("999999999999"),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("foreign channel-only save = %v, want CodeInvalidArgument", err)
	}
	if store.dep.VoiceChannelID != "" {
		t.Fatalf("refused channel persisted: %q", store.dep.VoiceChannelID)
	}
	if _, err := client.SaveDiscordSettings(context.Background(), connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		VoiceChannelId: strPtr("472093774421"),
	})); err != nil {
		t.Fatalf("linked channel-only save: %v", err)
	}
	if store.dep.VoiceChannelID != "472093774421" {
		t.Fatalf("linked channel not saved: %q", store.dep.VoiceChannelID)
	}
	for _, c := range calls {
		if c.guild != "472093001100" {
			t.Errorf("channel %s checked against guild %q, want the linked one", c.channel, c.guild)
		}
	}
}

// TestProviderDiscordSettings_TokenOnlySaveKeepsIDs pins #142: replacing the
// bot token without sending the IDs must leave the stored Guild / Voice channel
// IDs untouched — the exact clobber that wiped them when the client saved a
// token while ListProviderConfigs was still loading.
func TestProviderDiscordSettings_TokenOnlySaveKeepsIDs(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client, _ := newProviderClient(t, store, testCipher(t))
	ctx := context.Background()

	// Operator has a token + IDs saved (the token also feeds the #504 proof's
	// check-token ladder).
	if _, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		BotToken: strPtr("test-discord-bot-token-0000"),
		GuildId:  strPtr("472093001100"), VoiceChannelId: strPtr("472093774421"),
	})); err != nil {
		t.Fatalf("save ids: %v", err)
	}

	// Token-only save: no ID fields on the wire.
	if _, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		BotToken: strPtr("test-discord-bot-token-7777"),
	})); err != nil {
		t.Fatalf("save token: %v", err)
	}

	resp, err := client.ListProviderConfigs(ctx, connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if resp.Msg.GetGuildId() != "472093001100" || resp.Msg.GetVoiceChannelId() != "472093774421" {
		t.Errorf("token-only save clobbered ids: guild=%q voice=%q, want them untouched",
			resp.Msg.GetGuildId(), resp.Msg.GetVoiceChannelId())
	}
}

// TestProviderDiscordSettings_EmptyIDsRejected documents the #142 decision for
// present-but-empty IDs: REJECT with InvalidArgument (mirroring bot_token's
// "must not be empty when provided") rather than treating "" as an explicit
// clear. Clearing the IDs is not a supported operation — an empty ID only ever
// reaches the wire by accident (e.g. the form saving before the config load
// resolves), and accepting it would reopen the silent-wipe this issue fixes.
// The IDs no longer travel as a pair: emptiness is validated PER FIELD, and a
// present-and-non-empty single ID is a supported partial save (see
// TestProviderDiscordSettings_GuildOnlyAndChannelOnlySaves).
func TestProviderDiscordSettings_EmptyIDsRejected(t *testing.T) {
	t.Parallel()
	client, _ := newProviderClient(t, newFakeProviderStore(), testCipher(t))
	ctx := context.Background()

	if _, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		BotToken: strPtr("test-discord-bot-token-0000"),
		GuildId:  strPtr("472093001100"), VoiceChannelId: strPtr("472093774421"),
	})); err != nil {
		t.Fatalf("save ids: %v", err)
	}

	for name, tc := range map[string]struct {
		req     *managementv1.SaveDiscordSettingsRequest
		wantMsg string
	}{
		"both empty":  {&managementv1.SaveDiscordSettingsRequest{GuildId: strPtr(""), VoiceChannelId: strPtr("")}, "guild_id must not be empty when provided"},
		"empty guild": {&managementv1.SaveDiscordSettingsRequest{GuildId: strPtr(""), VoiceChannelId: strPtr("472093774421")}, "guild_id must not be empty when provided"},
		"empty voice": {&managementv1.SaveDiscordSettingsRequest{GuildId: strPtr("472093001100"), VoiceChannelId: strPtr("")}, "voice_channel_id must not be empty when provided"},
	} {
		_, err := client.SaveDiscordSettings(ctx, connect.NewRequest(tc.req))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: code = %v, want InvalidArgument", name, connect.CodeOf(err))
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
			t.Errorf("%s: err = %v, want the per-field message %q", name, err, tc.wantMsg)
		}
	}

	// The rejected saves left the stored IDs untouched.
	resp, err := client.ListProviderConfigs(ctx, connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if resp.Msg.GetGuildId() != "472093001100" || resp.Msg.GetVoiceChannelId() != "472093774421" {
		t.Errorf("rejected save mutated ids: guild=%q voice=%q", resp.Msg.GetGuildId(), resp.Msg.GetVoiceChannelId())
	}
}

// TestProviderDiscordSettings_ChannelShapeAndNoWriteOnReject pins two guards on
// the channel-only Default-Voice-Channel save: (a) a present voice_channel_id
// must be snowflake-shaped — this save makes the value DURABLE, so a channel
// name persisting would break every later default-channel consumer; (b) a
// bot_token riding a channel-only save against an UNLINKED guild must not be
// stored — the precondition rejects before any write ("a rejected request
// mutates nothing").
func TestProviderDiscordSettings_ChannelShapeAndNoWriteOnReject(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("non-snowflake channel is InvalidArgument", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		client, _ := newProviderClient(t, store, testCipher(t))
		_, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
			GuildId: strPtr("472093001100"), VoiceChannelId: strPtr("general-voice"),
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("non-snowflake channel = %v, want InvalidArgument", err)
		}
		if err == nil || !strings.Contains(err.Error(), "must be a Discord channel id") {
			t.Errorf("err = %v, want the channel-shape message", err)
		}
	})

	t.Run("non-snowflake guild is InvalidArgument", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		client, _ := newProviderClient(t, store, testCipher(t))
		// A non-canonical guild value (whitespace, decoration) would compare
		// unequal to the stored guild in SaveDiscordGuild's CASE and silently
		// clear the Default Voice Channel — so it must be rejected pre-write.
		_, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
			GuildId: strPtr(" 472093001100"),
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("non-snowflake guild = %v, want InvalidArgument", err)
		}
		if err == nil || !strings.Contains(err.Error(), "must be a Discord server id") {
			t.Errorf("err = %v, want the guild-shape message", err)
		}
	})

	t.Run("riding token is not stored when the channel-only save rejects", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		client, _ := newProviderClient(t, store, testCipher(t))
		_, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
			BotToken:       strPtr("test-discord-bot-token-9999"),
			VoiceChannelId: strPtr("472093774421"),
		}))
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("token+channel without guild = %v, want FailedPrecondition", err)
		}
		if store.dep != nil && store.dep.DiscordBotTokenLast4 != "" {
			t.Errorf("rejected save stored the token (last4 %q); a rejected request must mutate nothing", store.dep.DiscordBotTokenLast4)
		}
	})
}

// TestProviderDiscordSettings_GuildOnlyAndChannelOnlySaves pins the new partial
// contract: a guild-only save links the guild (admin proof still required — the
// always-pass test stub stands in for a proven admin), a channel-only save sets
// the Default Voice Channel against an already-linked guild, and a channel-only
// save with NO linked guild is FailedPrecondition "link a Discord server first".
// A guild CHANGE clears the stored Default Voice Channel (it belonged to the old
// guild); a re-save of the same guild keeps it.
func TestProviderDiscordSettings_GuildOnlyAndChannelOnlySaves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Channel-only with no linked guild: FailedPrecondition.
	unlinked, _ := newProviderClient(t, newFakeProviderStore(), testCipher(t))
	_, err := unlinked.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		VoiceChannelId: strPtr("472093774421"),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("channel-only without guild code = %v (err %v), want FailedPrecondition", connect.CodeOf(err), err)
	}
	if err == nil || !strings.Contains(err.Error(), "link a Discord server first") {
		t.Errorf("channel-only without guild err = %v, want the link-first message", err)
	}

	// Guild-only save links the guild. The token save rides along once so the
	// #504 proof's check-token ladder has a stored rung for the later
	// token-less guild saves.
	client, _ := newProviderClient(t, newFakeProviderStore(), testCipher(t))
	resp, err := client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		BotToken: strPtr("test-discord-bot-token-3333"),
		GuildId:  strPtr("472093001100"),
	}))
	if err != nil {
		t.Fatalf("guild-only save: %v", err)
	}
	if resp.Msg.GetGuildId() != "472093001100" || resp.Msg.GetVoiceChannelId() != "" {
		t.Errorf("guild-only save = guild %q voice %q, want 472093001100 / empty", resp.Msg.GetGuildId(), resp.Msg.GetVoiceChannelId())
	}

	// Channel-only save now sets the Default Voice Channel.
	resp, err = client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		VoiceChannelId: strPtr("472093774421"),
	}))
	if err != nil {
		t.Fatalf("channel-only save: %v", err)
	}
	if resp.Msg.GetGuildId() != "472093001100" || resp.Msg.GetVoiceChannelId() != "472093774421" {
		t.Errorf("channel-only save = guild %q voice %q, want both set", resp.Msg.GetGuildId(), resp.Msg.GetVoiceChannelId())
	}

	// Re-saving the SAME guild keeps the stored Default Voice Channel.
	resp, err = client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		GuildId: strPtr("472093001100"),
	}))
	if err != nil {
		t.Fatalf("same-guild re-save: %v", err)
	}
	if resp.Msg.GetVoiceChannelId() != "472093774421" {
		t.Errorf("same-guild re-save cleared voice channel: %q, want 472093774421", resp.Msg.GetVoiceChannelId())
	}

	// A guild CHANGE clears it.
	resp, err = client.SaveDiscordSettings(ctx, connect.NewRequest(&managementv1.SaveDiscordSettingsRequest{
		GuildId: strPtr("999888777666"),
	}))
	if err != nil {
		t.Fatalf("guild change: %v", err)
	}
	if resp.Msg.GetGuildId() != "999888777666" || resp.Msg.GetVoiceChannelId() != "" {
		t.Errorf("guild change = guild %q voice %q, want new guild / cleared voice", resp.Msg.GetGuildId(), resp.Msg.GetVoiceChannelId())
	}
}

func strPtr(s string) *string { return &s }

// TestProviderList_EnvPlaceholderIsKeyNeeded asserts the ADR-0039 seam: a
// provider_config still holding the seed's "env" placeholder reads as key-needed,
// not as a saved key.
func TestProviderList_EnvPlaceholderIsKeyNeeded(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	store.configs["llm|groq"] = storage.ProviderConfig{
		ID: uuid.New(), Component: storage.ComponentLLM, Provider: "groq",
		CredentialsLast4: "env", UpdatedAt: time.Now(),
	}
	client, _ := newProviderClient(t, store, testCipher(t))

	resp, _ := client.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	groq := credByProvider(resp.Msg.GetCredentials(), "groq")
	if groq.GetEverSaved() {
		t.Errorf("env-placeholder groq should be key-needed, got ever_saved=true: %+v", groq)
	}
}

// TestProviderSave_ModelOnlyKeepsSecret pins the #227 model-only branch: an
// empty secret with a model updates the stored model and leaves the sealed
// credential byte-identical. The second client runs WITHOUT a cipher to prove
// the model-only path never needs one (nothing is sealed).
func TestProviderSave_ModelOnlyKeepsSecret(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	seedClient, _ := newProviderClient(t, store, testCipher(t))
	if _, err := seedClient.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "groq", Secret: "sk-groq-secret-abcd", Model: "old-model", Activate: true,
	})); err != nil {
		t.Fatalf("seed save: %v", err)
	}
	before, err := store.GetProviderConfigByComponent(context.Background(), uuid.Nil, storage.ComponentLLM)
	if err != nil {
		t.Fatalf("read seeded row: %v", err)
	}

	client, _ := newProviderClient(t, store, nil) // nil cipher: model-only must not need it
	resp, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "groq", Secret: "", Model: "custom-model-x",
	}))
	if err != nil {
		t.Fatalf("model-only save: %v", err)
	}
	cred := resp.Msg.GetCredential()
	if cred.GetModel() != "custom-model-x" || !cred.GetEverSaved() || cred.GetLast4() != "abcd" {
		t.Errorf("credential after model-only save = model %q, everSaved %v, last4 %q; want custom-model-x, true, abcd",
			cred.GetModel(), cred.GetEverSaved(), cred.GetLast4())
	}
	after, err := store.GetProviderConfigByComponent(context.Background(), uuid.Nil, storage.ComponentLLM)
	if err != nil {
		t.Fatalf("read updated row: %v", err)
	}
	if after.Model != "custom-model-x" {
		t.Errorf("stored model = %q, want custom-model-x", after.Model)
	}
	if string(after.CredentialsCiphertext) != string(before.CredentialsCiphertext) || after.CredentialsLast4 != before.CredentialsLast4 {
		t.Error("model-only save must leave the sealed credential byte-identical")
	}
}

// TestProviderSave_ModelOnlyWithoutKeyRejected: a model alone cannot create a
// credential slot — with no stored row the empty-secret save is rejected
// exactly like before #227.
func TestProviderSave_ModelOnlyWithoutKeyRejected(t *testing.T) {
	t.Parallel()
	client, _ := newProviderClient(t, newFakeProviderStore(), testCipher(t))
	_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "groq", Secret: "", Model: "some-model",
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("model-only save without stored key = %v, want CodeInvalidArgument", err)
	}
}

// TestProviderSave_ModelOnlyEmptyModelIsNoOp: empty secret + empty model reads
// the slot back without writing (such a request only reaches the wire by
// accident — mirrors #142's posture on empty Discord IDs).
func TestProviderSave_ModelOnlyEmptyModelIsNoOp(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client, _ := newProviderClient(t, store, testCipher(t))
	if _, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "groq", Secret: "sk-groq-secret-abcd", Model: "old-model", Activate: true,
	})); err != nil {
		t.Fatalf("seed save: %v", err)
	}
	before, _ := store.GetProviderConfigByComponent(context.Background(), uuid.Nil, storage.ComponentLLM)

	resp, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Provider: "groq", Secret: "", Model: "",
	}))
	if err != nil {
		t.Fatalf("empty model-only save: %v", err)
	}
	if got := resp.Msg.GetCredential().GetModel(); got != "old-model" {
		t.Errorf("no-op save returned model %q, want old-model", got)
	}
	after, _ := store.GetProviderConfigByComponent(context.Background(), uuid.Nil, storage.ComponentLLM)
	if !after.UpdatedAt.Equal(before.UpdatedAt) || after.Model != before.Model {
		t.Error("empty model-only save must not write")
	}
}
