# Planning Call: the Butler answers a Planning Thread by voice

The Butler planning chat (ADR-0062) is typed. Prep is often thinking out loud:
a GM walks through the next session and wants to ask what the party promised
the harbour master without stopping to type it. The Butler already has a
voice, but only inside a Voice Session, where it answers the GM by name and
everything said becomes the Transcript of a night of play.

This ADR adds the **Planning Call** (CONTEXT.md): a button in the Planning view
has the Bot join a Discord voice channel, and the Campaign's Butler answers the
Planning Thread the call was started from, by voice. It also adds the
**Planning Voice Model**, the model those answers run on.

## What this decides

### 1. A Planning Call is a second kind of voice presence, not a Voice Session

The session Manager (`internal/session`) keeps running calls in a map of their
own beside the Voice Sessions, under the same lock, the same reservations and
the same process cap.

- **One voice presence per Tenant.** A running Voice Session refuses a call
  (`session_active`). A running call refuses a Voice Session, from the web and
  from `/glyphoxa start`, and a second call (`planning_call_active`).
- **A call counts against the process cap** (`GLYPHOXA_MAX_VOICE_SESSIONS`,
  default 1), like a Voice Session.
- **A call lives in memory only.** There is no `voice_sessions` row and no
  Voice Session Intent. Its status (`connecting`, `waiting`, `live`, `ended`
  with an `end_reason`) is a snapshot the Manager reports. An ended call stays
  readable for ten minutes and is replaced by the Tenant's next start.
- **The call's event bus is its own and is never bridged to the process bus.**
  Transcript Lines, Chunks, speculative recall and the SSE relay are
  process-bus consumers that drop every event they cannot resolve to a Voice
  Session. With no bridge and no row there is nothing to resolve, so nothing
  said in a call reaches the Transcript, a Recap, the search or an embedding.
  This holds by construction, not by a filter somebody has to remember.
- **Nothing session-shaped is wired.** The call's loop gets the base
  configuration with the session features removed: no Rollover Tape and no
  Highlight detector, no mutes, GM Directives, Scene layer, Stand-ins or Table
  Talk, no memory or fact recall, no Web Search. When the call ends, none of
  the Voice Session finalizers run: no line count, no Highlight purge horizon,
  no Appearance index, no Session Journal.
- **Readers of the live Voice Session see nothing.** `GetSession`, the Session
  screen, the slash commands and the Table Actions read the Voice Session map
  only. The one exception is the archive and delete guard: a Campaign with a
  running call counts as live and can be neither archived nor deleted.

### 2. The brain is the planning chat engine

The call runs the ordinary voice loop (VAD, STT, Address Detection, TTS,
Barge-in) with a roster of one, the Butler. Only the reply engine is swapped:
`planvoice.Brain` takes the utterance and runs it through
`planchat.Engine.VoiceExchange`. That is the typed chat's exchange body, not a
second one, so ADR-0062 keeps a single exchange path: the chat Tool Grants and
tool belt, the allowance gate, the persisted turns, the automatic thread title
and the per-exchange ledger flush are the same code. A voice exchange differs
in five places:

- The model is resolved through the Planning Voice Model (section 7).
- A spoken-style addendum follows the chat instructions: short answers, plain
  sentences without markup, links or ids, one short sentence before a tool
  call, names matched by sound because the input is a speech transcript, and
  the reply in the language the last speaker used. It is appended, so the
  typed chat's stable prefix stays byte-identical. An exchange that runs
  without the Scene tools gets one more line in the addendum (section 3).
- An exchange of a call that is open to everyone marks the thread before it
  stores the user turn (section 6).
- Usage is also reported to the call's spend meter (section 8).
- A cancelled exchange records estimated usage (section 8).

The loop still assembles its own prompt, and the brain ignores it: the Planning
Thread is the conversation. A Butler without a voice (the auto-created one has
none) speaks with the default voice for the Campaign Language, so a call works
on a fresh Campaign. The recognizer is given the names of the Butler, the
Character NPCs and the player characters as keyterms (ADR-0042), a recognition
hint only.

While a call runs on a thread, the typed chat on that thread and deleting the
thread are refused (`planning_call_live`). A call starts only on a thread of
the Campaign that no Campaign Guest created (`thread_guest_owned`), not on an
archived Campaign (`campaign_archived`), and only in a voice channel of the
Tenant's linked Guild. That last check is the one `StartSession` runs: with a
shared central Bot token any channel id would otherwise be joinable.

### 3. Who is heard

- **By default only the GM, and in a call that is the Tenant's own operator.**
  The predicate is `auth.GMIdentity.IsOperatorOfTenant`: the Discord User
  bound as this Tenant's operator, and nobody else. It is not the Butler's GM
  gate of ADR-0024, which also admits the deployment's Platform Admins in
  every Tenant. That gate still decides who the Butler answers in a Voice
  Session, who may use the GM-only slash commands and who the Transcript
  labels as GM; none of those was narrowed. A call transcribes its speakers
  into the Tenant's planning notes and lets them drive the Butler's whole tool
  belt, which is the Tenant's own business and not a platform override. So a
  Platform Admin sitting in another Tenant's channel is not heard by a default
  call there, and is heard in a Tenant they operate themselves. The predicate
  fails closed. Where it is not wired the start is refused
  (`voice_unavailable`); a GM-only call never degrades to "anyone", and it
  does not fall back to one of the wider gates either. Dev mode admits every
  speaker, as it does for the Butler's gate.
