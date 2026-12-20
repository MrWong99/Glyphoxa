# MVP UI ↔ backend: single-operator self-host web tier

The MVP UI ships as a Claude Design handoff — three screens (Configuration, Campaign, Session) over a hardcoded shell — but the backend it talks to does not exist yet. `proto/` holds only `.gitkeep`; `buf.gen.yaml` carries the `protocolbuffers/go` + `grpc/go` plugins but **no** connect-go / protoc-gen-es / protoc-gen-connect-es; there is no `web/` SPA; and `cmd/glyphoxa` runs only the `voice` node plus `migrate`/`seed` — the `all`/`web` Mode and any `/api/v1` server are the deferred "task #6". What *does* exist is the in-process voice pipeline (orchestrator, Groq/ElevenLabs adapters, the `voiceevent` taxonomy + Bus), the AES-GCM `crypto.Cipher` (`Seal`/`Open`/`Last4`), and most of the schema (`tenant`/`campaign`/`agents`/`provider_config`/`transcript_chunk`). This ADR records the decisions that scope the **first integration increment**: the smallest web tier that makes the three designed screens drive the real voice pipeline, framed as the design is — single-operator self-host — without contradicting the multi-tenant ADRs it will later grow into.

## What this decides

- **Single-tenant fast-path auth, ADR-0016-shaped.** Discord OAuth + an opaque `glyphoxa_session` cookie (HttpOnly, Secure, SameSite=Lax) gate the app; one Tenant is auto-seeded and bound to the first operator. The `X-Tenant-Id` interceptor and `/t/:slug` route prefix are kept as **thin pass-throughs** so the multi-tenant surface fills in later without a rewrite. Deferred: `tenant_members` roles, the tenant switcher, `onboarding/create-tenant`, and the `api_keys` human-login field (ADR-0016 already drops the latter from the human page). The design has no login screen and hardcodes the user; this builds exactly the gate a self-host operator needs and nothing the screens don't show.

- **Hybrid credential source; DB-as-source is the end-state.** "Start session" uses the decrypted `provider_config` key when a real one is saved — discriminated by `credentials_last4 != "env"`, the placeholder the `seed` writes — and falls back to the adapter's ENV key otherwise. The serve path builds a `crypto.Cipher` from `$GLYPHOXA_SECRET`, keeps the `LoadAgent`-joined configs (the read half already exists), `Open`s the ciphertext, and injects per-Component keys into `buildConversation`, replacing today's hardcoded `groq.New("")` / `stteleven.New("")` / `ttseleven.New("")` (`wirenpc.go:438/580/595/608`). ENV stays the `-hardcoded` dev/CI path, untouched. Saving a key in Configuration becomes authoritative the moment it lands; DB-as-sole-source is the stated end-state.

- **Anonymous human lane in the transcript; per-participant attribution stays deferred.** NPC and Butler lines are named — we own that output and it carries `AddressTarget.Name` (ADR-0024). All human speech shares one "Player / DM" lane, because raw `STTFinal` carries no speaker and per-participant VAD is deferred (ADR-0019). Lines coalesce per turn (`TurnEnded`), matching the history commit and the mock's finished-line shape. The `kind ∈ {gm, player, npc, butler}` taxonomy the mock renders is derived in the relay. Named human speakers land later behind a `SpeakerID` on `STTFinal` — an additive field, not a relay rewrite.

- **`all` Mode drives sessions in-process; the control RPC is defined, not looped through.** The web handler starts/stops the voice loop via a direct in-process `SessionManager` that holds the loop's cancel func — no loopback RPC, no multi-replica backplane. The `voice.v1 VoiceControlService` proto (`claim_session` / `release_session` / `push_event`) is authored now so the split-Mode path and the SSE relay share one set of event names, but its gRPC transport is deferred until a deploy slice needs more than one replica. Honors ADR-0005 (no audio across process boundaries) and ADR-0014 (the Bus is dual-impl: in-proc channels for `all` Mode, gRPC for split).

