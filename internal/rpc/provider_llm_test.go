package rpc_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// haikuDefault is a deployment whose default LLM is Claude Haiku 4.5 (#702).
func haikuDefault(t *testing.T) llmbuild.DeploymentDefault {
	t.Helper()
	d, err := llmbuild.DeploymentDefaultFromEnv(func(k string) string {
		return map[string]string{
			llmbuild.EnvDefaultProvider: "anthropic",
			llmbuild.EnvDefaultModel:    "claude-haiku-4-5",
			"ANTHROPIC_API_KEY":         "test-key",
		}[k]
	})
	if err != nil {
		t.Fatalf("DeploymentDefaultFromEnv: %v", err)
	}
	return d
}

// llmServer builds a ProviderServer for the LLM-slot tests: d is the deployment
// default, env the Platform Keys that exist, gate the entitlement (nil = all).
func llmServer(t *testing.T, store *fakeProviderStore, d llmbuild.DeploymentDefault, env map[string]string, gate *fakeKeyGate) managementv1connect.ProviderServiceClient {
	t.Helper()
	srv := rpc.NewProviderServer(store, testCipher(t), nil)
	srv.SetLLMDefault(d)
	srv.SetEnvLookupForTest(func(k string) string { return env[k] })
	if gate != nil {
		srv.SetKeyEntitlement(gate)
	}
	client, _ := clientForServer(t, srv)
	return client
}

func listLLM(t *testing.T, client managementv1connect.ProviderServiceClient) (*managementv1.EffectiveLlm, map[string]*managementv1.ProviderCredential) {
	t.Helper()
	resp, err := client.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	slots := map[string]*managementv1.ProviderCredential{}
	for _, c := range resp.Msg.GetCredentials() {
		if c.GetComponent() == "llm" {
			slots[c.GetProvider()] = c
		}
	}
	return resp.Msg.GetEffectiveLlm(), slots
}

func save(t *testing.T, client managementv1connect.ProviderServiceClient, req *managementv1.SaveProviderConfigRequest) *managementv1.ProviderCredential {
	t.Helper()
	resp, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(req))
	if err != nil {
		t.Fatalf("Save(%s): %v", req.GetProvider(), err)
	}
	return resp.Msg.GetCredential()
}

// A Tenant with no LLM row runs the platform default; unset envs mean Gemini.
func TestProviderList_EffectiveLLM_CodeDefault(t *testing.T) {
	t.Parallel()
	eff, slots := listLLM(t, llmServer(t, newFakeProviderStore(), llmbuild.DeploymentDefault{}, nil, nil))
	if eff.GetProvider() != "gemini" || eff.GetModel() != "gemini-3.5-flash-lite" || !eff.GetPlatformDefault() {
		t.Errorf("effective_llm = %+v, want gemini / gemini-3.5-flash-lite / platform default", eff)
	}
	if slots["gemini"] == nil || slots["groq"] == nil || slots["anthropic"] == nil {
		t.Fatalf("LLM slots = %v, want gemini, groq and anthropic", slots)
	}
	if !slots["gemini"].GetInEffect() || slots["groq"].GetInEffect() || slots["anthropic"].GetInEffect() {
		t.Errorf("in_effect: gemini=%v groq=%v anthropic=%v, want gemini only",
			slots["gemini"].GetInEffect(), slots["groq"].GetInEffect(), slots["anthropic"].GetInEffect())
	}
}

// With a deployment default the row-less Tenant sees THAT provider in effect.
func TestProviderList_EffectiveLLM_DeploymentDefault(t *testing.T) {
	t.Parallel()
	eff, slots := listLLM(t, llmServer(t, newFakeProviderStore(), haikuDefault(t), map[string]string{"ANTHROPIC_API_KEY": "k"}, nil))
	if eff.GetProvider() != "anthropic" || eff.GetModel() != "claude-haiku-4-5" || !eff.GetPlatformDefault() {
		t.Errorf("effective_llm = %+v, want anthropic / claude-haiku-4-5 / platform default", eff)
	}
	if !slots["anthropic"].GetInEffect() || slots["groq"].GetInEffect() {
		t.Errorf("in_effect: groq=%v anthropic=%v, want anthropic only", slots["groq"].GetInEffect(), slots["anthropic"].GetInEffect())
	}
	if !slots["anthropic"].GetProvidedByPlatform() {
		t.Error("anthropic slot: provided_by_platform = false with ANTHROPIC_API_KEY set and no gate")
	}
}

