package glyphoxatools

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

func (s *Service) resolveAgent(ctx context.Context, campaignID uuid.UUID, target string) (storage.Agent, []storage.Agent, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return storage.Agent{}, nil, fmt.Errorf("%w: target agent name or id must not be empty", ErrInvalidArgs)
	}
	agents, err := s.store.ListAgents(ctx, campaignID)
	if err != nil {
		return storage.Agent{}, nil, err
	}
	if id, err := uuid.Parse(target); err == nil {
		for _, a := range agents {
			if a.ID == id && a.CampaignID == campaignID {
				return a, agents, nil
			}
		}
		return storage.Agent{}, agents, fmt.Errorf("%w: no agent found with id %q", ErrNotFound, target)
	}
	var hits []storage.Agent
	for _, a := range agents {
		if a.CampaignID == campaignID && strings.EqualFold(a.Name, target) {
			hits = append(hits, a)
		}
	}
	if len(hits) == 0 {
		if strings.EqualFold(target, "butler") {
			for _, a := range agents {
				if a.CampaignID == campaignID && a.Role == storage.AgentRoleButler {
					return a, agents, nil
				}
			}
		}
		return storage.Agent{}, agents, fmt.Errorf("%w: no agent named %q in this campaign (available: %s)", ErrNotFound, target, allAgentNames(agents))
	}
	if len(hits) > 1 {
		return storage.Agent{}, agents, fmt.Errorf("%w: multiple agents match %q; specify the UUID instead", ErrConflict, target)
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

// --- list_voices (GM-only) --------------------------------------------------

type voiceDTO struct {
	VoiceID  string            `json:"voice_id"`
	Name     string            `json:"name"`
	Language string            `json:"language,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

func (s *Service) execListVoices(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Query string `json:"query"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if s.voices == nil {
		return Result{
			Data: map[string]any{"configured": false, "voices": []voiceDTO{}},
			Text: "Voice catalog is not configured on this server; leave voice unset so the GM can pick one in the Web UI.",
		}, nil
	}
	voices, err := s.voices(ctx, caller.TenantID)
	if err != nil {
		return Result{
			Data: map[string]any{"configured": true, "available": false, "voices": []voiceDTO{}},
			Text: "Voice catalog is currently unavailable; you can still create or edit the agent without a voice.",
		}, nil
	}
	if len(voices) == 0 {
		return Result{
			Data: map[string]any{"configured": true, "available": true, "voices": []voiceDTO{}},
			Text: "No TTS voices were returned by the voice provider.",
		}, nil
	}

	needle := strings.ToLower(strings.TrimSpace(a.Query))
	dtos := make([]voiceDTO, 0, min(len(voices), maxListedVoices))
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
		dtos = append(dtos, voiceDTO{
			VoiceID:  v.VoiceID,
			Name:     v.Name,
			Language: v.Language,
			Metadata: v.Metadata,
		})
		shown++
		if shown >= maxListedVoices {
			break
		}
	}
	if shown == 0 {
		return Result{
			Data: map[string]any{"configured": true, "available": true, "voices": []voiceDTO{}},
			Text: fmt.Sprintf("No voices matched %q (total available: %d). Call list_voices without a query to browse all voices.", a.Query, len(voices)),
		}, nil
	}
	return Result{
		Data: map[string]any{"configured": true, "available": true, "voices": dtos},
		Text: strings.TrimRight(b.String(), "\n"),
	}, nil
}

// --- create_npc (GM-only) ---------------------------------------------------

func (s *Service) execCreateNPC(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Name        string   `json:"name"`
		Title       string   `json:"title"`
		Persona     string   `json:"persona"`
		Aliases     []string `json:"aliases"`
		AddressOnly bool     `json:"address_only"`
		Voice       string   `json:"voice"`
		Tools       []string `json:"tools"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
	}

	catalog := voiceToolCatalog()
	var validTools, invalidTools []string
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

	lang := s.campaignLanguage(ctx, caller)
	id, err := s.store.CreateAgentWithNPCNode(ctx, storage.NewAgent{
		CampaignID:  caller.CampaignID,
		Role:        storage.AgentRoleCharacter,
		Name:        name,
		Title:       strings.TrimSpace(a.Title),
		Persona:     strings.TrimSpace(a.Persona),
		Voice:       applyVoiceSelection(nil, a.Voice, lang),
		AddressOnly: a.AddressOnly,
		Aliases:     cleanStrings(a.Aliases),
	})
	if err != nil {
		return Result{}, mapStoreErr("create_npc", err)
	}

	var granted, grantErrs []string
	for _, tn := range validTools {
		if err := s.store.UpsertToolGrant(ctx, storage.NewToolGrant{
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
	voice := strings.TrimSpace(a.Voice)
	if voice != "" {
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

	return Result{
		Data: map[string]any{
			"id":            id.String(),
			"name":          name,
			"role":          string(storage.AgentRoleCharacter),
			"voice_id":      voice,
			"granted_tools": granted,
			"skipped_tools": invalidTools,
		},
		Text:    b.String(),
		Targets: map[string]string{"agent_id": id.String()},
	}, nil
}

// --- update_agent (GM-only) -------------------------------------------------

func (s *Service) execUpdateAgent(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target      string    `json:"target"`
		Name        *string   `json:"name"`
		Title       *string   `json:"title"`
		Persona     *string   `json:"persona"`
		Aliases     *[]string `json:"aliases"`
		AddressOnly *bool     `json:"address_only"`
		Voice       *string   `json:"voice"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	existing, _, err := s.resolveAgent(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("update_agent: %w", err)
	}

	upd := storage.AgentUpdate{
		ID:                    existing.ID,
		CampaignID:            caller.CampaignID,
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
			return Result{}, fmt.Errorf("%w: name must not be empty", ErrInvalidArgs)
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
		upd.Voice = applyVoiceSelection(existing.Voice, *a.Voice, s.campaignLanguage(ctx, caller))
	}

	updated, err := s.store.UpdateAgent(ctx, upd)
	if err != nil {
		return Result{}, mapStoreErr("update_agent", err)
	}
	if existing.Role == storage.AgentRoleCharacter && existing.Name != updated.Name {
		_ = s.store.RenameAgentNode(ctx, caller.CampaignID, existing.ID, existing.Name, updated.Name)
	}

	voiceID := unmarshalVoice(updated.Voice)
	displayVoice := voiceID
	if displayVoice == "" {
		displayVoice = "unset"
	}
	return Result{
		Data: map[string]any{
			"id":           updated.ID.String(),
			"role":         string(updated.Role),
			"name":         updated.Name,
			"voice_id":     voiceID,
			"address_only": updated.AddressOnly,
		},
		Text: fmt.Sprintf("Updated %s %q (id: %s, voice: %s, address_only: %t).",
			updated.Role, updated.Name, updated.ID, displayVoice, updated.AddressOnly),
		Targets: map[string]string{"agent_id": updated.ID.String()},
	}, nil
}

