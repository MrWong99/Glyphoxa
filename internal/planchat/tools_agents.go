package planchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// Cast / Agent / Voice / Tool-Grant management tools for the GM planning chat.

const (
	maxListedVoices = 30
)

// resolveAgent finds one Agent in campaignID by UUID or case-insensitive name
// (matching Butler or Character NPCs). Returns a descriptive error on miss or
// ambiguity.
func resolveAgent(ctx context.Context, store ManagementStore, campaignID uuid.UUID, target string) (storage.Agent, []storage.Agent, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return storage.Agent{}, nil, errors.New("target agent name or id must not be empty")
	}
	agents, err := store.ListAgents(ctx, campaignID)
	if err != nil {
		return storage.Agent{}, nil, err
	}
	if id, err := uuid.Parse(target); err == nil {
		for _, a := range agents {
			if a.ID == id && a.CampaignID == campaignID {
				return a, agents, nil
			}
		}
		return storage.Agent{}, agents, fmt.Errorf("no agent found with id %q", target)
	}
	var hits []storage.Agent
	for _, a := range agents {
		if a.CampaignID == campaignID && strings.EqualFold(a.Name, target) {
			hits = append(hits, a)
		}
	}
	if len(hits) == 0 {
		// Fallback: allow "butler" to address the campaign's Butler unambiguously.
		if strings.EqualFold(target, "butler") {
			for _, a := range agents {
				if a.CampaignID == campaignID && a.Role == storage.AgentRoleButler {
					return a, agents, nil
				}
			}
		}
		return storage.Agent{}, agents, fmt.Errorf("no agent named %q in this campaign (available: %s)", target, allAgentNames(agents))
	}
	if len(hits) > 1 {
		return storage.Agent{}, agents, fmt.Errorf("multiple agents match %q; specify the agent's UUID instead", target)
	}
	return hits[0], agents, nil
}

func allAgentNames(agents []storage.Agent) string {
	if len(agents) == 0 {
		return "none"
	}
	names := make([]string, 0, len(agents))
	for _, a := range agents {
		names = append(names, fmt.Sprintf("%s (%s)", a.Name, a.Role))
	}
	return strings.Join(names, ", ")
}

// --- list_agents ------------------------------------------------------------

type listAgentsTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (listAgentsTool) Name() string { return "list_agents" }

func (listAgentsTool) Description() string {
	return "List the campaign's Butler and all Character NPCs with their IDs, roles, titles, aliases, " +
		"address-only setting, assigned voice ID, persona excerpt, and currently granted voice tools, " +
		"plus the list of all grantable voice tools."
}

func (listAgentsTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type": "object", "properties": {}}`)
}

func (listAgentsTool) ReadOnly() bool      { return true }
func (listAgentsTool) SupportsScope() bool { return false }