// Saving an Anthropic key stores it write-only in its own slot WITHOUT silently
// switching the active voice LLM (#712); explicitly activating switches to it
// while leaving the Groq slot untouched.
func TestProviderSave_AnthropicSlot(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, nil, nil)
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "test-groq-secret-1111", Model: "openai/gpt-oss-20b", Activate: true})
	cred := save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Secret: "test-anthropic-secret-9999", Model: "claude-haiku-5-5"})
	if cred.GetProvider() != "anthropic" || cred.GetComponent() != "llm" || cred.GetLast4() != "9999" || !cred.GetEverSaved() || cred.GetInEffect() {
		t.Errorf("saved credential = %+v, want anthropic/llm/9999 saved and NOT in_effect", cred)
	}
	row, ok := store.configs["llm|anthropic"]
	if !ok {
		t.Fatal("no (llm, anthropic) row stored")
	}
	if string(row.CredentialsCiphertext) == "test-anthropic-secret-9999" || len(row.CredentialsCiphertext) == 0 {
		t.Error("the anthropic key must be sealed at rest")
	}
	if row.IsActive {
		t.Error("saving a key on a non-active LLM slot must leave is_active=false")
	}

	// Active voice LLM stays on Groq until explicitly activated.
	eff, slots := listLLM(t, client)
	if eff.GetProvider() != "groq" || eff.GetModel() != "openai/gpt-oss-20b" || eff.GetPlatformDefault() {
		t.Errorf("effective_llm after saving non-active anthropic key = %+v, want groq / openai/gpt-oss-20b", eff)
	}
	if !slots["groq"].GetInEffect() || slots["anthropic"].GetInEffect() {
		t.Errorf("in_effect after non-active save: groq=%v anthropic=%v, want groq only",
			slots["groq"].GetInEffect(), slots["anthropic"].GetInEffect())
	}

	// Replacing the key on the inactive Anthropic slot still does NOT switch.
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Secret: "test-anthropic-secret-8888", Model: "claude-haiku-5-5"})
	if eff, _ := listLLM(t, client); eff.GetProvider() != "groq" {
		t.Errorf("effective_llm after replacing inactive anthropic key = %+v, want groq", eff)
	}

	// Explicit activation switches the active voice LLM to Anthropic.
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Activate: true})
	eff, slots = listLLM(t, client)
	if eff.GetProvider() != "anthropic" || eff.GetModel() != "claude-haiku-5-5" || eff.GetPlatformDefault() {
		t.Errorf("effective_llm after activate = %+v, want the Tenant's anthropic / claude-haiku-5-5", eff)
	}
	if slots["groq"].GetLast4() != "1111" || slots["groq"].GetModel() != "openai/gpt-oss-20b" || slots["groq"].GetInEffect() {
		t.Errorf("groq slot = %+v, want its own key and model, not in effect", slots["groq"])
	}
	if slots["anthropic"].GetLast4() != "8888" || !slots["anthropic"].GetInEffect() {
		t.Errorf("anthropic slot = %+v, want last4 8888, in effect", slots["anthropic"])
	}
}

// Saving a key on a non-active slot while the Tenant is on the platform default
// (no active LLM row) does NOT silently switch away from the platform default
// (#712); saving a key on the deployment-default slot itself uses that key
// without switching providers.
func TestProviderSave_NonActiveKeyDoesNotLeavePlatformDefault(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, map[string]string{"GEMINI_API_KEY": "gem"}, &fakeKeyGate{allowed: true})

	// Saving Anthropic while on platform-default Gemini leaves Gemini in effect.
	save(t, client, &managementv1.SaveProviderConfigRequest{
		Slot: "voice_llm", Provider: "anthropic", Secret: "test-anthropic-secret-9999", Model: "claude-haiku-4-5",
	})
	eff, slots := listLLM(t, client)
	if eff.GetProvider() != "gemini" || !eff.GetPlatformDefault() {
		t.Errorf("effective_llm = %+v, want gemini platform default", eff)
	}
	if !slots["gemini"].GetInEffect() || slots["anthropic"].GetInEffect() || slots["anthropic"].GetLast4() != "9999" {
		t.Errorf("slots: gemini.in_effect=%v anthropic=%+v", slots["gemini"].GetInEffect(), slots["anthropic"])
	}
	if _, err := store.GetProviderConfigByComponent(context.Background(), uuid.Nil, storage.ComponentLLM); err == nil {
		t.Error("GetProviderConfigByComponent(llm) returned an inactive row; want ErrNotFound")
	}

	// Saving a key for the deployment-default slot (Gemini) activates it so the
	// tenant's own key is immediately used for the already-active provider.
	save(t, client, &managementv1.SaveProviderConfigRequest{
		Slot: "voice_llm", Provider: "gemini", Secret: "test-gemini-secret-2222",
	})
	eff, slots = listLLM(t, client)
	if eff.GetProvider() != "gemini" || eff.GetPlatformDefault() {
		t.Errorf("effective_llm after saving default provider key = %+v, want tenant's gemini", eff)
	}
	if !slots["gemini"].GetInEffect() || slots["gemini"].GetLast4() != "2222" {
		t.Errorf("gemini slot = %+v, want in_effect and last4=2222", slots["gemini"])
	}
}