- **Opened per call, everyone in the channel is heard**, bots included: every
  speaker Discord attributes to a user id. With no wake word (section 4) that
  is everything they say in the channel, talk among themselves included. The
  choice is made at the start, shown in the call's status and not stored as a
  setting. Unattributed audio is never heard, in either mode.
- **A speaker who is not allowed is dropped three times.** A new inbound filter
  in the audio loop (`wire.WithInboundSpeakerFilter`) discards their frames
  before decoding, so their audio reaches no VAD, no STT provider and not the
  Idle Close activity mark. Behind it the matcher-side and detector-side gates
  of ADR-0024 still apply. The filter caches positive verdicts only, so a GM
  whose identity snapshot was cold at the start is heard as soon as it loaded.
- **In an open call the Scene tools are decided per exchange.** `prepare_scene`
  writes directly, without a review queue (ADR-0072), and an open call takes
  its instructions from voices nobody authenticated. An exchange of an open
  call therefore gets `list_scenes` and `prepare_scene` only when every speech
  fragment heard for it was said by the Tenant's GM, by the predicate above.
  The voice loop stamps the speaker of each turn on the context it hands the
  engine (`agent.WithSpeaker`), and the call brain keeps every fragment in its
  merge buffer (section 4) together with its speaker, also when a cut exchange
  is put back. The decision fails closed: a speaker the loop could not
  attribute is nobody, a call that was given no predicate has no GM, and a
  fragment of somebody else that was heard for the exchange and then dropped
  for length still counts, although its words are not sent. Each exchange of
  an open call logs the verdict in one line, without anything that was said
  and without anybody's id.
- **Speakers are carried until an exchange completes.** The engine stores what
  was heard before it asks the model, and every exchange replays the thread
  without speakers. An exchange that does not complete therefore leaves a
  request in front of the next one: with no reply behind it when it was cut
  before the first answer text or failed, and with the start of a reply when
  it was cut after part of its answer. The speakers heard for such an exchange
  are judged again with the next one, together with those it was carrying
  itself, until one exchange completes, that is, returns without an error. A
  reply that was cut short does not end the carry: a player's Scene request
  whose refusal the GM interrupted after one word must not reach the Scene
  tools through the GM's next sentence. That next exchange runs without the
  tools and says so, and the one the GM asks alone after it has them. What
  lies before a completed exchange is answered history and is not judged (see
  the residuals). The carry has three limits:
  - It lives in the call brain's memory (`planvoice.Brain`) and does not
    survive the call. A new call on the same thread starts without it.
  - The brain cannot tell whether the engine got as far as storing the user
    turn, so it carries every exchange that returned an error, except one
    whose words it put back into the merge buffer and one that ends the call.
    A failure before the turn was stored withholds the tools from one
    exchange that did not need it.
  - A turn the rate cap refuses (section 4) starts no exchange, so the carried
    speakers stay, and with them the speakers of fragments that were dropped
    for length before the refusal.

  The last two carry more than is needed, on the closed side.
- **The GM verdict is asked when a sentence is heard.** The predicate answers
  from an identity snapshot and reloads it in the background once it is older
  than a minute, after the answer was given. In an open call nothing else asks
  it between two exchanges, so after a quiet stretch the first verdict would
  come from the old snapshot. The brain therefore asks once about the speaker
  of every attributed sentence it hears and discards the answer. The reload
  then starts at least one debounce (600 ms, section 4) before the exchange
  takes its verdict. The verdict is as fresh as that reload: one that takes
  longer than the debounce, or fails, still leaves one exchange judged against
  the old snapshot. An unattributed sentence asks nobody; its exchange gets no
  Scene tools anyway.
- **An exchange without the Scene tools says so.** It is marked the way a
  Campaign Guest's is (`planchat.WithoutScenes`), so neither Scene tool is
  declared, and its spoken-style addendum gains one line: asked to list,
  prepare or save a Scene, the Butler says in one sentence that in an open
  call a Scene is prepared only when the Game Master alone asked for it, and
  suggests that the Game Master asks again on their own, or prepares the
  Scene by typing once the call has ended. Typing is offered for afterwards
  because the typed chat on the thread is refused while the call runs
  (section 2). The engine reads the mark from each exchange's context and
  keeps nothing per thread or per call, so the tools can come and go between
  two exchanges of one call.
  `propose_knowledge` stays in every exchange, because it only files Knowledge
  Proposals. The read tools stay too: they read at the GM's level, GM-private
  entries included, and the answers are spoken to the whole channel. The start
  dialog says so, and states the Scene rule. A GM-only call keeps the full
  belt and does not ask the predicate per exchange: everyone it hears has
  passed it.
- **The channel is told.** Once per call the Bot posts a notice in the voice
  channel's text chat: who is listened to (the GM, or anyone in the channel),
  that everything they say in the channel during the call, addressed to the
  assistant or not, is transcribed by AI services and saved in the GM's
  planning notes, that it is not added to the session transcript, and
  the privacy policy link. There are no consent buttons, because no audio is
  kept.
- **`open_to_all` is not in the Audit Trail**, which records identifier fields
  only (ADR-0068). `StartPlanningCall` and `StopPlanningCall` are audited like
  every mutation; the flag is in the Manager's start and end log lines. A call
  that ends by itself is not audited, as with Voice Sessions.

### 4. No wake word