- **Health and connection badges render instantly, upgrade async.** The Configuration "Healthy / Key needed" badge and the bot-connected tag render immediately from presence of a `provider_config` row / a saved token, then an async test-call (ElevenLabs `/v1/voices` is already wired; a Groq ping) and a real Discord gateway login upgrade or downgrade the badge and resolve the live bot tag (`Glyphoxa#4823` in the mock). No live call blocks page load.

- **MVP provider matrix = Groq (LLM) + ElevenLabs (STT + TTS) only.** Matches the design's "more providers soon" and the only adapters built. The Configuration voice dropdown is live data from ElevenLabs `ListVoices` (already implemented); ~~Groq exposes no list-models call, so its model select is a static allowlist~~ (superseded — see the 2026-07-06 amendment: the claim was factually wrong). Preview-voice wraps the existing `Synthesize`. OpenAI TTS (ADR-0023) and Gemini (ADR-0035) stay out of this increment.

## Amendment: live Groq model catalog + free-text model entry (2026-07-06, #227)

The premise "Groq exposes no list-models call" was factually wrong: Groq's
OpenAI-compatible surface serves `GET /models` (the health check's
`livePingGroq` was already calling it). The static allowlist it justified went
stale — deprecated ids lingered, new models never appeared — and the hardcoded
`groq.Models` var is deleted.

Decided instead:

- **Live catalog.** `ListModels` fetches the catalog through the tenant's
  decrypted key (the same hybrid credential policy as the health check),
  unfiltered, with `groq.DefaultModel` pinned first. A fetch failure degrades
  to just the default and never errors: the Configuration screen must stay
  usable without a catalog.
- **Free-text model entry.** The Configuration model control is a combobox
  that accepts any typed model id, catalog-listed or not — curation is exactly
  the staleness this amendment removes. A typed model saves via a model-only
  `SaveProviderConfig` (empty secret + existing rows), which re-upserts the
  sealed key verbatim; the secret stays write-only (ADR-0004).
- **End-to-end threading.** `provider_config.model` now reaches the engine:
  Agent-bound LLM config first, tenant-level row as fallback, empty meaning
  "adapter default" (resolved in the openaicompat adapter, never duplicated
  upstream).

## Why

The decisions are one realization seen from several sides: **the MVP UI is one self-host operator's console, so the cheapest correct increment is a single-operator gate over the single-binary pipeline that already exists.** Every choice keeps the multi-tenant / SaaS ADRs *reachable* rather than *contradicted* — the tenant interceptor is a pass-through, not absent; the credential source is a hybrid that names DB-as-source as the destination; the anonymous lane is an additive `SpeakerID` away from named humans; the in-proc `SessionManager` sits behind the same proto the split path will dial.

The credential hybrid is the load-bearing integration: without it, the Configuration screen's whole save/mask/Replace flow is theatre, because the voice loop reads ENV. Keying the fork on the `last4 == "env"` placeholder the seed already writes means the UI becomes authoritative with zero migration and dev/CI keep working. The anonymous human lane ships the live transcript *now* against the one thing STT cannot yet give us, instead of blocking the Session screen on the deferred attribution work. And driving sessions in-process avoids building a backplane the self-host shape will not exercise, while writing the control proto keeps the event-name contract identical across `all` and split Modes.

The whole increment is built **test-first, slice by slice** (ADR-0019): each vertical slice lands with the tests that prove it before the next stacks on it.

## Considered options

