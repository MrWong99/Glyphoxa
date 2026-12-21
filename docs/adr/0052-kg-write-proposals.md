# Agent KG writes land as GM-reviewed Knowledge Proposals

`remember_knowledge` is the first side-effecting Tool. ADR-0030 specs *when* side effects may run (intents recorded during generation, flushed at turn-commit, dropped on barge) but deliberately not *what* writes are allowed — and its turn-commit machinery was never built (`pkg/tool/loop.go` hard-refuses side-effecting Tools). Decided with the operator 2026-07-07 (#298). This changes the KG's trust model, hence an ADR.

## What this decides

- **Mechanism: a GM proposal queue, not turn-commit.** An Agent's `remember_knowledge` call creates a **Knowledge Proposal** row (campaign, authoring agent, proposed write, status `pending`); **nothing touches the KG until the GM approves it** in the web UI. Approve → the write lands (and embeds via the normal path); reject → dropped. The KG's canon remains GM-authored: Agents can only ever *suggest*.
- **ADR-0030 is narrowed, not overturned**: turn-commit remains the specified mechanism for future Tools whose effects must be atomic with the spoken utterance (an executed trade, a state change the reply asserts). `remember_knowledge` doesn't need that atomicity — a proposal is not an effect the utterance promised. The `loop.go` hard-refusal stays for any side-effecting Tool that is not proposal-mediated.
- **Barge semantics** (the gate question): a barged reply still yields the proposal. The NPC *heard* the fact whether or not its answer finished; the GM review is the safety net for anything malformed. Proposals are created at Tool-execution time, not at turn-commit.
- **Write policy per Agent Role** (enforced via ADR-0029 `SupportsScope` grant narrowing, in the Tool handler, never by the LLM):
  - **Character NPC**: may propose facts on **its own linked Node** (the ADR-0008 NPC-Node↔Agent link) and Edges **from** that Node. No new Nodes, no writes elsewhere.
  - **Butler**: may propose campaign-wide — new Nodes, Edges, facts.
- **Duplicates and contradictions: no auto-merge.** The review UI surfaces embedding-similar existing facts beside each proposal (the ADR-0011 vector path); the GM merges, rewrites, or rejects. Writes are never silent — every KG mutation by an Agent passes human review in v1.

## Considered and rejected

- **Building ADR-0030's turn-commit machinery now** — a bigger build whose outcome is still *silent autonomous writes* to campaign canon; the trust-model question doesn't go away by executing writes at the right moment.
- **Turn-commit and proposals combined** — maximal machinery for v1; the proposal queue alone already prevents both hazards (bad writes and barge-orphaned effects that matter).
- **Auto-dedup/merge of near-duplicate facts** — similarity is a hint, not a semantic judgment; wrong merges would corrupt canon invisibly.
- **Campaign-wide write scope for NPCs** — floods the queue and invites cross-character contamination; an innkeeper has no business proposing facts about the distant war.

## Relationship to other ADRs

ADR-0030 (narrowed; amendment note added there), ADR-0029 (SupportsScope narrowing is the enforcement vehicle), ADR-0028 (Tool registry the handler lives in), ADR-0008 (NPC-Node↔Agent link defining "its own Node"), ADR-0011 (similarity surfacing in review).

A voice Turn may end on the round that filed the proposal (ADR-0028 amendment 2026-12-03, #687): the proposal is still created at execution time, exactly as above; a call marked `reply_complete: true` whose result is not an error ends the Turn whether or not a row was created (a dedup hit saves nothing and still ends it); an error result never does, so the Agent can say the note failed.

## Amendment: journal proposals are filed under the Butler and marked with their Character (2026-11-28, #527)

ADR-0066 adds a second author of proposals that is not an Agent speaking: the Session Journal job. Two consequences for this ADR.

- **A Stand-in proposes nothing.** It has no `agents` row and no Tool Grants (ADR-0029 amendment), so it cannot reach `remember_knowledge`. This holds by construction, not by a handler check.
- **The Journal's lasting facts enter the same queue.** At most two per Character per session, filed under the Campaign's Butler — the author column is a mandatory Agent reference, the planning-chat precedent — and marked with `knowledge_proposal.journal_character_id`. The review queue shows them as "Session journal · {Character}" in place of the Agent name. Approval lands a **public** Aspect on the Character's entry; nothing enters the Knowledge Graph unapproved. A Campaign with no Butler gets Journal Entries and no proposals.

They are never echoed back to the Butler as its own pending proposals, in voice or in the planning chat. And two things ADR-0066 introduces are **not canon** and never become so without a proposal the GM approves: a Player Profile (the body of a Character's entry, which is also withheld from the "already established" text the proposal Tools quote) and a Journal Entry (not a Knowledge Graph row at all).

## Amendment: no Knowledge Proposal in a turn that read the web (2026-12-10, ADR-0071)

A Knowledge Proposal must come from what was said at the table or what the Campaign already holds, never from a web page. Once the Butler's `web_search` has returned a result in a turn, `remember_knowledge` is refused for the rest of that turn (the untrusted-content taint, ADR-0028 amendment of the same date). The Game Master can still ask the Butler to remember something on a later turn, in their own words; GM review of every proposal is unchanged.

## Amendment: proposals record their filing surface and echo only within the same surface (2026-12-21, #646)

Write-time dedup (#411) echoes a target's pending proposals back into the calling Agent's tool result (`OwnPending`) so the model stops re-proposing the same facts. Scoping `OwnPending` by `authoring_agent_id` (#636) stopped Character NPCs from seeing the Butler's pending proposals, but the typed planning chat Butler, the Planning Call Butler and the live Voice Session Butler share one `agents` row (ADR-0062, ADR-0074) — so a GM secret the Butler proposed in planning chat was still echoed into player-audible voice surfaces.

- **`knowledge_proposal.surface` (migration 00073):** every proposal row records which surface filed it — `voice` (live Voice Session), `chat` (typed planning chat and GM-only Planning Calls), or `open_planning_call` (Open Planning Calls with `open_to_all = true`, ADR-0074).
- **Fail-closed defaults:** the column defaults to `chat` for legacy rows and pre-00073 writers, and `CreateProposal` defaults any empty or unrecognized surface to `chat`. On read, `Adapter.ExistingKnowledge` echoes a pending row in `OwnPending` only when both the caller's surface and the row's surface are valid and equal (in addition to matching `authoring_agent_id` and excluding Session Journal rows). An unrecognized caller or row surface produces no `OwnPending` echo.
- **Silent dedup stays global across surfaces:** every same-target pending row across all surfaces still feeds `KnownForTarget.Pending`, so an exact/normalized cross-surface repeat creates no duplicate row and returns the ordinary saved response without an "already noted" oracle.
- **Campaign Bundle unchanged:** pending Knowledge Proposals are not exported in the Campaign Bundle (ADR-0053), so no bundle format bump is needed; any future import defaults absent or unknown surfaces conservatively to `chat`.
