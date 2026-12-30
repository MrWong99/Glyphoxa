// Package glyphoxatools provides unified, role- and visibility-enforced
// Glyphoxa self-knowledge, campaign/session read, campaign management, and
// live-session control tools shared by in-process tool.Tool callers (voice
// Butler, opted-in NPCs, planning chat/call) and the Streamable HTTP MCP
// server.
package glyphoxatools

import (
	"encoding/json"
	"errors"

	"github.com/google/uuid"
)

// Surface identifies the transport/runtime invoking a tool.
type Surface string

const (
	// SurfaceVoice marks live voice-session callers (Butler or opted-in NPC).
	// Destructive delete_* tools are always refused on this surface.
	SurfaceVoice Surface = "voice"
	// SurfaceChat marks GM planning chat and planning call callers.
	SurfaceChat Surface = "chat"
	// SurfaceMCP marks Streamable HTTP MCP server callers.
	SurfaceMCP Surface = "mcp"
)

// Caller binds every tool invocation to its tenant, campaign, optional agent,
// authorization tier, and invocation surface. Tool input schemas never accept
// tenant_id or campaign_id; everything is bound from Caller.
type Caller struct {
	TenantID   uuid.UUID
	CampaignID uuid.UUID
	AgentID    uuid.UUID
	IsGM       bool
	Surface    Surface
}

// Result is the uniform return value of every tool execution.
type Result struct {
	// Data holds the structured JSON-serializable payload (used for MCP
	// structuredContent and programmatic consumers).
	Data any
	// Text holds a concise, bounded human/LLM-readable summary (used for
	// tool.Tool results and MCP fallback text).
	Text string
	// Targets holds identifier-only key/value pairs for audit logging (never
	// secrets or free-form prose).
	Targets map[string]string
}

// Canonical tool names shared across pkg/tool, internal/planchat, and internal/mcp.
const (
	// Read / info tools (NPC opt-in safe with !IsGM filtering, except list_proposals).
	ToolHelp            = "glyphoxa_help"
	ToolListAgents      = "list_agents"
	ToolListCharacters  = "list_characters"
	ToolListScenes      = "list_scenes"
	ToolGetCampaign     = "get_campaign"
	ToolGetSessionState = "get_session_state"
	ToolListProposals   = "list_proposals" // GM-only
	ToolListHighlights  = "list_highlights"

	// Management read (GM-only).
	ToolListVoices = "list_voices"

	// Management writes (Butler-only / GM-only).
	ToolCreateNPC       = "create_npc"
	ToolUpdateAgent     = "update_agent"
	ToolDeleteAgent     = "delete_agent" // rejected on SurfaceVoice
	ToolSetToolGrant    = "set_tool_grant"
	ToolCreateCharacter = "create_character"
	ToolUpdateCharacter = "update_character"
	ToolDeleteCharacter = "delete_character" // rejected on SurfaceVoice
	ToolUpdateCampaign  = "update_campaign"
	ToolPrepareScene    = "prepare_scene"
	ToolDeleteScene     = "delete_scene" // rejected on SurfaceVoice
	ToolCreateNode      = "create_node"
	ToolUpdateNode      = "update_node"
	ToolDeleteNode      = "delete_node" // rejected on SurfaceVoice
	ToolManageEdge      = "manage_edge"

	// Live-session control writes (Butler-only / GM-only).
	ToolSwitchScene    = "switch_scene"
	ToolSetAgentMute   = "set_agent_mute"
	ToolSetStandIn     = "set_standin"
	ToolSetPartyMarker = "set_party_marker"
	ToolSetRecording   = "set_recording"
)

// Sentinel errors returned by Service.Execute so adapters (tool.Tool, MCP,
// planchat) can classify failures consistently.
var (
	ErrUnknownTool               = errors.New("glyphoxatools: unknown tool")
	ErrForbidden                 = errors.New("glyphoxatools: gm privileges required")
	ErrVoiceDeleteForbidden      = errors.New("glyphoxatools: destructive delete tools are disabled in voice sessions")
	ErrInvalidArgs               = errors.New("glyphoxatools: invalid arguments")
	ErrNotFound                  = errors.New("glyphoxatools: not found")
	ErrConflict                  = errors.New("glyphoxatools: conflict")
	ErrNoLiveSession             = errors.New("glyphoxatools: no live voice session is running in this campaign")
	ErrSessionControlUnavailable = errors.New("glyphoxatools: live session control is unavailable")
	ErrConsentRequired           = errors.New("glyphoxatools: stand-in consent is not granted")
	ErrButlerProtected           = errors.New("glyphoxatools: the campaign butler cannot be deleted or muted")
	ErrStoreUnavailable          = errors.New("glyphoxatools: store is not configured")
)