// A model-only save reaches the slot it names without changing which slot is
// active (#712), and an Anthropic row with no model shows the Haiku voice
// default, not the adapter's flagship.
func TestProviderSave_ModelOnlyTargetsItsOwnSlot(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, nil, nil)
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Secret: "test-anthropic-secret-9999", Activate: true})
	if eff, _ := listLLM(t, client); eff.GetModel() != "claude-haiku-5-5" {
		t.Errorf("model-less anthropic row: effective model = %q, want claude-haiku-5-5", eff.GetModel())
	}
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "test-groq-secret-1111", Activate: true})

	cred := save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Model: "claude-haiku-4-5"})
	if cred.GetModel() != "claude-haiku-4-5" || cred.GetLast4() != "9999" || cred.GetInEffect() {
		t.Errorf("model-only save on inactive anthropic = %+v, want model claude-haiku-4-5 on kept key, still inactive", cred)
	}
	if eff, _ := listLLM(t, client); eff.GetProvider() != "groq" {
		t.Errorf("model-only save on inactive slot switched active LLM to %q, want groq", eff.GetProvider())
	}
	if got := store.configs["llm|groq"].Model; got != "" {
		t.Errorf("groq row model = %q, want it untouched", got)
	}
}

// activate switches the LLM in effect without re-entering a key.
func TestProviderSave_ActivateSwitchesLLMInEffect(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, nil, nil)
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "test-groq-secret-1111", Model: "openai/gpt-oss-20b", Activate: true})
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Secret: "test-anthropic-secret-9999", Model: "claude-haiku-4-5", Activate: true})
	sealedBefore := string(store.configs["llm|groq"].CredentialsCiphertext)

	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Activate: true})

	eff, slots := listLLM(t, client)
	if eff.GetProvider() != "groq" || eff.GetModel() != "openai/gpt-oss-20b" || eff.GetPlatformDefault() {
		t.Errorf("effective_llm = %+v, want the Tenant's groq / openai/gpt-oss-20b", eff)
	}
	if !slots["groq"].GetInEffect() || slots["anthropic"].GetInEffect() {
		t.Error("in_effect did not move to groq")
	}
	if got := store.configs["llm|groq"]; string(got.CredentialsCiphertext) != sealedBefore || got.CredentialsLast4 != "1111" {
		t.Error("activate must leave the sealed key untouched")
	}
	if got := store.configs["llm|anthropic"]; got.CredentialsLast4 != "9999" || got.Model != "claude-haiku-4-5" {
		t.Errorf("the other slot's row changed: %+v", got)
	}
}

// A Tenant on the Platform Keys can choose a provider it never saved a key
// for: the choice is a keyless row that keeps riding the platform key.
func TestProviderSave_ActivatePlatformProvidedSlot(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	env := map[string]string{"GROQ_API_KEY": "gsk", "ANTHROPIC_API_KEY": "sk-ant"}
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, env, &fakeKeyGate{allowed: true})

	cred := save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Activate: true, Model: "claude-haiku-4-5"})
	if cred.GetEverSaved() || cred.GetLast4() != "" {
		t.Errorf("a keyless choice must not read as a saved key: %+v", cred)
	}
	row := store.configs["llm|anthropic"]
	if row.CredentialsLast4 != llmbuild.EnvPlaceholderLast4 {
		t.Errorf("row last4 = %q, want the env placeholder (the adapter rides the platform key)", row.CredentialsLast4)
	}

	eff, slots := listLLM(t, client)
	if eff.GetProvider() != "anthropic" || eff.GetModel() != "claude-haiku-4-5" || eff.GetPlatformDefault() {
		t.Errorf("effective_llm = %+v, want the Tenant's own choice anthropic / claude-haiku-4-5", eff)
	}
	if !slots["anthropic"].GetInEffect() || !slots["anthropic"].GetProvidedByPlatform() {
		t.Errorf("anthropic slot = %+v, want in effect and still provided by the platform", slots["anthropic"])
	}
}

