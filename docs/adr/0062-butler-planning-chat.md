# Butler planning chat: Connect streaming, persisted threads, per-exchange metering under the allowance gate

The Butler planning chat (#592, third slice of E9) needed ADR-level answers before implementation: the issue captured the shape and four open decisions, plus the transport choice it left to "the ADR". Decided with the operator 2026-08-13; this ADR records them. The surface itself is as #592 proposes: the Campaign's Butler (ADR-0009) reachable as a GM-only chat from the Campaign screen — same persona, same Agent row, chat Tool Grants as separate rows from voice grants (ADR-0029), tool belt `search_transcripts` / `find_node` / `appearances_of` (#591), `propose_knowledge` (ADR-0052), and a `recap` tool reusing #271's generator.

## What this decides

- **Transport: a server-streaming Connect RPC**, not SSE. Chat is a per-request
  response stream, which is exactly what a server-streaming method on the
  existing Connect stack (ADR-0015) models: typed stream frames (token deltas,
  tool-call activity, exchange done), the same auth/interceptor chain as every
  other RPC, no second wire surface. The ADR-0014 SSE relay stays what it is —
  fan-out of session events — and gains no chat traffic.
- **Metering: per-exchange flush, allowance-gated.** Chat happens with no Voice
  Session, so ADR-0045's flush-at-session-end boundary and ADR-0046's live cap
  don't exist here. Each chat exchange builds its own caps-free
  `spend.NewMeter(spend.Caps{}, …)` teed via `observe.TeeUsage` — the ADR-0046
  recap-amendment pattern — and flushes to the Usage Ledger **per exchange**,
  attributed to the Tenant (and thread/campaign) rather than to a Voice
  Session. On platform keys, the ADR-0055 monthly allowance gate
  (month-to-date estimated USD vs `plan.included_usage_usd`) is checked
  **before each exchange starts**; a refused exchange is a clear in-chat
  refusal, not a silent drop. This satisfies #592's "must before public-beta"
  condition from day one. BYOK tenants are metered identically but not
  allowance-gated, matching ADR-0055's platform-key scoping. ADR-0046's
  soft/hard live-cap mechanics remain exclusively the running Voice Session's
  concern (amendment note added there).
- **Threads are persisted, with full data citizenship in v1.** Planning
  threads are new per-Campaign data (thread + message tables), surviving
  reloads and spanning prep sessions — not the ephemeral Recap posture (#271).
  Persistence carries its obligations immediately rather than as documented
  debt: threads join the Campaign Bundle (ADR-0053; a format-version bump with
  the same `omitempty`/range-accept compatibility discipline as v2) and are
  deleted by the campaign deletion sweep from day one. No orphaned prep
  conversations, no export blind spot discovered at restore time.
- **Model selection: a separate chat-scoped slot** *(reshaped by the amendment
  of 2026-11-22 below: a Tenant choice between providers, not one more Provider
  Config entry)*. The voice Butler stays on
  the latency-optimized ADR-0036 default; the Agent's provider config grows a
  second, chat-scoped provider/model selection whose default is chosen for
  quality over latency. The existing Provider Config component/UI is reused —
  one more entry, not a new component. A GM upgrading chat quality can no
  longer accidentally slow down (or re-price) the live voice loop.
- **Prompt context: chat gets its own stable-prefix layout.** The ADR-0059
  *principle* (stable prefix, cache-friendly) carries over; the voice layout
  does not. Stable prefix = Persona + chat-tool instructions; the thread
  history appends after it; there is **no** speaker roster and **no** volatile
  facts/memory/location/directive tail. World knowledge arrives through the
  tool calls (`search_transcripts`, `find_node`, `appearances_of`) instead of
  pushed prompt blocks — that is the point of the tool belt, and it keeps the
  prefix stable for provider-side prompt caching without per-message forks.
- **GM-only v1** (as proposed in #592): the chat endpoint requires the gm
  Member Role — the matcher-side GM gate's web equivalent.

## Considered and rejected

- **SSE for the chat stream** — familiar plumbing from the Session screen, but
  it is designed there for event fan-out; chat would add a second, untyped
  wire surface where a typed Connect stream already exists end-to-end.
- **Idle-timeout flush boundary** — a chat-session analogue of the Voice
  Session boundary; fewer ledger rows, but in-memory usage is lost on crash
  and the allowance gate lags actual spend within a thread. Per-exchange is
  crash-safe and needs no idle-timer machinery.
- **Meter only, defer gating (pure recap posture)** — least work now, but
  #592 itself makes the allowance gate a precondition for public-beta tenants;
  deferring it turns a decided requirement into a blocking follow-up.
- **Ephemeral threads (Recap posture)** — smaller v1 with no export/deletion
  implications, but prep is exactly the workflow where losing yesterday's
  thread hurts; chosen posture is persist-and-own-the-obligations.
- **Sweep-yes-export-later for thread data** — a known export blind spot of
  the kind the ADR-0053 v2 amendment exists to prevent ("a silent omission in
  a backup is discovered only when someone restores").
- **Reusing the voice Provider Config as-is** — zero new schema, but chat
  inherits the latency-optimized model and any chat-motivated change also
  changes the live voice loop.
- **Reusing the Hot Context layout wholesale** — the volatile tail would fork
  the cached prefix on every message and push content the chat tools already
  retrieve on demand.

## Relationship to other ADRs

- **ADR-0009 / 0028 / 0029** — the Butler is the agent; chat tools go through
  the existing tool framework; chat Tool Grants are separate least-privilege
  rows beside the voice grants.
- **ADR-0045 / 0046** — usage capture points reused; the per-exchange
  caps-free meter follows ADR-0046's recap amendment pattern, and a note there
  records chat as the second off-session consumer. Live cap mechanics stay
  Voice-Session-only.
- **ADR-0054 / 0055** — the Usage Ledger stays attribution-only; the ADR-0055
  allowance gate is the gating mechanism and gains the chat exchange as a
  gated surface on platform keys.
- **ADR-0014 / 0015** — chat streams over Connect end-to-end; the SSE relay is
  unchanged.
- **ADR-0036** — the voice default is untouched; the chat slot is a separate
  selection recorded here.
- **ADR-0059** — its stable-prefix rationale applies; its voice layout
  (roster, volatile tail) deliberately does not carry over.
- **ADR-0052** — `propose_knowledge` writes stay Knowledge Proposals under GM
  approval; chat adds no direct KG write path.
- **ADR-0053** — planning threads join the bundle via a format-version bump;
  the format amendment lands there with the implementation slice, under the
  v2 compatibility discipline.
- **#591 / #271** — the campaign search API is the tool belt's dependency;
  the recap generator is reused as a chat tool.

## Amendment: the chat model is a tenant choice between providers (2026-11-22)

This replaces the "one more Provider Config entry" reading of the *Model
selection* bullet above. That bullet was built as a second Groq key slot, and
the slot turned out wrong in four ways: the Configuration screen described it
from the Groq key while the engine actually answered with whatever voice ran
(in production: "Planning chat (Groq) / openai/gpt-oss-120b / Included" over a
chat running Claude Haiku); a Tenant on the Platform Keys could not pick a chat
model at all (a model with no stored key was refused); a BYOK Tenant had to
paste the same Groq key a second time; and nothing led back to "same as voice".

### What this decides

- **The Planning chat model is one Tenant-level choice: a provider and a
  model.** It is stored as the Tenant's single `chat_llm` Provider Config. No
  row means "same as voice". It is a choice, not a credential slot: it leaves
  the credential list of the Configuration read and gets its own save, delete
  and read (ADR-0039 amendment of the same date).
- **Resolution order**, one pure function (`llmbuild.DeploymentDefault.SelectChat`)
  shared by the chat engine, the Configuration read and the chat model catalog,
  so the screen cannot name a model the engine does not run:
  1. the Butler-bound row (`agents.chat_llm_provider_config_id`) — reserved,
     nothing writes it;
  2. the Tenant's chat choice;
  3. the Tenant's voice `llm` row — "same as voice", the model and key a Voice
     Session runs;
  4. the deployment default (ADR-0036).
- **Key ladder of a chat choice:** a key saved for the chat alone, else the
  Tenant's own key in that provider's LLM slot, else the Platform Key behind
  the entitlement (ADR-0054/0055). **There is no fallback to another
  provider.** With no key on any rung the exchange is refused
  (`ErrNoPlatformKeyEntitlement`, the existing in-chat "no key" notice) and the
  screen says the chat needs a key. A chat-only key is stored on the chat row
  and never becomes the Tenant's voice LLM.
- **Providers offered:** Groq and Anthropic. Gemini is reachable for chat only
  through "same as voice" or the deployment default.
- **Defaults and tuning.** A chat choice that names no model runs the
  provider's *chat* default: `claude-sonnet-5-5` on Anthropic, the voice
  default on Groq. On Anthropic the chat thinks under its own policy —
  adaptive thinking at effort `medium` on every model family that accepts it,
  nothing on `claude-haiku-4-5` — and a reply is capped at 16000 tokens,
  because thinking tokens count against `max_tokens`; other providers keep
  4096. Quality over latency: this is prep, not a spoken turn. The prompt-cache
  gate and the thinking display are unchanged.
- **Priced models only on the Platform Key** (ADR-0036 rule): a chat choice
  that would run on the Platform Key may store no model or a priced one. The
  engine checks the same rule again on every exchange, because a keyless
  choice borrows the Tenant's key in that provider's LLM slot dynamically: if
  that key is gone, an unpriced model is refused rather than metered at the
  flat fallback rate. The ADR-0055 allowance gate before each exchange stays
  the only spend gate.
- **The recap tool keeps the voice LLM.** A recap requested inside a chat
  exchange runs through the shared recap engine on the Tenant's voice model;
  it is metered into the same exchange.

### Considered and rejected

- **A model picker per thread or per Campaign.** Per thread needs
  `planning_thread` columns and a Campaign Bundle format bump (ADR-0053). Per
  Campaign cannot be expressed by pointing the Butler binding at shared rows,
  because the model lives on the row. The Butler rung stays reserved for it.
- **A second chat slot per provider with newest-wins**, the voice pattern: it
  reproduces "saving a key switches the model" and "no way back" (#712 items 1
  and 2) and doubles key pasting.
- **A deployment-level chat default env.** A follow-up if an operator wants
  every Tenant's chat on one model by default.

### Consequences

- No migration. At most one `chat_llm` row per Tenant is kept by the single
  writer (it removes the other providers' rows in the same transaction), not
  by a database constraint: two concurrent saves can leave two rows, readers
  take the newest and the next save removes the other.
- A model-only save never re-writes a stored key (the credential columns are
  not part of that update), which closes the #712 item 3 shape for chat.
- A Tenant that put its chat on a Platform-Key provider and later moves to a
  BYOK plan gets the "no key" refusal in chat and on the screen. It does not
  fall back to its voice provider. This is deliberate and visible.
- `effective_chat_llm` is Tenant-scoped and ignores the Butler rung. Whoever
  gives that rung a writer must make the read Campaign-scoped.

## Amendment: the reply outlives the view, Stop keeps the partial, a retry reuses the turn (2026-11-26)

The first web slice tied an exchange to the Planning panel's lifetime: leaving
the view aborted the stream (so no paid reply streamed to nobody), the server
threw away whatever had streamed, and a retry after a failure appended the
GM's message a second time. In use that read as lost work: a GM who glanced at
the World wiki mid-reply came back to nothing, Stop did not exist, and "try
again" left two copies of the question in the thread. Decided for the planning
chat UX pass; no wire change.

### What this decides

- **An exchange belongs to the campaign, not to the view.** The web client
  holds the in-flight exchange outside the panel (one module-level store keyed
  by campaign and thread), so switching views keeps it streaming and the panel
  picks it up again when it returns. Two things end it early: **Stop**, and a
  **change of Active Campaign** (a reply streaming into a campaign the GM has
  left is stopped). Closing the tab ends it as before. One exchange runs at a
  time per campaign; the composer stays editable meanwhile and only sending
  waits. Sending also waits after an exchange ends until its thread has been
  read back (after a Stop, the server writes the partial a moment after the
  browser's abort, and the wait ends early once the partial is read back), so
  the next message is lined up against the rows the server has rather than a
  stale copy. The server does not serialise exchanges per thread; this wait
  is what keeps a follow-up from overtaking a late partial. This replaces the
  abort-on-leave posture.
- **Stop keeps what streamed.** When the client goes away mid-exchange (the
  request context is cancelled, or a send into the stream fails), the engine
  persists the text that had already reached the client as the assistant turn,
  written on a context the cancel does not reach (`context.WithoutCancel`,
  bounded). It returns `planchat.ErrStopped`; the RPC layer answers
  `CodeCanceled` and logs it as information, not as a failed exchange. The RPC
  layer also fails a text send once the request is cancelled, so the tool loop
  stops spending at the next delta instead of writing into a buffer nobody
  reads. Nothing streamed, nothing kept: the user turn stays as it is.
- **Only Stop keeps a partial.** A provider failure or the exchange timeout
  keeps nothing; the user turn is left without a reply, so a retry re-runs it
  rather than continuing from a broken answer. The client shows the partial
  marked incomplete until the GM moves on.
- **A retry reuses the dangling turn.** When a thread ends in a user turn that
  never got a reply and the new message is the same text (after trimming), the
  engine reuses that row instead of appending a duplicate, and the model sees
  the question once. Any other text after a dangling turn is a new turn, and
  the same question asked again after it *was* answered is a new turn too.

### Considered and rejected

- **Keep aborting on leave, and re-send on return.** Pays twice for one
  answer and still loses the first reply.
- **Persist every partial, provider failures included.** A broken reply would
  then be history the next exchange builds on, and "Try again" would have to
  delete it first — an RPC this pass does not have.
- **A `retry_of` field on `PlanningExchangeRequest`.** Explicit, but a wire
  change for a case the server can recognise from the thread itself.

### Consequences

- The usage a stopped exchange spent before the provider reported its token
  counts is not in the Usage Ledger: providers report usage at the end of a
  completion, and a stopped completion never reaches it. This was already true
  of the abort-on-leave posture; Stop makes it a GM-visible action. Estimating
  the unreported tail is a follow-up for the metering seam, not the chat.
- A persisted partial is an ordinary assistant message on the wire (no
  "incomplete" field); the client marks it as stopped for the rest of the page
  session only.
- The streamed text the client saw can differ from what a completed exchange
  persists when the model spoke in a tool-calling round ("Let me check."),
  because the completed reply is the final round's text. A stopped partial is
  what the GM saw, rounds included.

## Amendment: the belt prepares Scenes (2026-12-11, ADR-0072)

Two tools join the chat belt ([ADR-0072](0072-scenes.md)): `list_scenes` reads the Campaign's Scenes and its NPC cast, and `prepare_scene` creates a Scene or replaces the one of the same name. Migration 00068 grants both on the chat surface to every Butler, existing and new. `prepare_scene` writes directly, not through a review queue, so the RPC layer leaves both tools out of every Campaign Guest's exchange (`planchat.WithoutScenes`), whatever rights the guest holds.

## Amendment: a Planning Call answers a thread by voice (2026-12-19, ADR-0074)

A Planning Call ([ADR-0074](0074-planning-call.md)) runs an exchange from speech. `Engine.VoiceExchange` is the exchange body of the typed chat, with the chat Tool Grants, the allowance gate, the persistence and the ledger flush unchanged; a spoken-style addendum is appended after the chat instructions, so the typed chat's stable prefix stays byte-identical. Its model is a third Tenant choice, the **Planning Voice Model** (`planning_voice_llm`), which with no choice is the Planning chat model resolved above. While a call runs on a thread, `PlanningExchange` on that thread and `DeletePlanningThread` are refused (`planning_call_live`). The call's greeting is never stored. A voice exchange that is cancelled before the provider reported usage records an estimate of its input tokens: the unreported tail the 2026-11-26 amendment left open is closed for voice, and a stopped typed exchange is still unmetered. The call's three RPCs are GM-only; `planning.use` does not cover them.

## Amendment: a thread can carry the open-call mark (2026-12-19, #800, ADR-0074)

A Planning Thread gains one column, `open_call_speech` (migration 00070). An exchange of a Planning Call that is open to everyone in the voice channel sets it before it stores the user turn, and fails with nothing stored when it cannot ([ADR-0074](0074-planning-call.md), section 6). The mark is permanent, and no typed exchange sets or clears it. The thread reads return it (`PlanningThread.open_call_speech`), the web shows it as a badge, and the Campaign Bundle exports a marked thread only together with the History (ADR-0053, format v6). A voice exchange that runs without the Scene tools also gains one line in its spoken-style addendum; the typed chat's prompt stays byte-identical, also for a Campaign Guest's exchange without those tools.

## Amendment: Gemini as a Planning Chat and Planning Voice provider (2026-12-20)

Gemini joins `llmbuild.ChatProviders` (`[gemini, groq, anthropic]`) for both the Planning Chat (`gemini-4-hydrogen` default, `reasoning_effort="medium"`, 16k output-token headroom for thinking tokens) and the Planning Voice Model (`gemini-3.5-flash-lite` default, `reasoning_effort="low"`), with live model catalog support in `VoiceServer.ListModels`.

## Amendment: planning-chat Knowledge Proposals are surface-isolated from voice echoes (2026-12-21, #646)

Because the planning chat Butler and the live Voice Session Butler share one `agents` row, scoping `remember_knowledge` write-time dedup echoes by `authoring_agent_id` alone allowed a pending proposal filed in the GM-only planning chat to be echoed into the voice Butler's tool result — violating the invariant that nothing from the GM-only chat reaches players. `planchat.Engine` now stamps the exchange's proposal surface onto the tool context (`knowledge.WithProposalSurface`): `chat` for typed planning chat and GM-only Planning Calls, and `open_planning_call` for Open Planning Calls ([ADR-0052](0052-kg-write-proposals.md), [ADR-0074](0074-planning-call.md), migration 00073). `knowledge.Adapter.ExistingKnowledge` echoes `OwnPending` only when the row's surface matches the caller's surface, so `chat` proposals are never echoed into live Voice Sessions or Open Planning Calls while silent cross-surface deduplication remains active.

## Amendment: full GM campaign management belt, planning web search, and thread-wide copy (2026-12-26)

To let the GM configure non-critical campaign resources end-to-end from a Planning Thread or GM-only Planning Call without switching back and forth to manual forms, `planchat.Engine` expands its tool belt dynamically (without requiring a new DB grant migration, preserving Campaign Bundle portability):

- **GM-only direct management tools** (enabled when `ManagementStore` is wired — auto-detected from `*storage.Store` — and withheld via `planchat.WithoutManagement` / `planchat.WithoutScenes` for all Campaign Guests and for non-GM turns in Open Planning Calls):
  - Cast & Agents: `list_agents`, `list_voices` (via Tenant-scoped TTS `VoiceLister`), `create_npc` (creates a Character NPC + linked NPC Wiki Node + voice + optional initial voice Tool Grants), `update_agent` (NPCs and Butler, preserving Butler invariants), `delete_agent` (Character NPCs only), and `set_tool_grant`.
  - Scenes: `delete_scene` alongside `list_scenes` and `prepare_scene`.
  - Campaign settings: `get_campaign`, `update_campaign` (name, system, language, recap style, highlight thresholds — deliberately excluding archiving/deletion, recording consent `tape_armed`, provider credentials, spend caps, Discord guild links, and guest access).
  - Knowledge Graph (World Wiki): `create_node`, `update_node` (preserving Player Profile bodies on Character-linked entries), `delete_node` (releasing portrait blobs when a `BlobDeleter` is wired), and `manage_edge`, alongside `propose_knowledge` for tentative suggestions.
  - Player Characters: `list_characters`, `create_character`, `update_character` (never altering `standin_consent`), and `delete_character` (with speaker-cache invalidation).
- **Web search in planning**: `web_search` is wired via `planchat.WithWebSearch` using off-session `websearch.Scope` (keyed by Tenant + thread ID) and the exchange's off-session metering recorder, up to 3 searches per turn. On GM-only non-open exchanges, `tool.Loop.AllowWritesAfterUntrusted` permits research-and-configure workflows in a single turn while keeping web text sanitised/quoted as untrusted and pseudo-XML tool-call promotion strictly disabled.
- **Default round cap**: Raised to 15 rounds per exchange (`defaultChatMaxRounds`) so multi-step prep flows (research → list voices → create NPC → prepare scene) complete cleanly.
- **UI**: `PlanningPanel` adds a thread-level **Copy all** button exporting the entire thread (including older paginated pages) as Markdown, renders friendly EN/DE labels for all new tool chips, and automatically invalidates affected TanStack Query campaign caches when the Butler runs write tools.
