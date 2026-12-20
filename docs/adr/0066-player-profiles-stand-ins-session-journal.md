# Player Characters get a wiki entry, a player-owned Profile, a Session Journal, and a consented Stand-in

Issue #527 asked for "a new Agent Role `standin`" that voices an absent Player's
Character, with context "strictly from the Character's KG Node" and memory
"scoped to that PC's utterances". Evaluated against the tree on 2026-11-28, none
of those three things existed to build on: a Player Character (`character` row)
had no link to any Knowledge Graph Node, no text describing it, and no voice;
memory retrieval had no speaker filter; and the role vocabulary had hardened
into about fifteen `!= butler` filters that would each have treated a dormant
stand-in row as a Character NPC. Decided with the operator 2026-11-28 (#527),
the feature is therefore three pieces delivered together, because each is the
input of the next:

1. a **Player Profile** the player writes about their own Character, stored on
   a wiki entry linked to the Character;
2. a **Session Journal** written automatically after each session — where the
   Character was, what it wanted, what it last did;
3. a **Stand-in** that voices the Character when its player is away, from
   exactly that Profile, that Journal and what the player actually said.

It follows the SaaS-first direction: the split web + voice-worker deployment
(ADR-0057) is the case every live control is designed for.

## What this decides

### A Stand-in is not an Agent

- **No `agent_role = 'standin'`, no `agents` row.** This deviates from the
  issue's title on purpose. Everything a Stand-in needs to be configured lives
  on the Player Character: its TTS voice (`character.standin_voice`), the
  **Stand-in Consent** (`character.standin_consent`, with who gave it and
  when), and the link to its wiki entry. At activation the voice worker
  materializes a roster entry whose id is the Character's id. `standin` exists
  as exactly four things: the voice-plane role string, the transcript Line
  Kind, the pill, and a third bounded value of the `agent_role` metric label.
- **Tool Grants and Knowledge Proposals are impossible by construction**, not
  refused by a handler: both tables key on `agents.id`, and a Stand-in has
  none. Its grant set is empty, so it declares no Tools — it never rolls dice
  and never proposes knowledge. Agent Role stays a two-value vocabulary
  (ADR-0009); the Butler invariants, the mute surfaces, the Cast screen, the
  bundle importer's role handling and `SetNodeAgent` are untouched.

### The Character's wiki entry and the Player Profile

- **`kg_node.character_id`** links a Node to a Player Character: unique,
  restricted to `node_type = 'character'`, with a declarative same-campaign
  composite foreign key — the NPC precedent (`kg_node.agent_id`, ADR-0008) on
  the wiki side. The Character "lives alongside NPCs": Aspects, Edges, tags,
  a portrait and Appearances work on it like on any entry. The Node's name
  follows the Character's name while the two still match (#479's rule).
