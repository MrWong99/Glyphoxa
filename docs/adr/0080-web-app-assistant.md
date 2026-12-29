# ADR-0080: Global Web App Assistant & Interactive Guide

**Status:** Accepted  
**Date:** 2026-12-28

## Context

Glyphoxa already has the **Butler planning chat** (ADR-0062, backed by persisted `PlanningThread` rows), which is scoped to a single Campaign's **Planning** view and speaks in the Butler's persona. However, users navigating the rest of the web app — onboarding GMs on **Campaigns** or **Setup / Providers** with no campaign selected yet, GMs looking for a setting or wanting to check Discord readiness and start a **Voice Session**, or **Campaign Guests** exploring their shared views — have no always-available assistant that understands where they are in the UI, can visibly point to controls, or can guide them through multi-step tasks.

Reusing `PlanningThread` tables for general app guidance would pollute campaign prep transcripts and Campaign Bundles (ADR-0053) with transient UI help, and would fail whenever a GM has not selected a campaign yet.

## Decisions

### 1. Stateless Streaming RPC (`ChatService.AppAssistantExchange`)

We add a server-streaming RPC `AppAssistantExchange(AppAssistantExchangeRequest) returns (stream AppAssistantExchangeResponse)` to `ChatService` in `proto/glyphoxa/management/v1/management.proto`, served by a dedicated package `internal/appassist`:

- **Stateless & ephemeral:** `internal/appassist` never reads or writes `planning_threads` or `planning_messages` tables. Conversation history lives ephemerally in browser `sessionStorage` keyed by user and workspace scope and is sent per request.
- **Input bounds & sanitization (ADR-0069):** Request fields carry explicit `(limit)` Field Caps (`message <= 4000` runes, `history <= 40` items, each item `<= 4000` runes, fitting worst-case JSON under `auth.MaxRequestBytes`). Server-side `SanitizeHistory` strips any role outside `{"user", "assistant"}`, drops empty entries, caps to the newest `20` messages, and bounds total history runes to `16,000`. Each exchange is bounded by `maxRounds = 8` and `exchangeTimeout = 90s`.
- **Stream events:** `AppAssistantExchangeResponse.event` streams:
  - `text_delta` (`string`): incremental prose deltas.
  - `tool_call` (`PlanningToolActivity`): executed tool name and error status.
  - `ui_directive` (`AppAssistantUIDirective`): validated client guidance (`navigate`, `highlight`, `open_ui`).
  - `action_card` (`AppAssistantActionCard`): 1-click user-confirmed action cards (`start_session`, `stop_session`, `switch_campaign`, `navigate`, `open_ui`, `run_table_action`).
  - `done` (`AppAssistantDoneEvent`): final assembled assistant reply text.

### 2. Shared LLM Resolution, Off-Session Metering, and Security Posture

