package glyphoxatools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

const (
	defaultProposalsLimit  = 25
	maxProposalsLimit      = 100
	defaultHighlightsLimit = 15
	maxHighlightsLimit     = 50
	highlightSessionScan   = 50
)

// --- list_agents ------------------------------------------------------------

type toolGrantDTO struct {
	ToolName string `json:"tool_name"`
	Config   string `json:"config,omitempty"`
}

type agentDTO struct {
	ID          string         `json:"id"`
	Role        string         `json:"role"`
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Aliases     []string       `json:"aliases,omitempty"`
	AddressOnly bool           `json:"address_only"`
	VoiceID     string         `json:"voice_id,omitempty"`
	Persona     string         `json:"persona,omitempty"`
	Tools       []string       `json:"tools,omitempty"`
	ToolGrants  []toolGrantDTO `json:"tool_grants,omitempty"`
}

func (s *Service) execListAgents(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	if err := requireEmptyArgs(args); err != nil {
		return Result{}, err
	}
	agents, err := s.store.ListAgents(ctx, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("list_agents", err)
	}

	dtos := make([]agentDTO, 0, len(agents))
	var b strings.Builder
	if len(agents) == 0 {
		b.WriteString("No agents found in this campaign.\n")
	} else {
		b.WriteString("Campaign agents:\n")
	}
	truncated := false
	for _, a := range agents {
		grants, gerr := s.store.ListToolGrants(ctx, a.ID)
		toolNames := make([]string, 0, len(grants))
		var grantDTOs []toolGrantDTO
		grantText := make([]string, 0, len(grants))
		if gerr == nil {
			for _, g := range grants {
				toolNames = append(toolNames, g.ToolName)
				if caller.IsGM {
					dto := toolGrantDTO{ToolName: g.ToolName}
					cfg := strings.TrimSpace(string(g.Config))
					if cfg != "" && cfg != "null" {
						dto.Config = cfg
						grantText = append(grantText, fmt.Sprintf("%s(%s)", g.ToolName, cfg))
					} else {
						grantText = append(grantText, g.ToolName)
					}
					grantDTOs = append(grantDTOs, dto)
				} else {
					grantText = append(grantText, g.ToolName)
				}
			}
			slices.Sort(toolNames)
			slices.Sort(grantText)
		}

		voiceID := unmarshalVoice(a.Voice)
		dto := agentDTO{
			ID:          a.ID.String(),
			Role:        string(a.Role),
			Name:        a.Name,
			Title:       strings.TrimSpace(a.Title),
			Aliases:     a.Aliases,
			AddressOnly: a.AddressOnly,
			VoiceID:     voiceID,
			Tools:       toolNames,
		}
		if caller.IsGM {
			dto.ToolGrants = grantDTOs
		}
		if caller.IsGM || (caller.AgentID != uuid.Nil && a.ID == caller.AgentID) {
			if p := strings.TrimSpace(a.Persona); p != "" {
				dto.Persona = textnorm.TruncateRunesEllipsis(p, personaExcerpt)
			}
		}
		dtos = append(dtos, dto)

		if truncated {
			continue
		}
		displayVoice := voiceID
		if displayVoice == "" {
			displayVoice = "unset"
		}
		var entry strings.Builder
		fmt.Fprintf(&entry, "- %s [%s] (id: %s)", a.Name, a.Role, a.ID)
		if dto.Title != "" {
			fmt.Fprintf(&entry, ", title: %q", dto.Title)
		}
		fmt.Fprintf(&entry, ", voice: %s, address_only: %t", displayVoice, a.AddressOnly)
		if len(a.Aliases) > 0 {
			fmt.Fprintf(&entry, ", aliases: [%s]", strings.Join(a.Aliases, ", "))
		}
		if len(grantText) > 0 {
			fmt.Fprintf(&entry, ", tools: [%s]", strings.Join(grantText, ", "))
		} else {
			entry.WriteString(", tools: []")
		}
		if dto.Persona != "" {
			fmt.Fprintf(&entry, "\n  Persona: %s", dto.Persona)
		}
		entry.WriteString("\n")
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(entry.String()) > toolResultBudget-400 {
			b.WriteString("- … (additional agents omitted)\n")
			truncated = true
		} else {
			b.WriteString(entry.String())
		}
	}

	data := map[string]any{"agents": dtos}
	if caller.IsGM {
		catalog := voiceToolCatalog().Tools()
		grantable := make([]string, 0, len(catalog))
		for _, tl := range catalog {
			grantable = append(grantable, tl.Name())
		}
		data["grantable_tools"] = grantable
		fmt.Fprintf(&b, "Grantable voice tools: %s", strings.Join(grantable, ", "))
	}

	return Result{
		Data: data,
		Text: strings.TrimRight(b.String(), "\n"),
	}, nil
}

