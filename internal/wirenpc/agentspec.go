package wirenpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/groq"
	stteleven "github.com/MrWong99/Glyphoxa/pkg/voice/stt/elevenlabs"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

// This file is the task-#5 DB integration: it seeds the live NPC into Postgres
// using the task-#8 schema, and loads it back so the voice loop is built from a
// DB row instead of the in-code consts. The storage layer stays vendor-neutral;
// the storage.Agent → npcSpec / tts.Voice mapping is voice-domain knowledge and
// lives here.

const (
	// SeedTenantName / SeedCampaignName identify the demo Tenant/Campaign the
	// seed creates. The seed is idempotent on the Tenant name.
	SeedTenantName   = "Glyphoxa Demo"
	SeedCampaignName = "The Prancing Pony"

	// llmProvider / llmModel record the DEPLOYMENT LLM in provider_config.
	// They reference the groq adapter's own identifiers so the seeded row can
	// never drift from what buildConversation actually wires (the DB value is
	// recorded but not yet consumed by adapter selection — see the #5 seam note
	// in wirenpc.go — so silent drift here would mislead later).
	llmProvider = groq.ProviderID
	llmModel    = groq.DefaultModel

	// ttsModel / sttModel are the ElevenLabs models the Voice / STT configs record,
	// referencing the adapters' own identifiers for the same no-drift reason (#702:
	// they had drifted to eleven_multilingual_v2 / scribe_v1 while the adapters ran
	// eleven_v3 / scribe_v2). The per-voice Settings.model_id, not this row, is
	// what synthesis reads; ttsModel is the default a voice without one gets.
	ttsModel = ttseleven.DefaultModel
	sttModel = stteleven.Model

	// credPlaceholderLast4 marks a provider_config whose real key is NOT in the
	// DB: the self-host voice binary reads it from the OS keyring (#10). The
	// encrypted-cred column is the web-app BYOK path (ADR-0004, #6); the seed
	// stores a sealed placeholder so the NOT NULL column is satisfied without
	// persisting a secret.
	credPlaceholderLast4 = "env"

	// diceToolName is the [tool.Tool.Name] of the built-in dice Tool — the demo
	// NPC's (and the auto-Butler's) default Tool Grant (ADR-0009 Q14). The seed
	// grants it to Bart so the live loop hydrates his dice ability from the DB
	// (#113); the Butler's dice grant is seeded by the auto-Butler trigger.
	diceToolName = "dice"
)