// --- delete_agent (GM-only, blocked on SurfaceVoice) ------------------------

func (s *Service) execDeleteAgent(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target string `json:"target"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	existing, _, err := s.resolveAgent(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("delete_agent: %w", err)
	}
	if existing.Role == storage.AgentRoleButler {
		return Result{}, fmt.Errorf("delete_agent: %w", ErrButlerProtected)
	}
	if err := s.store.DeleteAgent(ctx, caller.CampaignID, existing.ID); err != nil {
		return Result{}, mapStoreErr("delete_agent", err)
	}
	return Result{
		Data: map[string]any{
			"id":      existing.ID.String(),
			"name":    existing.Name,
			"deleted": true,
		},
		Text:    fmt.Sprintf("Deleted Character NPC %q (id: %s).", existing.Name, existing.ID),
		Targets: map[string]string{"agent_id": existing.ID.String()},
	}, nil
}

// --- set_tool_grant (GM-only) -----------------------------------------------

func (s *Service) execSetToolGrant(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Target   string `json:"target"`
		ToolName string `json:"tool_name"`
		Granted  *bool  `json:"granted"`
		Config   string `json:"config"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if a.Granted == nil {
		return Result{}, fmt.Errorf("%w: granted is required", ErrInvalidArgs)
	}
	toolName := strings.TrimSpace(a.ToolName)
	catalog := voiceToolCatalog()
	registered, ok := catalog.Get(toolName)
	if !ok {
		return Result{}, fmt.Errorf("%w: unknown voice tool %q", ErrInvalidArgs, toolName)
	}
	existing, _, err := s.resolveAgent(ctx, caller.CampaignID, a.Target)
	if err != nil {
		return Result{}, fmt.Errorf("set_tool_grant: %w", err)
	}

	targets := map[string]string{
		"agent_id":  existing.ID.String(),
		"tool_name": registered.Name(),
	}

	if *a.Granted {
		if tool.IsButlerOnly(registered.Name()) && existing.Role != storage.AgentRoleButler {
			return Result{}, fmt.Errorf("%w: tool %q is available to the Butler only", ErrForbidden, registered.Name())
		}
		var cfg json.RawMessage
		if raw := strings.TrimSpace(a.Config); raw != "" {
			if !json.Valid([]byte(raw)) {
				return Result{}, fmt.Errorf("%w: config must be valid JSON", ErrInvalidArgs)
			}
			cfg = json.RawMessage(raw)
		}
		if err := s.store.UpsertToolGrant(ctx, storage.NewToolGrant{
			AgentID:  existing.ID,
			ToolName: registered.Name(),
			Config:   cfg,
		}); err != nil {
			return Result{}, mapStoreErr("set_tool_grant", err)
		}
		text := fmt.Sprintf("Enabled %s on %s %q (takes effect in the next voice session).",
			registered.Name(), existing.Role, existing.Name)
		if len(cfg) > 0 {
			text = fmt.Sprintf("Enabled %s on %s %q with config %s (takes effect in the next voice session).",
				registered.Name(), existing.Role, existing.Name, string(cfg))
		}
		return Result{
			Data: map[string]any{
				"agent_id":  existing.ID.String(),
				"tool_name": registered.Name(),
				"granted":   true,
			},
			Text:    text,
			Targets: targets,
		}, nil
	}

	if err := s.store.DeleteToolGrant(ctx, existing.ID, registered.Name()); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return Result{}, mapStoreErr("set_tool_grant", err)
	}
	return Result{
		Data: map[string]any{
			"agent_id":  existing.ID.String(),
			"tool_name": registered.Name(),
			"granted":   false,
		},
		Text: fmt.Sprintf("Disabled %s on %s %q (takes effect in the next voice session).",
			registered.Name(), existing.Role, existing.Name),
		Targets: targets,
	}, nil
}
