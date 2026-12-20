package rpc_test

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// These tests pin the Planning Voice Model choice on the ProviderService
// (ADR-0074): the effective_planning_voice_llm read (a choice, or "same as
// planning chat"), the keyless save with its key and priced-only rules, and
// the delete that returns Planning Calls to the Planning chat's model.

const srcPlanningChat = managementv1.ChatLlmSource_CHAT_LLM_SOURCE_PLANNING_CHAT

func effectivePlanningVoice(t *testing.T, client managementv1connect.ProviderServiceClient) *managementv1.EffectiveChatLlm {
	t.Helper()
	resp, err := client.ListProviderConfigs(context.Background(), connect.NewRequest(&managementv1.ListProviderConfigsRequest{}))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	eff := resp.Msg.GetEffectivePlanningVoiceLlm()
	if eff == nil {
		t.Fatal("effective_planning_voice_llm missing")
	}
	if eff.GetProvider() == "" || eff.GetModel() == "" {
		t.Fatalf("effective_planning_voice_llm has an empty provider or model: %+v", eff)
	}
	return eff
}

func savePlanningVoice(client managementv1connect.ProviderServiceClient, provider, model, secret string) error {
	_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
		Slot: "planning_voice", Provider: provider, Model: model, Secret: secret,
	}))
	return err
}

func mustSavePlanningVoice(t *testing.T, client managementv1connect.ProviderServiceClient, provider, model string) {
	t.Helper()
	if err := savePlanningVoice(client, provider, model, ""); err != nil {
		t.Fatalf("save planning voice (%s, %q): %v", provider, model, err)
	}
}

// planningVoiceRowsOf returns the fake store's planning_voice_llm rows.
func planningVoiceRowsOf(store *fakeProviderStore) []storage.ProviderConfig {
	var out []storage.ProviderConfig
	for _, c := range store.configs {
		if c.Component == storage.ComponentPlanningVoiceLLM {
			out = append(out, c)
		}
	}
	return out
}

// With no choice a Planning Call runs what the Planning chat runs, whatever
// rung the chat is on: the read names the chat's provider, model and key under
// source PLANNING_CHAT, and stores no model of its own.
func TestProviderList_EffectivePlanningVoice_SameAsPlanningChat(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, client managementv1connect.ProviderServiceClient){
		"the chat on the deployment default": func(*testing.T, managementv1connect.ProviderServiceClient) {},
		"the chat following an own voice LLM": func(t *testing.T, client managementv1connect.ProviderServiceClient) {
			save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "groq", Secret: "test-groq-own-key-9876", Model: "qwen/qwen3-32b"})
		},
		"the chat on its own choice and key": func(t *testing.T, client managementv1connect.ProviderServiceClient) {
			mustSaveChat(t, client, "anthropic", "claude-opus-5-5", "test-anthropic-chat-only-4321")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := haikuDefault(t)
			store := newFakeProviderStore()
			client := llmServer(t, store, d, bothKeys, &fakeKeyGate{allowed: true})
			prepare(t, client)

			chat, voice := effectiveChat(t, client), effectivePlanningVoice(t, client)
			if voice.GetSource() != srcPlanningChat || voice.GetStoredModel() != "" {
				t.Errorf("source/stored_model = %v/%q, want PLANNING_CHAT and no stored model", voice.GetSource(), voice.GetStoredModel())
			}
			if voice.GetProvider() != chat.GetProvider() || voice.GetModel() != chat.GetModel() ||
				voice.GetKeySource() != chat.GetKeySource() || voice.GetKeyLast4() != chat.GetKeyLast4() {
				t.Errorf("planning voice = %s/%s key %v ••%s, want the chat's %s/%s key %v ••%s",
					voice.GetProvider(), voice.GetModel(), voice.GetKeySource(), voice.GetKeyLast4(),
					chat.GetProvider(), chat.GetModel(), chat.GetKeySource(), chat.GetKeyLast4())
			}
			// The acceptance bar: the read names what the engine resolves.
			rows, _ := store.ListProviderConfigs(context.Background(), uuid.Nil)
			if sel := d.SelectPlanningVoice(nil, rows); sel.Provider != voice.GetProvider() || sel.Model != voice.GetModel() {
				t.Errorf("the engine resolves %s/%s, the read says %s/%s", sel.Provider, sel.Model, voice.GetProvider(), voice.GetModel())
			}
		})
	}
}