// SeedNPC creates the demo Tenant, Campaign (which auto-creates its Butler via
// the ADR-0009 trigger), the Groq-LLM + ElevenLabs-TTS/STT Provider Configs,
// and the "Bart" Character NPC bound to them. It is idempotent: if a Tenant
// named [SeedTenantName] already exists, it does nothing and reports that.
//
// cipher seals the credential placeholders written to provider_config (real
// keys live in the keyring, not the DB — see [credPlaceholderLast4]).
func SeedNPC(ctx context.Context, pool *pgxpool.Pool, cipher *crypto.Cipher, log *slog.Logger) error {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	st := storage.New(pool)

	if _, err := st.FindTenantByName(ctx, SeedTenantName); err == nil {
		log.Info("seed: tenant already present, skipping", "tenant", SeedTenantName)
		return nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return fmt.Errorf("wirenpc: seed precheck: %w", err)
	}

	npc := hardcodedNPC()

	voiceJSON, err := json.Marshal(npc.voice)
	if err != nil {
		return fmt.Errorf("wirenpc: marshal voice: %w", err)
	}

	// Sealed placeholder credential — never a real key (see credPlaceholderLast4).
	placeholder, err := cipher.Seal([]byte("placeholder: real key in OS keyring"))
	if err != nil {
		return fmt.Errorf("wirenpc: seal credential placeholder: %w", err)
	}

	// All inserts run in one transaction so a partial failure can't leave a
	// half-seeded DB (which the FindTenantByName precheck would then treat as
	// already-seeded and skip forever).
	err = st.InTx(ctx, func(tx *storage.Store) error {
		tenantID, err := tx.CreateTenant(ctx, SeedTenantName)
		if err != nil {
			return err
		}

		// Creating the Campaign fires the auto-Butler trigger: a 'Glyphoxa'
		// Butler row appears here without an explicit insert (ADR-0009).
		campaignID, err := tx.CreateCampaign(ctx, storage.NewCampaign{
			TenantID: tenantID,
			Name:     SeedCampaignName,
			System:   "dnd5e",
			Language: "en",
		})
		if err != nil {
			return err
		}

		// The seeded LLM row is the TENANT's row, not a binding (#702): Bart
		// carries no llm_provider_config_id, exactly like a web-created NPC,
		// so the seeded campaign follows the Tenant's LLM in effect — the
		// newest 'llm' row, which the Configuration screen writes and shows.
		// A bound row would pin the session's adapter to this one while the
		// screen named another.
		if _, err := tx.CreateProviderConfig(ctx, storage.NewProviderConfig{
			TenantID:              tenantID,
			Component:             storage.ComponentLLM,
			Provider:              llmProvider,
			Model:                 llmModel,
			CredentialsCiphertext: placeholder,
			CredentialsLast4:      credPlaceholderLast4,
		}); err != nil {
			return err
		}

		ttsCfgID, err := tx.CreateProviderConfig(ctx, storage.NewProviderConfig{
			TenantID:              tenantID,
			Component:             storage.ComponentTTS,
			Provider:              ttseleven.ProviderID,
			Model:                 ttsModel,
			CredentialsCiphertext: placeholder,
			CredentialsLast4:      credPlaceholderLast4,
		})
		if err != nil {
			return err
		}

		// STT shares the ElevenLabs key; recorded as its own Component row.
		if _, err := tx.CreateProviderConfig(ctx, storage.NewProviderConfig{
			TenantID:              tenantID,
			Component:             storage.ComponentSTT,
			Provider:              ttseleven.ProviderID,
			Model:                 sttModel,
			CredentialsCiphertext: placeholder,
			CredentialsLast4:      credPlaceholderLast4,
		}); err != nil {
			return err
		}

		bartID, err := tx.CreateAgent(ctx, storage.NewAgent{
			CampaignID:            campaignID,
			Role:                  storage.AgentRoleCharacter,
			Name:                  npc.name,
			Persona:               npc.persona,
			Voice:                 voiceJSON,
			VoiceProviderConfigID: uuid.NullUUID{UUID: ttsCfgID, Valid: true},
			AddressOnly:           false, // a lone Character NPC catches unaddressed speech
			Aliases:               npc.aliases,
		})
		if err != nil {
			return err
		}

		// Seed Bart's dice Tool Grant so the live loop hydrates his dice ability
		// from the DB (#113) — the persisted equivalent of the in-code default
		// grant this replaces. The auto-Butler's dice grant lands via the trigger
		// (migration 00013); Bart is a Character, so his grant is explicit here.
		_, err = tx.CreateToolGrant(ctx, storage.NewToolGrant{
			AgentID:  bartID,
			ToolName: diceToolName,
		})
		return err
	})
	if err != nil {
		return err
	}

	log.Info("seed: created NPC",
		"tenant", SeedTenantName, "campaign", SeedCampaignName, "npc", npc.name)
	return nil
}

// loadCampaignNPCs is the runtime roster loader (#323): it resolves ONE Campaign
// BY ID — the bound Active Campaign the Voice Session carries — and reads its
// Character NPCs + Language, replacing the seed-name resolution [loadSeededNPCs]
// used before. There is NO seed-name fallback here (decision 3): an empty
// campaignID is a caller bug (the loop config never received the selected
// campaign), so it fails loudly rather than silently voicing the seed roster, and
// an unknown id surfaces GetCampaign's ErrNotFound. This is what makes the voiced
// roster / TTS voices / Campaign Language follow the operator's selection on
// multi-campaign installs, and what lets an unseeded install (whose tenant is
// "Glyphoxa", not "Glyphoxa Demo") voice its own campaign instead of hard-failing
// on the seed tenant lookup.
func loadCampaignNPCs(ctx context.Context, st *storage.Store, campaignID uuid.UUID, llmDefault llmbuild.DeploymentDefault) ([]npcSpec, storage.LoadedAgent, storage.Campaign, error) {
	if campaignID == uuid.Nil {
		return nil, storage.LoadedAgent{}, storage.Campaign{}, fmt.Errorf("wirenpc: load NPCs: no Active Campaign bound to the Voice Session (empty campaign id); select a campaign before starting a session")
	}
	campaign, err := st.GetCampaign(ctx, campaignID)
	if err != nil {
		return nil, storage.LoadedAgent{}, storage.Campaign{}, fmt.Errorf("wirenpc: load NPCs: get campaign %s: %w", campaignID, err)
	}
	return loadCampaignRoster(ctx, st, campaign, llmDefault)
}