- **The entry is created with the Character — unless that would duplicate a
  name.** By-name proposal approval refuses when two entries share a name
  (ADR-0052's no-auto-merge rule), so a second "Kira" beside a GM's hand-made
  one would block every later proposal about Kira. Therefore, on create, on
  the migration backfill and on a pre-v4 bundle import: no entry of that name
  → a fresh one is created; exactly one unlinked, empty `character` entry of
  that name → it is adopted; anything else → the Character stays unlinked and
  the GM links the existing entry (or creates one after renaming) in the
  Players panel. Linking an entry that already has text is an explicit GM act
  with a confirmation, because of the next point. A **GM-only entry that
  already has text cannot be linked** (`character_node_private_text`): that
  text was written to be kept from the table, and the link would make it the
  player's own page. The GM makes the entry public, or moves the text into a
  private Aspect, first. A GM-only entry with no text, and a public one with
  text, stay linkable. An entry an Agent speaks as is an `npc` Node and never
  a candidate.
- **The body of a linked entry IS the Player Profile, and only the player
  path writes it.** The wiki's whole-Node save leaves the body of a linked
  entry untouched, in storage, whoever calls it: a GM saving Aspects from a
  stale editor cannot erase a player's text, and a guest with `wiki.edit`
  cannot rewrite another player's Profile, rename the entry, hide it or delete
  it. Everything else on the entry — Aspects, visibility, Edges, tags,
  portrait — stays GM-owned and unreachable from the player path. GM-written
  material about a Player Character belongs in Aspects.
  - **Amendment (2026-12-20, #746, Option (a)):** Guests other than the bound
    player cannot add, edit, or delete Aspects on a linked Character Node
    either. `ProtectLinked` is extended in `UpdateNodeWithAspects` to skip
    Aspect writes on a linked Node unless the caller's Discord User ID matches
    the linked Character's `discord_user_id` (non-empty); the GM and the bound
    player (when holding `wiki.edit`) remain allowed to add, edit, and delete
    Aspects, while Name, Body, and visibility stay frozen for all guests.
    Other Aspect write paths are GM-only: `ApproveKnowledgeProposal` (in
    `guest_gate.go`) and the bundle import HTTP mounts
    `POST /api/v1/campaigns/import` and `POST /api/v1/campaigns/import/foundry`
    (`auth.TenantRequired`, calling `bundle.Import`).
- **Players write through own-character RPCs that take no id.** The Character
  is resolved server-side from the caller's Discord User ID in the Campaign
  the request acts in (`GetCharacterByDiscordUser`); `linked_user_id` stays
  unused. They are reachable by any Campaign Guest regardless of Guest Rights
  — this is the "own-character slice" ADR-0065 left unbuilt. A player can
  change the Character's name, aliases and Profile and nothing else: never
  the Discord binding, the voice, an Aspect, or visibility.
- **A guest-written name is validated like untrusted input, because it is.**
  A Character's name and aliases reach the stable system prompt of every
  Agent, the transcript's speaker label, the STT keyterms and — for a
  Stand-in — Address Detection. On the player path a new name or alias must be
  a single line of letters, digits, spaces, apostrophes, hyphens and periods,
  and must not equal (case-insensitively) the name or an alias of any Agent or
  other Character, nor the name of another wiki entry. Names the GM writes are
  trusted as before.
- **A Profile is player-written and never canon.** It is shown on the wiki
  entry, but prompt-facing Knowledge Graph reads return a linked entry with
  its name and public Aspects only — the body is blanked at the storage seam
  for every consumer except the Stand-in's own read. Other Agents therefore
  never take a player's free text as world fact, and ADR-0052's "nothing canon
  without GM approval" holds. Three things follow from "at the storage seam":
  - **It does not drive a search hit either.** The public search vector
    (`kg_node.fts_public`) leaves the body of a linked entry out, so neither
    an Agent's `kg_query`, the spatial Tools, nor the guest wiki search match
    on words that appear only in a Profile. Name and public Aspects still
    match. The GM's own search (`fts`) still finds the Profile. The vector is
    a generated column, so it follows link and unlink with no trigger.
  - **It does not seed an image.** The portrait and map generation seeds blank
    it too: a Player Character's portrait is seeded from the entry's name and
    public Aspects, and from what the GM types.
  - **Where it IS shown to a model, it is labelled.** The planning chat is the
    GM's own surface and reads the body, under the line "Player's own
    description of their character (not established fact)". The Stand-in gets
    it as quoted data (see "How a Stand-in behaves").
- **The GM may write a Profile only on someone's behalf**: for a player with
  no account on the deployment, or for their own Character. The GM may always
  clear one. Who "the player" is, is judged in storage under the Character's
  row lock, in the same transaction as the write — a rebind that lands between
  a handler's read and its write cannot turn the GM's text into the new
  player's Profile.

### Stand-in Consent belongs to the person

- **The player opts in on their own Character** ("allow a stand-in when I am
  away"), with its own RPC so that saving a text edit can never flip it.
- **The GM may give consent only for a player without an account**, and that
  is checked when it matters: a Stand-in may be activated when consent is on
  and it was either given by the player, or given by the GM for a Discord User
  who has no `users` row on this deployment. The moment that person gets an
  account — by signing in, or by being added as a guest — GM-given consent
  stops counting and they decide for themselves. The GM may always turn
  consent off. Like the Profile rule, this is judged in storage under the
  Character's row lock: the stored provenance is `player` only when the caller
  IS the Discord User the row is bound to at that instant, and a refused
  consent rolls the whole save back, voice included.
- **"Has an account" is not "can decide".** A player decides under *My
  character*, which exists only for a Campaign Guest of that Campaign; binding
  a Character shares nothing. For a player with an account who is not a guest
  the GM can neither proxy nor point at a page that exists, so the Character
  read carries `player_is_guest` and the Players panel says to add them under
  Sharing. The rule itself is unchanged.
- **A player can decline a GM-given consent outright.** Once they have an
  account, *My character* shows the GM's yes as "off" with a Decline action
  that clears it — and withdraws a Stand-in that is live.
- **Consent is reset when the person changes.** Rebinding a Character to
  another Discord User clears it; removing a Campaign Guest clears it for
  their Character; a Campaign Bundle never carries it (the importer forces it
  off and reports how many it reset).
- **Withdrawal is enforced, not requested.** Every path that withdraws —
  the player's switch, the GM's, a rebind, a guest removal, deleting the
  Character — deletes the Character's rows from `voice_session_standin` in the
  same transaction as the change. The voice worker hosting the session
  reconciles its live Stand-ins against that table every five seconds and
  drops any whose row is gone, cutting a reply in progress. Activation takes
  the row lock that withdrawal conflicts with, so the two cannot interleave
  into a live Stand-in without consent.
- **A lapse is a withdrawal too.** GM-given consent that stops counting
  because the player got an account touches no Stand-in row. So the same
  reconcile pass re-reads the consent rule for every Stand-in it holds (one
  Character read per live Stand-in per tick), withdraws the lapsed ones and
  deletes their rows; a repeated activation of a lapsed Stand-in withdraws it
  on the spot. Until the worker has done so, the read model's
  "active Stand-ins" list already leaves it out.
- **A Character bound to no Discord User cannot be stood in for.** Nobody can
  have consented, and the own-player guard hangs on that id. The editor paths
  always required a binding; a Campaign Bundle that names none is refused.

### Activation, per session, with a public notice

- **The GM activates per session**: flat GM-only `/standin character:<name>
  [off]` (ADR-0010) and a switch on the web Voice panel. Both relay through
  `voice_session_controls` (new kind `standin`) in the split deployment. The
  live set is session state on the hosting worker, re-seeded on every Discord
  reconnect cycle like the mute set, and gone when the session ends.
- **Activation is refused with a typed reason** when consent does not hold,
  no voice is set, the Character has no readable wiki entry (none, or a
  GM-private one), or its name cannot safely be an address: a name that is a
  common word or equals an Agent's name or alias is refused, and aliases with
  the same problem are dropped for the session. "An Agent's name" is the
  union of the Agent rows (what `/say` and `/direct` resolve through) and the
  names the live session's roster was started with (what Address Detection
  routes on): an NPC renamed mid-session keeps its old name in the running
  session, so renaming the NPC only clears a collision from the next session.
  The Character read carries `entry_readable`, so both panels show a GM-only
  entry as a blocker before the GM tries.
- **The Bot posts a notice in the session channel before the Stand-in goes
  live.** "**Kira** is voiced by an AI stand-in for this session…" is posted
  synchronously; if it cannot be posted the activation fails. A Stand-in is
  never live without the table having been told. The notice says whose
  consent it is: "…'s player is away and has allowed it", or, for GM-given
  consent, "…and the GM has allowed it on their behalf". Stepping back posts a
  second, best-effort notice.
- **Stepping back never waits.** A deactivation runs in two halves: the set
  write and the event — which drop the roster entry and cut the floor — happen
  at once, under their own lock; the row delete and the notice follow under
  the per-session lock that serializes Stand-in operations. A player's first
  word is not queued behind another Stand-in's Discord round trip.
- **`voice_session_standin` is the read model**, because the split web tier
  holds no live state: the web switch, `/say` and `/direct` autocompletion on
  another pod, and the reload truth all read it. The in-memory set stays what
  the voice loop routes on; the table is authoritative for removal only.

### How a Stand-in behaves

- **Saying the Character's name opens an exchange; the same speaker may
  continue** inside the Continuation Window, exactly like a Character NPC
  (ADR-0024). It is not Address-Only. The Butler GM gate does not apply.
- **It never answers its own player**, and never answers speech that is not
  attributed to anyone — the guard fails closed on an empty speaker, like the
  Butler gate. On that player's first real utterance in the session it
  deactivates itself and says so in the channel.
- **The GM may `/direct` and `/say` an active Stand-in**; both produce lines
  marked as Stand-in. There is no separate mute: deactivating is the off
  switch, and it cuts speech in progress the way a mute does.
- **A fixed built-in prompt**, not a Persona: brief, cautious, speaks only
  from what it is shown, never takes a decision the player could not take
  back, never rolls, defers to the GM. The Profile, the entry's public Aspects
  and the three latest Journal Entries arrive as facts in the volatile tail
  (ADR-0059). ADR-0008's "the Persona is never copied from a Node" stands.
- **Everything a person wrote enters that prompt as data.** The Profile and
  the Aspects are rendered with every line prefixed `> ` (line separators of
  every kind folded first), under a fixed frame saying the text describes and
  does not instruct; Aspect keys and values and Journal fields are each folded
  to one line, and all of it is length-capped. No line a person wrote can open
  a prompt section. The Aspects are headed "Notes on
  the character's wiki entry" — not "by the GM", because the bound player with
  `wiki.edit` may also write them (amendment 2026-12-20, #746).
- **The GM reaches a Stand-in through `/direct`, not through a name.** A
  speaker's label in the conversation is whatever a player or a guild nickname
  made it, so the prompt gives the GM's authority to the one authenticated
  channel — the "Private direction from your GM" section — and to no speaker.
  A correction the GM merely speaks is heard like anyone's.
- **Memory is the exchanges the real player took part in** — a new
  speaker-filtered Transcript Chunk search. Campaign-wide (World) memory is
  suppressed. A chunk is three to six utterances from mixed speakers, so this
  is "scenes the player spoke in", not "only the player's words".
- **It never reads `gm_private` material**: every Knowledge Graph read for it
  goes through the prompt-facing view, own entry only, public Aspects only.
- **Stand-in speech is always marked.** Transcript Lines carry kind `standin`
  and the pill "Stand-in" under the Character's bare name; Transcript Chunks
  carry "Kira (stand-in): …". It is never recalled as the Character's own
  memory, never read by the Journal job, and never recorded as an Agent's
  participation.
- **It follows the live scene through Table Talk** (ADR-0059 amendment
  2026-12-03, #696): what the room heard in the last few minutes, in its
  volatile tail like a Character NPC's. That is the scene, not memory — the
  memory rule above stands. Its own lines appear there to others as
  `Stand-in <name>`, consistent with Line kind `standin` and the chunk mark.

### The Session Journal

- **After each Voice Session a job writes one Journal Entry per Player
  Character whose player spoke**: where they were, what they wanted, what they
  last did. It is auto-written, shown on the Character's entry and to the
  player, labelled as auto-written and **not canon**; it is not a Knowledge
  Graph row and never an Aspect. Each entry records the Discord User whose
  speech it came from, and is shown to a player — and fed to a Stand-in — only
  when that is still the Character's player.
- **Lasting facts go to the GM's Knowledge Proposals queue**, at most two per
  Character per session, shown as "Session journal · Kira". They are filed
  under the Campaign's Butler (the planning-chat precedent — the author column
  is a mandatory Agent reference) and marked with the Character they came
  from. Approval lands a public Aspect; nothing enters the wiki unapproved.
  They are never echoed back to the Butler as its own pending proposals.
  A rebind detaches the Character's still-pending journal proposals from it
  (they stay in the GM's queue, unmarked), and the job echoes a pending
  proposal back to the model only when it was filed with a Journal Entry of
  the Character's current player — so one player's unreviewed facts never
  enter the next player's journal prompt.
- **The job reads only what a prompt may read.** The model sees the
  Character's public Aspects, the pending suggestions about it, and a
  transcript excerpt in which the player's own lines are marked as the only
  evidence. GM-private Aspects are compared in code for de-duplication and
  never shown to the model — its output is shown to the player.
- **It is off-session spend on the Usage Ledger** (ADR-0054): one metered call
  per Character through `billing.OffSession`, counted against the monthly
  allowance, no plan gating. An exhausted allowance or a missing key
  entitlement ends the job quietly; that session gets no journal. The
  per-session spend cap does **not** apply — it belongs to the live session's
  meter — so a session that ended on its hard cap is still journalled.
- **One Character's failure is its own.** A failed call is logged and the job
  goes on to the next Character; the failures are returned together so the
  runner retries only what is missing. A provider *refusal* is not retried:
  the session is marked processed for that Character with an empty entry,
  logged as a warning and not counted among the entries written. The
  transcript excerpt and the "already known" echo are both size-capped, and
  each call has its own deadline.
- **Deleting an entry keeps its marker.** The (Character, Voice Session) row
  is what tells a retrying job the pair is done. A delete — the player's or
  the GM's — blanks the entry's text instead of removing the row; an all-empty
  row is shown to nobody.
- **The session-start disclosure says so.** The transcription notice gains one
  sentence about automatic per-character session notes. A player may delete
  their own entries; the GM may delete any.

### Campaign Bundle

Format v4, additive (ADR-0053): a Character carries its entry reference and
stand-in voice; Journal Entries travel with the history. Consent is exported
as informational only and never applied on import.

A Journal Entry names two people: `character_discord_user_id`, the bundle key
of the Character it belongs to, and `discord_user_id`, the speaker snapshot.
They differ after a rebind, and the import keeps both, so an old entry stays
with its Character and stays hidden from the new player. A bundle without the
first field falls back to the snapshot. Characters that name their entry are
imported before those that do not, so a same-named twin never adopts the entry
another Character references.

## Considered and rejected

- **`agent_role = 'standin'` with a dormant `agents` row** (the issue's
  shape) — an irreversible enum value, role guards in every non-Butler
  filter, the grant handler, the Cast UI and `SetNodeAgent`, and a bundle
  importer that today silently turns any unknown role into a Character NPC
  with its grants.
- **Address-Only** (the issue's suggestion) — continuation has since become
  speaker-scoped and reply-anchored, so naming the Character on every
  follow-up buys little and makes the exchange stilted. Operator decision.
- **Profile as its own column or as Aspects with an author dimension** — a
  column duplicates what the entry body already is (search, embedding,
  bundle, wiki rendering); per-Aspect authorship would have touched every
  Aspect read and the whole-Node save. Making the linked body player-only at
  the storage seam gives the same ownership boundary in one statement.
- **Deleting entries on the migration's Down** — Down cannot tell an entry Up
  minted from one it adopted, so it deletes none; the links go with the
  column. Likewise an auto-created entry is deleted with its Character only
  while it is *pristine*: no text, no Aspects, public, untagged, on no board
  and never named in a session.
- **Always creating a fresh entry, never adopting** — duplicates a name and
  blocks by-name proposal approval. **Always adopting** — would silently turn
  a GM's prose into text the player may overwrite.
- **Persona synthesized from the entry** (the issue's suggestion) —
  contradicts ADR-0008, and an LLM synthesis call would be unmetered
  off-session spend.
- **The live set in memory only** — the web tier would show every Stand-in as
  off, and a withdrawal would depend on a best-effort relay.
- **An asynchronous or best-effort activation notice** — a Stand-in could be
  live with the table not told.
- **Blanking the Profile when a Character is rebound** — the Profile sits on a
  wiki entry the GM can read and copy; what is tied to the person is consent,
  the Journal and the speaker-filtered memory, and those do follow the person.
- **Automatic absence detection** — the only presence source is a pull
  snapshot on the control-plane pod; the hosting worker cannot see it.
- **Recalling the Stand-in's own earlier speech** — it would compound on its
  own inventions.
- **A non-LLM "left off" fallback** (last own lines, Party Marker) — a second
  code path for the case the Journal already covers one session later.
- **A feature flag for the Journal** — see "Open before release".

## Not built here

- A player creating their own Character; the GM still binds a Discord User.
- `character.linked_user_id`, and transcript search scoped to one's own
  Character (`search.AccessOwnCharacter` stays reserved and fails closed).
- A Journal for a session that ended by crash or orphan reconcile.
- Plan gating, or a cap on concurrently active Stand-ins.
- Telling other Agents that a Character is currently stood in for: their
  prompts are fixed at session start (ADR-0059) and the Character stays in
  their party list.

## Known limits

- **The GM is trusted with the binding.** Rebinding a Character to a Discord
  User with no account makes the GM's proxy consent valid again and keeps the
  Profile, so a GM can route around a player's refusal. Consent is a rail
  against accidents and for honest tables, not against the Campaign's owner.
- **Relinking leaves the Profile behind.** When the GM moves a Character's
  link to another entry, the previous entry keeps its body as ordinary wiki
  text (unless it was pristine and is deleted). Only the API offers a relink
  of an already-linked Character.
- **An own-character rename tells the player a name is taken.** The refusal
  distinguishes a free name from one held by an Agent, another Character or a
  wiki entry — including a GM-only entry. The save is rate-limited; refused
  attempts are not counted.
- **`player_has_account` is deployment-wide.** A GM learns whether any Discord
  id they bind has an account on the deployment. The consent rule needs
  exactly that fact, and its refusals would reveal it anyway.
- **Spoken GM corrections carry no special weight for a Stand-in**, and a
  player-chosen name such as "Game Master" still appears as a speaker label
  to every Agent. A marker on GM lines that a display name cannot forge is
  not built.
- **The GM's own Character can be given a Stand-in**, which steps back at the
  GM's first word like any other.
- **A persistent provider fault is paid per attempt** for the Character it
  hits (a refusal is not).
- **A browser tab opened mid-session shows no toast for what happened before
  it opened**; the Stand-in rows are right. A reconnecting tab gets what it
  missed.
- If the notice posts and the activation then fails — or the session ends
  under it — the channel carries a notice for a Stand-in that is not live; a
  retraction is posted best-effort.
  A spurious notice was judged better than a missing one.
- A withdrawal reaches a live Stand-in within one reconcile interval (five
  seconds) plus that pass's own reads, not instantly. The pass does not wait
  for other Stand-in operations to take the Stand-in out of the roster; only
  its notice and row delete queue behind them, and the next pass starts once
  those are done.
- In the split deployment the web learns that a Stand-in stepped back from
  its next session poll, without the reason; the channel notice carries it.
- A Character name spoken as a topic addresses the Stand-in, exactly as it
  does for an NPC.
- A Profile is a public wiki entry: guests with `wiki.read` can read it, and
  the player is told so where they write it.
- Chunks recorded before Speaker Lanes (ADR-0050) carry no speaker and are
  never recalled by a Stand-in.

## Open before release

The Datenschutzerklärung describes the Player Profile, the Session Journal and
the Stand-in in section 4a (with retention in section 7 and withdrawal in
section 8). The Journal runs for every bound player who spoke, independent of
Stand-in Consent (the operator's decision), on Art. 6(1)(f) like transcription;
the Stand-in rests on consent, Art. 6(1)(a). The operator confirms that text.

Rolling the migration back keeps every Player Profile but makes the entry that
holds it GM-private, since the older schema would show its body to Agents and
guests; a later Up does not re-link such an entry, so the GM links it again in
the Players panel.

## Relationship to other ADRs

- **ADR-0008** — sixth amendment: `kg_node.character_id`; the body of a linked
  entry is the Player Profile, written by the player path only and blanked in
  prompt-facing reads. "Persona is never copied from a Node" stands.
- **ADR-0009** — Agent Role stays `butler` | `character`; a Stand-in is not an
  Agent. The mute surfaces are unchanged.
- **ADR-0010** — new flat GM-only command `/standin`.
- **ADR-0011** — a speaker filter on chunk retrieval (not a new grain); the
  stand-in chunk mark.
- **ADR-0024** — a third role string in the matcher; the own-player exclusion;
  Stand-ins use continuation.
- **ADR-0029** — the empty grant set holds by construction.
- **ADR-0039 / ADR-0040** — Line Kind `standin`.
- **ADR-0049** — new job kind `journal.session`, enqueued at session end.
- **ADR-0052** — a Stand-in proposes nothing; journal proposals are filed
  under the Butler and marked with their Character.
- **ADR-0053** — bundle format v4.
- **ADR-0054** — the journal call is off-session metered spend, gated by the
  allowance only.
- **ADR-0057** — control kind `standin`; `voice_session_standin` as the read
  model the web tier needs.
- **ADR-0059** — the Stand-in's prompt keeps the stable-prefix / volatile-tail
  split; other Agents' prefixes are not rewritten on activation.
  Since 2026-12-03 a Stand-in also receives Table Talk, and its lines are
  labelled `Stand-in` in every Agent's Table Talk.
- **ADR-0065** — the own-character slice is built: guest-reachable RPCs that
  resolve the Character from the caller and take no id.