// The provider options describe what CHOOSING a provider for Planning Calls
// would run: the same keys the chat's options name, the planning-voice
// defaults instead of the chat's.
func TestProviderList_PlanningVoiceProviderOptions(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	// Entitled, but the deployment only holds the Groq Platform Key.
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, map[string]string{"GROQ_API_KEY": "platform-groq"}, &fakeKeyGate{allowed: true})

	eff := effectivePlanningVoice(t, client)
	geminiOpt, groq, anthropic := chatOption(eff, "gemini"), chatOption(eff, "groq"), chatOption(eff, "anthropic")
	if geminiOpt == nil || groq == nil || anthropic == nil || len(eff.GetProviders()) != 3 {
		t.Fatalf("providers = %+v, want gemini, groq and anthropic", eff.GetProviders())
	}
	if geminiOpt.GetAvailable() || geminiOpt.GetKeySource() != keyNone || geminiOpt.GetDefaultModel() != llmbuild.DefaultPlanningVoiceModel("gemini") {
		t.Errorf("gemini option = %+v, want unavailable (no key anywhere) with the planning-voice default", geminiOpt)
	}
	if !groq.GetAvailable() || groq.GetKeySource() != keyPlatform || groq.GetDefaultModel() != llmbuild.DefaultPlanningVoiceModel("groq") {
		t.Errorf("groq option = %+v, want available on the PLATFORM key with the planning-voice default", groq)
	}
	if anthropic.GetAvailable() || anthropic.GetKeySource() != keyNone {
		t.Errorf("anthropic option = %+v, want unavailable (no key anywhere)", anthropic)
	}
	if got, want := anthropic.GetDefaultModel(), "claude-haiku-5-5"; got != want {
		t.Errorf("anthropic default model = %q, want the fast %q, not the chat default", got, want)
	}
}

// The acceptance case: a platform-plan Tenant puts Planning Calls on Anthropic
// with no model. One keyless row is written; a Planning Call then runs the
// fast default, and neither the Planning chat nor the voice LLM moves.
func TestProviderSavePlanningVoice_PlatformTenantPicksAnthropic(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})
	chatBefore := effectiveChat(t, client)
	voiceBefore, _ := listLLM(t, client)

	mustSavePlanningVoice(t, client, "anthropic", "")

	rows := planningVoiceRowsOf(store)
	if len(rows) != 1 || rows[0].Provider != "anthropic" || rows[0].Model != "" || rows[0].CredentialsLast4 != "env" {
		t.Fatalf("planning voice rows = %+v, want one keyless anthropic row with no model", rows)
	}
	eff := effectivePlanningVoice(t, client)
	if eff.GetSource() != srcChoice || eff.GetProvider() != "anthropic" || eff.GetModel() != "claude-haiku-5-5" ||
		eff.GetStoredModel() != "" || eff.GetKeySource() != keyPlatform || eff.GetKeyLast4() != "" {
		t.Errorf("effective planning voice = %+v, want CHOICE anthropic/claude-haiku-5-5 on the PLATFORM key", eff)
	}

	chatAfter := effectiveChat(t, client)
	if chatAfter.GetProvider() != chatBefore.GetProvider() || chatAfter.GetModel() != chatBefore.GetModel() || chatAfter.GetSource() != chatBefore.GetSource() {
		t.Errorf("the planning chat changed: %+v -> %+v", chatBefore, chatAfter)
	}
	voiceAfter, slots := listLLM(t, client)
	if voiceAfter.GetProvider() != voiceBefore.GetProvider() || voiceAfter.GetModel() != voiceBefore.GetModel() || slots["anthropic"].GetInEffect() {
		t.Errorf("the voice LLM changed: %+v -> %+v (anthropic in effect: %v)", voiceBefore, voiceAfter, slots["anthropic"].GetInEffect())
	}
	if len(store.chatSaves) != 0 || len(chatRowsOf(store)) != 0 {
		t.Errorf("a planning voice save wrote the chat choice: saves=%d rows=%+v", len(store.chatSaves), chatRowsOf(store))
	}
}

// A named model is stored and reported as the choice's own.
func TestProviderSavePlanningVoice_StoresTheModel(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})

	mustSavePlanningVoice(t, client, "anthropic", "claude-haiku-4-5")

	eff := effectivePlanningVoice(t, client)
	if eff.GetSource() != srcChoice || eff.GetModel() != "claude-haiku-4-5" || eff.GetStoredModel() != "claude-haiku-4-5" {
		t.Errorf("effective planning voice = %+v, want CHOICE claude-haiku-4-5 as stored model", eff)
	}
}

// The choice stores no key: a secret is refused, on every provider, and
// nothing is written.
func TestProviderSavePlanningVoice_SecretRefused(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})

	for _, provider := range []string{"anthropic", "groq", "gemini"} {
		err := savePlanningVoice(client, provider, "", "test-pasted-planning-voice-key-5555")
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s with a secret: err = %v, want InvalidArgument", provider, err)
		}
	}
	if store.planningVoiceSaves != 0 || len(store.configs) != 0 {
		t.Errorf("a refused save wrote: saves=%d configs=%+v", store.planningVoiceSaves, store.configs)
	}
}

