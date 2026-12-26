package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/websearch"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	llmanthropic "github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	llmgemini "github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/groq"
)

// TestWebSearchBackend_Parse pins GLYPHOXA_WEB_SEARCH_BACKEND (ADR-0071): blank
// and "auto" pick the backend that exists, "off" disables the feature, and a
// typo is OFF plus an error to log. A typo must never switch a paid feature on.
func TestWebSearchBackend_Parse(t *testing.T) {
	for _, c := range []struct {
		val     string
		want    websearch.Backend
		wantErr bool
	}{
		{"", websearch.BackendAuto, false},
		{"auto", websearch.BackendAuto, false},
		{" Auto ", websearch.BackendAuto, false},
		{"gemini", websearch.BackendGemini, false},
		{"GEMINI", websearch.BackendGemini, false},
		{" Gemini ", websearch.BackendGemini, false},
		{"anthropic", websearch.BackendAnthropic, false},
		{"ANTHROPIC", websearch.BackendAnthropic, false},
		{"off", websearch.BackendOff, false},
		{"Off", websearch.BackendOff, false},
		{"on", websearch.BackendOff, true},
		{"true", websearch.BackendOff, true},
		{"brave", websearch.BackendOff, true},
		{"antropic", websearch.BackendOff, true},
		{"gemni", websearch.BackendOff, true},
	} {
		got, err := webSearchBackend(envMap(map[string]string{"GLYPHOXA_WEB_SEARCH_BACKEND": c.val}))
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("webSearchBackend(%q) = %q, %v; want %q, error %v", c.val, got, err, c.want, c.wantErr)
		}
	}
	if got, err := webSearchBackend(envMap(nil)); got != websearch.BackendAuto || err != nil {
		t.Errorf("unset = %q, %v; want auto", got, err)
	}
}

// llmConfigStore is a Tenant's Provider Config rows by Component.
type llmConfigStore struct {
	rows map[storage.Component]storage.ProviderConfig
	err  error
	// asked records the Components read, so a test can prove only `llm` is.
	asked []storage.Component
}

func (s *llmConfigStore) GetProviderConfigByComponent(_ context.Context, _ uuid.UUID, c storage.Component) (storage.ProviderConfig, error) {
	s.asked = append(s.asked, c)
	if s.err != nil {
		return storage.ProviderConfig{}, s.err
	}
	row, ok := s.rows[c]
	if !ok {
		return storage.ProviderConfig{}, storage.ErrNotFound
	}
	return row, nil
}

// keyGate is a scripted platform-key entitlement.
type keyGate struct {
	allowed bool
	err     error
	calls   int
}

func (g *keyGate) PlatformKeyAllowed(context.Context, uuid.UUID) (bool, error) {
	g.calls++
	return g.allowed, g.err
}