// --- list_characters --------------------------------------------------------

type characterDTO struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Aliases          []string   `json:"aliases,omitempty"`
	StandInVoice     string     `json:"standin_voice,omitempty"`
	StandInAllowed   bool       `json:"standin_allowed"`
	EntryReadable    bool       `json:"entry_readable"`
	NodeID           string     `json:"node_id,omitempty"`
	DiscordUserID    string     `json:"discord_user_id,omitempty"`
	StandInConsent   *bool      `json:"standin_consent,omitempty"`
	StandInConsentBy string     `json:"standin_consent_by,omitempty"`
	StandInConsentAt *time.Time `json:"standin_consent_at,omitempty"`
	PlayerHasAccount *bool      `json:"player_has_account,omitempty"`
	PlayerIsGuest    *bool      `json:"player_is_guest,omitempty"`
}

func (s *Service) execListCharacters(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	if err := requireEmptyArgs(args); err != nil {
		return Result{}, err
	}
	chars, err := s.store.ListCharacters(ctx, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("list_characters", err)
	}
	if len(chars) == 0 {
		return Result{
			Data: map[string]any{"characters": []characterDTO{}},
			Text: "No player characters are registered in this campaign yet.",
		}, nil
	}

	dtos := make([]characterDTO, 0, len(chars))
	var b strings.Builder
	b.WriteString("Player characters:\n")
	for _, c := range chars {
		voiceID := unmarshalVoice(c.StandInVoice)
		dto := characterDTO{
			ID:             c.ID.String(),
			Name:           c.Name,
			Aliases:        c.Aliases,
			StandInVoice:   voiceID,
			StandInAllowed: c.StandInAllowed(),
			EntryReadable:  c.EntryReadable,
		}
		if c.NodeID.Valid {
			dto.NodeID = c.NodeID.UUID.String()
		}
		if caller.IsGM {
			consent := c.StandInConsent
			hasAcct := c.PlayerHasAccount
			isGuest := c.PlayerIsGuest
			dto.DiscordUserID = c.DiscordUserID
			dto.StandInConsent = &consent
			dto.StandInConsentBy = c.StandInConsentBy
			dto.StandInConsentAt = c.StandInConsentAt
			dto.PlayerHasAccount = &hasAcct
			dto.PlayerIsGuest = &isGuest
		}
		dtos = append(dtos, dto)

		displayVoice := voiceID
		if displayVoice == "" {
			displayVoice = "unset"
		}
		if caller.IsGM {
			fmt.Fprintf(&b, "- %s (id: %s, discord_user_id: %s, standin_voice: %s, standin_allowed: %t)",
				c.Name, c.ID, c.DiscordUserID, displayVoice, c.StandInAllowed())
		} else {
			fmt.Fprintf(&b, "- %s (id: %s, standin_voice: %s, standin_allowed: %t)",
				c.Name, c.ID, displayVoice, c.StandInAllowed())
		}
		if len(c.Aliases) > 0 {
			fmt.Fprintf(&b, ", aliases: [%s]", strings.Join(c.Aliases, ", "))
		}
		b.WriteString("\n")
	}

	return Result{
		Data: map[string]any{"characters": dtos},
		Text: textnorm.TruncateRunesEllipsis(strings.TrimRight(b.String(), "\n"), toolResultBudget),
	}, nil
}

// --- list_scenes ------------------------------------------------------------