func (t listAgentsTool) Execute(ctx context.Context, _ json.RawMessage, _ any) (string, error) {
	agents, err := t.store.ListAgents(ctx, t.campaignID)
	if err != nil {
		return "", fmt.Errorf("list_agents: %w", err)
	}
	var b strings.Builder
	if len(agents) == 0 {
		b.WriteString("No agents found in this campaign.\n")
	} else {
		b.WriteString("Campaign agents:\n")
		for _, a := range agents {
			grants, gerr := t.store.ListToolGrants(ctx, a.ID)
			grantParts := make([]string, 0, len(grants))
			if gerr == nil {
				for _, g := range grants {
					if len(g.Config) > 0 && string(g.Config) != "null" {
						grantParts = append(grantParts, fmt.Sprintf("%s(%s)", g.ToolName, string(g.Config)))
					} else {
						grantParts = append(grantParts, g.ToolName)
					}
				}
				slices.Sort(grantParts)
			}
			voiceID := unmarshalVoice(a.Voice)
			if voiceID == "" {
				voiceID = "unset"
			}
			var entry strings.Builder
			fmt.Fprintf(&entry, "- %s [%s] (id: %s)", a.Name, a.Role, a.ID)
			if strings.TrimSpace(a.Title) != "" {
				fmt.Fprintf(&entry, ", title: %q", a.Title)
			}
			fmt.Fprintf(&entry, ", voice: %s, address_only: %t", voiceID, a.AddressOnly)
			if len(a.Aliases) > 0 {
				fmt.Fprintf(&entry, ", aliases: [%s]", strings.Join(a.Aliases, ", "))
			}
			if len(grantParts) > 0 {
				fmt.Fprintf(&entry, ", tools: [%s]", strings.Join(grantParts, ", "))
			} else {
				entry.WriteString(", tools: []")
			}
			if p := strings.TrimSpace(a.Persona); p != "" {
				fmt.Fprintf(&entry, "\n  Persona: %s", textnorm.TruncateRunesEllipsis(p, 240))
			}
			entry.WriteString("\n")
			if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(entry.String()) > toolResultBudget-400 {
				b.WriteString("- … (additional agents omitted)\n")
				break
			}
			b.WriteString(entry.String())
		}
	}

	catalog := voiceToolCatalog().Tools()
	toolNames := make([]string, 0, len(catalog))
	for _, tl := range catalog {
		toolNames = append(toolNames, tl.Name())
	}
	fmt.Fprintf(&b, "Grantable voice tools: %s", strings.Join(toolNames, ", "))
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- list_voices ------------------------------------------------------------

type listVoicesTool struct {
	lister   VoiceLister
	tenantID uuid.UUID
}

func (listVoicesTool) Name() string { return "list_voices" }

func (listVoicesTool) Description() string {
	return "List available TTS voices for this tenant (name, voice_id, language, and style/gender labels). " +
		"Use this before creating or updating an NPC or Butler when you want to assign a real voice_id."
}

func (listVoicesTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Optional filter keyword (e.g. gender, accent, tone, language, or voice name)."}
  }
}`)
}

func (listVoicesTool) ReadOnly() bool      { return true }
func (listVoicesTool) SupportsScope() bool { return false }

func (t listVoicesTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	if t.lister == nil {
		return "Voice catalog is not configured on this server; leave voice unset so the GM can pick one in the Web UI.", nil
	}
	var a struct {
		Query string `json:"query"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &a); err != nil {
			return "", fmt.Errorf("list_voices: invalid arguments: %w", err)
		}
	}
	voices, err := t.lister(ctx, t.tenantID)
	if err != nil {
		return fmt.Sprintf("Voice catalog is currently unavailable (%s); you can still create or edit the agent without a voice.", err.Error()), nil
	}
	if len(voices) == 0 {
		return "No TTS voices were returned by the voice provider.", nil
	}

	needle := strings.ToLower(strings.TrimSpace(a.Query))
	var b strings.Builder
	shown := 0
	for _, v := range voices {
		metaParts := make([]string, 0, len(v.Metadata)+1)
		if v.Language != "" {
			metaParts = append(metaParts, "lang="+v.Language)
		}
		metaKeys := make([]string, 0, len(v.Metadata))
		for k := range v.Metadata {
			metaKeys = append(metaKeys, k)
		}
		slices.Sort(metaKeys)
		for _, k := range metaKeys {
			if val := strings.TrimSpace(v.Metadata[k]); val != "" {
				metaParts = append(metaParts, k+"="+val)
			}
		}
		metaStr := strings.Join(metaParts, ", ")
		if needle != "" {
			haystack := strings.ToLower(v.Name + " " + v.VoiceID + " " + metaStr)
			if !strings.Contains(haystack, needle) {
				continue
			}
		}
		line := fmt.Sprintf("- %s (voice_id: %s)", v.Name, v.VoiceID)
		if metaStr != "" {
			line += " — " + textnorm.TruncateRunesEllipsis(metaStr, 140)
		}
		line += "\n"
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(line) > toolResultBudget {
			break
		}
		b.WriteString(line)
		shown++
		if shown >= maxListedVoices {
			break
		}
	}
	if shown == 0 {
		return fmt.Sprintf("No voices matched %q (total available: %d). Call list_voices without a query to browse all voices.", a.Query, len(voices)), nil
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// --- create_npc -------------------------------------------------------------

type createNPCTool struct {
	store      ManagementStore
	campaignID uuid.UUID
	language   string
}

func (createNPCTool) Name() string { return "create_npc" }

func (createNPCTool) Description() string {
	return "Create a new voiced Character NPC in this campaign (and its linked NPC wiki entry). " +
		"Can configure name, title, persona, aliases, address_only, TTS voice_id, and initial voice tool grants " +
		"(such as web_search, dice, kg_query, transcript_search, remember_knowledge, locate_entity, whats_nearby, recap) in one step."
}

func (createNPCTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "The NPC's display name (required)."},
    "title": {"type": "string", "description": "Short role or epithet, e.g. \"Core Keeper Scholar\"."},
    "persona": {"type": "string", "description": "Markdown description of personality, knowledge, backstory, and speaking style."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Optional nicknames or alternate names players might call this NPC."},
    "address_only": {"type": "boolean", "description": "If true, players must name the NPC explicitly each time (no follow-up continuation). Defaults to false."},
    "voice": {"type": "string", "description": "Optional TTS voice_id (from list_voices). Leave empty if unset."},
    "tools": {"type": "array", "items": {"type": "string"}, "description": "Optional list of voice tool names to grant immediately, e.g. [\"web_search\", \"kg_query\"]."}
  },
  "required": ["name"]
}`)
}

func (createNPCTool) ReadOnly() bool      { return false }
func (createNPCTool) DirectWrite() bool   { return true }
func (createNPCTool) SupportsScope() bool { return false }

func (t createNPCTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Name        string   `json:"name"`
		Title       string   `json:"title"`
		Persona     string   `json:"persona"`
		Aliases     []string `json:"aliases"`
		AddressOnly bool     `json:"address_only"`
		Voice       string   `json:"voice"`
		Tools       []string `json:"tools"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("create_npc: invalid arguments: %w", err)
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return "", errors.New("create_npc: name must not be empty")
	}

	catalog := voiceToolCatalog()
	var validTools []string
	var invalidTools []string
	seen := map[string]bool{}
	for _, raw := range a.Tools {
		tn := strings.TrimSpace(raw)
		if tn == "" || seen[tn] {
			continue
		}
		seen[tn] = true
		if _, ok := catalog.Get(tn); !ok || tool.IsButlerOnly(tn) {
			invalidTools = append(invalidTools, tn)
			continue
		}
		validTools = append(validTools, tn)
	}

	id, err := t.store.CreateAgentWithNPCNode(ctx, storage.NewAgent{
		CampaignID:  t.campaignID,
		Role:        storage.AgentRoleCharacter,
		Name:        name,
		Title:       strings.TrimSpace(a.Title),
		Persona:     strings.TrimSpace(a.Persona),
		Voice:       applyVoiceSelection(nil, a.Voice, t.language),
		AddressOnly: a.AddressOnly,
		Aliases:     cleanStrings(a.Aliases),
	})
	if err != nil {
		return "", fmt.Errorf("create_npc: %w", err)
	}

	var granted []string
	var grantErrs []string
	for _, tn := range validTools {
		if err := t.store.UpsertToolGrant(ctx, storage.NewToolGrant{
			AgentID:  id,
			ToolName: tn,
		}); err != nil {
			grantErrs = append(grantErrs, fmt.Sprintf("%s (%v)", tn, err))
		} else {
			granted = append(granted, tn)
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Created Character NPC %q (id: %s) with linked NPC wiki entry.", name, id)
	if voice := strings.TrimSpace(a.Voice); voice != "" {
		fmt.Fprintf(&b, " Voice: %s.", voice)
	} else {
		b.WriteString(" Voice: unset.")
	}
	if len(granted) > 0 {
		fmt.Fprintf(&b, " Granted voice tools: %s.", strings.Join(granted, ", "))
	}
	if len(invalidTools) > 0 {
		fmt.Fprintf(&b, " Unknown or disallowed tools skipped: %s.", strings.Join(invalidTools, ", "))
	}
	if len(grantErrs) > 0 {
		fmt.Fprintf(&b, " Tool grant errors: %s.", strings.Join(grantErrs, "; "))
	}
	return b.String(), nil
}

// --- update_agent -----------------------------------------------------------

type updateAgentTool struct {
	store      ManagementStore
	campaignID uuid.UUID
	language   string
}

func (updateAgentTool) Name() string { return "update_agent" }

func (updateAgentTool) Description() string {
	return "Update an existing Character NPC or the campaign's Butler. Only fields you supply are changed; " +
		"omitted fields stay as they are. The Butler always remains address_only=true."
}

func (updateAgentTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Current name or UUID of the Agent (NPC or Butler) to update."},
    "name": {"type": "string", "description": "New display name."},
    "title": {"type": "string", "description": "New title/epithet (pass \"\" to clear)."},
    "persona": {"type": "string", "description": "New persona markdown (pass \"\" to clear)."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Replacement alias list (pass [] to clear)."},
    "address_only": {"type": "boolean", "description": "Whether the NPC requires explicit name addressing (ignored for Butler)."},
    "voice": {"type": "string", "description": "New TTS voice_id (pass \"\" to clear)."}
  },
  "required": ["target"]
}`)
}

func (updateAgentTool) ReadOnly() bool      { return false }
func (updateAgentTool) DirectWrite() bool   { return true }
func (updateAgentTool) SupportsScope() bool { return false }

func (t updateAgentTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Target      string    `json:"target"`
		Name        *string   `json:"name"`
		Title       *string   `json:"title"`
		Persona     *string   `json:"persona"`
		Aliases     *[]string `json:"aliases"`
		AddressOnly *bool     `json:"address_only"`
		Voice       *string   `json:"voice"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("update_agent: invalid arguments: %w", err)
	}
	existing, _, err := resolveAgent(ctx, t.store, t.campaignID, a.Target)
	if err != nil {
		return "", fmt.Errorf("update_agent: %w", err)
	}

	upd := storage.AgentUpdate{
		ID:                    existing.ID,
		CampaignID:            t.campaignID,
		Name:                  existing.Name,
		Title:                 existing.Title,
		Persona:               existing.Persona,
		Voice:                 existing.Voice,
		VoiceProviderConfigID: existing.VoiceProviderConfigID,
		LLMProviderConfigID:   existing.LLMProviderConfigID,
		AddressOnly:           existing.AddressOnly,
		Aliases:               existing.Aliases,
	}
	if a.Name != nil {
		n := strings.TrimSpace(*a.Name)
		if n == "" {
			return "", errors.New("update_agent: name must not be empty")
		}
		upd.Name = n
	}
	if a.Title != nil {
		upd.Title = strings.TrimSpace(*a.Title)
	}
	if a.Persona != nil {
		upd.Persona = strings.TrimSpace(*a.Persona)
	}
	if a.Aliases != nil {
		upd.Aliases = cleanStrings(*a.Aliases)
	}
	if a.AddressOnly != nil {
		upd.AddressOnly = *a.AddressOnly
	}
	if existing.Role == storage.AgentRoleButler {
		upd.AddressOnly = true
	}
	if a.Voice != nil {
		upd.Voice = applyVoiceSelection(existing.Voice, *a.Voice, t.language)
	}

	updated, err := t.store.UpdateAgent(ctx, upd)
	if err != nil {
		return "", fmt.Errorf("update_agent: %w", err)
	}
	if existing.Role == storage.AgentRoleCharacter && existing.Name != updated.Name {
		_ = t.store.RenameAgentNode(ctx, t.campaignID, existing.ID, existing.Name, updated.Name)
	}

	voiceID := unmarshalVoice(updated.Voice)
	if voiceID == "" {
		voiceID = "unset"
	}
	return fmt.Sprintf("Updated %s %q (id: %s, voice: %s, address_only: %t).",
		updated.Role, updated.Name, updated.ID, voiceID, updated.AddressOnly), nil
}