// ToolSpec describes one registered tool in this package.
type ToolSpec struct {
	Name          string
	Description   string
	InputSchema   json.RawMessage
	ReadOnly      bool
	GMOnly        bool
	DisallowVoice bool
	SupportsScope bool
}

// AllSpecs returns a copy of all tool specifications in canonical order.
func AllSpecs() []ToolSpec {
	out := make([]ToolSpec, len(toolSpecs))
	copy(out, toolSpecs)
	return out
}

// SpecsFor returns the tool specifications visible to caller (hiding GM-only
// tools from non-GMs and destructive delete tools from voice callers).
func SpecsFor(caller Caller) []ToolSpec {
	out := make([]ToolSpec, 0, len(toolSpecs))
	for _, s := range toolSpecs {
		if s.GMOnly && !caller.IsGM {
			continue
		}
		if s.DisallowVoice && caller.Surface == SurfaceVoice {
			continue
		}
		out = append(out, s)
	}
	return out
}

// LookupSpec returns the ToolSpec for name, if registered.
func LookupSpec(name string) (ToolSpec, bool) {
	s, ok := specByName[name]
	return s, ok
}

// IsGMOnly reports whether name requires caller.IsGM == true.
func IsGMOnly(name string) bool {
	s, ok := specByName[name]
	return ok && s.GMOnly
}

// IsReadOnly reports whether name only reads state.
func IsReadOnly(name string) bool {
	s, ok := specByName[name]
	return ok && s.ReadOnly
}

// IsVoiceDeleteBlocked reports whether name is forbidden on SurfaceVoice.
func IsVoiceDeleteBlocked(name string) bool {
	s, ok := specByName[name]
	return ok && s.DisallowVoice
}