// Without a saved key and without a platform key to ride there is nothing to
// activate: no row is written.
func TestProviderSave_ActivateNeedsAKeyFromSomewhere(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		env  map[string]string
		gate *fakeKeyGate
	}{
		"deployment has no anthropic key": {map[string]string{"GROQ_API_KEY": "gsk"}, &fakeKeyGate{allowed: true}},
		"BYOK plan tenant":                {map[string]string{"ANTHROPIC_API_KEY": "sk-ant"}, &fakeKeyGate{allowed: false}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newFakeProviderStore()
			client := llmServer(t, store, llmbuild.DeploymentDefault{}, tc.env, tc.gate)
			_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{Provider: "anthropic", Activate: true}))
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("err = %v, want CodeInvalidArgument", err)
			}
			if len(store.configs) != 0 {
				t.Errorf("a refused activate wrote rows: %v", store.configs)
			}
		})
	}
}

// activate is an LLM-slot notion: on any other slot it creates nothing.
func TestProviderSave_ActivateIgnoredOffLLMSlots(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, map[string]string{"ELEVENLABS_API_KEY": "el"}, nil)
	_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{Provider: "elevenlabs", Activate: true}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || len(store.configs) != 0 {
		t.Errorf("err = %v, rows = %d; want CodeInvalidArgument and no rows", err, len(store.configs))
	}
}

// Switching the LLM in effect changes which provider the health probe reports,
// so the cached verdict (for the OTHER provider) must go with it.
func TestProviderSave_ActivateBustsHealthCache(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	srv := rpc.NewProviderServer(store, testCipher(t), nil)
	busted := 0
	srv.SetHealthInvalidator(func(uuid.UUID) { busted++ })
	client, _ := clientForServer(t, srv)
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "test-groq-secret-1111", Activate: true})
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Secret: "test-anthropic-secret-9999", Activate: true})
	before := busted

	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Activate: true})
	if busted != before+1 {
		t.Errorf("health cache busted %d times on activate, want 1", busted-before)
	}
	// A plain model-only save on the active or inactive slot keeps the verdict:
	// neither the key nor the active provider changed.
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Model: "openai/gpt-oss-20b"})
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Model: "claude-haiku-4-5"})
	if busted != before+1 {
		t.Errorf("a model-only save busted the health cache (%d extra)", busted-before-1)
	}
}

