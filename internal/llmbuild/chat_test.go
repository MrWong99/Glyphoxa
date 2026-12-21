package llmbuild

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/groq"
)

func TestDefaultChatModel(t *testing.T) {
	t.Parallel()
	for id, want := range map[string]string{
		anthropic.ProviderID: "claude-sonnet-5-5",
		groq.ProviderID:      "openai/gpt-oss-120b",
		gemini.ProviderID:    "gemini-4-hydrogen",
		"":                   "gemini-4-hydrogen",
	} {
		if got := DefaultChatModel(id); got != want {
			t.Errorf("DefaultChatModel(%q) = %q, want %q", id, got, want)
		}
	}
}

// A chat default can run on the Platform Key with nobody naming it, so each one
// needs a price row: an unpriced model is refused there, and a model-less chat
// choice would then be unusable for exactly the Tenants it is meant for.
func TestDefaultChatModelsArePriced(t *testing.T) {
	t.Parallel()
	for provider := range platformKeyEnv {
		model := DefaultChatModel(provider)
		if !spend.LLMPriced(observe.Provider(provider), model) {
			t.Errorf("chat default (%s, %s) has no price row in internal/spend/prices.go", provider, model)
		}
	}
}

func TestChatProviders(t *testing.T) {
	t.Parallel()
	wantProviders := []string{gemini.ProviderID, groq.ProviderID, anthropic.ProviderID}
	if !reflect.DeepEqual(ChatProviders, wantProviders) {
		t.Errorf("ChatProviders = %v, want %v", ChatProviders, wantProviders)
	}
	for _, p := range ChatProviders {
		if _, ok := PlatformKeyEnv(p); !ok {
			t.Errorf("chat provider %q is not one New can build", p)
		}
		if !IsChatProvider(p) {
			t.Errorf("IsChatProvider(%q) = false", p)
		}
	}
	for _, p := range []string{"", "openai", "elevenlabs"} {
		if IsChatProvider(p) {
			t.Errorf("IsChatProvider(%q) = true", p)
		}
	}
}

func TestNewChat_UnknownProviderErrors(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"", "no-such-provider"} {
		if p, err := NewChat(id, ""); err == nil {
			t.Errorf("NewChat(%q) = %v, want an error", id, p)
		}
	}
}

func TestNewChat_BuildsEachProvider(t *testing.T) {
	t.Parallel()
	for id := range platformKeyEnv {
		p, err := NewChat(id, "k")
		if err != nil || p == nil {
			t.Errorf("NewChat(%q) = (%v, %v), want a provider", id, p, err)
		}
	}
}

// NewChat and New differ in exactly one thing: the Anthropic client's thinking
// policy. The chat one reasons at effort medium on the chat default; the voice
// one (New) keeps the voice policy, so a Voice Session's requests are the ones
// they were. Dropping WithThinkingFor from NewChat fails here.
func TestNewChat_AnthropicThinksUnderTheChatPolicy(t *testing.T) {
	t.Parallel()
	policyOf := func(build func(string, string) (llm.Provider, error)) func(string) anthropic.Thinking {
		t.Helper()
		p, err := build(anthropic.ProviderID, "k")
		if err != nil {
			t.Fatalf("build anthropic: %v", err)
		}
		client, ok := p.(*anthropic.Client)
		if !ok {
			t.Fatalf("anthropic provider is %T, want *anthropic.Client", p)
		}
		return client.ThinkingFor
	}
	chat, voice := policyOf(NewChat), policyOf(New)
	medium := anthropic.Thinking{Mode: anthropic.ThinkingAdaptive, Effort: "medium"}

	for _, model := range []string{DefaultChatModel(anthropic.ProviderID), "claude-opus-5-5", "claude-haiku-5-5"} {
		if got := chat(model); got != medium {
			t.Errorf("chat policy for %s = %+v, want adaptive at effort medium", model, got)
		}
	}
	if got := chat("claude-haiku-4-5"); got != (anthropic.Thinking{}) {
		t.Errorf("chat policy for claude-haiku-4-5 = %+v, want nothing sent", got)
	}
	// Voice is untouched: Haiku 5.5 at effort low, nothing for any other model.
	if got := voice("claude-haiku-5-5"); got != (anthropic.Thinking{Mode: anthropic.ThinkingAdaptive, Effort: "low"}) {
		t.Errorf("voice policy for claude-haiku-5-5 = %+v, want adaptive at effort low", got)
	}
	if got := voice("claude-sonnet-5-5"); got != (anthropic.Thinking{}) {
		t.Errorf("voice policy for claude-sonnet-5-5 = %+v, want nothing sent", got)
	}
}

