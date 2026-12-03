![Glyphoxa](assets/banner-logo.png)

# Glyphoxa

[![Hosted at glyphoxa.com](https://img.shields.io/badge/hosted-glyphoxa.com-6d4aff)](https://glyphoxa.com)
[![CI](https://github.com/MrWong99/Glyphoxa/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/MrWong99/Glyphoxa/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/MrWong99/Glyphoxa)](https://github.com/MrWong99/Glyphoxa/releases)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat&logo=go)](go.mod)
[![License: GPL v3](https://img.shields.io/badge/License-GPLv3-blue.svg)](LICENSE)
[![codecov](https://codecov.io/github/MrWong99/Glyphoxa/graph/badge.svg)](https://codecov.io/github/MrWong99/Glyphoxa)

**Glyphoxa gives the NPCs of your tabletop RPG a voice: they join your Discord
voice channel, listen to the table, answer out loud in their own voices, and
remember what happened.**

**[See it at glyphoxa.com](https://glyphoxa.com)** · [Run it yourself](#quick-start-self-host) · [Documentation](docs/README.md)

![The live session screen: the transcript as it happens, with every NPC one mute button away](web/public/shots/session-live.webp)

*The live session screen: the transcript as it happens, every NPC one mute button away.*

> **Status: closed alpha.** The hosted service at
> [glyphoxa.com](https://glyphoxa.com) is invite-only for now. If you would like
> to test it, use the contact button on the site. The software is pre-1.0: the
> API and configuration may still change between releases. Self-hosters: never
> run a release below v0.16.0.

## What it does for a Game Master

Glyphoxa is a companion for groups that play over Discord. You stay the
storyteller; Glyphoxa plays the characters you hand it and keeps the notes.

- **NPCs that talk back.** You write who each NPC is: a personality, a voice,
  and whether they wait to be addressed. In a session they hear the table and
  answer out loud when they are called by name or when the scene is pointing at
  them. Players can interrupt them like they would interrupt a person.
- **You stay in charge.** Mute any NPC mid-scene, put exact words in their
  mouth with `/say`, or steer their next replies with a hidden note
  (`/direct`). Nothing enters your world's wiki without your approval.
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
- **When a player cannot make it.** With that player's consent, a Stand-in can
  voice their character for the evening. The table is told in the channel
  before it speaks.
- **Bring your existing world.** Import a Foundry VTT world export as a new
  campaign: journals and actors become wiki entries, scenes become maps
  ([docs/import-foundry.md](docs/import-foundry.md)). Campaigns export and
  import as a single file.
- **Share on your terms.** Invite players or a co-author into one campaign as
  guests, with exactly the rights you tick: read the wiki, edit it, see maps,
  read transcripts, and so on.

| | |
|---|---|
| ![An NPC's personality and voice in the campaign editor](web/public/shots/cast-persona.webp) | ![The world wiki shown as a relationship graph](web/public/shots/wiki-graph.webp) |
| *An NPC's personality and voice, in the campaign editor.* | *The world wiki as a relationship map: who knows whom, and what stays GM-only.* |
| ![A campaign map with wiki entries pinned on it](web/public/shots/maps.webp) | ![The planning chat with the Butler](web/public/shots/planning.webp) |
| *Maps, uploaded or generated, with the world's entries pinned in place.* | *Planning chat with the Butler: it reads your transcripts and wiki before it answers.* |

The screenshots are real captures of a staged demo campaign.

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
   `/roll`.
5. **Wrap up.** Stop the session. The transcript is searchable, a recap is
   available, and the wiki suggestions from the evening wait for your review.

Sessions are transcribed. Audio recording, which highlights are cut from, is
off by default, switched on per campaign, and opt-in for each player.

## Hosted or self-hosted

**Hosted: [glyphoxa.com](https://glyphoxa.com).** Sign in with the Discord
account you play on; there is nothing to install. The service is in closed
alpha and signup is invite-only today. To ask for an invitation, use the
contact button on the site.

**Self-hosted.** The same container image runs on your own machine: one
process plus a Postgres database. You register your own Discord application
and bring your own AI service keys (a language model and ElevenLabs for speech),
so usage is billed to you by those services and everything Glyphoxa stores
lives in your own database. [Quick start](#quick-start-self-host) below.

Glyphoxa is free software under the GPL v3 either way.

---

The rest of this README is for people running or changing the software. It
uses the project's domain terms (Tenant, Campaign, Agent, Voice Session, ...),
which are defined in [CONTEXT.md](CONTEXT.md).

## Modes

One binary, `cmd/glyphoxa`, runs one **Mode** at a time via `-mode`
([ADR-0005](docs/adr/0005-single-binary-modes-no-audio-rpc.md)). The default is
`all`, the self-host target ([ADR-0034](docs/adr/0034-deployment-artifacts.md)).

| Mode | What it runs |
|------|--------------|
| `all` (default) | Both halves in one process: the web tier plus the per-Tenant Discord presence (Slash Commands) and the voice loop. Auto-applies migrations at startup. The self-host shape. |
| `web` | A **Web Instance**: the web console and Connect RPC API. Opens no Discord gateway. Starts and stops Voice Sessions through the Postgres claim plane ([ADR-0057](docs/adr/0057-shared-voice-worker-pool-multi-tenant.md)) for a pool of `voice` workers to pick up. Assumes a current schema (no auto-migrate). |
| `voice` | A **Voice Instance**. With a database and no `-guild`/`-channel` it is a **claim-plane worker**: it claims Voice Session intents, drives them, and, while it holds the elected presence-owner row, serves the Slash Commands (ADR-0057). With `-guild`/`-channel` (or `-hardcoded`) it is the legacy standalone node joining one static channel. No web API. |

`all` is the single-process deployment; `web` + N × `voice` is the split
deployment the hosted service runs. See [docs/architecture.md §1](docs/architecture.md)
for the process topology.

## Quick start (self-host)

The full runbook, with every environment variable, the Discord OAuth app and
the admin allowlist, is [docs/configuration.md](docs/configuration.md). The
game-running walkthrough is [docs/quickstart-gm.md](docs/quickstart-gm.md).

### Docker Compose

`compose.yml` stands up a pgvector Postgres and the published image
(`ghcr.io/mrwong99/glyphoxa`) in `-mode all`, which migrates the database at
startup. A machine with only Docker needs nothing else:

```sh
cp .env.example .env              # fill GLYPHOXA_SECRET + DISCORD_OAUTH_* + GLYPHOXA_OPERATOR_IDS (docs/configuration.md §5–§6)
docker compose up
```

Then open `http://127.0.0.1:8080` and sign in with Discord. Sign-in is
allowlist-gated: your own Discord user ID must be in `GLYPHOXA_OPERATOR_IDS`
before the first login. Further GMs are admitted from the Admin screen
([docs/configuration.md, *Managing access*](docs/configuration.md#managing-access)).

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
- **Node.js 20+ and npm**: the console bundle is embedded into the binary.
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

cp .env.example .env              # set at least DB + SECRET; -mode all also needs the DISCORD_OAUTH_* vars + GLYPHOXA_OPERATOR_IDS (docs/configuration.md §5–§6)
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

## Providers

Bring-your-own-keys (BYOK, [ADR-0004](docs/adr/0004-byok-provider-key-matrix.md)):
Provider Configs are Tenant-scoped and encrypted at rest. Shipped adapters
(`pkg/voice`):

| Component | Providers |
|-----------|-----------|
| **STT** | ElevenLabs, batch and streaming ([ADR-0042](docs/adr/0042-streaming-stt-speculative-memory-recall.md)) |
| **TTS** | ElevenLabs |
| **LLM** | Groq, Google Gemini, Anthropic, OpenAI-compatible endpoints |
| **Embeddings** | Ollama |
| **Image generation** | Google Gemini (Highlight images, portraits, generated Maps) |
| **VAD** | Silero (local, pure-Go forward pass) |
| **Audio** | Discord (DAVE/MLS end-to-end encrypted voice) |
| **Storage** | PostgreSQL + pgvector |

See [docs/architecture.md §2.7](docs/architecture.md) for which adapters are
wired into the live loop.

## What ships today

Everything below is on the default branch.

- **Web console.** A public landing page, Discord login and Tenant onboarding,
  then Setup (Provider Configs, Discord settings, spend caps), Campaigns
  (create, duplicate, archive, export, import), the Campaign views (cast and
  Tool Grants, the Knowledge Graph wiki and graph view, Maps, Players, sharing,
  planning chat), Session (start/stop, live Transcript feed, NPC roster and
  mute, Highlights) and, for Platform Admins, Admin.
- **Live Character NPCs.** A Voice Session voices a Campaign's Character NPCs
  through a streaming VAD → STT → Address Detection → LLM → TTS pipeline, with
  barge-in.
- **Slash Commands.** `/roll <dice>` for anyone in the Guild; GM-only:
  `/glyphoxa use|start|end|search|recap|mute|muteall`, `/say`, `/direct`,
  `/where` and `/standin`
  ([docs/architecture.md §5](docs/architecture.md)).
- **Knowledge Graph.** A per-Campaign wiki of typed Nodes and Edges in Postgres
  ([ADR-0008](docs/adr/0008-postgres-knowledge-graph-layered.md)), fed into NPC
  Hot Context. Agent-authored writes arrive as Knowledge Proposals the GM
  reviews ([ADR-0052](docs/adr/0052-kg-write-proposals.md)).
- **Maps and Pins.** Uploaded or generated Maps with wiki entries pinned on
  them, and a per-session Party Marker NPCs can read
  ([ADR-0060](docs/adr/0060-maps-and-pins.md)).
- **Transcripts and search.** Every Voice Session's Transcript Lines are
  persisted for replay and full-text search
  ([ADR-0040](docs/adr/0040-transcript-line-persistence.md)), from the console
  or via `/glyphoxa search`.
- **Highlights.** GM-curated clips from an opt-in rolling audio buffer, with
  per-player consent ([ADR-0051](docs/adr/0051-rollover-tape-consent-retention.md)).
  Off by default.
- **Planning chat.** The Butler answers the GM in the console with read access
  to Transcripts and the Knowledge Graph
  ([ADR-0062](docs/adr/0062-butler-planning-chat.md)).
- **Player Profiles, Stand-ins and the Session Journal.** A consent-gated AI
  voice for an absent Player's Character, plus automatic per-Character notes
  after each session
  ([ADR-0066](docs/adr/0066-player-profiles-stand-ins-session-journal.md)).
- **Foundry VTT import.** A world zip or exported JSON becomes a new Campaign,
  from the console or `glyphoxa convert foundry`
  ([ADR-0067](docs/adr/0067-foundry-file-import-converter-to-campaign-bundle.md)).
- **Access management.** Platform Admins, Access Grants, invitation links and
  Campaign Guests with per-Campaign Guest Rights
  ([ADR-0065](docs/adr/0065-web-managed-access-platform-admins-grants-campaign-guests.md)).
- **Audit Trail.** One append-only row per state-changing request, sign-in and
  Slash Command ([ADR-0068](docs/adr/0068-audit-trail.md)).
- **Spend caps and Field Caps.** Per-Tenant soft/hard cost caps on a Voice
  Session ([ADR-0046](docs/adr/0046-spend-meter-price-map-cap-mechanics.md)),
  and a length or count cap on every management API request field
  ([ADR-0069](docs/adr/0069-tenant-limits-rate-limits-field-caps.md)).
- **Container image and Helm chart.** One OCI image (`Dockerfile`) and a
  Kubernetes chart (`deploy/charts/glyphoxa`)
  ([ADR-0034](docs/adr/0034-deployment-artifacts.md)).

## Project structure

```
Glyphoxa/
├── cmd/glyphoxa/          # Entry point: Modes (voice|web|all) + migrate/seed/export/convert/billing/user/version subcommands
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
│   ├── standin/ · journal/ # Stand-ins; Session Journal
│   ├── highlight/ · tape/ # Session Highlights and the audio tape they clip from
│   ├── worldmap/ · mapgen/ # Maps + Pins, generated maps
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
│   ├── tool/              # Tool interface + registry + built-in Tools (dice, recall, KG, …)
│   ├── kgvocab/           # Knowledge Graph vocabulary
│   └── voice/             # Voice pipeline: transport, stt, tts, llm, embeddings, vad, wire, address, agent, orchestrator
├── proto/                 # Connect/protobuf service definitions (buf)
├── web/                   # Vite + React 19 SPA (web console)
├── deploy/                # Helm chart (charts/glyphoxa), systemd unit, install scripts
├── docs/                  # Architecture, configuration, ADRs, runbooks
├── scripts/ · tests/      # Tooling and integration/e2e tests
└── assets/                # Banner + logo art
```

`gen/` (proto stubs) and `bin/` (build output) are generated and gitignored.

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

- **Bugs**: [Bug Report](.github/ISSUE_TEMPLATE/bug_report.yml)
- **Features**: [Feature Request](.github/ISSUE_TEMPLATE/feature_request.yml)
- **Security**: [SECURITY.md](SECURITY.md)

## Licence

[GPL v3](LICENSE) © Glyphoxa Contributors
