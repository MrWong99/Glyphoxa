# Tool framework: one internal Tool interface, simple registry, MCP Server as a backing

v2 has a single internal **Tool** interface (name, input JSON schema, handler). Agents, the orchestrator, and Address Detection only ever see this interface; a Tool's *backing* — **built-in** (in-process Go function, lowest latency) or an **MCP Server** (out-of-process, speaks the Model Context Protocol) — is an implementation detail hidden behind it. "MCP" is the adapter for one backing, not the category; the domain term is **Tool**, not "MCP Tool" (see CONTEXT.md).

## What we build now

- The **tool-use loop** (LLM emits `tool_call` → orchestrator executes → feeds result back as a tool-role message → LLM continues). This is the hard, reusable building block; it is identical for 1 tool or 50 and gets the highest QA attention, cassette-tested per ADR-0019.
- A thin **Tool interface** so the loop is generic, not dice-specific. Handler signature carries the grant config (ADR-0029): `Execute(ctx, args, grantConfig)`.
- A **Registry** (`name → Tool`). We *know* more tools are coming, so the registry exists from day one — but registration is kept dumb (a map, no lifecycle ceremony). The registry API must not bake in in-process assumptions, so a future MCP Server registers by enumerating its tools into the *same* registry.

## What we ship in v1.0

Exactly **one** built-in Tool: `dice` (PoC). Further tools are added when their building blocks land (transcript search needs the ADR-0011 pgvector path wired into a Tool; rules lookup needs an SRD corpus; a consolidated `kg_query` waits on the ADR-0008 KG layer). This amends ADR-0009's default grant set to `dice`-only.

## What we deliberately do NOT build

v1's **calibration probes, rolling-window P50/P99 latency metrics, budget tiers, and the dynamic tier selector** are cut entirely. These were bespoke Glyphoxa inventions, not part of any standard tool-use API — not a *failure* of v1, just complexity we have not earned. They are revisited only if a real performance problem appears. Also deferred: the MCP Server adapter itself and its transports (kept in mind in the registry design, not implemented).

**Why:** the expensive-to-retrofit part is the tool-use loop and the interface boundary; everything else (registry richness, tiers, MCP transports) is cheap to add when a consumer exists. Building one internal interface with MCP as an adapter matches what v1 actually did and keeps the hot path (Hot Context <50ms) free of serialization for built-ins.

## Amendment: a proposal-mediated call may end the turn (2026-12-03, #687)

A model that speaks its answer and files a Knowledge Proposal in the same round (prose plus a `remember_knowledge` call) used to get a follow-up generation after the call's result, and often answered a second time in it. The tool loop now lets the model say that the prose was the whole answer.