In a Voice Session the Butler is Address-Only. In a call it is the only Agent
and nobody else can be meant, so it is loaded as not Address-Only and the
matcher runs `NameMatch` plus `SoleActiveNPC` at full weight: every final of an
allowed speaker opens a turn. The Backchannel rule still holds, so "mhm" opens
nothing and "ja" does.

With no wake word and a chat model that may think for seconds, a second
sentence that arrives while the first is being answered is the normal case.
Three things deal with it:

- **Debounce and merge.** The brain waits about 600 ms before it starts an
  exchange. A turn that is superseded before its exchange started leaves its
  text behind, and the next exchange gets those texts prepended in order. One
  exchange runs at a time per call. The floor's coalesce window is zero in a
  call, so a short tail ("…bitte") supersedes and is merged instead of being
  dropped.
- **A rate cap.** A call starts at most 12 exchanges per rolling minute. Past
  that the Butler speaks its fallback line instead of spending.
- **A thinking cue.** When an exchange has produced no text 2.5 seconds after
  it started, the Butler says one short sentence ("Einen Moment." / "One
  moment."), at most once per exchange. It does not pass through the engine
  and is never stored.

A Barge-in (ADR-0027) differs from a Voice Session's in two ways:

- **It fires only while the Butler is audible.** In a Voice Session a turn can
  be cut from its first audio until it ends, the silent stretches in between
  included. A call's Butler is silent for seconds inside one turn: after the
  thinking cue, after the sentence it speaks before a tool call, and between
  two sentences. With the Voice Session's gate an "mhm" or a cough in that
  silence cancelled the pending answer, and since such a sound opens no new
  turn, nothing was said at all. In a call the gate therefore means "a
  sentence is on the wire now" (`orchestrator.Barge.AudibleOnly`, which
  `internal/wirenpc` sets for a Planning Call and for nothing else). A
  sentence is audible from its first Opus frame (`voice.first_opus`) until its
  playback has ended (`voice.playback_ended`, a new event the playback pump
  publishes for every sentence it played). Three rules follow. A confirm
  window arms only on voicing that begins while a sentence plays. A window
  that expires while nothing plays cuts nothing. And when a sentence's first
  frame goes out, every speaker who is voicing at that moment is measured from
  their own onset: unbroken voicing for the whole window cuts the turn on that
  frame, less arms a window for the remainder. So a follow-up that is still
  being spoken when the answer starts is not talked over for a further window,
  and a window armed over one sentence survives the gap to the next. In the
  silent stretches voicing alone cancels nothing: a pending answer gives way
  only to the routed transcript of a follow-up, which supersedes it and is
  merged as above.
- **The confirm window is 600 ms** instead of a Voice Session's 250 ms. A sound
  that cuts a playing sentence and is no speech opens no new turn, so the rest
  of the answer is lost. At 600 ms a backchannel has ended before the window
  fires. A real interruption cuts the Butler 350 ms later than at the table.

**The onset rule has a bound of 15 seconds.** An onset that no VAD event has
refreshed for longer than that (`bargeOnsetMaxAge` in
`pkg/voice/orchestrator/barge.go`) is dropped at a sentence's first frame,
without cutting and without arming a window. The reason is a stop event that
never comes. A remembered onset is removed only by its speaker's
`vad.voicing_stopped` or `vad.speech_end`, and that event can be lost for good:
a client that drops in the middle of a word sends no trailing silence, and a
Speaker Lane that is reaped in its speaking state publishes no stop. Without a
bound such an onset would cut every later sentence of the call on its first
frame. The VAD publishes transitions only, so there is no "still voicing"
signal to read instead. Inside an utterance the onset is refreshed by
`vad.voicing_resumed`, which takes one frame under the silence threshold and
one back over it, so an onset's age is the length of the current run of voicing
without a single such frame. Speech breaks that run at the pauses between
phrases. A one-off measurement of 2026-12-19 on the two natural monologues
among the corpus clips under `tests/voice-clips` (71 seconds, production VAD
settings) found 18 runs with a median of 1.7 seconds and a longest of 6.3, so
the bound is more than twice the longest run seen. The measurement is not in
the repository and no test checks the figures. The bound trades one error for
two smaller ones, both listed under the residuals. A Voice Session keeps no
onsets and is not affected.

### 5. The Butler opens the call

A silent Bot in a channel reads as broken, and the caller should hear what can
be asked.

- **The greeting is static text**, assembled in `internal/planvoice`, in German
  when the Campaign Language starts with `de` and in English otherwise: one
  sentence naming the Butler, one or two on what it can do, and two or three
  things the caller could simply say. It names only the capabilities whose
  chat tools the Butler is granted and the call does not withhold. The
  greeting of an open call never offers Scene preparation: nobody has spoken
  yet, so there is no exchange the GM alone asked for. If the grants cannot be
  read, a generic text is spoken.
- **It is spoken once**, when an allowed participant is in the channel, DAVE is
  ready (before that a playback would hang and hold the floor), both have held
  for a moment, nobody is in the middle of a sentence and nobody has just
  finished one (its transcript may still be on its way). If somebody speaks to
  the Butler first, there is no greeting. It is one TTS dispatch that a
  Barge-in can cut and the spend gate can refuse.
- **Presence is read from the voice-state cache.** Neither Discord client
  builder enabled that cache before, so it was always empty; both enable it
  now. In an open call a DAVE peer also counts as someone being present.
