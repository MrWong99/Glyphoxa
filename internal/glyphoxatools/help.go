package glyphoxatools

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/textnorm"
)

type helpTopic struct {
	ID      string   `json:"id"`
	TitleEN string   `json:"title_en"`
	TitleDE string   `json:"title_de"`
	BodyEN  string   `json:"body_en"`
	BodyDE  string   `json:"body_de"`
	Keys    []string `json:"-"`
}

// helpTopics is the curated, bilingual EN/DE Glyphoxa self-knowledge base
// grounded in docs/quickstart-gm.md, web/src/app/destinations.ts,
// web/src/actions/registry.ts, and internal/mcp/tools.go.
var helpTopics = []helpTopic{
	{
		ID:      "navigation",
		TitleEN: "Web UI Navigation, Pages & App Assistant",
		TitleDE: "Web-UI Navigation, Seiten & App-Assistent",
		Keys:    []string{"ui", "menu", "sidebar", "screen", "page", "navigation", "overview", "cast", "wiki", "maps", "players", "proposals", "suggestions", "planning", "sharing", "settings", "admin", "session", "campaigns", "setup", "providers", "my character", "assistant", "guide", "spotlight", "ctrl+shift+a", "seite", "menü", "assistent"},
		BodyEN: `Sidebar screens: Session (live desk, transcript, voice controls, highlights, archive), Campaigns (campaign list & create/import), Setup / Providers (Discord connection, LLM/Speech keys, planning chat & voice models, spend caps, plan usage, audit log), Admin (Platform Admin only).
Campaign views: Overview, Cast (Butler & NPCs), Scenes (prepared NPC line-ups), World wiki (Knowledge Graph entries, aspects, relations, tags, boards), Maps (world maps & pins), Players (PCs, Discord bindings, profiles, stand-in consent), Suggestions (pending Knowledge Proposals queue), Planning (typed planning chat & browser Planning Call), Sharing (Campaign Guests & invite links), Settings (name, system, language, recap style, highlight thresholds, theme, export/delete). Campaign Guests with a bound Character also see My character.
Global App Assistant (bottom-center bar, Ctrl+Shift+A / Cmd+Shift+A): stateless in-app assistant available on every authenticated screen for GMs and Campaign Guests (within their Guest Rights). Can spotlight UI controls, navigate between allowed screens, inspect setup/voice channels, and propose 1-click confirmation cards (e.g. starting/stopping a Voice Session) without writing to Planning Threads.`,
		BodyDE: `Seiten in der Seitenleiste: Session (Live-Steuerung, Transkript, Sprachsteuerung, Highlights, Archiv), Kampagnen (Übersicht, erstellen/importieren), Einrichtung / Provider (Discord-Verbindung, LLM-/Sprach-Schlüssel, Planungs-Chat- & Sprachmodell, Ausgabenlimits, Tarif/Nutzung, Audit-Log), Admin (nur Plattform-Admins).
Kampagnen-Ansichten: Übersicht, Besetzung (Butler & NSCs), Szenen (vorbereitete NSC-Gruppen), Welt-Wiki (Wissensgraph-Einträge, Aspekte, Beziehungen, Tags, Boards), Karten (Karten & Pins), Spieler (SCs, Discord-Zuordnung, Profile, Stand-in-Einwilligung), Vorschläge (Knowledge Proposals), Planung (Planungs-Chat & Browser-Planungsanruf), Teilen (Kampagnen-Gäste & Einladungslinks), Einstellungen (Name, System, Sprache, Recap-Stil, Highlight-Schwellen, Theme, Export/Löschen). Gäste mit verknüpftem Charakter sehen zusätzlich „Mein Charakter".
Globaler App-Assistent (unten zentrierte Leiste, Strg+Umschalt+A / Cmd+Shift+A): zustandsloser Assistent auf allen angemeldeten Seiten für SLs und Kampagnen-Gäste (im Rahmen ihrer Gastrechte). Kann UI-Elemente hervorheben, zu erlaubten Seiten navigieren, Einrichtung/Sprachkanäle prüfen und Bestätigungskarten (z. B. Sprach-Session starten/beenden) anbieten, ohne Planungs-Threads zu verändern.`,
	},
	{
		ID:      "commands",
		TitleEN: "Slash Commands & Table Actions",
		TitleDE: "Slash-Befehle & Table Actions",
		Keys:    []string{"slash", "command", "table action", "discord", "ctrl+k", "cmd+k", "palette", "action bar", "/glyphoxa", "/roll", "/say", "/direct", "/where", "/scene", "/clip", "/record", "record", "recording", "aufnahme", "/standin", "/use", "/start", "/end", "/stop", "/mute", "/muteall", "/recap", "/search", "befehl"},
		BodyEN: `Discord Slash Commands (registered per Guild; available even when idle):
- /roll <dice> (anyone): roll NdM (e.g. 2d6, d20).
- /glyphoxa use <campaign>: set active campaign.
- /glyphoxa start | end: start/stop the Voice Session.
- /glyphoxa search <query>: search campaign transcripts (top 5 hits).
- /glyphoxa mute <npc> | muteall: mute Character NPC(s) (no unmute slash command; unmute in browser or via /mute <npc> off).
- /glyphoxa recap [session] [delivery]: recap ended session(s) (Only me, Public text, or Voice channel Butler).
- /say as:<npc> text:<text>: make an NPC or active Stand-in speak verbatim.
- /direct as:<npc> [note] [turns]: hidden GM steering note (1-25 turns, or sticky until cleared).
- /standin character:<name> [off:True]: start/stop a consented Stand-in.
- /where map:<map> [at:<pin>]: move party marker (use "none" to clear).
- /scene scene:<name>: switch live Scene ("none" ends the Scene).
- /record start | stop | status: start, stop & save (with listen/download links), or check the live Session Audio Recording (GM-only; also voice-controllable via the Butler with "start recording" / "stop recording").
Browser Table Actions (GM-only, press "/" on Session or Ctrl+K / Cmd+K anywhere): /roll, /say, /direct, /where, /scene, /clip [seconds] (15-120s highlight clip), /record start | stop, /standin [off], /use, /start [channel], /end (/stop), /mute [off], /muteall [off], /recap [session] [me|aloud|post], /search <query>.`,
		BodyDE: `Discord-Slash-Befehle (pro Server registriert, auch ohne laufende Session nutzbar):
- /roll <dice> (alle): würfelt NdM (z. B. 2d6, d20).
- /glyphoxa use <campaign>: aktive Kampagne festlegen.
- /glyphoxa start | end: Sprach-Session starten/beenden.
- /glyphoxa search <query>: Transkripte durchsuchen (Top 5).
- /glyphoxa mute <npc> | muteall: NSC(s) stummschalten (Entstummen im Browser oder mit /mute <npc> off).
- /glyphoxa recap [session] [delivery]: Zusammenfassung beendeter Sessions (Nur ich, Öffentlich, oder Butler im Sprachkanal).
- /say as:<npc> text:<text>: lässt einen NSC oder aktiven Stand-in wörtlich sprechen.
- /direct as:<npc> [note] [turns]: versteckter SL-Hinweis (1–25 Antworten oder bis zum Löschen).
- /standin character:<name> [off:True]: startet/stoppt einen erlaubten Stand-in.
- /where map:<map> [at:<pin>]: versetzt den Party-Marker („none" zum Entfernen).
- /scene scene:<name>: wechselt die aktive Szene („none" beendet die Szene).
- /record start | stop | status: startet, beendet & speichert (mit Hör-/Download-Links) oder prüft die Live-Session-Audioaufnahme (nur SL; auch per Sprachbefehl an den Butler wie „Aufnahme starten" / „Aufnahme beenden").
Browser Table Actions (nur SL, „/" auf der Session-Seite oder Strg+K / Cmd+K): /roll, /say, /direct, /where, /scene, /clip [Sekunden] (15–120s), /record start | stop, /standin [off], /use, /start [Kanal], /end (/stop), /mute [off], /muteall [off], /recap [Session] [me|aloud|post], /search <Suche>.`,
	},
	{
		ID:      "agents",
		TitleEN: "Butler, Character NPCs & Tool Grants",
		TitleDE: "Butler, NSCs & Tool-Freigaben",
		Keys:    []string{"butler", "npc", "agent", "cast", "voice", "address_only", "alias", "aliases", "tool grant", "grant", "web_search", "dice", "kg_query", "transcript_search", "remember_knowledge", "locate_entity", "whats_nearby", "recap", "werkzeug", "stimme"},
		BodyEN: `Every campaign has exactly one Butler (undeletable, always address_only=true; in voice it answers only the GM when named) and any number of Character NPCs (role character).
- Aliases help Address Detection match nicknames or STT spellings.
- Address-Only forces explicit name/alias addressing (no follow-up continuation).
- Tool Grants control per-agent voice tools separately from chat grants; changes apply on the next Voice Session.
- Built-in voice tools: core tools (dice, kg_query, transcript_search, remember_knowledge, locate_entity, whats_nearby, recap, web_search — default-on for Butler, opt-in for Character NPCs), 7 NPC-opt-in read/help tools (glyphoxa_help, list_agents, list_characters, list_scenes, get_campaign, get_session_state, list_highlights — redacted for non-GMs), and 17 Butler-only GM tools (list_proposals, list_voices, create_npc, update_agent, set_tool_grant, create_character, update_character, update_campaign, prepare_scene, create_node, update_node, manage_edge, switch_scene, set_agent_mute, set_standin, set_party_marker, set_recording). Destructive delete_* tools are never exposed in voice sessions.
- Barge-in cuts an Agent off after ~250 ms of voiced speech; short backchannels do not interrupt.`,
		BodyDE: `Jede Kampagne hat genau einen Butler (nicht löschbar, immer address_only=true; antwortet im Sprachkanal nur dem SL bei Namensnennung) und beliebig viele Charakter-NSCs.
- Aliase helfen der Adressierung bei Spitznamen und Transkriptions-Varianten.
- Address-Only erzwingt explizite Namensnennung pro Antwort.
- Tool-Freigaben (Tool Grants) steuern Sprach-Tools pro Agent getrennt von Chat-Tools; Änderungen greifen ab der nächsten Sprach-Session.
- Eingebaute Sprach-Tools: Basis-Tools (dice, kg_query, transcript_search, remember_knowledge, locate_entity, whats_nearby, recap, web_search — Standard aktiv beim Butler, Opt-in für Charakter-NSCs), 7 Opt-in-Lese-/Hilfe-Tools für NSCs (glyphoxa_help, list_agents, list_characters, list_scenes, get_campaign, get_session_state, list_highlights — für Nicht-SLs redigiert) sowie 17 reine Butler-/SL-Tools (list_proposals, list_voices, create_npc, update_agent, set_tool_grant, create_character, update_character, update_campaign, prepare_scene, create_node, update_node, manage_edge, switch_scene, set_agent_mute, set_standin, set_party_marker, set_recording). Destruktive delete_*-Tools sind in Sprach-Sessions gesperrt.
- Barge-in unterbricht einen Agenten nach ~250 ms durchgehender Sprache; kurze Einwürfe unterbrechen nicht.`,
	},
	{
		ID:      "wiki",
		TitleEN: "World Wiki, Knowledge Graph & Proposals",
		TitleDE: "Welt-Wiki, Wissensgraph & Vorschläge",
		Keys:    []string{"wiki", "knowledge graph", "kg", "node", "edge", "aspect", "gm_private", "proposal", "suggestions", "tag", "board", "portrait", "voiced by", "wissensgraph", "vorschlag", "geheim"},
		BodyEN: `The World Wiki stores typed Nodes (character, npc, location, faction, item, plot_thread, note; type is immutable after create), ordered Aspects (key/value facts with independent gm_private flags), Tags, Boards, Portraits, and directional Edges (resides_in, member_of, owns, knows, enemy_of, ally_of, parent_of, participated_in, mentioned_in; optional note and disposition -2..+2).
- NPCs only receive facts from their linked "Voiced by" NPC node and its one-hop non-gm_private neighbours.
- gm_private entries and aspects never enter NPC prompts or player views.
- Knowledge Proposals (Suggestions queue): remember_knowledge always files pending proposals for GM review — never auto-merges canon. Approve/reject them in Campaign -> Suggestions.`,
		BodyDE: `Das Welt-Wiki speichert typisierte Einträge/Nodes (character, npc, location, faction, item, plot_thread, note; Typ nach Erstellung unveränderlich), geordnete Aspekte (Schlüssel/Wert mit eigenem gm_private-Flag), Tags, Boards, Porträts und gerichtete Beziehungen/Edges (resides_in, member_of, owns, knows, enemy_of, ally_of, parent_of, participated_in, mentioned_in; optional Notiz & Gesinnung -2..+2).
- NSCs erhalten nur Fakten aus ihrem verknüpften „Gesprochen von"-Eintrag und direkten öffentlichen Nachbarn.
- gm_private-Einträge und -Aspekte gelangen nie in NSC-Prompts oder Spieler-Ansichten.
- Vorschläge (Knowledge Proposals): remember_knowledge legt immer offene Vorschläge zur SL-Prüfung an; nichts wird automatisch Kanon.`,
	},
	{
		ID:      "players",
		TitleEN: "Player Characters, Profiles & Stand-in Consent",
		TitleDE: "Spielercharaktere, Profile & Stand-in-Einwilligung",
		Keys:    []string{"player", "character", "pc", "discord_user_id", "profile", "standin", "stand-in", "consent", "journal", "session journal", "my character", "einwilligung", "spieler"},
		BodyEN: `Each Player Character binds a Discord User ID snowflake to a Character name/aliases, a linked wiki entry (whose body is the public Player Profile), a separate Stand-in voice, and Stand-in Consent.
- Stand-in Consent rules (StandInAllowed): consent must be ON, and either given by the player themselves (under My character) OR by the GM only if the player has no Glyphoxa account. Adding a player as a Campaign Guest requires their own confirmation.
- Stand-ins speak only when activated for a single session, after posting a public channel notice; they auto-disable if their player speaks or withdraws consent. They cannot roll dice, use tools, or be muted (turn them off instead).
- Session journals write short automatic non-canon notes per Character after ended sessions and may queue up to 2 journal proposals.`,
		BodyDE: `Jeder Spielercharakter verknüpft eine Discord-User-ID (Snowflake) mit Name/Aliasen, einem Wiki-Eintrag (dessen Text das öffentliche Spielerprofil ist), einer eigenen Stand-in-Stimme und der Stand-in-Einwilligung.
- Einwilligungsregel (StandInAllowed): Einwilligung muss EIN sein und entweder vom Spieler selbst (unter „Mein Charakter") stammen oder vom SL — aber nur, solange der Spieler kein Glyphoxa-Konto hat.
- Stand-ins sind immer auf eine Session begrenzt, erfordern eine öffentliche Kanal-Meldung und schalten sich automatisch ab, sobald der Spieler spricht oder die Einwilligung zurückzieht. Keine Würfel, keine Tools, kein Stummschalten (stattdessen abschalten).
- Das Session-Journal erstellt nach beendeten Sessions kurze nicht-kanonische Notizen und bis zu 2 Vorschläge pro Charakter.`,
	},
	{
		ID:      "scenes",
		TitleEN: "Scenes",
		TitleDE: "Szenen",
		Keys:    []string{"scene", "scenes", "off scene", "present", "lineup", "none", "szene", "szenen"},
		BodyEN: `Scenes are prepared places/situations with a name (max 80 chars; "none" is reserved), optional GM note (max 600 chars, injected into present NPC prompts), and a line-up of Character NPCs (up to 50). Up to 100 scenes per campaign.
- Switching a live Voice Session to a Scene (/scene <name>, Session screen, or switch_scene) keeps only its NPCs active; others go off-scene.
- Clearing the Scene (/scene none or clear=true) brings every NPC back. Off-scene is separate from mute; the Butler and Stand-ins are unaffected.`,
		BodyDE: `Szenen sind vorbereitete Orte/Situationen mit Name (max. 80 Zeichen; „none" ist reserviert), optionaler SL-Notiz (max. 600 Zeichen, geht in den Prompt anwesender NSCs) und einer Gruppe aus Charakter-NSCs (bis zu 50; max. 100 Szenen pro Kampagne).
- Beim Wechsel in eine Szene (/scene <Name>, Session-Seite oder switch_scene) antworten nur deren NSCs; alle anderen sind abwesend (off-scene).
- Mit „none" bzw. clear=true kehren alle NSCs zurück. Off-scene ist getrennt vom Stummschalten; Butler und Stand-ins sind nicht betroffen.`,
	},
	{
		ID:      "maps",
		TitleEN: "Maps, Pins & Party Marker",
		TitleDE: "Karten, Pins & Party-Marker",
		Keys:    []string{"map", "maps", "pin", "pins", "party marker", "marker", "where", "locate_entity", "whats_nearby", "foundry", "coordinates", "karte", "karten"},
		BodyEN: `Campaign Maps store an image, optional hierarchy (parent_map_id, anchor_node_id), gm_private visibility, and Pins linking Knowledge Graph Nodes at normalized [0..1] x/y coordinates.
- A Pin is hidden from players/NPCs if the Pin, its Map, or its linked Node is gm_private.
- The Party Marker belongs to one live Voice Session (moved via /where, Session screen, or set_party_marker by map_id, map_name, or VTT external_id).
- Spatial voice tools locate_entity and whats_nearby answer from public pins only.`,
		BodyDE: `Kampagnenkarten speichern ein Bild, optionale Hierarchie (parent_map_id, anchor_node_id), gm_private-Sichtbarkeit und Pins, die Wiki-Einträge an normierten [0..1]-Koordinaten (x/y) verankern.
- Ein Pin ist für Spieler/NSCs verborgen, wenn der Pin, die Karte oder der verknüpfte Eintrag gm_private ist.
- Der Party-Marker gehört zu genau einer laufenden Sprach-Session (versetzbar über /where, Session-Seite oder set_party_marker per map_id, map_name oder VTT external_id).
- Die räumlichen Sprach-Tools locate_entity und whats_nearby lesen nur öffentliche Pins.`,
	},
	{
		ID:      "highlights",
		TitleEN: "Rollover Tape, Session Highlights & Audio Recordings",
		TitleDE: "Rollover-Tape, Session-Highlights & Audioaufnahmen",
		Keys:    []string{"highlight", "highlights", "tape", "tape_armed", "clip", "candidate", "promoted", "sting", "music", "enrichment", "image", "sound", "purge", "7-day", "record", "recording", "recordings", "ogg", "opus", "aufnahme", "aufnahmen", "aufzeichnung"},
		BodyEN: `Rollover Tape capture is opt-in per campaign (tape_armed, default off). When armed, the detector monitors audio windows against highlight_bar (default 8.0, 0-10) and highlight_confirm_windows (default 2, 0-10).
- Detected moments or manual /clip [15..120s] commands start as candidates (purged after 7 days unless promoted).
- Promoting a Highlight keeps it indefinitely and can enrich it with an AI scene image and optional ElevenLabs sound (sting or music).
- Only promoted highlights are visible to guests/non-GM callers; raw blob keys are never exposed.
- Session Recordings (independent of tape_armed): GMs can record a live Voice Session as mixed mono Ogg/Opus (.ogg) via Discord (/record start | stop | status), the Session screen button, browser /record Table Action, Voice Desk, or by asking the Butler (set_recording). Only participants who pressed Consent on the channel disclosure (plus NPC/Butler voices) are recorded. Recordings are GM-only (listen/download/delete in Session -> Recordings), auto-stop when the session ends, and expire automatically after the configured TTL (default 7 days).`,
		BodyDE: `Das Rollover-Tape ist pro Kampagne Opt-in (tape_armed, Standard aus). Wenn aktiviert, bewertet der Detektor Audio-Fenster anhand von highlight_bar (Standard 8.0, 0–10) und highlight_confirm_windows (Standard 2, 0–10).
- Erkannte Momente oder manuelle /clip [15–120s]-Befehle entstehen als Kandidaten (werden nach 7 Tagen gelöscht, sofern nicht behalten).
- Behaltene (promoted) Highlights bleiben dauerhaft und können mit KI-Bild sowie optionalem ElevenLabs-Sound (sting oder music) angereichert werden.
- Nur behaltene Highlights sind für Gäste/Nicht-SLs sichtbar; Blob-Schlüssel werden nie preisgegeben.
- Session-Audioaufnahmen (unabhängig von tape_armed): SLs können laufende Sprach-Sessions als gemischte Mono-Ogg/Opus-Datei (.ogg) über Discord (/record start | stop | status), den Session-Button, Browser-Table-Action /record, das Voice Desk oder per Sprachbefehl an den Butler (set_recording) aufnehmen. Es werden nur Teilnehmende mit Einwilligung (Consent-Button) sowie NSC-/Butler-Stimmen aufgenommen. Aufnahmen sind nur für SLs zugänglich (anhören/herunterladen/löschen unter Session -> Aufnahmen), enden automatisch mit der Session und laufen nach der konfigurierten Aufbewahrungsdauer (Standard 7 Tage) ab.`,
	},
	{
		ID:      "planning",
		TitleEN: "Planning Chat & Planning Calls",
		TitleDE: "Planungs-Chat & Planungsanrufe",
		Keys:    []string{"planning", "plan chat", "planning call", "open_to_all", "thread", "voice call", "planung", "planungsanruf"},
		BodyEN: `Campaign -> Planning hosts typed Butler threads and live browser Planning Calls (over WebSocket).
- The Planning chat model can follow the voice model or use its own provider/model (set on Setup / Providers). Planning Calls have an optional separate Planning Voice Model.
- In a GM-only thread/call, the Butler can use direct campaign management tools and propose knowledge.
- When a Campaign Guest uses Planning or a Planning Call is open_to_all with non-GM voices, direct management and scene tools are withheld; ideas go through the Proposals queue only.`,
		BodyDE: `Unter Kampagne -> Planung findest du den getippten Butler-Planungs-Chat und Live-Planungsanrufe im Browser (WebSocket).
- Das Planungs-Chat-Modell kann dem Sprachmodell folgen oder ein eigenes Provider-/Modellpaar nutzen (Einstellung unter Einrichtung / Provider); Planungsanrufe haben optional ein eigenes Sprachmodell.
- In reinen SL-Threads/-Anrufen darf der Butler Kampagnen-Management-Tools direkt nutzen und Vorschläge anlegen.
- Bei Kampagnen-Gästen oder offenen Planungsanrufen mit Nicht-SL-Stimmen werden direkte Management- und Szenen-Tools gesperrt; Änderungen laufen dann nur über Vorschläge.`,
	},
	{
		ID:      "setup",
		TitleEN: "Setup, Providers, Guests, Themes, Audit & Billing",
		TitleDE: "Einrichtung, Provider, Gäste, Themes, Audit & Nutzung",
		Keys:    []string{"setup", "provider", "byok", "groq", "anthropic", "elevenlabs", "mode", "spend cap", "health", "guest", "invitation", "theme", "audit", "billing", "usage", "allowance", "einrichtung", "gast", "einladung", "kosten"},
		BodyEN: `Setup / Providers configures:
- Modes: "all" (web + voice in one binary, default), "web" (console only), or "voice" (voice worker). Live voice requires make build-live (Opus + DAVE).
- Discord connection: write-only Bot token, Add Glyphoxa to your server link, and Guild ID (paste channel or invite link).
- BYOK keys (sealed at rest): Groq or Anthropic (LLM) and ElevenLabs (STT & TTS). Health badges show Key needed, Healthy, or Degraded.
- Spend caps (Soft cap stops new agent turns; Hard cap ends the session cleanly). Estimates only; apply on the next session.
- Campaign Guests & Invitations (Campaign -> Sharing): grant granular rights (wiki.read, wiki.secrets, wiki.edit, maps.read, maps.edit, transcripts.read, highlights.read, planning.use).
- Themes: built-in arcane-dark / arcane-light or custom Tenant themes bound per user or per campaign.
- Audit trail & Plan Usage live in Setup / Providers.`,
		BodyDE: `Unter Einrichtung / Provider konfigurierst du:
- Modi: „all" (Web + Voice, Standard), „web" (nur Konsole) oder „voice" (Voice-Worker). Echte Sprach-Sessions brauchen den Voice-Build (make build-live mit Opus + DAVE).
- Discord-Verbindung: Write-only Bot-Token, Bot-Einladungslink und Server-ID (Kanal- oder Einladungslink einfügen).
- BYOK-Schlüssel (verschlüsselt gespeichert): Groq oder Anthropic (LLM) sowie ElevenLabs (STT & TTS) mit Status-Badges (Key needed, Healthy, Degraded).
- Ausgabenlimits (Soft Cap stoppt neue Agent-Antworten, Hard Cap beendet die Session sauber). Schätzwerte; gelten ab der nächsten Session.
- Kampagnen-Gäste & Einladungen (Kampagne -> Teilen): feingranulare Rechte (wiki.read, wiki.secrets, wiki.edit, maps.read, maps.edit, transcripts.read, highlights.read, planning.use).
- Themes: arcane-dark / arcane-light oder eigene Tenant-Themes pro Nutzer oder Kampagne.
- Audit-Log und Tarif/Nutzung findest du ebenfalls unter Einrichtung / Provider.`,
	},
	{
		ID:      "integrations",
		TitleEN: "Campaign Bundles, Foundry Import, Voice Desk & MCP",
		TitleDE: "Kampagnen-Bundles, Foundry-Import, Voice Desk & MCP",
		Keys:    []string{"bundle", "export", "import", "foundry", "vtt", "voice desk", "ptt", "push-to-talk", "machine token", "mcp", "glx_", "token", "/mcp", "pairing", "integration"},
		BodyEN: `External & power-user workflows:
- Campaign Bundles: export/import portable campaign archives from Campaigns / Campaign Settings.
- Foundry Import: import Foundry VTT scenes, maps, pins, and wiki entries keeping external_source="foundry" and external_id links.
- Voice Desk: push-to-talk GM voice desk on the Session screen with Scene/Map keyterm hints.
- Machine Tokens & MCP endpoint (/mcp): create scoped bearer tokens (glx_..., scopes: kg:read, kg:write, map:write, recap:read, glyphoxa:read, cast:write, campaign:write, session:write; visibility: gm or player) in Campaign Settings or exchange a pairing code at POST /api/bridge/v1/pair. The Streamable HTTP MCP server enforces token scope and visibility boundaries strictly (all write tools, list_proposals, and list_voices require gm visibility).`,
		BodyDE: `Externe & Power-User-Workflows:
- Kampagnen-Bundles: portierbare Kampagnen-Archive exportieren/importieren (Kampagnen / Kampagnen-Einstellungen).
- Foundry-Import: importiert Foundry-VTT-Szenen, Karten, Pins und Wiki-Einträge mit external_source="foundry" und external_id.
- Voice Desk: Push-to-Talk-SL-Mikrofon auf der Session-Seite mit Szenen-/Karten-Begriffshilfen.
- Machine Tokens & MCP-Endpunkt (/mcp): erzeuge berechtigungsbegrenzte Bearer-Tokens (glx_..., Scopes: kg:read, kg:write, map:write, recap:read, glyphoxa:read, cast:write, campaign:write, session:write; Sichtbarkeit: gm oder player) in den Kampagnen-Einstellungen oder per Pairing-Code an POST /api/bridge/v1/pair. Der Streamable-HTTP-MCP-Server erzwingt Scopes und Sichtbarkeit strikt (alle Schreib-Tools, list_proposals und list_voices erfordern gm-Sichtbarkeit).`,
	},
}