// Only a provider a chat can be put on can run Planning Calls.
func TestProviderSavePlanningVoice_NonChatProviderRefused(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})

	for _, provider := range []string{"", "gemini", "elevenlabs", "openai"} {
		if err := savePlanningVoice(client, provider, "", ""); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("provider %q: err = %v, want InvalidArgument", provider, err)
		}
	}
	if store.planningVoiceSaves != 0 || len(store.configs) != 0 {
		t.Errorf("a refused save wrote: saves=%d configs=%+v", store.planningVoiceSaves, store.configs)
	}
}

// On the Platform Key only a priced model may be stored: an unpriced free-text
// id is refused and the stored choice is left as it was.
func TestProviderSavePlanningVoice_PlatformRefusesUnpricedModel(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})

	err := savePlanningVoice(client, "anthropic", "claude-fable-5-2", "")
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "no price on record") {
		t.Fatalf("err = %v, want InvalidArgument naming the missing price", err)
	}
	if store.planningVoiceSaves != 0 || len(planningVoiceRowsOf(store)) != 0 {
		t.Errorf("a refused save wrote: saves=%d rows=%+v", store.planningVoiceSaves, planningVoiceRowsOf(store))
	}

	mustSavePlanningVoice(t, client, "anthropic", "claude-haiku-4-5")
	if err := savePlanningVoice(client, "anthropic", "claude-fable-5-2", ""); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("model change to an unpriced model: err = %v, want InvalidArgument", err)
	}
	if rows := planningVoiceRowsOf(store); len(rows) != 1 || rows[0].Model != "claude-haiku-4-5" {
		t.Errorf("rows after a refused model change = %+v, want claude-haiku-4-5 kept", rows)
	}
}

// A key of the Tenant's own is borrowed through the chat key ladder, and on it
// a free-text model is the Tenant's own bill: its key in that provider's voice
// LLM slot, or the Planning chat's chat-only key on the same provider. The
// planning-voice row itself stays keyless either way.
func TestProviderSavePlanningVoice_OwnKeyAllowsFreeText(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prepare   func(t *testing.T, client managementv1connect.ProviderServiceClient)
		keySource managementv1.ChatLlmKeySource
		last4     string
	}{
		"the tenant's own anthropic voice key": {func(t *testing.T, client managementv1connect.ProviderServiceClient) {
			save(t, client, &managementv1.SaveProviderConfigRequest{Provider: "anthropic", Secret: "test-anthropic-own-key-1234"})
		}, keyProvider, "1234"},
		"the planning chat's chat-only anthropic key": {func(t *testing.T, client managementv1connect.ProviderServiceClient) {
			mustSaveChat(t, client, "anthropic", "", "test-anthropic-chat-only-4321")
		}, keyChat, "4321"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newFakeProviderStore()
			// No platform entitlement at all: only the Tenant's own key.
			client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: false})
			tc.prepare(t, client)

			mustSavePlanningVoice(t, client, "anthropic", "claude-fable-5-2")

			rows := planningVoiceRowsOf(store)
			if len(rows) != 1 || rows[0].Model != "claude-fable-5-2" || rows[0].CredentialsLast4 != "env" || len(rows[0].CredentialsCiphertext) != 0 {
				t.Fatalf("planning voice rows = %+v, want one keyless row naming claude-fable-5-2", rows)
			}
			eff := effectivePlanningVoice(t, client)
			if eff.GetSource() != srcChoice || eff.GetModel() != "claude-fable-5-2" || eff.GetKeySource() != tc.keySource || eff.GetKeyLast4() != tc.last4 {
				t.Errorf("effective planning voice = %+v, want claude-fable-5-2 on %v ••%s", eff, tc.keySource, tc.last4)
			}
		})
	}
}

// No key reachable for that provider: the save is refused and nothing is
// written — in particular the choice does not land on another provider's key.
func TestProviderSavePlanningVoice_NoReachableKeyRejected(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		env  map[string]string
		gate *fakeKeyGate
	}{
		"BYOK plan with only a groq key":           {bothKeys, &fakeKeyGate{allowed: false}},
		"entitled but the deployment has no key":   {map[string]string{"GROQ_API_KEY": "platform-groq"}, &fakeKeyGate{allowed: true}},
		"entitlement read fails (fails closed)":    {bothKeys, &fakeKeyGate{err: context.DeadlineExceeded}},
		"self-host with no anthropic key anywhere": {map[string]string{}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newFakeProviderStore()
			store.configs["llm|groq"] = storage.ProviderConfig{Component: storage.ComponentLLM, Provider: "groq", CredentialsLast4: "9876"}
			client := llmServer(t, store, llmbuild.DeploymentDefault{}, tc.env, tc.gate)

			err := savePlanningVoice(client, "anthropic", "", "")
			if connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("err = %v, want InvalidArgument", err)
			}
			if !strings.Contains(err.Error(), "no anthropic key is available") {
				t.Errorf("err = %v, want it to say no anthropic key is available", err)
			}
			if store.planningVoiceSaves != 0 || len(planningVoiceRowsOf(store)) != 0 {
				t.Errorf("a refused save wrote: saves=%d rows=%+v", store.planningVoiceSaves, planningVoiceRowsOf(store))
			}
		})
	}
}

