# ADR-0081: GM-Controlled Voice Session Audio Recordings

**Status:** Accepted  
**Date:** 2026-12-30

## Context

Glyphoxa already supports two audio-adjacent records during a **Voice Session**:

1. **Transcripts** (ADR-0011 / ADR-0040): always-on text transcription with speaker attribution and semantic embeddings.
2. **Rollover Tape & Session Highlights** (ADR-0051): an opt-in, in-memory 120-second rolling ring buffer of consented Speaker Lanes plus Agent speech, discarded wholesale at session end unless the GM promotes a clipped Highlight Candidate.

Neither covers a common tabletop need: recording an entire **Voice Session** (or an extended scene/act within it) as a single playable, downloadable audio file so the GM can review exact table dialogue, tone, and pacing after the game.

A naive implementation that buffers raw PCM in memory or writes a `.ogg` file to local disk fails under Glyphoxa's architecture:

- **Split-mode deployments (ADR-0057):** A **Voice Instance** (`-mode voice`) hosts the Discord voice loop while a separate **Web Instance** (`-mode web`) serves playback and downloads — without a shared ReadWriteMany (RWX) PVC.
- **Hardened scratch containers:** Both workloads run `FROM scratch` with `readOnlyRootFilesystem: true` and only an ephemeral `/tmp` `emptyDir`, and multi-hour sessions cannot sit unbounded in RAM (`GOMEMLIMIT` / container memory caps).
- **Privacy & GDPR consent (ADR-0051):** Unconsented participant audio must never enter any recording buffer, and recording must work even when a Campaign has the **Rollover Tape** toggle disabled.
- **Crash resilience:** A pod SIGKILL or fatal disconnect mid-session must not lose hours of recorded audio or leave unplayable truncated files.

## Decisions

### 1. GM-Controlled Scope, Access Control, and Data Model

We introduce **Session Recordings** (`internal/recording`, migration `00084_voice_session_recording.sql`):

- **Schema:** Two Postgres tables:
  - `voice_session_recording`: tracks `id`, `tenant_id`, `campaign_id`, `voice_session_id`, `status` (`recording` | `ready` | `failed`), `started_at`, `ended_at`, `duration_ms`, `size_bytes`, `chunk_count`, `ogg_serial`, `ogg_next_page_seq`, `content_type` (`audio/ogg`), `speaker_ids`, `last_error`, `expires_at`, and `created_at`. A partial unique index (`WHERE status = 'recording'`) enforces **at most one active recording per live Voice Session**.
  - `voice_session_recording_chunk`: ordered chunk metadata `(recording_id, seq)` storing `blob_key`, cumulative `byte_offset`, `size_bytes`, and `granule_end` (last 48 kHz Ogg granule position in the chunk) for $O(\log N)$ HTTP Range seeking.
  - All foreign keys to `tenant`, `campaign`, and `voice_sessions` use `ON DELETE CASCADE` so GDPR Art. 17 `EraseTenant` and `DeleteCampaign` never trip FK constraints. No FK points at `blob` (ADR-0048: blob deletion flows through `blob.Store.Delete`).
- **Strictly GM-only:** Starting, stopping, querying status, listing, streaming/downloading, and deleting Session Recordings are strictly GM-only:
  - All four `SessionService` RPCs (`StartRecording`, `StopRecording`, `ListRecordings`, `DeleteRecording`) carry `campaign_id` Field Caps (ADR-0069 / ADR-0075), are registered as GM-only in `internal/auth/guest_gate.go`, and write mutations are classified as `limits.ClassWrite` in `internal/auth/limit_table.go` with automatic Audit Trail logging (ADR-0068).
  - `GetSessionResponse.active_recording` is populated from Postgres (`GetActiveRecordingForSession`) for GMs only and never set in `getGuestSession`.
  - SSE `recording` events folded from `voiceevent.RecordingStateChanged` are fail-closed filtered out by `guestFilterFrame`.
  - The audio endpoint `GET /api/v1/recordings/{id}/audio` is omitted from `plainMountGuestPolicy` and performs an explicit defense-in-depth `auth.Guest(ctx)` → `404` check.
- **Excluded from Campaign Bundles:** Session Recordings are bounded-TTL media artifacts and are never included in **Campaign Bundle** exports (ADR-0053).

