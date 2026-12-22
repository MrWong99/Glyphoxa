# ADR-0078: Push-to-Talk GM Voice Desk

**Status:** Accepted  
**Date:** 2026-12-22

## Context

During a live Voice Session, Game Masters constantly switch between narrating to the table in Discord and operating Glyphoxa's live Table Actions (ADR-0070): whispering private GM Directives (`/direct`, ADR-0059), puppeting an NPC verbatim (`/say`), switching Scenes (`/scene`, ADR-0072), moving the Party Marker (`/where`, ADR-0060), rolling dice (`/roll`), muting NPCs, and flagging Highlights.

Typing slash actions mid-narration breaks table flow, while speaking steering instructions openly in the Discord voice channel would spoil secrets for the Players and pollute the Voice Session's Transcript and Table Talk ring.

Building on the browser dictation pipeline and pluggable STT registry introduced in ADR-0077, we want a dedicated **Voice Desk** on the GM Session screen: a Push-to-Talk (PTT) side-channel that turns brief spoken GM cues into Table Actions — privately, deterministically, and without adding LLM round-trip latency or leaking audio into Discord.

## Decisions

### 1. Browser-Only Audio Side-Channel via `VoiceService.TranscribeAudio`

All Voice Desk audio is captured locally in the GM's browser via the shared dictation hook (`useVoiceDictation`, ADR-0077) and transcribed by `VoiceService.TranscribeAudio`.

- **Zero room-audio leak:** Spoken GM Directives, scene switches, and table cues travel directly from the browser over HTTPS Connect-RPC to the configured STT provider. They never enter the Discord voice channel, the live Speaker Lanes, the Table Talk ring, or the Voice Session Transcript — preserving ADR-0059's secrecy contract for GM Directives end-to-end.
- **No new backend RPCs:** Parsed Voice Desk commands dispatch exclusively through the existing `ActionHost` Table Action executors (ADR-0070), inheriting live-session gating, CSRF protection, Audit Trail logging (ADR-0068), Rate Limit Classes (ADR-0069), and split-mode `voice_session_controls` relay behavior unchanged.
- **GM-only surface:** The Voice Desk renders exclusively on the GM Session screen and is never exposed in a Campaign Guest Workspace.

### 2. Scene and Map Keyterms in `internal/sttterms` (with Guest Secrecy Invariant)

To ensure spoken commands naming prepared Scenes (`"Szene Taverne"`) or world Maps (`"Party zur Schmiede"`) transcribe accurately across languages, `internal/sttterms.Input` and `Collect` accept optional `Scenes []string` and `Maps []MapEntry` slices, and `VoiceServer.collectCampaignKeyterms` populates them from the Campaign store:

- **Priority order:** Cast NPC names → Butler name → Stand-in-ready Character names → NPC/Butler aliases → Character names & aliases → **Campaign Scene names** → **Campaign Map names** → Knowledge Graph Node names. Placing the small, curated Scene and Map lists ahead of the full Knowledge Graph ensures they stay within provider keyterm budgets (e.g. ElevenLabs' 50-term / 1,000-character cap) even in campaigns with hundreds of KG Nodes.
- **Campaign Guest secrecy invariant:**
  - Prepared Scenes are GM-only prep (ADR-0072). `collectCampaignKeyterms` never queries or passes Scene names for a Campaign Guest, and `sttterms.Collect` additionally skips `Input.Scenes` whenever `IncludePrivate` is `false` (defense-in-depth).
  - Campaign Maps are loaded for a Campaign Guest **only** when the guest holds `maps.read` (`auth.RightMapsRead`), and any `gm_private` Map is excluded both by `collectCampaignKeyterms` and defensively by `sttterms.Collect` whenever `IncludePrivate` is `false` (consistent with ADR-0077's rule that no `gm_private` entity is ever emitted in guest STT keyterms).

### 3. Deterministic Bilingual (EN + DE) Voice Command Parser

Transcribed Voice Desk utterances are interpreted client-side by a pure, zero-LLM-latency parser (`web/src/screens/session/voiceCommandParser.ts`) supporting natural English and German phrasing plus spoken dice expressions (`"2W20 plus 5"` → `2d20+5`, `"mit Vorteil"` / `"with advantage"` → `2d20kh1`, `"mit Nachteil"` / `"with disadvantage"` → `2d20kl1`).

- **Three Push-to-Talk modes:**
  1. **Command PTT:** Recognizes natural EN/DE intents for `direct` (whisper), `say` (puppet), `scene` (switch or clear), `where` (Party Marker on Map/Pin), `roll` (spoken dice), `clip` (highlight marker), and `mute`/`unmute`/`muteall`.
  2. **Whisper (`/direct`) PTT:** Dedicated private GM Directive lane targeting the Voice Desk's selected NPC or Stand-in (or an explicit leading `"<Name>, ..."` override in the utterance), visually marked as private to the GM.
  3. **Speak (`/say`) PTT:** Dedicated verbatim NPC speech lane using the same target resolution.
- **Deterministic resolution & ambiguity detection:** Entity matching (NPCs, Stand-ins, Scenes, Maps, Pins) is case-insensitive and accent/punctuation-tolerant, ranking exact > prefix > substring matches. When multiple candidates tie or no valid target/expression can be resolved, the parser returns `confidence: "ambiguous"` or `"unknown"` along with the candidate list rather than guessing.

### 4. Safe Preview Strip, Opt-In Auto-Send, and PTT Ergonomics

- **Safe by default:** The Voice Desk exposes a local Auto-Send toggle (`localStorage`, **default OFF**).
  - When Auto-Send is OFF, every transcribed utterance opens a compact **Safe Preview Strip** directly beneath the desk showing the raw transcript, parsed Table Action badge, resolved target/arguments (or candidate picker buttons when ambiguous), **Execute (`Enter`)**, **Edit in form** (opening the corresponding `ActionBar` form prefilled), and **Dismiss (`Esc`)**.
  - When Auto-Send is ON, only `confidence: "high"` commands execute immediately; `ambiguous` and `unknown` results **always** fall back to the Safe Preview Strip so a misheard utterance can never trigger the wrong NPC, Scene, or directive silently.
- **Pointer-capture and hotkey ergonomics:**
  - PTT buttons support both press-and-hold and click-to-toggle, using pointer capture (`setPointerCapture` plus `window` `pointerup`/`pointercancel` listeners) so dragging off a button never leaves the microphone stuck open.
  - A global `Alt+Space` hold-to-talk shortcut triggers Command PTT whenever keyboard focus is outside editable controls (`<input>`, `<textarea>`, `<select>`, `contentEditable`), avoiding conflicts with `/` (Action bar line), command palette, and form typing.
  - Sharing `useVoiceDictation` inherits the single-active-recorder mutex, stateful 16 kHz PCM resampling, 60-second recording cap, and clean microphone track teardown from ADR-0077.

## Consequences

- GMs can steer NPCs privately, switch Scenes, move the Party Marker, roll dice, and mute agents by voice in sub-second round-trips without leaving the table narrative or leaking GM-only instructions into Discord.
- Zero extra LLM tokens are spent parsing voice commands, and all mutations remain auditable, rate-limited, and consistent with typed Table Actions.
- Scene and Map keyterms improve recognition accuracy for Voice Desk and dictation alike without relaxing any Campaign Guest privacy boundary.
