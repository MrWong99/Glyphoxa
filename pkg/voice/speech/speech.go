// Package speech provides the pluggable provider factory seam for batch
// Speech-to-Text ([stt.Recognizer]) and Text-to-Speech ([tts.Synthesizer])
// adapters.
//
// Providers register constructors by stable provider ID (e.g. "elevenlabs", and
// in future releases "groq" for Whisper dictation or "voicestudio" for a
// self-hosted HTTP/OpenAI-compatible speech server). Callers construct adapters
// through a [Registry] with a provider-agnostic config struct so adding a new
// speech backend requires only registering a constructor without modifying RPC
// handlers or UI code (ADR-0077).
package speech

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	stteleven "github.com/MrWong99/Glyphoxa/pkg/voice/stt/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

const (
	// DefaultSTTProvider is the provider ID selected when [STTConfig.Provider]
	// is empty.
	DefaultSTTProvider = stteleven.ProviderID

	// DefaultTTSProvider is the provider ID selected when [TTSConfig.Provider]
	// is empty.
	DefaultTTSProvider = ttseleven.ProviderID
)

// ErrUnknownProvider is returned when a [Registry] has no constructor
// registered for the requested provider ID.
var ErrUnknownProvider = errors.New("speech: unknown provider")

// STTConfig holds provider-agnostic parameters for constructing a batch
// [stt.Recognizer].
type STTConfig struct {
	// Provider is the registered provider ID (e.g. "elevenlabs"). Empty selects
	// [DefaultSTTProvider].
	Provider string
	// APIKey is the provider credential; empty falls back to the provider's
	// environment variable (hybrid BYOK policy, ADR-0004/ADR-0039).
	APIKey string
	// BaseURL optionally overrides the provider's API root (e.g. self-hosted
	// Voice Studio or httptest servers).
	BaseURL string
	// Model optionally selects a provider-specific model ID.
	Model string
	// Language is an optional BCP-47 primary language hint (e.g. "en", "de").
	// Empty leaves language auto-detection enabled.
	Language string
	// Terms are optional domain keyterms (NPC/Character/KG names) to bias
	// recognition toward campaign vocabulary.
	Terms []string
	// Logger receives provider diagnostics; nil uses the adapter default.
	Logger *slog.Logger
	// Options carries optional provider-specific key/value settings.
	Options map[string]any
}

// TTSConfig holds provider-agnostic parameters for constructing a
// [tts.Synthesizer].
type TTSConfig struct {
	// Provider is the registered provider ID (e.g. "elevenlabs"). Empty selects
	// [DefaultTTSProvider].
	Provider string
	// APIKey is the provider credential; empty falls back to the provider's
	// environment variable (hybrid BYOK policy, ADR-0004/ADR-0039).
	APIKey string
	// BaseURL optionally overrides the provider's API root.
	BaseURL string
	// Model optionally selects a provider-specific synthesis model ID.
	Model string
	// Options carries optional provider-specific key/value settings.
	Options map[string]any
}

// STTConstructor constructs an [stt.Recognizer] from cfg.
type STTConstructor func(cfg STTConfig) (stt.Recognizer, error)

// TTSConstructor constructs a [tts.Synthesizer] from cfg.
type TTSConstructor func(cfg TTSConfig) (tts.Synthesizer, error)

// Registry maps provider IDs to STT and TTS constructors. All methods are safe
// for concurrent use.
type Registry struct {
	mu  sync.RWMutex
	stt map[string]STTConstructor
	tts map[string]TTSConstructor
}

// NewRegistry returns an empty [Registry].
func NewRegistry() *Registry {
	return &Registry{
		stt: make(map[string]STTConstructor),
		tts: make(map[string]TTSConstructor),
	}
}

// DefaultRegistry returns a [Registry] pre-populated with Glyphoxa's built-in
// speech providers (currently ElevenLabs for both STT and TTS).
func DefaultRegistry() *Registry {
	r := NewRegistry()
	r.RegisterSTT(stteleven.ProviderID, newElevenLabsSTT)
	r.RegisterTTS(ttseleven.ProviderID, newElevenLabsTTS)
	return r
}

