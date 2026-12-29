// Package bundle defines the campaign bundle format (ADR-0053): a versioned,
// gzipped-JSON envelope for exporting and importing a campaign setup.
//
// The structs in this file ARE the secrets-exclusion allowlist (ADR-0053 §2):
// there is deliberately no field for provider_config, deployment_config, users,
// auth sessions, ciphertext, last4, speaker_color, linked_user_id, embeddings,
// embedding_model, or provider FK ids. Never add one — the exporter builds a
// bundle by populating these fields explicitly, never by reflecting over tables.
//
// Stand-in Consent (ADR-0066) is the one field here that is carried and NOT
// applied: Character.StandInConsent is written by the exporter as information
// and the importer forces every Character's consent off, reporting how many it
// reset. Consent is a person's decision about a Campaign they are in; a bundle
// can be imported by anyone into anything. Its provenance (who gave it, when)
// has no field at all.
//
// All entity IDs are opaque string ref keys (§4: the exporter writes the source
// UUID strings; a hand-written bundle may use "n1"). There is no uuid.UUID here.
package bundle

import (
	"encoding/json"
	"time"
)

// Bundle is the top-level envelope written to a .glyphoxa.json.gz file.
type Bundle struct {
	FormatVersion int       `json:"format_version"`
	ExportedAt    time.Time `json:"exported_at"`
	Campaign      Campaign  `json:"campaign"`
}

// Campaign is the exported campaign payload. The Butler is included in Agents;
// more than one Butler agent is invalid.
type Campaign struct {
	Name       string      `json:"name"`
	System     string      `json:"system"`
	Language   string      `json:"language"`
	RecapStyle string      `json:"recap_style,omitempty"`
	Agents     []Agent     `json:"agents"`
	Nodes      []Node      `json:"nodes,omitempty"`
	Edges      []Edge      `json:"edges,omitempty"`
	Characters []Character `json:"characters,omitempty"`
	// Maps carry their Pins nested (#538, #547): a Pin has no meaning apart from
	// the Map it sits on, so nesting keeps a hand-written bundle from producing an
	// orphan.
	Maps []Map `json:"maps,omitempty"`
	// Boards are the GM's session shortlists (#543). They reference Node ref keys.
	Boards []Board `json:"boards,omitempty"`
	// PlanningThreads are the Butler planning chat's conversations (#592,
	// ADR-0062). A thread is the GM's prep content — prose only, no tool-call
	// intermediates — not a transcript of play, so it exports like Boards and
	// does not ride the History flag. The exception is a thread that carries the
	// open-call mark (ADR-0074, v6): it holds other people's speech and is
	// exported only together with the History.
	PlanningThreads []PlanningThread `json:"planning_threads,omitempty"`
	// Scenes are the GM's prepared places with their line-ups (ADR-0072, v5).
	// Unconditional, like Boards: prep content, not a record of play.
	Scenes []Scene `json:"scenes,omitempty"`
	// Theme is the Campaign's optional bound declarative UI Theme (ADR-0076 §7,
	// v8). Built-in Themes serialize by reference (BuiltinID); custom Tenant
	// Themes carry their validated manifest, with wallpaper asset bytes gated
	// behind ExportOptions.IncludeImages (matching Maps).
	Theme   *Theme   `json:"theme,omitempty"`
	History *History `json:"history,omitempty"`
}

// Theme is the Campaign's optional bound declarative UI Theme (ADR-0076 §7, v8).
//
// Either BuiltinID is set ("arcane-dark" or "arcane-light", by reference with
// no manifest or assets), OR Manifest is set (a custom Tenant Theme's validated
// schema-v1 theme.json). Source Theme UUIDs, Tenant IDs, and blob keys never
// travel in a bundle (ADR-0053 §2/§4).
//
// Assets carries wallpaper bytes for surfaces declared in Manifest.Wallpapers
// ONLY when the export asked for images (include_images=true). When omitted,
// the importer strips the unbacked wallpaper entries from the manifest so the
// Theme's color palette still imports cleanly.
type Theme struct {
	BuiltinID string          `json:"builtin_id,omitempty"`
	Manifest  json.RawMessage `json:"manifest,omitempty"`
	Assets    []ThemeAsset    `json:"assets,omitempty"`
}

// ThemeAsset is one embedded wallpaper file for a bundled custom Theme, gated
// behind ExportOptions.IncludeImages (ADR-0076 §7).
type ThemeAsset struct {
	Surface     string `json:"surface"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitempty"`
	DataBase64  string `json:"data_base64"`
}