type sceneNPC struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type sceneDTO struct {
	ID   string     `json:"id"`
	Name string     `json:"name"`
	Note string     `json:"note,omitempty"`
	NPCs []sceneNPC `json:"npcs"`
}

func (s *Service) execListScenes(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	if err := requireEmptyArgs(args); err != nil {
		return Result{}, err
	}
	cast, err := s.characterCast(ctx, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("list_scenes", err)
	}
	scenes, err := s.store.ListScenes(ctx, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("list_scenes", err)
	}
	byID := make(map[uuid.UUID]string, len(cast))
	for _, a := range cast {
		byID[a.ID] = a.Name
	}

	dtos := make([]sceneDTO, 0, len(scenes))
	var b strings.Builder
	if len(scenes) == 0 {
		b.WriteString("No scenes are prepared yet.\n")
	} else {
		b.WriteString("Scenes:\n")
	}
	truncated := false
	for _, sc := range scenes {
		npcs := make([]sceneNPC, 0, len(sc.AgentIDs))
		names := make([]string, 0, len(sc.AgentIDs))
		for _, id := range sc.AgentIDs {
			if n, ok := byID[id]; ok {
				npcs = append(npcs, sceneNPC{ID: id.String(), Name: n})
				names = append(names, n)
			}
		}
		dto := sceneDTO{
			ID:   sc.ID.String(),
			Name: sc.Name,
			NPCs: npcs,
		}
		if caller.IsGM {
			dto.Note = sc.Note
		}
		dtos = append(dtos, dto)

		if truncated {
			continue
		}
		present := "no NPC"
		if len(names) > 0 {
			present = strings.Join(names, ", ")
		}
		line := fmt.Sprintf("- %s (present: %s)", sc.Name, present)
		if caller.IsGM {
			if note := strings.TrimSpace(sc.Note); note != "" {
				line += " Note: " + textnorm.TruncateRunesEllipsis(note, noteExcerpt)
			}
		}
		line += "\n"
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(line) > toolResultBudget/2 {
			b.WriteString("- …\n")
			truncated = true
		} else {
			b.WriteString(line)
		}
	}

	data := map[string]any{"scenes": dtos}
	if caller.IsGM {
		castDTO := make([]sceneNPC, 0, len(cast))
		castNamesList := make([]string, 0, len(cast))
		for _, a := range cast {
			castDTO = append(castDTO, sceneNPC{ID: a.ID.String(), Name: a.Name})
			castNamesList = append(castNamesList, a.Name)
		}
		data["npc_cast"] = castDTO
		if len(cast) == 0 {
			b.WriteString("The campaign has no NPCs yet.")
		} else {
			b.WriteString("NPC cast: " + textnorm.TruncateRunesEllipsis(strings.Join(castNamesList, ", "), toolResultBudget/2))
		}
	}

	return Result{
		Data: data,
		Text: strings.TrimRight(b.String(), "\n"),
	}, nil
}

// --- get_campaign -----------------------------------------------------------

type campaignDTO struct {
	ID                      string   `json:"id"`
	Name                    string   `json:"name"`
	System                  string   `json:"system,omitempty"`
	Language                string   `json:"language,omitempty"`
	RecapStyle              string   `json:"recap_style,omitempty"`
	HighlightBar            *float64 `json:"highlight_bar,omitempty"`
	HighlightConfirmWindows *int     `json:"highlight_confirm_windows,omitempty"`
	TapeArmed               *bool    `json:"tape_armed,omitempty"`
}

