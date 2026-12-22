# ADR-0079: Live 1-to-1 Browser Planning Call over WebSocket

**Status:** Accepted  
**Date:** 2026-12-22

## Context

ADR-0074 introduced **Planning Calls**: a spoken planning conversation between the Game Master and the Campaign's **Butler** backed by a Planning Thread (`planchat.Engine.VoiceExchange` and `planvoice.Brain`). However, Planning Calls previously required a linked Discord Guild, a Default Voice Channel, and a configured Discord Bot token, because audio flowed exclusively through Discord's voice gateway.

New GMs onboarding to Glyphoxa — or GMs prepping campaigns between sessions on a laptop or mobile browser without Discord open — need to talk directly to their Butler in the browser with zero Discord setup, while preserving every ADR-0074 invariant: GM-only authority, one voice presence per Tenant, Planning Thread persistence, Butler tool execution, 600 ms barge-in, Idle Close, and spend metering.

## Decisions

### 1. Dedicated Full-Duplex WebSocket Endpoint (`GET /api/v1/planning-calls/ws`)

We add a plain-HTTP WebSocket mount at `GET /api/v1/planning-calls/ws?campaign=<campaign_id>&thread=<thread_id>` served by a new, Discord-free package `internal/browsercall`.

- **Zero Discord requirement:** Works in both `-mode all` and `-mode web` even when the Tenant has no linked Discord Guild, no Default Voice Channel, and no Discord Bot token.
- **Fail-closed pre-upgrade security:** Every check executes before `websocket.Upgrader.Upgrade`:
  1. **Strict same-origin `Origin` validation** (rejecting missing or foreign `Origin` headers with `403` to prevent Cross-Site WebSocket Hijacking; same-host origins and configured external origins from `DISCORD_OAUTH_REDIRECT_URL` are permitted, with loopback origins allowed only in `GLYPHOXA_DEV_MODE`).
  2. **Session cookie + Tenant auth** via `auth.MustGuardMounts` (`auth.TenantRequired`, absent from `plainMountGuestPolicy` → GM-only, `limits.ClassPaid`, `MaxStreamsPerActor: 2`).
  3. **Bound-operator GM-only check (ADR-0074):** `Store.TenantForUser(ctx, user.ID)` must equal the request's `tenantID` (never Campaign Guests, never another Tenant's Platform Admin).
  4. **Campaign & Thread scope:** Validates Campaign belongs to the Tenant and is not archived, Thread belongs to the Campaign, and Thread is not owned by a Campaign Guest.
  5. **Allowance & One-Voice-Presence check:** Refuses exhausted plan allowances / platform budgets before upgrade, and refuses with `409 Conflict` if a Discord Voice Session, a Discord Planning Call, or another Browser Planning Call is active for the Tenant.

### 2. Wire Protocol (Binary PCM16 + JSON Control Frames)

- **Client → Server:**
  - Binary frames: raw 16 kHz mono signed-16-bit LE PCM (`pcm_s16le_16`), buffered and sliced server-side into exact 32 ms / 512-sample / 1,024-byte `audio.Frame`s (defensive 16 KiB max binary message cap; 2 MiB max single-utterance cap).
  - JSON text frames: `{"type":"mute","muted":true|false}`, `{"type":"barge_in"}`, `{"type":"stop"}`, `{"type":"ping"}`.
- **Server → Client:**
  - JSON text frames: `ready`, `state` (`idle|listening|thinking|answering`), `audio_start` (`turn_id`, `sample_rate`, `channels`), `audio_end`, `barge_in` (`turn_id`), `transcript` (`role`, `text`, `final`), `ended` (`reason`: `stopped|idle_no_audio|spend_cap|error`, `message`), `error`, `pong`.
  - Binary frames: raw signed-16-bit LE mono PCM chunks at the active TTS output sample rate (24 kHz default, overridden by `audio_start.sample_rate`), streamed per sentence for low Time-To-First-Audio.
- **`cloudflared` / proxy keepalive:** Server sends WebSocket `Ping` frames every 25 s (with a 75 s pong/traffic read deadline) and bounded outbound queueing (`256` frames) so reverse proxies never drop active calls and slow clients cannot exhaust pod memory.

### 3. Real-Time Pipeline Reuse (Pluggable STT/TTS + Silero VAD v5 + `planvoice.Brain`)

- **Embedded pure-Go Silero VAD v5 (`pkg/voice/vad/silero`):** Segments continuous 16 kHz / 32 ms frames with a 4-frame (~128 ms) pre-roll ring and enforces ADR-0074's **600 ms barge-in confirm window**. Barge-in is armed **only** while the Butler is audibly streaming audio (`speakingTurnID != ""`) and disarms immediately on `VADVoicingStopped` so short soft-overlaps never interrupt the Butler. When confirmed (or on manual client `{"type":"barge_in"}`), the turn context cancels immediately and `barge_in` is enqueued under `turnMu` so zero stale PCM frames from the cancelled turn can follow it on the wire.
- **Pluggable Speech Registry (`pkg/voice/speech`):** Resolves `stt.Recognizer` (with full GM Campaign Keyterms via `sttterms.Collect` including Agents, Characters, Scenes, Maps, and KG Nodes, plus Campaign Language hint) and `tts.Synthesizer` (24 kHz browser PCM) via `speech.DefaultRegistry()`, keeping the browser call runner ready for future Groq Whisper or self-hosted Voice Studio providers with zero call-loop changes.
- **Shared Planning Brain (`planvoice.Brain` + `planchat.Engine`):** Speaks the capability-aware zero-LLM greeting on connect (`Brain.Greeting` / `MarkGreeted`), merges multi-breath utterances across the 600 ms settle window, resolves the Planning Voice Model, runs Butler tools, persists finalized exchanges to the Planning Thread, and streams answer deltas through a sentence splitter into TTS.

### 4. One-Voice-Presence Sharing, Idle Close, and Usage Metering

- `combinedPlanningControl` unifies Discord Planning Calls and `browsercall.Hub` behind `rpc.PlanningCallControl` (reporting `voice_channel_id: "browser"` without breaking the protobuf schema): `GetPlanningCall` shows live/tombstoned browser calls, `StopPlanningCall` terminates an active browser call cleanly, `ChatServer.refuseThreadInCall` blocks concurrent typed writes to the live thread, and `TenantEraser` stops active browser calls on erasure.
- `session.Manager.SetExternalPlanningActive` and `browserAwareSessionControl` prevent Discord Voice Sessions and Discord Planning Calls from starting while a Browser Planning Call is active (and vice versa).
- Browser Planning Calls honor the deployment's `Idle Close Window` (15 m default), Tenant soft/hard spend caps tightened by remaining plan allowance (`spend.NewMeter`), and flush STT/TTS usage rows periodically and on exit to `usage_ledger` (while `planchat.Engine` meters LLM usage as usual).

## Consequences

- GMs can run full-duplex spoken Planning Calls directly in the browser on day one with zero Discord setup, using the exact same Butler Brain, Planning Thread, tools, and spend controls as Discord Planning Calls.
- No audio ever leaves the GM's authenticated browser-to-server WebSocket session, and future speech providers drop in via `pkg/voice/speech.Registry`.