var toolSpecs = []ToolSpec{
	// --- Read / Info ---
	{
		Name:        ToolHelp,
		Description: "Look up how Glyphoxa works: web UI screens, Discord slash commands, browser Table Actions, agents/tool grants, wiki/proposals, player profiles/stand-ins, scenes, maps, highlights, planning chat/calls, setup/providers, themes, guests, and MCP/integrations. Call with no arguments to list all topics.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "topic": {"type": "string", "description": "Optional topic ID (e.g. navigation, commands, agents, wiki, players, scenes, maps, highlights, planning, setup, integrations)."},
    "query": {"type": "string", "description": "Optional keyword search across Glyphoxa documentation."},
    "language": {"type": "string", "enum": ["en", "de"], "description": "Optional preferred language (en or de)."}
  },
  "additionalProperties": false
}`),
		ReadOnly: true,
	},
	{
		Name:        ToolListAgents,
		Description: "List this campaign's Butler and Character NPCs with their IDs, roles, titles, aliases, address-only flag, assigned voice ID, and granted voice tools. Non-GM callers never receive raw tool grant configs or other agents' personas.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		ReadOnly:    true,
	},
	{
		Name:        ToolListCharacters,
		Description: "List this campaign's Player Characters (PCs) with IDs, names, aliases, stand-in voice IDs, and stand-in availability. Non-GM callers never receive Discord user IDs or stand-in consent provenance.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		ReadOnly:    true,
	},
	{
		Name:        ToolListScenes,
		Description: "List this campaign's prepared scenes and the Character NPCs present in each. Non-GM callers never receive GM notes.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		ReadOnly:    true,
	},
	{
		Name:        ToolGetCampaign,
		Description: "Read this campaign's metadata. Non-GM callers receive only name, system, and language; GM callers also receive recap style, highlight thresholds, and rollover tape status.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		ReadOnly:    true,
	},
	{
		Name:        ToolGetSessionState,
		Description: "Read the current live Voice Session state (active status, current scene, muted NPCs, active stand-ins, party marker, and GM recording status) or the last session summary when idle. Non-GM callers never receive GM-private map or pin markers or recording status.",
		InputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		ReadOnly:    true,
	},
	{
		Name:        ToolListProposals,
		Description: "List pending Knowledge Proposals (Suggestions queue) awaiting GM review in this campaign.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "limit": {"type": "integer", "minimum": 1, "maximum": 100, "description": "Maximum number of pending proposals to return (default 25)."}
  },
  "additionalProperties": false
}`),
		ReadOnly: true,
		GMOnly:   true,
	},
	{
		Name:        ToolListHighlights,
		Description: "List or search this campaign's Session Highlights. Non-GM callers only ever see promoted (public) highlights; GM callers may also pass include_candidates=true when listing without a query.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Optional full-text query across promoted highlights."},
    "session_id": {"type": "string", "description": "Optional Voice Session UUID in this campaign to list highlights from."},
    "include_candidates": {"type": "boolean", "description": "GM only: include unpromoted candidate highlights when listing without a query."},
    "limit": {"type": "integer", "minimum": 1, "maximum": 50, "description": "Maximum number of highlights to return (default 15)."}
  },
  "additionalProperties": false
}`),
		ReadOnly: true,
	},

	// --- Management read (GM-only) ---
	{
		Name:        ToolListVoices,
		Description: "List available TTS voices for this tenant (name, voice_id, language, and style/gender labels). Use before assigning a voice_id to an NPC or stand-in.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Optional filter keyword (gender, accent, tone, language, or voice name)."}
  },
  "additionalProperties": false
}`),
		ReadOnly: true,
		GMOnly:   true,
	},

	// --- Management writes (GM-only) ---
	{
		Name:        ToolCreateNPC,
		Description: "Create a new voiced Character NPC in this campaign (with a linked NPC wiki entry) and optional initial voice tool grants.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "The NPC's display name (required)."},
    "title": {"type": "string", "description": "Short role or epithet."},
    "persona": {"type": "string", "description": "Markdown description of personality, knowledge, backstory, and speech style."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Optional nicknames or alternate spellings."},
    "address_only": {"type": "boolean", "description": "If true, players must name the NPC explicitly each turn."},
    "voice": {"type": "string", "description": "Optional TTS voice_id from list_voices."},
    "tools": {"type": "array", "items": {"type": "string"}, "description": "Optional voice tool names to grant immediately (non-Butler-only)."}
  },
  "required": ["name"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolUpdateAgent,
		Description: "Update an existing Character NPC or the campaign's Butler. Only supplied fields change; the Butler always remains address_only=true.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Current name or UUID of the agent (or \"butler\")."},
    "name": {"type": "string", "description": "New display name."},
    "title": {"type": "string", "description": "New title/epithet (\"\" clears)."},
    "persona": {"type": "string", "description": "New persona markdown (\"\" clears)."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Replacement alias list ([] clears)."},
    "address_only": {"type": "boolean", "description": "Whether explicit addressing is required (ignored for Butler)."},
    "voice": {"type": "string", "description": "New TTS voice_id (\"\" clears)."}
  },
  "required": ["target"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolDeleteAgent,
		Description: "Delete a Character NPC from this campaign. The campaign's Butler cannot be deleted. Disabled during live voice sessions.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Character NPC to delete."}
  },
  "required": ["target"],
  "additionalProperties": false
}`),
		GMOnly:        true,
		DisallowVoice: true,
	},
	{
		Name:        ToolSetToolGrant,
		Description: "Grant or revoke a voice session tool on an agent (Character NPC or Butler), with optional JSON scope config. Takes effect on the next voice session.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the agent (or \"butler\")."},
    "tool_name": {"type": "string", "description": "Built-in voice tool name."},
    "granted": {"type": "boolean", "description": "true to grant, false to revoke."},
    "config": {"type": "string", "description": "Optional JSON scope config (used only when granted=true)."}
  },
  "required": ["target", "tool_name", "granted"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolCreateCharacter,
		Description: "Create a new Player Character (PC) bound to a Discord user snowflake ID, with optional aliases and stand-in TTS voice_id.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "Character name (required)."},
    "discord_user_id": {"type": "string", "description": "Player's Discord user ID snowflake (digits only)."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Optional nicknames or alternate spellings."},
    "standin_voice": {"type": "string", "description": "Optional TTS voice_id for Stand-in mode."}
  },
  "required": ["name", "discord_user_id"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolUpdateCharacter,
		Description: "Update a Player Character's name, aliases, Discord user ID, or stand-in voice_id. Never alters Stand-in consent.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Current name or UUID of the Player Character."},
    "name": {"type": "string", "description": "New character name."},
    "discord_user_id": {"type": "string", "description": "New Discord user ID snowflake."},
    "aliases": {"type": "array", "items": {"type": "string"}, "description": "Replacement alias list ([] clears)."},
    "standin_voice": {"type": "string", "description": "New Stand-in TTS voice_id (\"\" clears)."}
  },
  "required": ["target"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolDeleteCharacter,
		Description: "Delete a Player Character (PC) from this campaign. Disabled during live voice sessions.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Player Character to delete."}
  },
  "required": ["target"],
  "additionalProperties": false
}`),
		GMOnly:        true,
		DisallowVoice: true,
	},
	{
		Name:        ToolUpdateCampaign,
		Description: "Update non-critical campaign settings: name, system, language, recap_style, highlight_bar (0-10), or highlight_confirm_windows (0-10). Never alters tape_armed, archiving, themes, keys, or guests.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "New campaign name."},
    "system": {"type": "string", "description": "TTRPG system or setting name."},
    "language": {"type": "string", "description": "Spoken campaign language code (e.g. en, de)."},
    "recap_style": {"type": "string", "description": "Free-text recap tone/format guidance (\"\" clears)."},
    "highlight_bar": {"type": "number", "minimum": 0, "maximum": 10, "description": "Highlight detector score threshold 0-10 (0 resets to default 8.0)."},
    "highlight_confirm_windows": {"type": "integer", "minimum": 0, "maximum": 10, "description": "Consecutive highlight confirm windows 0-10 (0 resets to default 2)."}
  },
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolPrepareScene,
		Description: "Create or update a prepared scene by name, with optional GM note and Character NPC line-up. Omitted fields keep existing values; \"\" or [] clears them.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "The scene's name (\"none\" is reserved)."},
    "note": {"type": "string", "description": "Short GM note (omit to keep; \"\" clears)."},
    "npcs": {"type": "array", "items": {"type": "string"}, "description": "Names of Character NPCs present (omit to keep; [] clears)."}
  },
  "required": ["name"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolDeleteScene,
		Description: "Delete a prepared scene from this campaign by name or UUID. Disabled during live voice sessions.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "Scene name or UUID to delete."}
  },
  "required": ["name"],
  "additionalProperties": false
}`),
		GMOnly:        true,
		DisallowVoice: true,
	},
	{
		Name:        ToolCreateNode,
		Description: "Create a new Knowledge Graph (World Wiki) entry with optional body, aspects, gm_private visibility, and tags.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "Entry name (required)."},
    "node_type": {"type": "string", "enum": ["character", "npc", "location", "faction", "item", "plot_thread", "note"], "description": "Entity type (immutable after creation)."},
    "body": {"type": "string", "description": "Free-form markdown description."},
    "gm_private": {"type": "boolean", "description": "If true, hidden from players and NPC prompts."},
    "aspects": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "key": {"type": "string"},
          "value": {"type": "string"},
          "gm_private": {"type": "boolean"}
        },
        "required": ["value"],
        "additionalProperties": false
      }
    },
    "tags": {"type": "array", "items": {"type": "string"}}
  },
  "required": ["name", "node_type"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolUpdateNode,
		Description: "Update an existing Knowledge Graph (World Wiki) entry by name or UUID. Preserves Character-linked Player Profile bodies.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Current name or UUID of the wiki entry."},
    "name": {"type": "string"},
    "body": {"type": "string"},
    "gm_private": {"type": "boolean"},
    "aspects": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "key": {"type": "string"},
          "value": {"type": "string"},
          "gm_private": {"type": "boolean"}
        },
        "required": ["value"],
        "additionalProperties": false
      }
    },
    "add_aspects": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "key": {"type": "string"},
          "value": {"type": "string"},
          "gm_private": {"type": "boolean"}
        },
        "required": ["value"],
        "additionalProperties": false
      }
    },
    "tags": {"type": "array", "items": {"type": "string"}}
  },
  "required": ["target"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolDeleteNode,
		Description: "Delete a Knowledge Graph (World Wiki) entry by name or UUID. Disabled during live voice sessions.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the wiki entry to delete."}
  },
  "required": ["target"],
  "additionalProperties": false
}`),
		GMOnly:        true,
		DisallowVoice: true,
	},
	{
		Name:        ToolManageEdge,
		Description: "Create or delete a directional relationship (edge) between two Knowledge Graph entries.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {"type": "string", "enum": ["create", "delete"]},
    "from": {"type": "string", "description": "Source wiki entry name or UUID."},
    "to": {"type": "string", "description": "Target wiki entry name or UUID."},
    "edge_type": {"type": "string", "enum": ["resides_in", "member_of", "owns", "knows", "enemy_of", "ally_of", "parent_of", "participated_in", "mentioned_in"]},
    "note": {"type": "string"},
    "disposition": {"type": "integer", "minimum": -2, "maximum": 2}
  },
  "required": ["action", "from", "to", "edge_type"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},

	// --- Live-session control writes (GM-only) ---
	{
		Name:        ToolSwitchScene,
		Description: "Switch the live Voice Session to a prepared Scene by name or UUID, or clear/end the active Scene (clear=true or scene=\"none\") so every Character NPC is present again.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "scene": {"type": "string", "description": "Scene name or UUID, or \"none\" to end the active scene."},
    "scene_id": {"type": "string", "description": "Optional explicit Scene UUID."},
    "clear": {"type": "boolean", "description": "If true, ends the active scene."}
  },
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolSetAgentMute,
		Description: "Mute or unmute a Character NPC in the live Voice Session. Refuses the Butler and Stand-ins.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Character NPC."},
    "muted": {"type": "boolean", "description": "true to mute, false to unmute."}
  },
  "required": ["target", "muted"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolSetStandIn,
		Description: "Start or stop a Player Character Stand-in in the live Voice Session. Strictly enforces Character.StandInAllowed() when activating.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Player Character."},
    "active": {"type": "boolean", "description": "true to activate the stand-in, false to deactivate it."}
  },
  "required": ["target", "active"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolSetPartyMarker,
		Description: "Move or clear the live Voice Session's Party Marker on a map (by map_id, map_name, or VTT external_id, with optional pin or normalized x,y coordinates in [0,1]).",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "map_id": {"type": "string", "description": "Glyphoxa map UUID."},
    "map_name": {"type": "string", "description": "Map name in this campaign."},
    "external_source": {"type": "string", "description": "External VTT source (defaults to \"foundry\" when external_id is set)."},
    "external_id": {"type": "string", "description": "External VTT scene/map ID."},
    "pin_id": {"type": "string", "description": "Optional Glyphoxa pin UUID."},
    "pin_label": {"type": "string", "description": "Optional pin label on that map."},
    "pin_external_id": {"type": "string", "description": "Optional external VTT pin/note ID."},
    "x": {"type": "number", "minimum": 0, "maximum": 1, "description": "Optional normalized horizontal coordinate [0,1]."},
    "y": {"type": "number", "minimum": 0, "maximum": 1, "description": "Optional normalized vertical coordinate [0,1]."},
    "clear": {"type": "boolean", "description": "If true, clears the live session's Party Marker."}
  },
  "additionalProperties": false
}`),
		GMOnly: true,
	},
	{
		Name:        ToolSetRecording,
		Description: "Start or stop recording the live Voice Session's audio (Ogg/Opus). Use when the GM asks to start, begin, stop, end, or save a session audio recording (e.g. \"start recording\", \"stop recording\", \"Aufnahme starten\", \"Aufnahme beenden\"). Only consented participants plus NPC and Butler voices are recorded.",
		InputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "active": {"type": "boolean", "description": "true to start recording, false to stop and save."}
  },
  "required": ["active"],
  "additionalProperties": false
}`),
		GMOnly: true,
	},
}

var specByName = func() map[string]ToolSpec {
	m := make(map[string]ToolSpec, len(toolSpecs))
	for _, s := range toolSpecs {
		m[s.Name] = s
	}
	return m
}()