// loadCampaignRoster is the shared roster hydration the loaders end in: given a
// resolved Campaign, read its Character NPCs and map each to the npcSpec the voice
// loop builds its Roster from, then append the auto-created Butler LAST (#299) so
// it joins the voiced Cast as a GM-address-only candidate (ADR-0024). Split out so the
// runtime by-id loader ([loadCampaignNPCs], #323) and the seed-name test helper
// (loadSeededNPCs, in the integration tests) share ONE mapping and can't drift.
//
// It surfaces the loaded Campaign row — carrying the owning tenant ID (the
// credential bridge, #69) and the Campaign Language (the matcher's phonetic
// scheme, #199) — and the PRIMARY (first) Character's LoadedAgent, from which the
// credential bridge resolves the session BYOK keys (a single key set backs the
// whole Roster; per-NPC adapter selection is a later concern). The contract below
// (tenant-model fallback, once-per-session grant read) is unchanged.
func loadCampaignRoster(ctx context.Context, st *storage.Store, campaign storage.Campaign, llmDefault llmbuild.DeploymentDefault) ([]npcSpec, storage.LoadedAgent, storage.Campaign, error) {
	chars, err := st.CharacterAgents(ctx, campaign.ID)
	if err != nil {
		return nil, storage.LoadedAgent{}, storage.Campaign{}, err
	}
	if len(chars) == 0 {
		return nil, storage.LoadedAgent{}, storage.Campaign{}, fmt.Errorf("wirenpc: load NPCs: no Character NPC in %q", campaign.Name)
	}

	// The tenant-level LLM model is the fallback for any NPC not bound to its own
	// LLM provider_config (#227): web-created Agents carry no LLMProviderConfigID,
	// but the Configuration screen writes the tenant row — without this fallback
	// the model fix would miss the operator's own NPCs. Fetched ONCE per session
	// start (consistent with the credential/grant hydration); no row → nil so the
	// session provider's default applies.
	var tenantLLM *storage.ProviderConfig
	if cfg, err := st.GetProviderConfigByComponent(ctx, campaign.TenantID, storage.ComponentLLM); err == nil {
		tenantLLM = &cfg
	} else if !errors.Is(err, storage.ErrNotFound) {
		return nil, storage.LoadedAgent{}, storage.Campaign{}, fmt.Errorf("wirenpc: load NPCs: tenant LLM config: %w", err)
	}

	specs := make([]npcSpec, 0, len(chars))
	// bound[i] is specs[i]'s own LLM Provider Config (nil = unbound). Models are
	// resolved after the loop, once the session's provider is known.
	bound := make([]*storage.ProviderConfig, 0, len(chars)+1)
	var primary storage.LoadedAgent
	for i, c := range chars {
		loaded, err := st.LoadAgent(ctx, c.ID)
		if err != nil {
			return nil, storage.LoadedAgent{}, storage.Campaign{}, err
		}
		if i == 0 {
			primary = loaded
		}
		spec, err := npcSpecFromAgent(loaded.Agent)
		if err != nil {
			return nil, storage.LoadedAgent{}, storage.Campaign{}, err
		}
		bound = append(bound, loaded.LLMConfig)
		// Hydrate this NPC's Tool Grants from its DB rows (#113): tool
		// availability is data-driven, not compiled in. An NPC with no rows gets
		// no grants, so its GrantSet declares no Tool to the LLM (least-privilege).
		//
		// CONTRACT: grants are read ONCE here — at RunFromDB, i.e. per Voice
		// Session start — and the resulting GrantSet is read-only for the
		// session's life. A grant row added or removed mid-session (e.g. a GM
		// toggle via #117) takes effect on the NEXT Voice Session, not the running
		// one.
		grantRows, err := st.ListToolGrants(ctx, c.ID)
		if err != nil {
			return nil, storage.LoadedAgent{}, storage.Campaign{}, err
		}
		spec.grants = grantsFromRows(grantRows)
		specs = append(specs, spec)
	}

	// Append the auto-created Butler LAST (#299): it joins the voiced Cast as a
	// regular candidate, reachable only by explicit GM address (Address-Only,
	// ADR-0024), so the primary (first) Character is untouched. Every Campaign
	// auto-creates its Butler (ADR-0009), so ErrNotFound is not expected in
	// practice; it is tolerated (a Campaign lacking one simply voices no Butler)
	// rather than failing the whole session load.
	butler, err := st.GetButler(ctx, campaign.ID)
	switch {
	case err == nil:
		bspec, butlerLLM, err := butlerSpec(ctx, st, butler)
		if err != nil {
			return nil, storage.LoadedAgent{}, storage.Campaign{}, err
		}
		specs = append(specs, bspec)
		bound = append(bound, butlerLLM)
	case errors.Is(err, storage.ErrNotFound):
		// No Butler for this Campaign — skip it (ADR-0009 makes this unreachable
		// for trigger-created Campaigns).
	default:
		return nil, storage.LoadedAgent{}, storage.Campaign{}, fmt.Errorf("wirenpc: load NPCs: get butler: %w", err)
	}

	// Resolve the model each NPC's engine runs (#227): its bound LLM
	// provider_config model, else the tenant-level fallback — but only from a
	// row of the SESSION's provider ([resolveNPCModel]); any spec still without
	// a model (Butler included) gets that provider's default, named
	// ([defaultEmptyModels]).
	sessionProvider := sessionLLMProviderID(primary.LLMConfig, tenantLLM, llmDefault)
	for i := range specs {
		specs[i].model = resolveNPCModel(bound[i], tenantLLM, sessionProvider)
	}
	defaultEmptyModels(specs, sessionProvider, llmDefault)

	return specs, primary, campaign, nil
}

