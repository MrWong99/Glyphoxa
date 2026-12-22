package browsercall

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/sttterms"
	"github.com/MrWong99/Glyphoxa/pkg/voice/speech"
	stteleven "github.com/MrWong99/Glyphoxa/pkg/voice/stt/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

// defaultButlerVoiceID matches the default ElevenLabs Butler voice ("George")
// used when the auto-created Butler has no custom voice configured yet.
const defaultButlerVoiceID = "JBFqnCBsd6RMkjVDRZzb"

var (
	errPlatformKeyDenied = errors.New("browsercall: platform key not included in tenant plan")
	errKeyUndecryptable  = errors.New("browsercall: provider key cannot be decrypted")
)

type resolvedSpeech struct {
	sttProvider string
	sttKey      string
	ttsProvider string
	ttsKey      string
	voice       tts.Voice
	language    string
	terms       []string
	butlerName  string
}

func isSavedKey(last4 string) bool {
	return last4 != "" && last4 != "env"
}

func (h *Hub) decryptOrPlatformKey(ctx context.Context, tenantID uuid.UUID, component storage.Component, cfg *storage.ProviderConfig) (string, error) {
	if cfg != nil && isSavedKey(cfg.CredentialsLast4) {
		if h.cipher == nil {
			return "", fmt.Errorf("%w: cipher unavailable for %s", errKeyUndecryptable, component)
		}
		plain, err := h.cipher.Open(cfg.CredentialsCiphertext)
		if err != nil {
			return "", fmt.Errorf("%w: %v", errKeyUndecryptable, err)
		}
		return string(plain), nil
	}
	if h.keyEnt != nil {
		allowed, err := h.keyEnt.PlatformKeyAllowed(ctx, tenantID)
		if err != nil {
			return "", fmt.Errorf("browsercall: check platform key entitlement: %w", err)
		}
		if !allowed {
			return "", fmt.Errorf("%w (%s)", errPlatformKeyDenied, component)
		}
	}
	// Empty string delegates to the provider adapter's env fallback (Platform Key).
	return "", nil
}

func (h *Hub) resolveSTT(ctx context.Context, tenantID uuid.UUID) (provider, key string, err error) {
	cfg, err := h.store.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentSTT)
	switch {
	case err == nil:
		provider = cmp.Or(strings.ToLower(strings.TrimSpace(cfg.Provider)), speech.DefaultSTTProvider)
		if isSavedKey(cfg.CredentialsLast4) {
			key, err = h.decryptOrPlatformKey(ctx, tenantID, storage.ComponentSTT, &cfg)
			return provider, key, err
		}
		if provider != stteleven.ProviderID {
			key, err = h.decryptOrPlatformKey(ctx, tenantID, storage.ComponentSTT, &cfg)
			return provider, key, err
		}
	case !errors.Is(err, storage.ErrNotFound):
		return "", "", fmt.Errorf("browsercall: load STT config: %w", err)
	}

	// Reuse a saved ElevenLabs TTS key for STT (ElevenLabs shares one key across
	// STT and TTS, ADR-0004, matching VoiceServer.resolveSTTProviderAndKey).
	ttsCfg, ttsErr := h.store.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentTTS)
	if ttsErr == nil && strings.EqualFold(strings.TrimSpace(ttsCfg.Provider), stteleven.ProviderID) && isSavedKey(ttsCfg.CredentialsLast4) {
		key, err = h.decryptOrPlatformKey(ctx, tenantID, storage.ComponentSTT, &ttsCfg)
		return stteleven.ProviderID, key, err
	}
	if ttsErr != nil && !errors.Is(ttsErr, storage.ErrNotFound) {
		return "", "", fmt.Errorf("browsercall: load TTS config fallback: %w", ttsErr)
	}

	key, err = h.decryptOrPlatformKey(ctx, tenantID, storage.ComponentSTT, nil)
	return speech.DefaultSTTProvider, key, err
}

func (h *Hub) resolveTTS(ctx context.Context, tenantID uuid.UUID, butler storage.Agent, lang string) (provider, key string, voice tts.Voice, err error) {
	var cfgPtr *storage.ProviderConfig
	ttsCfg, err := h.store.GetProviderConfigByComponent(ctx, tenantID, storage.ComponentTTS)
	if err == nil {
		cfgPtr = &ttsCfg
	} else if !errors.Is(err, storage.ErrNotFound) {
		return "", "", tts.Voice{}, fmt.Errorf("browsercall: load TTS config: %w", err)
	}

	voice = resolveButlerVoice(butler, cfgPtr, lang)
	provider = cmp.Or(strings.ToLower(strings.TrimSpace(voice.ProviderID)), speech.DefaultTTSProvider)
	voice.ProviderID = provider

	key, err = h.decryptOrPlatformKey(ctx, tenantID, storage.ComponentTTS, cfgPtr)
	if err != nil {
		return "", "", tts.Voice{}, err
	}
	return provider, key, voice, nil
}