func testCipher(t *testing.T) *crypto.Cipher {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	c, err := crypto.New(key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func savedLLMKey(t *testing.T, cipher *crypto.Cipher, provider, key string) *llmConfigStore {
	t.Helper()
	ct, err := cipher.Seal([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	return &llmConfigStore{rows: map[storage.Component]storage.ProviderConfig{
		storage.ComponentLLM: {Provider: provider, CredentialsCiphertext: ct, CredentialsLast4: crypto.Last4(key)},
	}}
}

// TestNewWebSearchKeys pins which key the Butler's web search runs on, per
// Tenant shape (ADR-0071). The values are fabricated test strings.
func TestNewWebSearchKeys(t *testing.T) {
	const platformKey = "test-platform-anthropic-key"
	const tenantKey = "test-tenant-anthropic-key"
	const groqKey = "test-tenant-groq-key"
	ctx := context.Background()
	tenant := uuid.New()

	t.Run("saved Anthropic key: the Tenant's own, ungated", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		cipher := testCipher(t)
		gate := &keyGate{allowed: false}
		store := savedLLMKey(t, cipher, llmanthropic.ProviderID, tenantKey)
		got, err := newWebSearchKeys(store, cipher, gate)(ctx, tenant)
		if err != nil || got != tenantKey {
			t.Fatalf("key resolved wrongly (err %v): want the Tenant's saved key", err)
		}
		if gate.calls != 0 {
			t.Error("a Tenant's own key must not consult the platform-key entitlement")
		}
		if len(store.asked) != 1 || store.asked[0] != storage.ComponentLLM {
			t.Errorf("read Components %v, want only llm (web search is not a Component)", store.asked)
		}
	})

	t.Run("saved Anthropic key without the cipher: loud error, no env fallback", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		store := savedLLMKey(t, testCipher(t), llmanthropic.ProviderID, tenantKey)
		got, err := newWebSearchKeys(store, nil, nil)(ctx, tenant)
		if err == nil || got != "" {
			t.Fatalf("got a key and err %v, want an error and no key", err)
		}
		if errors.Is(err, websearch.ErrNotConfigured) {
			t.Error("a key that cannot be decrypted is a fault to surface, not \"not configured\"")
		}
	})

	t.Run("Groq row, entitled: the platform key, never the Groq key", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		cipher := testCipher(t)
		gate := &keyGate{allowed: true}
		got, err := newWebSearchKeys(savedLLMKey(t, cipher, groq.ProviderID, groqKey), cipher, gate)(ctx, tenant)
		if err != nil || got != platformKey {
			t.Fatalf("key resolved wrongly (err %v): want the platform key", err)
		}
		if got == groqKey {
			t.Fatal("a Groq key would be sent to Anthropic")
		}
		if gate.calls != 1 {
			t.Errorf("entitlement consulted %d times, want 1", gate.calls)
		}
	})

	t.Run("Groq row, not entitled: refused before the env fallback", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		cipher := testCipher(t)
		got, err := newWebSearchKeys(savedLLMKey(t, cipher, groq.ProviderID, groqKey), cipher, &keyGate{allowed: false})(ctx, tenant)
		if !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) || got != "" {
			t.Fatalf("err = %v with a key returned = %v; want ErrNoPlatformKeyEntitlement and no key", err, got != "")
		}
	})

	t.Run("no row, entitled: the platform key", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, "  "+platformKey+"\n")
		got, err := newWebSearchKeys(&llmConfigStore{}, nil, &keyGate{allowed: true})(ctx, tenant)
		if err != nil || got != platformKey {
			t.Fatalf("key resolved wrongly (err %v): want the trimmed platform key", err)
		}
	})

	t.Run("no row, nil entitlement (self-host): the platform key", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		got, err := newWebSearchKeys(&llmConfigStore{}, nil, nil)(ctx, tenant)
		if err != nil || got != platformKey {
			t.Fatalf("key resolved wrongly (err %v)", err)
		}
	})

	t.Run("the seeded env placeholder row rides the platform key", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		store := &llmConfigStore{rows: map[storage.Component]storage.ProviderConfig{
			storage.ComponentLLM: {Provider: llmanthropic.ProviderID, CredentialsLast4: llmbuild.EnvPlaceholderLast4},
		}}
		gate := &keyGate{allowed: true}
		got, err := newWebSearchKeys(store, nil, gate)(ctx, tenant)
		if err != nil || got != platformKey || gate.calls != 1 {
			t.Fatalf("err %v, gate calls %d: want the gated platform key", err, gate.calls)
		}
	})

	t.Run("nothing configured: the one shared sentinel", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, "")
		for name, store := range map[string]*llmConfigStore{
			"no row":   {},
			"groq row": savedLLMKey(t, testCipher(t), groq.ProviderID, groqKey),
		} {
			got, err := newWebSearchKeys(store, nil, nil)(ctx, tenant)
			if !errors.Is(err, websearch.ErrNotConfigured) || got != "" {
				t.Errorf("%s: err = %v, want websearch.ErrNotConfigured and no key", name, err)
			}
		}
	})

	t.Run("an entitlement read error fails closed", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		got, err := newWebSearchKeys(&llmConfigStore{}, nil, &keyGate{err: errors.New("db down")})(ctx, tenant)
		if err == nil || got != "" {
			t.Fatalf("err = %v with a key returned = %v; want an error and no key", err, got != "")
		}
	})

	t.Run("a store fault surfaces", func(t *testing.T) {
		t.Setenv(llmanthropic.APIKeyEnv, platformKey)
		boom := errors.New("db down")
		got, err := newWebSearchKeys(&llmConfigStore{err: boom}, nil, nil)(ctx, tenant)
		if !errors.Is(err, boom) || got != "" {
			t.Fatalf("err = %v, want the store fault and no key", err)
		}
	})
}