// Scene is a prepared place of the Campaign (ADR-0072): a name, a GM note,
// the Character NPCs present (as Agent refs of this bundle), and an optional
// mutually-exclusive backdrop link to a Map ref or Knowledge Graph Node ref
// (v9).
type Scene struct {
	Name           string   `json:"name"`
	Note           string   `json:"note,omitempty"`
	AgentIDs       []string `json:"agent_ids,omitempty"`
	BackdropMapID  string   `json:"backdrop_map_id,omitempty"`
	BackdropNodeID string   `json:"backdrop_node_id,omitempty"`
}

// Agent is an NPC or the Butler. Voice is opaque JSON minus provider bindings.
type Agent struct {
	ID          string          `json:"id"`
	Role        string          `json:"role"`
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Persona     string          `json:"persona,omitempty"`
	Voice       json.RawMessage `json:"voice,omitempty"`
	AddressOnly bool            `json:"address_only,omitempty"`
	Aliases     []string        `json:"aliases,omitempty"`
	Grants      []Grant         `json:"grants,omitempty"`
}

// Grant is a tool grant for an agent.
type Grant struct {
	ToolName string          `json:"tool_name"`
	Config   json.RawMessage `json:"config,omitempty"`
}

// Node is a knowledge-graph node. AgentID links an NPC node to its agent.
type Node struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Body      string `json:"body,omitempty"`
	GMPrivate bool   `json:"gm_private,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	// Aspects are the Node's ordered (key, value) facts, each with its OWN privacy
	// flag (#542). They are part of the entry, not history: an export that dropped
	// them would restore an NPC with its prose and none of its facts.
	Aspects []Aspect `json:"aspects,omitempty"`
	// Tags are the GM's own free-form labels (#543).
	Tags []string `json:"tags,omitempty"`
	// ExternalSource and ExternalID link an imported Node back to its VTT record
	// (e.g. external_source="foundry", external_id="<_id>"; #729).
	ExternalSource string `json:"external_source,omitempty"`
	ExternalID     string `json:"external_id,omitempty"`
}

// Aspect is one (key, value) fact on a Node, with its own visibility (#542).
type Aspect struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	GMPrivate bool   `json:"gm_private,omitempty"`
}

// Edge is a knowledge-graph edge referencing node ref keys.
type Edge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Type string `json:"type"`
	// Note and Disposition are the relation's texture (#546) — "knows and
	// despises" rather than bare "knows". Both reach an NPC's prompt, so an export
	// that dropped them would restore a flatter world than it left.
	Note        string `json:"note,omitempty"`
	Disposition int    `json:"disposition,omitempty"`
}

// Map is a world map with its Pins (#538, ADR-0060).
//
// ImageBase64 is present only when the export asked for images. That is a flag,
// not a default, for the same reason History is: the blob cap is 32 MiB per
// image, base64 inflates it by a third, and a setup export should stay something
// a person can mail.
type Map struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	WidthPx     int    `json:"width_px"`
	HeightPx    int    `json:"height_px"`
	GMPrivate   bool   `json:"gm_private,omitempty"`
	ParentMapID string `json:"parent_map_id,omitempty"`
	// AnchorNodeID is the Location entry this map DEPICTS, as a Node ref key.
	AnchorNodeID   string `json:"anchor_node_id,omitempty"`
	ContentType    string `json:"content_type,omitempty"`
	ImageBase64    string `json:"image_base64,omitempty"`
	ExternalSource string `json:"external_source,omitempty"`
	ExternalID     string `json:"external_id,omitempty"`
	Pins           []Pin  `json:"pins,omitempty"`
}

// Pin is a normalized position on a Map, referencing a Node ref key (#538).
type Pin struct {
	NodeID         string  `json:"node_id"`
	X              float64 `json:"x"`
	Y              float64 `json:"y"`
	LabelOverride  string  `json:"label_override,omitempty"`
	GMPrivate      bool    `json:"gm_private,omitempty"`
	ExternalSource string  `json:"external_source,omitempty"`
	ExternalID     string  `json:"external_id,omitempty"`
}

// Board is a saved session prep board: a named, ordered shortlist of Node ref
// keys (#543).
type Board struct {
	Name    string   `json:"name"`
	NodeIDs []string `json:"node_ids,omitempty"`
}

// PlanningThread is one Butler planning chat conversation with its Messages
// nested (#592, ADR-0062): a Message has no meaning apart from its thread — the
// Map.Pins rationale — so nesting keeps a hand-written bundle from producing an
// orphan. There is no ref key: nothing cross-references a thread.
//
// OpenCallSpeech (v6) is the thread's open-call mark (ADR-0074): a Planning
// Call open to everyone in the channel wrote to it. The import restores the
// mark, so the destination gates the thread's export the same way.
type PlanningThread struct {
	Title          string            `json:"title,omitempty"`
	OpenCallSpeech bool              `json:"open_call_speech,omitempty"`
	Messages       []PlanningMessage `json:"messages,omitempty"`
}

// PlanningMessage is one prose turn of a PlanningThread: role ('user' or
// 'assistant') and content only. No ids and no timestamps travel — seq is
// re-derived on import from message order.
type PlanningMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Character is a player character. DiscordUserID is kept verbatim (ADR-0053 §6).
//
// The v4 fields (ADR-0066) are all omitempty. NodeID is the Character's wiki
// entry — the Character Node, whose body is the Player Profile — as a Node ref
// key; a Character without one (every pre-v4 bundle) gets an entry by the
// create rule on import. StandInVoice is opaque voice JSON like an Agent's.
// StandInConsent is INFORMATIONAL: see the package comment.
type Character struct {
	Name           string          `json:"name"`
	Aliases        []string        `json:"aliases,omitempty"`
	DiscordUserID  string          `json:"discord_user_id"`
	NodeID         string          `json:"node_id,omitempty"`
	StandInVoice   json.RawMessage `json:"standin_voice,omitempty"`
	StandInConsent bool            `json:"standin_consent,omitempty"`
}

// History is the flag-gated transcript payload (ADR-0053 §1, default off).
type History struct {
	Sessions []Session `json:"sessions"`
}

// Session is a voice session with its transcript lines and recall chunks.
type Session struct {
	ID        string     `json:"id"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	Status    string     `json:"status"`
	LineCount int        `json:"line_count"`
	EndReason *string    `json:"end_reason,omitempty"`
	Lines     []Line     `json:"lines,omitempty"`
	Chunks    []Chunk    `json:"chunks,omitempty"`
	// Appearances are where the campaign's entries were named in this session's
	// lines (#545). They ride the HISTORY flag, not the default export: an
	// appearance is a record of what was said, not part of the campaign's setup —
	// and it is derived, so a destination that re-indexes gets them back anyway.
	Appearances []Appearance `json:"appearances,omitempty"`
	// Journal is the Session Journal (ADR-0066): what each Player's Character
	// was doing when this session ended. It rides the HISTORY flag for the
	// reason Lines do — it is a record of play, written from what was said.
	Journal []JournalEntry `json:"journal,omitempty"`
}