- **Full multi-tenant ADR-0016/0018 now** — rejected for this increment: builds `tenant_members` / onboarding / switcher UI the three MVP screens do not render. Deferred behind the thin `X-Tenant-Id` / `/t/:slug` pass-throughs, not dropped.
- **No auth at all** — rejected: taking the missing login literally leaves every RPC open and forces an auth retrofit before any shared use. The single-operator Discord-OAuth gate is small and ADR-0016-shaped.
- **DB-only credentials from day one** — rejected as the *transition*: forces every local/CI run through a seeded encrypted key. Adopted as the stated *end-state* once the UI is the only writer.
- **Keep ENV authoritative** — rejected: saving a key in Configuration would have no effect on a session, contradicting the UI's intent.
- **Attribute human speakers by Discord SSRC now** — deferred: pulls speaker attribution ahead of ADR-0019's per-participant VAD. The anonymous lane ships the transcript; the named-human path slots in behind an additive `SpeakerID`.
- **Loop `all` Mode through `VoiceControlService`** — deferred: loopback RPC overhead plus a multi-replica backplane the self-host shape does not need. The proto is written so the split path is cheap to add.

## Relationship to other ADRs

- **ADR-0002 / 0003 / 0016 / 0018 (tenancy & auth)** — this narrows their multi-tenant surface to a single-operator fast-path for the increment; the `X-Tenant-Id` interceptor and `/t/:slug` stay as pass-throughs so they fill in without a rewrite. Discord-only OAuth and server-side sessions are honored; the human-login `api_keys` field stays dropped (ADR-0016).
- **ADR-0004 (BYOK matrix)** — the hybrid credential source consumes the encrypted `provider_config` this defines; `crypto.Seal`/`Open`/`Last4` already exist.
- **ADR-0005 / 0034 (single-binary Modes, deployment)** — adds the `all`/`web` Mode the deployment ADRs assume; the in-proc `SessionManager` respects "no audio across process boundaries."
- **ADR-0009 (single Agent table / auto-Butler)** — CampaignService CRUD persists the polymorphic `agents`; the one-Butler trigger (`00002_auto_butler.sql`) stays the invariant. Two additive columns (`title`, speaker-color slot) back the editor.
- **ADR-0011 (transcript chunks)** — the last-session summary and reconnect replay read persisted transcript; whether the per-line Session view needs a finer `transcript_line` table than the 3–6-utterance chunk grain is settled in the implementing slice.
- **ADR-0013 / 0015 / 0017 / 0018 (web stack)** — this is the first build of the Vite + React SPA, the Connect end-to-end surface, and the codegen toolchain those ADRs decided but that `buf.gen.yaml` and `web/` do not yet contain.
- **ADR-0014 / 0020 (SSE + event taxonomy)** — the SSE relay is the unbuilt Hop-B; `voiceevent` already produces the dot-namespaced names it forwards.
- **ADR-0019 (orchestrator-first TDD; deferred per-participant VAD)** — the increment is built test-first, and the anonymous human lane is the visible consequence of that deferral.
- **ADR-0024 (Address Detection)** — supplies `AddressTarget.Name`, the only reliable speaker attribution the transcript has in this increment.

## Amendment: the anonymous human lane ends (2026-07-07, #275)

The `SpeakerID` seam this ADR anticipated is now specified: **ADR-0050** decides N-lane per-speaker segmentation and adds `SpeakerID` to `STTPartial`/`STTFinal`/`VADSpeechStart`/`BargeDetected`. Speaker-to-Character rendering policy is decided on #281 (persist-time snapshots; guild-display-name fallback).

## Amendment: voice.v1 VoiceControlService claim superseded (2026-07-19, #485)

The claim above that "the `voice.v1 VoiceControlService` proto (`claim_session`
/ `release_session` / `push_event`) is authored now" was stale: `proto/`
contains only `management.proto`, and no such service was ever authored.
**ADR-0057** decides the split-Mode session-assignment mechanism instead — a
Postgres `voice_session_intents` claim plane (`FOR UPDATE SKIP LOCKED` plus
heartbeat, poll-only), not a gRPC control service. The same correction applies
to the "Considered options" bullet "Loop `all` Mode through
`VoiceControlService` … The proto is written so the split path is cheap to
add" — no such proto was written; the split path's cheapness now rests on the
claim plane and the per-tenant client registry, not a pre-authored control
proto. `all` Mode's in-process `SessionManager` direct-call path, described
elsewhere in this ADR, is unaffected.