### 2. Pure-Go RFC 7845 Single-Stream Chunked Ogg/Opus Over `internal/blob`

- **Single continuous logical Ogg/Opus bitstream:** Rather than concatenating independent chained streams (which break duration and seeking in several browsers), `internal/recording/ogg.go` implements a pure-Go RFC 3533 + RFC 7845 Ogg/Opus muxer with zero new Go dependencies:
  - **Page 0** (BOS, `page_seqno = 0`, `granule_pos = 0`): 19-byte `OpusHead` (1 channel, 48 kHz input sample rate, encoder pre-skip from `enc.Lookahead()`, gain `0`, mapping family `0`).
  - **Page 1** (`page_seqno = 1`, `granule_pos = 0`): `OpusTags` (`"Glyphoxa"` vendor, 0 comments).
  - **Audio pages** (`page_seqno = 2..N`): up to 50 × 20 ms Opus packets per page (1-second seek granularity, flushing earlier if lacing segments would exceed 255), advancing `granule_pos += 960` per 20 ms frame. Checksums use the unreflected MSB-first Ogg CRC-32 polynomial `0x04C11DB7`.
  - **Final page** (EOS, `header_type = 0x04`): closes the stream cleanly; if stopped before any audio frame is emitted, a single silent 20 ms Opus packet is written with EOS so every finalized `.ogg` is valid.
- **Build-tag codec split:** Mirrors `internal/mixdown` and `pkg/voice/wire/codec`:
  - `codec_opus.go` (`//go:build opus`): per-lane `pion/opus` 48 kHz mono decoding and `hraban/opus` 48 kHz mono VoIP VBR encoding (`32 kbps` ≈ 14.4 MB/hour, complexity 5).
  - `codec_stub.go` (`//go:build !opus`): injectable decoder/encoder factories so mixer, Ogg muxer, chunking, and HTTP Range tests run under plain `go test ./...`.
- **Realtime segment mixer & bounded memory:**
  - Non-blocking, drop-oldest mailbox (`mixerMailboxCap = 512`) with a separate `ctrl` channel (never dropped, drains appends first).
  - A 1-second mixer tick mixes `[cursor, now - 200ms)` (200 ms jitter lag) across up to 16 active Speaker Lanes (idle-pruned after 5 min) using wall-clock alignment, 100 ms run-gap handling, and `int32` sum + `clamp16` (matching `internal/mixdown`), preserving accurate timeline spacing through quiet stretches with minimal VBR silence packets.
  - Chunks flush asynchronously on a dedicated sequential flush goroutine **strictly on Ogg page boundaries** whenever the chunk buffer reaches `>= 4 MiB` or elapsed audio reaches `>= 5 min` (well below `blob.MaxSize = 32 MiB`, keeping steady-state RAM `< 12 MiB` per active recording).
- **Encrypted at rest, split-mode native:** Every chunk is stored via `internal/blob` (`blob.Key(tenantID, "recording", recordingID, "chunk-%06d.ogg")`) and transparently AES-256-GCM encrypted at rest via `blob.Postgres.WithKeyring` (ADR-0048 / ADR-0073). Concatenating chunks `0..N` produces one standard, seekable `.ogg` file readable by any Web Instance without an RWX PVC.
- **Blob quota enforcement (ADR-0069):** Recording chunks remain subject to the Tenant's `max_blob_bytes` Plan Limit. If a chunk `Put` encounters `*limits.ExceededError`, the recorder auto-stops immediately, finalizes already-persisted chunks into `'ready'` (or `'failed'` if zero chunks were stored) with `last_error = "recording stopped: storage quota reached"`, and emits `RecordingStateChanged{Active: false}` so the GM retains all audio captured up to the cap.

### 3. Per-Speaker Consent Reuse (ADR-0051) Independent of Rollover Tape