// row builds a Provider Config for the SelectChat table. age orders rows: a
// smaller age is a more recent updated_at.
func row(component storage.Component, provider, model, last4 string, age time.Duration) storage.ProviderConfig {
	return storage.ProviderConfig{
		ID:               uuid.New(),
		Component:        component,
		Provider:         provider,
		Model:            model,
		CredentialsLast4: last4,
		UpdatedAt:        time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC).Add(-age),
	}
}

func TestSelectChat(t *testing.T) {
	t.Parallel()
	anthropicDefault, err := DeploymentDefaultFromEnv(env(map[string]string{
		EnvDefaultProvider: "anthropic", EnvDefaultModel: "claude-haiku-5-5", anthropic.APIKeyEnv: "k",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var groqDefault DeploymentDefault

	voiceAnthropicKeyed := row(storage.ComponentLLM, "anthropic", "", "1234", time.Hour)
	voiceAnthropicKeyed.IsActive = true
	voiceAnthropicInactive := row(storage.ComponentLLM, "anthropic", "claude-opus-5-5", "4321", time.Second)
	voiceGroqKeyed := row(storage.ComponentLLM, "groq", "", "9999", time.Hour)
	voiceGroqKeyed.IsActive = true
	voiceGroqKeyless := row(storage.ComponentLLM, "groq", "qwen/qwen3-32b", "env", time.Hour)
	voiceGroqKeyless.IsActive = true
	chatAnthropicKeyless := row(storage.ComponentChatLLM, "anthropic", "", "env", time.Minute)
	chatAnthropicKeyed := row(storage.ComponentChatLLM, "anthropic", "", "4321", time.Minute)
	chatAnthropicOpus := row(storage.ComponentChatLLM, "anthropic", "claude-opus-5-5", "env", time.Minute)
	chatGroqOld := row(storage.ComponentChatLLM, "groq", "qwen/qwen3-32b", "env", 2*time.Hour)
	chatGroqKeyless := row(storage.ComponentChatLLM, "groq", "", "env", time.Minute)
	butlerRow := row(storage.ComponentChatLLM, "groq", "openai/gpt-oss-20b", "5555", 3*time.Hour)

	type want struct {
		provider, model string
		source          ChatSource
		keySource       ChatKeySource
		keyConfig       *storage.ProviderConfig // nil = the Platform Key
		keyComponent    storage.Component
	}
	for _, tc := range []struct {
		name    string
		d       DeploymentDefault
		bound   *storage.ProviderConfig
		configs []storage.ProviderConfig
		want    want
	}{
		{
			name: "(a) no rows: the deployment default on the platform key",
			d:    anthropicDefault,
			want: want{"anthropic", "claude-haiku-5-5", ChatSourceDefault, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "(b) only a keyed anthropic llm row without a model: same as voice",
			d:       groqDefault,
			configs: []storage.ProviderConfig{voiceAnthropicKeyed},
			want:    want{"anthropic", "claude-haiku-5-5", ChatSourceVoice, ChatKeyProvider, &voiceAnthropicKeyed, storage.ComponentLLM},
		},
		{
			name:    "(c) keyless chat choice borrows the key in that provider's LLM slot",
			d:       groqDefault,
			configs: []storage.ProviderConfig{chatAnthropicKeyless, voiceAnthropicKeyed},
			want:    want{"anthropic", "claude-sonnet-5-5", ChatSourceChoice, ChatKeyProvider, &voiceAnthropicKeyed, storage.ComponentLLM},
		},
		{
			name:    "(d) keyless chat choice with voice on another provider: platform key, never the other provider",
			d:       groqDefault,
			configs: []storage.ProviderConfig{chatAnthropicKeyless, voiceGroqKeyed},
			want:    want{"anthropic", "claude-sonnet-5-5", ChatSourceChoice, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "(e) the chat row's own key wins over the provider slot",
			d:       groqDefault,
			configs: []storage.ProviderConfig{chatAnthropicKeyed, voiceAnthropicKeyed},
			want:    want{"anthropic", "claude-sonnet-5-5", ChatSourceChoice, ChatKeyChat, &chatAnthropicKeyed, storage.ComponentChatLLM},
		},
		{
			name:    "(f) an explicit chat model is kept",
			d:       groqDefault,
			configs: []storage.ProviderConfig{chatAnthropicOpus},
			want:    want{"anthropic", "claude-opus-5-5", ChatSourceChoice, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "(g) two chat rows: the newest wins",
			d:       groqDefault,
			configs: []storage.ProviderConfig{chatGroqOld, chatAnthropicOpus},
			want:    want{"anthropic", "claude-opus-5-5", ChatSourceChoice, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "(h) the Butler-bound row wins over everything",
			d:       anthropicDefault,
			bound:   &butlerRow,
			configs: []storage.ProviderConfig{chatAnthropicKeyed, voiceAnthropicKeyed},
			want:    want{"groq", "openai/gpt-oss-20b", ChatSourceButler, ChatKeyChat, &butlerRow, storage.ComponentChatLLM},
		},
		{
			name: "(i) an llm row with last4 env or empty is not a key",
			d:    groqDefault,
			configs: []storage.ProviderConfig{
				chatAnthropicKeyless,
				row(storage.ComponentLLM, "anthropic", "", "env", time.Hour),
				row(storage.ComponentLLM, "anthropic", "", "", 2*time.Hour),
			},
			want: want{"anthropic", "claude-sonnet-5-5", ChatSourceChoice, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "(j) chat on groq under an anthropic deployment default: the groq default model",
			d:       anthropicDefault,
			configs: []storage.ProviderConfig{chatGroqKeyless},
			want:    want{"groq", groq.DefaultModel, ChatSourceChoice, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "a chat choice on the deployment-default provider takes the CHAT default, not the deployment model",
			d:       anthropicDefault,
			configs: []storage.ProviderConfig{chatAnthropicKeyless},
			want:    want{"anthropic", "claude-sonnet-5-5", ChatSourceChoice, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "same as voice on an env-placeholder llm row rides the platform key",
			d:       groqDefault,
			configs: []storage.ProviderConfig{voiceGroqKeyless},
			want:    want{"groq", "qwen/qwen3-32b", ChatSourceVoice, ChatKeyPlatform, nil, storage.ComponentLLM},
		},
		{
			name:    "inactive llm row is ignored by same-as-voice (#712) — falls back to active row",
			d:       groqDefault,
			configs: []storage.ProviderConfig{voiceGroqKeyed, voiceAnthropicInactive},
			want:    want{"groq", groq.DefaultModel, ChatSourceVoice, ChatKeyProvider, &voiceGroqKeyed, storage.ComponentLLM},
		},
		{
			name:    "only inactive llm row falls through to deployment default (#712)",
			d:       groqDefault,
			configs: []storage.ProviderConfig{voiceAnthropicInactive},
			want:    want{"gemini", gemini.DefaultModel, ChatSourceDefault, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "keyless chat choice still borrows a saved key from an inactive llm row (#712)",
			d:       groqDefault,
			configs: []storage.ProviderConfig{chatAnthropicKeyless, voiceGroqKeyed, voiceAnthropicInactive},
			want:    want{"anthropic", "claude-sonnet-5-5", ChatSourceChoice, ChatKeyProvider, &voiceAnthropicInactive, storage.ComponentLLM},
		},
		{
			name: "other components never take part",
			d:    groqDefault,
			configs: []storage.ProviderConfig{
				row(storage.ComponentTTS, "elevenlabs", "", "7777", time.Second),
				row(storage.ComponentImage, "gemini", "", "8888", time.Second),
			},
			want: want{"gemini", gemini.DefaultModel, ChatSourceDefault, ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.d.SelectChat(tc.bound, tc.configs)
			if got.Provider == "" || got.Model == "" {
				t.Fatalf("provider/model empty: %+v", got)
			}
			if got.Provider != tc.want.provider || got.Model != tc.want.model {
				t.Errorf("resolved %s/%s, want %s/%s", got.Provider, got.Model, tc.want.provider, tc.want.model)
			}
			if got.Source != tc.want.source {
				t.Errorf("source = %q, want %q", got.Source, tc.want.source)
			}
			if got.KeySource != tc.want.keySource {
				t.Errorf("key source = %q, want %q", got.KeySource, tc.want.keySource)
			}
			if got.KeyComponent != tc.want.keyComponent {
				t.Errorf("key component = %q, want %q", got.KeyComponent, tc.want.keyComponent)
			}
			// A platform-key resolution must hand ResolveKey something it reads
			// as "no saved key": nil, or a row carrying the env placeholder.
			if tc.want.keyConfig == nil {
				if key, err := ResolveKey(nil, got.KeyConfig, got.KeyComponent); err != nil || key != "" {
					t.Errorf("platform rung resolved key %q, err %v; want the env fallback", key, err)
				}
				return
			}
			if got.KeyConfig == nil || got.KeyConfig.ID != tc.want.keyConfig.ID {
				t.Errorf("key config = %+v, want row %s", got.KeyConfig, tc.want.keyConfig.ID)
			}
		})
	}
}

// Two rows written in the same instant resolve by id, the tie-break of
// storage.GetProviderConfigByComponent (updated_at DESC, id DESC), whatever
// order the slice lists them in.
func TestSelectChat_TieBreaksOnID(t *testing.T) {
	t.Parallel()
	low := row(storage.ComponentChatLLM, "groq", "", "env", time.Minute)
	high := row(storage.ComponentChatLLM, "anthropic", "", "env", time.Minute)
	low.ID = uuid.MustParse("00000000-0000-0000-0000-000000000001")
	high.ID = uuid.MustParse("ffffffff-0000-0000-0000-000000000001")
	var d DeploymentDefault
	for _, configs := range [][]storage.ProviderConfig{{low, high}, {high, low}} {
		if got := d.SelectChat(nil, configs); got.Provider != "anthropic" {
			t.Errorf("SelectChat picked %q, want the higher id (anthropic)", got.Provider)
		}
	}
}

// ChatKeyFor also answers for a provider the Tenant has NOT chosen: the
// Configuration screen labels each option with the key it would run on.
func TestChatKeyFor_UnchosenProvider(t *testing.T) {
	t.Parallel()
	chat := row(storage.ComponentChatLLM, "groq", "", "1111", time.Minute)
	voice := row(storage.ComponentLLM, "anthropic", "", "2222", time.Hour)
	configs := []storage.ProviderConfig{chat, voice}

	if src, cfg, _ := ChatKeyFor("groq", configs); src != ChatKeyChat || cfg == nil || cfg.ID != chat.ID {
		t.Errorf("groq: %q %+v, want the chat row's own key", src, cfg)
	}
	// The chat-only Groq key must not be offered to Anthropic.
	if src, cfg, comp := ChatKeyFor("anthropic", configs); src != ChatKeyProvider || cfg == nil || cfg.ID != voice.ID || comp != storage.ComponentLLM {
		t.Errorf("anthropic: %q %+v %q, want the tenant's anthropic llm key", src, cfg, comp)
	}
	if src, cfg, _ := ChatKeyFor("gemini", configs); src != ChatKeyPlatform || cfg != nil {
		t.Errorf("gemini: %q %+v, want the platform rung", src, cfg)
	}
}

func TestDefaultPlanningVoiceModel(t *testing.T) {
	t.Parallel()
	// The fast model of each provider, not its chat default (ADR-0074).
	for id, want := range map[string]string{
		anthropic.ProviderID: "claude-haiku-5-5",
		groq.ProviderID:      groq.DefaultModel,
		gemini.ProviderID:    gemini.DefaultModel,
		"":                   gemini.DefaultModel,
	} {
		if got := DefaultPlanningVoiceModel(id); got != want {
			t.Errorf("DefaultPlanningVoiceModel(%q) = %q, want %q", id, got, want)
		}
	}
}

// A planning-voice default can run on the Platform Key with nobody naming it,
// exactly like a chat default: an unpriced one is refused there, and a
// model-less choice would end every Planning Call it is meant to speed up.
func TestDefaultPlanningVoiceModelsArePriced(t *testing.T) {
	t.Parallel()
	for provider := range platformKeyEnv {
		model := DefaultPlanningVoiceModel(provider)
		if !spend.LLMPriced(observe.Provider(provider), model) {
			t.Errorf("planning-voice default (%s, %s) has no price row in internal/spend/prices.go", provider, model)
		}
	}
}

// SelectPlanningVoice is SelectChat with one rung in front (ADR-0074): the
// Tenant's Planning Voice Model choice. Without that row the two must agree
// on every rung, field for field; with it the choice decides provider and
// model and borrows the key a chat choice on that provider would run on.
func TestSelectPlanningVoice_Ladder(t *testing.T) {
	t.Parallel()
	anthropicDefault, err := DeploymentDefaultFromEnv(env(map[string]string{
		EnvDefaultProvider: "anthropic", EnvDefaultModel: "claude-haiku-5-5", anthropic.APIKeyEnv: "k",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var groqDefault DeploymentDefault

	voiceAnthropicKeyed := row(storage.ComponentLLM, "anthropic", "", "1234", time.Hour)
	voiceAnthropicKeyed.IsActive = true
	voiceGroqKeyed := row(storage.ComponentLLM, "groq", "", "9999", time.Hour)
	voiceGroqKeyed.IsActive = true
	chatAnthropicKeyed := row(storage.ComponentChatLLM, "anthropic", "", "4321", time.Minute)
	chatAnthropicOpus := row(storage.ComponentChatLLM, "anthropic", "claude-opus-5-5", "env", time.Minute)
	butlerRow := row(storage.ComponentChatLLM, "groq", "openai/gpt-oss-20b", "5555", 3*time.Hour)

	t.Run("no planning-voice row: identical to SelectChat on every rung", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			d       DeploymentDefault
			bound   *storage.ProviderConfig
			configs []storage.ProviderConfig
			source  ChatSource
		}{
			{"the Butler-bound row", anthropicDefault, &butlerRow, []storage.ProviderConfig{chatAnthropicKeyed, voiceAnthropicKeyed}, ChatSourceButler},
			{"the chat choice", groqDefault, nil, []storage.ProviderConfig{chatAnthropicOpus, voiceGroqKeyed}, ChatSourceChoice},
			{"same as voice", groqDefault, nil, []storage.ProviderConfig{voiceAnthropicKeyed}, ChatSourceVoice},
			{"the deployment default", anthropicDefault, nil, nil, ChatSourceDefault},
			{"the deployment default beside other components", groqDefault, nil, []storage.ProviderConfig{
				row(storage.ComponentTTS, "elevenlabs", "", "7777", time.Second),
			}, ChatSourceDefault},
		} {
			want := tc.d.SelectChat(tc.bound, tc.configs)
			if want.Source != tc.source {
				t.Fatalf("%s: SelectChat source = %q, want %q (the case does not cover its rung)", tc.name, want.Source, tc.source)
			}
			if got := tc.d.SelectPlanningVoice(tc.bound, tc.configs); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: SelectPlanningVoice = %+v, want SelectChat's %+v", tc.name, got, want)
			}
		}
	})

	type want struct {
		provider, model, storedModel string
		keySource                    ChatKeySource
		keyConfig                    *storage.ProviderConfig // nil = the Platform Key
		keyComponent                 storage.Component
	}
	pvAnthropic := row(storage.ComponentPlanningVoiceLLM, "anthropic", "", "env", time.Second)
	pvAnthropicSonnet := row(storage.ComponentPlanningVoiceLLM, "anthropic", "claude-sonnet-5-5", "env", time.Second)
	pvGroq := row(storage.ComponentPlanningVoiceLLM, "groq", "", "env", time.Second)
	pvGroqOld := row(storage.ComponentPlanningVoiceLLM, "groq", "qwen/qwen3-32b", "env", 2*time.Hour)
	// A planning-voice row never stores a key (storage.SavePlanningVoiceLLMChoice);
	// should one ever carry a last4 that looks saved, it is still not a rung.
	pvAnthropicLooksKeyed := row(storage.ComponentPlanningVoiceLLM, "anthropic", "", "7777", time.Second)

	for _, tc := range []struct {
		name    string
		d       DeploymentDefault
		bound   *storage.ProviderConfig
		configs []storage.ProviderConfig
		want    want
	}{
		{
			name:    "a choice without a model runs the provider's planning-voice default",
			d:       groqDefault,
			configs: []storage.ProviderConfig{pvAnthropic},
			want:    want{"anthropic", "claude-haiku-5-5", "", ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "a stored model is kept",
			d:       groqDefault,
			configs: []storage.ProviderConfig{pvAnthropicSonnet},
			want:    want{"anthropic", "claude-sonnet-5-5", "claude-sonnet-5-5", ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "on the deployment-default provider it still takes the planning-voice default, not the deployment model",
			d:       anthropicDefault,
			configs: []storage.ProviderConfig{pvGroq},
			want:    want{"groq", groq.DefaultModel, "", ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "key rung 1: a chat-only key on the same provider",
			d:       groqDefault,
			configs: []storage.ProviderConfig{pvAnthropic, chatAnthropicKeyed, voiceAnthropicKeyed},
			want:    want{"anthropic", "claude-haiku-5-5", "", ChatKeyChat, &chatAnthropicKeyed, storage.ComponentChatLLM},
		},
		{
			name:    "key rung 2: the Tenant's key in that provider's LLM slot",
			d:       groqDefault,
			configs: []storage.ProviderConfig{pvAnthropic, chatAnthropicOpus, voiceAnthropicKeyed},
			want:    want{"anthropic", "claude-haiku-5-5", "", ChatKeyProvider, &voiceAnthropicKeyed, storage.ComponentLLM},
		},
		{
			name:    "key rung 3: the Platform Key of the same provider, never another provider's key",
			d:       groqDefault,
			configs: []storage.ProviderConfig{pvGroq, chatAnthropicKeyed, voiceAnthropicKeyed},
			want:    want{"groq", groq.DefaultModel, "", ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "the choice wins over the chat choice and the Butler-bound row",
			d:       anthropicDefault,
			bound:   &butlerRow,
			configs: []storage.ProviderConfig{chatAnthropicOpus, pvGroq, voiceGroqKeyed},
			want:    want{"groq", groq.DefaultModel, "", ChatKeyProvider, &voiceGroqKeyed, storage.ComponentLLM},
		},
		{
			name:    "two planning-voice rows: the newest wins",
			d:       groqDefault,
			configs: []storage.ProviderConfig{pvGroqOld, pvAnthropicSonnet},
			want:    want{"anthropic", "claude-sonnet-5-5", "claude-sonnet-5-5", ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
		{
			name:    "the planning-voice row itself is never a key rung",
			d:       groqDefault,
			configs: []storage.ProviderConfig{pvAnthropicLooksKeyed},
			want:    want{"anthropic", "claude-haiku-5-5", "", ChatKeyPlatform, nil, storage.ComponentChatLLM},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.d.SelectPlanningVoice(tc.bound, tc.configs)
			if got.Source != ChatSourcePlanningVoice {
				t.Fatalf("source = %q, want %q", got.Source, ChatSourcePlanningVoice)
			}
			if got.Provider != tc.want.provider || got.Model != tc.want.model {
				t.Errorf("resolved %s/%s, want %s/%s", got.Provider, got.Model, tc.want.provider, tc.want.model)
			}
			if got.StoredModel != tc.want.storedModel {
				t.Errorf("stored model = %q, want %q", got.StoredModel, tc.want.storedModel)
			}
			if got.KeySource != tc.want.keySource {
				t.Errorf("key source = %q, want %q", got.KeySource, tc.want.keySource)
			}
			if got.KeyComponent != tc.want.keyComponent {
				t.Errorf("key component = %q, want %q", got.KeyComponent, tc.want.keyComponent)
			}
			// The platform rung hands ResolveKey nothing to decrypt.
			if tc.want.keyConfig == nil {
				if got.KeyConfig != nil {
					t.Errorf("key config = %+v, want none (the Platform Key)", got.KeyConfig)
				}
				if key, err := ResolveKey(nil, got.KeyConfig, got.KeyComponent); err != nil || key != "" {
					t.Errorf("platform rung resolved key %q, err %v; want the env fallback", key, err)
				}
				return
			}
			if got.KeyConfig == nil || got.KeyConfig.ID != tc.want.keyConfig.ID {
				t.Errorf("key config = %+v, want row %s", got.KeyConfig, tc.want.keyConfig.ID)
			}
		})
	}

	// A row naming a provider no chat can be put on is not a choice this
	// binary can run: the resolution is the Planning chat's, as if it were
	// not there.
	t.Run("a row naming a non-chat provider is ignored", func(t *testing.T) {
		t.Parallel()
		for _, provider := range []string{"openai", "some-later-provider", ""} {
			stray := row(storage.ComponentPlanningVoiceLLM, provider, "some-model", "env", time.Second)
			for _, configs := range [][]storage.ProviderConfig{
				{stray},
				{stray, chatAnthropicOpus, voiceGroqKeyed},
				{stray, voiceAnthropicKeyed},
			} {
				want := groqDefault.SelectChat(nil, configs)
				if got := groqDefault.SelectPlanningVoice(nil, configs); !reflect.DeepEqual(got, want) {
					t.Errorf("provider %q: SelectPlanningVoice = %+v, want SelectChat's %+v", provider, got, want)
				}
			}
		}
	})
}

// A planning-voice row is invisible to the Planning chat itself: SelectChat
// and ChatKeyFor resolve exactly as they do without it.
func TestSelectChat_IgnoresThePlanningVoiceRow(t *testing.T) {
	t.Parallel()
	pv := row(storage.ComponentPlanningVoiceLLM, "anthropic", "claude-opus-5-5", "7777", time.Second)
	voice := row(storage.ComponentLLM, "groq", "", "9999", time.Hour)
	var d DeploymentDefault

	with, without := []storage.ProviderConfig{pv, voice}, []storage.ProviderConfig{voice}
	got, want := d.SelectChat(nil, with), d.SelectChat(nil, without)
	if got.Provider != want.Provider || got.Model != want.Model || got.Source != want.Source || got.KeySource != want.KeySource {
		t.Errorf("SelectChat with a planning-voice row = %+v, want %+v", got, want)
	}
	if src, cfg, _ := ChatKeyFor("anthropic", with); src != ChatKeyPlatform || cfg != nil {
		t.Errorf("ChatKeyFor(anthropic) = %q %+v, want the platform rung: a planning-voice row holds no key", src, cfg)
	}
}
