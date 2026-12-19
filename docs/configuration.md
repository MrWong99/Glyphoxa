# Configuration & self-host setup

This runbook takes a fresh checkout to a working **Platform Admin** (historically
**Operator**) login on the web tier, and lists every environment variable the
`glyphoxa` binary reads. The web tier began as the single-operator MVP of
ADR-0039; who else may sign in is the deployment's **Admission Mode** (§6). The
default access policy — a **mandatory Discord allowlist, no trust-on-first-use**
— is decided by [ADR-0041](adr/0041-operator-allowlist-access-policy.md) and
widened by [ADR-0055](adr/0055-self-signup-admission-modes.md) (`open` mode) and
[ADR-0065](adr/0065-web-managed-access-platform-admins-grants-campaign-guests.md)
(Access Grants, invitation links); read them for the *why*.
For the `voice`-only live loop, see
[docs/agents/live-npc-run.md](agents/live-npc-run.md).

## Modes

The binary runs one Mode at a time via `-mode` (ADR-0005):

| Mode | Serves | Needs |
|------|--------|-------|
| `voice` | Discord voice loop: a claim-plane worker (DB, no `-guild`/`-channel`, ADR-0057) or the legacy standalone node (`-guild`/`-channel` or `-hardcoded`) | DB (or `-hardcoded`), `DISCORD_BOT_TOKEN` (or per-Tenant BYOK tokens + `GLYPHOXA_SECRET`), provider keys |
| `web` | Web app + admin API; Voice Sessions run on `voice` workers via the claim plane | DB, all three `DISCORD_OAUTH_*`, `GLYPHOXA_OPERATOR_IDS` (in `allowlist` Admission Mode) |
| `all` | `web` + the in-process voice loop | everything for `web` and `voice` |

The binary defaults `-mode` to **`all`** (ADR-0005/ADR-0034, the self-host
target): a bare `glyphoxa` boots the web tier plus the in-process voice loop and
**auto-applies the embedded migrations at startup** under the advisory lock
(ADR-0031) — no manual `migrate up` step. An explicit `-mode voice`/`-mode web`
still overrides it; a web-only replica assumes a current schema (it does **not**
auto-migrate, so N replicas never race). The OAuth + allowlist gate below applies to **`web` and
`all`** only; `voice` Mode is unaffected.

The fastest way to a running instance is **Docker Compose** (§9) or the
**systemd** unit (§10), both below. The step-by-step build-from-source runbook
(§1–§8) follows.

## 1. Prerequisites

- **Go 1.27+**.
- **A C toolchain (gcc), `pkg-config` and the libopus headers** — `libopus-dev`
  (Debian/Ubuntu), `opus-devel` (Fedora), `opus` (Arch), or
  `brew install opus pkg-config` (macOS). The voice-capable build
  (`make build-live`, tags `opus dave nolibopusfile`) links the outbound Opus
  encoder against libopus via CGO (ADR-0034 amendment 2026-07-19). DAVE (dave-go)
  and the Silero VAD are pure Go. The untagged `make build` needs none of this —
  and **cannot do voice** (see §3).
- **Node.js 20+ and npm** — the operator console is a Vite/React bundle the Go
  binary embeds; without it you get a blank placeholder page (see §3).