- **Reserved argument `reply_complete`.** A Loop with `EndOnReplyComplete` set appends an **optional** boolean property `reply_complete` to the declared schema of every granted proposal-mediated Tool (ADR-0052), and one hint sentence to that Tool's description. The schema is byte-spliced: the property goes last inside `properties`, every existing property keeps its order and bytes. Non-proposal Tools and Loops without the flag declare exactly what they declared before (ADR-0021 cassettes unchanged).
- **Optional, not required.** A provider that validates tool arguments would reject a call missing a required argument *after* the round's prose was already spoken; a mid-stream failure is never retried and the canned fallback only speaks when nothing was said (ADR-0044), so the Turn would fail and the proposal be lost. A missing or false mark costs only the old follow-up round.
- **Declared iff honored.** Only a Loop that honors the mark declares it. The planning chat (ADR-0062) builds its own Loop without the flag and is untouched: its schema, its rounds and its logs are what they were.
- **Stripped before the handler.** The loop removes `reply_complete` from the arguments before `Execute`; a handler only ever sees arguments that match its own schema. The mark is turn flow, never authority (ADR-0029).
- **Honor rule.** The Turn ends after executing a round with no follow-up generation only when: the round has non-blank prose; every call in it names a marked proposal-mediated Tool; at least one call says `true` (JSON `true` or the string `"true"`; anything else is "not complete"); and no call returned an error result. **Any non-error result ends the Turn**, including `remember_knowledge`'s "Already noted … no new suggestion was saved" and the pending echo, which the model then never reads. That is harmless: Hot Context carries no tool traffic across Turns. An error result always gets the follow-up, so the model can say the note failed.
- **What never ends by mark.** A round that also calls a read-only Tool (the model asked for a result it has not read), a round over the tool budget whose calls are refused, and the tool-less final-answer round.
- **Provider stop reasons are deliberately not used.** A response holding a tool call stops with `tool_use`/`tool_calls` on every adapter, and the stop reason says why generation stopped, not whether the prose is a complete answer.
- **Opt-in switch.** The voice Engine opts in through `agenttool.WithReplyCompleteMark()`; the binary passes it for every Voice Session only when `GLYPHOXA_REPLY_COMPLETE_MARK` is `1`/`true`/`yes`/`on` (deployment-wide, read once at process start; docs/configuration.md). It ships **off**, for two reasons from the live `llmbench` runs of 2026-12-03 (`merken` + `trubel`, with and without the mark):
  - *Nothing to remove.* `claude-haiku-5-5` (the prod voice model, 3 passes) and `openai/gpt-oss-120b` on Groq (3 + 6 passes) almost never speak and file a proposal in the same round: they file it in a prose-less round and speak afterwards, which the honor rule leaves alone. Across 162 gpt-oss turns per arm the mark ended one Turn early (a correct answer), and the bench counted no unmarked follow-up that spoke again. One mark-off gpt-oss Turn did answer twice (6-pass rerun, `trubel` "give us a short summary"): the round that spoke the summary filed a proposal that failed on an invalid argument, the model retried it in a prose-less round and then spoke the summary again. The mark cannot end such a Turn (an error result always gets the follow-up), and neither the bench's `unmarked_follow_ups` count nor the INFO line below sees it, because a prose-less round sits between the two answers.
  - *Not free on gpt-oss.* Declaring the mark changes the schema and the Tool description on every round. The 3-pass gpt-oss run with the mark had more provider `tool_use_failed` rejections (`malformed.stream_error` 10 vs 1), a higher first-sentence p95 (1421 vs 626 ms) and one Turn that said "notiert" with no proposal filed. A 6-pass rerun did not reproduce the aggregate gap (5 vs 5 rejections, p95 735 vs 677 ms, tools OK 95.4 % vs 97.2 %), but the same `merken` Turn again lost its proposal behind a spoken acknowledgement with the mark (2 of 9 passes with, 0 of 9 without). gpt-oss also sets `reply_complete: true` on most prose-less proposal rounds and then speaks anyway, so its mark does not mean what the description asks.

  So bench a model with the mark (`GX_LLMBENCH_REPLY_MARK=1`; the bench default matches production, off) and without it before turning it on, and compare errors, tools OK, `malformed.stream_error` and whether its `true` marks sit on rounds that actually answered. The case for turning it on is a model that shows the double answer. In production a Voice Session's `RunStream` loop (the Loop's `LogUnmarkedFollowUps`, set only by the voice Engine) logs the double-answer shape the mark can remove at INFO whether or not the mark is on (`mark_declared=false` while it is off): a prose round whose calls were all proposal calls with non-error results and no `true` mark, directly followed by a round that spoke again. It is a candidate, not proof: a filler ("I'll note that.") plus a proposal plus the real answer matches too. It misses a repeat after an errored or prose-less round in between, which the mark could not end either. The planning chat never logs it: there the follow-up round is the persisted answer. The "reply marked complete" line exists only with the mark on.

## Amendment: per-run state, and no proposal after a web result (2026-12-10, ADR-0071)

`tool.Loop` now keeps a small **per-run state** on the context, created by `Run` and `RunStream`. Two rules use it, both introduced with `web_search` (ADR-0071):

- **A per-run cap.** A Tool may claim a bounded number of executions per run; `web_search` claims one. A further call gets a plain result saying so, not an error.
- **The untrusted-content taint.** Once a Tool has returned content from outside the platform (a web result), the run is tainted: a `ProposalMediated` Tool is refused for the rest of the run, and a pseudo tool call recovered from the model's text is no longer promoted to a real call. Web text can therefore not cause a write or a Tool call in the same turn.

