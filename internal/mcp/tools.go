package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/bridge"
	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

const (
	defaultSearchLimit  = 10
	maxSearchLimit      = 25
	maxQueryRunes       = 500
	recapListScanLimit  = 50
	defaultRecapCount   = 1
	maxRecapCount       = 3
	mcpRecapTimeout     = 45 * time.Second
	maxExternalIDRunes  = 256
	maxSourceRunes      = 64
	maxAspectLabelRunes = 80
)

type toolSpec struct {
	def       ToolDefinition
	anyScopes []string // token must hold at least one of these scopes
	gmOnly    bool     // token visibility must be storage.TokenVisibilityGM
	mutation  bool
	delegated bool // execute via Handler.Tools (*glyphoxatools.Service)
}

var legacyTools = []toolSpec{
	{
		def: ToolDefinition{
			Name:        "kg_query",
			Description: "Search this campaign's Knowledge Graph (characters, NPCs, places, factions, items, plot threads, notes). Honours the token's visibility boundary (player tokens never receive gm_private entries or aspects).",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Keywords to search for in entry names, bodies, and aspects."},
    "limit": {"type": "integer", "minimum": 1, "maximum": 25, "description": "Maximum number of matching entries to return (default 10)."}
  },
  "required": ["query"],
  "additionalProperties": false
}`),
		},
		anyScopes: []string{storage.TokenScopeKGRead},
	},
	{
		def: ToolDefinition{
			Name:        "transcript_search",
			Description: "Search this campaign's recorded voice-session transcripts.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Words or phrase to search for in session transcripts."},
    "limit": {"type": "integer", "minimum": 1, "maximum": 25, "description": "Maximum number of transcript lines to return (default 10)."}
  },
  "required": ["query"],
  "additionalProperties": false
}`),
		},
		anyScopes: []string{storage.TokenScopeKGRead, storage.TokenScopeRecapRead},
	},
	{
		def: ToolDefinition{
			Name:        "recap",
			Description: "Generate a Butler-flavoured recap of this campaign's most recent ended voice session(s).",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "sessions": {"type": "integer", "minimum": 1, "maximum": 3, "description": "Number of most recent ended sessions to recap (default 1, max 3)."}
  },
  "additionalProperties": false
}`),
		},
		anyScopes: []string{storage.TokenScopeRecapRead},
	},
	{
		def: ToolDefinition{
			Name:        "list_maps",
			Description: "List this campaign's maps (including Foundry external IDs when imported). Player tokens only see player-visible maps.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {},
  "additionalProperties": false
}`),
		},
		anyScopes: []string{storage.TokenScopeKGRead},
	},
	{
		def: ToolDefinition{
			Name:        "get_map_pins",
			Description: "List pins on a campaign map by map_id or VTT external_id. Player tokens never see gm_private maps, hidden pins, or pins anchored to gm_private entries.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "map_id": {"type": "string", "description": "Glyphoxa map UUID."},
    "external_source": {"type": "string", "description": "External VTT source (defaults to 'foundry' when external_id is set)."},
    "external_id": {"type": "string", "description": "External VTT scene/map ID."}
  },
  "additionalProperties": false
}`),
		},
		anyScopes: []string{storage.TokenScopeKGRead},
	},
	{
		def: ToolDefinition{
			Name:        "remember_knowledge",
			Description: "Submit a pending Knowledge Proposal (fact, edge, or new node) for GM review per ADR-0052. Never writes canon directly.",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "kind": {"type": "string", "enum": ["fact", "edge", "node"], "description": "Proposal kind: fact, edge, or node."},
    "subject": {"type": "string", "description": "Entity name for kind=fact or kind=edge."},
    "fact": {"type": "string", "description": "Fact text for kind=fact."},
    "aspect": {"type": "string", "description": "Optional short aspect label for kind=fact."},
    "relation": {"type": "string", "description": "Relationship type for kind=edge."},
    "target": {"type": "string", "description": "Target entity name for kind=edge."},
    "note": {"type": "string", "description": "Optional short note for kind=edge."},
    "disposition": {"type": "integer", "minimum": -2, "maximum": 2, "description": "Optional disposition (-2..+2) for kind=edge."},
    "node_type": {"type": "string", "enum": ["character", "npc", "location", "faction", "item", "plot_thread", "note"], "description": "Knowledge node type for kind=node (default note)."},
    "name": {"type": "string", "description": "Name of the new entry for kind=node."},
    "body": {"type": "string", "description": "Description of the new entry for kind=node."}
  },
  "required": ["kind"],
  "additionalProperties": false
}`),
		},
		anyScopes: []string{storage.TokenScopeKGWrite},
		gmOnly:    true,
		mutation:  true,
	},
	{
		def: ToolDefinition{
			Name:        "set_party_marker",
			Description: "Move or clear the active voice session's Party Marker on a campaign map (by map_id, map_name, or VTT external_id, with optional pin or normalized x/y coordinates).",
			InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "map_id": {"type": "string", "description": "Glyphoxa map UUID."},
    "map_name": {"type": "string", "description": "Map name in this campaign."},
    "external_source": {"type": "string", "description": "External VTT source (defaults to 'foundry' when external_id is set)."},
    "external_id": {"type": "string", "description": "External VTT scene/map ID."},
    "pin_id": {"type": "string", "description": "Optional Glyphoxa pin UUID."},
    "pin_label": {"type": "string", "description": "Optional pin label on that map."},
    "pin_external_id": {"type": "string", "description": "Optional external VTT pin/note ID."},
    "x": {"type": "number", "minimum": 0, "maximum": 1, "description": "Optional normalized horizontal position [0,1]."},
    "y": {"type": "number", "minimum": 0, "maximum": 1, "description": "Optional normalized vertical position [0,1]."},
    "clear": {"type": "boolean", "description": "If true, clears the live session's Party Marker."}
  },
  "additionalProperties": false
}`),
		},
		anyScopes: []string{storage.TokenScopeMapWrite, storage.TokenScopeSessionWrite},
		gmOnly:    true,
		mutation:  true,
	},
}

// allTools merges the 7 existing MCP tools with the 27 additional tools from
// internal/glyphoxatools (set_party_marker stays in legacyTools with map:write
// or session:write and delegates to Handler.Tools when wired).
var allTools = buildAllTools()

func glyphoxaToolScopes(name string) ([]string, bool) {
	switch name {
	case glyphoxatools.ToolHelp,
		glyphoxatools.ToolListAgents,
		glyphoxatools.ToolListCharacters,
		glyphoxatools.ToolListScenes,
		glyphoxatools.ToolGetCampaign,
		glyphoxatools.ToolGetSessionState,
		glyphoxatools.ToolListHighlights,
		glyphoxatools.ToolListProposals:
		return []string{storage.TokenScopeGlyphoxaRead}, true
	case glyphoxatools.ToolListVoices:
		return []string{storage.TokenScopeGlyphoxaRead, storage.TokenScopeCastWrite}, true
	case glyphoxatools.ToolCreateNPC,
		glyphoxatools.ToolUpdateAgent,
		glyphoxatools.ToolDeleteAgent,
		glyphoxatools.ToolSetToolGrant,
		glyphoxatools.ToolCreateCharacter,
		glyphoxatools.ToolUpdateCharacter,
		glyphoxatools.ToolDeleteCharacter:
		return []string{storage.TokenScopeCastWrite}, true
	case glyphoxatools.ToolUpdateCampaign,
		glyphoxatools.ToolPrepareScene,
		glyphoxatools.ToolDeleteScene,
		glyphoxatools.ToolCreateNode,
		glyphoxatools.ToolUpdateNode,
		glyphoxatools.ToolDeleteNode,
		glyphoxatools.ToolManageEdge:
		return []string{storage.TokenScopeCampaignWrite}, true
	case glyphoxatools.ToolSwitchScene,
		glyphoxatools.ToolSetAgentMute,
		glyphoxatools.ToolSetStandIn,
		glyphoxatools.ToolSetRecording:
		return []string{storage.TokenScopeSessionWrite}, true
	default:
		return nil, false
	}
}

func buildAllTools() []toolSpec {
	out := make([]toolSpec, len(legacyTools), len(legacyTools)+len(glyphoxatools.AllSpecs()))
	copy(out, legacyTools)
	for _, gs := range glyphoxatools.AllSpecs() {
		if gs.Name == glyphoxatools.ToolSetPartyMarker {
			continue
		}
		scopes, ok := glyphoxaToolScopes(gs.Name)
		if !ok {
			panic("mcp: missing scope mapping for glyphoxatools tool " + gs.Name)
		}
		out = append(out, toolSpec{
			def: ToolDefinition{
				Name:        gs.Name,
				Description: gs.Description,
				InputSchema: gs.InputSchema,
			},
			anyScopes: scopes,
			gmOnly:    gs.GMOnly || !gs.ReadOnly,
			mutation:  !gs.ReadOnly,
			delegated: true,
		})
	}
	return out
}

func tokenHasAnyScope(tok storage.MachineToken, scopes []string) bool {
	for _, s := range scopes {
		if tok.HasScope(s) {
			return true
		}
	}
	return false
}

func tokenCanUseTool(tok storage.MachineToken, ts toolSpec) bool {
	if !tokenHasAnyScope(tok, ts.anyScopes) {
		return false
	}
	if ts.gmOnly && tok.Visibility != storage.TokenVisibilityGM {
		return false
	}
	return true
}

func toolsForToken(tok storage.MachineToken) []ToolDefinition {
	out := make([]ToolDefinition, 0, len(allTools))
	for _, ts := range allTools {
		if tokenCanUseTool(tok, ts) {
			out = append(out, ts.def)
		}
	}
	return out
}

func findToolSpec(name string) (toolSpec, bool) {
	for _, ts := range allTools {
		if ts.def.Name == name {
			return ts, true
		}
	}
	return toolSpec{}, false
}

func (h *Handler) handleToolCall(w http.ResponseWriter, r *http.Request, tok storage.MachineToken, req jsonRPCRequest) {
	var params callToolParams
	if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		writeRPCError(w, http.StatusOK, req.ID, codeInvalidParams, "tools/call requires a non-empty tool name", nil)
		return
	}

	spec, ok := findToolSpec(params.Name)
	if !ok {
		writeRPCError(w, http.StatusOK, req.ID, codeInvalidParams, "unknown tool: "+params.Name, nil)
		return
	}

	action := "mcp:" + spec.def.Name
	if !tokenHasAnyScope(tok, spec.anyScopes) {
		h.recordDeniedAudit(r.Context(), r, action, tok)
		writeRPCResult(w, req.ID, toolErrorResult("insufficient_scope: token lacks required scope ("+strings.Join(spec.anyScopes, " or ")+")"))
		return
	}
	if spec.gmOnly && tok.Visibility != storage.TokenVisibilityGM {
		h.recordDeniedAudit(r.Context(), r, action, tok)
		writeRPCResult(w, req.ID, toolErrorResult("permission_denied: gm token visibility is required for "+spec.def.Name))
		return
	}

	// Daily budget on mutating tools and paid recap generation.
	if spec.mutation {
		if !h.checkDailyBudget(w, req.ID, tok, limits.ClassWrite) {
			return
		}
	} else if spec.def.Name == "recap" {
		if !h.checkDailyBudget(w, req.ID, tok, limits.ClassPaid) {
			return
		}
	}

	args := params.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}

	start := time.Now()
	var res CallToolResult
	var targets map[string]string
	var auditOutcome string

	switch {
	case spec.delegated:
		res, targets, auditOutcome = h.execGlyphoxaTool(r.Context(), tok, spec.def.Name, args)
	case spec.def.Name == "kg_query":
		res = h.execKGQuery(r.Context(), tok, args)
	case spec.def.Name == "transcript_search":
		res = h.execTranscriptSearch(r.Context(), tok, args)
	case spec.def.Name == "recap":
		res = h.execRecap(r.Context(), tok, args)
	case spec.def.Name == "list_maps":
		res = h.execListMaps(r.Context(), tok)
	case spec.def.Name == "get_map_pins":
		res = h.execGetMapPins(r.Context(), tok, args)
	case spec.def.Name == "remember_knowledge":
		res, targets, auditOutcome = h.execRememberKnowledge(r.Context(), tok, args)
	case spec.def.Name == "set_party_marker":
		if h.Tools != nil {
			res, targets, auditOutcome = h.execGlyphoxaTool(r.Context(), tok, spec.def.Name, args)
		} else {
			res, targets, auditOutcome = h.execSetPartyMarker(r.Context(), tok, args)
		}
	}

	if spec.mutation {
		if auditOutcome == "" {
			if res.IsError {
				auditOutcome = "error"
			} else {
				auditOutcome = storage.AuditOutcomeOK
			}
		}
		h.recordAudit(r.Context(), r, action, auditOutcome, &tok, targets, time.Since(start))
	}

	writeRPCResult(w, req.ID, res)
}

func (h *Handler) execGlyphoxaTool(ctx context.Context, tok storage.MachineToken, name string, raw json.RawMessage) (CallToolResult, map[string]string, string) {
	if h.Tools == nil {
		return toolErrorResult("tool service is not configured on this server"), nil, "unavailable"
	}
	caller := glyphoxatools.Caller{
		TenantID:   tok.TenantID,
		CampaignID: tok.CampaignID,
		IsGM:       tok.Visibility == storage.TokenVisibilityGM,
		Surface:    glyphoxatools.SurfaceMCP,
	}
	res, err := h.Tools.Execute(ctx, caller, name, raw)
	if err != nil {
		outcome := classifyGlyphoxaToolErr(err)
		if outcome == "error" {
			h.logger().Error("mcp: glyphoxatools execution failed", "tool", name, "campaign_id", tok.CampaignID, "err", err)
			return toolErrorResult("internal error executing " + name), nil, outcome
		}
		return toolErrorResult(err.Error()), nil, outcome
	}
	if res.Data != nil {
		return toolJSONResult(res.Data), res.Targets, storage.AuditOutcomeOK
	}
	return CallToolResult{
		Content: []ContentBlock{{Type: "text", Text: res.Text}},
	}, res.Targets, storage.AuditOutcomeOK
}

func classifyGlyphoxaToolErr(err error) string {
	switch {
	case errors.Is(err, glyphoxatools.ErrForbidden):
		return "permission_denied"
	case errors.Is(err, glyphoxatools.ErrInvalidArgs):
		return "invalid_arguments"
	case errors.Is(err, glyphoxatools.ErrNotFound):
		return "not_found"
	case errors.Is(err, glyphoxatools.ErrConflict):
		return "conflict"
	case errors.Is(err, glyphoxatools.ErrNoLiveSession):
		return "no_live_session"
	case errors.Is(err, glyphoxatools.ErrConsentRequired):
		return "consent_required"
	case errors.Is(err, glyphoxatools.ErrButlerProtected):
		return "butler_protected"
	case errors.Is(err, glyphoxatools.ErrSessionControlUnavailable),
		errors.Is(err, glyphoxatools.ErrStoreUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}

func decodeStrictArgs(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func clampLimit(v int) int {
	if v <= 0 {
		return defaultSearchLimit
	}
	if v > maxSearchLimit {
		return maxSearchLimit
	}
	return v
}

// --- Read tools -------------------------------------------------------------

type kgQueryArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

type mcpAspect struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	GMPrivate bool   `json:"gm_private,omitempty"`
}

type mcpNode struct {
	ID             string      `json:"id"`
	Type           string      `json:"type"`
	Name           string      `json:"name"`
	Body           string      `json:"body,omitempty"`
	Aspects        []mcpAspect `json:"aspects,omitempty"`
	GMPrivate      bool        `json:"gm_private,omitempty"`
	ExternalSource string      `json:"external_source,omitempty"`
	ExternalID     string      `json:"external_id,omitempty"`
}

func (h *Handler) execKGQuery(ctx context.Context, tok storage.MachineToken, raw json.RawMessage) CallToolResult {
	var args kgQueryArgs
	if err := decodeStrictArgs(raw, &args); err != nil {
		return toolErrorResult("invalid arguments for kg_query")
	}
	q := strings.TrimSpace(args.Query)
	if q == "" || utf8.RuneCountInString(q) > maxQueryRunes {
		return toolErrorResult("query is required and must be at most 500 characters")
	}
	limit := clampLimit(args.Limit)

	isGM := tok.Visibility == storage.TokenVisibilityGM
	var nodes []storage.KGNode
	var err error
	if isGM {
		nodes, err = h.Store.SearchNodes(ctx, tok.CampaignID, q, limit)
	} else {
		// SearchPublicNodes enforces fts_public, NOT gm_private before LIMIT,
		// filters out gm_private aspects, and blanks Player Profiles.
		nodes, err = h.Store.SearchPublicNodes(ctx, tok.CampaignID, q, limit)
	}
	if err != nil {
		h.logger().Error("mcp: kg_query failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error searching knowledge graph")
	}

	out := make([]mcpNode, 0, len(nodes))
	for _, n := range nodes {
		if !isGM && n.GMPrivate {
			continue // defense in depth
		}
		aspects := make([]mcpAspect, 0, len(n.Aspects))
		for _, a := range n.Aspects {
			if !isGM && a.GMPrivate {
				continue // defense in depth
			}
			ma := mcpAspect{Key: a.Key, Value: a.Value}
			if isGM {
				ma.GMPrivate = a.GMPrivate
			}
			aspects = append(aspects, ma)
		}
		mn := mcpNode{
			ID:             n.ID.String(),
			Type:           string(n.Type),
			Name:           n.Name,
			Body:           n.Body,
			Aspects:        aspects,
			ExternalSource: n.ExternalSource,
			ExternalID:     n.ExternalID,
		}
		if isGM {
			mn.GMPrivate = n.GMPrivate
		}
		out = append(out, mn)
	}
	return toolJSONResult(map[string]any{"nodes": out})
}

type transcriptSearchArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

type mcpTranscriptLine struct {
	SessionID string    `json:"session_id"`
	Who       string    `json:"who"`
	Kind      string    `json:"kind"`
	Text      string    `json:"text"`
	At        time.Time `json:"at"`
}

func (h *Handler) execTranscriptSearch(ctx context.Context, tok storage.MachineToken, raw json.RawMessage) CallToolResult {
	var args transcriptSearchArgs
	if err := decodeStrictArgs(raw, &args); err != nil {
		return toolErrorResult("invalid arguments for transcript_search")
	}
	q := strings.TrimSpace(args.Query)
	if q == "" || utf8.RuneCountInString(q) > maxQueryRunes {
		return toolErrorResult("query is required and must be at most 500 characters")
	}
	limit := clampLimit(args.Limit)

	lines, err := h.Store.SearchTranscriptLines(ctx, tok.CampaignID, q, limit)
	if err != nil {
		h.logger().Error("mcp: transcript_search failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error searching transcripts")
	}
	out := make([]mcpTranscriptLine, 0, len(lines))
	for _, l := range lines {
		out = append(out, mcpTranscriptLine{
			SessionID: l.VoiceSessionID.String(),
			Who:       l.Who,
			Kind:      l.Kind,
			Text:      l.Text,
			At:        l.TS,
		})
	}
	return toolJSONResult(map[string]any{"lines": out})
}

type recapArgs struct {
	Sessions int `json:"sessions"`
}

func (h *Handler) execRecap(ctx context.Context, tok storage.MachineToken, raw json.RawMessage) CallToolResult {
	var args recapArgs
	if err := decodeStrictArgs(raw, &args); err != nil {
		return toolErrorResult("invalid arguments for recap")
	}
	if h.Recap == nil {
		return toolErrorResult("recap service is not configured on this server")
	}
	n := args.Sessions
	if n <= 0 {
		n = defaultRecapCount
	}
	if n > maxRecapCount {
		n = maxRecapCount
	}

	sessions, err := h.Store.ListVoiceSessions(ctx, tok.CampaignID, recapListScanLimit)
	if err != nil {
		h.logger().Error("mcp: recap list sessions failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error loading sessions")
	}
	ids := make([]uuid.UUID, 0, n)
	for _, vs := range sessions {
		if vs.Status == storage.VoiceSessionEnded && vs.LineCount > 0 {
			ids = append(ids, vs.ID)
			if len(ids) == n {
				break
			}
		}
	}
	if len(ids) == 0 {
		return toolErrorResult("no ended voice session with a recorded transcript to recap")
	}

	rctx, cancel := context.WithTimeout(ctx, mcpRecapTimeout)
	defer cancel()

	res, err := h.Recap.Recap(rctx, ids)
	switch {
	case errors.Is(err, recap.ErrNoTranscript):
		return toolErrorResult("no ended voice session with a recorded transcript to recap")
	case errors.Is(err, billing.ErrAllowanceExhausted):
		return toolErrorResult("campaign monthly AI allowance exhausted")
	case errors.Is(err, recap.ErrSpendCapReached):
		return toolErrorResult("campaign spend cap reached")
	case errors.Is(err, context.DeadlineExceeded):
		return toolErrorResult("recap generation timed out; try again with fewer sessions")
	case err != nil:
		h.logger().Error("mcp: recap generation failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error generating recap")
	}

	sessionIDStrings := make([]string, 0, len(res.SessionIDs))
	for _, id := range res.SessionIDs {
		sessionIDStrings = append(sessionIDStrings, id.String())
	}
	return toolJSONResult(map[string]any{
		"recap":       res.Text,
		"session_ids": sessionIDStrings,
	})
}

type mcpMap struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	ParentMapID    string `json:"parent_map_id,omitempty"`
	WidthPx        int    `json:"width_px,omitempty"`
	HeightPx       int    `json:"height_px,omitempty"`
	GMPrivate      bool   `json:"gm_private,omitempty"`
	ExternalSource string `json:"external_source,omitempty"`
	ExternalID     string `json:"external_id,omitempty"`
}

func (h *Handler) execListMaps(ctx context.Context, tok storage.MachineToken) CallToolResult {
	isGM := tok.Visibility == storage.TokenVisibilityGM
	var maps []storage.CampaignMap
	var err error
	if isGM {
		maps, err = h.Store.ListMaps(ctx, tok.CampaignID)
	} else {
		maps, err = h.Store.ListPlayerMaps(ctx, tok.CampaignID)
	}
	if err != nil {
		h.logger().Error("mcp: list_maps failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error listing maps")
	}

	visibleIDs := make(map[uuid.UUID]struct{}, len(maps))
	for _, m := range maps {
		if !isGM && m.GMPrivate {
			continue
		}
		visibleIDs[m.ID] = struct{}{}
	}

	out := make([]mcpMap, 0, len(maps))
	for _, m := range maps {
		if !isGM && m.GMPrivate {
			continue
		}
		mm := mcpMap{
			ID:             m.ID.String(),
			Name:           m.Name,
			WidthPx:        m.WidthPx,
			HeightPx:       m.HeightPx,
			ExternalSource: m.ExternalSource,
			ExternalID:     m.ExternalID,
		}
		if m.ParentMapID.Valid {
			if _, ok := visibleIDs[m.ParentMapID.UUID]; isGM || ok {
				mm.ParentMapID = m.ParentMapID.UUID.String()
			}
		}
		if isGM {
			mm.GMPrivate = m.GMPrivate
		}
		out = append(out, mm)
	}
	return toolJSONResult(map[string]any{"maps": out})
}

type getMapPinsArgs struct {
	MapID          string `json:"map_id"`
	ExternalSource string `json:"external_source"`
	ExternalID     string `json:"external_id"`
}

type mcpPin struct {
	ID             string  `json:"id"`
	MapID          string  `json:"map_id"`
	NodeID         string  `json:"node_id"`
	Label          string  `json:"label"`
	NodeType       string  `json:"node_type,omitempty"`
	X              float64 `json:"x"`
	Y              float64 `json:"y"`
	GMPrivate      bool    `json:"gm_private,omitempty"`
	ExternalSource string  `json:"external_source,omitempty"`
	ExternalID     string  `json:"external_id,omitempty"`
}

func (h *Handler) resolveMap(ctx context.Context, tok storage.MachineToken, mapIDStr, extSource, extID string) (storage.CampaignMap, string) {
	isGM := tok.Visibility == storage.TokenVisibilityGM
	mapIDStr = strings.TrimSpace(mapIDStr)
	extID = strings.TrimSpace(extID)
	extSource = strings.TrimSpace(extSource)

	if mapIDStr == "" && extID == "" {
		return storage.CampaignMap{}, "map_id or external_id is required"
	}

	var cm storage.CampaignMap
	var err error
	if mapIDStr != "" {
		id, perr := uuid.Parse(mapIDStr)
		if perr != nil {
			return storage.CampaignMap{}, "invalid map_id UUID"
		}
		cm, err = h.Store.GetMap(ctx, tok.CampaignID, id)
	} else {
		if utf8.RuneCountInString(extID) > maxExternalIDRunes || utf8.RuneCountInString(extSource) > maxSourceRunes {
			return storage.CampaignMap{}, "external_id or external_source is too long"
		}
		if extSource == "" {
			extSource = bridge.DefaultExternalSource
		}
		cm, err = h.Store.ResolveMapByExternalID(ctx, tok.CampaignID, extSource, extID)
	}

	switch {
	case errors.Is(err, storage.ErrNotFound):
		return storage.CampaignMap{}, "map not found"
	case errors.Is(err, storage.ErrConflict):
		return storage.CampaignMap{}, "multiple maps match external_id in this campaign"
	case err != nil:
		h.logger().Error("mcp: resolve map failed", "campaign_id", tok.CampaignID, "err", err)
		return storage.CampaignMap{}, "internal error resolving map"
	}
	if !isGM && cm.GMPrivate {
		return storage.CampaignMap{}, "map not found"
	}
	return cm, ""
}

func (h *Handler) execGetMapPins(ctx context.Context, tok storage.MachineToken, raw json.RawMessage) CallToolResult {
	var args getMapPinsArgs
	if err := decodeStrictArgs(raw, &args); err != nil {
		return toolErrorResult("invalid arguments for get_map_pins")
	}
	cm, errMsg := h.resolveMap(ctx, tok, args.MapID, args.ExternalSource, args.ExternalID)
	if errMsg != "" {
		return toolErrorResult(errMsg)
	}

	isGM := tok.Visibility == storage.TokenVisibilityGM
	var pins []storage.MapPin
	var err error
	if isGM {
		pins, err = h.Store.ListPins(ctx, tok.CampaignID, cm.ID)
	} else {
		pins, err = h.Store.ListPlayerPins(ctx, tok.CampaignID, cm.ID)
	}
	if err != nil {
		h.logger().Error("mcp: get_map_pins failed", "campaign_id", tok.CampaignID, "map_id", cm.ID, "err", err)
		return toolErrorResult("internal error loading map pins")
	}

	out := make([]mcpPin, 0, len(pins))
	for _, p := range pins {
		if !isGM && p.Hidden() {
			continue // defense in depth
		}
		mp := mcpPin{
			ID:             p.ID.String(),
			MapID:          p.MapID.String(),
			NodeID:         p.NodeID.String(),
			Label:          p.Label(),
			NodeType:       string(p.NodeType),
			X:              p.X,
			Y:              p.Y,
			ExternalSource: p.ExternalSource,
			ExternalID:     p.ExternalID,
		}
		if isGM {
			mp.GMPrivate = p.Hidden()
		}
		out = append(out, mp)
	}
	return toolJSONResult(map[string]any{
		"map_id":   cm.ID.String(),
		"map_name": cm.Name,
		"pins":     out,
	})
}

// --- Write tools ------------------------------------------------------------

type rememberKnowledgeArgs struct {
	Kind        string `json:"kind"`
	Subject     string `json:"subject"`
	Fact        string `json:"fact"`
	Aspect      string `json:"aspect"`
	Relation    string `json:"relation"`
	Target      string `json:"target"`
	Note        string `json:"note"`
	Disposition *int   `json:"disposition"`
	NodeType    string `json:"node_type"`
	Name        string `json:"name"`
	Body        string `json:"body"`
}

func (h *Handler) execRememberKnowledge(ctx context.Context, tok storage.MachineToken, raw json.RawMessage) (CallToolResult, map[string]string, string) {
	var args rememberKnowledgeArgs
	if err := decodeStrictArgs(raw, &args); err != nil {
		return toolErrorResult("invalid arguments for remember_knowledge"), nil, "invalid_arguments"
	}

	pw, errMsg := buildProposedWrite(args)
	if errMsg != "" {
		return toolErrorResult(errMsg), nil, "invalid_arguments"
	}

	butler, err := h.Store.GetButler(ctx, tok.CampaignID)
	if err != nil {
		h.logger().Error("mcp: remember_knowledge load butler failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error filing knowledge proposal"), nil, "500"
	}

	payload, err := json.Marshal(pw)
	if err != nil {
		return toolErrorResult("internal error encoding knowledge proposal"), nil, "500"
	}

	// ADR-0052: always file a pending Knowledge Proposal under the fail-closed
	// 'chat' surface — never bypass GM approval and never echo into player voice.
	if err := h.Store.CreateKnowledgeProposal(ctx, tok.CampaignID, butler.ID, payload, storage.ProposalSurfaceChat); err != nil {
		h.logger().Error("mcp: remember_knowledge create proposal failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error saving knowledge proposal"), nil, "500"
	}

	targets := map[string]string{
		"proposal_kind": pw.Kind,
	}
	return toolJSONResult(map[string]any{
		"status":        "proposed",
		"proposal_kind": pw.Kind,
	}), targets, storage.AuditOutcomeOK
}

func buildProposedWrite(a rememberKnowledgeArgs) (tool.ProposedWrite, string) {
	kind := strings.ToLower(strings.TrimSpace(a.Kind))
	switch kind {
	case kgvocab.KindFact:
		subject := strings.TrimSpace(a.Subject)
		fact := strings.TrimSpace(a.Fact)
		aspect := strings.TrimSpace(a.Aspect)
		if subject == "" || utf8.RuneCountInString(subject) > tool.MaxKGNameRunes {
			return tool.ProposedWrite{}, "subject is required (max 200 characters) for kind=fact"
		}
		if fact == "" || utf8.RuneCountInString(fact) > tool.MaxProposalTextRunes {
			return tool.ProposedWrite{}, "fact is required (max 2000 characters) for kind=fact"
		}
		if aspect == "" {
			aspect = kgvocab.DefaultAspectKey
		} else if utf8.RuneCountInString(aspect) > maxAspectLabelRunes {
			return tool.ProposedWrite{}, "aspect must be at most 80 characters"
		}
		return tool.ProposedWrite{
			V:         kgvocab.ProposalWriteVersion,
			Kind:      kgvocab.KindFact,
			Subject:   subject,
			AspectKey: aspect,
			Fact:      fact,
		}, ""

	case kgvocab.KindEdge:
		subject := strings.TrimSpace(a.Subject)
		target := strings.TrimSpace(a.Target)
		rel := strings.TrimSpace(a.Relation)
		note := strings.TrimSpace(a.Note)
		if subject == "" || utf8.RuneCountInString(subject) > tool.MaxKGNameRunes {
			return tool.ProposedWrite{}, "subject is required (max 200 characters) for kind=edge"
		}
		if target == "" || utf8.RuneCountInString(target) > tool.MaxKGNameRunes {
			return tool.ProposedWrite{}, "target is required (max 200 characters) for kind=edge"
		}
		if !kgvocab.ValidRelation(rel) {
			return tool.ProposedWrite{}, "invalid relation for kind=edge"
		}
		if utf8.RuneCountInString(note) > tool.MaxKGNameRunes {
			return tool.ProposedWrite{}, "note must be at most 200 characters"
		}
		var disp int
		if a.Disposition != nil {
			if *a.Disposition < -2 || *a.Disposition > 2 {
				return tool.ProposedWrite{}, "disposition must be between -2 and 2"
			}
			disp = *a.Disposition
		}
		return tool.ProposedWrite{
			V:           kgvocab.ProposalWriteVersion,
			Kind:        kgvocab.KindEdge,
			Subject:     subject,
			Relation:    rel,
			Target:      target,
			Note:        note,
			Disposition: disp,
		}, ""

	case kgvocab.KindNode:
		name := strings.TrimSpace(a.Name)
		body := strings.TrimSpace(a.Body)
		nodeType := strings.TrimSpace(a.NodeType)
		if nodeType == "" {
			nodeType = string(storage.KGNodeNote)
		}
		if !kgvocab.ValidNodeType(nodeType) {
			return tool.ProposedWrite{}, "invalid node_type for kind=node"
		}
		if name == "" || utf8.RuneCountInString(name) > tool.MaxKGNameRunes {
			return tool.ProposedWrite{}, "name is required (max 200 characters) for kind=node"
		}
		if utf8.RuneCountInString(body) > tool.MaxProposalTextRunes {
			return tool.ProposedWrite{}, "body must be at most 2000 characters"
		}
		return tool.ProposedWrite{
			V:        kgvocab.ProposalWriteVersion,
			Kind:     kgvocab.KindNode,
			NodeType: nodeType,
			Name:     name,
			Body:     body,
		}, ""

	default:
		return tool.ProposedWrite{}, "kind must be 'fact', 'edge', or 'node'"
	}
}

type setPartyMarkerArgs struct {
	MapID          string   `json:"map_id"`
	ExternalSource string   `json:"external_source"`
	ExternalID     string   `json:"external_id"`
	PinID          string   `json:"pin_id"`
	PinExternalID  string   `json:"pin_external_id"`
	X              *float64 `json:"x"`
	Y              *float64 `json:"y"`
	Clear          bool     `json:"clear"`
}

func (h *Handler) execSetPartyMarker(ctx context.Context, tok storage.MachineToken, raw json.RawMessage) (CallToolResult, map[string]string, string) {
	var args setPartyMarkerArgs
	if err := decodeStrictArgs(raw, &args); err != nil {
		return toolErrorResult("invalid arguments for set_party_marker"), nil, "invalid_arguments"
	}

	vs, err := h.Store.GetRunningVoiceSession(ctx, tok.CampaignID)
	if errors.Is(err, storage.ErrNotFound) {
		return toolErrorResult("no live voice session is running in this campaign"), nil, "no_live_session"
	}
	if err != nil {
		h.logger().Error("mcp: set_party_marker load live session failed", "campaign_id", tok.CampaignID, "err", err)
		return toolErrorResult("internal error loading live voice session"), nil, "500"
	}

	targets := map[string]string{"session_id": vs.ID.String()}

	if args.Clear {
		if err := h.Store.SetPartyMarker(ctx, tok.CampaignID, vs.ID, uuid.NullUUID{}, uuid.NullUUID{}, nil, nil); err != nil {
			h.logger().Error("mcp: clear party marker failed", "session_id", vs.ID, "err", err)
			return toolErrorResult("internal error clearing party marker"), targets, "500"
		}
		return toolJSONResult(map[string]any{
			"session_id": vs.ID.String(),
			"cleared":    true,
		}), targets, storage.AuditOutcomeOK
	}

	if (args.X == nil) != (args.Y == nil) {
		return toolErrorResult("x and y must both be provided together"), targets, "invalid_arguments"
	}
	if args.X != nil {
		if math.IsNaN(*args.X) || math.IsInf(*args.X, 0) || *args.X < 0 || *args.X > 1 ||
			math.IsNaN(*args.Y) || math.IsInf(*args.Y, 0) || *args.Y < 0 || *args.Y > 1 {
			return toolErrorResult("x and y must be finite numbers in [0, 1]"), targets, "invalid_arguments"
		}
	}

	cm, errMsg := h.resolveMap(ctx, tok, args.MapID, args.ExternalSource, args.ExternalID)
	if errMsg != "" {
		return toolErrorResult(errMsg), targets, "not_found"
	}
	targets["map_id"] = cm.ID.String()

	isGM := tok.Visibility == storage.TokenVisibilityGM
	var pinUUID uuid.NullUUID
	pinIDStr := strings.TrimSpace(args.PinID)
	pinExtID := strings.TrimSpace(args.PinExternalID)
	if pinIDStr != "" || pinExtID != "" {
		var pin storage.MapPin
		var perr error
		if pinIDStr != "" {
			id, parseErr := uuid.Parse(pinIDStr)
			if parseErr != nil {
				return toolErrorResult("invalid pin_id UUID"), targets, "invalid_arguments"
			}
			pin, perr = h.Store.GetPin(ctx, tok.CampaignID, id)
		} else {
			extSource := strings.TrimSpace(args.ExternalSource)
			if extSource == "" {
				extSource = bridge.DefaultExternalSource
			}
			pin, perr = h.Store.ResolvePinByExternalID(ctx, tok.CampaignID, cm.ID, extSource, pinExtID)
		}
		switch {
		case errors.Is(perr, storage.ErrNotFound):
			return toolErrorResult("pin not found on map"), targets, "not_found"
		case errors.Is(perr, storage.ErrConflict):
			return toolErrorResult("multiple pins match pin_external_id on this map"), targets, "conflict"
		case perr != nil:
			h.logger().Error("mcp: resolve pin failed", "map_id", cm.ID, "err", perr)
			return toolErrorResult("internal error resolving pin"), targets, "500"
		}
		if pin.MapID != cm.ID || (!isGM && pin.Hidden()) {
			return toolErrorResult("pin not found on map"), targets, "not_found"
		}
		pinUUID = uuid.NullUUID{UUID: pin.ID, Valid: true}
		targets["pin_id"] = pin.ID.String()
	}

	if err := h.Store.SetPartyMarker(ctx, tok.CampaignID, vs.ID, uuid.NullUUID{UUID: cm.ID, Valid: true}, pinUUID, args.X, args.Y); err != nil {
		h.logger().Error("mcp: set party marker failed", "session_id", vs.ID, "map_id", cm.ID, "err", err)
		return toolErrorResult("internal error updating party marker"), targets, "500"
	}

	resp := map[string]any{
		"session_id": vs.ID.String(),
		"map_id":     cm.ID.String(),
		"map_name":   cm.Name,
	}
	if pinUUID.Valid {
		resp["pin_id"] = pinUUID.UUID.String()
	}
	if args.X != nil {
		resp["x"] = *args.X
		resp["y"] = *args.Y
	}
	return toolJSONResult(resp), targets, storage.AuditOutcomeOK
}
