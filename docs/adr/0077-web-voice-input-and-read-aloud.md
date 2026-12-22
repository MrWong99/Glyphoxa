# ADR-0077: Web Voice Input (Dictation) and Browser Read-Aloud

**Status:** Accepted  
**Date:** 2026-12-22

## Context

Glyphoxa's existing voice pipeline operates exclusively inside Discord voice channels (Voice Sessions and Planning Calls, ADR-0074). Users in the web console — both Game Masters preparing campaigns and Campaign Guests editing their Character Profile, wiki entries, or reading Recaps and Planning Chat replies — lacked:

1. **Voice dictation into web input boxes** that works consistently across browsers (including Firefox, which does not ship the Web Speech API) and recognizes campaign-specific proper nouns (NPC names, Player Characters, and Knowledge Graph entities).
2. **Browser read-aloud (TTS)** for prose surfaces (Recaps, Butler Planning Chat replies, Wiki entries, and Journal Entries) without requiring an active Discord Voice Session.
3. **A pluggable STT/TTS factory seam** so future speech backends — specifically Groq Whisper (`whisper-large-v3-turbo`) for low-cost dictation and a self-hosted Voice Studio HTTP/OpenAI-compatible speech server — can be added without modifying RPC handlers or frontend code.

## Decisions

### 1. Pluggable Speech Provider Registry (`pkg/voice/speech`)

We introduce `pkg/voice/speech.Registry` as the unified constructor seam for batch `stt.Recognizer` and `tts.Synthesizer` adapters, parameterized by provider-agnostic `STTConfig` and `TTSConfig` structs (`Provider`, `APIKey`, `BaseURL`, `Model`, `Language`, `Terms`, `Logger`, `Options`).

- `speech.DefaultRegistry()` pre-registers `"elevenlabs"` (Scribe v2 batch STT and ElevenLabs TTS) as the active built-in provider.
- `VoiceService.PreviewVoice`, `VoiceService.TranscribeAudio`, and `VoiceService.ReadAloud` all resolve their adapters through this registry.
- Adding a future provider (such as Groq Whisper STT or a self-hosted Voice Studio HTTP/OpenAI-compatible STT/TTS server) requires only registering a constructor on the registry without altering Connect RPC contracts or the SPA.

### 2. Shared Campaign Keyterms Collector (`internal/sttterms`) and Guest Secrecy Invariant

The Campaign Keyterms priority builder (previously internal to `internal/wirenpc/sttterms.go`) is extracted into `internal/sttterms` and shared by live voice sessions and `VoiceService.TranscribeAudio`.

- Priority order keeps the highest-value table names within provider caps: Cast NPC names → Butler name → Stand-in-ready Character names → NPC/Butler aliases → Character names & aliases → Knowledge Graph Node names.
- Everyday words of the Campaign Language are excluded via `address.IsCommonWord`, and terms are deduplicated case-insensitively.
- **Security invariant for Campaign Guests:** When `TranscribeAudio` or `ReadAloud` is called from a Campaign Guest Workspace (`auth.Guest(ctx)`):
  - `campaign_id` MUST match the guest's assigned Campaign (foreign campaign IDs fail closed with `CodePermissionDenied`).
  - `IncludePrivate` is unconditionally `false`: `gm_private` KG Nodes are **never** included in STT keyterms, and public KG Node names are included only when the guest holds `wiki.read`.
  - **Guest Agent visibility is an allowlist:** the Campaign's Butler is always allowed, while any non-Butler Character NPC Agent is visible to a Guest (for STT keyterms or `ReadAloud(agent_id)`) **only** when the guest holds `wiki.read` AND the Agent is linked to at least one public (`!gm_private`) KG Node and no `gm_private` KG Node (unlinked Character NPC Agents are never exposed to Guests).

### 3. Connect RPC Surface (`VoiceService.TranscribeAudio` and `VoiceService.ReadAloud`)

Both unary RPCs are added to `glyphoxa.management.v1.VoiceService`:

- **`TranscribeAudio`:** Accepts up to **2 MiB** (`2,097,152` bytes) of 16 kHz mono signed 16-bit LE PCM (`pcm_s16le_16`) or a validated RIFF/WAVE container wrapping 16 kHz mono PCM16 (`wav`), optional `campaign_id`, optional BCP-47 `language` hint, and `format`. Returns `{text, language, provider, duration_ms}`.
- **`ReadAloud`:** Accepts up to **4,000 runes** of prose `text` (basic Markdown formatting is stripped server-side before synthesis), optional `campaign_id`, optional `agent_id` (validated against Campaign Scope and guest visibility), optional `provider`, optional `voice_id`, and optional `language`. Voice precedence is explicit `voice_id` → validated `agent_id` voice → Campaign Butler voice → default fallback voice. Long prose is split along natural paragraph/sentence boundaries (`<= 800` runes per synthesis chunk) and concatenated into a single browser-playable `audio/wav` response with `{audio, content_type, provider, duration_ms}`.

### 4. Auth, Dedicated Audio Read Cap, Rate Limits, and Off-Session Metering

- **Dedicated 3 MiB Read Cap (`auth.Stack.AudioHandler`):** Because 2 MiB of audio base64-inflates to ~2.67 MiB over Connect JSON, `VoiceService.TranscribeAudio` is mounted behind a pre-body header-only session check with `auth.MaxAudioRequestBytes = 3 MiB` while every other `VoiceService` procedure remains at `auth.MaxRequestBytes = 1 MiB`. Dictation deliberately does **not** share the 48 MiB `UploadsInFlight` image-upload semaphore or 30-minute upload body deadline.
- **Guest Gate & Rate Limit Class:** Both RPCs are classified `limits.ClassPaid` in `internal/auth/limit_table.go` and `GuestAny()` in `internal/auth/guest_gate.go`.
- **Off-Session Metering (`billing.OffSession`):** Both RPCs meter through `billing.OffSession.Begin` (passing `billing.AsGuest(ctx)` for Campaign Guests so guests share at most the guest concurrency slot), writing `ComponentSTT` audio duration and `ComponentTTS` submitted characters to `usage_ledger` and enforcing monthly plan allowances and the Platform Spend Ceiling.
- **BYOK / Platform Key Consistency:** `TranscribeAudio` resolves `ComponentSTT` first, falling back to a saved ElevenLabs `ComponentTTS` key (matching ElevenLabs' single-key BYOK posture in ADR-0004) before falling back to the gated Platform Key.

## Consequences

- Every text input in the web console can offer consistent cross-browser voice dictation with accurate TTRPG proper-noun recognition and zero leakage of GM secrets to Campaign Guests.
- GMs and Campaign Guests can listen to Recaps, Butler Planning replies, Wiki entries, and Journal Entries in the browser without a live Discord Voice Session.
- Future Groq Whisper or self-hosted Voice Studio providers drop cleanly into `pkg/voice/speech.Registry`.