The registry stays one catalog for every mode, but it is now **role-filtered** where it is shown or hydrated: a Butler-only Tool (`tool.IsButlerOnly`) is listed for and granted to the Butler alone (ADR-0029 amendment of the same date).

## Amendment: Glyphoxa MCP server over Streamable HTTP (2026-12-21, #731)

In addition to built-in Tools executed inside Glyphoxa's own voice and planning loops, Glyphoxa now exposes a stateless **Model Context Protocol (MCP) server** so external AI assistants and VTT-side tools can query a Campaign's Knowledge Graph, transcripts, recaps, and maps without a bespoke integration per platform.

### Transport & endpoint

- **Streamable HTTP at `/mcp`:** `POST /mcp` speaks JSON-RPC 2.0 (`initialize`, `notifications/initialized` → `202 Accepted`, `ping`, `tools/list`, `tools/call`) with protocol version negotiation (`2025-06-18`, `2025-03-26`, `2024-11-05`). Because the server is stateless and emits no server-initiated SSE streams, `GET /mcp` and `DELETE /mcp` return `405 Method Not Allowed` (`Allow: POST, OPTIONS`).
- **Cookie-free CORS boundary:** `/mcp` is mounted outside `MustGuardMounts` alongside `/api/bridge/v1/...`, with non-credentialed CORS (`Access-Control-Allow-Origin: *`, `Access-Control-Allow-Methods: POST, OPTIONS`, `Access-Control-Allow-Headers: Authorization, Content-Type, Accept, MCP-Protocol-Version, Mcp-Session-Id`). `Access-Control-Allow-Credentials` is **never** emitted, and cookie-authenticated Connect RPC / `/api/v1/...` routes keep their strict same-origin posture.

### Authentication & scope mapping

