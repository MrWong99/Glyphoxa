package rpc

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is the Planning Voice Model choice on the ProviderService
// (ADR-0074): the model a Planning Call's exchanges run. Like the Planning
// chat model (provider_chat.go) it is a Tenant-level CHOICE — a provider and a
// model, stored as the Tenant's single planning_voice_llm Provider Config —
// with its own save, delete and read (effective_planning_voice_llm), resolved
// by the function the engine runs (llmbuild's SelectPlanningVoice). Unlike the
// chat choice it never stores a key: a Planning Call runs on the key the
// Planning chat would use for that provider (llmbuild.ChatKeyFor). With no
// choice a Planning Call runs whatever the Planning chat runs.

// planningVoiceSlot is the wire slot id of the Planning Voice Model choice.
const planningVoiceSlot = "planning_voice"

// planningVoiceComponentLabel is the display component of the choice's
// credential view.
const planningVoiceComponentLabel = string(storage.ComponentPlanningVoiceLLM)

// savePlanningVoiceModel stores the Tenant's Planning Voice Model choice.
// provider must be one a chat can be put on (groq, anthropic), and secret must
// be empty: this choice has no key of its own. The save is accepted when a key
// is reachable for the provider through the chat key ladder:
//
//   - a chat-only key on that provider, or the Tenant's own key in that
//     provider's LLM slot: any model (the Tenant's own key, its own bill);
//   - else the Platform Key, when the deployment has it AND the plan includes
//     it: then the model must be priced (or empty, the provider's
//     planning-voice default) — an unpriced model is metered at a flat
//     fallback that can be far above or below its real rate.
//
// Otherwise InvalidArgument and nothing is written; there is no fallback to
// another provider's key. A model accepted on the Tenant's own key is not
// re-checked when that key later goes: the engine refuses the exchange then
// (planchat.ErrUnpricedOnPlatformKey), which ends the call.
func (s *ProviderServer) savePlanningVoiceModel(
	ctx context.Context,
	tenantID uuid.UUID,
	provider, model, secret string,
) (*connect.Response[managementv1.SaveProviderConfigResponse], error) {
	if secret != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("the planning voice model stores no key: it runs on the planning chat's key for that provider"))
	}
	if !llmbuild.IsChatProvider(provider) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("a planning call cannot run on provider %q (choose gemini, groq or anthropic)", provider))
	}

	configs, err := s.store.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		return nil, internalErr(s.log, "SaveProviderConfig: read provider_config for planning voice save failed", err)
	}
	if keySource, _, _ := llmbuild.ChatKeyFor(provider, configs); keySource == llmbuild.ChatKeyPlatform {
		if !s.platformKeyReachable(ctx, tenantID, provider) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
				"no %s key is available for planning calls: save your own %s key as a voice model key, or put the planning chat on %s with a key",
				provider, provider, provider))
		}
		if err := planningVoiceModelPriced(provider, model); err != nil {
			return nil, err
		}
	}

	saved, err := s.store.SavePlanningVoiceLLMChoice(ctx, tenantID, provider, model)
	if err != nil {
		return nil, internalErr(s.log, "SaveProviderConfig: save planning voice choice failed", err)
	}
	// The provider-health cache is NOT busted: GetProviderHealth has no
	// planning-voice entry (its LLM entry is the voice LLM, untouched here).
	return connect.NewResponse(&managementv1.SaveProviderConfigResponse{
		Credential: providerCredential(planningVoiceComponentLabel, provider, saved),
	}), nil
}

// planningVoiceModelPriced refuses a model without a price row for a Planning
// Voice Model choice that rides the Platform Key. The empty model is the
// provider's planning-voice default, which is priced by test
// (llmbuild.TestDefaultPlanningVoiceModelsArePriced).
func planningVoiceModelPriced(provider, model string) error {
	if model == "" || spend.LLMPriced(observe.Provider(provider), model) {
		return nil
	}
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
		"model %q has no price on record and cannot run on the platform key: choose a listed model, or save your own %s key to use it",
		model, provider))
}

// effectivePlanningVoiceLLM reports the LLM a Planning Call answers with for
// the Tenant, from the resolution the engine runs (SelectPlanningVoice with no
// Butler-bound row: the read is Tenant-scoped). With a Planning Voice Model
// choice the source is CHOICE and stored_model is the model it names. With
// none it is what the Planning chat runs — the values of [effectiveChatLLM],
// whatever rung the chat itself is on — under source PLANNING_CHAT. Either
// way the provider options carry the planning-voice defaults: they describe
// what CHOOSING that provider here would run. platform is the per-call
// entitlement memo.
func (s *ProviderServer) effectivePlanningVoiceLLM(configs []storage.ProviderConfig, platform func(storage.Component) bool) *managementv1.EffectiveChatLlm {
	sel := s.llmDefault.SelectPlanningVoice(nil, configs)
	eff := &managementv1.EffectiveChatLlm{
		Provider:  sel.Provider,
		Model:     sel.Model,
		KeySource: s.chatKeySource(sel.KeySource, sel.Provider, platform),
		KeyLast4:  chatKeyLast4(sel),
		Source:    managementv1.ChatLlmSource_CHAT_LLM_SOURCE_PLANNING_CHAT,
		Providers: s.chatProviderOptions(configs, platform, llmbuild.DefaultPlanningVoiceModel),
	}
	if sel.Source == llmbuild.ChatSourcePlanningVoice {
		eff.Source = managementv1.ChatLlmSource_CHAT_LLM_SOURCE_CHOICE
		eff.StoredModel = sel.StoredModel
	}
	return eff
}