- **Decoupled from `campaign.TapeArmed`:** Every live **Voice Session** wires `campaign_tape_consent` reconciliation (`voiceevent.TapeConsentChanged` instant fast path + 5 s cross-pod poller) and installs the combined inbound/outbound audio tap (fanning out to both Rollover Tape and Session Recorder with an atomic idle fast path) regardless of whether the Campaign's Rollover Tape toggle is enabled. Planning Calls are excluded.
- **Hot-path consent gate:** `Recorder.AppendInbound` checks a copy-on-write `atomic.Value` (`map[string]struct{}`) consent set on the caller goroutine before enqueuing. Unconsented participant audio never enters any recorder buffer, not even transiently. Synthetic Agent, Butler, and Stand-in TTS audio (`AppendAgent`) is always recorded.
- **Mid-recording revocation:** Calling `ReconcileConsent` on revoke atomically swaps the consent map (immediate drop on the hot path) and sends a `ctrl` command to purge the speaker's unmixed frames and decoder state from the 1-second jitter buffer. Because the recording is a mixed mono stream, audio already encoded into previously flushed pages remains until the recording is deleted or expires.
- **In-channel disclosure:** A per-session `consentDisclosed` flag tracks whether the `Consent` / `Revoke` buttons have already been posted in the voice channel's text chat. When `StartRecording` runs on a session where `campaign.TapeArmed` was off, it seeds consent from `ListTapeConsent` before arming capture and posts the recording disclosure with the same `Consent` / `Revoke` buttons (`gx:tape:grant:<campaignID>` / `gx:tape:revoke:<campaignID>`).

### 4. Lifecycle, Split-Mode Control Plane, Auto-Finalize, and Crash Recovery

- **Split-mode control relay:** Two new `VoiceSessionControlKind` values — `record_start` (`VoiceControlRecordStart`) and `record_stop` (`VoiceControlRecordStop`) — relay GM start/stop requests from a Web Instance to the hosting Voice Instance over the existing `voice_session_controls` table, returning the recording UUID in `result_ids`. `record_stop` uses a 10 s execution budget so the final chunk and EOS page flush cleanly before returning.
- **Durable active status:** Active recording status is read from Postgres (`GetActiveRecordingForSession`), giving identical reload and status behavior across `-mode all` and split `-mode web` + `-mode voice`.
- **Auto-stop on session end:** `session.Manager`'s `runLoop` teardown calls `recorder.Finalize` under a detached context (`context.WithoutCancel`) alongside Highlight finalization and Transcript chunk flushing, guaranteeing clean finalization on GM stop, `/end`, Idle Close, Spend Hard Cap, fatal disconnect, and SIGTERM drain.
- **Crash recovery (`ReconcileOrphanedRecordings`):** Runs at web/`all` boot (after `ReconcileOrphans`) and on every hourly purge tick. Any `voice_session_recording` row still in `status = 'recording'` whose parent `voice_sessions` row is no longer `'running'` is recovered:
  - If `chunk_count == 0`, it is marked `'failed'` with `expires_at = ended_at + TTL`.
  - If `chunk_count > 0`, recovery synthesizes a 27-byte EOS Ogg page (`page_segments = 0` per RFC 7845 §4.7) using persisted `ogg_serial`, `ogg_next_page_seq`, and the last chunk's `granule_end`, persists it as the final chunk, and marks the recording `'ready'` with `expires_at = ended_at + TTL` — preserving every checkpointed 5-minute segment as a valid playable `.ogg` file.

### 5. Retention TTL, Atomic Purge, Cascade Deletion, and Orphan Sweep

- **Configurable TTL (`GLYPHOXA_RECORDING_TTL`):** Go duration defaulting to `168h` (7 days), configured on both `voice` and `web`/`all` pods (Helm value `recordings.ttl`). Set on insert (`started_at + TTL`) and refreshed on finalization (`ended_at + TTL`).
- **Manual deletion:** `DeleteRecording` refuses active `'recording'` rows (`CodeFailedPrecondition`). Otherwise an atomic `TakeRecording` CTE collects all chunk `blob_key`s and deletes the recording row (cascading `voice_session_recording_chunk`), followed by best-effort cancel-immune `blob.Store.Delete` calls.
- **Periodic purge (`RunPurgeLoop`):** Runs at web/`all` boot and hourly: reconciles orphaned active recordings, then atomically claims and removes expired `'ready'`/`'failed'` recordings via `TakeExpiredRecordings` (batch size 100, safe across replicas) and deletes their blobs.
- **Orphan blob sweep (`SweepOrphanedBlobs`):** Runs at web/`all` boot and every 6 hours, listing `recording` blobs older than a 10-minute grace window and deleting any whose `recording_id` no longer exists in Postgres.
- **Campaign & Tenant deletion:** `DeleteCampaign` appends `ListCampaignRecordingChunkKeys` to the existing `highlight.JobKindSweepCampaignClips` sweep payload (zero new job kinds); `EraseTenant` already enumerates all tenant blobs (`t/<tenantID>/`) and cascades the recording tables.