- **Machine tokens only (reusing #729 / ADR-0016 amendment):** Every request to `/mcp` must present `Authorization: Bearer glx_<random>`, validated against `machine_tokens` via `bridge.AuthenticateRequest`. Browser session cookies (`glyphoxa_session`) are **never** inspected or accepted.
- **Explicit scopes:** `tools/list` advertises only the tools permitted by the token's scopes, and `tools/call` independently enforces the required scope on every invocation (refusing unscoped calls with an `insufficient_scope` tool error and an audited `permission_denied` row):
  - `kg_query` — `kg:read`
  - `list_maps` — `kg:read`
  - `get_map_pins` — `kg:read`
  - `transcript_search` — `kg:read` or `recap:read`
  - `recap` — `recap:read` (off-session metered via `billing.OffSession` and bounded by the daily bridge budget)
  - `remember_knowledge` — `kg:write` (always files a pending `knowledge_proposal` under `surface = 'chat'` per ADR-0052; **never** writes canon directly or bypasses GM review)
  - `set_party_marker` — `map:write` (updates or clears the Campaign's live Voice Session Party Marker by UUID or VTT `external_id`)

### Visibility enforcement

MCP reads and writes honor the exact same `gm` vs `player` privacy boundary as the web app (ADR-0008, ADR-0056, ADR-0066):

- A `player`-visibility token **never** receives `gm_private` KG Nodes, `gm_private` Aspects, Character Player Profiles, `gm_private` Maps, hidden Pins, or Pins anchored to `gm_private` Nodes — enforced in SQL (`SearchPublicNodes` over `fts_public`, `ListPlayerMaps`, `ListPlayerPins`) with defense-in-depth checks in the handler.
- A `player`-visibility token targeting a `gm_private` Map or hidden Pin in `get_map_pins` or `set_party_marker` receives the same `"not found"` error as a non-existent ID.
- Only `gm`-visibility tokens may read `gm_private` entries, aspects, maps, or pins.

### Rate limits & audit trail

- **ADR-0069 rate limiting:** Outer per-IP `GuardIP` wraps `/mcp` (with `mcp.WithCORS` outside `GuardIP` so 429s stay CORS-readable), plus per-token (`ScopeBridgeToken`), per-tenant (`ScopeBridgeTenant`), and daily budget (`ScopeBridgeDaily`) caps on mutations and paid `recap` calls.
- **ADR-0068 audit trail:** Every mutating tool call (`remember_knowledge`, `set_party_marker`) and every scope denial (`permission_denied`, throttled by `ScopeDenial`) writes an `audit_event` row with `source = 'mcp'`, `actor_name = 'mcp:' || token.name`, and identifier-only `targets` (`token_id`, `session_id`, `map_id`, `pin_id`, `proposal_kind`) — never token secrets or prose payloads.

## Amendment: unified self-knowledge, campaign-management, and live-session tools (2026-12-27)

Glyphoxa's self-knowledge, campaign/session read, campaign-management, and live-session control capabilities now share a single domain package (`internal/glyphoxatools/`) that backs both in-process built-in `tool.Tool` registrations (Voice Sessions, Planning Threads, and Planning Calls) and the stateless `POST /mcp` server.

### Tool catalog

- **Self-knowledge:** `glyphoxa_help` (searchable EN/DE reference covering web navigation, slash commands, Table Actions, core workflows, and `/mcp`).
- **Campaign & session reads:** `list_agents`, `list_characters`, `list_scenes`, `get_campaign`, `get_session_state`, `list_proposals` (GM-only), `list_highlights`.
- **Campaign, cast, PC, scene & wiki management:** `list_voices` (read, GM-only), `create_npc`, `update_agent`, `delete_agent`, `set_tool_grant`, `create_character`, `update_character`, `delete_character`, `update_campaign`, `prepare_scene`, `delete_scene`, `create_node`, `update_node`, `delete_node`, `manage_edge`.
- **Live-session controls:** `switch_scene`, `set_agent_mute`, `set_standin`, `set_party_marker`.

The Butler receives the read/help and non-destructive management and live-session tools as default `voice` grants (with existing Butlers backfilled via migration). Every tool binds tenancy and campaign scope strictly from the authenticated caller context; no tool schema accepts `tenant_id` or `campaign_id`.

### Expanded machine-token scopes

Four scopes join the existing `kg:read`, `kg:write`, `map:write`, and `recap:read` set on `machine_tokens.scopes` and `bridge_pairing_codes.scopes`:

- `glyphoxa:read` — self-knowledge (`glyphoxa_help`) and campaign/session reads (with `list_proposals` restricted to `gm` tokens).
- `cast:write` — NPC, Agent, Tool Grant, and Character management (including `list_voices` for GM tokens).
- `campaign:write` — Campaign settings, Scene, and Knowledge Graph management.
- `session:write` — live Voice Session controls (`switch_scene`, `set_agent_mute`, `set_standin`, `set_party_marker`; `map:write` continues to authorize `set_party_marker`).

As before, `tools/list` advertises only tools permitted by the token's scopes, `tools/call` independently enforces scope checks, and mutating calls and denials emit identifier-only `audit_event` rows.

### Authorization, redaction & surface rules

- **Strict `!IsGM` redaction and read-only posture:** Any non-GM caller — an opted-in Character NPC in voice or a `player`-visibility MCP token — is denied all write tools plus `list_voices` and `list_proposals`, and receives redacted read views only: no `gm_private` KG Nodes/Aspects/Maps/Pins, no Scene `gm_note`, no Character `discord_user_id` or Stand-in Consent metadata, no Tool Grant configs, and no Campaign `recap_style` or Highlight thresholds.
- **No destructive deletes in voice:** `delete_agent`, `delete_character`, `delete_scene`, and `delete_node` are excluded from and rejected on the `voice` surface; they remain available only on non-voice surfaces (GM Planning Threads/Calls and scoped GM MCP tokens).
- **Domain guardrails:** The Butler cannot be deleted, muted, or made non-Address-Only; `set_standin` strictly enforces `StandInAllowed()` (Stand-in Consent, ADR-0066); and inline execution of non-destructive direct-write tools on the voice surface is restricted to GM-gated Butler turns (ADR-0030 amendment 2026-12-27).