func (s *Service) execGetCampaign(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	if err := requireEmptyArgs(args); err != nil {
		return Result{}, err
	}
	c, err := s.store.GetCampaignInTenant(ctx, caller.TenantID, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("get_campaign", err)
	}
	dto := campaignDTO{
		ID:       c.ID.String(),
		Name:     c.Name,
		System:   c.System,
		Language: c.Language,
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Campaign: %s (id: %s)\n", c.Name, c.ID)
	fmt.Fprintf(&b, "- System: %s\n", orUnset(c.System))
	fmt.Fprintf(&b, "- Language: %s", orUnset(c.Language))

	if caller.IsGM {
		hb := c.HighlightBar
		hcw := c.HighlightConfirmWindows
		ta := c.TapeArmed
		dto.RecapStyle = c.RecapStyle
		dto.HighlightBar = &hb
		dto.HighlightConfirmWindows = &hcw
		dto.TapeArmed = &ta
		fmt.Fprintf(&b, "\n- Recap style: %s", orUnset(c.RecapStyle))
		fmt.Fprintf(&b, "\n- Highlight bar: %.1f (0 = default 8.0)", c.HighlightBar)
		fmt.Fprintf(&b, "\n- Highlight confirm windows: %d (0 = default 2)", c.HighlightConfirmWindows)
		fmt.Fprintf(&b, "\n- Rollover tape armed (read-only): %t", c.TapeArmed)
	}

	return Result{
		Data: dto,
		Text: b.String(),
	}, nil
}

// --- get_session_state ------------------------------------------------------

func (s *Service) execGetSessionState(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	if err := requireEmptyArgs(args); err != nil {
		return Result{}, err
	}

	var st SessionState
	if s.session != nil {
		got, err := s.session.GetSessionState(ctx, caller.TenantID, caller.CampaignID)
		if err != nil {
			return Result{}, fmt.Errorf("get_session_state: %w", err)
		}
		st = got
	} else {
		var err error
		st, err = s.fallbackSessionState(ctx, caller)
		if err != nil {
			return Result{}, fmt.Errorf("get_session_state: %w", err)
		}
	}

	// Defense in depth: never leak a gm_private map/pin marker or GM recording
	// state to !IsGM.
	if !caller.IsGM {
		if st.PartyMarker != nil {
			st.PartyMarker = s.redactPartyMarkerForPlayer(ctx, caller.CampaignID, st.PartyMarker)
		}
		st.RecordingActive = false
		st.RecordingID = ""
		st.RecordingStartedAt = nil
	}

	return Result{
		Data: st,
		Text: formatSessionState(st),
	}, nil
}

// activeRecordingStore is an optional extension of Store for reading an active
// recording in fallbackSessionState when SessionControl is not wired.
type activeRecordingStore interface {
	GetActiveRecordingForSession(ctx context.Context, voiceSessionID uuid.UUID) (storage.VoiceSessionRecording, error)
}

func (s *Service) fallbackSessionState(ctx context.Context, caller Caller) (SessionState, error) {
	vs, err := s.store.GetRunningVoiceSession(ctx, caller.CampaignID)
	if err == nil {
		started := vs.StartedAt
		st := SessionState{
			Active:    true,
			SessionID: vs.ID.String(),
			StartedAt: &started,
		}
		if caller.IsGM {
			if rs, ok := s.store.(activeRecordingStore); ok {
				if rec, rerr := rs.GetActiveRecordingForSession(ctx, vs.ID); rerr == nil {
					recStarted := rec.StartedAt
					st.RecordingActive = true
					st.RecordingID = rec.ID.String()
					st.RecordingStartedAt = &recStarted
				}
			}
		}
		if pm, perr := s.store.GetPartyMarker(ctx, caller.CampaignID, vs.ID); perr == nil && pm.Set() {
			if caller.IsGM || !pm.MapGMPrivate {
				dto := &PartyMarkerDTO{
					MapID:   pm.MapID.UUID.String(),
					MapName: pm.MapName,
					X:       pm.X,
					Y:       pm.Y,
				}
				if pm.PinID.Valid && (caller.IsGM || !pm.PinHidden) {
					dto.PinID = pm.PinID.UUID.String()
					dto.PinLabel = pm.PinLabel
				}
				st.PartyMarker = dto
			}
		}
		return st, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return SessionState{}, err
	}

	st := SessionState{Active: false}
	if latest, lerr := s.store.GetLatestVoiceSession(ctx, caller.CampaignID); lerr == nil {
		st.LastSessionEndedAt = latest.EndedAt
		st.LastSessionLines = latest.LineCount
	}
	return st, nil
}

func (s *Service) redactPartyMarkerForPlayer(ctx context.Context, campaignID uuid.UUID, pm *PartyMarkerDTO) *PartyMarkerDTO {
	if pm == nil || pm.MapID == "" {
		return nil
	}
	mapID, err := uuid.Parse(pm.MapID)
	if err != nil {
		return nil
	}
	cm, err := s.store.GetMap(ctx, campaignID, mapID)
	if err != nil || cm.GMPrivate {
		return nil
	}
	out := *pm
	if out.PinID != "" {
		pinID, perr := uuid.Parse(out.PinID)
		if perr != nil {
			out.PinID = ""
			out.PinLabel = ""
		} else if pin, gerr := s.store.GetPin(ctx, campaignID, pinID); gerr != nil || pin.MapID != mapID || pin.Hidden() {
			out.PinID = ""
			out.PinLabel = ""
		}
	}
	return &out
}

func formatSessionState(st SessionState) string {
	var b strings.Builder
	if !st.Active {
		b.WriteString("Voice session: idle (no live session running).")
		if st.LastSessionEndedAt != nil {
			fmt.Fprintf(&b, " Last session ended %s (%d transcript lines).",
				st.LastSessionEndedAt.UTC().Format(time.RFC3339), st.LastSessionLines)
		}
		return b.String()
	}
	fmt.Fprintf(&b, "Voice session: LIVE (id: %s)", st.SessionID)
	if st.SceneName != "" {
		fmt.Fprintf(&b, "\n- Scene: %s", st.SceneName)
	} else if st.SceneID != "" {
		fmt.Fprintf(&b, "\n- Scene ID: %s", st.SceneID)
	} else {
		b.WriteString("\n- Scene: none (all NPCs present)")
	}
	if len(st.MutedAgentIDs) > 0 {
		fmt.Fprintf(&b, "\n- Muted agents: %s", strings.Join(st.MutedAgentIDs, ", "))
	}
	if len(st.ActiveStandInIDs) > 0 {
		fmt.Fprintf(&b, "\n- Active stand-ins: %s", strings.Join(st.ActiveStandInIDs, ", "))
	}
	if st.PartyMarker != nil {
		fmt.Fprintf(&b, "\n- Party marker: %s", st.PartyMarker.MapName)
		if st.PartyMarker.PinLabel != "" {
			fmt.Fprintf(&b, " @ %s", st.PartyMarker.PinLabel)
		}
		if st.PartyMarker.X != nil && st.PartyMarker.Y != nil {
			fmt.Fprintf(&b, " (%.2f, %.2f)", *st.PartyMarker.X, *st.PartyMarker.Y)
		}
	}
	if st.RecordingActive {
		b.WriteString("\n- Recording: ACTIVE")
		if st.RecordingID != "" {
			fmt.Fprintf(&b, " (id: %s)", st.RecordingID)
		}
		if st.RecordingStartedAt != nil {
			fmt.Fprintf(&b, " since %s", st.RecordingStartedAt.UTC().Format(time.RFC3339))
		}
	}
	return b.String()
}

// --- list_proposals (GM-only) -----------------------------------------------

type proposalDTO struct {
	ID                   string    `json:"id"`
	AuthoringAgentID     string    `json:"authoring_agent_id"`
	AuthoringAgentName   string    `json:"authoring_agent_name"`
	Surface              string    `json:"surface"`
	Kind                 string    `json:"kind,omitempty"`
	Summary              string    `json:"summary"`
	JournalCharacterName string    `json:"journal_character_name,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
}

func (s *Service) execListProposals(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Limit int `json:"limit"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultProposalsLimit
	}
	if limit > maxProposalsLimit {
		limit = maxProposalsLimit
	}

	proposals, err := s.store.ListPendingKnowledgeProposals(ctx, caller.CampaignID)
	if err != nil {
		return Result{}, mapStoreErr("list_proposals", err)
	}
	if len(proposals) == 0 {
		return Result{
			Data: map[string]any{"proposals": []proposalDTO{}, "total": 0},
			Text: "No pending knowledge proposals in this campaign.",
		}, nil
	}

	total := len(proposals)
	if len(proposals) > limit {
		proposals = proposals[:limit]
	}
	dtos := make([]proposalDTO, 0, len(proposals))
	var b strings.Builder
	fmt.Fprintf(&b, "Pending knowledge proposals (%d shown of %d):\n", len(proposals), total)
	for _, p := range proposals {
		kind, summary := summarizeProposal(p.ProposedWrite)
		dto := proposalDTO{
			ID:                   p.ID.String(),
			AuthoringAgentID:     p.AuthoringAgentID.String(),
			AuthoringAgentName:   p.AuthoringAgentName,
			Surface:              string(p.Surface),
			Kind:                 kind,
			Summary:              summary,
			JournalCharacterName: p.JournalCharacterName,
			CreatedAt:            p.CreatedAt,
		}
		dtos = append(dtos, dto)

		line := fmt.Sprintf("- [%s] by %s (%s, id: %s): %s\n", kind, p.AuthoringAgentName, p.Surface, p.ID, summary)
		if p.JournalCharacterName != "" {
			line = fmt.Sprintf("- [%s] journal for %s (%s, id: %s): %s\n", kind, p.JournalCharacterName, p.Surface, p.ID, summary)
		}
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(line) > toolResultBudget {
			b.WriteString("- … (additional proposals omitted)\n")
			break
		}
		b.WriteString(line)
	}
	return Result{
		Data: map[string]any{"proposals": dtos, "total": total},
		Text: strings.TrimRight(b.String(), "\n"),
	}, nil
}