// --- delete_agent -----------------------------------------------------------

type deleteAgentTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (deleteAgentTool) Name() string { return "delete_agent" }

func (deleteAgentTool) Description() string {
	return "Delete a Character NPC from this campaign. The campaign's Butler cannot be deleted."
}

func (deleteAgentTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Character NPC to delete."}
  },
  "required": ["target"]
}`)
}

func (deleteAgentTool) ReadOnly() bool      { return false }
func (deleteAgentTool) DirectWrite() bool   { return true }
func (deleteAgentTool) SupportsScope() bool { return false }

func (t deleteAgentTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("delete_agent: invalid arguments: %w", err)
	}
	existing, _, err := resolveAgent(ctx, t.store, t.campaignID, a.Target)
	if err != nil {
		return "", fmt.Errorf("delete_agent: %w", err)
	}
	if existing.Role == storage.AgentRoleButler {
		return "", errors.New("delete_agent: the campaign's Butler cannot be deleted")
	}
	if err := t.store.DeleteAgent(ctx, t.campaignID, existing.ID); err != nil {
		if errors.Is(err, storage.ErrButlerUndeletable) {
			return "", errors.New("delete_agent: the campaign's Butler cannot be deleted")
		}
		return "", fmt.Errorf("delete_agent: %w", err)
	}
	return fmt.Sprintf("Deleted Character NPC %q (id: %s).", existing.Name, existing.ID), nil
}

// --- set_tool_grant ---------------------------------------------------------

type setToolGrantTool struct {
	store      ManagementStore
	campaignID uuid.UUID
}

func (setToolGrantTool) Name() string { return "set_tool_grant" }

func (setToolGrantTool) Description() string {
	return "Grant or revoke a voice session Tool on any Agent (Character NPC or Butler), with optional JSON scope config. " +
		"Valid tools: web_search, dice, kg_query, transcript_search, remember_knowledge, locate_entity, whats_nearby, recap. " +
		"Takes effect on the next voice session."
}

func (setToolGrantTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Agent (NPC or Butler)."},
    "tool_name": {"type": "string", "description": "Built-in voice tool name, e.g. \"web_search\", \"dice\", \"kg_query\"."},
    "granted": {"type": "boolean", "description": "true to enable the tool, false to revoke it."},
    "config": {"type": "string", "description": "Optional JSON scope config (only used when granted=true), e.g. '{\"scope\":\"self\"}' or '{\"scope\":\"campaign\"}'."}
  },
  "required": ["target", "tool_name", "granted"]
}`)
}