- **Model & billing parity (ADR-0055, ADR-0062, #658):** `appassist.Engine` resolves the Tenant's chat model via `llmbuild.DeploymentDefault.SelectChat(nil, configs)` + `llmbuild.ResolveKeyGated`, enforces `ErrUnpricedOnPlatformKey` for unpriced models on the Platform Key, and meters every exchange through `billing.OffSession` (monthly plan allowance gate, Platform Spend Ceiling, concurrency cap, and Usage Ledger flush on every exit path).
- **CSRF, Rate Limit, and Guest Gate (ADR-0065, ADR-0069):**
  - `AppAssistantExchange` is state-changing (no `NO_SIDE_EFFECTS` option), so `auth.Policy.Stack()` enforces session auth, double-submit CSRF protection, audit logging, and `limits.ClassPaid` rate limiting (with no `MaxTextBytes` DB quota since nothing is persisted).
  - `internal/auth/guest_gate.go` classifies `AppAssistantExchange` as `GuestAny()`, allowing every authenticated Campaign Guest to ask for help within their own Campaign Workspace.
  - The RPC handler (`internal/rpc/chat_app_assistant.go`) marks guest calls with `billing.AsGuest(ctx)` so all guests of a Tenant share at most the guest concurrency slot, and strictly enforces campaign ownership:
    - For a **Campaign Guest**, `campaign_id` (if supplied) must match `guest.CampaignID` (any mismatch returns `CodeNotFound`); the engine receives the server-verified `GuestScope` (`GuestRights` + `HasCharacter`).
    - For a **GM**, `campaign_id` is optional (allowing tenant-wide help on Campaigns, Setup, and Onboarding); when supplied, it is verified via `Store.GetCampaignInTenant`.

### 3. Strictly Role-Scoped Tools & Canonical UI Guide Target Catalog

- **UI Tools (`navigate_ui`, `highlight_ui`, `open_ui`, `propose_action`):** Every screen, view, `data-guide-target` ID, `ui_action`, and `action_card` kind + parameter map is allowlisted and role-checked server-side before emission (and double-checked client-side).
  - `highlight_ui` looks up the canonical `data-guide-target` catalog, pins the target's `screen` and `view` automatically when the target belongs to a specific screen, and rejects targets the caller is not authorized to see.
  - `propose_action` validates every parameter key/value per card kind (tenant-owned UUIDs for `campaign_id`, Discord snowflake format for `voice_channel_id`, allowlisted single-line browser Table Action prefixes for `run_table_action`).
  - Voice Session control safety: the assistant cannot call `StartSession` or `StopSession` directly. It inspects `get_setup_status`, `list_voice_channels`, and `get_session_state`, then emits a `start_session` or `stop_session` confirmation card naming the real campaign and Discord voice channel for explicit GM confirmation.
- **GM Server Tools:**
  - Always available (even with no active campaign): `glyphoxa_help`, `list_campaigns`, `get_setup_status`, `list_voice_channels`.
  - When an owned campaign is active: `find_node`, `search_transcripts`, and non-destructive `glyphoxatools` reads, writes, and live-session controls (`get_campaign`, `list_agents`, `list_characters`, `list_scenes`, `get_session_state`, `list_proposals`, `list_highlights`, `list_voices`, `create_npc`, `update_agent`, `create_character`, `prepare_scene`, `create_node`, `update_node`, `manage_edge`, `update_campaign`, `switch_scene`, `set_agent_mute`, `set_standin`, `set_party_marker`). Destructive `delete_*` tools are never exposed.
- **Campaign Guest Server Tools:**
  - `glyphoxa_help` always; `find_node` only with `wiki.read` (and `gm_private` entries/aspects strictly redacted unless holding `wiki.secrets`); `search_transcripts` only with `transcripts.read`; `list_highlights` only with `highlights.read` (executed with `IsGM: false`, promoted highlights only). Tenant setup, campaign lists, voice channels, GM reads, GM writes, and GM action cards are never registered or emitted.

### 4. Global Bottom-Centered UI Bar & Interactive Spotlight

- Mounted globally inside the authenticated `AppShell` (never on public Landing/Login/Join routes), toggled via `Ctrl+Shift+A` / `⌘⇧A`, with collapsed, expanded upward-sheet, and minimized-pill states.
- Canonical `data-guide-target` attributes on AppShell chrome and screen controls allow `GuideSpotlight` to navigate (when permitted), scroll the element into view, and render a pulsing spotlight + dismissible callout popover across both **Arcane Dark** and **Arcane Light** themes.
- **Voice dictation & browser read-aloud (ADR-0077):** The bar embeds `VoiceMicButton` (`VoiceService.TranscribeAudio`) to insert dictated text at the input's cursor position without auto-submitting (respecting the 4,000-rune cap and cancelling active recording on `Escape` before collapsing the sheet), and finished non-empty assistant replies offer `ReadAloudButton` (`VoiceService.ReadAloud`). Both pass the active Campaign Scope when inside a campaign (enabling Campaign Keyterms and Butler voice resolution, including guest-scoped privacy filtering) and fall back to tenant-level STT / default TTS voice on campaign-less screens such as **Campaigns** and **Setup**.

## Consequences

- Both onboarding GMs (before creating a campaign) and experienced GMs or Campaign Guests get instant, bilingual, context-aware guidance and interactive UI spotlights anywhere in the web app.
- Butler **Planning Threads** remain clean, canonical prep conversations untouched by ephemeral UI navigation or setup troubleshooting.
- All authorization, privacy (`gm_private` redaction), billing allowance, CSRF, and rate-limit invariants are enforced server-side on the same seams as the rest of the management API.