// On the PLATFORM key a Tenant may only choose a model the price table knows
// (#702 review): an unpriced id is metered at a flat fallback that is BELOW the
// real rate of an Opus-class model and far ABOVE a Haiku snapshot's, so either
// the platform or the Tenant's allowance pays for the gap. Nothing is written.
func TestProviderSave_PlatformSlotRefusesUnpricedModel(t *testing.T) {
	t.Parallel()
	env := map[string]string{"GROQ_API_KEY": "gsk", "ANTHROPIC_API_KEY": "sk-ant"}

	t.Run("activate a never-saved slot", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		client := llmServer(t, store, llmbuild.DeploymentDefault{}, env, &fakeKeyGate{allowed: true})
		_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
			Provider: "anthropic", Activate: true, Model: "claude-opus-4-1",
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("err = %v, want CodeInvalidArgument", err)
		}
		if len(store.configs) != 0 {
			t.Errorf("a refused activate wrote rows: %v", store.configs)
		}
	})

	t.Run("model change on a keyless row", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		client := llmServer(t, store, llmbuild.DeploymentDefault{}, env, &fakeKeyGate{allowed: true})
		save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Activate: true, Model: "claude-haiku-4-5"})
		_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
			Provider: "anthropic", Model: "claude-haiku-4-5-20991231",
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("err = %v, want CodeInvalidArgument", err)
		}
		if got := store.configs["llm|anthropic"].Model; got != "claude-haiku-4-5" {
			t.Errorf("stored model = %q, want the priced one kept", got)
		}
	})

	// A "secret" whose last four ARE the keyless placeholder would be stored as
	// a keyless row (it rides the platform key) by the path that takes any
	// model: it is not a key, and it is refused before anything is sealed.
	t.Run("a secret that reads as the keyless placeholder", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		client := llmServer(t, store, llmbuild.DeploymentDefault{}, env, &fakeKeyGate{allowed: true})
		_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
			Provider: "anthropic", Secret: "env", Model: "claude-opus-4-1",
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("err = %v, want CodeInvalidArgument", err)
		}
		if len(store.configs) != 0 {
			t.Errorf("a refused save wrote rows: %v", store.configs)
		}
	})

	// The operator's explicit deployment default is what a row-less Tenant
	// already runs and what the catalog lists first, priced or not: picking the
	// listed entry must save.
	t.Run("the deployment default model is accepted even unpriced", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		d, err := llmbuild.DeploymentDefaultFromEnv(func(k string) string {
			return map[string]string{
				llmbuild.EnvDefaultProvider: "anthropic",
				llmbuild.EnvDefaultModel:    "claude-sonnet-5",
				"ANTHROPIC_API_KEY":         "sk-ant",
			}[k]
		})
		if err != nil {
			t.Fatalf("deployment default: %v", err)
		}
		client := llmServer(t, store, d, env, &fakeKeyGate{allowed: true})
		save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Activate: true, Model: "claude-sonnet-5"})
		save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Model: "claude-sonnet-5"})
		_, err = client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
			Provider: "anthropic", Model: "claude-opus-4-1",
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("another unpriced model: err = %v, want CodeInvalidArgument", err)
		}
	})

	t.Run("a priced model and the default are accepted", func(t *testing.T) {
		t.Parallel()
		store := newFakeProviderStore()
		client := llmServer(t, store, llmbuild.DeploymentDefault{}, env, &fakeKeyGate{allowed: true})
		save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Activate: true})
		save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Model: "claude-haiku-5-5"})
	})
}

// A Tenant's OWN key keeps free-text model entry: its spend is its own bill.
func TestProviderSave_OwnKeyKeepsFreeTextModel(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, nil, nil)
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Secret: "sk-ant-mine-1234", Model: "claude-opus-4-1"})
	save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Model: "some-future-model"})
	if got := store.configs["llm|anthropic"].Model; got != "some-future-model" {
		t.Errorf("stored model = %q, want the free-text one", got)
	}
}