// JournalEntry is one Character's Journal Entry for the session it is nested
// under (ADR-0066). It carries TWO Discord Users, because the stored row does:
//
//   - CharacterDiscordUserID names the Character the entry belongs to, by the
//     bundle's Character key — the Discord User who plays that Character at
//     export time ([Character.DiscordUserID]).
//   - DiscordUserID is the speaker snapshot: the player whose speech the entry
//     was written from. It travels verbatim, and it is what keeps a rebound
//     Character's earlier entries from being shown to its new player.
//
// They differ exactly when the Character was rebound after the entry was
// written. Attaching by the speaker alone would then hand the entry to
// whatever Character that player plays NOW. An entry without
// CharacterDiscordUserID (a hand-written bundle) falls back to the speaker.
type JournalEntry struct {
	CharacterDiscordUserID string    `json:"character_discord_user_id,omitempty"`
	DiscordUserID          string    `json:"discord_user_id"`
	WasAt                  string    `json:"was_at,omitempty"`
	Wanted                 string    `json:"wanted,omitempty"`
	LastDid                string    `json:"last_did,omitempty"`
	CreatedAt              time.Time `json:"created_at"`
}

// Appearance is one recorded mention, referencing a Node ref key and a Line's
// own stable id within its session (#545).
type Appearance struct {
	NodeID string    `json:"node_id"`
	LineID string    `json:"line_id"`
	At     time.Time `json:"at"`
}

// Line is a transcript line.
type Line struct {
	LineID               string    `json:"line_id"`
	Seq                  int64     `json:"seq"`
	Who                  string    `json:"who"`
	Tag                  string    `json:"tag,omitempty"`
	Kind                 string    `json:"kind"`
	TS                   time.Time `json:"ts"`
	Text                 string    `json:"text"`
	SpeakerDiscordUserID string    `json:"speaker_discord_user_id,omitempty"`
}

// Chunk is a recall chunk. Embeddings are never exported (ADR-0053 §3): there is
// no embedding or embedding_model field, and there never will be.
type Chunk struct {
	Content               string    `json:"content"`
	SpeakerDiscordUserIDs []string  `json:"speaker_discord_user_ids,omitempty"`
	ParticipatedAgentIDs  []string  `json:"participated_agent_ids,omitempty"`
	ExcludedAgentIDs      []string  `json:"excluded_agent_ids,omitempty"`
	RecallExcluded        bool      `json:"recall_excluded,omitempty"`
	StartedAt             time.Time `json:"started_at"`
}