// defaultButlerPersona is the system persona a Butler runs with when its persona
// column is empty (#299): the auto-Butler trigger seeds no persona text, so
// without this the Butler would answer under a blank Persona. The GM can override
// it via the Agent editor.
const defaultButlerPersona = `You are Glyphoxa, the session's assistant. You help the Game Master run the game: answer questions about the campaign, roll dice, and recall what has happened. Keep answers short and clear, and use your granted tools when they help.`

// butlerSpec maps the auto-created Butler Agent to the npcSpec the voice loop
// voices it from (#299): role butler + Address-Only (so ambient heuristics never
// route to it), the default persona when its column is empty, its resolved model,
// and its hydrated Tool Grants (dice + the knowledge grants the trigger seeds). An
// empty VoiceID is allowed — a voiceless Butler answers as text only. The
// Butler's own LLM Provider Config (nil = unbound) is returned beside the spec:
// the caller resolves every model once the session's provider is known.
func butlerSpec(ctx context.Context, st *storage.Store, butler storage.Agent) (npcSpec, *storage.ProviderConfig, error) {
	loaded, err := st.LoadAgent(ctx, butler.ID)
	if err != nil {
		return npcSpec{}, nil, err
	}
	spec, err := npcSpecFromAgent(loaded.Agent)
	if err != nil {
		return npcSpec{}, nil, err
	}
	spec.role = string(storage.AgentRoleButler)
	spec.addressOnly = true
	if strings.TrimSpace(spec.persona) == "" {
		spec.persona = defaultButlerPersona
	}
	grantRows, err := st.ListToolGrants(ctx, butler.ID)
	if err != nil {
		return npcSpec{}, nil, err
	}
	spec.grants = grantsFromRows(grantRows)
	return spec, loaded.LLMConfig, nil
}

// resolveNPCModel picks the model id for one NPC's engine (#227): the Agent's own
// bound LLM provider_config model, else the tenant-level LLM model — each ONLY
// when that row belongs to sessionProvider, the provider whose adapter serves
// the whole Roster (#702). A row on another provider names a model of another
// API: handing it to the session's adapter fails every turn of that NPC. No
// usable row yields "", which the roster load then resolves to the session
// provider's default ([defaultEmptyModels]).
func resolveNPCModel(bound, tenant *storage.ProviderConfig, sessionProvider string) string {
	for _, row := range []*storage.ProviderConfig{bound, tenant} {
		if row != nil && row.Model != "" && row.Provider == sessionProvider {
			return row.Model
		}
	}
	return ""
}

// sessionLLMProviderID names the provider whose adapter serves the whole Roster:
// the primary Agent's bound LLM config, else the Tenant's 'llm' row, else the
// deployment default ([llmbuild.DeploymentDefault.Select]) — never empty. It
// mirrors [effectiveComponentConfig], which [resolveSessionKeys] uses to pick
// the key and Config.llmProviderID, so the models resolved against it belong to
// the adapter that will be called.
func sessionLLMProviderID(primaryBound, tenant *storage.ProviderConfig, d llmbuild.DeploymentDefault) string {
	effective := primaryBound
	if effective == nil {
		effective = tenant
	}
	providerID, _ := d.Select(effective)
	return providerID
}