func (setToolGrantTool) ReadOnly() bool      { return false }
func (setToolGrantTool) DirectWrite() bool   { return true }
func (setToolGrantTool) SupportsScope() bool { return false }

func (t setToolGrantTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Target   string `json:"target"`
		ToolName string `json:"tool_name"`
		Granted  bool   `json:"granted"`
		Config   string `json:"config"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("set_tool_grant: invalid arguments: %w", err)
	}
	toolName := strings.TrimSpace(a.ToolName)
	catalog := voiceToolCatalog()
	registered, ok := catalog.Get(toolName)
	if !ok {
		return "", fmt.Errorf("set_tool_grant: unknown voice tool %q", toolName)
	}
	existing, _, err := resolveAgent(ctx, t.store, t.campaignID, a.Target)
	if err != nil {
		return "", fmt.Errorf("set_tool_grant: %w", err)
	}
	if a.Granted {
		if tool.IsButlerOnly(registered.Name()) && existing.Role != storage.AgentRoleButler {
			return "", fmt.Errorf("set_tool_grant: tool %q is available to the Butler only", registered.Name())
		}
		var cfg json.RawMessage
		if raw := strings.TrimSpace(a.Config); raw != "" {
			if !json.Valid([]byte(raw)) {
				return "", errors.New("set_tool_grant: config must be valid JSON")
			}
			cfg = json.RawMessage(raw)
		}
		if err := t.store.UpsertToolGrant(ctx, storage.NewToolGrant{
			AgentID:  existing.ID,
			ToolName: registered.Name(),
			Config:   cfg,
		}); err != nil {
			return "", fmt.Errorf("set_tool_grant: %w", err)
		}
		if len(cfg) > 0 {
			return fmt.Sprintf("Enabled %s on %s %q with config %s (takes effect in the next voice session).",
				registered.Name(), existing.Role, existing.Name, string(cfg)), nil
		}
		return fmt.Sprintf("Enabled %s on %s %q (takes effect in the next voice session).",
			registered.Name(), existing.Role, existing.Name), nil
	}

	if err := t.store.DeleteToolGrant(ctx, existing.ID, registered.Name()); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", fmt.Errorf("set_tool_grant: %w", err)
	}
	return fmt.Sprintf("Disabled %s on %s %q (takes effect in the next voice session).",
		registered.Name(), existing.Role, existing.Name), nil
}