type helpArgs struct {
	Topic    string `json:"topic"`
	Query    string `json:"query"`
	Language string `json:"language"`
}

type helpTopicSummary struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type helpSectionDTO struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Content string `json:"content"`
}

func (t helpTopic) title(lang string) string {
	if lang == "de" {
		return t.TitleDE
	}
	return t.TitleEN
}

func (t helpTopic) body(lang string) string {
	if lang == "de" {
		return t.BodyDE
	}
	return t.BodyEN
}

func (t helpTopic) score(needle string) int {
	if needle == "" {
		return 0
	}
	tokens := strings.Fields(needle)
	score := 0
	idLower := strings.ToLower(t.ID)
	titleLower := strings.ToLower(t.TitleEN + " " + t.TitleDE)
	bodyLower := strings.ToLower(t.BodyEN + " " + t.BodyDE)
	keysLower := strings.ToLower(strings.Join(t.Keys, " "))

	if idLower == needle {
		score += 100
	}
	if strings.Contains(titleLower, needle) {
		score += 40
	}
	if strings.Contains(keysLower, needle) {
		score += 25
	}
	if strings.Contains(bodyLower, needle) {
		score += 10
	}
	for _, tok := range tokens {
		if len(tok) < 2 {
			continue
		}
		if strings.Contains(idLower, tok) {
			score += 12
		}
		if strings.Contains(titleLower, tok) {
			score += 8
		}
		if strings.Contains(keysLower, tok) {
			score += 6
		}
		if strings.Contains(bodyLower, tok) {
			score += 2
		}
	}
	return score
}