- **Delivery is tracked, not assumed.** A greeting counts as heard only once
  its audio started. Until then the addendum tells the model to begin its
  answer with one sentence on what it can help with. After a heard greeting, or
  the first answer of the call, it tells the model not to introduce itself
  again.
- **It is not stored.** A greeting is ceremony, and an assistant turn at the
  head of an empty thread would break the turn order providers expect.

### 6. What the thread records

- **User turns are what STT heard** from the allowed speakers, merged as
  described, at most 4000 characters each. A turn carries no speaker:
  `planning_message` has no such column and gets none. After an open call the
  thread does not say who said what.
- **Assistant turns are the generated text**, by the Stop rule of ADR-0062, not
  by the delivered-only rule of ADR-0012. An answer that finished generating is
  stored whole even when a Barge-in cut its audio. A Barge-in or a supersede in
  the middle of generation stores what had streamed. One before any text leaves
  the user turn without a reply, the state a failed typed exchange leaves. The
  loop's own history is unused; the Planning Thread is the record.
- **Not stored:** the greeting, the thinking cue, the fallback line, and what
  the model says before a tool call. That sentence is spoken, but the stored
  turn is the final round's text, as in the typed chat.
- **A thread an open call wrote to carries a permanent mark.** A Planning
  Thread used to be the GM's own prep and nothing else. After an open call it
  also holds other people's transcribed speech. The first exchange of a call
  that is open to everyone therefore sets the open-call mark on the thread
  (`planning_thread.open_call_speech`, migration 00070) before it stores what
  was heard. If the mark cannot be written the exchange fails: nothing is
  stored, the model is not called and the caller hears the fallback line. The
  mark belongs to the thread, not to a turn or a speaker. It is set once, the
  GM cannot clear it, and it ends only with the thread's deletion. It follows
  the call being open, not who spoke: an open call in which only the GM spoke
  marks its thread too. A typed exchange and a GM-only call never set it, and
  a typed exchange in a marked thread leaves it marked.
- **The mark gates the export.** An unmarked thread is exported with the
  Campaign Bundle whatever the History flag says (ADR-0053, format v3). A
  marked thread is exported only together with the History, whole and with its
  mark, and is otherwise left out of the bundle entirely, its title included
  (ADR-0053, format v6). The gate is the thread: the GM's own typed turns in a
  marked thread stay behind with it. An import restores the mark, so the
  destination gates the thread the same way.
- **The export reads the mark after the messages.** The export's reads share
  no snapshot, and an open call can speak in a thread for the first time
  while an export runs. A mark read before the messages would let that thread
  into an export without the History, or let it travel unmarked. The export
  therefore lists the threads, reads their messages, and then lists the
  threads a second time; gate, exported mark and title are taken from the
  second listing. This rests on the order of the call's two writes: the mark
  is stored before what was heard, so every message the export read was
  preceded by a mark the second listing sees. A thread that is missing from
  the second listing was deleted meanwhile and is left out. A thread created
  while the export runs is not in it. The cost is one more list query per
  export.
- **Duplicate Campaign does not copy a marked thread.** Duplicating exports
  without the History and imports the result, so a marked conversation stays
  behind, its title and the GM's own typed turns included. That follows from
  the gate and is intended. The Duplicate dialog says so, in English and
  German.
- **The GM is shown the mark.** The conversation list carries a "From an open
  call" badge on a marked thread ("Aus offenem Anruf" in German). The badge
  names what the conversation holds, not a call that is open now. The open
  conversation says in one line that it holds speech from an open call and is
  exported only together with the session history, and the export dialog says
  the same under its Session history option. The privacy policy states the
  rule. Erasing what somebody said in an open call means deleting the
  conversation; there is no speaker to delete by.

### 7. The Planning Voice Model

A call wants a fast model more than the typed chat does. The **Planning Voice
Model** is a third Tenant-level choice beside the voice LLM and the Planning
Chat Model: a provider (Groq or Anthropic) and a model, stored as one
`planning_voice_llm` Provider Config. Migration 00069 adds the enum value and
nothing else. With the open-call mark of section 6 (migration 00070, one
boolean column) it is the feature's whole schema footprint.

- **No choice means the Planning Chat Model**, through the unchanged `SelectChat`
  ladder of ADR-0062. `SelectPlanningVoice` is the one function the engine, the
  Configuration read (`effective_planning_voice_llm`, with source
  `PLANNING_CHAT` when there is no choice) and the model catalog share.
- **A choice that names no model runs the provider's voice default**, not its
  chat default: the reason to choose at all is the wait before the Butler
  speaks.
- **The choice stores no key.** It runs on the key a chat choice on the same
  provider would use: a key saved for the chat alone, else the Tenant's key in
  that provider's LLM slot, else the Platform Key. It never falls back to
  another provider.
- **Priced models only on the Platform Key**, checked on save and again on
  every exchange, as for the chat.
- It is saved, deleted and listed through the existing Provider Config
  procedures with the slot `planning_voice`.

### 8. Metering and gates

- **At the start:** the `paid` Rate Limit Class, headroom in the text quota
  (`max_text_bytes`, since a call appends planning messages; checked without
  the Tenant's quota lock, because the start writes nothing counted and waits
  on Discord for the channel check), and the allowance
  and Platform Spend Ceiling checks of a Voice Session start (ADR-0055,
  ADR-0069).
- **STT seconds and TTS characters** go to the call's spend meter and to a
  ledger of its own, flushed every 60 seconds and at the end, as `stt` and
  `tts` rows of the Usage Ledger.
