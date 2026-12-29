# Scenes: a prepared place with its NPC line-up, switched live

A table moves between places. In the shop the shopkeeper talks, in the pub the
landlord and the regulars do, and the shopkeeper is not there to answer. Until
now every Character NPC of the Campaign was always present: whoever was named
answered, and continuation could carry a follow-up to an NPC the party had left
an hour ago. The GM's only tool was the mute, one NPC at a time.

This ADR adds the **Scene** (CONTEXT.md): a Campaign's prepared place with a
name, a short GM note and a line-up of Character NPCs. The GM prepares Scenes
between sessions and switches the live Voice Session between them. With a
Scene active, only its NPCs answer, and every other Character NPC is **off
scene**.

## What this decides

### 1. A Scene is campaign data; the live Scene is a session snapshot

Storage holds the prepared Scenes (migration 00068): `scene` (name, note) and
`scene_agent` (the line-up). Names are unique per Campaign, case-insensitively,
because `/scene` and the planning chat pick a Scene by name. Only Character
NPCs of the Scene's own Campaign can be members. The store checks that in the
write's transaction and refuses anything else, the Butler included. Deleting an
Agent drops it from every line-up; deleting the Campaign deletes its Scenes.

Bounds: a name is at most 80 characters, a note at most 600, a line-up at most
50 NPCs, and a Campaign holds at most 100 Scenes.

Which Scene is live is not stored. The switch reads the Scene once and keeps a
snapshot in the session Manager's memory, next to the mute set: the Scene's id,
name, note and members with their names. Editing or deleting the Scene later
does not change the running session. The snapshot dies with the session, and
every new Voice Session starts with no Scene, which means everyone is present.

Rejected: a `voice_session.scene_id` column. It would make the live state a
database read on the hot path, and it would turn a later edit of the Scene into
a live change nobody asked for.

### 2. Off scene is its own layer beside the mute

The hot path asks one question, `orchestrator.MuteView.Muted(agentID)`, and the
Manager answers it. With a Scene active the answer is yes for a manually muted
Agent and for every off-scene one. The two sets are kept apart:

- `GetSession.muted_agent_ids` reports manual mutes only.
- `GetSession.off_scene_agent_ids` reports the scene layer, and
  `GetSession.active_scene` the Scene (id, name, members).
- Ending the Scene unmutes nobody the GM muted by hand, and a manual unmute of
  an off-scene NPC does not bring it into the Scene.

The Butler and Stand-ins are never affected: the off-scene set is built from
the voiced roster without the Butler (the same chokepoint the mutes use), and a
Stand-in is not an Agent. `/say` still works for an off-scene NPC, because
DirectSpeech never consults the mute view: the GM can puppet anyone.

### 3. The switch takes effect at once

A switch publishes one bus event, `voiceevent.SceneChanged` (scene id, name,
member ids, off-scene ids), and no `MuteChanged`. Three things follow from it:

- The address matcher reconciles its roster from the mute view, as it does on
  a mute, so an off-scene NPC is no longer a continuation target.
- `MuteCut` cuts a speaking or pending turn of an NPC that just went off scene,
  ending it as a mute ends it (`TurnEndMute`). The event carries, beside the
  whole off-scene set, only the ids the switch newly took off scene
  (`NewlyOffAgentIDs`: the new set minus the previous one), and the cut reads
  that. An NPC that already was off scene and speaks because the GM made it
  (`/say`) keeps the floor through a switch that leaves it off scene.
- The transcript relay forwards it to the Session screen as an SSE frame with
  `event: scene` and the JSON keys `scene_id` (empty when the Scene ended),
  `name`, `agent_ids` and `off_scene_agent_ids`. The lists are always arrays.
  It rides the replay ring like the mute frame and adds no transcript line.

### 4. The NPCs are told where they are

The Scene reaches the prompt through the location slot of the volatile Hot
Context tail (ADR-0059), so the stable prefix stays untouched. An NPC in the
Scene reads that it is in the scene, the note, and who else is there. The
Butler, which is never a member, reads which Scene it is and which NPCs are in
it. Both read that every other NPC is elsewhere and cannot hear or answer. A
Party Marker clause (ADR-0060) follows on the next line. Names are clipped to
40 characters and at most 12 are listed.

This needs more room than the one clause ADR-0059 sanctioned:
`agent.MaxLocationChars` rises from 160 to 1500 runes. The Party Marker clause
inside it keeps its own 160-rune bound.

### 5. Three surfaces drive the switch

