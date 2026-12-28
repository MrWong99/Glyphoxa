# GM quickstart: from clone to a talking Character NPC

This guide walks a **GM** (who, in a v1.0 self-host deployment, is also the
**Operator**) from a fresh clone to a live **Voice Session** with one **Character
NPC** speaking in a Discord voice channel.

It is the *game-running* guide. Two neighbours it deliberately does not duplicate:

- [docs/configuration.md](configuration.md) — every environment variable, the
  `.env` template, the Discord-OAuth app registration, the operator allowlist,
  and the boot posture. **Step 1 delegates to it entirely.**
- [docs/agents/live-npc-run.md](agents/live-npc-run.md) — a *developer* runbook
  for the `voice`-only loop (`-hardcoded` NPC, cassettes, audio-pipeline
  debugging). Reach for it when the audio misbehaves, not when you want to play.

Architecture context: [docs/architecture.md](architecture.md).

Vocabulary (Mode, Operator, GM, Bot, Guild, Voice Session, Butler, Character NPC,
Provider Config, BYOK, Slash Command, Knowledge Graph, Transcript Line, Address
Detection) is defined in [CONTEXT.md](../CONTEXT.md).

**Order matters.** Each step below is a precondition of the next. The end state:
you speak into a Discord voice channel and an NPC answers out loud.

---

## 1. Setup: build, migrate, seed, first login

Follow [docs/configuration.md](configuration.md) §1–§7 end to end. It covers
prerequisites, `.env`, the build, the schema, the Discord OAuth app, the operator
allowlist, and the first login. This section only calls out what a GM must know
while doing it.

### Modes

The binary runs one **Mode** at a time ([ADR-0005](adr/0005-single-binary-modes-no-audio-rpc.md)):
`voice` (Discord voice loop), `web` (console + admin API), or `all` (both, in one
process — audio never crosses a process boundary).

**A GM wants `all`** — and it is the default, so a bare `glyphoxa` runs it (and
auto-applies migrations at startup). `web` alone serves the console but registers
no **Slash Commands** and cannot join voice; it needs a pool of `voice` workers
(the hosted split deployment, [ADR-0057](adr/0057-shared-voice-worker-pool-multi-tenant.md)).

The binary must be the **voice-capable build**: `make build-live` (or the
container image). A plain `make build` / `go build` links stub Opus and DAVE code
— it serves the console, but every Voice Session fails. Check with
`./bin/glyphoxa version`: it must report `opus codec: true, dave: true`; a stub
build also logs a `stub voice build` WARN at boot.

```sh
./bin/glyphoxa            # -mode all is the default
```

### Schema and demo data

```sh
./bin/glyphoxa migrate up     # apply the schema; `migrate status|version|down` also exist
./bin/glyphoxa seed           # optional: idempotent demo Tenant + Campaign + Character NPC
```

`migrate up` needs `$GLYPHOXA_DATABASE_URL` (or `$DATABASE_URL`). `seed`
additionally needs `$GLYPHOXA_SECRET`, and fails loudly without it.

