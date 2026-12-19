<p align="center"><a href="https://glyphoxa.com"><img src="assets/banner-logo.png" alt="Glyphoxa" width="480"></a></p>

# Glyphoxa

**Glyphoxa gives the NPCs of your tabletop RPG a voice: they join your Discord
voice channel, listen to the table, answer out loud in their own voices, and
remember what happened.**

**[glyphoxa.com](https://glyphoxa.com)**: hosted, closed alpha; ask for an invitation with the "Contact me" button there · [Host it yourself](#quick-start-self-host) · [Documentation](docs/README.md)

[![CI](https://github.com/MrWong99/Glyphoxa/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/MrWong99/Glyphoxa/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/MrWong99/Glyphoxa)](https://github.com/MrWong99/Glyphoxa/releases)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat&logo=go)](go.mod)
[![License: GPL v3](https://img.shields.io/badge/License-GPLv3-blue.svg)](LICENSE)

![Screenshot of the Session screen during a live session: the transcript in the middle, the NPC roster with a mute button per NPC on the right](web/public/shots/session-live.webp)

*The live session screen: the transcript as it happens, every NPC one mute button away.*

## What it does for a Game Master

Glyphoxa is a companion for groups that play over Discord. You stay the
storyteller; Glyphoxa plays the characters you hand it and keeps the notes.

- **NPCs that talk back.** You write who each NPC is: a personality, a voice,
  and whether they wait to be addressed. In a session they hear the table and
  answer out loud when they are called by name or when the scene is pointing at
  them. Players can interrupt them like they would interrupt a person.
- **You stay in charge.** Mute any NPC mid-scene. From Discord or from the
  browser, type `/say` to put exact words in an NPC's mouth, or `/direct` to
  steer its next replies with a note only it sees. Nothing an NPC or the Butler
  learns enters your world's wiki without your approval.
- **The session, written down.** Every session is transcribed and searchable
  afterwards, across the whole campaign. A recap is one command away. If you
  switch highlights on for a campaign, the table's best moments are kept as
  clips for you to review.
- **A world that remembers.** A wiki holds your places, people and factions and
  how they relate, with a graph view and GM-only entries. What happens at the
  table comes back as suggestions you approve or reject, and your NPCs draw on
  the approved wiki when they answer. Maps, uploaded or generated, pin wiki
  entries in place.
- **Help with prep.** Each campaign has an assistant, the Butler. Its planning
  chat reads your transcripts and your wiki before it answers, so a question
  about last session is answered from what happened at your table.
- **Look it up at the table.** Ask the Butler out loud to look up a rule or a
  real-world fact and it runs one web search and tells you what it found and
  where. It searches only when you ask it to.
- **When a player cannot make it.** With that player's consent, a Stand-in can
  voice their character for the evening. The table is told in the channel
  before it speaks.
- **Bring your world, share it on your terms.** Import a Foundry VTT world
  export as a new campaign ([how](docs/import-foundry.md)), and invite players
  or a co-author as guests with only the rights you tick, such as reading the
  wiki or the transcripts.

<p>
  <img src="web/public/shots/cast-persona.webp" width="49%" alt="An NPC's personality and voice in the campaign editor">
  <img src="web/public/shots/wiki-graph.webp" width="49%" alt="The world wiki shown as a relationship graph">
</p>
<p>
  <img src="web/public/shots/maps.webp" width="49%" alt="A campaign map with wiki entries pinned on it">
  <img src="web/public/shots/planning.webp" width="49%" alt="The planning chat with the Butler">
</p>

*Left to right: an NPC's personality and voice; the world wiki as a
relationship map; a map with wiki entries pinned in place; planning chat with
the Butler. Real captures of a staged demo campaign.*

## How a session goes

1. **Prepare on the web.** Create a campaign, add your NPCs under Cast, and
   fill the wiki with as much or as little of your world as you like.
2. **Start the session.** Pick the voice channel on the Session screen and
   press Start session (or use `/glyphoxa start` in Discord). Glyphoxa joins
   and says in the channel's chat that the session is being transcribed.
3. **Play.** Players talk as usual. An NPC answers when it is spoken to, in its
   own voice, and the transcript scrolls by on your screen.
4. **Steer.** Mute an NPC, speak through one with `/say`, nudge one with
   `/direct`, tell the NPCs where the party is with `/where`, roll with
   `/roll`. Every one of these works in Discord and in the browser, where they
   are called Table Actions: press Ctrl+K (Cmd+K on a Mac) and type `/`, or use
   the Action bar on the Session screen.
5. **Wrap up.** Stop the session. The transcript is searchable, a recap is
   available, and the wiki suggestions from the evening wait for your review.

Every session is transcribed as text. Audio is recorded only if you switch
highlights on for a campaign, and then only for players who have opted in.

## Hosted or self-hosted

**Hosted: [glyphoxa.com](https://glyphoxa.com).** Sign in with the Discord
account you play on; there is nothing to install. Invite-only during the closed
alpha ("Contact me" on the landing page).

**Self-hosted.** The same container image runs on your own machine: one
process plus a Postgres database. You register your own Discord application
and bring your own keys for a language model and for ElevenLabs (speech in and
out), so usage is billed to you by those services. NPC memory additionally
needs an [Ollama](https://ollama.com) server for embeddings; without one
everything else still works. Everything Glyphoxa stores lives in your own
database. [Quick start](#quick-start-self-host) below.

The code is open source under the GPL v3; the hosted service runs the same
code.

---

The rest of this README is for people running or changing the software. It
uses the project's domain terms (Tenant, Campaign, Agent, Voice Session, ...),
which are defined in [CONTEXT.md](CONTEXT.md).

## Quick start (self-host)

The full runbook, with every environment variable, the Discord OAuth app and
the admin allowlist, is [docs/configuration.md](docs/configuration.md).

### Docker Compose

`compose.yml` stands up a pgvector Postgres and the published image
(`ghcr.io/mrwong99/glyphoxa`), which migrates the database at startup. A
machine with only Docker can run it (NPC memory also needs an Ollama server,
see `GLYPHOXA_OLLAMA_URL` in [docs/configuration.md](docs/configuration.md)):

```sh
git clone https://github.com/MrWong99/Glyphoxa.git && cd Glyphoxa
cp .env.example .env
$EDITOR .env        # see below
docker compose up
```

In `.env`, set `GLYPHOXA_SECRET`, the three `DISCORD_OAUTH_*` values and
`GLYPHOXA_OPERATOR_IDS` (your own Discord user ID; sign-in is allowlist-gated,
so it must be there before the first login).
[Configuration §5–§6](docs/configuration.md#5-register-a-discord-oauth-application)
shows where each comes from.

Then open `http://127.0.0.1:8080` and sign in with Discord. From there, the
[GM quickstart](docs/quickstart-gm.md#2-invite-the-bot-to-your-guild-and-pick-the-voice-channel)
(from step 2) takes you to a talking NPC: invite the bot, enter your provider
keys, create an NPC, start a session. Further GMs are admitted from the Admin
screen ([*Managing access*](docs/configuration.md#managing-access)).

The software is pre-1.0: configuration and API may change between releases.
Pin a release with `GLYPHOXA_IMAGE_TAG` and never run one below v0.16.0
([configuration §9](docs/configuration.md#9-zero-to-running-with-docker-compose)).

Other shapes:

- **systemd**: `deploy/glyphoxa.service` runs the same `-mode all` on a
  bare-metal box (docs/configuration.md §10).
- **Kubernetes**: the Helm chart in `deploy/charts/glyphoxa`, with migrations
  as a pre-install hook Job. Runbooks under [docs/deploy/](docs/deploy/).
- **Compose from a source checkout**: `docker compose up --build` uses the
  local `build:` instead of the published image. It needs `make proto` and
  `(cd web && npm ci && npm run build)` first (docs/configuration.md §9).

### Build from source

Prerequisites:

- **Go 1.27+**
- **A C toolchain (gcc), `pkg-config` and the libopus headers** (`libopus-dev`
  on Debian/Ubuntu, `opus-devel` on Fedora, `opus` on Arch,
  `brew install opus pkg-config` on macOS). The voice-capable build links the
  outbound Opus encoder against libopus via CGO
  ([ADR-0034 amendment](docs/adr/0034-deployment-artifacts.md)); DAVE/MLS
  (dave-go) and the Silero VAD (pure-Go forward pass) need nothing native.
- **Node.js 20.19+ or 22.12+ and npm** (CI uses 24; the web tests need
  22.12+): the console bundle is embedded into the binary.
- **[buf](https://buf.build/docs/installation)**: generates the
  Connect/protobuf stubs.
- **Postgres with the [pgvector](https://github.com/pgvector/pgvector) extension**

There are two builds. `make build-live` compiles the production tags
(`opus dave nolibopusfile`, the same as the container image) and is the one
that can join a voice channel. `make build` is the untagged pure-Go build: it
serves the console, migrations and CLI, but links stub Opus/DAVE code, so every
Voice Session fails. It logs a WARN at boot in `voice`/`all` Mode, and
`glyphoxa version` shows which build you have.

```sh
git clone https://github.com/MrWong99/Glyphoxa.git
cd Glyphoxa

cp .env.example .env              # the same values as for Compose, plus the database settings
source .env                       # the template is shell-sourced (export NAME='value')

make proto                        # buf generate → gen/
(cd web && npm ci && npm run build)   # Vite bundle → internal/spa/dist
make build-live                   # → bin/glyphoxa (voice-capable; `make build` cannot do voice)

./bin/glyphoxa migrate up         # apply the schema (seed + explicit -mode web assume it is current)
./bin/glyphoxa seed               # optional: seed the demo Tenant/Campaign/NPC (idempotent)
./bin/glyphoxa                    # -mode all is the default: serve the console + drive the voice loop
```

The default `-mode all` applies migrations at startup, so a bare
`./bin/glyphoxa` needs no `migrate up` of its own. The explicit `migrate up`
above is only so `seed` (and an explicit `-mode web`) have a current schema.

Then open `http://127.0.0.1:8080` and sign in with Discord.

## Modes

One binary, `cmd/glyphoxa`, runs in one of three modes (`-mode`,
[ADR-0005](docs/adr/0005-single-binary-modes-no-audio-rpc.md)). Self-hosting
uses the default, `all`: web console, Discord presence and voice in one
process, with migrations applied at startup. The hosted service splits this
into `web` and several `voice` processes; see
[docs/architecture.md §1](docs/architecture.md#1-modes-and-process-topology) and
[ADR-0057](docs/adr/0057-shared-voice-worker-pool-multi-tenant.md).

## Providers

You bring your own keys ([ADR-0004](docs/adr/0004-byok-provider-key-matrix.md));
they are stored per Tenant, encrypted at rest. A talking NPC needs one LLM key
and an ElevenLabs key; the rest is optional.

| What | Provider | Needed for |
|------|----------|------------|
| **STT** | ElevenLabs, batch and streaming ([ADR-0042](docs/adr/0042-streaming-stt-speculative-memory-recall.md)) | Hearing the table |
| **TTS** | ElevenLabs | NPC voices |
| **LLM** | Groq or Anthropic; Google Gemini as a deployment default only | NPC replies, recaps, planning chat |
| **Embeddings** | Ollama serving `nomic-embed-text` (self-run, no key) | NPC memory |
| **Image generation** | Google Gemini | Optional: portraits, generated Maps, Highlight images |

Built in or self-run: Silero voice activity detection, Discord voice
(DAVE/MLS end-to-end encrypted), PostgreSQL with pgvector. The voice adapters
live in `pkg/voice`, image generation in `internal/imagegen`;
[docs/architecture.md §2.7](docs/architecture.md#27-provider-adapters-that-exist)
says which are wired into the live loop.

## Where each feature is specified

| Feature | Specified in |
|---------|--------------|
| Live Character NPCs: streaming VAD → STT → Address Detection → LLM → TTS, with barge-in | [architecture §2](docs/architecture.md#2-the-voice-pipeline) |
| Slash Commands and Table Actions: `/roll`, and GM-only `/glyphoxa …`, `/say`, `/direct`, `/where`, `/standin`, in Discord and in the browser | [architecture §5](docs/architecture.md#5-discord-surface-standing-presence-and-slash-commands), [ADR-0070](docs/adr/0070-table-actions.md) |
| Web console and its API | [architecture §4](docs/architecture.md#4-the-web-tier) |
| Knowledge Graph wiki and Knowledge Proposals | [ADR-0008](docs/adr/0008-postgres-knowledge-graph-layered.md), [ADR-0052](docs/adr/0052-kg-write-proposals.md) |
| Maps, Pins and the Party Marker | [ADR-0060](docs/adr/0060-maps-and-pins.md) |
| Transcripts and search | [ADR-0040](docs/adr/0040-transcript-line-persistence.md) |
| Highlights, audio consent and retention | [ADR-0051](docs/adr/0051-rollover-tape-consent-retention.md) |
| Planning chat with the Butler, typed or as a voice call | [ADR-0062](docs/adr/0062-butler-planning-chat.md), [ADR-0074](docs/adr/0074-planning-call.md) |
| The Butler's web search | [ADR-0071](docs/adr/0071-butler-web-search.md) |
| Player Profiles, Stand-ins and the Session Journal | [ADR-0066](docs/adr/0066-player-profiles-stand-ins-session-journal.md) |
| Foundry VTT import (console or `glyphoxa convert foundry`) | [ADR-0067](docs/adr/0067-foundry-file-import-converter-to-campaign-bundle.md) |
| Platform Admins, Access Grants, invitation links, Campaign Guests | [ADR-0065](docs/adr/0065-web-managed-access-platform-admins-grants-campaign-guests.md) |
| Audit Trail | [ADR-0068](docs/adr/0068-audit-trail.md) |
| Spend caps; Field Caps on API requests | [ADR-0046](docs/adr/0046-spend-meter-price-map-cap-mechanics.md), [ADR-0069](docs/adr/0069-tenant-limits-rate-limits-field-caps.md) |
| Container image and Helm chart | [ADR-0034](docs/adr/0034-deployment-artifacts.md) |

## Project structure

<details>
<summary>Directory tree</summary>

```text
Glyphoxa/
├── cmd/glyphoxa/          # Entry point: modes + subcommands
├── internal/
│   ├── auth/              # Discord OAuth, admission (allowlist/open), session cookies
│   ├── audit/             # Audit Trail
│   ├── presence/          # Per-Tenant Discord clients + Slash Command surface
│   ├── rpc/ · fieldcap/   # Connect service handlers; Field Caps at the RPC edge
│   ├── session/           # Voice Session Manager, claim-plane worker + intent control
│   ├── transcript/        # Transcript Line relay (SSE) + Chunk writer
│   ├── recall/ · recap/   # NPC memory recall over Transcript Chunks; session recaps
│   ├── kgfacts/ · knowledge/ # Knowledge Graph facts into Hot Context; KG authoring
│   ├── planchat/          # Butler planning chat
│   ├── websearch/         # Butler web search: Search Backend, budgets, metering
│   ├── standin/ · journal/ # Stand-ins; Session Journal
│   ├── highlight/ · tape/ # Session Highlights and the audio tape they clip from
│   ├── worldmap/ · mapgen/ # Maps + Pins, generated maps
│   ├── imagegen/          # Image generation (Gemini)
│   ├── bundle/ · foundry/ # Campaign Bundle import/export; Foundry VTT converter
│   ├── billing/ · spend/  # Plans + Usage Ledger; spend meter, price map, caps
│   ├── embedworker/       # Async embedding backfill
│   ├── storage/           # Postgres store, migrations, BYOK crypto
│   ├── observe/           # slog + Prometheus, /healthz, /readyz, flight recorder
│   ├── spa/ · web/        # Embedded SPA (go:embed internal/spa/dist); HTTP server + mounts
│   ├── wirenpc/           # Voice-loop composition root against a live Discord session
│   ├── discord*/          # Discord helpers (invite, guild, tag, messages, sharing)
│   └── ci/                # Repository invariant tests (workflows, image pins)
├── pkg/
│   ├── tool/              # Tool interface + registry + built-in Tools (dice, recall, KG, web search, …)
│   ├── kgvocab/           # Knowledge Graph vocabulary
│   └── voice/             # Discord voice transport (root package), plus stt, tts, llm,
│                          # embeddings, vad, wire, address, agent, orchestrator
├── proto/                 # Connect/protobuf service definitions (buf)
├── web/                   # Vite + React 19 SPA (web console)
├── deploy/                # Helm chart (charts/glyphoxa), systemd unit, install scripts
├── docs/                  # Architecture, configuration, ADRs, runbooks
├── scripts/               # Smoke, e2e-deploy, Helm and bench-gate tooling
├── tests/                 # Voice cassettes and audio clips (test fixtures)
└── assets/                # Banner + logo art
```

`gen/` (proto stubs) and `bin/` (build output) are generated and gitignored.

</details>

## Documentation

Start at the [documentation index](docs/README.md).

| Guide | Description |
|-------|-------------|
| [GM quickstart](docs/quickstart-gm.md) | From a fresh clone to a talking Character NPC in a Discord voice channel. |
| [Configuration & self-host setup](docs/configuration.md) | Every environment variable, the `.env` template, Postgres/pgvector, Discord OAuth, access management, and the build order. |
| [Importing a Foundry VTT world](docs/import-foundry.md) | What to upload, what it becomes, who can see what. |
| [Architecture](docs/architecture.md) | Current-system overview; every subsystem names its ADR(s), and every ADR-vs-code divergence is recorded. |
| [Deployment runbooks](docs/deploy/) | k3s, cloud providers, backup and restore, legal pages, hosted operations. |
| [Live NPC run (developer)](docs/agents/live-npc-run.md) | The `voice`-mode live loop, `-hardcoded` NPC, and the `opus`/`dave` build tags. |
| [ADRs](docs/adr/) | The Architecture Decision Records behind every subsystem ([index](docs/README.md#architecture-decision-records)). |
| [Domain glossary](CONTEXT.md) | The canonical vocabulary used across the codebase and docs. |

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for development setup, code style, and
workflow. Domain terms follow [CONTEXT.md](CONTEXT.md); the code of conduct is
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).

- **Bugs**: [open a bug report](https://github.com/MrWong99/Glyphoxa/issues/new?template=bug_report.yml)
- **Features**: [open a feature request](https://github.com/MrWong99/Glyphoxa/issues/new?template=feature_request.yml)
- **Security**: [SECURITY.md](SECURITY.md)

## Licence

[GPL v3](LICENSE) © Glyphoxa Contributors