- **Web:** `SessionService.SetScene` (scene id, or empty to end the Scene),
  modelled on `SetStandIn`. The refusals carry the `Glyphoxa-Error-Reason`
  header: `no_active_session`, `control_pending` for an unconfirmed relay, and
  `scene_not_found`.
- **Discord:** `/scene scene:<name>`, GM-only and answered ephemerally, like
  `/where`. It autocompletes the Campaign's Scenes, and the word `none` ends the
  Scene, the keyword `/where` uses to clear the Party Marker. The confirmation
  names the NPCs present, each name clipped to 40 characters, at most 12 of
  them followed by "and K more", so it fits one Discord message. When the
  switch was relayed and the Scene or a member could not be named, it confirms
  the switch without a list rather than claim nobody is present.
- **Split deployment:** the web tier relays the switch to the hosting worker
  through `voice_session_controls` with the new kind `scene` (the column is
  free text, so no migration). The row's agent id carries the scene id, and
  the result ids carry the off-scene ids. A worker refusal travels as the fail
  code `scene_not_found`. The web tier names the result itself from storage,
  the way the worker builds its snapshot: the Scene's members that are voiced
  Character NPCs, minus the off-scene ids, in name order.

Every switch is audited like any other live control: the policy interceptor
records the procedure and the `scene_id`.

The CRUD lives on `CampaignService` (`ListScenes`, `CreateScene`,
`UpdateScene`, `DeleteScene`), GM-only through the guest gate. Its refusals also
carry a reason: `scene_name_blank` and `scene_name_reserved` (both messages
keep the word "name"), `scene_name_taken`, `scene_agent_invalid` (an id that is
not a Character NPC of the Campaign) and `scene_not_found`.

The name `none` is reserved, in any case and with surrounding space ignored:
it is the word that ends the Scene on Discord and in the Table Action, so a
Scene carrying it could never be switched to by name. Storage refuses it as an
invalid Scene (`ErrSceneNameReserved`), which `CreateScene` and `UpdateScene`
answer as InvalidArgument with `scene_name_reserved`, `prepare_scene` reports
back to the model, and the bundle import treats like any other invalid Scene.

### 6. The planning chat prepares Scenes

The chat belt (ADR-0062) gains two tools:

- `list_scenes` reads the prepared Scenes and the Campaign's NPC cast.
- `prepare_scene` creates a Scene, or updates the one of the same name, from a
  name, a note and NPC names. On an existing Scene a note or NPC list that is
  given replaces the stored one, one that is left out is kept, and an explicit
  empty note or empty list clears it, so a call that only changes the line-up
  does not wipe the note. Names resolve case-insensitively against the
  Character NPCs; an unknown or ambiguous name is reported back to the model
  and left out. The reply lists what the Scene holds after the save.

Migration 00068 grants both on the chat surface to every existing Butler and
puts them in the auto-Butler trigger, the way 00067 granted `web_search`. No
tool switches the live Scene; that stays the GM's act.

A Campaign Guest's exchange never carries the two tools, whatever its rights:
Scenes are GM-only, and `prepare_scene` writes directly rather than through a
review queue.

### 7. The Campaign Bundle carries Scenes (format v5)

The bundle gains a `scenes` section: name, note and members as Agent refs,
which the import remaps. A member ref the bundle does not carry, or one that is
not a Character NPC, makes the bundle invalid. The section is `omitempty`, so
v1 to v4 bundles stay valid and import unchanged. The import result counts
`scenes`.

## Decided differently from a first sketch

- **No Plan Limit for Scenes.** A new `max_scenes` resource would touch limits,
  billing, the web and the docs for a row that costs nothing. Scenes are capped
  per Campaign in storage instead (100), so `max_campaigns` bounds them.
  `CreateScene` is listed as quota-exempt with that reason.
