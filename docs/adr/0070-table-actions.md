# Table Actions: the web surface of the Slash Commands

ADR-0010 put the GM's live controls in Discord and nowhere else. Twelve of them
exist today: `/roll`, `/say`, `/direct`, `/where`, `/standin`, and
`/glyphoxa use | start | end | mute | muteall | recap | search`. The console
grew buttons for some of them (Start and Stop, the mute rail, the Stand-in
switch, the transcript search box, a recap), but five had no way in from the
browser at all, because no RPC existed: rolling dice, making an NPC say a line,
setting a GM Directive, moving the Party Marker, and delivering a Recap to the
table by voice or as a post.

A GM who runs the session from the console therefore still needed a Discord
window open to steer it, and had to remember which control lived where.

## What this decides

### 1. The name: Table Action

The browser form of a Slash Command is a **Table Action** (CONTEXT.md).
"Slash Command" keeps its meaning: a Discord interaction registered by the Bot.
The console never calls the feature a "command". Typing `/roll 2d6` in the
browser is one way to run a Table Action, not a Slash Command.

The names, argument keys and keywords a GM types are the same English literals
Discord uses, in every display language: `roll say direct where standin use
start end mute muteall recap search`, the alias `stop` for `end`, and an
optional `glyphoxa` prefix. Titles, hints and results are translated.

### 2. One engine, two surfaces

`web/src/actions/` holds one engine: a registry of the twelve actions, a
tokenizer for the typed line, a binder that turns names into ids, completion
sources fetched only when a line needs them, and the executors. Two surfaces
use it:

- the **command palette**, in action mode when the query starts with `/`;
- the **Action bar** on the Session screen: tiles with real forms for Roll,
  Say, Direct and Where, a menu for the rest, and a typed line.

Every run goes through `ActionHost`, a provider mounted in the shell. It is the
only place a Table Action calls the API. The dedicated controls that already
existed stay, and share the host's mutations and caches, so a mute typed in the
palette and a mute clicked in the Voice panel patch one cache entry. Mounting
the host issues no request.

A typed line never opens a form or moves focus on its own; Enter on an
incomplete line of a form-backed action opens that form prefilled. There is no
two-way sync between the line and a form.

### 3. API: six additive SessionService procedures

| Procedure | Web form of | Needs a live Voice Session |
|---|---|---|
| `RollDice` | `/roll` | no, and no Campaign either |
| `Say` | `/say` | yes |
| `Direct` | `/direct` | yes |
| `SetPartyMarker` | `/where` | yes |
| `SpeakRecap` | `/glyphoxa recap`, voiced | yes |
| `PostRecap` | `/glyphoxa recap`, public text | no |

`GetSessionResponse` gains `party_marker`, so the console can show where the
party is after a reload. The other seven controls, and writing a Recap,
already had procedures (`SetActiveCampaign`, `StartSession`, `StopSession`,
`SetAgentMute`, `SetAllMute`, `SetStandIn`, `SearchTranscriptLines`,
`GenerateRecap`).

All six are State-changing: CSRF-checked, written to the Audit Trail
(ADR-0068) and rate-limited (ADR-0069; `RollDice`, `Say`, `Direct` and
`SetPartyMarker` are `write`, `SpeakRecap` and `PostRecap` are `heavy`). Every
request string carries a Field Cap: 1000 runes for a Say text and a Direct
note, 8000 for a Recap, 32 for a dice expression.

`RollDice` runs the built-in `dice` Tool (ADR-0028): the expression parser and
the bounds moved into `pkg/tool`, so `/roll`, the RPC and an Agent's Tool call
share one implementation. The result goes to the caller only.

`Say`, `Direct` and `SpeakRecap` act on the in-memory session. In the split
deployment they relay through `voice_session_controls` exactly like mute
(ADR-0057). The relay row is the text's transport to the hosting worker and
nothing more: it holds the text while the control is in flight, and the write
that settles the row blanks it. `SetPartyMarker` writes the session row and `PostRecap` calls
Discord's REST API, so neither needs the relay.

A Recap is never persisted, so the server holds no text to deliver: the browser
sends the text `GenerateRecap` returned back in `SpeakRecap` or `PostRecap`.
`PostRecap` re-checks that the channel belongs to the Tenant's linked Guild,
splits a long Recap into several messages, pings nobody, and remembers the
channel per Campaign like a Highlight share. `ListShareChannels` no longer
requires Highlights to be enabled, since a Recap post uses it too.