// TestNewWebSearchKeysFor_Gemini pins the Gemini key resolver used by
// BackendGemini and as the first choice of BackendAuto (ADR-0071).
func TestNewWebSearchKeysFor_Gemini(t *testing.T) {
	const platformKey = "test-platform-gemini-key"
	const tenantKey = "test-tenant-gemini-key"
	const anthropicKey = "test-tenant-anthropic-key"
	ctx := context.Background()
	tenant := uuid.New()
	resolve := func(store providerConfigReader, cipher *crypto.Cipher, gate llmbuild.PlatformKeyEntitlement) websearch.KeyResolver {
		return newWebSearchKeysFor(llmgemini.ProviderID, llmgemini.APIKeyEnv, store, cipher, gate)
	}

	t.Run("saved Gemini key: the Tenant's own, ungated", func(t *testing.T) {
		t.Setenv(llmgemini.APIKeyEnv, platformKey)
		cipher := testCipher(t)
		gate := &keyGate{allowed: false}
		store := savedLLMKey(t, cipher, llmgemini.ProviderID, tenantKey)
		got, err := resolve(store, cipher, gate)(ctx, tenant)
		if err != nil || got != tenantKey {
			t.Fatalf("key resolved wrongly (err %v): want the Tenant's saved key", err)
		}
		if gate.calls != 0 {
			t.Error("a Tenant's own key must not consult the platform-key entitlement")
		}
		if len(store.asked) != 1 || store.asked[0] != storage.ComponentLLM {
			t.Errorf("read Components %v, want only llm", store.asked)
		}
	})

	t.Run("saved Gemini key without the cipher: loud error, no env fallback", func(t *testing.T) {
		t.Setenv(llmgemini.APIKeyEnv, platformKey)
		store := savedLLMKey(t, testCipher(t), llmgemini.ProviderID, tenantKey)
		got, err := resolve(store, nil, nil)(ctx, tenant)
		if err == nil || got != "" {
			t.Fatalf("got a key and err %v, want an error and no key", err)
		}
		if errors.Is(err, websearch.ErrNotConfigured) {
			t.Error("a key that cannot be decrypted is a fault to surface, not \"not configured\"")
		}
	})

	t.Run("Anthropic row, entitled: the platform Gemini key, never the Anthropic key", func(t *testing.T) {
		t.Setenv(llmgemini.APIKeyEnv, platformKey)
		cipher := testCipher(t)
		gate := &keyGate{allowed: true}
		got, err := resolve(savedLLMKey(t, cipher, llmanthropic.ProviderID, anthropicKey), cipher, gate)(ctx, tenant)
		if err != nil || got != platformKey {
			t.Fatalf("key resolved wrongly (err %v): want the platform key", err)
		}
		if got == anthropicKey {
			t.Fatal("an Anthropic key would be sent to Gemini")
		}
		if gate.calls != 1 {
			t.Errorf("entitlement consulted %d times, want 1", gate.calls)
		}
	})

	t.Run("Anthropic row, not entitled: refused before the env fallback", func(t *testing.T) {
		t.Setenv(llmgemini.APIKeyEnv, platformKey)
		cipher := testCipher(t)
		got, err := resolve(savedLLMKey(t, cipher, llmanthropic.ProviderID, anthropicKey), cipher, &keyGate{allowed: false})(ctx, tenant)
		if !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) || got != "" {
			t.Fatalf("err = %v with a key returned = %v; want ErrNoPlatformKeyEntitlement and no key", err, got != "")
		}
	})

	t.Run("no row, entitled: trimmed platform key", func(t *testing.T) {
		t.Setenv(llmgemini.APIKeyEnv, "  "+platformKey+"\n")
		got, err := resolve(&llmConfigStore{}, nil, &keyGate{allowed: true})(ctx, tenant)
		if err != nil || got != platformKey {
			t.Fatalf("key resolved wrongly (err %v): want the trimmed platform key", err)
		}
	})

	t.Run("nothing configured: ErrNotConfigured", func(t *testing.T) {
		t.Setenv(llmgemini.APIKeyEnv, "")
		got, err := resolve(&llmConfigStore{}, nil, nil)(ctx, tenant)
		if !errors.Is(err, websearch.ErrNotConfigured) || got != "" {
			t.Fatalf("err = %v, want websearch.ErrNotConfigured and no key", err)
		}
	})
}

