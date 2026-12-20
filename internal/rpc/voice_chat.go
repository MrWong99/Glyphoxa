package rpc

import (
	"context"
	"slices"
	"sort"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
)

// This file is the Planning chat half of the model catalog (ListModels with
// slot "chat", ADR-0062 amendment 2026-11-22): which key the list is fetched
// with and how it is ordered. The fetch, the priced-only cut on the Platform
// Key and the never-fail posture are ListModels' own, shared with voice.

// chatRecommendedModels are the ids listed right after a provider's chat
// default when the live catalog has them: the current Claude models, strongest
// everyday choice first. Claude Fable 5.2 is listed for a Tenant on its own
// key; it has no price row, so the priced-only cut removes it on the Platform
// Key. Groq has no curated order beyond its default.
var chatRecommendedModels = map[string][]string{
	gemini.ProviderID:    {gemini.ChatModel, "gemini-4-neon", "gemini-4-carbon", gemini.DefaultModel},
	anthropic.ProviderID: {anthropic.ChatModel, "claude-opus-5-5", anthropic.HaikuVoiceModel, "claude-fable-5-2"},
}

// anthropicChatFallbackModels is what the chat model select offers for
// Anthropic when the live catalog cannot be fetched. A FALLBACK, never the
// source, and every id in it must be priced (TestOfferedDefaultModelsArePriced):
// it is shown to Tenants on the Platform Key too.
var anthropicChatFallbackModels = []string{anthropic.ChatModel, anthropic.HaikuVoiceModel, "claude-haiku-4-5"}

// geminiChatFallbackModels is the Gemini counterpart when the live catalog
// cannot be fetched. Every id is priced (TestOfferedDefaultModelsArePriced).
var geminiChatFallbackModels = []string{gemini.ChatModel, "gemini-4-neon", "gemini-4-carbon", gemini.DefaultModel}

// chatCatalog shapes a raw provider catalog for the chat model select: the
// provider's chat default first (even if the live list omits it), then the
// recommended ids the list actually has, then the rest sorted ascending,
// without repeats.
func chatCatalog(provider string, models []string) []string {
	rest := slices.Clone(models)
	sort.Strings(rest)
	var head []string
	for _, m := range chatRecommendedModels[provider] {
		if slices.Contains(models, m) {
			head = append(head, m)
		}
	}
	return pinFirst(llmbuild.DefaultChatModel(provider), append(head, rest...))
}

// chatFallbackCatalog is the chat catalog when the live list is unavailable:
// the provider's chat default, plus the priced fallback ids for Gemini and Anthropic.
func chatFallbackCatalog(provider string) []string {
	var models []string
	switch provider {
	case gemini.ProviderID:
		models = geminiChatFallbackModels
	case anthropic.ProviderID:
		models = anthropicChatFallbackModels
	}
	return pinFirst(llmbuild.DefaultChatModel(provider), models)
}

// planningVoiceCatalog shapes a raw provider catalog for the Planning Voice
// Model select (ListModels with slot "planning_voice", ADR-0074): the chat
// catalog, with the provider's planning-voice default moved to the front —
// the fast model, the reason to choose one for Planning Calls at all.
func planningVoiceCatalog(provider string, models []string) []string {
	return pinFirst(llmbuild.DefaultPlanningVoiceModel(provider), chatCatalog(provider, models))
}

// planningVoiceFallbackCatalog is the Planning Voice Model catalog when the
// live list is unavailable: the chat fallback behind the planning-voice
// default. Every id in it must be priced (TestOfferedDefaultModelsArePriced).
func planningVoiceFallbackCatalog(provider string) []string {
	return pinFirst(llmbuild.DefaultPlanningVoiceModel(provider), chatFallbackCatalog(provider))
}

// resolveChatSlotKey resolves the key a chat choice of provider would run on,
// through the chat key ladder ([llmbuild.ChatKeyFor]): the chat row's own key
// when the chat is on that provider, else the Tenant's key in that provider's
// LLM slot, else the Platform Key behind the entitlement ("" — gated like
// every other env fallback). It answers for a provider the Tenant has not
// chosen yet, so the select can list models before the choice is saved. A
// Planning Voice Model choice runs on the same key (ADR-0074), so its catalog
// is fetched with it too.
func (s *VoiceServer) resolveChatSlotKey(ctx context.Context, tenantID uuid.UUID, provider string) (string, error) {
	configs, err := s.store.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		return "", internalErr(s.log, "resolveChatSlotKey: store read failed", err, "provider", provider)
	}
	_, cfg, component := llmbuild.ChatKeyFor(provider, configs)
	return s.resolveKey(ctx, tenantID, component, cfg)
}