- **LLM usage is metered per exchange**, as in the typed chat: each exchange
  opens an off-session metered call under the allowance gate and writes its
  `llm` row when it ends. It is also reported to the call's meter, so the
  Tenant's spend caps (ADR-0046) count the model. Neither ledger sees the
  other's components, so nothing is counted twice. The Usage Ledger has no
  call or thread dimension; the log lines carry both.
- **A cancelled exchange is estimated.** Providers report usage at the end of a
  completion. A superseded one never gets there, and its input is billed all
  the same. When a voice exchange is cancelled and the provider reported
  nothing, the engine records an estimate of the input tokens it sent, so the
  ledger, the call's meter and the allowance see it. This is the gap the
  ADR-0062 amendment of 2026-11-26 named. It is closed for voice exchanges
  only, where a cancel is the common path.
- **Spend caps apply per call.** The hard cap (the Tenant's, or what is left of
  the allowance when that is lower) ends the call. So does the **soft** cap. In
  a Voice Session it only refuses new turns while transcription goes on, but a
  call whose Butler no longer answers has no purpose.
- **A refusal that cannot recover ends the call:** the allowance or the
  Platform Spend Ceiling used up, or a Planning Voice Model without a usable
  key. Every other failure of an exchange is answered with the spoken fallback
  line. After the thinking cue the call brain speaks that line itself, because
  the voice loop counts the cue as speech of the turn. After part of an answer
  the turn ends without one.

### 9. How a call ends

The GM stops it from the Planning view (`stopped`). Otherwise it ends by
itself, with one of the stable `end_reason` codes: the Idle Close reasons
(`idle_no_audio`, `reconnect_churn`, `media_path_dead`, `resource_ceiling`),
`spend_cap_soft`, `spend_cap_hard`, `allowance_exhausted`,
`platform_budget_exhausted`, `planning_model_unavailable`, or `failed` with a
detail. A client treats a code it does not know like `failed`.

A call is enrolled in the Idle Close guard (ADR-0061) with the process window.
Because of the inbound filter, only the audio of allowed speakers marks it
active. A process shutdown drains running calls like Voice Sessions.

### 10. Three RPCs, and the web polls

`ChatService` gains `GetPlanningCall`, `StartPlanningCall` and
`StopPlanningCall`. They are GM-only through the guest gate, the first GM-only
procedures of that service: `planning.use` covers the typed chat only, and
there is no new Guest Right. Every string field carries a Field Cap and both
mutations have a limit row (ADR-0069).

The Planning view **polls**: the call's status every 2 seconds while one runs
and every 20 otherwise, and the thread's messages while a call runs on it. The
SSE relay (ADR-0014) is keyed by Voice Session id and fed from the process bus,
and a call has neither. A second push channel was not worth building for one
status line and a few rows a minute.

**The status says what the Butler is doing.** `PlanningCall.activity` is
`IDLE`, `THINKING` or `ANSWERING`. The server reports it; the web does not
derive it from the thread's rows.

- **Thinking** is counted by the call brain (`planvoice.Brain.Thinking`): at
  least one turn is between the moment its sentence was heard and the first
  text of its answer. The 600 ms debounce and the wait for a running exchange
  to unwind count, because to the caller they are the same silence. The
  thinking cue and the fallback line the brain speaks itself are not answer
  text and do not end it. A turn that is superseded, cut, refused by the rate
  cap or failed leaves the count when it returns.
- **Answering** is an open turn of the Butler that is not thinking: an answer
  is being generated or spoken, or the Butler speaks its opening line. The
  Manager follows the turns on the call's own bus, from `address.routed` or
  `speak.requested` to the turn's `turn.ended`, and waits for no audio.
  Thinking wins when a follow-up is heard while the last answer is still being
  spoken.
- **Idle** is everything else, and every call that is not `live`. A reported
  call always carries one of the three; the unspecified value means a server
  that reports no activity.

The Manager reads the brain's count when it renders the status, so nothing is
pushed. The Planning view shows "The Butler is thinking…" and "The Butler is
answering…" from this field, up to one status poll late, and only from a fresh
status: while the status read fails, or when the last answer is older than six
seconds, it shows the plain line of a running call. When the activity returns
to idle the view reads the thread again at once, without waiting for its next
poll.

**A screen reader hears the call's state and not the labels.** The call bar
has one status region that is there for as long as the call runs. Its text is
the state sentence (joining, waiting, in a call in a named channel) and changes
with the call's state and channel only. The thinking and answering labels sit
next to the region, outside any live region, and are not announced: they flip
with every exchange, and a screen reader speaking them would talk over the
Butler's answer in Discord. While a label is shown the state sentence is
hidden on screen and stays in the region. The first release added and removed
the region's role together with its thinking line, so the state sentence could
be announced again after every answer.

### 11. `all` Mode only

A call is hosted by the Manager inside the process that serves the web API.
That Manager exists only in `all` Mode. On a web-only or split deployment
`GetPlanningCall` reports `available = false`, the button is absent and a start
is refused (`voice_unavailable`).

Hosting a call on a Voice Instance would need a new kind of Voice Session
Intent carrying the thread and the open-to-all choice. A Voice Instance of the
previous release does not know that kind. During a rollout, after a rollback or
in a mixed fleet it would claim the intent and run it as a Voice Session, with
transcription, in a channel that was just told nothing is added to the
transcript. So this ADR adds no intent row and changes nothing on the claim
plane, and an older binary, which reads Provider Configs by a named Component,
does not see the one new kind of row.