`seed` is optional. It gives you a ready-made Campaign (**Glyphoxa Demo** /
**The Prancing Pony**) with one Character NPC to try voice with. The voice loop
voices whichever Campaign is **Active** when the session starts (§5a): its
Character NPCs plus its **Butler** (`loadCampaignNPCs`,
`internal/wirenpc/agentspec.go`, #323).

The console offers **Create your first campaign** on the Configuration screen
when no Campaign exists yet (it mints the Campaign and its **Butler**); add a
Character NPC to it (§4a) and it is ready for voice.

### First login is allowlist-gated

The console is Discord-only OAuth, and the operator allowlist is the **single
gate** ([ADR-0041](adr/0041-operator-allowlist-access-policy.md)). There is **no
trust-on-first-use**: a Discord User whose snowflake is not in
`GLYPHOXA_OPERATOR_IDS` is **rejected before any session or Tenant write** and
bounced back to the login screen, which shows:

> This Discord account isn't on the operator allowlist for this instance.

So put your own Discord snowflake in `GLYPHOXA_OPERATOR_IDS` *before* the first
login — you cannot enrol yourself by logging in. Every non-dev `web`/`all` boot
also runs a **session revocation sweep**: sessions belonging to a Discord User no
longer on the allowlist are deleted at startup. Removing a snowflake and
restarting therefore ends that person's access immediately.

The allowlist is for **you** — everyone on it is a Platform Admin. To let
another GM run their own table on your instance, admit them from the **Admin**
screen instead (an Access Grant or an invitation link; see
[configuration.md, *Managing access*](configuration.md#managing-access)); the
sweep leaves people admitted that way signed in.

Open `http://127.0.0.1:8080`, click **Continue with Discord**, approve the
consent screen. You land on the **Configuration** screen (titled *Providers*).

The console has three screens, reachable from the left sidebar:
**Configuration**, **Campaign**, **Session**. The topbar carries the
Active-Campaign switcher.

---

## 2. Invite the Bot to your Guild and pick the voice channel

All of this happens in the **Discord connection** card on the **Configuration**
screen.

### 2a. Save the Bot token

The **Bot token** row is a write-only secret: paste the token, press **Save**.
Once saved it shows `••••••••` plus a **Replace** button — it is never read back.
When the Bot logs in successfully the row also shows `Connected as <bot tag>`.

The **Bot** is one Discord bot identity shared by the whole deployment. If
`DISCORD_BOT_TOKEN` is set in the environment, it is the fallback; the token saved
here is authoritative.

### 2b. Authorize the Bot into the Guild

At the foot of the Discord card is **Add Glyphoxa to your server**. Click it. It
opens Discord's bot-authorization URL, built client-side from the server-provided
Discord application id — the same OAuth app that backs your login
([ADR-0047](adr/0047-discord-invite-resolver-bot-authorization.md)).

The URL requests scope `bot applications.commands` (the second scope is what makes
the `/glyphoxa` Slash Commands appear in a freshly added Guild) and the minimum
permissions a voice Bot needs: **View Channel + Connect + Speak**.

Two things to know:

- **This is a separate, prerequisite step from saving the IDs.** Neither pasted
  link format below joins the Bot. Until the Bot is a member of the Guild, a
  Voice Session cannot join voice.
- If `DISCORD_OAUTH_CLIENT_ID` is unset the button is disabled with a note saying
  so — the link cannot be built.

### 2c. Fill the Guild ID

The Configuration screen links the **Guild** only — the voice channel a session
joins is picked on the **Session** screen (step 5), where a **Default Voice
Channel** can also be saved.

The **Paste a Discord link** field takes either format:

| You paste | What happens |
|---|---|
| A **channel link** (`https://discord.com/channels/<guild>/<channel>`, from Discord's *Copy Link*) | Parsed in the browser, no network call. The Guild ID fills instantly. |
| An **invite link** (`discord.gg/<code>` or `discord.com/invite/<code>`) | Parsed in the browser to a bare invite code, then resolved server-side (with the decrypted Bot token) to the Guild. The Guild ID fills and a confirmation names the resolved Guild. |

Invite-resolution errors are specific:

| Message | Meaning |
|---|---|
| *That invite looks invalid or expired.* | Discord does not know that code. |
| *…the Bot is not a member of that server…* (plus a pointer back to **Add Glyphoxa to your server**) | Step 2b hasn't happened yet, or was done for a different Guild. |
| A precondition message about the token | No Bot token is saved yet — do step 2a first. |
| *Couldn't read that link…* | Not a Discord channel or invite link. |

A failed resolve leaves the field and any previously resolved confirmation
untouched.

You can also type the Guild snowflake directly into **Guild ID** (Discord →
Settings → Advanced → Developer Mode, then right-click → Copy ID).

Press **Save Discord settings**. The button stays disabled until the Guild ID is
non-empty. Saving the token and saving the Guild are independent writes, so
replacing the token never clobbers the Guild.

When a Bot token and a Guild are both configured, the Bot registers its Slash
Commands **per-Guild** at boot (and re-registers when you next save Discord
settings). They appear even with no Voice Session running.

---

## 3. Provider keys, health badges, and spend caps

Still on **Configuration**.

### 3a. BYOK provider keys

v1.0 is **BYOK** — you supply the credentials. The **Provider keys** section holds
two **Provider Config** rows:

| Row | Component | Where to get the key |
|---|---|---|
| **Groq** (LLM) | the Agent's reasoning | <https://console.groq.com> |
| **Anthropic** (LLM) | the Agent's reasoning, as the alternative to Groq | <https://platform.claude.com> |
| **ElevenLabs** (Speech) | STT **and** TTS | <https://elevenlabs.io> |

Paste and **Save**. Each secret is sealed server-side with `$GLYPHOXA_SECRET` and
never read back; the row switches to `••••••••` + **Replace**. If
`$GLYPHOXA_SECRET` is unset the save is *rejected* and the row shows
`Couldn't save: …` — the key was **not** stored.

You need **one** of the two LLM rows, not both. The line above the rows —
*Voice model in use: Groq / openai/gpt-oss-120b (platform default)* — says which
LLM a session started now would run: your own choice, or the deployment's
default when you have made none. The row in use carries an **In use** badge and
is the one whose health is checked; the other reads **Optional**. Saving a key
into a row puts you on it — the row not in use says so under its key field —
and **Use for voice** on the other row switches back without re-entering its
key.

Both LLM rows carry a **model** combobox listing that provider's live catalog.
With your own key it accepts a typed model id that is not in the catalog. On
the platform's key (the row reads **Included**) only models with a known price
are listed and accepted, so what you are metered matches what the model costs.
Leave the model alone and the row runs the default (`openai/gpt-oss-120b` on
Groq, `claude-haiku-5-5` on Anthropic) for voice, recaps and drafts — and for
the planning chat too, unless you give the chat a model of its own (below).
Change the model on an already-saved key and a **Save model** button appears;
it re-seals the existing key untouched.

#### Planning chat model

Below the key rows, the **Planning chat** card decides which model answers the
Butler's planning chat. It is a choice, not another key:

- **Same as voice** (the default) — the chat uses whatever your voice model
  is. Nothing to set up.
- **Groq** or **Anthropic** — the chat gets its own provider and model while
  voice stays exactly as it is. Each option says what it would run on: *your
  key* (you already saved a key for that provider above — it is reused, you do
  not paste it again), *included* (your plan covers it) or *needs a key*.

The line **Answers with …** always states what is in effect right now, and on
which key. Pick a provider, optionally a model, and **Save chat model**. Leave
the model alone and the chat runs that provider's chat default
(`claude-sonnet-5-5` on Anthropic); `claude-opus-5-5` is the step up. On an
included key only models with a known price are offered.

A key field appears only when the chosen provider has no key yet, or behind
**Use a separate key for the chat**. A key entered there is used for the
planning chat only and never changes your voice model. Going back to **Same as
voice** removes that key again — the card says so before you save.

The planning chat itself shows the same answer under its message box
(*Answering with Anthropic · claude-sonnet-5-5*), with a **Change** link back
to this card.

### 3b. Health badges

Each row's badge reads:

| Badge | Meaning |
|---|---|
| **Key needed** (amber) | No key saved for this Provider. |
| **Healthy** (green) | A key is saved. Shown *immediately*, from key presence. |
| **Degraded** (red) | An asynchronous live test-call failed. Hover for the detail. |

The badge never blocks page load: it starts from key presence and downgrades only
once the real test-call (an ElevenLabs voices fetch, a Groq ping, a live Discord
login) comes back bad. A **Degraded** ElevenLabs badge means voices and speech
will fail in a Voice Session — fix it before starting one.

### 3c. Spend caps

The **Spend caps** card takes two USD figures, per Voice Session
([ADR-0046](adr/0046-spend-meter-price-map-cap-mechanics.md)):

- **Soft cap** — once estimated spend crosses it, no *new* Agent turns are taken.
  In-flight replies finish; transcription keeps running.
- **Hard cap** — the Voice Session ends cleanly. Must be ≥ the soft cap.

Leave a field blank to disable that cap. **Changes apply to the next Voice
Session**: caps snapshot at session start.

Every figure the console shows is an **estimate**, not a billed amount. Spend is
accumulated from provider-reported usage where available and from documented
fallback estimates otherwise (token counts, TTS characters, STT audio seconds —
[ADR-0045](adr/0045-provider-usage-metering-estimates.md)); prices are code
constants with an unknown-model fallback. Treat them as a guard rail, not
accounting. When a cap is reached the **Session** screen shows a banner with the
estimated spend.

---

## 4. Create a Character NPC on the Campaign screen

Open **Campaign** in the sidebar. It has two views, chosen with the segmented
control beside the title: **Cast** and **Knowledge**.

### 4a. Cast — the roster

The roster lists the **Butler** first (gold badge, role locked, cannot be deleted
— exactly one per Campaign) then every **Character NPC**, each with the name of
its voice. **+ Add NPC**, above the list, opens the **New NPC** dialog: a
**Name** (the one required answer), a role, an optional one-line **Concept** and
an optional voice. Nothing is created until you press **Create NPC**; the new
NPC is then selected. If you gave a concept, a Persona is drafted from it and
placed in the editor as an *unsaved* draft for you to review.

A warning sign on a roster row means that NPC is not session-ready; hover or
focus the row to see what is missing (no voice, no personality, no linked or an
empty wiki entry, no facts in reach). The line above the list sums it up ("5
NPCs · 2 need attention") and its second half filters the roster to those NPCs.
The **Readiness** segment at the top shows the same checks for the whole cast:
"X of Y NPCs ready", a to-do list of the NPCs that need attention, and every
check as a link to where it is fixed.

> **In a Voice Session the Butler answers only the GM, and only by name.** It is
> required and undeletable ([ADR-0009](adr/0009-single-agent-table-auto-butler.md)), and it is
> loaded into every Voice Session as an **Address-Only** Agent: it replies when
> the GM names it out loud and stays silent for everyone else (the GM gate,
> [ADR-0024](adr/0024-address-detection-deterministic-fuzzy-chain.md) amendment).
> It also answers the planning chat in the console, typed or by voice in a
> Planning Call, where it needs no name ([ADR-0074](adr/0074-planning-call.md)).
> `/roll` is answered by the built-in `dice` Tool directly, not by the Butler.

The editor pane on the right holds:

- **Name** and **Title** — the Title is a subtitle ("the innkeeper"). The Name is
  what **Address Detection** fuzzy-matches when a player says it out loud.
- **Also answers to** — the Agent's aliases: nicknames, titles and the spellings
  speech-to-text tends to produce ("Meera" for Mira). Type one and press Enter.
  Address Detection matches them like the Name, and `/glyphoxa mute` resolves
  them. The Butler has them too.
- **Only answers when called by name** (Address-Only) — when on, this Character
  NPC replies only when addressed by name; it is excluded from Address
  Detection's last-speaker and single-NPC fallbacks. The Butler's switch is
  forced on and disabled: it is always Address-Only.
- **Persona** — Markdown describing personality, backstory and speech style. It is
  injected into the Agent's LLM prompt. This is the single biggest lever you have
  on how the NPC sounds; write a paragraph, not a word.
- **Voice** — a searchable dropdown of the *live* ElevenLabs voice catalog, with
  **Preview voice** for the chosen one and **Browse voices**, which opens the
  voice picker: every voice with its language and its own play button, a
  **Sample line** you can type for the voices to speak, and a filter for the
  campaign's language. Nothing plays by itself, because every sample spends
  text-to-speech characters; one sample plays at a time and closing the picker
  stops it. A failed preview prints `Couldn't preview: …` inline (usually a
  missing or Degraded ElevenLabs key). With no catalog the dropdown still shows
  the NPC's persisted voice id, so a degraded TTS never wedges the screen.
- **Advanced: tools** — the **Tool Grant** toggles. One row per built-in Tool the
  server exposes (`dice`, transcript search, Knowledge Graph query,
  `remember_knowledge`, recap, and the map Tools). Granting a Tool is what lets that Agent invoke it. A
  Tool that supports per-grant scoping also shows a raw-JSON scope field with a
  **Save scope** button; `dice` supports no scope, so it renders only the switch.
  Unlike the fields above, **a grant is written at once** (no Save) and takes
  effect in the next Voice Session.

  The Butler's list has one row no NPC has: **Web search**
  ([ADR-0071](adr/0071-butler-web-search.md)). It is on by default. With it, you
  can ask the Butler out loud to look something up:

  > "Glyphoxa, look up how grappling works in the 2024 rules."

  The Butler runs one web search, then tells you the answer in two or three
  sentences and names the site it came from. A few things to know:

  - **Say that you want a search.** The Butler searches only when you ask for
    one: "look it up", "search for …", "check online", "google …", "what do the
    rules say about …" (in a German campaign: „schlag nach", „such mal …", „im
    Internet", „was sagen die Regeln zu …"; the English phrases work there
    too). A plain question ("how does grappling work?") is answered from what
    the Butler knows, with no search. If it did not search and you wanted it
    to, ask again with one of those phrases.
  - **Asking about your own sessions is not a search.** "What did we find out
    about Lady Veyra?" or "look it up in the transcript" goes to your
    campaign's records, never to the web.
  - **It takes a few seconds**, and the Butler is silent while it searches.
  - **The answer is a pointer, not a ruling.** It is a short summary of what a
    search returned. You decide what holds at your table.
  - **It is for rules and real-world facts, not your campaign.** Questions about
    your world go to the wiki and the transcripts, and only a short search
    phrase leaves Glyphoxa, never your transcript.
  - **One search per answer**, and at most 30 per session. No links are posted
    to Discord.
  - It needs an Anthropic key behind it: yours (Setup, LLM on Anthropic) or the
    platform's. Without one the Butler will not offer to search. Turn the
    switch off to stop the Butler from searching in this campaign.

The bar at the bottom of the editor stays on screen while you scroll. It shows
**Unsaved changes** as soon as a field differs from what is stored; **Save
changes** (also Ctrl+S, or ⌘S on a Mac) stores them, **Revert** puts the stored
values back, and **Saved** shows only while the form is what the server holds.
Leaving an editor with unsaved changes asks first. **Delete NPC** removes a
Character NPC (never the Butler), after a confirmation.

### 4b. Knowledge — the Knowledge Graph

Switch to **Knowledge**. An "entry" here is a **Node** of the Campaign's
**Knowledge Graph**.

Create one with the editor card on the right: **Type**, **Name**, **Content**, and
the **GM private** switch. Seven Node types:

`Character` · `NPC` · `Location` · `Faction` · `Item` · `Plot thread` · `Note`

**The type is chosen once, on create, and is immutable** — the select is disabled
when editing an existing entry.

- **A public entry reaches an NPC's prompt only through that NPC's Voiced-by
  Node.** The facts an Agent gets are its own linked Node (see below) plus that
  Node's one-hop Edge neighbours, capped, non-`gm_private` only. **An Agent with
  no linked Node gets no Knowledge Graph facts at all** — there is no campaign-wide
  fallback. So: to make an NPC know the tavern's name, give the NPC a Node, link
  it with **Voiced by**, and connect it to the tavern's Node with an Edge.
- **GM private entries never enter an NPC's prompt** and never reach the table.
  They stay searchable for you, and carry a **GM private** badge in the list. (A
  `gm_private` Node is still traversed for its Edges — its neighbours can surface;
  its own content never does.)

The list groups entries by type and has a full-text **search** box (names and
content).

Open an entry to edit it and the editor grows a **Relations** section: the
**Edges** touching this Node. Edges are strictly one-way, so **outgoing** edges
(editable here) and **incoming** edges (dimmed, edited from the other entry) are
listed separately. Nine edge types: `resides_in`, `member_of`, `owns`, `knows`,
`enemy_of`, `ally_of`, `parent_of`, `participated_in`, `mentioned_in`.

An entry of type **NPC** additionally offers a **Voiced by** select, linking that
Node to one of the Campaign's Character NPC Agents. The link is how an Agent finds
"its own" Node — it is *not* an auto-sync. A wiki-only NPC with no Agent is
perfectly normal, and so is an Agent with no Node.

Deleting an entry is a hard delete and **cascades to every Edge that touches it**.
The confirm dialog counts those relationships first and keeps the confirm button
disabled while the count is in flight. If the count *fails*, the button enables
anyway and the dialog says the relationships couldn't be counted — the delete
still cascades server-side.

### 4c. Sharing — Campaign Guests

You can let other people open **one Campaign** without giving them your Tenant:
they become **Campaign Guests** of it
([ADR-0065](adr/0065-web-managed-access-platform-admins-grants-campaign-guests.md)).
A guest sees that Campaign and nothing else of yours — not your other Campaigns,
not Configuration, not your provider keys — and can do exactly what the **Guest
Rights** you ticked allow. Sharing is per Campaign: the same person can hold
different rights on two of your Campaigns, or be a guest of one and not know the
other exists.

**Two ways to add someone**, both on the Campaign you currently have open:

- **By Discord User ID.** Paste their snowflake (Discord → Settings → Advanced →
  Developer Mode, then right-click the user → *Copy User ID*). They need not
  have signed in before; the Campaign is there the next time they do. Adding
  someone who already is a guest replaces their rights.
- **With an invitation link.** You get a `/join/…` link, shown **once** — copy
  it then, it cannot be read back later. Optional: a label, a maximum number of
  uses, an expiry of up to 365 days, and a Discord User ID the link is pinned
  to. Whoever opens it acknowledges the Terms and Privacy Policy, signs in with
  Discord and lands in your Campaign. Opening a link again uses nothing up, and
  someone who is already a guest keeps what they had **plus** what the link
  grants — a link never takes a right away.

**The rights, and what each one reveals:**

| Right | Lets the guest | Does *not* include |
|---|---|---|
| Read the wiki (`wiki.read`) | Read Knowledge Graph entries, their relationships, tags and boards, and search them | Anything you marked GM-private: private entries, private Aspects, relationships that touch a private entry, and a private entry's tags, board places and portrait are all withheld — as if they did not exist |
| See GM secrets (`wiki.secrets`) | Also see everything you marked GM-private, on the wiki *and* on maps (private maps and pins) | — |
| Edit the wiki (`wiki.edit`) | Create, edit and delete entries, relationships, tags and boards | Generating knowledge, personas or portraits (those spend your budget), reviewing Proposals, and choosing who voices an NPC |
| See maps (`maps.read`) | Open your maps and their pins, with each pinned entry's name | Private maps, private pins and pins on private entries (unless they also see GM secrets); the entries themselves (that is *Read the wiki*) |
| Edit pins (`maps.edit`) | Add, move and delete pins | Creating, replacing, generating or deleting a map |
| Read transcripts (`transcripts.read`) | Read past sessions' transcripts and search them | Starting or controlling a session; recaps |
| See highlights (`highlights.read`) | See and play **promoted** Session Highlights, with their image and sound | Highlight candidates you have not promoted — those stay your private curation |
| Use the planning chat (`planning.use`) | Talk to the Butler in threads of their own | Your threads or another guest's; recaps and transcript lookups unless they can also read transcripts |

The screen may word the rights slightly differently; the identifiers in
brackets are what is stored. Three rights carry others with them, and the list
you saved shows it: `wiki.edit` includes `wiki.read` *and* `wiki.secrets` (an
editor who could not see a private Aspect would erase it on save); `maps.edit`
includes `maps.read`; `planning.use` includes `wiki.read` and `wiki.secrets`,
because the Butler answers from your whole Knowledge Graph and the right cannot
honestly be narrower than what it can tell them.

Two things worth knowing before you tick a box:

- **The planning chat spends your budget.** A guest's exchanges run on your
  Tenant's LLM provider and count against your usage, exactly like your own. A
  guest cannot change the wiki through the chat — what the Butler notes down
  lands in your Proposals queue for you to approve.
- **Highlights are audio.** A promoted Highlight's clip is the table's own
  voices. Seeing highlights without reading transcripts still plays those few
  seconds and shows their caption (`highlights.read` without
  `transcripts.read`).

**Changing and removing.** Change a guest's rights at any time; an empty set
keeps the Campaign in their list with nothing they can open. **Remove** ends
their access. Both take effect on the guest's **very next request** — there is
nothing to wait for and no need for them to sign out. Removing a guest does not
delete what they wrote: wiki edits stay, and their planning threads stay with
the Campaign for you to read or delete. Revoking an invitation link stops the
link; people it already let in stay until you remove them.

A guest is never a GM on Discord: they cannot use the Slash Commands that need
one, and the Butler does not treat them as you. An **archived** Campaign is not
reachable for its guests; unarchiving brings every guest back as they were.
Whoever runs the instance can see every guest on the Admin screen and can
suspend any of them.

### 4d. Players — Characters, Player Profiles and Stand-ins

**Players** is where you bind each **Discord User** at your table to their
**Character**, so the Transcript names who is speaking. Since
[ADR-0066](adr/0066-player-profiles-stand-ins-session-journal.md) a Character
also carries what lets an AI voice cover for a player who misses a session — a
**Stand-in**. Three things have to be in place, and the row's chip names the
one that is missing (*Stand-in ready* / *no consent* / *no voice* / *no wiki
entry* / *wiki entry is GM-only*):

- **A wiki entry.** Creating a Character creates a `Character` entry of the same
  name in the wiki, or adopts an empty one that already has that name. If an
  entry of that name exists *with text*, nothing is linked: choose **Link
  existing entry…** (you confirm that its text becomes the player's profile) or
  rename and **Create entry**. A GM-only entry that already has text cannot be
  linked — make it visible to players, or move the text into a GM-only Aspect,
  first. The entry is yours like any other — Aspects,
  relations, tags, portrait, visibility — **except its body**, which is the
  **Player Profile**. A GM-private entry cannot be read by a Stand-in and blocks
  it.
- **A stand-in voice.** Pick it under **Stand-in voice**. It is a separate voice
  from any NPC's and is never the player's own.
- **Stand-in Consent.** The player's standing permission. Who may give it
  depends on whether the player has a Glyphoxa account:

  | The player… | Profile is written by | Consent is given by |
  |---|---|---|
  | is a **Campaign Guest** of this campaign (§4c) | the player, under **My character** | the player, under **My character** |
  | has an account but is **not** a guest of this campaign | the player — once you add them under **Sharing** | the player — once you add them under **Sharing** |
  | has no account on this instance | you, on their behalf | you, after asking them |
  | is you (your own Character) | you | you |

  You can always switch consent **off** and always **clear** a profile. Consent
  you gave for someone stops counting the moment they get an account — also when
  you add them as a guest by Discord ID, before they ever sign in — and the row
  then says *Needs the player's own confirmation*. Rebinding the Character to
  another Discord User, or removing the guest, resets consent.

  *My character* exists only for someone the campaign is shared with. A player
  who merely has an account (their own table, or a guest elsewhere) has no such
  page here, and you cannot answer for them: the Players panel then shows
  **Open Sharing**. Add them there — no Guest Rights are needed.

**What the player sees.** A Campaign Guest whose Discord account is bound to a
Character gets a **My character** page, whatever Guest Rights you ticked (even
none). There they edit the Character's name, aliases and profile (up to 3000
characters), switch consent, and read and delete their own **Session journal**.
Names a player types are restricted to letters, digits, spaces, apostrophes,
hyphens and periods, and may not clash with an NPC, another Character or another
wiki entry — they end up in every NPC's prompt. A profile is public wiki text:
anyone you gave *Read the wiki* can read it, and the page says so.

> A player's own save within **5 seconds** of the Character last changing —
> including your creating or editing it in Players — is refused ("You saved a
> moment ago", `character_save_too_soon`). Trying again a moment later works.

**The Session journal.** After every Voice Session, short automatic notes are
written for each bound Character whose player spoke: where they were, what they
were after, what they last did. They appear on the Character's wiki entry (for
you) and on **My character** (for the player), are marked auto-written and are
**not canon**. Lasting facts the notes turn up arrive in your Proposals queue as
*Session journal · {name}*, at most two per Character per session; nothing
reaches the wiki unless you approve it. The journal is written whether or not
the player allowed a Stand-in, costs one LLM call per Character per session
against your usage, and is skipped silently when the allowance is spent. The
session-start notice in the channel mentions it. A player can delete their own
entries; you can delete any.

---

## 5. Run a Voice Session

Preconditions, all from above: Bot token saved, Bot authorized into the Guild
(step 2b), Guild ID saved, Groq + ElevenLabs keys **Healthy**, running in
`-mode all`.

The Session screen's idle card shows a **voice channel picker** listing the
Guild's voice channels (stage channels are excluded). Pick the channel this
session should join; the first session you start automatically saves that
channel as the Guild's **Default Voice Channel**, and **Set as default** lets
you change it later. Join the voice channel yourself in Discord first — the
Bot joins the channel you picked, and it needs someone to talk to.

### 5a. Start and stop

Three equivalent surfaces. They drive the same in-process session manager and share
one session record, so they can never diverge:

- **Session** screen → **Start session** / **Stop session**.
- In Discord: `/glyphoxa start [channel]` and `/glyphoxa end`. Without `channel`,
  `/glyphoxa start` joins the voice channel you are currently in, falling back
  to the Guild's Default Voice Channel.
- In the browser, as a Table Action (§6): `/start` and `/end`. `/start` joins
  the channel the picker shows; `/start <channel>` names another.

The Campaign a Voice Session binds to is the **Active Campaign**. The Session
screen resolves it from the topbar switcher; the Slash Commands resolve it in this
order: the live Voice Session's Campaign → your durable `/glyphoxa use` selection
→ *fail* with a message telling you to run `/glyphoxa use`. There is no
most-recently-created fallback on the Slash Command surface.

The Active Campaign chooses who speaks: the session loads that Campaign's
Character NPCs and Butler, and binds the `voice_sessions` row, the Transcript and
the mute rail to it. Switching the Active Campaign takes effect at the next
**Start session**.

The status badge reads **Idle**, **Live** (with a **Connecting…** → **Connected**
sub-label while the gateway comes up) or **Failed** (with the reason). Beside it,
an `HH:MM:SS` elapsed timer. When a Voice Session ends the screen shows a one-line
summary: *Last session ended HH:MM · Xh Ym · N lines transcribed.*

If Start refuses, the message says exactly why: a session is already active,
Discord isn't configured, no bot token, the saved token could not be decrypted,
voice isn't available in this Mode, or the server is shutting down.

### 5b. The live transcript feed

The **Live transcript** panel fills as people speak: one **Transcript Line** per
human utterance or per coalesced Agent reply, each with a speaker, an optional tag,
and an `HH:MM:SS` timestamp. Agent lines are named; **every human at the table
shares one anonymous "Player" lane** — STT carries no speaker identity in this
build, so the Transcript cannot tell your players apart. Between an utterance and a reply, a typing indicator
shows which Agent is thinking. Lines are persisted, so reloading the page mid-
session replays them.

Above it, a **search box** searches the Active Campaign's transcript (the Table
Action `/search <query>` fills the same box). Clicking a
hit highlights and scrolls to that line — unless the hit belongs to an earlier
Voice Session, in which case the result carries an inline *"From an earlier
session — not in the view"* note rather than jumping to an unrelated line.

### 5c. Per-Agent mute

The right rail of the Session screen is the **Voice control** panel: one row per
Agent of the Active Campaign (Butler first), an `N of M voicing` count, a per-row
mute toggle, and one button whose label flips between **Mute all** and **Unmute
all** depending on whether anything is currently unmuted.

A muted Character NPC **stays in the scene but doesn't speak aloud** — it is still
part of the Campaign, it just produces no audio. Unmute mid-session at any time.

> The **Butler** row has no mute toggle: it only ever speaks when the GM names
> it (§4a), so there is nothing to mute.

The toggles are only actionable while a Voice Session is live; with no session
every row shows unmuted and disabled. The `/glyphoxa mute` and `/glyphoxa muteall`
Slash Commands mute the same Agents — **but there is no un-mute Slash Command**.
Un-muting is done in the browser: with the panel's toggles, or with the Table
Actions `/mute <npc> off` and `/muteall off` (§6). `/mute <npc>` and `/muteall`
typed in the browser mute exactly as the Slash Commands do, and the panel
follows at once.

### 5d. Barge-in, from the player's perspective

An Agent never holds the floor against a human
([ADR-0027](adr/0027-barge-in-confirm-window-cancels-turn.md)). What that means at
the table:

- **Just talk over the NPC.** Keep speaking for about a quarter-second (the
  **Barge-in Confirm Window** — fixed at 250 ms of continuous voiced speech in this
  build; ADR-0027's per-Agent tunable is not wired) and the NPC cuts off
  *immediately* — mid-word, no drain, no finishing the sentence. (One utterance
  addresses at most one Agent; several NPCs answering one line — an **Ensemble
  Turn** — is not implemented.)
- **A backchannel does not cut it off.** A "mhm", a "yeah", a cough — anything
  shorter than the window — is **Soft-overlap**. The NPC keeps going. Your
  backchannel is still transcribed and still becomes context for the next reply.
- **Anyone at the table can barge in**, not just the person the NPC was answering,
  and not just the GM. ADR-0027 measures the window *per participant*, so parallel
  backchannels never sum into a false trigger — but **this build runs one shared
  VAD session with no speaker identity**, so overlapping table talk is heard as
  one continuous voice and can cross the window together. Per-participant lanes
  land with ADR-0050.
- **The NPC cannot barge in on itself.** Nothing an Agent says is treated as a
  human speaking, and a turn that is still *thinking* (holding the floor before
  its first audio) cannot be barged — you haven't heard anything to react to yet.
- **There is no auto-resume.** The interrupted NPC goes quiet and stays quiet.
  Your interruption is just your next utterance: Address Detection routes it, and
  it may come back to the same NPC — which will then answer freshly, with the
  interruption in its context. An "as I was saying…" is emergent, never scripted.

### 5e. Stand-ins — voicing an absent player's Character

When a player is away and their Character is *Stand-in ready* (§4d), the **Voice
control** panel lists it under **Stand-ins**. Flip the switch and confirm — or
run `/standin character:<name>` in Discord, or the Table Action
`/standin <name>` in the browser, which asks the same question first. Before
the Stand-in can speak, the Bot posts a notice in the voice channel's chat:

> **Kira** is voiced by an AI stand-in for this session — Kira's player is away
> and has allowed it. Say Kira's name to talk to them. Stand-in lines are marked
> in the transcript.

When it was you who gave consent for a player without an account, the notice
says so instead: "…Kira's player is away and the GM has allowed it on their
behalf."

If that notice cannot be posted (the Bot may not write there), the Stand-in stays
off. A Stand-in is never live without the table having been told.

How it behaves:

- **Say the Character's name to talk to it**; whoever did may follow up without
  repeating the name, exactly as with a Character NPC.
- **It is cautious by design.** It speaks briefly, only from the profile, your
  public Aspects on the entry, the last three journal entries and the scenes its
  player actually spoke in. It takes no decision the player could not take back,
  never rolls dice, uses no Tools and defers to you.
- **It never answers its own player.** The first time that player speaks in the
  session, the Stand-in switches itself off and says so in the channel.
- **`/say` and `/direct` work on it**, in Discord and as Table Actions; there
  is no mute for it. Switching it off (`/standin character:<name> off:True`,
  the Table Action `/standin <name> off`, or the switch) is the off switch and
  cuts a sentence in progress.
- **Its lines are marked** with a *Stand-in* pill in the Transcript, under the
  Character's name.
- **It lasts one session.** Every Stand-in is off again when the session ends.

A refused activation says what is missing: no consent, no voice, no readable
wiki entry, or a name that cannot be used as a call — an everyday word ("Wolf")
or one that equals an NPC's name or alias. Rename the Character: renaming the
NPC only takes effect from the next session, because the running session keeps
the names it started with. If the player withdraws consent mid-session, the
Stand-in stops within about five seconds — and so does one you allowed on a
player's behalf, when that player gets an account.

To steer a Stand-in, use `/direct` (in Discord, or the Direct Table Action in
the browser). It takes your authority from that private note only, never from
who is speaking: a correction you say out loud is heard like any other player's
line.

---

## 6. Slash Command reference

Registered per-Guild at boot against the configured Guild, on the Bot's standing
gateway connection. They are available with **no Voice Session running**.

**They are registered by the process that owns the Bot gateways**: `-mode all`
(self-host), or in the split deployment the `voice` worker currently holding the
presence-owner election. `-mode web` registers nothing.

Authorization is server-side; Discord's own command-permission settings are a UX
hint only. **GM only** means *the invoking Discord User is a GM of the Tenant that
owns the Guild*: that Tenant's operator binding, or a snowflake on
`GLYPHOXA_OPERATOR_IDS` as a deployment-wide override (`internal/presence/gate.go`,
#490; [ADR-0010](adr/0010-slash-command-surface.md) amendment,
[ADR-0055](adr/0055-self-signup-admission-modes.md)). Interactions from a Guild
no Tenant owns — and DMs — are refused.

| Command | Option | Who | Reply | What it does | In the browser |
|---|---|---|---|---|---|
| `/roll <dice>` | `dice` (string, **required**) | anyone in the Guild | public | Rolls an `NdM` expression (`2d6`, `d20` — `N` defaults to 1) with the same built-in `dice` Tool the Agents use. A malformed or out-of-bounds expression gets an ephemeral hint. | `/roll 2d6` |
| `/glyphoxa use <campaign>` | `campaign` (string, **required**, autocompletes) | GM only | ephemeral | Durably sets your **Active Campaign**. Pick from the autocomplete (which carries the campaign id) or type an exact name. | `/use <campaign>` |
| `/glyphoxa start [channel]` | `channel` (voice channel, optional) | GM only | ephemeral | Starts the Voice Session for the Active Campaign in `channel`, else your current voice channel, else the Guild's Default Voice Channel. Same manager as the Session screen's **Start session**. | `/start [channel]` |
| `/glyphoxa end` | — | GM only | ephemeral | Ends the active Voice Session. Says so plainly if none is running. | `/end` (or `/stop`) |
| `/glyphoxa search <query>` | `query` (string, **required**) | GM only | ephemeral | Searches the Active Campaign's Transcript and quotes the top 5 matching Transcript Lines with speaker and UTC timestamp. Same search path as the Session screen's box. | `/search <query>` |
| `/glyphoxa mute <npc>` | `npc` (string, **required**, autocompletes) | GM only | ephemeral | Mutes one Character NPC's voice in the live Voice Session. The Butler and Stand-ins are not mute targets. It resolves the autocomplete value, then an exact name, then an alias. Refused when no Voice Session is active. | `/mute <npc>`, `/mute <npc> off` |
| `/glyphoxa muteall` | — | GM only | ephemeral | Mutes every Character NPC's voice in the live Voice Session. Refused when no Voice Session is active. | `/muteall`, `/muteall off` |
| `/glyphoxa recap [session] [delivery]` | `session` (string, optional, autocompletes: ended sessions that have a transcript; default the latest one), `delivery` (choice, optional: *Only me* (default), *Public text*, *Voice channel (Butler)*) | GM only | ephemeral, or public for *Public text* | Writes a recap of that session from its Transcript. *Voice channel (Butler)* has the Butler read it in the live Voice Session; when the Butler cannot (no live session, or no voice) the recap is posted as public text with a note saying so. A recap longer than one Discord message is split, never cut. | `/recap [session] [me \| aloud \| post]` |
| `/say text:<text> as:<npc>` | `text` (string, **required**), `as` (string, **required**, autocompletes) | GM only | ephemeral | Makes that NPC — or an active Stand-in — speak the given text verbatim in the live Voice Session. | `/say <npc> <text>` |
| `/direct as:<npc> [note] [turns]` | `as` (string, **required**, autocompletes), `note` (string, optional: omit to clear), `turns` (integer 1–25, optional: omit for "until cleared") | GM only | ephemeral | A hidden GM note that steers that NPC's next replies; never heard, never in the Transcript ([ADR-0059](adr/0059-volatile-hot-context-tail-gm-directives.md)). | `/direct <npc> <note> [turns:N]`, `/direct <npc> off` |
| `/standin character:<name>` | `character` (string, **required**, autocompletes), `off` (boolean, optional) | GM only | ephemeral | Lets an AI **Stand-in** voice an absent player's Character for this Voice Session, after posting a public notice in the channel; `off:True` switches it off again. `character` takes the autocomplete value or the Character's whole name (not an alias). Refused, with the reason, when the player has not consented, no stand-in voice or wiki entry is set, or the name cannot be used as a call ([ADR-0066](adr/0066-player-profiles-stand-ins-session-journal.md), §5e). | `/standin <character>`, `/standin <character> off` |
| `/where map:<map> [at:<pin>]` | `map` (string, **required**, autocompletes; `none` takes the party off the map), `at` (a Pin on that Map, optional, autocompletes) | GM only | ephemeral | Sets where the party is, so NPCs know their surroundings ([ADR-0060](adr/0060-maps-and-pins.md)). | `/where <map> [<pin>]`, `/where none` |
| `/scene scene:<name>` | `scene` (string, **required**, autocompletes; `none` ends the Scene) | GM only | ephemeral | Switches the live Voice Session to a prepared **Scene**: only its Character NPCs answer, every other one is off scene until you switch again. `none` ends the Scene, so every NPC is present again (which is why no Scene can be named `none`). The reply names who is present. The Butler and Stand-ins are never affected, and off scene is separate from the mute ([ADR-0072](adr/0072-scenes.md)). | `/scene <name>`, `/scene none` |

There is deliberately **no unmute Slash Command** — un-muting is done in the
browser: on the Session screen's Voice control panel (§5c) or with the Table
Actions `/mute <npc> off` and `/muteall off`. An active Stand-in can be targeted
by `/say` and `/direct` but not by `mute` or `muteall`; `/standin … off:True`
is its off switch.

This table is the complete registered surface. Keep it current as later epics add
commands.

### Table Actions: the same commands in the browser

Every Slash Command above has a **Table Action**: the same control, run from the
console instead of Discord ([ADR-0070](adr/0070-table-actions.md)). The last
column of the table shows what to type. There are three ways in:

- **The command palette.** Press Ctrl+K (Cmd+K on a Mac) on any screen and type
  `/`. The palette lists the Table Actions; keep typing to pick one and fill in
  its arguments.
- **The Action bar on the Session screen.** Press `/` anywhere on the screen to
  put the cursor in its line, then type as you would in Discord (`roll 2d6`
  works there without the slash too).
- **The tiles on the Action bar.** **Roll**, **Say**, **Direct** and **Where**
  open a small form; **More** lists the other eight.

While you type, the list under the line offers the NPCs, Characters, maps, pins,
channels and sessions that fit. Enter takes the highlighted suggestion, or runs
the line once nothing is left to pick; Tab completes without running; Escape
closes the list and keeps what you typed. A name of several words needs no
quotes (`/say Old Bart Hello there`). An action that cannot run right now stays
in the list and says why, for example *Needs a live session*.

How Table Actions differ from the Slash Commands:

- **Results stay in the browser.** A roll, a refusal or a confirmation is shown
  to you only; nothing is posted in Discord. The one exception is a recap you
  post: `/recap post` always asks first, names the channel, and then posts the
  recap there for everyone in it to read.
- **They are GM-only, the dice roll included.** In Discord anyone in the Guild
  may `/roll`. In the browser a Campaign Guest has no Action bar and no Table
  Actions, and the server refuses the calls behind them.
- **Three things the browser can do that Discord cannot**: `/mute <npc> off`
  un-mutes one NPC, `/muteall off` un-mutes all of them, and `/start <channel>`
  starts the session in a voice channel you name.
- **`/roll` needs no Voice Session and no campaign.** Dice results are kept in
  the Roll form's history until you reload the page.
- **A recap is delivered three ways**: `/recap` (or `/recap me`) writes it and
  shows it on the Session screen, `/recap aloud` has the Butler read it in the
  live Voice Session, `/recap post` posts it to a text channel of the linked
  Guild. A recap already written in this browser tab is reused, so reading it
  aloud after showing it costs no second AI call. The recap card on the Session
  screen has **Read aloud** and **Post to Discord…** buttons that do the same.
  Posting needs your own Discord account to be a member of the linked server:
  the post goes out under the Bot's name, so Glyphoxa checks each time that
  you still belong there, and refuses if you have left or were removed. The
  post pings nobody, and a link in it shows no preview.
- **A `/direct` note is never kept, and what you type for `/say` is never
  logged.** The note goes to the voice loop and nowhere else: no log, no Audit
  Trail row, no Transcript, and the browser's history of typed lines keeps
  `/direct Bart turns:3` without it. What you make an NPC say is heard and
  transcribed like any NPC line, but the line you typed is in no log, no Audit
  Trail row and not in that history either.

When the answer is *That is not confirmed yet. It may still take effect.*, the
voice worker did not confirm a `/say`, a `/direct` or a recap read aloud in
time. Do not repeat it straight away: the NPC may still speak, and a second try
would make it speak twice.

---

## Troubleshooting the walkthrough

| Symptom | Likely cause |
|---|---|
| Login bounces to *not on the operator allowlist* | Your snowflake isn't in `GLYPHOXA_OPERATOR_IDS`, and no Platform Admin has granted you access. There is no self-enrolment. |
| The console is a blank page | The web bundle wasn't built before `make build-live` (configuration.md §3). |
| Session goes **Failed** at once, boot log shows `stub voice build` | The binary was built with `make build` / plain `go build`. Rebuild with `make build-live` (configuration.md §1). |
| No `/glyphoxa` commands in Discord | Running `-mode web` (it registers none); or no Bot token saved; or no Guild ID saved; or the Bot was authorized without `applications.commands`. Re-save Discord settings to retrigger registration. |
| *the Bot is not a member of that server* on an invite paste | Step 2b — **Add Glyphoxa to your server**. |
| **Start session** refuses | Read the message; it names the precondition. |
| Session flips to **Failed** with `no Active Campaign bound` | No Campaign is selected. Pick one in the topbar switcher or run `/glyphoxa use`. |
| Session goes **Live**, nobody speaks | ElevenLabs badge **Degraded** or **Key needed**; or every Agent is muted; or your NPC is **Address only** and nobody said its Name. |
| The NPC keeps getting cut off | Someone is barging in (§5d). Table chatter longer than ~250 ms of continuous speech from one person cancels the turn. |
| Turns stop mid-session | Soft spend cap reached (§3c). The Session screen banner says so. |
| Audio is broken at the codec level | That's a developer problem — [docs/agents/live-npc-run.md](agents/live-npc-run.md). |