func summarizeProposal(raw json.RawMessage) (kind, summary string) {
	var pw tool.ProposedWrite
	if err := json.Unmarshal(raw, &pw); err != nil {
		return "unknown", "(unreadable proposal)"
	}
	kind = pw.Kind
	if kind == "" {
		kind = "unknown"
	}
	switch pw.Kind {
	case kgvocab.KindFact:
		return kind, textnorm.TruncateRunesEllipsis(fmt.Sprintf("%s.%s: %s", pw.Subject, pw.AspectKey, pw.Fact), excerptMaxRunes)
	case kgvocab.KindEdge:
		msg := fmt.Sprintf("%s —[%s]→ %s", pw.Subject, pw.Relation, pw.Target)
		if strings.TrimSpace(pw.Note) != "" {
			msg += " (" + strings.TrimSpace(pw.Note) + ")"
		}
		return kind, textnorm.TruncateRunesEllipsis(msg, excerptMaxRunes)
	case kgvocab.KindNode:
		msg := fmt.Sprintf("%s (%s)", pw.Name, pw.NodeType)
		if strings.TrimSpace(pw.Body) != "" {
			msg += ": " + strings.TrimSpace(pw.Body)
		}
		return kind, textnorm.TruncateRunesEllipsis(msg, excerptMaxRunes)
	default:
		return kind, textnorm.TruncateRunesEllipsis(string(raw), excerptMaxRunes)
	}
}