This knowingly overrides the SaaS-first direction, under which the split
deployment is the case every feature is designed for (ADR-0057, ADR-0066).
Rollback safety was weighed higher for the first release. **ADR-0057 is flagged
for a follow-up:** an intent kind that an older Voice Instance refuses instead
of misreading, after which this section can be lifted.

## Considered and rejected

- **A mode flag on `voice_sessions`** — one more column and one Manager map.
  Every reader of Voice Sessions would then need a filter: the Session screen,
  the slash commands, the Recap and its session picker, the bundle export, the
  journal and appearance joins. One missed filter puts planning talk into a
  Transcript or a Recap, and an older binary would not know the column at all
  and would treat the row as a night of play.
- **An LLM-generated greeting**, fitted to the thread — it pays a model call at
  every start, the accidental ones and the calls nobody joins included, before
  anyone is present. With a thinking model it would often miss its moment and
  fall back to fixed text anyway, and it is a second prompt path to keep safe.
  The static greeting says what can be asked, which is its job.
- **A wake word**, that is, keeping the Butler Address-Only — nobody else can be
  meant in a call, short names are exactly what a recognizer mishears
  (ADR-0024), and saying a name before every sentence is not thinking out loud.
  The price is the supersede handling of section 4.
- **A per-speaker tool belt** in an open call, the GM's voice with every tool
  and other voices with fewer — rejected in the first release for three
  reasons: a merged exchange can hold text from several speakers, neither the
  engine nor the thread carries a speaker, and a Discord id on an audio stream
  is weaker evidence than a signed-in web request for a tool that overwrites
  data. The belt was narrowed per call instead. **Partly adopted on
  2026-12-19**, per exchange and failing closed (section 3): the Scene tools
  go to an exchange only when every fragment merged into it was the GM's. The
  first reason is met by carrying each fragment's speaker through the merge
  and judging the exchange as a whole, so a mixed exchange gets no Scene
  tools; there is still no belt that differs by speaker inside one exchange.
  The third is the evidence a GM-only call already rests on, with the full
  belt. The second stands in one half and is the residual: the engine is now
  told who spoke, the thread still is not, so what others said in earlier
  exchanges is replayed to the model without a speaker. The call brain covers
  the exchanges that did not complete by carrying their speakers (section 3);
  what was said in completed ones is the residual.
- **Extracting the admission checks out of `Manager.Start`** to share them — it
  would rewrite the Voice Session start path for a feature that must not touch
  it. The call's start carries a copy with a comment pointing at its twin, and
  `Manager.Start` changes by the two exclusion checks only.

## Known residuals

- **No quota check during a call.** The text quota is checked at the start.
  After that the 4000-character bound per utterance, the rate cap, the
  allowance, the spend caps and Idle Close bound what a call can append.
- **The idle window is the process one** (default 15 minutes); there is no
  shorter window per call. A forgotten call holds the Tenant's voice presence
  that long, and with the default process cap of 1 it holds everybody's.
- **The GM-only voice path cannot be covered by the live test bot**, which is
  not a GM. It is covered by unit tests and by the negative probe (the bot is
  not heard and gets no greeting); a human GM check belongs to a release. The
  same holds for a GM preparing a Scene in an open call. The checklist is in
  [voice-tests.md](../devs/voice-tests.md).
- **A typed exchange that is already streaming when a call starts on its
  thread is not stopped.** Its turns can interleave with the call's first ones.
- **A noise of 600 ms or more over a spoken answer still cuts it.** The gate
  reads voicing only, never a transcript. A laugh or a noise that lasts the
  whole confirm window while a sentence plays cuts the Butler, and because it
  opens no new turn the rest of the answer is not said. The exposure is now
  the time audio plays, not the thinking pause.
- **A sound that is still going when a sentence starts cuts on that sentence's
  first frame**, the thinking cue included, once it has lasted 600 ms and
  while its onset is no older than 15 seconds. A follow-up that is still being
  spoken is meant to do that, and its transcript then opens the turn that
  answers. A noise does it too, and then nothing is said.
- **Constant background noise no longer cuts after 15 seconds.** A sound that
  holds a Speaker Lane's VAD in its speaking state without a break (an open
  microphone with music or a fan, or in an open call a bot that plays music)
  cuts the sentences that start in its first 15 seconds. Once its onset is
  older than that, the next sentence's first frame drops it and nothing is
  cut; without the bound it cut every sentence of the call. This came with
  the bound and was not a goal of its own. A fresh onset or a resume from
  that lane while a sentence plays still arms a window as before.
- **A lost stop event still cuts sentences that start within 15 seconds.** An
  onset whose stop never arrives (the client dropped in the middle of a word,
  or its Speaker Lane was reaped while speaking) counts until it is 15 seconds
  old. A sentence whose first frame goes out in that time is cut, and the
  Barge-in names a speaker who is no longer talking. The cut cancels the whole
  turn, and since nobody is speaking no new turn opens, so that answer is
  lost. A further turn that starts inside the same 15 seconds is cut the same
  way. The first sentence that starts later drops the onset, as does a real
  stop that arrives first. The Segmenter still publishes no stop when it reaps
  a lane; that was left alone so a Voice Session behaves as before.