func (s *Service) execHelp(_ Caller, args json.RawMessage) (Result, error) {
	var a helpArgs
	if err := decodeStrict(args, &a); err != nil {
		return Result{}, err
	}
	lang := strings.ToLower(strings.TrimSpace(a.Language))
	switch lang {
	case "":
		lang = "en"
	case "en", "de":
	default:
		return Result{}, fmt.Errorf("%w: language must be \"en\" or \"de\"", ErrInvalidArgs)
	}
	topic := strings.ToLower(strings.TrimSpace(a.Topic))
	query := strings.ToLower(strings.TrimSpace(a.Query))
	if utf8.RuneCountInString(query) > maxQueryRunes {
		return Result{}, fmt.Errorf("%w: query must be at most %d characters", ErrInvalidArgs, maxQueryRunes)
	}

	// Empty topic and query -> list all topics.
	if topic == "" && query == "" {
		summaries := make([]helpTopicSummary, 0, len(helpTopics))
		var b strings.Builder
		if lang == "de" {
			b.WriteString("Glyphoxa-Hilfethemen (topic oder query angeben für Details):\n")
		} else {
			b.WriteString("Glyphoxa help topics (pass topic or query for details):\n")
		}
		for _, t := range helpTopics {
			title := t.title(lang)
			summaries = append(summaries, helpTopicSummary{ID: t.ID, Title: title})
			fmt.Fprintf(&b, "- %s: %s\n", t.ID, title)
		}
		return Result{
			Data: map[string]any{"language": lang, "topics": summaries},
			Text: strings.TrimRight(b.String(), "\n"),
		}, nil
	}

	var matched []helpTopic
	if topic != "" {
		for _, t := range helpTopics {
			if strings.EqualFold(t.ID, topic) {
				matched = append(matched, t)
				break
			}
		}
		if len(matched) == 0 {
			// Fall back to treating unknown topic as a query.
			if query == "" {
				query = topic
			} else {
				query = topic + " " + query
			}
		}
	}

	if len(matched) == 0 {
		type scored struct {
			t helpTopic
			s int
		}
		var hits []scored
		for _, t := range helpTopics {
			if sc := t.score(query); sc > 0 {
				hits = append(hits, scored{t: t, s: sc})
			}
		}
		// Simple stable selection order by descending score (<= 11 topics).
		for i := 0; i < len(hits); i++ {
			for j := i + 1; j < len(hits); j++ {
				if hits[j].s > hits[i].s {
					hits[i], hits[j] = hits[j], hits[i]
				}
			}
		}
		maxMatches := 3
		for i := 0; i < len(hits) && i < maxMatches; i++ {
			matched = append(matched, hits[i].t)
		}
	}

	if len(matched) == 0 {
		msg := fmt.Sprintf("No Glyphoxa help matched %q. Call glyphoxa_help with no arguments to list all topics.", strings.TrimSpace(a.Query+a.Topic))
		if lang == "de" {
			msg = fmt.Sprintf("Keine Glyphoxa-Hilfe zu %q gefunden. Rufe glyphoxa_help ohne Argumente auf, um alle Themen zu sehen.", strings.TrimSpace(a.Query+a.Topic))
		}
		return Result{
			Data: map[string]any{"language": lang, "sections": []helpSectionDTO{}},
			Text: msg,
		}, nil
	}

	sections := make([]helpSectionDTO, 0, len(matched))
	var b strings.Builder
	remaining := maxHelpRunes
	for _, t := range matched {
		title := t.title(lang)
		body := t.body(lang)
		header := fmt.Sprintf("## %s (%s)\n", title, t.ID)
		headerRunes := utf8.RuneCountInString(header)
		if remaining <= headerRunes+20 {
			break
		}
		bodyMax := remaining - headerRunes - 2
		clipped := textnorm.TruncateRunesEllipsis(body, bodyMax)
		sections = append(sections, helpSectionDTO{
			ID:      t.ID,
			Title:   title,
			Content: clipped,
		})
		b.WriteString(header)
		b.WriteString(clipped)
		b.WriteString("\n\n")
		remaining -= headerRunes + utf8.RuneCountInString(clipped) + 2
	}

	return Result{
		Data: map[string]any{"language": lang, "sections": sections},
		Text: textnorm.TruncateRunesEllipsis(strings.TrimSpace(b.String()), maxHelpRunes),
	}, nil
}