// --- list_highlights --------------------------------------------------------

type highlightDTO struct {
	ID             string     `json:"id"`
	VoiceSessionID string     `json:"voice_session_id"`
	Status         string     `json:"status"`
	StartsAt       time.Time  `json:"starts_at"`
	EndsAt         time.Time  `json:"ends_at"`
	Score          float64    `json:"score"`
	Excerpt        string     `json:"excerpt"`
	Reason         string     `json:"reason,omitempty"`
	HasImage       bool       `json:"has_image"`
	HasSound       bool       `json:"has_sound"`
	SoundKind      string     `json:"sound_kind,omitempty"`
	PromotedAt     *time.Time `json:"promoted_at,omitempty"`
}

func (s *Service) execListHighlights(ctx context.Context, caller Caller, args json.RawMessage) (Result, error) {
	var a struct {
		Query             string `json:"query"`
		SessionID         string `json:"session_id"`
		IncludeCandidates bool   `json:"include_candidates"`
		Limit             int    `json:"limit"`
	}
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	if a.IncludeCandidates && !caller.IsGM {
		return Result{}, fmt.Errorf("%w: include_candidates requires GM privileges", ErrForbidden)
	}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultHighlightsLimit
	}
	if limit > maxHighlightsLimit {
		limit = maxHighlightsLimit
	}
	q := strings.TrimSpace(a.Query)
	sidStr := strings.TrimSpace(a.SessionID)
	if utf8.RuneCountInString(q) > maxQueryRunes {
		return Result{}, fmt.Errorf("%w: query must be at most %d characters", ErrInvalidArgs, maxQueryRunes)
	}
	if q != "" && sidStr != "" {
		return Result{}, fmt.Errorf("%w: cannot combine query and session_id; provide only one", ErrInvalidArgs)
	}

	var rows []storage.Highlight
	var err error
	if q != "" {
		rows, err = s.store.SearchPromotedHighlights(ctx, caller.TenantID, caller.CampaignID, q, limit)
		if err != nil {
			return Result{}, mapStoreErr("list_highlights", err)
		}
	} else {
		var targetSessions []uuid.UUID
		if sidStr != "" {
			sid, perr := uuid.Parse(sidStr)
			if perr != nil {
				return Result{}, fmt.Errorf("%w: invalid session_id UUID", ErrInvalidArgs)
			}
			vs, verr := s.store.GetVoiceSession(ctx, sid)
			if errors.Is(verr, storage.ErrNotFound) || (verr == nil && vs.CampaignID != caller.CampaignID) {
				return Result{}, fmt.Errorf("%w: voice session %q not found in this campaign", ErrNotFound, sidStr)
			}
			if verr != nil {
				return Result{}, mapStoreErr("list_highlights", verr)
			}
			targetSessions = []uuid.UUID{sid}
		} else {
			sessions, serr := s.store.ListVoiceSessions(ctx, caller.CampaignID, highlightSessionScan)
			if serr != nil {
				return Result{}, mapStoreErr("list_highlights", serr)
			}
			for _, vs := range sessions {
				targetSessions = append(targetSessions, vs.ID)
			}
		}

		for _, sid := range targetSessions {
			batch, berr := s.store.ListHighlights(ctx, caller.TenantID, sid)
			if berr != nil {
				return Result{}, mapStoreErr("list_highlights", berr)
			}
			for _, h := range batch {
				if h.CampaignID != caller.CampaignID {
					continue
				}
				if h.Status != storage.HighlightPromoted && (!caller.IsGM || !a.IncludeCandidates) {
					continue
				}
				rows = append(rows, h)
				if len(rows) >= limit {
					break
				}
			}
			if len(rows) >= limit {
				break
			}
		}
	}

	dtos := make([]highlightDTO, 0, len(rows))
	var b strings.Builder
	if len(rows) == 0 {
		return Result{
			Data: map[string]any{"highlights": dtos},
			Text: "No matching highlights found.",
		}, nil
	}
	b.WriteString("Highlights:\n")
	for _, h := range rows {
		// Defense in depth: never expose non-promoted highlights to !IsGM.
		if !caller.IsGM && h.Status != storage.HighlightPromoted {
			continue
		}
		dto := highlightDTO{
			ID:             h.ID.String(),
			VoiceSessionID: h.VoiceSessionID.String(),
			Status:         h.Status,
			StartsAt:       h.StartsAt,
			EndsAt:         h.EndsAt,
			Score:          h.Score,
			Excerpt:        textnorm.TruncateRunesEllipsis(h.Excerpt, excerptMaxRunes),
			Reason:         textnorm.TruncateRunesEllipsis(h.Reason, excerptMaxRunes),
			HasImage:       h.ImageKey != "",
			HasSound:       h.SoundKey != "",
			SoundKind:      h.SoundKind,
			PromotedAt:     h.PromotedAt,
		}
		dtos = append(dtos, dto)

		line := fmt.Sprintf("- [%s] (score: %.1f, id: %s) %s\n", h.Status, h.Score, h.ID, dto.Excerpt)
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(line) > toolResultBudget {
			b.WriteString("- … (additional highlights omitted)\n")
			break
		}
		b.WriteString(line)
	}
	return Result{
		Data: map[string]any{"highlights": dtos},
		Text: strings.TrimRight(b.String(), "\n"),
	}, nil
}
