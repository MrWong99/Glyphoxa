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
- **Declared iff honored.** Only a Loop that honors the mark declares it. The planning chat (ADR-0062) builds its own Loop without the flag and is untouched: its schema and its rounds are what they were.
- **Stripped before the handler.** The loop removes `reply_complete` from the arguments before `Execute`; a handler only ever sees arguments that match its own schema. The mark is turn flow, never authority (ADR-0029).
- **Honor rule.** The Turn ends after executing a round with no follow-up generation only when: the round has non-blank prose; every call in it names a marked proposal-mediated Tool; at least one call says `true` (JSON `true` or the string `"true"`; anything else is "not complete"); and no call returned an error result. **Any non-error result ends the Turn**, including `remember_knowledge`'s "Already noted … no new suggestion was saved" and the pending echo, which the model then never reads. That is harmless: Hot Context carries no tool traffic across Turns. An error result always gets the follow-up, so the model can say the note failed.
- **What never ends by mark.** A round that also calls a read-only Tool (the model asked for a result it has not read), a round over the tool budget whose calls are refused, and the tool-less final-answer round.
- **Provider stop reasons are deliberately not used.** A response holding a tool call stops with `tool_use`/`tool_calls` on every adapter, and the stop reason says why generation stopped, not whether the prose is a complete answer.
- **Opt-in switch.** The voice Engine opts in through `agenttool.WithReplyCompleteMark()`; the binary passes it for every Voice Session only when `GLYPHOXA_REPLY_COMPLETE_MARK` is `1`/`true`/`yes`/`on` (deployment-wide, read once at process start; docs/configuration.md). It ships **off**: the live `llmbench` run of 2026-12-03 (`merken` + `trubel`, 3 passes, with and without the mark) counted zero rounds with prose and a proposal call on `claude-haiku-5-5` (the prod voice model) and on `openai/gpt-oss-120b`, so the mark had nothing to remove there. Both models file the proposal in a prose-less round and speak afterwards, which the honor rule leaves alone. A model that does show the double answer is the case for turning it on; the loop logs the remaining double answer at INFO, and the `llmbench` reply-mark counts (`unmarked_follow_ups`) measure it per model.