// Whatever the sequence of saves, the Tenant has exactly one planning-voice
// row, and it never holds a key.
func TestProviderSavePlanningVoice_SwitchProviderLeavesOneRow(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})

	for i, step := range []struct{ provider, model string }{
		{"groq", ""},
		{"anthropic", "claude-haiku-4-5"},
		{"anthropic", ""},
		{"groq", "openai/gpt-oss-20b"},
	} {
		mustSavePlanningVoice(t, client, step.provider, step.model)
		rows := planningVoiceRowsOf(store)
		if len(rows) != 1 || rows[0].Provider != step.provider || rows[0].Model != step.model || rows[0].CredentialsLast4 != "env" {
			t.Fatalf("step %d: planning voice rows = %+v, want exactly one keyless row on %s naming %q", i, rows, step.provider, step.model)
		}
	}
}

// Delete returns Planning Calls to "same as planning chat" and touches nothing
// else: the chat choice and its key stay.
func TestProviderDeletePlanningVoice_BackToSameAsPlanningChat(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})
	mustSaveChat(t, client, "anthropic", "claude-opus-5-5", "test-anthropic-chat-only-4321")
	mustSavePlanningVoice(t, client, "groq", "")

	for i := range 2 {
		if err := deleteChat(client, "planning_voice"); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
	if store.planningVoiceDeletes != 2 || store.chatDeletes != 0 {
		t.Errorf("store deletes: planning voice %d, chat %d — want 2 and 0", store.planningVoiceDeletes, store.chatDeletes)
	}
	if rows := planningVoiceRowsOf(store); len(rows) != 0 {
		t.Errorf("planning voice rows left: %+v", rows)
	}
	if rows := chatRowsOf(store); len(rows) != 1 || rows[0].CredentialsLast4 != "4321" {
		t.Errorf("chat rows after the delete = %+v, want the chat choice and its key kept", rows)
	}
	eff := effectivePlanningVoice(t, client)
	if eff.GetSource() != srcPlanningChat || eff.GetProvider() != "anthropic" || eff.GetModel() != "claude-opus-5-5" || eff.GetKeySource() != keyChat {
		t.Errorf("effective planning voice after delete = %+v, want PLANNING_CHAT anthropic/claude-opus-5-5 on the chat key", eff)
	}
}

// A slot the server does not know is refused on both writes, rather than read
// as a provider key save or as one of the choices.
func TestProviderPlanningVoice_UnknownSlotStillRejected(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	client := llmServer(t, store, llmbuild.DeploymentDefault{}, bothKeys, &fakeKeyGate{allowed: true})

	for _, slot := range []string{"planning", "planning_voice_llm", "voice"} {
		_, err := client.SaveProviderConfig(context.Background(), connect.NewRequest(&managementv1.SaveProviderConfigRequest{
			Slot: slot, Provider: "groq",
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("save with slot %q: err = %v, want InvalidArgument", slot, err)
		}
		if err := deleteChat(client, slot); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("delete of slot %q: err = %v, want InvalidArgument", slot, err)
		}
	}
	if store.planningVoiceSaves != 0 || store.planningVoiceDeletes != 0 || len(store.configs) != 0 {
		t.Errorf("refused writes reached the store: saves=%d deletes=%d configs=%+v",
			store.planningVoiceSaves, store.planningVoiceDeletes, store.configs)
	}
}

// A planning-voice save or delete leaves the provider-health cache alone: the
// health read has no entry for it.
func TestProviderSavePlanningVoice_KeepsHealthCache(t *testing.T) {
	t.Parallel()
	store := newFakeProviderStore()
	srv := rpc.NewProviderServer(store, testCipher(t), nil)
	srv.SetEnvLookupForTest(func(k string) string { return bothKeys[k] })
	busts := 0
	srv.SetHealthInvalidator(func(uuid.UUID) { busts++ })
	client, _ := clientForServer(t, srv)

	mustSavePlanningVoice(t, client, "anthropic", "")
	if err := deleteChat(client, "planning_voice"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if busts != 0 {
		t.Errorf("health busts after a planning voice save and delete = %d, want 0", busts)
	}
}
