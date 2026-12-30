package tool

import (
	"context"
	"encoding/json"
	"fmt"
)

// glyphoxaToolSpec describes one built-in Glyphoxa voice tool registered in
// [BuiltinRegistry]. It mirrors the 24 non-destructive tools in
// internal/glyphoxatools (destructive delete_* tools are never registered on
// the voice surface).
type glyphoxaToolSpec struct {
	name        string
	description string
	inputSchema json.RawMessage
	readOnly    bool
}

type glyphoxaTool struct {
	spec   glyphoxaToolSpec
	runner GlyphoxaToolRunner
}

func (t glyphoxaTool) Name() string                 { return t.spec.name }
func (t glyphoxaTool) Description() string          { return t.spec.description }
func (t glyphoxaTool) InputSchema() json.RawMessage { return t.spec.inputSchema }
func (t glyphoxaTool) ReadOnly() bool               { return t.spec.readOnly }
func (t glyphoxaTool) SupportsScope() bool          { return false }

func (t glyphoxaTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	if t.runner == nil {
		return "", fmt.Errorf("tool: %s is unavailable in this mode", t.spec.name)
	}
	return t.runner.Execute(ctx, GlyphoxaCallerFrom(ctx), t.spec.name, args)
}

// glyphoxaDirectWriteTool wraps non-read-only Butler management and
// live-session tools so they satisfy [DirectWrite] and run inline ONLY when
// [Loop.AllowButlerDirectWrite] is true (ADR-0030 amendment 2026-12-27).
type glyphoxaDirectWriteTool struct {
	glyphoxaTool
}

func (glyphoxaDirectWriteTool) DirectWrite() bool { return true }

func registerGlyphoxaTools(r *Registry, runner GlyphoxaToolRunner) {
	for _, spec := range glyphoxaVoiceSpecs {
		base := glyphoxaTool{spec: spec, runner: runner}
		if spec.readOnly {
			r.MustRegister(base)
		} else {
			r.MustRegister(glyphoxaDirectWriteTool{glyphoxaTool: base})
		}
	}
}