- **A speaker who voices for more than 15 seconds without a break is not cut
  on a sentence's first frame.** Their onset is taken for a lost one and
  dropped. The Butler talks over them until their next pause and resume, which
  arms an ordinary 600 ms window. The measurement behind the bound (section 4)
  found no run longer than 6.3 seconds, on two clips, once; no test repeats
  it, so a change of the VAD model or its thresholds calls for measuring
  again.
- **A Platform Admin can be deaf in their own call for a moment.** The call's
  predicate has no allowlist to fall back on. A Platform Admin whose own
  Tenant binding is not yet in the identity snapshot (the Tenant was founded
  less than a minute ago, or the load at boot failed) is not heard in their
  own GM-only call until the reload lands. The start asks the predicate once
  to begin that reload, and the inbound filter caches positive verdicts only,
  so they are heard as soon as it has loaded. For the same reason a Tenant
  with no bound operator has nobody who passes: a GM-only call there hears
  nobody, where the Butler's gate would still admit a Platform Admin.
- **In an open call, answered earlier words of others can steer a Scene
  write.** The thread stores no speaker, and every exchange replays the thread
  to the model. What somebody else said in an earlier exchange that completed
  is therefore in front of the model, unattributed, when the GM next speaks
  alone and the exchange has the Scene tools. Judged are the fragments of the
  current exchange and the speakers carried from the exchanges before it that
  did not complete (section 3), so a request that got no answer, or only the
  start of one, is not part of this residual while its call runs. The turns
  of an earlier call on the same thread are part of it, a request that call
  left unanswered included: the carry ends with its call, and nothing is
  carried into a typed exchange after it. The owner accepted the exposure to
  earlier turns on 2026-12-19.
- **The carry can withhold the Scene tools from an exchange that did not need
  it.** An exchange that failed before its user turn was stored is carried
  like one that failed after, and a turn the rate cap refused leaves the
  carried speakers in place, together with the speakers of fragments dropped
  for length before it (section 3). In both cases the GM's next exchange alone
  runs without the Scene tools once more than the rule requires. It says so,
  and the exchange after it has them.
- **The GM verdict of an open call can be one reload late.** The predicate
  serves its snapshot first and reloads it afterwards. The call brain starts
  that reload when a sentence is heard, 600 ms before the verdict is taken
  (section 3). A reload that takes longer, or fails, leaves one exchange
  judged against the old snapshot, so an operator who was unbound a moment
  ago can still get the Scene tools for it. "Fails closed" is bounded by the
  reload's latency for that case.
- **A silent tool round after spoken text reads as answering.** Thinking ends
  with the first text of the answer, which can be the sentence the Butler
  says before a tool call. The engine reports no start of a tool round, so the
  silence that follows shows "answering". The label on screen is also up to
  one status poll (2 seconds) late, and a thinking phase shorter than a poll
  may never be shown.
- **Threads an open call wrote to before this release are not marked, and
  neither are such threads that come in through an older bundle.** Nothing
  recorded which earlier call was open, so migration 00070 marks nothing, and
  a bundle of format v5 or older has no field for the mark, so its threads are
  imported unmarked. Such a thread carries no mark until an operator sets it
  ([saas-operations.md](../deploy/saas-operations.md), section 8). Until then
  it shows no badge, is exported without the History flag and is copied by
  Duplicate Campaign, while the privacy policy, the export dialog and the
  Duplicate dialog state the rule without that exception.
- **The Duplicate toast does not name the conversations left out.** The
  Duplicate dialog says before the copy that conversations holding speech from
  an open call are not copied. The message after it reports the copy and
  neither counts nor names what stayed behind.
- **The badge's explanation is a title attribute.** What "From an open call"
  means is a tooltip on the badge, which touch and screen-reader users do not
  get. The full sentence is shown above the messages once the conversation is
  open.
- **The call bar's announcements are verified in jsdom only.** The tests pin
  that the status region is one node with a permanent role whose text changes
  only with the call's state, and that the labels are outside it. What a
  screen reader announces through one exchange was not measured; the step is
  on the checklist in [voice-tests.md](../devs/voice-tests.md).
- **The mark and the user turn are two writes**, not one transaction. If the
  mark lands and the turn then fails to store, the thread is marked without
  holding open-call speech. That errs on the gated side, and there is no
  unmark.
- **A Planning Voice Model that loses its key is not reset.** A choice with an
  unpriced model borrows the Tenant's key; if that key is removed, every call
  ends with `planning_model_unavailable` until the GM changes the choice.

## Amendments made by this ADR

- ADR-0062: a voice surface on the one exchange path, a third model choice,
  the estimate for a cancelled voice exchange, and the open-call mark on a
  Planning Thread.
- ADR-0024: in a Planning Call the Butler is the sole Agent and not
  Address-Only; the gate predicate is chosen per call, and by default it is
  the Tenant's operator alone, without the Platform Admins.
- ADR-0027: in a Planning Call a Barge-in fires only while a sentence of the
  Butler is on the wire, with a 600 ms confirm window.
- ADR-0061: a Planning Call is enrolled in the Idle Close guard; only allowed
  speakers' audio is activity.
- ADR-0072: an open call gives the Scene tools only to an exchange the GM
  alone was heard for.
- ADR-0053: format v6. A Planning Thread an open call wrote to carries a mark
  and is exported only together with the History.

## Consequences

- A GM can prepare by talking, with the tools and the thread of the typed chat,
  and continue the same thread by typing afterwards.
- With the default process cap of 1, one Tenant's call blocks every other
  Tenant's Voice Session on that process until it ends. A shared deployment
  raises `GLYPHOXA_MAX_VOICE_SESSIONS` or accepts that.