// defaultEmptyModels resolves every model-less spec to the VOICE model d names
// for providerID ([llmbuild.DeploymentDefault.VoiceModel]: the deployment
// default's model when providerID is — or, being empty, falls to — the
// deployment default provider; else the provider's own default, where an
// Anthropic session gets Claude Haiku rather than the flagship, #702). The spec's model is both what the engine
// requests and what the spend meter prices, and the meter has no row for
// (provider, ""): an empty model was charged at the conservative fallback, about
// 30x the real Groq rate, so a platform-key trial tenant (no provider_config at
// all) tripped its allowance after a few cents of real spend. Naming the default
// here keeps the requested and the metered model identical.
func defaultEmptyModels(specs []npcSpec, providerID string, d llmbuild.DeploymentDefault) {
	for i := range specs {
		if specs[i].model == "" {
			specs[i].model = d.VoiceModel(providerID, "")
		}
	}
}

// grantsFromRows hydrates an Agent's persisted Tool Grant rows into the in-memory
// [tool.Grant]s the voice loop builds its GrantSet from (#113). It delegates to
// the canonical [storage.GrantsFromRows] so the live loop and the grant RPC's
// AC4 hydration test share ONE mapping and can't drift (issue #215) — the
// behaviour is unchanged, this is just the single source of truth.
func grantsFromRows(rows []storage.ToolGrant) []tool.Grant {
	return storage.GrantsFromRows(rows)
}

// scopeGrants narrows the hydrated Tool Grants of a session's Roster to what
// each Agent may actually be offered (ADR-0071). It is the HARD guarantee behind
// the Butler-only rule: only a granted Tool is declared to the model or
// executable by the loop, so a grant dropped here can never run, whatever row
// sits in tool_agent_grant (a hand-written row, a bundle imported by an older
// build, a grant made before the Tool became role-restricted).
//
//   - A Butler-only Tool ([tool.IsButlerOnly]) is dropped from every spec whose
//     role is not "butler".
//   - web_search is dropped from every spec, the Butler's included, when
//     webSearchOffered is false: no Search Backend resolves for the Tenant, or
//     the deployment switched web search off. The Tool stays registered (the
//     catalog is mode-independent) but is absent from the model's declarations,
//     so the Butler does not promise a lookup it cannot make.
//
// It is pure: the input slice and its grants are not modified, and a spec with
// nothing to drop keeps its own grants slice.
func scopeGrants(specs []npcSpec, webSearchOffered bool) []npcSpec {
	out := make([]npcSpec, len(specs))
	for i, spec := range specs {
		out[i] = spec
		butler := spec.role == string(storage.AgentRoleButler)
		drop := func(g tool.Grant) bool {
			if tool.IsButlerOnly(g.ToolName) && !butler {
				return true
			}
			return g.ToolName == tool.WebSearchName && !webSearchOffered
		}
		if !slices.ContainsFunc(spec.grants, drop) {
			continue
		}
		kept := make([]tool.Grant, 0, len(spec.grants))
		for _, g := range spec.grants {
			if !drop(g) {
				kept = append(kept, g)
			}
		}
		out[i].grants = kept
	}
	return out
}

// npcSpecFromAgent maps a storage.Agent (vendor-neutral) to the voice-domain
// npcSpec, deserializing the opaque Voice JSONB into a tts.Voice.
func npcSpecFromAgent(a storage.Agent) (npcSpec, error) {
	// Delegate to the canonical storage.VoiceFromJSON mapper so the live loop and
	// the Campaign RPC editor read the voice column through ONE decoder and can't
	// drift (#224) — the same single-source pattern as grantsFromRows (#215). The
	// null-Settings normalization lives in the mapper now.
	voice, err := storage.VoiceFromJSON(a.Voice)
	if err != nil {
		return npcSpec{}, fmt.Errorf("wirenpc: unmarshal voice for agent %s: %w", a.ID, err)
	}
	return npcSpec{
		agentID: a.ID.String(),
		name:    a.Name,
		persona: a.Persona,
		voice:   voice,
		aliases: a.Aliases,
	}, nil
}