var glyphoxaVoiceSpecs = []glyphoxaToolSpec{
	// --- Read / Info (7 NPC-opt-in with !IsGM redaction + list_proposals Butler-only) ---
	{
		name:        "glyphoxa_help",
		description: "Look up how Glyphoxa works: web UI screens, Discord slash commands, browser Table Actions, agents/tool grants, wiki/proposals, player profiles/stand-ins, scenes, maps, highlights, planning chat/calls, setup/providers, themes, guests, and MCP/integrations. Call with no arguments to list all topics.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "topic": {"type": "string", "description": "Optional topic ID (e.g. navigation, commands, agents, wiki, players, scenes, maps, highlights, planning, setup, integrations)."},
    "query": {"type": "string", "description": "Optional keyword search across Glyphoxa documentation."},
    "language": {"type": "string", "enum": ["en", "de"], "description": "Optional preferred language (en or de)."}
  },
  "additionalProperties": false
}`),
		readOnly: true,
	},
	{
		name:        "list_agents",
		description: "List this campaign's Butler and Character NPCs with their IDs, roles, titles, aliases, address-only flag, assigned voice ID, and granted voice tools. Non-GM callers never receive raw tool grant configs or other agents' personas.",
		inputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		readOnly:    true,
	},
	{
		name:        "list_characters",
		description: "List this campaign's Player Characters (PCs) with IDs, names, aliases, stand-in voice IDs, and stand-in availability. Non-GM callers never receive Discord user IDs or stand-in consent provenance.",
		inputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		readOnly:    true,
	},
	{
		name:        "list_scenes",
		description: "List this campaign's prepared scenes and the Character NPCs present in each. Non-GM callers never receive GM notes.",
		inputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		readOnly:    true,
	},
	{
		name:        "get_campaign",
		description: "Read this campaign's metadata. Non-GM callers receive only name, system, and language; GM callers also receive recap style, highlight thresholds, and rollover tape status.",
		inputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		readOnly:    true,
	},
	{
		name:        "get_session_state",
		description: "Read the current live Voice Session state (active status, current scene, muted NPCs, active stand-ins, party marker, and GM recording status) or the last session summary when idle. Non-GM callers never receive GM-private map or pin markers or recording status.",
		inputSchema: json.RawMessage(`{"type": "object", "properties": {}, "additionalProperties": false}`),
		readOnly:    true,
	},
	{
		name:        "list_proposals",
		description: "List pending Knowledge Proposals (Suggestions queue) awaiting GM review in this campaign.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "limit": {"type": "integer", "minimum": 1, "maximum": 100, "description": "Maximum number of pending proposals to return (default 25)."}
  },
  "additionalProperties": false
}`),
		readOnly: true,
	},
	{
		name:        "list_highlights",
		description: "List or search this campaign's Session Highlights. Non-GM callers only ever see promoted (public) highlights; GM callers may also pass include_candidates=true when listing without a query.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Optional full-text query across promoted highlights."},
    "session_id": {"type": "string", "description": "Optional Voice Session UUID in this campaign to list highlights from."},
    "include_candidates": {"type": "boolean", "description": "GM only: include unpromoted candidate highlights when listing without a query."},
    "limit": {"type": "integer", "minimum": 1, "maximum": 50, "description": "Maximum number of highlights to return (default 15)."}
  },
  "additionalProperties": false
}`),
		readOnly: true,
	},

	// --- Management read (Butler-only / GM-only) ---
	{
		name:        "list_voices",
		description: "List available TTS voices for this tenant (name, voice_id, language, and style/gender labels). Use before assigning a voice_id to an NPC or stand-in.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "query": {"type": "string", "description": "Optional filter keyword (gender, accent, tone, language, or voice name)."}
  },
  "additionalProperties": false
}`),
		readOnly: true,
	},

	// --- Management writes (Butler-only / GM-only, DirectWrite) ---
	{
		name:        "create_npc",
		description: "Create a new voiced Character NPC in this campaign (with a linked NPC wiki entry) and optional initial voice tool grants.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "update_agent",
		description: "Update an existing Character NPC or the campaign's Butler. Only supplied fields change; the Butler always remains address_only=true.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "set_tool_grant",
		description: "Grant or revoke a voice session tool on an agent (Character NPC or Butler), with optional JSON scope config. Takes effect on the next voice session.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "create_character",
		description: "Create a new Player Character (PC) bound to a Discord user snowflake ID, with optional aliases and stand-in TTS voice_id.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "update_character",
		description: "Update a Player Character's name, aliases, Discord user ID, or stand-in voice_id. Never alters Stand-in consent.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "update_campaign",
		description: "Update non-critical campaign settings: name, system, language, recap_style, highlight_bar (0-10), or highlight_confirm_windows (0-10). Never alters tape_armed, archiving, themes, keys, or guests.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "prepare_scene",
		description: "Create or update a prepared scene by name, with optional GM note and Character NPC line-up. Omitted fields keep existing values; \"\" or [] clears them.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "name": {"type": "string", "description": "The scene's name (\"none\" is reserved)."},
    "note": {"type": "string", "description": "Short GM note (omit to keep; \"\" clears)."},
    "npcs": {"type": "array", "items": {"type": "string"}, "description": "Names of Character NPCs present (omit to keep; [] clears)."}
  },
  "required": ["name"],
  "additionalProperties": false
}`),
	},
	{
		name:        "create_node",
		description: "Create a new Knowledge Graph (World Wiki) entry with optional body, aspects, gm_private visibility, and tags.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "update_node",
		description: "Update an existing Knowledge Graph (World Wiki) entry by name or UUID. Preserves Character-linked Player Profile bodies.",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "manage_edge",
		description: "Create or delete a directional relationship (edge) between two Knowledge Graph entries.",
		inputSchema: json.RawMessage(`{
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
	},

	// --- Live-session control writes (Butler-only / GM-only, DirectWrite) ---
	{
		name:        "switch_scene",
		description: "Switch the live Voice Session to a prepared Scene by name or UUID, or clear/end the active Scene (clear=true or scene=\"none\") so every Character NPC is present again.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "scene": {"type": "string", "description": "Scene name or UUID, or \"none\" to end the active scene."},
    "scene_id": {"type": "string", "description": "Optional explicit Scene UUID."},
    "clear": {"type": "boolean", "description": "If true, ends the active scene."}
  },
  "additionalProperties": false
}`),
	},
	{
		name:        "set_agent_mute",
		description: "Mute or unmute a Character NPC in the live Voice Session. Refuses the Butler and Stand-ins.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Character NPC."},
    "muted": {"type": "boolean", "description": "true to mute, false to unmute."}
  },
  "required": ["target", "muted"],
  "additionalProperties": false
}`),
	},
	{
		name:        "set_standin",
		description: "Start or stop a Player Character Stand-in in the live Voice Session. Strictly enforces Character.StandInAllowed() when activating.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "target": {"type": "string", "description": "Name or UUID of the Player Character."},
    "active": {"type": "boolean", "description": "true to activate the stand-in, false to deactivate it."}
  },
  "required": ["target", "active"],
  "additionalProperties": false
}`),
	},
	{
		name:        "set_party_marker",
		description: "Move or clear the live Voice Session's Party Marker on a map (by map_id, map_name, or VTT external_id, with optional pin or normalized x,y coordinates in [0,1]).",
		inputSchema: json.RawMessage(`{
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
	},
	{
		name:        "set_recording",
		description: "Start or stop recording the live Voice Session's audio (Ogg/Opus). Use when the GM asks to start, begin, stop, end, or save a session audio recording (e.g. \"start recording\", \"stop recording\", \"Aufnahme starten\", \"Aufnahme beenden\"). Only consented participants plus NPC and Butler voices are recorded.",
		inputSchema: json.RawMessage(`{
  "type": "object",
  "properties": {
    "active": {"type": "boolean", "description": "true to start recording, false to stop and save."}
  },
  "required": ["active"],
  "additionalProperties": false
}`),
	},
}