Refusals carry a machine-readable `Glyphoxa-Error-Reason` the console
translates: `dice_invalid`, `dice_out_of_range`, `agent_voiceless`,
`butler_voiceless`, `control_pending`, `channel_not_linked`,
`discord_post_failed`, `discord_post_partial`, beside the existing
`no_active_session`, `bot_token_missing` and `discord_not_configured`.

### 4. Authorization: GM-only, the dice roll included

All six procedures are in the guest gate's GM-only set (ADR-0065). A Campaign
Guest gets no Table Action: the host is not mounted for a guest, the palette
treats a guest's `/` as ordinary search text, the Session screen shows no
Action bar, and the server refuses each call again.

This overrides ADR-0010's "`/roll`: anyone" for the web. It stays true on
Discord, where anyone in the Guild may roll and the result is public. A web
roll is private to the caller, and the only web principals beside the GM are
Campaign Guests, whose rights are an explicit list (ADR-0065) that a dice roll
is not on. Guest rolls are left for later (decision 7).

### 5. Privacy: the spoken text and the Directive note are never logged

On the server, the text of a `Say`, the note of a `Direct` and the text of a
Recap are never logged and never echoed in an error message. The Audit Trail
row records identifier fields only (ADR-0068), so it holds the Agent id and
nothing of what was said. A `Say` line is spoken, so it reaches the Transcript
like any Agent line; that is its purpose. A GM Directive's note is never
persisted and reaches no Transcript (ADR-0059); the split deployment's relay
row carries it to the hosting worker and is blanked when the control settles
(decision 3).

In the browser, the GM Directive's note lives in the form's component state and
nowhere else: not in the URL, local or session storage, the typed-line history,
a query key, a toast, a tooltip or the console log. The mutation that carries
it (and the one that carries a Say text) is kept out of the mutation cache.
The history of typed lines stores a sanitised line, `/direct Bart turns:3` for
`/direct Bart lies about the key turns:3`. Of a Directive the host remembers
only who, for how many turns and when, and drops that when the session ends.

### 6. Deliberate web supersets

The web can do three things Discord cannot:

- `/mute <npc> off` un-mutes one NPC;
- `/muteall off` un-mutes all of them;
- `/start [channel]` starts the session in a named voice channel.

ADR-0010 kept un-muting off Discord because the web panel owned it; a web
surface that could mute but not un-mute would be the odd one out. The pickers
and completions bind ids, not names, so the duplicate-name refusals `/where`
needs on Discord cannot occur.

A Recap posted from the web always asks first. Whatever was typed, a dialog
names the session and the channel and says that everyone in it can read the
post; nothing is written or posted before the GM confirms.

### 7. Not in this slice

- Sharing a dice roll to Discord.
- A free `(x, y)` Party Marker from the web; the web places it on a Map or at
  a Pin.
- A marker token drawn on the map view.
- Dice rolls for Campaign Guests.

## Consequences

- An `Unavailable` answer with the reason `control_pending` means "not
  confirmed, may still happen": the hosting worker did not answer within
  `GLYPHOXA_VOICE_CONTROL_BUDGET`. The console reports it once, as
  unconfirmed, and never retries a Say, a Direct or a Recap read aloud on its
  own. A second try could make an NPC say the line twice.
- The recap delivery vocabulary is now on the wire for the web, as two
  explicit procedures. ADR-0010's "deliberately NOT in proto" still holds for
  Discord's option values; its amendment records the change.
- A Recap read aloud or posted spends no AI call when one was already written
  in that browser tab; otherwise the delivery writes one first, and the console
  says so before the GM commits to it.
- Two surfaces now run every control. The dedicated buttons and the Table
  Actions share hooks and caches, so they cannot drift apart in behaviour, but
  a new live control has to be added to the registry as well as to its screen.
- Results stay in the browser unless the Table Action says otherwise (a posted
  Recap). A GM who wants the table to see a roll still uses `/roll` in Discord.
- API additions only: no migration and no new configuration.

## Relationship to other ADRs

- **ADR-0010** (Slash command surface): amended, "Web surface (Table
  Actions)".
- **ADR-0059** (GM Directive): amended, "Settable from the web".
- **ADR-0060** (Maps and Pins): amended, "The Party Marker is writable from
  the web".
- **ADR-0028** (Tool framework, the `dice` Tool), **ADR-0057** (claim plane),
  **ADR-0065** (guest gate), **ADR-0068** (Audit Trail), **ADR-0069** (Rate
  Limits, Field Caps): used as they stand.