func resolveButlerVoice(butler storage.Agent, ttsCfg *storage.ProviderConfig, lang string) tts.Voice {
	if v, err := storage.VoiceFromJSON(butler.Voice); err == nil && strings.TrimSpace(v.VoiceID) != "" {
		provider := cmp.Or(strings.ToLower(strings.TrimSpace(v.ProviderID)), speech.DefaultTTSProvider)
		return browserTTSVoice(provider, v.VoiceID, cmp.Or(lang, v.Language), v.Settings)
	}
	provider := speech.DefaultTTSProvider
	if ttsCfg != nil && strings.TrimSpace(ttsCfg.Provider) != "" {
		provider = strings.ToLower(strings.TrimSpace(ttsCfg.Provider))
	}
	return browserTTSVoice(provider, defaultButlerVoiceID, cmp.Or(lang, "en"), nil)
}

func browserTTSVoice(provider, voiceID, language string, existingSettings json.RawMessage) tts.Voice {
	provider = cmp.Or(strings.ToLower(strings.TrimSpace(provider)), speech.DefaultTTSProvider)
	v := tts.Voice{
		ProviderID: provider,
		VoiceID:    voiceID,
		Language:   language,
	}
	if provider != ttseleven.ProviderID {
		v.Settings = existingSettings
		return v
	}
	settings := ttseleven.DefaultSettings()
	if len(existingSettings) > 0 {
		_ = json.Unmarshal(existingSettings, &settings)
	}
	// Browser playback uses 24 kHz PCM (half the bandwidth of 48 kHz Discord).
	settings.OutputFormat = ttseleven.DefaultOutputFormat
	if language != "" && settings.LanguageCode == "" {
		settings.LanguageCode = language
	}
	if raw, err := json.Marshal(settings); err == nil {
		v.Settings = raw
	}
	return v
}

func ttsModelLabel(provider string, voice tts.Voice) string {
	if provider == ttseleven.ProviderID {
		return ttseleven.ModelOf(voice)
	}
	return ""
}

// collectGMKeyterms loads the full Campaign vocabulary for a GM-only Browser
// Planning Call (IncludePrivate: true).
func (h *Hub) collectGMKeyterms(ctx context.Context, camp storage.Campaign) ([]string, error) {
	agents, err := h.store.ListAgents(ctx, camp.ID)
	if err != nil {
		return nil, fmt.Errorf("browsercall: list agents: %w", err)
	}
	chars, err := h.store.ListCharacters(ctx, camp.ID)
	if err != nil {
		return nil, fmt.Errorf("browsercall: list characters: %w", err)
	}
	nodes, err := h.store.ListNodes(ctx, camp.ID)
	if err != nil {
		return nil, fmt.Errorf("browsercall: list nodes: %w", err)
	}
	scenes, err := h.store.ListScenes(ctx, camp.ID)
	if err != nil {
		return nil, fmt.Errorf("browsercall: list scenes: %w", err)
	}
	maps, err := h.store.ListMaps(ctx, camp.ID)
	if err != nil {
		return nil, fmt.Errorf("browsercall: list maps: %w", err)
	}

	agentEntries := make([]sttterms.AgentEntry, 0, len(agents))
	for _, a := range agents {
		agentEntries = append(agentEntries, sttterms.AgentEntry{
			Name:     a.Name,
			Aliases:  a.Aliases,
			IsButler: a.Role == storage.AgentRoleButler,
		})
	}
	charEntries := make([]sttterms.CharacterEntry, 0, len(chars))
	for _, c := range chars {
		v, vErr := storage.VoiceFromJSON(c.StandInVoice)
		charEntries = append(charEntries, sttterms.CharacterEntry{
			Name:         c.Name,
			Aliases:      c.Aliases,
			StandInReady: c.StandInAllowed() && vErr == nil && v.VoiceID != "",
		})
	}
	nodeEntries := make([]sttterms.NodeEntry, 0, len(nodes))
	for _, n := range nodes {
		nodeEntries = append(nodeEntries, sttterms.NodeEntry{
			Name:      n.Name,
			GMPrivate: n.GMPrivate,
		})
	}
	sceneNames := make([]string, 0, len(scenes))
	for _, sc := range scenes {
		sceneNames = append(sceneNames, sc.Name)
	}
	mapEntries := make([]sttterms.MapEntry, 0, len(maps))
	for _, m := range maps {
		mapEntries = append(mapEntries, sttterms.MapEntry{
			Name:      m.Name,
			GMPrivate: m.GMPrivate,
		})
	}

	return sttterms.Collect(sttterms.Input{
		Agents:         agentEntries,
		Characters:     charEntries,
		Nodes:          nodeEntries,
		Scenes:         sceneNames,
		Maps:           mapEntries,
		Language:       camp.Language,
		IncludePrivate: true,
	}), nil
}

// Keep unused imports checked cleanly if refactored.
var (
	_ *crypto.Cipher
	_ llmbuild.PlatformKeyEntitlement
)