// Gemini backs two distinct BYOK slots: voice LLM (slot="voice_llm") and Image
// (slot=""). Saving, activating, and deleting the voice-LLM slot must never
// overwrite or remove the Image slot's key, and vice versa.
func TestProviderGemini_VoiceLLMSlotIsolatedFromImageSlot(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	env := map[string]string{"GEMINI_API_KEY": "platform-gemini", "GROQ_API_KEY": "platform-groq"}
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, env, &fakeKeyGate{allowed: true})

	// 1. Saving provider="gemini" with empty slot writes ONLY the Image slot.
	imgCred := save(t, client, &managementv1.SaveProviderConfigRequest{
		Provider: "gemini",
		Secret:   "test-gemini-image-key-1111",
	})
	if imgCred.GetComponent() != "image" || imgCred.GetProvider() != "gemini" || imgCred.GetLast4() != "1111" {
		t.Fatalf("image save cred = %+v, want component=image provider=gemini last4=1111", imgCred)
	}
	if _, ok := store.configs["llm|gemini"]; ok {
		t.Fatal("empty-slot gemini save wrote an llm|gemini row")
	}
	imgCiphertext := append([]byte(nil), store.configs["image|gemini"].CredentialsCiphertext...)

	// 2. Saving slot="voice_llm", provider="gemini" writes ONLY llm|gemini.
	llmCred := save(t, client, &managementv1.SaveProviderConfigRequest{
		Slot:     "voice_llm",
		Provider: "gemini",
		Secret:   "test-gemini-voice-key-2222",
		Model:    "gemini-4-hydrogen",
	})
	if llmCred.GetComponent() != "llm" || llmCred.GetProvider() != "gemini" || llmCred.GetLast4() != "2222" {
		t.Fatalf("voice_llm save cred = %+v, want component=llm provider=gemini last4=2222", llmCred)
	}
	if got := store.configs["image|gemini"]; got.CredentialsLast4 != "1111" || string(got.CredentialsCiphertext) != string(imgCiphertext) {
		t.Fatalf("voice_llm save clobbered image|gemini: %+v", got)
	}

	// 3. Saving Groq without activate keeps Gemini active; activating Groq
	//    switches to Groq, then re-activating Gemini via slot="voice_llm" switches back.
	save(t, client, &managementv1.SaveProviderConfigRequest{
		Slot:     "voice_llm",
		Provider: "groq",
		Secret:   "test-groq-voice-key-3333",
	})
	eff, _ := listLLM(t, client)
	if eff.GetProvider() != "gemini" {
		t.Fatalf("effective_llm after non-active groq save = %+v, want gemini", eff)
	}
	save(t, client, &managementv1.SaveProviderConfigRequest{
		Slot:     "voice_llm",
		Provider: "groq",
		Activate: true,
	})
	eff, _ = listLLM(t, client)
	if eff.GetProvider() != "groq" {
		t.Fatalf("effective_llm after groq activate = %+v, want groq", eff)
	}
	save(t, client, &managementv1.SaveProviderConfigRequest{
		Slot:     "voice_llm",
		Provider: "gemini",
		Activate: true,
	})
	eff, slots := listLLM(t, client)
	if eff.GetProvider() != "gemini" || eff.GetModel() != "gemini-4-hydrogen" || !slots["gemini"].GetInEffect() {
		t.Fatalf("effective_llm after gemini activate = %+v (in_effect=%v), want gemini/gemini-4-hydrogen", eff, slots["gemini"].GetInEffect())
	}
	if got := store.configs["image|gemini"]; got.CredentialsLast4 != "1111" || string(got.CredentialsCiphertext) != string(imgCiphertext) {
		t.Fatalf("voice_llm activate clobbered image|gemini: %+v", got)
	}

	// 4. Deleting slot="gemini" removes llm|gemini ONLY; image|gemini stays intact.
	if _, err := client.DeleteProviderConfig(context.Background(), connect.NewRequest(&managementv1.DeleteProviderConfigRequest{Slot: "gemini"})); err != nil {
		t.Fatalf("DeleteProviderConfig(gemini): %v", err)
	}
	if _, ok := store.configs["llm|gemini"]; ok {
		t.Fatal("llm|gemini survived DeleteProviderConfig(gemini)")
	}
	if got, ok := store.configs["image|gemini"]; !ok || got.CredentialsLast4 != "1111" || string(got.CredentialsCiphertext) != string(imgCiphertext) {
		t.Fatalf("DeleteProviderConfig(gemini) touched image|gemini: ok=%v row=%+v", ok, got)
	}

	// 5. Keyless platform activation of Gemini voice_llm does not touch image|gemini,
	//    and deleting slot="voice_llm" clears all LLM rows while keeping image|gemini.
	save(t, client, &managementv1.SaveProviderConfigRequest{
		Slot:     "voice_llm",
		Provider: "gemini",
		Model:    "gemini-4-neon",
		Activate: true,
	})
	eff, _ = listLLM(t, client)
	if eff.GetProvider() != "gemini" || eff.GetModel() != "gemini-4-neon" || eff.GetPlatformDefault() {
		t.Fatalf("effective_llm after keyless gemini activate = %+v, want explicit gemini/gemini-4-neon", eff)
	}
	if _, err := client.DeleteProviderConfig(context.Background(), connect.NewRequest(&managementv1.DeleteProviderConfigRequest{Slot: "voice_llm"})); err != nil {
		t.Fatalf("DeleteProviderConfig(voice_llm): %v", err)
	}
	for k, c := range store.configs {
		if c.Component == storage.ComponentLLM {
			t.Errorf("LLM row %s survived DeleteProviderConfig(voice_llm)", k)
		}
	}
	if got, ok := store.configs["image|gemini"]; !ok || got.CredentialsLast4 != "1111" || string(got.CredentialsCiphertext) != string(imgCiphertext) {
		t.Fatalf("DeleteProviderConfig(voice_llm) touched image|gemini: ok=%v row=%+v", ok, got)
	}
}