// TestNewWebSearch_AvailabilityFollowsTheKey ties the boot wiring to what a
// session start asks: Available is true exactly when a key resolves, "off"
// builds no Service at all, BackendGemini uses only Gemini, BackendAnthropic
// uses only Anthropic, and BackendAuto tries Gemini first then falls back to
// Anthropic.
func TestNewWebSearch_AvailabilityFollowsTheKey(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	ctx := context.Background()
	if ws := newWebSearch(websearch.BackendOff, &llmConfigStore{}, nil, nil, log); ws != nil {
		t.Fatal("backend off must build no Service")
	}

	t.Run("BackendGemini uses only Gemini", func(t *testing.T) {
		ws := newWebSearch(websearch.BackendGemini, &llmConfigStore{}, nil, &keyGate{allowed: true}, log)
		if ws == nil {
			t.Fatal("backend gemini built no Service")
		}
		t.Setenv(llmgemini.APIKeyEnv, "test-platform-gemini-key")
		t.Setenv(llmanthropic.APIKeyEnv, "")
		if !ws.Available(ctx, uuid.New()) {
			t.Error("gemini backend: not available with GEMINI_API_KEY and an entitled Tenant")
		}
		// Only Anthropic key present: BackendGemini must NOT fall back to Anthropic.
		t.Setenv(llmgemini.APIKeyEnv, "")
		t.Setenv(llmanthropic.APIKeyEnv, "test-platform-anthropic-key")
		if ws.Available(ctx, uuid.New()) {
			t.Error("gemini backend: available when only ANTHROPIC_API_KEY is set")
		}
		// Unentitled Tenant with platform Gemini key: not offered.
		t.Setenv(llmgemini.APIKeyEnv, "test-platform-gemini-key")
		if newWebSearch(websearch.BackendGemini, &llmConfigStore{}, nil, &keyGate{allowed: false}, log).Available(ctx, uuid.New()) {
			t.Error("gemini backend: unentitled Tenant offered web search on platform key")
		}
	})

	t.Run("BackendAnthropic uses only Anthropic", func(t *testing.T) {
		ws := newWebSearch(websearch.BackendAnthropic, &llmConfigStore{}, nil, &keyGate{allowed: true}, log)
		if ws == nil {
			t.Fatal("backend anthropic built no Service")
		}
		t.Setenv(llmgemini.APIKeyEnv, "")
		t.Setenv(llmanthropic.APIKeyEnv, "test-platform-anthropic-key")
		if !ws.Available(ctx, uuid.New()) {
			t.Error("anthropic backend: not available with ANTHROPIC_API_KEY and an entitled Tenant")
		}
		// Only Gemini key present: BackendAnthropic must NOT use Gemini.
		t.Setenv(llmgemini.APIKeyEnv, "test-platform-gemini-key")
		t.Setenv(llmanthropic.APIKeyEnv, "")
		if ws.Available(ctx, uuid.New()) {
			t.Error("anthropic backend: available when only GEMINI_API_KEY is set")
		}
	})

	t.Run("BackendAuto prefers Gemini then falls back to Anthropic", func(t *testing.T) {
		// Both platform keys present: stops at Gemini after a single lookup.
		t.Setenv(llmgemini.APIKeyEnv, "test-platform-gemini-key")
		t.Setenv(llmanthropic.APIKeyEnv, "test-platform-anthropic-key")
		store := &llmConfigStore{}
		gate := &keyGate{allowed: true}
		ws := newWebSearch(websearch.BackendAuto, store, nil, gate, log)
		if ws == nil {
			t.Fatal("backend auto built no Service")
		}
		if !ws.Available(ctx, uuid.New()) {
			t.Fatal("auto backend: not available with both platform keys")
		}
		if len(store.asked) != 1 || gate.calls != 1 {
			t.Errorf("auto backend with Gemini key made %d store reads / %d gate calls, want 1 / 1 (Gemini first, no fallback needed)", len(store.asked), gate.calls)
		}

		// Gemini key absent, Anthropic key present: tries Gemini then falls back to Anthropic.
		t.Setenv(llmgemini.APIKeyEnv, "")
		t.Setenv(llmanthropic.APIKeyEnv, "test-platform-anthropic-key")
		store = &llmConfigStore{}
		gate = &keyGate{allowed: true}
		ws = newWebSearch(websearch.BackendAuto, store, nil, gate, log)
		if !ws.Available(ctx, uuid.New()) {
			t.Fatal("auto backend: did not fall back to Anthropic when GEMINI_API_KEY is unset")
		}
		if len(store.asked) != 2 || gate.calls != 2 {
			t.Errorf("auto backend fallback made %d store reads / %d gate calls, want 2 / 2 (Gemini miss then Anthropic hit)", len(store.asked), gate.calls)
		}

		// Neither key present: unavailable.
		t.Setenv(llmgemini.APIKeyEnv, "")
		t.Setenv(llmanthropic.APIKeyEnv, "")
		if ws.Available(ctx, uuid.New()) {
			t.Error("auto backend: available with no key anywhere")
		}

		// Not entitled: not offered, even with both platform keys present.
		t.Setenv(llmgemini.APIKeyEnv, "test-platform-gemini-key")
		t.Setenv(llmanthropic.APIKeyEnv, "test-platform-anthropic-key")
		if newWebSearch(websearch.BackendAuto, &llmConfigStore{}, nil, &keyGate{allowed: false}, log).Available(ctx, uuid.New()) {
			t.Error("an unentitled Tenant is offered web search on the platform key")
		}

		// Unentitled Tenant with its own saved Anthropic key falls back from Gemini to Anthropic.
		t.Setenv(llmgemini.APIKeyEnv, "")
		t.Setenv(llmanthropic.APIKeyEnv, "")
		cipher := testCipher(t)
		anthStore := savedLLMKey(t, cipher, llmanthropic.ProviderID, "test-tenant-anthropic-key")
		ws = newWebSearch(websearch.BackendAuto, anthStore, cipher, &keyGate{allowed: false}, log)
		if !ws.Available(ctx, uuid.New()) {
			t.Error("auto backend: unentitled Tenant with own Anthropic key was not offered web search")
		}
	})
}