- **The split web tier reports no active Scene, and says so.** The switch
  relays, but `GetSession` on a split web tier cannot read the worker's memory,
  so `active_scene` is unset and `off_scene_agent_ids` is empty there. This is
  the known gap the mute set already has (#503). `GetSessionResponse.scene_known`
  tells the two empty answers apart: it is true exactly when a Voice Session is
  active in the request's Campaign and the scene layer comes from a control
  that holds it (the in-process Manager), so an unset `active_scene` then means
  no Scene is active. It is false when idle and on the split web tier, where
  the web keeps what it last learned from a `SetScene` answer or the SSE frame
  instead of reading the empty layer as "no Scene". The read reports this
  through the `SceneControl` seam, not by the control's type. The SSE frame
  still reaches the browser, so a page that stays open follows the switch.

## Amendments made by this ADR

- ADR-0059: the location slot may carry the Scene clause, and
  `MaxLocationChars` is 1500 runes.
- ADR-0053: format v5 adds Scenes.
- ADR-0062: two Scene tools join the chat belt, withheld from guests.

## Consequences

- A GM can prepare a session as a list of places and switch between them in
  one step instead of muting NPCs one by one.
- An off-scene NPC cannot be reached by name or by continuation. The GM can
  still make it speak with `/say`.
- The scene clause costs prompt tokens on every turn while a Scene is active:
  at most about 1500 characters, usually a few hundred.
- A Foundry "scene" stays a Map (ADR-0067). The two words name different
  records; CONTEXT.md flags the ambiguity.

## Amendment: an open Planning Call withholds the Scene tools (2026-12-19, ADR-0074)

Section 6 keeps `list_scenes` and `prepare_scene` out of every Campaign Guest's
exchange. A Planning Call (ADR-0074) that the GM opened to everyone in the
voice channel is the second such case: `prepare_scene` writes without a review
queue, and an open call takes instructions from voices nobody authenticated.
Its exchanges carry the same mark (`planchat.WithoutScenes`), and its greeting
does not offer Scene preparation. A GM-only call keeps both tools.

## Amendment: in an open Planning Call the Scene tools go to the GM's own exchanges (2026-12-19, #800, ADR-0074)

The amendment above withheld `list_scenes` and `prepare_scene` from every
exchange of a Planning Call the GM opened to the voice channel. That made the
GM choose between letting the table listen in and preparing a Scene by voice.
The tools are now decided per exchange (ADR-0074, section 3): an exchange of an
open call carries them only when every speech fragment heard for it was said by
the Tenant's GM, which in a call is the Tenant's operator and no Platform
Admin. A speaker the voice loop could not attribute is nobody, a call without
the predicate has no GM, and a fragment of somebody else that was merged in or
dropped for length withholds the tools from that exchange. The speakers of an
exchange that did not complete count for the next one too, until one exchange
completes: an exchange that failed or was cut leaves its request in the
thread unanswered, or with the cut-off start of an answer, and the next
exchange replays it. So a player's Scene request whose refusal the GM
interrupted does not reach the tools through the GM's next sentence. Every
other exchange carries the guest mark (`planchat.WithoutScenes`) as before,
and its prompt tells the Butler to say that in an open call a Scene is
prepared only when the Game Master alone asked for it, and to suggest that
the Game Master asks again on their own or prepares the Scene by typing once
the call has ended. The greeting of an open call still does not offer Scene
preparation, and a GM-only call keeps both tools in every exchange.

The reason for withholding has not changed: `prepare_scene` writes without a
review queue. What the rule does not cover is the thread itself. It stores no
speaker, so words another person spoke in an earlier exchange that completed,
or in an earlier call on the same thread, are replayed to the model,
unattributed, when the GM next speaks alone and the exchange can write a
Scene. The owner accepted that on 2026-12-19; it is listed under ADR-0074's
residuals. A Campaign Guest's typed exchange is unaffected and never carries
the two tools.

## Amendment: Scene Backdrops, Guest Live Transcript & Discord Auto-Post (2026-12-29)

A prepared Scene can now optionally link an existing visual asset of the same
Campaign as its backdrop — no separate image upload is introduced — and the
active Scene's backdrop is surfaced live to GMs, to Campaign Guests watching
the live transcript, and optionally to a configured Discord text channel.

### 1. Backdrop link schema (migration 00082)

`scene` gains two nullable columns, `backdrop_map_id` and `backdrop_node_id`,
mutually exclusive (`CHECK (backdrop_map_id IS NULL OR backdrop_node_id IS NULL)`),
each bound to the same Campaign via composite foreign keys
(`(backdrop_map_id, campaign_id) REFERENCES campaign_map (id, campaign_id) ON DELETE SET NULL (backdrop_map_id)`
and `(backdrop_node_id, campaign_id) REFERENCES kg_node (id, campaign_id) ON DELETE SET NULL (backdrop_node_id)`).
Deleting a linked Map or Wiki Node clears only the backdrop reference without
removing the Scene.

- `Scene` reads join `campaign_map` and `kg_node` to expose lightweight
  metadata (`has_backdrop`, `backdrop_rev` derived from `blob.ServeETag` so
  raw blob keys / tenant IDs never leave the server).
- `ActiveScene` (in memory and on the wire) and the SSE `scene` frame carry
  only `has_backdrop` and `backdrop_rev` — **never raw image bytes**.
- `CreateScene` / `UpdateScene` refuse mutually exclusive, unparsable, or
  foreign-campaign backdrop IDs with `CodeInvalidArgument` and
  `Glyphoxa-Error-Reason: scene_backdrop_invalid`.
- The Butler's `prepare_scene` tool preserves any existing `backdrop_map_id`
  or `backdrop_node_id` when updating a Scene by name.
- Campaign Bundles advance to **format v9** (omitempty `backdrop_map_id` /
  `backdrop_node_id` on `Scene`, remapped to fresh Map/Node IDs on import;
  guild-specific Discord channel IDs are never exported).

### 2. Authenticated backdrop byte mount & Guest live transcript

- `GET /api/v1/scenes/{id}/backdrop` (mounted with `TenantRequired`,
  `GuestWith(RightTranscriptsRead)`, `CampaignScope: true`) streams the linked
  Map image or Node portrait directly from the blob store via `blob.Serve`
  with sandboxed CSP (`default-src 'none'; style-src 'unsafe-inline'; sandbox`),
  strong `ETag`, `Last-Modified`, and `Cache-Control: private, max-age=300`
  when `?v=` matches the current `backdrop_rev` (`private, no-cache` otherwise).
  Conditional `If-None-Match` requests answer `304 Not Modified` without
  reading bytes from Postgres.
- **GMs** may fetch the backdrop for any Scene in their scoped Campaign.
- **Campaign Guests with `transcripts.read`** may now follow a live Voice
  Session in real time via:
  - `SessionService.GetSession` (strictly pinned to `guest.CampaignID`;
    redacts `VoiceSession.end_reason`; returns only `active`, redacted
    `session`, `active_scene` with `{id, name, has_backdrop, backdrop_rev}`
    and empty `agent_ids`, and `scene_known`; omits all GM-only fields).
  - `GET /api/v1/sessions/{id}/events` (SSE) and `GET /api/v1/sessions/{id}`
    (snapshot): default-deny guest frame filter admits ONLY `status`, `line`
    (with `speaker_id` stripped), and `scene` (with `agent_ids` and
    `off_scene_agent_ids` cleared), dropping `mute`, `standin`, `spendcap`,
    and `connection`.
  - `GET /api/v1/scenes/{id}/backdrop`: serves bytes ONLY when `{id}` is the
    currently active Scene of the live Voice Session in `guest.CampaignID`
    (`404` otherwise, so guests cannot enumerate prepared scenes, maps, or
    nodes and need neither `maps.read` nor `wiki.read`). When a GM explicitly
    attaches a `gm_private` Map or Node as a Scene's backdrop and activates
    that Scene live, the image bytes are served to the live session's guests
    without exposing the underlying Map/Node ID or metadata.
- To support split-mode web tiers (`-mode web` + `-mode voice`) without adding
  any database read to the voice audio/LLM hot path, `voice_sessions` carries
  a nullable read-model column `active_scene_id` updated only on manual GM
  scene switches (mirroring `voice_session_standin`).

### 3. Automatic Discord posting on Scene switch

`campaign.scene_discord_channel_id` (optional per-Campaign Discord text
channel snowflake, editable via `UpdateCampaign`, blanked on Guest reads)
enables automatic scene announcements:

- `UpdateCampaign` validates snowflake format and verifies channel ownership
  against the Tenant's linked Discord guild (ADR-0057 central-bot-token
  boundary) whenever a non-empty channel is configured.
- Hooked inside `LiveSession.SetScene` on the hosting `session.Manager` (so
  every entry point — Web `SetScene`, Discord `/scene`, Voice Desk, Command
  Palette, Butler `switch_scene`, and split-mode relayed controls — fires
  identically once).
- Posts asynchronously on a detached 10-second timeout context (cancelled on
  subsequent switches or session end) ONLY when switching to a different
  non-empty Scene that has a resolved backdrop image and a configured channel.
  Re-selecting the already-active Scene, switching to a backdrop-less Scene,
  or ending the Scene (`""`) does not post.
- Defensively re-verifies linked-guild channel membership before uploading,
  enforces `discordshare.MaxUploadBytes` (8 MiB — oversize images are logged
  at `WARN` and skipped), and sends a strictly spoiler-free caption
  (`**Scene: <name>**`, no GM note, no NPC line-up, all mentions suppressed).