- **[buf](https://buf.build/docs/installation)** — the Connect/protobuf stubs
  under `gen/` are generated, not committed.
- **Postgres with the [pgvector](https://github.com/pgvector/pgvector)
  extension available** — the first migration runs
  `CREATE EXTENSION IF NOT EXISTS vector` and fails on a stock Postgres without
  the extension package. Easiest local path:
  `docker run -d -p 5432:5432 -e POSTGRES_PASSWORD=... pgvector/pgvector:pg17`.
- `openssl` (or any source of 32 random bytes) for the app secret.

No local toolchain? The container image (ADR-0034) ships everything prebuilt —
see `deploy/`.

## 2. Configure the environment

Copy the committed template and fill it in — never edit a checked-in secret:

```sh
cp .env.example .env
$EDITOR .env       # set GLYPHOXA_DATABASE_URL; paste `openssl rand -base64 32` into GLYPHOXA_SECRET
source .env        # the template is shell-sourced (export NAME='value')
```

- **Database DSN**: `GLYPHOXA_DATABASE_URL` (or the `DATABASE_URL` fallback);
  both empty is fatal at startup. Example:
  `postgres://glyphoxa:...@127.0.0.1:5432/glyphoxa?sslmode=disable`.
- **App secret** for BYOK-at-rest (ADR-0004): `GLYPHOXA_SECRET`, a base64
  32-byte key from `openssl rand -base64 32`. `glyphoxa seed` (§4) and every
  credential **save** require it; without it the server still boots and
  provider-key reads work, but saves fail (`CodeFailedPrecondition`). Set a
  real one now — the template placeholder is not valid base64.

`.env` (and any `.env.*`) is gitignored; only `.env.example` — placeholders
only — is tracked. The OAuth/allowlist values are filled in by §5–§6.

## 3. Build

```sh
make proto                        # buf generate → gen/ (Go + TS stubs)
(cd web && npm ci && npm run build)   # Vite bundle → internal/spa/dist (go:embed)
make build-live                   # → bin/glyphoxa, voice-capable
```

`make build-live` compiles the production tags (`opus dave nolibopusfile`) —
the same as the container image, except that libopus is linked dynamically
here (the Dockerfile links it statically for its `FROM scratch` runtime).
`make build` is the untagged pure-Go build (`CGO_ENABLED=0`): it serves the
console, migrations and the CLI subcommands, but links **stub** Opus and DAVE
code, so every Voice Session fails. A stub binary logs a `stub voice build`
WARN at boot in `voice`/`all` Mode, and `./bin/glyphoxa version` prints
`opus codec: false` / `dave: false` for it. Both targets stamp the binary with
`git describe` (shown by `glyphoxa version` and in the boot log).

Order matters: the Go build imports the generated `gen/` packages, and the web
bundle must exist **before** `make build-live` embeds `internal/spa/dist`. Skipping
the web step still compiles — the committed placeholder `index.html` satisfies
the embed — but serves a **blank page** instead of the login screen.

## 4. Apply the schema and seed

With `.env` sourced (the seed needs the DSN **and** `GLYPHOXA_SECRET`):

```sh
./bin/glyphoxa migrate up
./bin/glyphoxa seed
```

This seeds the demo Tenant/Campaign/NPC once, idempotently.

## 5. Register a Discord OAuth application

The web login is **Discord-only** OAuth (ADR-0016; Google/GitHub are "coming
soon", disabled). Register one app:

1. Open the [Discord Developer Portal](https://discord.com/developers/applications)
   → **New Application**.
2. **OAuth2** tab → copy the **Client ID** → set `DISCORD_OAUTH_CLIENT_ID`.
3. **Reset Secret** → copy it → set `DISCORD_OAUTH_CLIENT_SECRET`. (Shown once.)
4. **OAuth2 → Redirects → Add Redirect**: enter the callback URL, e.g.
   `http://127.0.0.1:8080/auth/discord/callback`, and **Save**. The path is
   fixed at `/auth/discord/callback`; host/port match where you serve `-web-addr`.
5. Set `DISCORD_OAUTH_REDIRECT_URL` to the **exact same string** you registered
   (scheme, host, port, path all match) — a mismatch fails the OAuth exchange.

## 6. Find your Discord snowflake and set the allowlist

The allowlist names the instance's **Platform Admins** (ADR-0041, ADR-0065):
the people who can admit everyone else. There is **no
first-login/trust-on-first-use** claim (issue #107 is wontfix), so you must
list yourself up front. Everybody else is let in from the web, by you — see
[Managing access](#managing-access) below.

1. Discord → **Settings → Advanced → Developer Mode: ON**.
2. Right-click your own user → **Copy User ID** (a 17–19 digit snowflake).
3. Set `GLYPHOXA_OPERATOR_IDS` to it:

   ```sh
   export GLYPHOXA_OPERATOR_IDS='000000000000000000'
   ```

Comma or whitespace separates multiple entries. **Single entry is the intended
use.** Each entry is a full Platform Admin and claims-or-creates its **own**
isolated Tenant — the first to log in claims the seeded one, later ones get
fresh empty Tenants. It is not shared-Tenant access, and it is not how you let
a friend run their own table: that is an Access Grant (below).

### Managing access

Three levels, configured in three places ([ADR-0065](adr/0065-web-managed-access-platform-admins-grants-campaign-guests.md)):

| Who | Configured | What they get |
|---|---|---|
| **Platform Admin** | `GLYPHOXA_OPERATOR_IDS` — the environment only, plus a restart | Their own Tenant, and the **Admin** screen |
| **GM with an Access Grant** | by a Platform Admin, on the Admin screen | A Tenant of their own; nothing of anyone else's |
| **Campaign Guest** | by a Campaign's GM, in that Campaign | The Guest Rights the GM ticked, on that one Campaign |

Platform Admins cannot be added, removed or suspended from the web on purpose:
the one credential that can admit everyone else must not be editable by a
stolen browser session.

**Letting someone in (`allowlist` Admission Mode).** On the Admin screen,
either:

- **Grant access by Discord User ID.** Paste their snowflake (they find it the
  way you found yours, above). The grant exists before they have ever signed
  in; they then use the ordinary **Sign in with Discord** button.
- **Create an invitation link.** You get a `/join/…` link, shown **once** —
  copy it then; only a digest is stored, so nobody (including you) can read it
  back later. Optional: a label, a maximum number of uses, an expiry of up to
  365 days, and a Discord User ID the link is pinned to. Whoever opens it
  acknowledges the Terms and Privacy Policy, signs in with Discord, and holds
  an Access Grant from then on. Opening the link again, or opening it when you
  are already admitted, uses nothing up.

Either way the person's first sign-in **founds a new, empty Tenant of their
own** and asks them to name it. They never land in yours, and never claim the
seeded Tenant.

**Taking access away.** *Revoke* deletes the grant and signs the person out
everywhere at once — no restart. Their Tenant and everything in it is kept, so
granting again restores it. *Revoke* on an invitation link stops the link;
people it already admitted stay. *Suspend* locks a user out without touching
their grant, and is the tool for someone you did not grant: a self-signup on an
`open` deployment, or a Campaign Guest some GM invited.

What *Revoke* on a person does beyond the web sign-out, and what it does not:

- **It switches their Tenant's Platform Keys off**, so nothing of theirs runs
  on the deployment's provider keys any more. If you grant access again later,
  their Tenant's switch follows that grant's Platform Keys choice: *Grant
  access* on their row keeps what the row shows (off after a revoke), a link
  they redeem sets what the link says. Check the switch on their row
  afterwards.
- **They stop being GM on Discord within about a minute.** The bot refreshes
  who is GM once a minute; after that their `/glyphoxa` commands are refused
  in their own server too.
- **It does not stop a Voice Session that is already running.** A session
  resolves its keys once, at start, and keeps going until it is ended or goes
  idle. If one is live when you revoke, wait for Idle Close, or end it with
  `/glyphoxa end` in that server. That command needs the voice process to
  know you are a Platform Admin: on a split deployment (separate voice
  workers) set `GLYPHOXA_OPERATOR_IDS` on the workers too.
- **They cannot come back through any link that existed when they were
  revoked.** A revoked person who opens an invitation link created before the
  revoke is refused — whichever link it is, and whether they were admitted
  through a link or by Discord User ID — while those links keep working for
  everyone else. A link created afterwards, or granting them by Discord User
  ID, lets them back in. Granting them again does not re-open the old links:
  if you revoke once more, they are still refused. The same holds for a
  Campaign Guest a GM removed and the invitation links of that Campaign: a
  link created after the removal, or adding them again in *Sharing*, lets
  them back in.

**The Platform Keys switch.** Each Tenant has a switch deciding whether it may
run on the deployment's own provider keys (the `*_API_KEY` env vars — your
money) when it has not saved keys of its own. You choose it when granting
access or minting a link, and can flip it per Tenant on the Admin screen at any
time; it takes effect on the next call. It is **off by default for everyone you
admit**: with it off, a Tenant must save its own provider keys in Configuration
before voice, recaps or image generation work. Tenants that existed before this
switch (yours included) keep it on. In `open` Admission Mode the switch is not
used — the Tenant's Plan decides ([deploy/saas-operations.md](deploy/saas-operations.md)).

**Switching a deployment from `open` to `allowlist`.** Every Tenant that
signed up while the deployment was open still has its Platform Keys switch
**on** — the switch was not consulted in `open` mode, and the flip does not
touch it. Those people can no longer sign in to the web until you grant them
access, but the switch on their Tenant stays as it is until you change it:
after the flip, go through the Admin screen and turn Platform Keys off for
every Tenant that should not run on your keys, before (or instead of) granting
its GM access.

**Campaign Guests.** A GM shares a single Campaign from the Campaign screen —
see *Sharing — Campaign Guests* in the
[GM quickstart](quickstart-gm.md#4c-sharing--campaign-guests) for the rights and
what each reveals. Three things about them matter to whoever runs the instance:

- **Guests are admitted in every Admission Mode.** Someone invited to a
  Campaign signs in even on an `allowlist` deployment where you granted them
  nothing. They get no Tenant, cannot save provider keys, and spend nothing
  except through the planning chat — on their host GM's Tenant, if that GM
  ticked the right. They show on the Admin screen with status *Guest*, and
  *Suspend* locks them out.
- **A guest never founds a Tenant.** On an `open` deployment, signing in
  normally founds a Tenant; someone who is a Campaign Guest and operates none
  signs in as that guest instead. (Becoming a GM of their own later is not
  built yet.)
- **Revoking a GM who is also somebody's guest** still takes their own Tenant
  away: on an `allowlist` deployment the own-Tenant workspace needs a Platform
  Admin or a live Access Grant on *every request*, not just at sign-in. They
  can still sign in — as a guest of the Campaign they were invited to — and the
  Admin screen lists them as *Guest*, no longer *Granted*.

**Restarts.** The boot-time session sweep signs out everyone who is no longer
admitted. Platform Admins, Access Grant holders and Campaign Guests all stay
signed in across a restart.

## 7. Run in `web`/`all` Mode and log in

```sh
source .env
./bin/glyphoxa -mode web        # or -mode all to also drive the voice loop
```

Open `http://127.0.0.1:8080`, click **Sign in with Discord**, approve the
consent screen. On success you land in the operator console. A Discord User
who is neither on `GLYPHOXA_OPERATOR_IDS` nor admitted from the Admin screen
(§6, *Managing access*) is rejected *before* any session or Tenant write and
bounced back to the login screen with a `not_authorized` signal.

## 8. Boot posture: loud fail, and the dev escape hatch

In `web`/`all` Mode the process **refuses to boot** unless either all four gate
variables are usable or dev mode is set:

- Missing **any** of `DISCORD_OAUTH_CLIENT_ID` / `DISCORD_OAUTH_CLIENT_SECRET` /
  `DISCORD_OAUTH_REDIRECT_URL`, **or** a `GLYPHOXA_OPERATOR_IDS` that yields no
  usable allowlist (empty, separators only, or containing a non-numeric entry —
  a pasted username can never match a snowflake) ⇒ a **fatal startup error
  naming the missing variable(s) or bad entries**. This is deliberate: a deploy
  nobody can authorize into must fail loud, not look healthy (ADR-0041 — the
  gate was already closed absent OAuth; this is the operability half).
- `voice` Mode is unaffected by all of the above.

**Local dev opt-out — `GLYPHOXA_DEV_MODE`.** Set it to `1` (any value other
than blank or a falsy spelling — `0`, `false`, `no`, `off` — enables it) to
boot without OAuth:

```sh
export GLYPHOXA_DEV_MODE=1
./bin/glyphoxa -mode web
```

Dev mode auto-authenticates every request as the dev Operator, **forces the
listen address to `127.0.0.1`** (overriding `-web-addr`), and logs a loud
insecure-mode warning. A container port-mapping cannot reach the loopback bind,
which blunts production misuse — but any **same-host** process still can (a
reverse proxy pointed at `127.0.0.1`, a `kubectl port-forward`), so dev mode
additionally **rejects (403) any request carrying proxy headers**
(`X-Forwarded-For` / `X-Forwarded-Proto` / `Forwarded`). Because your own
browser can also reach the loopback bind on behalf of any page you have open,
dev mode likewise rejects a request whose `Host` is not `localhost` /
`127.0.0.1` / `[::1]` (DNS rebinding) or whose `Origin` is not a loopback
origin (cross-site requests) — so open the instance as `http://localhost:8080`
or `http://127.0.0.1:8080`, not through a custom hostname. **Never set
`GLYPHOXA_DEV_MODE` in production.**

Point dev mode at a **throwaway database**: the dev Operator claims the seeded
Tenant like a first login would. If you later switch the same database to real
OAuth, your first real login takes that Tenant (with everything configured in
dev mode) over from the dev Operator. (This replaces the old manual
DB-session-insert dev flow; the superseded `GLYPHOXA_OPEN_TENANT_CREATION` flag
from ADR-0016 plays no role here.)

## 9. Zero-to-running with Docker Compose

`compose.yml` at the repo root stands up a pgvector Postgres and the Glyphoxa
image in the default `-mode all`. Because `all` mode auto-migrates at startup,
`docker compose up` reaches the login screen against a migrated DB with **no
separate migrate step**.

The `glyphoxa` service pulls the published `ghcr.io/mrwong99/glyphoxa` image
(built by `release-image.yml` on each release, ADR-0034), so a machine with
only Docker needs nothing else — no buf, no Node/npm, no local build. The tag
comes from `GLYPHOXA_IMAGE_TAG` and defaults to `latest` (the newest stable
release). Pin a release for reproducible upgrades by setting
`GLYPHOXA_IMAGE_TAG=v0.16.0` in the shell or in `.env` (Compose reads it for
variable substitution), then `docker compose pull glyphoxa`. Never run a
release below v0.16.0:

```sh
cp .env.example .env
$EDITOR .env        # GLYPHOXA_SECRET, DISCORD_OAUTH_*, GLYPHOXA_OPERATOR_IDS (§5–§6)
docker compose up
```

Then open `http://127.0.0.1:8080` and **Sign in with Discord**.

To run against a source checkout instead of the published image (e.g. testing
an unreleased change), use the `build:` fallback still in `compose.yml`. That
path is **context-fed** (ADR-0034): the gitignored `gen/` proto stubs and the
Vite SPA bundle are produced on the host and shipped into the build context,
not generated inside `docker build`:

```sh
make proto                        # buf generate → gen/  (must exist in the build context)
(cd web && npm ci && npm run build)   # Vite bundle → internal/spa/dist (else a blank page)
docker compose up --build
```

- **Secrets** load from `.env` via the service's `env_file`. Compose strips the
  shell `export ` prefix and quotes, so the same `.env` the source build sources
  works unchanged. The `GLYPHOXA_DATABASE_URL` is overridden in the compose
  `environment:` to point at the in-compose `postgres` service (the `.env` DSN
  targets `127.0.0.1` for a bare-metal run).
- **Postgres data** persists in the named `pgdata` volume across `up`/`down`.
  The DB password defaults to `glyphoxa`; set `POSTGRES_PASSWORD` in the shell
  (or the compose interpolation `.env`) to change it — it feeds both the DB and
  the app DSN. It is spliced raw into the DSN, so keep it URL-safe
  (alphanumerics); a `@`/`:`/`/`/`?` would corrupt the URL unless URL-encoded.
- The app port publishes on `127.0.0.1:8080` (loopback), matching the default
  OAuth redirect. To reach it from a LAN, change the host side of the `ports:`
  mapping and update `DISCORD_OAUTH_REDIRECT_URL` to match.
- **Smoke steps:** `docker compose up` → wait for the app log line that
  the web tier is listening → `curl -fsS http://127.0.0.1:8080/` returns the SPA
  → the browser reaches the login screen. `docker compose down -v` tears it down
  and drops the volume.

## 10. Self-host with systemd

For a bare-metal host, `deploy/glyphoxa.service` runs the binary in `-mode all`
as a non-root user with startup auto-migrate — the full "point it at Postgres +
keys, `systemctl start`" story (ADR-0034).

```sh
# 1. Install the binary: `make build-live` per §3 (needs the libopus runtime,
#    e.g. libopus0, on this host), or copy the fully static one out of the image:
#    docker create --name gx ghcr.io/mrwong99/glyphoxa:latest && docker cp gx:/usr/local/bin/glyphoxa bin/ && docker rm gx
sudo install -m 0755 bin/glyphoxa /usr/local/bin/glyphoxa

# 2. Create the non-root service user.
sudo useradd --system --no-create-home --shell /usr/sbin/nologin glyphoxa

# 3. Write /etc/glyphoxa/env in systemd EnvironmentFile format: KEY=VALUE, one
#    per line, NO `export`, NO surrounding quotes (this is NOT the shell .env).
sudo install -d -m 0755 /etc/glyphoxa
sudo tee /etc/glyphoxa/env >/dev/null <<'EOF'
GLYPHOXA_DATABASE_URL=postgres://glyphoxa:CHANGE_ME@127.0.0.1:5432/glyphoxa?sslmode=disable
GLYPHOXA_SECRET=CHANGE_ME_base64_32_bytes
DISCORD_BOT_TOKEN=CHANGE_ME
DISCORD_OAUTH_CLIENT_ID=CHANGE_ME
DISCORD_OAUTH_CLIENT_SECRET=CHANGE_ME
DISCORD_OAUTH_REDIRECT_URL=http://your-host:8080/auth/discord/callback
GLYPHOXA_OPERATOR_IDS=000000000000000000
EOF
sudo chmod 0600 /etc/glyphoxa/env    # holds secrets

# 4. Install and start the unit.
sudo install -m 0644 deploy/glyphoxa.service /etc/systemd/system/glyphoxa.service
sudo systemctl daemon-reload
sudo systemctl enable --now glyphoxa

# 5. Smoke check.
systemctl status glyphoxa            # want: active (running)
journalctl -u glyphoxa -n 50         # migrations applied + web tier listening
curl -fsS http://127.0.0.1:8080/     # SPA served → login screen reachable
```

Validate the unit file itself (no host state needed) with
`systemd-analyze verify deploy/glyphoxa.service`. The unit is hardened
(`NoNewPrivileges`, `ProtectSystem=full`, `ProtectHome`, `PrivateTmp`); the
binary is self-contained (the Silero VAD, migrations and console are embedded —
nothing is downloaded or cached at runtime), so no writable cache directory is
needed. The image's binary is fully static; a `make build-live` binary links
the host's libopus. `/etc/glyphoxa/env` is required (no `-`
prefix on `EnvironmentFile`): a missing file fails the unit up front rather
than crash-looping the binary on absent secrets.

## The Setup screen (what a GM sees)

Once logged in, the **Setup** screen is where a table finishes its own
configuration. It opens with a checklist of the four things a first Voice
Session needs, in order: a campaign, a linked Discord server, voice & speech
(ElevenLabs), and an AI model. Each item ticks itself from the same reads the
rest of the page uses; when all four are done the screen says so and offers
"Go to Session". Images (Gemini) and spending limits are listed as optional.

- **Plan and usage.** The card under the checklist names the table's plan.
  In `open` Admission Mode, on a plan with `included_usage_usd`, it shows the
  month-to-date estimate against the allowance and the reset date (the first
  of the next UTC month), turns amber above 80 % and names the two ways on
  when the allowance is used up: wait for the reset, or ask the operator to
  move the table to the bring-your-own-keys plan. A saved own key does not lift
  the allowance (ADR-0055). In `allowlist` mode no allowance is enforced and
  none is shown; a table on its own keys reads "billed by the providers".
- **Discord.** Step 1 adds Glyphoxa to the server (the bot-authorization link
  built from `DISCORD_OAUTH_CLIENT_ID`), step 2 links it: paste an invite or
  channel link and press **Link {server}**. Linking runs the guild-admin proof
  (the GM needs Manage Server on that server, ADR-0058) and stores the server's
  name with the link (`deployment_config.guild_name`), so Setup names the
  server afterwards. A table running its own bot pastes its token under
  "Use your own Discord bot".
- **Keys.** Each service row says what the service does and links to where a
  key is created. A slot the deployment provides for the table reads
  "Included with your plan" until the GM chooses to paste an own key. An AI
  model key can be removed again ("Remove key"), and "Back to platform
  default" removes every voice LLM key at once (ADR-0004 amendment
  2026-11-26); the Planning chat is re-checked so it never lands an unpriced
  model on the Platform Key.
- **Your table.** The table can be renamed here. Deleting a table is not
  self-service: the screen links to the operator (the Impressum contact).

## Session highlights (rollover tape)

Highlights are GM-curated clips cut from a 120-second rolling audio buffer of
a Voice Session ("the rollover tape") — see
[ADR-0051](adr/0051-rollover-tape-consent-retention.md) for the full consent
and retention model. The feature is **off by default** and entirely opt-in per
Campaign. The flow, end to end:

1. **Arm.** Open the campaign menu in the top bar, choose **Campaign
   settings**, flip the **Rollover tape** toggle on, and save. This is a
   Campaign-level GM opt-in — it does not, by itself, record anything.
2. **Consent, at the next session start.** Arming takes effect from the
   **next** Voice Session start, not mid-session: there is no re-post of the
   disclosure into an already-running session. When a session with the tape
   armed starts, the Bot posts an in-channel message with **Consent**/**Revoke**
   buttons. Every human participant decides individually and can revoke later;
   **the GM is not auto-consented** — they must press Consent like anyone else.
   Only consenting speakers' audio ever enters the buffer; non-consenting
   speakers are never captured, even transiently.
3. **Detect.** While the tape is armed and running, a detector flags
   noteworthy moments and cuts them into ephemeral **Highlight Candidates**,
   blob-backed but retained only until the GM reviews them at session end
   (7-day safety auto-purge for anything never reviewed).
4. **Promote.** From the Session screen's Highlights strip, the GM promotes a
   candidate into a durable **Highlight** (kept until explicitly deleted) or
   deletes it. Nothing leaves the instance without an explicit GM
   share action — consent covers capture, the GM gate covers distribution.

If a Voice Session has no Highlights yet, the Highlights strip's empty state
points the GM at the top-bar campaign menu → Campaign settings, where the
**Rollover tape** toggle lives.

## Player Profiles, Stand-ins and the Session Journal

[ADR-0066](adr/0066-player-profiles-stand-ins-session-journal.md) adds three
connected things: a **Player Profile** a player writes about their own
Character, a **Session Journal** written automatically after each Voice Session,
and a **Stand-in** — an AI voice the GM can switch on for an absent player's
Character. The GM walkthrough is [quickstart-gm.md §4d and §5e](quickstart-gm.md).
What an operator needs to know:

- **Nothing to configure.** There is no environment variable, Helm value or
  feature flag. Migration `00065` adds the schema and links every existing
  Character to a wiki entry where that is unambiguous (it creates one, or adopts
  an empty same-named `Character` entry; a Character whose name is already used
  by another entry is left for the GM to link).
- **It costs LLM calls outside a session.** The journal job makes one call per
  bound Character whose player spoke, per ended Voice Session, on the Tenant's
  LLM provider. It is metered on the Usage Ledger like every off-session call,
  counts against the allowance and the hard cap, and is skipped without an error
  when the allowance is spent or the Tenant may not use Platform Keys. It runs
  for every such Character, **independent of Stand-in Consent**.
- **Which process does what.** The journal job (`journal.session`) is consumed
  only by the **`web`/`all`** job runner; a standalone `voice` worker only
  enqueues it. A Stand-in itself lives on the process hosting the Voice Session.
  Activation posts a notice in the session's channel first and is refused with
  `standin_notice_failed` if that fails — the Bot needs permission to send
  messages there. A process with no Discord client cannot post it and refuses
  every activation it handles itself; in the split shape `web` relays to the
  hosting `voice` worker instead (see the
  [fleet rollout notes](devs/2026-07-20-voice-fleet-rollout.md)).
- **A Stand-in's memory needs embeddings.** Recall of the scenes a player spoke
  in uses the same Ollama embeddings as NPC memory (`GLYPHOXA_OLLAMA_URL`).
  Without it a Stand-in still works, from the profile and the journal only.
- **Slash Command.** `/standin` is registered per Guild with the other
  commands, by the process that owns the Bot gateways.
- **Campaign Bundles** carry this from format v4 on (v5 adds Scenes, ADR-0072;
  v6 the open-call mark of a Planning Thread, ADR-0074). Stand-in Consent is never imported: an
  import turns it off for every Character and the result reports
  `standin_consents_reset`, alongside `character_nodes`, `journal_entries` and
  `dropped_journal_entries`.
- **Privacy text.** Stand-in processing and the automatic per-character notes
  are personal-data processing your privacy policy has to describe. The
  session-start notice in the channel already mentions the notes; the policy
  text is yours to write before you offer the feature to players.

## Request limits: Field Caps

Every text, bytes and list field of every management API request has a
**Field Cap** ([ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md)):
the most characters (runes) a string may hold, the most bytes an upload may
carry, the most entries a list may have. The caps are declared on the fields in
`proto/glyphoxa/management/v1/management.proto` (the `(limit)` option) and are
not configurable: they are part of the API. A request over a cap is refused
before any handler runs, with `InvalidArgument`, a message naming the field and
the cap (`persona is too long (max 8000 characters)`) and the metadata
`Glyphoxa-Error-Reason: field_too_long` or `too_many_items` plus
`Glyphoxa-Error-Field: <path>`. The refusal is recorded in the Audit Trail
like any other failed mutation.

Where the Field Cap is the limit a GM actually meets: a wiki entry's name 200
and body 100 000 characters, an Agent persona 8000, a map image or portrait
32 MiB, every id 64. Many fields also have a tighter check in their handler,
which still applies with its own message, so the Field Cap is only the outer
bound there: for instance an Aspect's label 60 and value 2000 characters with
50 Aspects per entry (Field Caps 64, 2048, 64), a planning chat message 4000
(Field Cap 4096), an edge note 280, a Character's 8 aliases, a Tenant name 200.

**Before upgrading a deployment with existing data**, check that nothing stored
is already longer than a cap a GM will save it through, for instance
`SELECT max(char_length(name)) FROM kg_node;` (cap 200) and
`SELECT max(char_length(persona)) FROM agents;` (cap 8000). An entry over a
cap still reads fine, but saving it unchanged is refused until it is shortened.

## Request limits: Rate Limits

Every request is drawn from token buckets kept in the web process
([ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md)). Each Connect
procedure has a **Rate Limit Class** (`read`, `write`, `search`, `paid`,
`heavy`, `import`; `internal/auth/limit_table.go`), and the buckets are, per
minute / burst:

| Bucket | Key | Defaults |
|---|---|---|
| actor | signed-in user, by class | read 600/300, write 60/120, search 60/30, paid 10/5, heavy 6/6, import 0.1/3 (6 an hour) |
| actor daily | signed-in user | 5000 mutations a day |
| guests | host Tenant, by class: **all** its Campaign Guests together | read 1200/400, write 60/120, search 60/30, paid 10/5, heavy 6/6 |
| guests daily | host Tenant | 5000 mutations a day |
| ip | client address (IPv4 /32, IPv6 /64), every mount, before the body is read | 1200/600 |
| auth | client address on the two OAuth mounts; the callback also process-wide | 20/10; callback 120/60 overall |
| deny | signed-in user: refusals written to the Audit Trail | 1/10 |
| slash | Discord user: slash commands | 20/10 |

The Table Actions (the Slash Commands run from the browser,
[ADR-0070](adr/0070-table-actions.md)) draw from the same buckets, not from
`slash`: `RollDice`, `Say`, `Direct` and `SetPartyMarker` are `write`;
`SpeakRecap` and `PostRecap` are `heavy`, because a Recap read aloud is minutes
of speech and a posted one is several Discord messages. At the defaults one GM
can have six Recaps a minute read or posted, a budget shared with the other
`heavy` procedures.

A call refused by an actor, guest or daily bucket is, on a Connect mount,
`ResourceExhausted` with the metadata `Glyphoxa-Error-Reason: rate_limited`
and `Retry-After: <seconds>`; a plain mount answers `429` with `Retry-After`.
The per-address guard (`ip`, `auth`) runs before Connect sees the request, so
it answers a plain-text `429` with `Retry-After` on **every** mount, Connect
ones included (a Connect client reads that as `Unavailable`). Rate-limit refusals are never written
to the Audit Trail, and other refusals only up to the `deny` budget
(`glyphoxa_audit_denials_suppressed_total` counts the rest).
`glyphoxa_rate_limited_total{class,scope}` counts refusals.

The client address is the socket peer when that is a public address (a
forged `X-Forwarded-For` sent straight to the pod is ignored), and the
forwarded address (`GLYPHOXA_TRUSTED_CLIENT_IP_HEADER`, else the last
`X-Forwarded-For` hop) only when the peer is the deployment's own proxy
(loopback or private). Behind a proxy that passes a client's
`X-Forwarded-For` through **without appending**, set the trusted header, or a
client chooses its own address key; an `open` deployment without it logs a
WARN at boot.

The buckets reset on every restart of the web pod, which is every release, and
are exact only because the web tier is one pod (ADR-0039).

## Request limits: Plan Limits

A Tenant's **Plan Limits** are maximums read from its Plan's `limits` bag in
the plan catalog ([ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md),
`plans.catalog` in the chart). `0` is unlimited; an absent key takes the beta
default; unknown keys are ignored, and `billing plans-sync` refuses a negative
or fractional known key.

| Key | Beta default | Counted |
|---|---|---|
| `max_campaigns` | 5 | Campaigns, archived ones included |
| `max_agents` | 40 | NPCs and Butlers |
| `max_nodes` | 3000 | wiki entries (Knowledge Graph Nodes) |
| `max_maps` | 40 | Maps |
| `max_edges` | 20000 | connections between entries |
| `max_pins` | 2000 | map pins |
| `max_boards` | 200 | boards |
| `max_planning_threads` | 200 | planning chats |
| `max_characters` | 100 | Characters |
| `max_guests` | 25 | Campaign Guests; live campaign invitations are compared separately |
| `max_blob_bytes` | 256 MiB | stored images and audio (maps, portraits, Highlight clips) |
| `max_text_bytes` | 32 MiB | Node bodies + Aspect values + planning messages (+256 bytes each) |
| `max_history_bytes` | 64 MiB | imported Transcript Lines (+256 each), Chunks (+4096 each), Node Appearances (256 each) and Journal Entries (+256 each) |

**Who is limited.** A Tenant with an active Plan gets its Plan's limits in
**both** Admission Modes, `allowlist` included. Only a Tenant **without** one
(no subscription, or one ended by `billing cancel`) depends on the mode: the
beta defaults in `open`, unlimited in `allowlist`. So upgrading an
`allowlist` deployment to the release that enforces Plan Limits already
limits every Tenant you bound with `billing subscribe`; check their usage
first
([deploy/saas-operations.md](deploy/saas-operations.md#the-plan-limits-adr-0069)).
Flipping to `open` then limits the Plan-less ones too, Platform Admin Tenants
included: bind them to a Plan whose limits are all `0` before the flip.

**Where it is enforced.** Creates and text writes on the Connect API check
the Tenant's usage plus what the call adds under a per-Tenant lock (the
procedures are listed in `internal/auth/limit_table.go`). Blob bytes are
checked exactly inside every blob write, in the web and the voice process. A
Campaign Bundle or Foundry import checks the whole bundle before writing and
answers `409` naming the limit ("this import needs N …; your plan allows M").
Joining through a campaign invitation past `max_guests` bounces to
`/login?error=guest_limit`. A refused call is `ResourceExhausted` with
`Glyphoxa-Error-Reason: plan_limit_reached` and `Glyphoxa-Limit: <key>`; a
failed usage read fails closed (`Unavailable`). Live voice never refuses:
History is checked on import only.

At `max_text_bytes` an edit that shortens an entry is still refused (the check
adds the request's size); delete an entry first, or lift the limit.

A key left out of a Plan's `limits` bag takes the beta default, so a Plan with
no `limits` at all is limited exactly like a Plan-less Tenant in `open` mode,
in either mode. An unlimited
Plan names all thirteen keys with `0`. How to read a Tenant's usage against
its limits and how to lift one is in
[deploy/saas-operations.md](deploy/saas-operations.md#the-plan-limits-adr-0069).

## Request limits: memory bounds

Bounds on how much one request, or one actor, can make the web process hold in
memory ([ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md)). Not
configurable; they apply in every Admission Mode and whether or not Rate
Limits are on.

| Bound | Value | Where |
|---|---|---|
| Connect request read limit | 1 MiB on every service; 2 MiB on CampaignService; 48 MiB only for `CreateMap`, `ReplaceMapImage` and `SetNodePortrait` | `internal/auth/interceptors.go`, `cmd/glyphoxa/memorybounds.go` |
| Uploads in flight | 2 per signed-in user, 4 per process (worst case 4 × 48 MiB = 192 MiB buffered) | `internal/auth/memorybounds.go` |
| Live event streams (SSE) | 8 open at once per signed-in user | `cmd/glyphoxa/memorybounds.go` |
| Campaign Bundle import or export | one at a time per process; 192 MiB compressed, 256 MiB decoded | `internal/bundle/codec.go` |
| Foundry import upload | 64 MiB | `internal/foundry/foundry.go` |

An upload over its Gate is `ResourceExhausted` with
`Glyphoxa-Error-Reason: uploads_busy` and `Retry-After: 5`; a stream over its
Gate is a plain `429` with `Glyphoxa-Error-Reason: streams_busy` and
`Retry-After: 5`. `glyphoxa_concurrency_refused_total{kind="upload"|"sse"}`
counts both.

## Paid calls: in-flight cap and the Platform Spend Ceiling

In `open` Admission Mode every AI call outside a live session (content
drafting, generated maps and portraits, pin suggestions, recaps, voice
previews, Highlight sound, the planning chat) registers before it reads the
allowance, and each open call counts at least $0.05 against the allowance
until its real usage reaches the Usage Ledger (`internal/billing/offsession.go`).
A Tenant that a plan allowance or the Platform Spend Ceiling binds has at most
**3** such calls in flight; its Campaign Guests together hold at most **1** of
them. Background jobs (every job kind the web process runs, Highlight images
among them) are not counted against the 3, because the job runner bounds its
own concurrency, but still reserve against the allowance. BYOK Tenants and
`allowlist` mode are not capped.

The **Platform Spend Ceiling** (`GLYPHOXA_PLATFORM_SPEND_CEILING_USD`, default
`50` in `open` mode) is the most every Tenant together may spend on the
deployment's Platform Keys in one UTC calendar month. The month's sum counts
a Usage Ledger row when its day lies inside one of its Tenant's platform-key
subscriptions, so a trial's spend stays counted after the Tenant moves to
BYOK; it is re-read at most every 10 seconds (`internal/spend/ceiling.go`).
It is checked at every session start and every paid call above, and binds
every Tenant on a platform-key Plan, with or without an included allowance.

| Refusal | `Glyphoxa-Error-Reason` | Meaning |
|---|---|---|
| Plan allowance spent | `allowance_exhausted` | this Tenant's `included_usage_usd` is used up this month |
| Ceiling reached | `platform_budget_exhausted` | the deployment-wide month is used up; every platform-key Tenant is refused until the month turns |
| In-flight cap | `paid_calls_busy` (`Retry-After: 5`) | retry; nothing is spent |

All three are `ResourceExhausted` (`internal/rpc/allowance_error.go`). A session
start refused by the ceiling ends with the start-failure code
`platform_budget_exhausted` (`internal/session/failcode.go`). A background job
skips on a spent allowance or ceiling (a Highlight stays without its image).
A failed read of the month's sum refuses the call. There is no metric for the ceiling: read the month's sum
with the SQL in [deploy/saas-operations.md](deploy/saas-operations.md#the-platform-spend-ceiling-adr-0069).

## Environment variable reference

Every variable the shipped binary reads. See `.env.example` for a copy-paste
template with placeholders. Provider keys are BYOK (ADR-0004): only the ones a
used provider needs are required. Embeddings are the exception to the key
matrix: v1.0 embeds through **Ollama only**
([ADR-0011](adr/0011-transcript-chunks-async-embeddings.md)) — no key, just a
reachable endpoint. The default is loopback, so any containerized run (the
image ships no Ollama) must point `GLYPHOXA_OLLAMA_URL` at a real Ollama
server (the Helm chart's `ollamaUrl` value renders it), or semantic memory
(L2) stalls with a WARN loop while everything else keeps working. If the
chart runs Ollama in-cluster (`ollama.enabled: true`), give the pod a real
CPU request via `ollama.resources` — without one it can be throttled to
near-zero under node contention, and speculative memory recall
([ADR-0042](adr/0042-streaming-stt-speculative-memory-recall.md)) falls back
to an inline embedding call under a hard budget (500 ms by default,
`GLYPHOXA_RECALL_BUDGET`; `internal/recall/recall.go`'s `defaultBudget`) that a
CPU-starved pod cannot meet, degrading recall to no-memory on timeout.

| Variable | Required | Purpose |
|----------|----------|---------|
| `GLYPHOXA_DATABASE_URL` | all Modes (DB path) | Postgres DSN. Fatal if this and `DATABASE_URL` are both empty. |
| `DATABASE_URL` | fallback | Used only if `GLYPHOXA_DATABASE_URL` is empty. |
| `GLYPHOXA_SECRET` | `seed` + saving BYOK keys | base64 32-byte cipher key (`openssl rand -base64 32`). Empty ⇒ `seed` fails and saves fail; reads still work. Also the source of the key that encrypts stored clips and images ([ADR-0073](adr/0073-encryption-at-rest.md)); without it and without `GLYPHOXA_BLOB_KEY` those are stored in plaintext. |
| `GLYPHOXA_BLOB_KEY` | optional | base64 32-byte key that encrypts stored clips and images instead of the one derived from `GLYPHOXA_SECRET`, so it can be rotated on its own. Invalid ⇒ fatal. See [encryption-at-rest.md](deploy/encryption-at-rest.md#rotating-and-losing-keys). |
| `GLYPHOXA_BLOB_KEY_PREVIOUS` | optional | Replaced blob keys, comma-separated. They only open existing blobs, until the boot sweep has re-encrypted them. |
| `DISCORD_BOT_TOKEN` | `voice` (fatal); web/all fallback | Discord gateway/voice bot token. |
| `DISCORD_OAUTH_CLIENT_ID` | `web`/`all` | OAuth app client ID. |
| `DISCORD_OAUTH_CLIENT_SECRET` | `web`/`all` | OAuth app client secret. |
| `DISCORD_OAUTH_REDIRECT_URL` | `web`/`all` | Must equal the app's registered redirect exactly. Its scheme also decides the session cookies' `Secure` attribute: `https://…` ⇒ `Secure` cookies, `http://…` ⇒ plain (local dev). |
| `GLYPHOXA_OPERATOR_IDS` | `web`/`all` (`allowlist` mode) | The Platform Admins: Discord snowflakes (comma/whitespace-separated, digits only) who may always sign in and who admit everyone else from the Admin screen (§6, *Managing access*). In `allowlist` Admission Mode it is required: empty, separators-only, or non-numeric entries ⇒ fatal. In `open` mode it may be empty. Also a deployment-wide GM override for Slash Commands and the Butler voice gate. |
| `GLYPHOXA_ADMISSION_MODE` | optional | Who may complete the Discord login ([ADR-0055](adr/0055-self-signup-admission-modes.md)): `allowlist` (Platform Admins on `GLYPHOXA_OPERATOR_IDS`, plus whoever they admit from the Admin screen) or `open` (any Discord User; each signup founds its own Tenant). Unset ⇒ the posture recorded in the database, `allowlist` on a fresh one. Any other value ⇒ fatal. Flipping `open` → `allowlist` and restarting evicts every signup who holds no Access Grant. |
| `GLYPHOXA_SIGNUP_PLAN_SLUG` | `open` mode | The Plan every open-mode signup is bound to. In `open` mode the boot fails unless it names a synced, non-archived Plan (`glyphoxa billing plans-sync`, [deploy/saas-operations.md](deploy/saas-operations.md)). Ignored in `allowlist` mode. |
| `GLYPHOXA_PLATFORM_SPEND_CEILING_USD` | `open` mode | Platform Spend Ceiling ([ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md)): the most every Tenant together may spend, in estimated USD per UTC calendar month, on the deployment's Platform Keys (a Tenant's spend counts on the days it holds a platform-key Plan, a trial's included). Once the month's sum reaches it, every platform-key Tenant's AI calls and session starts are refused until the month turns (BYOK Tenants are never bound). Default `50`; `0` switches it off (WARN at boot); an unparsable or negative value keeps the default. Ignored in `allowlist` mode. A Tenant bound by a plan allowance or this ceiling also has at most 3 AI calls in flight at once (Campaign Guests together: 1, so the GM keeps 2; background jobs exempt); BYOK Tenants and `allowlist` mode are not capped. |
| `GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG` | `open` mode | The BYOK Plan a **Young Account**, or a signup past the daily Trial Grant budget, is bound to instead of the signup Plan (the Signup Throttle, [ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md)). No default in the binary; the chart and `install.sh` set the BYOK tier they sync. When set behind a platform-keyed signup Plan, the `open`-mode boot fails unless it names a synced, non-archived Plan with `key_source` `byok`; behind a BYOK signup Plan a bad value is warned about and ignored. Unset with a platform-keyed signup Plan ⇒ a boot WARN, and those signups are refused rather than moved to BYOK. |
| `GLYPHOXA_MAX_TENANTS` | optional (`open` mode) | Signup Throttle: total Tenants of the deployment; a founding past it is refused. Default `150`; `0` disables; blank, unparsable or negative ⇒ default. Returning users are never refused. |
| `GLYPHOXA_SIGNUPS_PER_DAY` | optional (`open` mode) | Signup Throttle: Tenant foundings in any 24 hours. Default `25`; `0` disables. |
| `GLYPHOXA_YOUNG_SIGNUPS_PER_DAY` | optional (`open` mode) | Signup Throttle: foundings by Young Accounts in any 24 hours, checked before `GLYPHOXA_SIGNUPS_PER_DAY` so throwaway accounts use up only their own budget. Default `5`; `0` disables. |
| `GLYPHOXA_TRIAL_GRANTS_PER_DAY` | optional (`open` mode) | Signup Throttle: signups bound to a platform-keyed signup Plan (Trial Grants) in any 24 hours; past it a signup gets the fallback Plan. Default `10`; `0` disables. |
| `GLYPHOXA_TRIAL_MIN_ACCOUNT_AGE` | optional (`open` mode) | Signup Throttle: a Discord account younger than this (read from its snowflake id), or of unknown age, is a Young Account and never gets a trial. A Go duration; default `720h` (30 days); `0` makes only unknown-age accounts young. A refusal is logged at ERROR and audited (`login.rejected`, `denied_signups_paused`); `glyphoxa billing signups` prints today's counts against these caps. |
| `GLYPHOXA_MAX_VOICE_SESSIONS` | optional | Process-wide cap on concurrent live Voice Sessions (one per Tenant); a running Planning Call ([ADR-0074](adr/0074-planning-call.md)) counts as one. Default `1`, values < 1 ⇒ 1. A start beyond it is refused with a user-visible error. Raising it is soak-gated for DAVE/central-token deployments (#493). It is read by every process that runs the voice loop: the `all` process (chart `web.maxVoiceSessions`) and each `voice` worker (chart `voice.maxVoiceSessions`), where it is how many sessions and calls that one worker hosts. A worker at its cap claims nothing, so on a split deployment a start waits for a free worker and answers `worker_pending` after 20 s instead of being refused at once. |
| `GLYPHOXA_DEV_MODE` | never in prod | Non-empty (except `0`/`false`/`no`/`off`) ⇒ OAuth-less local dev on `127.0.0.1` with auto-auth. |
| `GLYPHOXA_LOG_FORMAT` | optional | `json`, or `text` (the default for any other value). |
| `GLYPHOXA_GATEWAY_IDENTIFY_WARN_THRESHOLD` | optional | Per-application 24h Discord gateway IDENTIFY count above which a structured warning fires (token-reset early-warning, #486). Positive integer; blank/non-numeric/≤0 ⇒ default `500` (below Discord's 1000/token/24h limit). See [deploy/saas-operations.md §7](deploy/saas-operations.md). |
| `GLYPHOXA_TRUSTED_CLIENT_IP_HEADER` | optional (`web`/`all`) | The one request header your reverse proxy sets to the real client address, **overwriting anything the client sent** — used for the IP stored on the login session's audit record and on Audit Trail rows ([ADR-0068](adr/0068-audit-trail.md)), and as the key of the per-address Rate Limits (`ip`, `auth`; [ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md)) when the socket peer is the deployment's own proxy. Set `CF-Connecting-IP` when the instance is reachable *only* through Cloudflare (e.g. a Cloudflare Tunnel); `deploy/saas/install.sh` asks for it (`GX_TRUSTED_CLIENT_IP_HEADER`) and writes it as `web.extraEnv`. Unset ⇒ no header is trusted: the last `X-Forwarded-For` hop (the one the nearest proxy appended), else the socket peer. Never name a header your proxy merely passes through — a client could then choose its own audit address and its own Rate Limit bucket. |
| `GLYPHOXA_RATE_LIMIT` | optional (`web`/`all`, `voice`) | `on` (default) or `off`: the Rate Limits of [ADR-0069](adr/0069-tenant-limits-rate-limits-field-caps.md) (see *Request limits: Rate Limits*). Always off under `GLYPHOXA_DEV_MODE`. Any other value logs a WARN and leaves limiting on. Turn it off for load tests and e2e suites that are not in dev mode. |
| `GLYPHOXA_RATE_LIMIT_SCALE` | optional | A number > 0 multiplying every rate and burst (`2` doubles them all, `0.5` halves them; a burst never drops below 1). Default `1`. Not a number, or ≤ 0 ⇒ WARN and `1`. |
| `GLYPHOXA_AUDIT_RETENTION` | optional (`web`/`all`) | How long Audit Trail rows ([ADR-0068](adr/0068-audit-trail.md)) are kept before the daily housekeeping pass deletes them. A Go duration (`2160h` = 90 days); blank, unparsable or non-positive ⇒ the default `4320h` (180 days). The rows carry client IP addresses, so keep it no longer than your privacy policy states. |
| `GLYPHOXA_OLLAMA_URL` | optional | Ollama embeddings endpoint override; default `http://127.0.0.1:11434`. v1.0 embeddings are **Ollama-only** (ADR-0011), so set it wherever the process has no local Ollama — containers and k8s pods (k3d: `http://host.k3d.internal:11434`). The server must serve `nomic-embed-text`. Unreachable ⇒ semantic memory (L2) stalls loudly; nothing else breaks. |
| `GLYPHOXA_PRIVACY_POLICY_URL` | optional | The deployment's published privacy-policy page. The Bot links it from the transcription disclosure it posts in the voice channel at Voice Session start (#519) — the players at the table are data subjects who may never open the web app. Blank ⇒ the disclosure still posts, without a link. The Helm chart derives it from `ingress.host` + `/privacy` when `privacyPolicyUrl` is unset. |
| `GLYPHOXA_VOICE_IDLE_CLOSE_WINDOW` | optional | How long a Voice Session may process no audio before the hosting Voice Instance closes it ([ADR-0061](adr/0061-idle-close-voice-session-watchdog.md)). Go duration; default `15m`. The literal `off` disables idle closing — a value that is not a duration is treated as a typo and takes the default, so a resource protection is never switched off by accident. "Audio" is inbound room speech or the Bot being asked to speak (`/say`, voiced recap, Highlight replay); a table that is present but silent for the whole window **is** closed. |
| `GLYPHOXA_VOICE_IDLE_CLOSE_SWEEP` | optional | How often the Idle Close watchdog checks; default `30s`. This is the granularity of the close, not of the window. |
| `GLYPHOXA_VOICE_MAX_CONNECT_CYCLES` | optional | How many Discord connect cycles one Voice Session may run through before it is closed as churning; default `200`, `0` disables. Every cycle rebuilds the per-cycle world (voice connection, codec, one HTTP transport per provider adapter, a VAD session per Speaker Lane, a streaming-STT websocket) and not all of it is reclaimed. |
| `GLYPHOXA_VOICE_HEAP_CEILING_MIB` | optional | Go heap footprint in MiB above which the Voice Instance closes the single least-recently-active Voice Session it hosts; default `0` (off). A **process** reading, so with `GLYPHOXA_MAX_VOICE_SESSIONS` > 1 one Tenant's pressure can cost another Tenant their session — deliberate (the alternative at the memory limit is an OOM kill that takes them all), but size it against your own container limit rather than guessing. |
| `GLYPHOXA_VOICE_GOROUTINE_CEILING` | optional | Process goroutine count above which the Voice Instance sheds its quietest Voice Session; default `0` (off). Same process-wide caveat as the heap ceiling. |
| `GLYPHOXA_VOICE_MEDIA_STALL_WINDOW` | optional | How long the voice UDP socket may be silent — despite evidence it should be receiving: the server's keepalive echoes ceasing on a socket that had them, or a participant announcing speech with no RTP following — before the media watchdog declares the Discord media path dead and rebuilds the voice connection ([ADR-0064](adr/0064-voice-media-path-liveness.md), #633). Go duration; default `45s`; the speaking tier is doubled while a fresh connection has yet to carry its first packet. The literal `off` disables the verdict (the once-a-minute liveness log keeps running); an unparsable value takes the default. A quiet table can never trip it: quiet stops RTP, never the echoes, and produces no Speaking announcements. |
| `GLYPHOXA_STT_STREAMING` | optional | Off-switch for streaming STT ([ADR-0042](adr/0042-streaming-stt-speculative-memory-recall.md), amendment 2026-11-22). Streaming — ElevenLabs Scribe v2 Realtime over a websocket instead of one batch POST per utterance — is **on by default**: unset, blank, or any other value streams. Only `0`/`false`/`no`/`off` (any case) turns it **off** and puts every utterance on batch STT. Read once at process start, so changing it needs a pod restart; set it on the pod that runs voice (`web.extraEnv` in `-mode all`, `voice.extraEnv` in a split deployment). While a stream is down an utterance falls back to the batch adapter automatically; local VAD stays the endpointing authority either way. `glyphoxa_voice_stt_final_total{transport,reason}` shows how many finals streamed and why the rest did not. |
| `GLYPHOXA_RECALL_BUDGET` | optional | The longest a turn waits for NPC memory recall before going on without it ([ADR-0042](adr/0042-streaming-stt-speculative-memory-recall.md), amendment 2026-11-20). Go duration; default `500ms`; blank, non-positive or unparsable ⇒ default. A ceiling, not the usual cost: with streaming STT a recall whose utterance closed a sentence in a partial is prefetched during speech and costs about a millisecond; otherwise — short utterances (the first partial arrives ~2.3 s into the audio), and every utterance on batch STT — the turn pays the embeddings time (a few hundred ms on a CPU-only Ollama). Two series show a recall drifting into the budget (memory search cost grows with the Campaign, #691): the skip ratio `sum(rate(glyphoxa_voice_memory_recall_total{outcome="skip"}[15m])) / sum(rate(glyphoxa_voice_memory_recall_total[15m]))` (the `sum` on both sides is required: without it the division pairs the skip series only with itself and always yields 1), and the p95 recall duration `histogram_quantile(0.95, sum by (le) (rate(glyphoxa_voice_memory_recall_seconds_bucket[5m])))` against this value. |
| `GLYPHOXA_STT_STREAM_MAX_LANES` | optional | With streaming on: how many Speaker Lanes beyond the default lane get their own STT stream; past it a lane transcribes by batch. Integer; default `4`; `0` disables per-lane streaming (the default lane keeps its stream, which it opens on its first speech); negative/non-numeric ⇒ default. Each streaming lane holds one realtime connection to the provider while it is live (lanes are reaped after 2 min of silence). |
| `GLYPHOXA_STT_KEYTERMS` | optional | Off-switch for STT keyterms ([ADR-0042](adr/0042-streaming-stt-speculative-memory-recall.md), keyterm amendment 2026-11-22; #701). **On by default**: each Voice Session sends the names at its table to the recognizer as keyterms — in priority order every Cast NPC's name, the Butler's, then those NPCs' aliases, then the player characters' names and their aliases — on both STT transports (the realtime dial and every batch request), so a short name stops arriving as a near-miss ("Flo" heard as "So" or "Flow") that Address Detection then refuses to route. Only `0`/`false`/`no`/`off` (any case) turns it **off**; unset, blank or anything else leaves it on. Read once at process start (set it where `GLYPHOXA_STT_STREAMING` goes); the list itself is built once per Voice Session, so a renamed NPC or a new player character is picked up by the next session. **Limits:** at most 50 terms and 1000 characters in total are sent — the realtime endpoint refuses a session past either — each term cut to 50 characters and 5 words, with `< > { } [ ] \` removed and a term without any letter or digit dropped; when a table has more names than that the list is cut from its low-priority end (player-character aliases go first, an NPC's name last), and the session-start log line `stt keyterms` reports `terms` and `dropped`. A name that is an everyday word of the Campaign Language ("Wolf", "Karte") is never sent. **If the provider refuses the list anyway** the session keeps hearing: it warns once (`stt keyterms: the provider refused the keyterm list`), stops sending keyterms on both transports until its next reconnect, and transcribes unbiased — no utterance is lost and no restart is needed. **Caveat — homophones:** a keyterm pulls words that sound like it towards its spelling. Speech that sounds nothing like a name never gained one in testing, but a true homophone is rewritten ("Der Floh springt über den Tisch" arrived as "Der Flo springt …", a lone "Flow." as "Flo.") and then counts as the name being said. If a table's vocabulary collides with an NPC's name, rename or alias the NPC, or switch keyterms off. **Cost:** the provider bills keyterms as a surcharge on STT audio — +$0.08 per audio-hour on realtime ($0.22 → $0.30), +$0.05 on batch ($0.20 → $0.25), as of 2026-11-22; the spend meter prices all STT audio at the $0.30 upper bound. No measurable latency change. |
| `GLYPHOXA_TABLE_TALK` | optional | Off-switch for Table Talk ([ADR-0059](adr/0059-volatile-hot-context-tail-gm-directives.md), amendment 2026-12-03; #696). **On by default**: each Voice Session keeps one in-memory record of what the room heard — every non-empty human utterance, addressed or not, and every Agent or Stand-in sentence that reached the speakers — and each Character NPC and Stand-in sees the last few minutes of it (at most 12 lines, 1200 characters) in its prompt, so an NPC can follow a conversation it was not addressed in. The Butler never sees it. Nothing is persisted. Only `0`/`false`/`no`/`off` (any case) turns it **off**; unset, blank or anything else leaves it on. Read once at process start (set it where `GLYPHOXA_STT_STREAMING` goes, e.g. through the chart's `extraEnv`); it is the no-deploy rollback for the prompt change. **Privacy:** with it on, unaddressed table talk reaches the LLM provider on every Character NPC turn, not only through memory recall; the session-start notice says so. |
| `GLYPHOXA_STT_LANGUAGE_HINT` | optional | **Opt-in** (`1`/`true`/`yes`/`on`, any case; unset or anything else ⇒ off): send the Campaign Language to the recognizer as `language_code` on both STT transports instead of letting it detect the language of each utterance. Off by default because a table may mix languages (German play with English rules talk), and a pinned language transcribes the other one badly. It does nothing for names — that is `GLYPHOXA_STT_KEYTERMS` — but it stopped wrong-script output on very short utterances in testing. Only the primary subtag is sent (`de-DE` ⇒ `de`); a Campaign without a language sends none. Read once at process start. |
| `GLYPHOXA_REPLY_COMPLETE_MARK` | optional | **Opt-in** for the reply_complete mark ([ADR-0028](adr/0028-tool-framework-internal-interface-simple-registry.md), amendment 2026-12-03; #687). Only `1`/`true`/`yes`/`on` (any case, trimmed) turns it **on**; unset, blank or anything else leaves it off. On, a Voice Session's Agents declare an optional `reply_complete` argument on their proposal-mediated Tools (`remember_knowledge`), and a round that spoke the answer and filed the proposal with `reply_complete: true` ends the Turn — no follow-up generation that answers a second time, one LLM round fewer. A model that leaves the mark out keeps the old behaviour for that Turn. Off (the default) is the pre-#687 loop: a follow-up generation after every proposal round. It stays off for two reasons from the live `llmbench` runs of 2026-12-03 (scripts `merken` + `trubel`). First, there was almost nothing to remove: `claude-haiku-5-5` and `openai/gpt-oss-120b` file the proposal in a round without prose and speak afterwards, so the double answer the mark can remove did not show up in any arm. One mark-off gpt-oss Turn in 162 did answer twice, but in a shape the mark cannot end: the proposal filed with the spoken summary failed on an invalid argument, was retried in a prose-less round, and the model then repeated the summary (an error result always gets the follow-up). Second, it is not free on every model: on `openai/gpt-oss-120b` (Groq) the arm with the mark had more provider `tool_use_failed` rejections in one run (10 vs 1, first-sentence p95 1421 vs 626 ms; a 6-pass rerun showed 5 vs 5 and 735 vs 677 ms), and in both runs one Turn acknowledged a note ("notiert") without filing the proposal, which never happened without the mark; gpt-oss also marks `true` on rounds that did not answer. **Before turning it on, bench the target model with and without it** (`GX_LLMBENCH_REPLY_MARK=1` vs unset; compare errors, tools OK, `malformed.stream_error`, and whether its `true` marks sit on rounds that answered), and turn it on only for a model that shows the double answer. Deployment-wide, not per Tenant; read once at process start on the pod that runs voice (`web.extraEnv` in `-mode all`, `voice.extraEnv` in a split deployment), so a change needs a restart. Two `INFO` log lines: `tool: follow-up round spoke after a prose round whose proposal calls did not mark the reply complete` is the double-answer shape the mark can remove (a prose round with only proposal calls, no error result and no `true` mark, directly followed by a round that spoke again) and is logged by Voice Sessions **with the mark off too** (`mark_declared=false`), so it is the production signal for whether a model needs the mark. It is a candidate, not proof (a filler like "I'll note that." plus a proposal plus the answer matches too), it misses a repeat after an errored or prose-less round in between (which the mark cannot end either), and the planning chat never logs it; `tool: reply marked complete; turn ends without a follow-up generation` appears only with the mark on (with `prose_runes`: a very small count after a filler like "Moment." means the model marked too early, so switch it off). Switching it changes the declared Tool schema, so the first Turn of each Agent with `remember_knowledge` misses the provider's prompt cache once. |
| `GLYPHOXA_TTS_TRANSPORT` | optional | How the ElevenLabs adapter synthesizes ([ADR-0023](adr/0023-tts-provider-matrix-elevenlabs-openai.md), amendment 2026-11-22 "optional WebSocket transport"). Blank or `http` ⇒ one `POST /v1/text-to-speech/{voice}/stream` per sentence on a kept-warm connection (**the default**). `ws` ⇒ sentences of voices on the `eleven_v3*` / `eleven_v4*` model families ride pooled Text-to-Dialogue websockets instead (~45 ms earlier first audio on a warm socket, measured); voices on any other model stay on HTTP, and so does a sentence the pool has no room for. Each open socket holds one **dialogue-session slot** of the ElevenLabs plan behind the key: at most 2 per voice and 8 per Voice Session, closed 60 s after last use in a silent room — while people keep talking, one socket per recently used voice (two voices at most) stays open until that voice has been quiet for 5 minutes. When the account's slots run out (handshake `429`) the sentence is spoken over HTTP and no socket is dialled for 15 s. Each connect logs `tts: synthesis transport` with the transport in use. Case-insensitive; any other value logs a warning and keeps `http`. |
| `GLYPHOXA_LLM_DEFAULT_PROVIDER` | optional | The deployment-default LLM provider ([ADR-0036](adr/0036-voice-llm-llama-3-3-70b-on-groq.md), amendment 2026-11-22): `groq`, `anthropic` or `gemini` (case-insensitive). It is what a Tenant runs when it has saved **no LLM Provider Config of its own** — Voice Sessions, the Highlight classifier, recap, assist and the planning chat all resolve through the same value; a Tenant's own row always wins. Unset ⇒ the code default, Groq. Read once at boot in every Mode, and **fatal** when wrong: an unknown provider, or a named provider whose platform key (`GROQ_API_KEY` / `ANTHROPIC_API_KEY` / `GEMINI_API_KEY`) is empty, stops the process with a message naming the variable — a deployment that promises a default no keyless Tenant can speak on does not start. The platform-key entitlement (ADR-0054/0055) gates this provider's key exactly as it gates Groq's: a BYOK-plan Tenant with no saved key is still refused. Helm: `llm.defaultProvider` (rendered into both pods; the chart fails the render on the same two mistakes). |
| `GLYPHOXA_LLM_DEFAULT_MODEL` | optional | The model asked of the default provider, e.g. `claude-haiku-4-5`. Unset ⇒ that provider's default (`openai/gpt-oss-120b` on Groq, `claude-haiku-5-5` on Anthropic) — one model for voice **and** the off-session engines; nothing falls through to the Anthropic adapter's flagship. Set without a provider it applies to Groq. It is the model requested **and** the model metered, so pick one `internal/spend/prices.go` prices: an unpriced id is charged at one flat fallback rate (\$5 / \$15 per MTok) that can exhaust a trial allowance in a handful of turns on a cheap model and under-meters an Opus-class one — the boot logs a WARN naming it. This env is the only way an unpriced model runs on a platform key: a Tenant riding the platform key can itself only pick priced models. A Tenant row on the default provider that names no model follows this value too. It is **not** the Planning chat's model when a Tenant chooses a chat provider explicitly: that choice has its own default (`claude-sonnet-5-5` on Anthropic, `openai/gpt-oss-120b` on Groq; [ADR-0062](adr/0062-butler-planning-chat.md), amendment 2026-11-22). A chat that follows voice, or a Tenant with no rows, still resolves through this value. Helm: `llm.defaultModel`. |
| `GLYPHOXA_WEB_SEARCH_BACKEND` | optional | Which Search Backend serves the Butler's **web search** ([ADR-0071](adr/0071-butler-web-search.md)): the `web_search` Tool the Butler uses when the Game Master asks it to look something up in a Voice Session. Blank or `auto` ⇒ on, using the one backend that exists (Anthropic's server-side web search); `anthropic` names that backend; `off` ⇒ no Butler on this deployment searches the web, whatever its Tool Grant says (the Tool stays listed in the Agent editor but is never offered to the model). Case-insensitive. Any other value is treated as `off` and logged as an error at boot — a typo neither enables a paid feature nor stops the process. It needs **no key of its own**: a search runs on the Tenant's own Anthropic LLM key when it has one, otherwise on `ANTHROPIC_API_KEY` for Tenants entitled to the Platform Keys; a Tenant with neither is not offered web search (the Butler never sees the Tool). Cost on the platform key: about \$0.012 per search (\$0.01 search fee plus \$0.001–\$0.002 of the sub-request's `claude-haiku-5-5` tokens), metered into the session's spend cap and the Usage Ledger; a full session of 30 searches is about \$0.35. Bounds: one search per Butler reply, 4 per minute and 30 per Voice Session, and a 6 s deadline per search. Web search must be enabled for the key's organisation in the Anthropic Console (it is by default). Read in every Mode that runs Voice Sessions. Migration `00067` grants the Tool to every Butler, so set `off` **before** upgrading to keep the feature dark. Helm: `webSearch.backend` (rendered into both pods only when set; the chart fails the render on any other value; `off` works quoted or unquoted, since the chart renders the YAML boolean `false` as `off`). |
| `GLYPHOXA_ADDRESS_CONTINUATION_WINDOW` | optional | How long an unnamed follow-up stays with the Agent just addressed (the Continuation Window, ADR-0024). Go duration; default `30s`; `0s` ⇒ never continue (every utterance must name its Agent); negative/unparsable ⇒ default. |
| `GLYPHOXA_FLIGHT_TRACE_THRESHOLD_MS` | optional | Arms the execution-trace flight recorder (#607) in every process hosting the voice loop: each turn slower than this many milliseconds dumps the last ~10s of `runtime/trace` (newest 8 kept, at most one per 30s). e.g. `2500` = the p95 SLO. Default off; ~1-2% CPU while armed. The Helm chart's `voice.extraEnv` / `web.extraEnv` is the place to set it. |
| `GLYPHOXA_FLIGHT_TRACE_DIR` | optional | Where flight-recorder snapshots go; default `$TMPDIR/glyphoxa-flight` (`/tmp/glyphoxa-flight` — the chart mounts a writable emptyDir at `/tmp`). Must be writable. |
| `GLYPHOXA_TAPE_CONSENT_RECONCILE_INTERVAL` | optional | How often a Voice Instance re-reads Rollover Tape consent from the database, so a grant/revoke made on another pod converges (#492). Go duration; default `5s`; unparsable/≤0 ⇒ default. |
| `GLYPHOXA_PRESENCE_RECONCILE_INTERVAL` | optional | How often the presence registry re-reconciles every Tenant's standing Discord client and Slash Command registration against the database (catching settings saved on another pod). Go duration; default `30s`; blank/invalid/≤0 ⇒ default. |
| `GLYPHOXA_PRESENCE_OWNER_INTERVAL` | optional | `voice` worker: how often the `presence_owner` election winner renews its claim (ADR-0057 (c)). Go duration; default `5s`. Keep well under the expiry. |
| `GLYPHOXA_PRESENCE_OWNER_EXPIRY` | optional | `voice` worker: how long a silent presence owner keeps the row before a challenger takes over interaction dispatch. Go duration; default `15s`. |
| `GLYPHOXA_VOICE_CLAIM_POLL` | optional | Claim-plane poll cadence (#491): how often a `voice` worker looks for unclaimed Voice Session intents and Planning Call offers, and how often a `web` tier's Voice Session Start/Stop polls for the worker's answer. Go duration; default `2s`. Set the same value on the `web` and the `voice` processes. A Planning Call offer can be claimed for 15 s, so a worker that hosts calls warns at boot when its poll is above `5s`. The `web` tier's Planning Call start and stop do not follow this variable: they read the call's row every 500 ms, fixed. |
| `GLYPHOXA_VOICE_HEARTBEAT_INTERVAL` | optional | `voice` worker: heartbeat cadence for each claimed intent. Go duration; default `5s`. Must sit well under the expiry. A hosted Planning Call is beaten every second whatever this is set to; only the beats during its wind-down follow it. |
| `GLYPHOXA_VOICE_HEARTBEAT_EXPIRY` | optional | When a claimed intent's heartbeat is this stale, its worker is presumed dead and the intent is reaped (worker and web tier use the same horizon). Go duration; default `30s`. Set the same value on the `web` and the `voice` processes: the web tier reports a Planning Call as ended once its beat is this old, and a worker that could not beat for two thirds of it ends its call itself (20 s at the default). |
| `GLYPHOXA_PLANNING_CALL_PLANE` | optional | Split deployment (`web` + `voice`): `off` stops new Planning Calls through the claim plane ([ADR-0074](adr/0074-planning-call.md)). A `web` process then refuses a call start, and a `voice` worker claims no offer and builds no call runner; it still expires stale offers and deletes settled Planning Call rows after 24 hours, as every claim-plane worker does. A call that is running stays visible and can be ended. Any other value, or unset, is on: both processes log the effective state once at boot (Info `planning call plane`, `state=on` or `state=off`) and warn when the variable is set to something other than `off`. The `all` process does not read it. The chart sets it from `voice.planningCalls`, and by itself under `web.mode: web` when the release has no claim-plane worker. `voice.planningCalls: false` sets it on both pods, so it rolls the voice Deployment and ends the Planning Calls and Voice Sessions those workers host; to stop new calls without restarting a worker, set it to `off` in `web.extraEnv` only. See [devs/2026-07-20-voice-fleet-rollout.md](devs/2026-07-20-voice-fleet-rollout.md). |
| `GLYPHOXA_VOICE_DRAIN_BEAT_CAP` | optional | `voice` worker: how long a session wind-down keeps heartbeating before the worker stops beating for it (bounds a wedged drain). Go duration; default `0` ⇒ 10 × the heartbeat expiry (`300s` at defaults). |
| `GLYPHOXA_VOICE_CONTROL_BUDGET` | optional | Split deployment (`web` + `voice`): how long a live control relayed to the hosting worker (mute, `/say`, `/direct`, Butler say, Stand-in activation, #503) waits for its confirmation. It bounds the web's Table Actions the same way: `Say`, `Direct` and `SpeakRecap` ([ADR-0070](adr/0070-table-actions.md)) answer `Unavailable` with the reason `control_pending` when it runs out, which the console shows as "not confirmed yet" and does not retry, because the line may still be spoken. Go duration; default `15s` — keep it above the heartbeat interval plus one execution. |
| `GLYPHOXA_PPROF` | optional | `1` mounts `/debug/pprof` on the observability listener (#586) — including `/debug/pprof/goroutineleak` (Go 1.27+), which reports goroutines blocked on unreachable primitives, i.e. leaks a live pod can name without a rebuild. Off by default: profiles expose goroutine stacks (argument values included) and on-demand CPU profiling burns CPU. The metrics port is cluster-internal (ADR-0032), so this is an operator switch, not a security boundary. |
| `GLYPHOXA_PPROF_BLOCK_RATE` | optional | With `GLYPHOXA_PPROF=1`: nanoseconds of goroutine blocking per sampled event (`runtime.SetBlockProfileRate`) so `/debug/pprof/block` carries data; e.g. `10000000` ≈ one sample per 10ms blocked. Default off — sampling costs the realtime voice path. Non-numeric/≤0 ⇒ ignored. |
| `GLYPHOXA_PPROF_MUTEX_FRACTION` | optional | With `GLYPHOXA_PPROF=1`: sample 1/n of mutex contention events (`runtime.SetMutexProfileFraction`) so `/debug/pprof/mutex` carries data. Default off; non-numeric/≤0 ⇒ ignored. |
| `GLYPHOXA_GOROUTINE_LEAK_SAMPLE_INTERVAL` | optional | Go duration arming the `glyphoxa_goroutine_leaks` gauge: on scrape, at most once per interval, the Go 1.27 goroutineleak profile is sampled and the count of permanently blocked goroutines exported — the leak-trend companion to `GLYPHOXA_VOICE_GOROUTINE_CEILING`'s raw count. Each sample runs a GC cycle, so pick minutes, not seconds (e.g. `5m`). Default off; not-a-duration/≤0 ⇒ off. Independent of `GLYPHOXA_PPROF` (a count exposes no stacks). |
| `GROQ_API_KEY` | if Groq used | LLM provider key. |
| `ELEVENLABS_API_KEY` | if ElevenLabs used | STT/TTS provider key. |
| `GEMINI_API_KEY` | if Gemini used | LLM provider key; also the image-generation key (Highlight images, portraits, Maps). |
| `ANTHROPIC_API_KEY` | if Anthropic used | LLM provider key: the platform key behind `GLYPHOXA_LLM_DEFAULT_PROVIDER=anthropic` and behind the Anthropic slot of the Configuration screen for Tenants on the Platform Keys. Helm: the top-level `anthropicApiKey` value, which lands in the chart Secret and reaches the web and voice pods exactly like `groqApiKey`. An OAuth access token of the `ant` CLI (`sk-ant-oat…`) is also accepted and sent as a bearer; it expires within hours, so it suits a developer machine or a bench run, not a deployment. A voice session on Anthropic with no model configured runs `claude-haiku-5-5`. It is also the key a Tenant on the Platform Keys rides when it puts its **Planning chat** on Anthropic (Setup → Planning chat): the chat then runs `claude-sonnet-5-5` unless the Tenant picks another priced model (`claude-opus-5-5`, `claude-haiku-5-5`, …), with adaptive thinking at effort `medium` and a 16000-token reply cap. Voice requests are unaffected. Each exchange logs one `planchat: llm usage` line with `provider`, `model`, `llm_source` (`choice` / `voice` / `default`) and `key_source` (`chat` / `provider` / `platform`), which is where to look when a Tenant asks what answered. It also backs the **Butler's web search** ([ADR-0071](adr/0071-butler-web-search.md)) for Tenants on the Platform Keys, **whatever LLM their Voice Sessions speak with**: a deployment whose default LLM is Groq still needs this key set for its Butlers to search (without it the Tool is simply not offered). See `GLYPHOXA_WEB_SEARCH_BACKEND`. |

## See also

- [ADR-0041](adr/0041-operator-allowlist-access-policy.md) — operator allowlist, no trust-on-first-use, loud-fail/loopback posture (source of truth).
- [ADR-0039](adr/0039-mvp-ui-backend-single-operator-web-tier.md) — single-operator web tier; [ADR-0055](adr/0055-self-signup-admission-modes.md) — Admission Modes / self-signup; [ADR-0057](adr/0057-shared-voice-worker-pool-multi-tenant.md) — the voice-worker pool and claim plane.
- [ADR-0016](adr/0016-cookies-discord-only-oauth.md) — cookies + Discord-only OAuth.
- [ADR-0004](adr/0004-byok-provider-key-matrix.md) — BYOK provider key matrix.
- [ADR-0034](adr/0034-deployment-artifacts.md) — deployment artifacts (container/Helm).
- [ADR-0066](adr/0066-player-profiles-stand-ins-session-journal.md) — Player Profiles, Stand-ins (`/standin`) and the Session Journal.
- [deploy/k3s-proxmox.md](deploy/k3s-proxmox.md) — hosting Glyphoxa on a k3s cluster (Proxmox home lab, DynDNS + TLS); [deploy/saas-operations.md](deploy/saas-operations.md) — subscription Plans, platform keys, and the `glyphoxa billing` cost/revenue surface (ADR-0054).
- [docs/agents/live-npc-run.md](agents/live-npc-run.md) — the `voice`-mode live NPC run guide.