func normalizeProvider(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}

// RegisterSTT registers (or replaces) the constructor for provider. Panics if
// provider is empty or fn is nil.
func (r *Registry) RegisterSTT(provider string, fn STTConstructor) {
	id := normalizeProvider(provider)
	if id == "" {
		panic("speech: RegisterSTT: provider must not be empty")
	}
	if fn == nil {
		panic("speech: RegisterSTT: constructor must not be nil")
	}
	r.mu.Lock()
	r.stt[id] = fn
	r.mu.Unlock()
}

// RegisterTTS registers (or replaces) the constructor for provider. Panics if
// provider is empty or fn is nil.
func (r *Registry) RegisterTTS(provider string, fn TTSConstructor) {
	id := normalizeProvider(provider)
	if id == "" {
		panic("speech: RegisterTTS: provider must not be empty")
	}
	if fn == nil {
		panic("speech: RegisterTTS: constructor must not be nil")
	}
	r.mu.Lock()
	r.tts[id] = fn
	r.mu.Unlock()
}

// NewSTT resolves cfg.Provider (defaulting to [DefaultSTTProvider]) and invokes
// its registered constructor.
func (r *Registry) NewSTT(cfg STTConfig) (stt.Recognizer, error) {
	id := normalizeProvider(cfg.Provider)
	if id == "" {
		id = DefaultSTTProvider
	}
	cfg.Provider = id

	r.mu.RLock()
	fn, ok := r.stt[id]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: stt %q", ErrUnknownProvider, id)
	}
	return fn(cfg)
}

// NewTTS resolves cfg.Provider (defaulting to [DefaultTTSProvider]) and invokes
// its registered constructor.
func (r *Registry) NewTTS(cfg TTSConfig) (tts.Synthesizer, error) {
	id := normalizeProvider(cfg.Provider)
	if id == "" {
		id = DefaultTTSProvider
	}
	cfg.Provider = id

	r.mu.RLock()
	fn, ok := r.tts[id]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: tts %q", ErrUnknownProvider, id)
	}
	return fn(cfg)
}

// HasSTT reports whether provider (or [DefaultSTTProvider] when empty) has a
// registered STT constructor.
func (r *Registry) HasSTT(provider string) bool {
	id := normalizeProvider(provider)
	if id == "" {
		id = DefaultSTTProvider
	}
	r.mu.RLock()
	_, ok := r.stt[id]
	r.mu.RUnlock()
	return ok
}

// HasTTS reports whether provider (or [DefaultTTSProvider] when empty) has a
// registered TTS constructor.
func (r *Registry) HasTTS(provider string) bool {
	id := normalizeProvider(provider)
	if id == "" {
		id = DefaultTTSProvider
	}
	r.mu.RLock()
	_, ok := r.tts[id]
	r.mu.RUnlock()
	return ok
}

// STTProviders returns the sorted list of registered STT provider IDs.
func (r *Registry) STTProviders() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.stt))
	for k := range r.stt {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// TTSProviders returns the sorted list of registered TTS provider IDs.
func (r *Registry) TTSProviders() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.tts))
	for k := range r.tts {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func newElevenLabsSTT(cfg STTConfig) (stt.Recognizer, error) {
	var opts []stteleven.Option
	if cfg.BaseURL != "" {
		opts = append(opts, stteleven.WithBaseURL(cfg.BaseURL))
	}
	if len(cfg.Terms) > 0 {
		opts = append(opts, stteleven.WithTerms(cfg.Terms))
	}
	if cfg.Language != "" {
		opts = append(opts, stteleven.WithLanguage(cfg.Language))
	}
	if cfg.Logger != nil {
		opts = append(opts, stteleven.WithLogger(cfg.Logger))
	}
	return stteleven.New(cfg.APIKey, opts...), nil
}

func newElevenLabsTTS(cfg TTSConfig) (tts.Synthesizer, error) {
	var opts []ttseleven.Option
	if cfg.BaseURL != "" {
		opts = append(opts, ttseleven.WithBaseURL(cfg.BaseURL))
	}
	return ttseleven.New(cfg.APIKey, opts...), nil
}