- The Helm chart's default (`web.mode: web`) has no Planning Call; `install.sh`
  writes `web.mode: all`, which has.
- Both Discord clients now keep the voice-state cache: one entry per member in
  a voice channel of each Guild the Bot is in. The Session screen's member
  picker reads the same cache.
- The admission checks of a voice start exist twice until they are merged.

## Relationship to other ADRs

ADR-0062 (the engine, the thread and the chat model this builds on), ADR-0024
(the matcher, and the Butler's GM gate, which a call runs with its own
predicate), ADR-0027 (the Barge-in a call narrows to "audible now"), ADR-0061
(Idle Close), ADR-0046, ADR-0054 and ADR-0055 (caps, ledger and allowance;
ADR-0055 also for the Tenant's operator binding the call's predicate reads),
ADR-0069 (limit rows, Field Caps, the Platform Spend Ceiling), ADR-0065
(GM-only procedures, no new Guest Right; who a Platform Admin is), ADR-0068
(what the Audit Trail holds), ADR-0012 and ADR-0040 (the rules for a
Transcript, which a call never writes), ADR-0051, ADR-0066, ADR-0071 and
ADR-0072 (tape, Highlights, Stand-ins, journal, Web Search and the live Scene
are all absent in a call; ADR-0072 also for the Scene tools an open call
limits), ADR-0053 (the export, format v6), ADR-0004 and ADR-0031 (no new key,
two additive migrations), ADR-0014 (no SSE), ADR-0057 (the split deployment
this does not serve yet).

## Amendment: who is heard, Scenes in an open call, the open-call mark, Barge-in and activity (2026-12-19, #800)

This amendment closes four residuals the first release recorded and takes
back part of one rejection. The sections above are revised in place and read
as the current rule; this section says what changed and why. Section 11 is
unchanged: a call still needs `all` Mode.

- **"Only the GM" is the Tenant's operator, without the Platform Admins**
  (section 3). The first release used the Butler's GM gate of ADR-0024, which
  admits the Platform Admins in every Tenant, so a Platform Admin sitting in
  another Tenant's channel was heard by a default call there and transcribed
  into that Tenant's notes. A call now has a predicate of its own
  (`session.Deps.PlanningSpeakerForTenant`, wired to
  `auth.GMIdentity.IsOperatorOfTenant`) and no fallback to a wider gate. The
  Butler's gate in a Voice Session, the slash commands and the Transcript's GM
  label are untouched. The decision is "any GM of the Tenant". A Tenant has one
  operator today; once a Tenant can have several GMs, each of them is meant to
  be heard.
- **An open call no longer withholds the Scene tools from the GM** (section 3).
  Withholding them for the whole call made the GM choose between letting the
  table listen in and preparing a Scene by voice. The tools now go to an
  exchange when every fragment heard for it was the GM's, and to no other.
  This is the per-speaker tool belt the first release rejected, adopted per
  exchange and failing closed. The speakers of an exchange that did not
  complete are judged again with the next one, until one completes; a reply
  that was cut short does not count as completing. That the thread replays
  the answered earlier words of other speakers without attribution was
  weighed and accepted by the owner. The Butler's advice for a withheld Scene
  request is to ask again alone, or to type once the call has ended.
- **A thread an open call wrote to is marked, and the export honours the mark**
  (section 6). The first release exported every Planning Thread whatever the
  History flag said and stated that in the privacy policy. A marked thread is
  now exported only together with the History, in bundle format v6. The
  export takes the gate, the mark and the title from a second listing of the
  threads, made after it read their messages, so a call that speaks while an
  export runs cannot slip a thread past the gate. Duplicate Campaign exports
  without the History and therefore leaves a marked conversation behind; its
  dialog says so. The badge on a marked conversation reads "From an open
  call" ("Aus offenem Anruf"). Existing threads are not marked, because
  nothing recorded which earlier call was open, and threads imported from an
  older bundle are not marked either.
- **A Barge-in fires only while the Butler is audible** (section 4). The longer
  confirm window of the first release stopped a short backchannel in the
  thinking pause from cancelling the answer, but not a laugh or a noise of more
  than 600 ms. The gate now reads "a sentence is on the wire", so no sound
  cancels a silent pending answer; only a routed follow-up does. The window
  stays at 600 ms for a different reason: a noise over a playing sentence
  loses the rest of the answer. A voicing onset counts for 15 seconds without
  a refresh (`bargeOnsetMaxAge`), so an onset whose stop event was lost cannot
  cut every later sentence of the call. A Voice Session's Barge-in is
  unchanged.
- **The server reports what the Butler is doing** (section 10). The web guessed
  "thinking" from the thread's last row and stopped guessing after 90 seconds,
  so a question whose answer was cut showed "thinking" for a minute and a
  half. `PlanningCall.activity` replaces the guess, and the web shows a label
  for thinking and one for answering. Neither label is announced: the call
  bar keeps one permanent status region whose text is the call's state
  sentence.

The Scene tools and the addendum line can now differ between two exchanges of
one open call. The typed chat's stable prefix and the fixed voice instructions
stay the same; the tool list and the last lines of the system prompt change,
which can cost a provider's prompt cache for those exchanges.

A bundle exported by this release is refused by an older build as a newer
format. An older build on the new schema keeps working and never sets the
mark, so a rollback of the binary leaves the threads of its open calls
unmarked.