### 6. HTTP Range Streaming & Operator Surfaces

- **HTTP streaming & download (`GET /api/v1/recordings/{id}/audio`):**
  - Campaign-scoped (`?campaign=<uuid>`, falling back to Active Campaign), GM-only, `ClassRead` rate limiting (so `<audio>` scrubbing is never throttled by `ClassHeavy`).
  - `ChunkedReadSeeker` implements `io.ReadSeeker` over the ordered chunk metadata table, binary-searching `byte_offset` and caching **at most 1 chunk (~4 MiB)** in memory at a time. Passing it to `http.ServeContent` delivers native RFC 9110 `206 Partial Content`, `Accept-Ranges: bytes`, `Content-Range`, `ETag`, and `304 Not Modified`.
  - `?download=1` sets `Content-Disposition: attachment; filename="recording-<YYYY-MM-DD>-<id8>.ogg"`; without it, audio serves `inline` for the browser player.
- **Control & playback surfaces:**
  - **Discord `/record`:** GM-only ephemeral subcommands `/record start`, `/record stop`, `/record status` (generalizing `presence.Registry.Definitions()` to support multiple top-level command groups beyond `/glyphoxa`). `/record stop` includes direct web console (`?tab=recordings`) and `.ogg` download links constructed from `GLYPHOXA_PUBLIC_URL` (falling back to the origin of `DISCORD_OAUTH_REDIRECT_URL`, then `GLYPHOXA_PRIVACY_POLICY_URL`, or omitted if unavailable).
  - **Web Session screen:** Live pulsing recording badge with elapsed timer and Start/Stop toggle in the control bar, plus a GM-only **Recordings** tab (`?tab=recordings`) with inline `<audio>` playback, `.ogg` download, TTL expiry countdown, and confirmed deletion.
  - **Table Action & Voice Desk:** `/record start` and `/record stop` registered in the Command Palette and Action Bar, plus bilingual EN/DE voice commands in the **Voice Desk** (ADR-0078).
  - **Butler `set_recording` Tool:** GM-only, Butler-only (`IsButlerOnly`) live-session tool granted to all Butlers by default (backfilled in migration and added to `create_campaign_butler()`), exposed in live Voice Sessions, Planning Chat, App Assistant, and MCP (`session:write`), paired with GM-only recording state fields on `get_session_state`.

### 7. Helm & Privacy Policy Alignment

- **Helm (`deploy/charts/glyphoxa/`):** Adds `publicUrl: ""` (resolved via `glyphoxa.publicURL`: explicit `publicUrl` → origin of `web.oauth.redirectUrl` → `ingress.host` + scheme) and `recordings.ttl: "168h"` (`glyphoxa.recordingEnv` → `GLYPHOXA_RECORDING_TTL`), wired into both `voice-deployment.yaml` and `web-deployment.yaml`.
- **Privacy Policy (`Privacy.tsx` / `PrivacyEn.tsx`):** Extends Section 4 (keeping anchor `#session-highlights-audioaufnahme-freiwillig`), Section 5 edge-proxy note, Section 6 encrypted-at-rest storage disclosure, and Section 7 retention schedule with matching DE/EN structure.

## Consequences

- **Split-mode & scratch compatible:** Recording works identically in `-mode all` and multi-replica split `-mode web` + `-mode voice` clusters with zero RWX PVC requirements, zero FFmpeg/external binary dependencies, and bounded per-session memory (`< 12 MiB` recording, `~4 MiB` streaming).
- **Mono mixdown trade-off on revocation:** Because consented speakers are mixed into a single mono Opus bitstream in real time, revoking consent stops future capture immediately (including purging the 1-second jitter buffer) but cannot strip already-encoded speech from previously flushed pages; the GM must delete the recording if retroactive removal is required.
- **SaaS blob quota trade-off:** Subjecting recordings to `max_blob_bytes` (default `256 MiB` on beta plans, ~17 hours of 32 kbps Opus) protects Postgres storage in multi-tenant SaaS while graceful auto-stop preserves all audio captured before the cap is hit.