## Amendment: presence reads are per-tenant, not single-operator latest (2026-07-19, #489)

This ADR framed the standing Discord presence as single-operator and read its config with the tenant-unscoped "latest" `deployment_config` row (`storage.GetLatestDeploymentConfig`). Under the multi-tenant tier that read is the presence-hijack vector, so it is DELETED: the presence is now a per-token client registry that reads the **tenant-scoped** `deployment_config` everywhere (see ADR-0010's #489 amendment). `ListDeploymentConfigs` seeds one standing client per distinct Bot token at boot. The Configuration "bot-connected" tag this ADR described is now a per-Tenant integration state (`ok`/`waiting`/`failed`) surfaced on the read.

## Amendment: the boot seed runs in the background (2026-11-20, #642)

The standing-client seed no longer runs before the web listener binds (or before a voice worker's claim loop starts). It opens one Discord gateway per Bot token, and disgo retries an unreachable Discord for as long as it may, so a synchronous seed kept `/readyz` down for the whole outage. The presence registry's reconcile loop now seeds at once on its own goroutine, and the ensure gate honours the caller's ctx, so a Voice Session start that ensures its Tenant on demand gives up on its own deadline instead of queuing behind another Tenant's open.

Each gateway open is bounded at the IDENTIFY pacer's single hold plus a minute (4 minutes), so an open that has to wait its turn in the pacer can outwait it; each Tenant's ensure in the reconcile gets a minute more. An open that times out counts toward the per-token rebuild pacing like any other failure, and the pacer refunds a reservation whose wait was abandoned (no IDENTIFY was sent) — and, since #686, one whose gateway dial failed, which is then not counted in the IDENTIFY metric either. Both are needed: the first draft of this change exempted timed-out opens from pacing and capped them at 60s while the pacer kept abandoned reservations, so every reconcile pass re-queued in the pacer faster than it refills and the hold grew without end — after a 35-second outage no open ever reached Discord again. Refunding alone would be unsafe too: unpaced retries would then run at the pacer's ceiling indefinitely.

The per-Tenant integration state gains `reconnecting` (a token is resolved but its client is down and being re-opened) next to `ok`/`waiting`/`failed`, and a token Discord refuses at its very first open reads `failed`. The Configuration screen shows `reconnecting` as a warning and never shows a state it does not know as connected.

## Amendment: Anthropic joins the provider matrix; Configuration shows the LLM in effect (2026-11-22, #702)

"MVP provider matrix = Groq (LLM) + ElevenLabs (STT + TTS) only" above no
longer holds for the LLM: the matrix is **Groq or Anthropic** (ADR-0004,
amendment 2026-11-22). Three things on the management surface follow.

- **The hybrid credential source ends in the deployment default.** The
  Tenant's row, else — where this ADR said "the adapter's ENV key", meaning
  Groq's — the **deployment default** provider's env key (ADR-0036, amendment
  2026-11-22). The `credentials_last4 == "env"` discriminator is unchanged, and
  is now also what a Tenant's keyless choice of a platform-provided slot stores.
- **The screen says which LLM is in effect.** `ListProviderConfigs` returns
  `effective_llm` — provider, concrete model, and whether it is the Tenant's own
  row or the platform default — computed by the same resolution a Voice Session
  start uses (the Tenant's newest `llm` row through
  `llmbuild.DeploymentDefault.Select`; Agent-bound LLM rows, which would have
  outranked it, are retired — ADR-0036, amendment 2026-11-22), and marks the
  matching slot `in_effect`. Without it two LLM rows
  cannot tell a Tenant which one its sessions run.
- **Health is the effective provider's.** `GetProviderHealth` reports exactly
  one LLM entry, named after and probed with the key of the provider in effect.
  Every entry carries its `component` (`llm`, `tts`, `image`, `discord`), and
  the screen matches rows by it: a provider name is not unique (Gemini as the
  default LLM and as the image slot are two entries with two keys), and a probe
  that times out before the Tenant's row is read can only name the deployment
  default.
  The earlier behaviour — always "a Groq ping" — showed an Anthropic-backed
  Tenant the health of a provider its sessions never call. The 2026-07-06
  amendment's live catalog likewise becomes per-provider: `ListModels` serves
  Groq and Anthropic, each with its own slot's key.

## Amendment: the planning chat model on the management surface (2026-11-22)

ADR-0062 (amendment of the same date) makes the Planning chat model a Tenant
choice. On this surface:

- **`ListProviderConfigs` returns `effective_chat_llm`:** the provider and the
  concrete model the chat answers with, which rung decided it (the chat
  choice, the voice LLM, or the deployment default), whose key it runs on
  (a chat-only key, the Tenant's key for that provider, the Platform Key, or
  none), and for every provider the chat can be put on the key it would run
  on. It is computed by the same `SelectChat` the chat engine runs.
- **The `chat_llm` entry is gone from `credentials`.** One source of truth; a
  script that read that entry must read `effective_chat_llm` instead. The web
  console ships inside the binary, so server and screen change together.
- **`SaveProviderConfig` with slot `chat`** stores the choice (provider `groq`
  or `anthropic`, an optional model, an optional chat-only key);
  **`DeleteProviderConfig`** with slot `chat` removes it.
- **`ListModels` takes a slot.** `chat` lists with the key of the chat key
  ladder, pins the provider's chat default first, and on the Platform Key
  lists priced models only.
- **`GetProviderHealth` has no chat entry.** Its one LLM entry is the voice
  LLM. A health probe of the chat choice is a follow-up; until then the card
  states which key the chat runs on, which a probe would not change.

## Amendment: the Player Character surface — own-character RPCs, stand-in controls, Line Kind `standin` (2026-11-28, #527)

ADR-0066 adds ten procedures to the management surface, all additive:

- **Own-character, guest-reachable, no id on the wire** (`CampaignService`): `GetMyCharacter`, `UpdateMyCharacter`, `SetMyStandInConsent`, `DeleteMyJournalEntry`. The Character is resolved server-side from the caller's Discord User ID in the Campaign the request acts in (ADR-0065 amendment).
- **GM-only** (`CampaignService`): `SetCharacterStandIn` (voice, and consent where the GM may give it), `SetCharacterProfile` (on someone's behalf, or clear), `SetCharacterNode` (link or create the wiki entry), `ListCharacterJournal`, `DeleteCharacterJournalEntry`.
- **GM-only, live** (`SessionService`): `SetStandIn`, the web twin of `/standin`. Its refusals carry the `Glyphoxa-Error-Reason` header (`standin_no_consent`, `standin_voiceless`, `standin_no_entry`, `standin_name_collision`, `standin_notice_failed`, `no_active_session`); a relay that could not be confirmed is `Unavailable`, the mute handler's mapping.

Existing messages grow: `Character` gains `node_id`, the stand-in fields, `player_has_account`, `standin_allowed` and `is_own`; `Node` gains `character_id`; `KnowledgeProposal` gains `journal_character_name`; `GetSessionResponse` gains `standin_character_ids`; `GuestWorkspace` gains `has_character`. The session event stream gains one frame, `standin` (`character_id`, `name`, `active`, `reason`), and a Transcript Line may carry kind `standin` (ADR-0040 amendment).

## Amendment: Campaign Scope replaces ambient-only resolution on the web tier (2026-12-20, #692)

*Amended by ADR-0075:* for the web tier, the rule that the Active Campaign is ambient server state and never a client-supplied id is superseded. `CampaignService` / `SessionService` requests accept an optional `campaign_id` (and opted-in byte mounts accept `?campaign=`), validated per request against the caller's Tenant, guest pin, and archive state. The Tenant itself stays server-resolved, and the ambient walk remains the fallback when no scope is supplied (including Discord commands).