// TestBuildVoiceDeps_WebSearchWiring pins the two seams buildVoiceDeps sets
// (ADR-0071), which the voice worker and the web/all boot share: by default the
// Tool has a source and the session start has an availability check; with the
// backend off (or misspelt) BOTH are true nils, so the registered Tool reports
// "unavailable" instead of panicking on a typed-nil source.
func TestBuildVoiceDeps_WebSearchWiring(t *testing.T) {
	for _, c := range []struct {
		env   string
		wired bool
	}{
		{"", true},
		{"auto", true},
		{"gemini", true},
		{"anthropic", true},
		{"off", false},
		{"enabled", false}, // a typo is off
	} {
		t.Setenv("GLYPHOXA_WEB_SEARCH_BACKEND", c.env)
		_, vd := unbackedVoiceDeps(nil)
		if got := vd.deps.Tools.WebSearch != nil; got != c.wired {
			t.Errorf("backend %q: Tools.WebSearch set = %v, want %v", c.env, got, c.wired)
		}
		if got := vd.deps.WebSearchAvailable != nil; got != c.wired {
			t.Errorf("backend %q: WebSearchAvailable set = %v, want %v", c.env, got, c.wired)
		}
		if !c.wired {
			// The registered Tool must see a true nil and refuse cleanly.
			ws, ok := tool.BuiltinRegistry(vd.deps.Tools).Get(tool.WebSearchName)
			if !ok {
				t.Fatal("web_search is not registered")
			}
			if _, err := ws.Execute(context.Background(), []byte(`{"query":"grappling rules"}`), nil); err == nil || !strings.Contains(err.Error(), "unavailable") {
				t.Errorf("backend %q: Execute err = %v, want the unavailable error", c.env, err)
			}
		}
	}
}

// TestBothRootsShareTheWebSearchWiring: web search is wired inside
// buildVoiceDeps (for Voice Sessions) and newPlanningChatEngine (for Planning
// Threads and Planning Calls), and nowhere else, so the voice worker and the
// web/all boot cannot drift (the #483 rule these helpers exist for).
func TestBothRootsShareTheWebSearchWiring(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if n := strings.Count(s, "newWebSearch("); n != 3 { // the definition plus its two shared helpers
		t.Errorf("main.go mentions newWebSearch( %d times, want 3 (defined once, called in buildVoiceDeps and newPlanningChatEngine)", n)
	}
	body := s[strings.Index(s, "func buildVoiceDeps("):]
	body = body[:strings.Index(body, "\n}\n")]
	for _, want := range []string{"webSearchBackend(os.Getenv)", "deps.Tools.WebSearch = ws", "deps.WebSearchAvailable = ws.Available"} {
		if !strings.Contains(body, want) {
			t.Errorf("buildVoiceDeps no longer contains %q", want)
		}
	}
	planBody := s[strings.Index(s, "func newPlanningChatEngine("):]
	planBody = planBody[:strings.Index(planBody, "\n}\n")]
	for _, want := range []string{"webSearchBackend(os.Getenv)", "planchat.WithWebSearch(ws)"} {
		if !strings.Contains(planBody, want) {
			t.Errorf("newPlanningChatEngine no longer contains %q", want)
		}
	}
}
