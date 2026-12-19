# Multi-replica voice fleet rollout (#492, ADR-0057)

Builds on the claim plane (#491, `2026-07-19-voice-claim-plane-rollout.md`). That
note made `-mode voice` a claim-plane Voice Instance; this one lets the chart run **more than
one** of them on the shared central token. The two mechanisms that make N replicas
safe are the Postgres claim plane (session assignment) and the presence-owner
election (interaction dispatch).

## Presence-owner election

Every gateway session on a shared central token receives the FULL event stream,
including duplicate `INTERACTION_CREATE` — Discord deduplicates nothing between
sessions on one token (ADR-0057 P5). So N Voice Instances would each try to handle
the same `/roll`. A singleton `presence_owner` claim row elects exactly ONE
Instance to register command listeners and dispatch interactions; every non-owner
Registry is `SetActive(false)` and drops the duplicate events it still receives.

- A `-mode voice` Voice Instance boots its Registry **inactive**; an `OwnerElector`
  runs beside the claim loop on the same `instanceID` and flips it active only
  while this Instance holds the `presence_owner` row.
- `-mode all` and the legacy standalone node are always their own single owner —
  their Registry defaults active, no election.

### Election knobs (env)

| Var | Default | Meaning |
|-----|---------|---------|
| `GLYPHOXA_PRESENCE_OWNER_INTERVAL` | `5s` | renew/acquire tick |
| `GLYPHOXA_PRESENCE_OWNER_EXPIRY` | `15s` | incumbent silence before its claim is stealable |

Interval sits well under expiry so a healthy owner never loses the row between
renewals; a dead owner's row is claimable by a challenger after one expiry, so
failover lands within roughly expiry + one interval (~20s worst case).

### Self-demotion when partitioned

An owner that can no longer reach Postgres self-demotes: once the MONOTONIC elapsed
since its last successful renew reaches `Expiry - Interval - opTimeout` (7s at
defaults), the elector calls `SetActive(false)` locally. The threshold sits BELOW
`Expiry` deliberately (#483): the demotion check runs only on ticks, so after the
elapsed crosses it up to one more `Interval` passes before the next tick and that
tick's failing acquire can burn its whole per-op timeout before the check runs — a
bare-`Expiry` threshold would therefore demote as late as
`Expiry + Interval + opTimeout`, several seconds INSIDE a challenger's ownership
(both dispatching the same `/roll`). With the padded threshold the local
deactivation always lands strictly before the DB steal horizon (`heartbeat_at +
Expiry`). It is judged on the process's own monotonic clock — never the DB
`heartbeat_at` or a wall clock. The acquire/renew call is bounded by a per-op DB
timeout of `min(Interval, 3s)` so a stuck connection cannot pin the loop and starve
the demotion check. The elector does NOT `Release` on demotion — the DB is
unreachable by assumption, so a local deactivation is all that is possible and the
row's own lease expiry hands ownership over. Re-promotion happens ONLY via the next
successful acquire in the normal loop.

**Interaction gap under partition.** Between an owner losing DB reachability and a
survivor claiming the expired lease, there is a window of up to roughly
`Expiry + Interval` (~20s at defaults) where the old owner has self-demoted (so it
dispatches nothing) but no new owner has been elected yet — interactions in that
window get no reply until the survivor promotes. This is the deliberate cost of
never running two owners at once (ADR-0057 (c) prefers a brief gap over a
double-dispatch); it is the same order as the failover window and does not affect
live voice (P6).

## Live slash controls at replicas > 1 (#483 → #503)

Interactions are dispatched by the elected presence OWNER, but a Tenant's live
session may be hosted by a DIFFERENT worker in the pool — and the live-control
state (the mute set, the say/replay outbound pump) lives in the hosting worker's
Manager, unreachable from the owner. So at `replicas > 1`:

- `/glyphoxa mute`, `/glyphoxa muteall` and `/say` work only when the presence
  owner happens to also host the session. When it does not, the handler consults
  the claim plane and replies honestly — "hosted by another worker; live controls
  aren't available from here yet" — instead of the false "No Voice Session is
  active." The cross-pod control plane that would make them work from any pod is
  tracked in **#503**.
- `/glyphoxa search` and `/glyphoxa recap` resolve the Active Campaign through
  the claim plane (pool-wide), so they work regardless of which worker hosts the
  session; a `voiced` recap degrades to public text when the Butler is not in the
  owner's own session (decision 6a).
- The web panel's mute/say already degrade with `CodeFailedPrecondition` in a
  split deployment (ADR-0057 consequence) — unchanged.

## Voice itself needs no election

A pod holding no voice connection for a guild simply receives and ignores that
guild's voice gateway events (ADR-0057 P6). The claim plane already guarantees one
Voice Instance per live session (one live intent per Tenant), so duplicate voice events on
the shared token are inert — only interaction dispatch needed the owner gate.

## Drain order (SIGTERM)

`stop claiming → Manager.Shutdown (Finish the live intent rows) → elector Release
(drop the presence_owner claim) → close the Discord clients`. The owner claim is
the LAST coordination write, so a survivor begins dispatching this instance's
interactions only after its sessions are wound down. Sessions are ENDED on drain,
never migrated (ADR-0006), so `voice.terminationGracePeriodSeconds` (default 300)
is sized to cover a DAVE/MLS wind-down before SIGKILL.

### Known windows (documented, accepted)

- **Heartbeat during drain — CLOSED by #505, hardened by the #509 review.** A
  draining worker now keeps heartbeating while it winds its sessions down: a
  drain-beat goroutine (every `GLYPHOXA_VOICE_HEARTBEAT_INTERVAL`, on detached
  bounded ctxs) covers the whole `Manager.Stop` window on the SIGTERM drain,
  the stop_requested wind-down, AND the mark-live-failure stop (the row still
  `claimed` there — the heartbeat fence accepts both states), so a clean
  wind-down within budget is never reaped `dead`, reconcile cannot race an
  in-flight CloseVoiceSession (the intent stays non-terminal until the close
  landed), and a true mark-live failure lands on the row as itself instead of
  as "worker heartbeat expired". Residual: a sustained DB outage spanning
  multiple missed beats past `GLYPHOXA_VOICE_HEARTBEAT_EXPIRY` still reaps
  mid-drain — the drain-beat goroutine then stops stamping (ADR-0006: never
  re-claim), the wind-down completes, the superseded finish is swallowed, and
  the history reads `dead`. Accepted: that now requires an outage, not merely a
  slow finalizer.
- **Wedged wind-down — bounded by the drain-beat cap (#509 review).** Drain
  beats cease after `GLYPHOXA_VOICE_DRAIN_BEAT_CAP` (default 10× heartbeat
  expiry, 300s): a run loop wedged past ctx cancel is the only unbounded step
  in `Manager.Stop`, and uncapped beats would keep its intent `live` forever —
  pinning the Tenant's voice plane, where pre-#505 the reaper freed it within
  30s. Past the cap the heartbeat goes stale and the reaper reclaims within one
  expiry; the wedged worker's eventual finish is fenced NotFound and swallowed.
  Note `voice.terminationGracePeriodSeconds` (300) bounds only the SIGTERM /
  pod-delete wind-down (the kubelet SIGKILLs at the deadline) — an in-place
  stop_requested wind-down on a healthy pod is bounded by this cap instead.
- **Reaped-but-alive overlap.** A worker that is merely SLOW (not dead) can be
  reaped: it learns of the supersede only on its next heartbeat (ErrNotFound) and
  then kills its local session — until that beat, its gateway/voice connection
  briefly coexists with whatever the Tenant restarted elsewhere. Bounded by one
  heartbeat interval + the wind-down; ADR-0006's "no takeover" already implies
  the old session is ENDED, never adopted, so the overlap is transient and
  side-effect-free (two gateway sessions on one token are permitted, P5/P6).

## IDENTIFY budget under fleet cold-start (#486)

No new code guards this — disgo serializes IDENTIFYs per client (`max_concurrency`
1, one per 5s per token), so two replicas booting on the shared token IDENTIFY a
handful of times total, nowhere near the 1000/24h/token budget. RESUME is free and
shows up in `glyphoxa_gateway_resume_total`, not identify. The fleet check below
scrapes `glyphoxa_gateway_identify_total` across the pods and fails on a blowout,
catching a serialization regression even without live traffic.

## Secret posture (ADR-0057 (d), resolved on #492)

Voice pods **mount** `GLYPHOXA_SECRET` (the `app-secret` key) — the "mounted
secret" arm of the knob ADR-0057 (d) left open, chosen over forwarding short-lived
credentials from the web tier. A Voice Instance in the pool holds BYOK Tenants' Discord
clients and must decrypt their bot tokens itself, so the voice role reads the
platform cipher; this deliberately widens the voice blast radius from ADR-0034's
old "does NOT read GLYPHOXA_SECRET" posture (which ADR-0057 already amends).

## Cross-pod consent poller

A tape-consent button (`/…grant`/`revoke`) is dispatched by the elected presence
OWNER, which publishes `TapeConsentChanged` on ITS OWN process bus. But in the fleet
the live tape may be running on a DIFFERENT pod (a claim-plane Voice Instance), whose bus
never sees that event — so the same-pod bus fast path alone would strand a cross-pod
grant/revoke. `wireTapeConsent` therefore also runs a poller goroutine on the cycle
ctx that re-reads the durable `tape_consent` rows every
`GLYPHOXA_TAPE_CONSENT_RECONCILE_INTERVAL` (default 5s), bounding cross-pod staleness
to one interval. The bus fast path stays (instant same-pod), `PublishToCampaign`
stays in the consent handler, and ADR-0051 holds because `ReconcileConsent`
authoritatively clears a revoked Speaker's ring. The poller dies with the cycle ctx.

## Stand-ins and the Session Journal in the fleet (#527, ADR-0066)

A Stand-in (an AI voice for an absent player's Character) is live state on the
worker that HOSTS the session, like the mute set. Three fleet facts follow.

- **Activation relays; withdrawal does not.** `/standin` and the web switch
  write a `voice_session_controls` row of kind `standin` when the handling pod
  is not the host (target = the Character id, the mute flag = wanted state, the
  result = the resulting active set). A worker image older than the kind fails
  such a row with "unknown control kind" rather than ignoring it, so during a
  rolling upgrade a Stand-in may be refused until the hosting worker is new. A
  withdrawal — the player or GM turning consent off, a rebind, a guest removal,
  a deleted Character — deletes the `voice_session_standin` row in the same
  transaction, and the hosting worker re-reads that table every 5 s while it has
  Stand-ins and drops any whose row is gone. Cross-pod staleness is bounded to
  that interval, the same shape as the consent poller above; a failed read keeps
  the Stand-in until the next successful one.
- **The web tier reads `voice_session_standin`.** It holds no live state, so the
  Session screen's switches, and `/say` / `/direct` autocompletion on the owner
  pod, come from that table. A worker clears its session's rows when the session
  loop exits. In the split shape the web learns that a Stand-in stepped back on
  its next session poll, without the reason; the channel notice carries it.
- **The notice needs a Discord client in the activating process.** Activation
  posts a public notice through the Tenant's standing client before the
  Stand-in goes live, and fails closed with `standin_notice_failed` when it
  cannot. A process that owns no Discord clients has no notifier at all, so
  every activation handled there is refused with that reason. In the split
  shape that is never the case in practice: a `web` replica relays to the
  hosting worker, which does own the client.
- **`journal.session` jobs run on the web/all tier only.** A voice worker
  enqueues one job per ended session; the handler is registered on the web/all
  job runner. A fleet with no healthy `web` (or `all`) replica writes no Session
  Journals and the rows queue up until one is back. The job makes one metered
  LLM call per Character whose player spoke (ADR-0054), and ends quietly when
  the Tenant's allowance is spent.

There is no environment variable for any of this.

## Planning Calls in the fleet (#800, ADR-0074)

On a split deployment a Planning Call is hosted by a claim-plane worker, like a
Voice Session. The web pod writes an offer, a worker claims it, starts the call
on its Manager and keeps the row up to date; the web pod reads the row for the
Planning view's call bar. A call is still not a Voice Session: it has no
`voice_sessions` row and nothing of it reaches the Transcript.

### The row

A call is a row of `voice_session_intents` with `kind = 'planning'` (migration
00071). It only moves forward:

| `status` | Written by | Means |
|---|---|---|
| `offered` | web pod | A start is waiting for a worker. It holds nothing: the Tenant's voice presence is still free. A worker claims an offer for 15 s; after 20 s it is marked `failed` with `code=worker_pending` |
| `claimed` | worker (the planning claim) | The call. The row is the Tenant's voice presence for as long as the call runs, in the same one-per-Tenant index a Voice Session Intent uses. `call_state` is `''` until the worker reports the call started, then `connecting`, `waiting` or `live`; `call_activity` is `idle`, `thinking` or `answering` |
| `done` | worker, or the web pod for an offer stopped before any claim | Over. `last_error` holds the end reason (`stopped`, `idle_no_audio: …`, `spend_cap_hard: …`) |
| `failed` | worker; the web pod for an offer it withdrew (nobody claimed it within the start's 20 s, or a Voice Session took the Tenant's presence first); any sweep for an offer its web pod left behind | A start that was refused or never claimed (`last_error` is `code=<fail code>: …` and `call_state` is `''`), or a call that ended by a fault (`failed: …`) |
| `dead` | any reaper | The hosting worker stopped beating. The web reports "the voice worker hosting the call stopped responding" |

A planning row is never `pending` or `live`. A CHECK constraint makes those two
statuses unrepresentable for it, and they are the only ones the Voice Session
claim of any release looks for, so no worker of any release can run a call as a
Voice Session. A worker of this release also refuses any claimed row whose kind
it does not run (`code=unknown_intent_kind`).

The plane adds three end reasons to the ones a call has in `all` Mode, all in
the `failed: …` shape:

- `failed: the voice worker hosting the call stopped responding`: the web pod
  reports it for a `claimed` row whose beat is older than the expiry and for a
  `dead` row. It is not stored; a reaper writes its own text into `last_error`.
- `failed: lost contact with the claim plane`: the worker ended the call itself
  because it could not beat (below).
- `failed: the call could not be reported started`: the call existed on the
  worker, the write that reports it started failed, and the worker stopped it
  again. The storage error is in the worker's log, not in the row.

**The sweep.** Every claim-plane worker expires the offers that are older than
20 s and still `offered` (on every tick), and deletes the planning rows that
settled more than 24 hours ago (on its first tick, then every ten minutes). It
does both whatever the Planning Call switch says: the switch decides whether a
worker claims and hosts calls, not whether it sweeps. The web pod does the same
for one Tenant at that Tenant's next call start, when it accepts starts. A
release with no claim-plane worker therefore keeps a Tenant's last rows until
that Tenant starts a call again, and where the plane is switched off on the web
pod as well (the chart does that when it finds no worker, below) until a worker
runs.

### What the hosting worker does

- **Claims calls after sessions.** In one tick the waiting Voice Sessions are
  claimed first. A call takes one slot of the worker
  (`GLYPHOXA_MAX_VOICE_SESSIONS`, chart `voice.maxVoiceSessions`, default 1), so
  at the default a worker that hosts a call claims nothing else until the call
  is over. A running call is never cut short for a session. Capacity today
  comes from `voice.replicas`: a cap above 1 is soak-gated (#493).
- **Beats the row every second**, with the call's state and activity. The
  interval is fixed and does not follow `GLYPHOXA_VOICE_HEARTBEAT_INTERVAL`. A
  stop from the web is read back on the same beat, so a stop takes about a
  second plus the wind-down.
- **Leaves when the row is gone.** A beat that matches no row (a reaper marked
  it `dead`, the thread or Campaign was deleted, the schema was migrated down)
  ends the call at once and writes nothing.
- **Leaves by itself when it cannot beat.** After two thirds of
  `GLYPHOXA_VOICE_HEARTBEAT_EXPIRY` without a beat that landed (20 s at the
  default), counted from when the last good beat was sent, or for a call that
  has not beaten yet from when its started-report was sent, the worker ends its
  call and tries to record `failed: lost contact with the claim plane`. A reaper
  acts only at the full expiry, so the Bot has left the channel before the
  Tenant's presence can go to someone else. The cost: a database outage of 20 s
  ends a running call. A Voice Session survives such an outage.
- **Finishes the row last.** When a call ends, by a stop, by itself (Idle
  Close, a spend cap, the allowance) or on SIGTERM, the worker first waits until
  its Manager has freed the slot and only then writes `done` or `failed`. While
  it waits the drain heartbeat keeps the row fresh, as for a session.
- **Never hands a claim back.** A start cut short by the worker's shutdown is
  marked `failed` with `code=manager_closed` and the Game Master starts again; a
  planning row has no status another worker could claim it from a second time.

On SIGTERM the drain order above is unchanged: the loop stops claiming, each
hosted call is ended and its row finished `done` / `stopped`, then the Manager
shuts down.

### What the Game Master sees when something is missing

| Situation | Answer |
|---|---|
| No worker can take the call (none running, only older ones, all at their cap) | The start fails after 20 s with `worker_pending` ("try again"): the web pod withdraws the offer and counts it as `expired` (below). A worker at its cap claims nothing, so a full fleet never answers `session_limit` the way `all` Mode does. A Voice Session start in those 20 s answers `planning_call_active` |
| The hosting worker is killed | From the heartbeat expiry on the bar shows the call as ended (worker lost). The row is marked `dead` by the next tick of any worker, or by the Tenant's next start or stop; with no worker running at all the Campaign cannot be archived or deleted until then |
| The worker dies during the start | The start fails with `worker_pending` after 20 s; the Tenant's presence is held for up to the expiry (30 s) |
| The start's 20 s run out while a worker is still admitting the call | `worker_pending`, and no call is ever reported for that row. The row stays `claimed` with `stop_requested` until the worker's admission returns (it is bounded at 10 s) and the worker settles the row: `done` / `stopped`, or `failed` with the refusal if its own admission refused the start. Until then a new call start answers `worker_pending` and a Voice Session start `planning_call_active` |
| A stop is not confirmed within 30 s | `stop_pending`. The flag stays set and the worker still stops |

### The switch

`GLYPHOXA_PLANNING_CALL_PLANE=off` stops **new** calls in the process that
reads it. A web pod refuses a start (`voice_unavailable`, and the Planning view
hides the call button once no call runs). A worker claims no offer and is given
no call runner; it keeps sweeping (above). The variable does not cut a running
call off from its controls: on a web pod with it off the bar stays, End works,
and the guards on the call's thread and Campaign keep working.

There are two ways to set it, and they do different things to what is running:

- **`web.extraEnv` only**: the web Deployment rolls and no worker restarts.
  Running calls and Voice Sessions go on, and no new call can be started. This
  is the way to stop new calls without touching the workers.
- **`voice.planningCalls: false`** sets it on both pods. The value has no
  web-only form: it changes the voice pod template, so the voice Deployment
  rolls, and the drain of each worker ends the calls **and the Voice Sessions**
  it hosts. Use it where a restart of the workers is acceptable.

The web pod and each claim-plane worker log the state they booted with, once,
at Info: `planning call plane` with `state=on` or `state=off`. Only the value
`off` switches the plane off. Any other value that is set (`false`, `0`,
`disabled`) leaves it on and is logged at Warn, so check the line after
setting the variable by hand.

The chart sets it by itself under `web.mode: web` when the release has no
claim-plane worker (`voice.enabled: false`, or `voice.guild` set, which makes
the voice pod the standalone node). Otherwise the web pod offers the button
whenever the switch is on. It cannot see whether a capable worker is running:
with none, a start costs the Game Master the 20 s above.

### Same cadence on both pods

`GLYPHOXA_VOICE_HEARTBEAT_EXPIRY` and `GLYPHOXA_VOICE_CLAIM_POLL` reach a pod
only through its `extraEnv`; the chart renders neither. Set them to the same
value on the web and the voice pods or leave both at the default.

- A web expiry below the workers' shows a healthy call as ended during a
  database hiccup (display only, the read writes nothing) and lets a start or
  stop reap a worker that is alive, as for sessions.
- A worker claim poll above 5 s leaves fewer than three looks at an offer in
  the 15 s it can be claimed in. A worker with the plane on warns at boot.
- For a Planning Call the claim poll matters on the workers only. The web pod
  reads a call's row every 500 ms while a start or a stop waits, whatever its
  `GLYPHOXA_VOICE_CLAIM_POLL` says; that variable sets the web pod's poll for a
  Voice Session start and stop.

### Mixed fleet and rollback

The migration is additive and an older build starts on it (it warns once that
the schema is ahead). While old and new binaries run side by side nothing an
older one does can turn a call into a Voice Session or leave a row holding the
Tenant's presence. It can still get in the way:

1. An older web pod or older presence owner **ends a running call** through
   `StopSession` or `/glyphoxa end`: to them the row is the Tenant's session.
2. It **refuses `StartSession` with the session wording** during a call, while
   its own Session screen shows idle.
3. A session start it writes **wins over a call that is still only offered**.
   The call's claim is then refused and the call start fails.
4. An older web pod **shows no call bar**, does not refuse typed chat into the
   call's thread, and lets that thread be deleted. The row goes with the thread
   and the hosting worker ends the call within about a second, with no ended
   status to read.
5. An older web pod can **archive the Campaign while the call is only
   offered**. No worker claims an offer of an archived Campaign, so the start
   fails with `worker_pending`.
6. An older web pod may **spend a Discord health probe** on the Tenant's Bot
   token during a call.
7. An older web pod answers **an internal error** where a worker refused a
   session start with `code=planning_call_active`, a code it cannot decode.

An older voice worker never claims an offer. If only older workers run, every
call start ends in `worker_pending` and nothing is joined. An older worker's
reaper does mark a `claimed` call `dead` once its heartbeat is stale, which is
correct: the host is dead or has already left.

**Rolling back.** Roll the binaries back first and leave the schema alone. A
graceful rollback drains: each new worker ends its calls and finishes their rows
before it exits. Rows left behind are harmless to the older release: an
`offered` row holds nothing and no older statement sees it, and a `claimed` row
of a killed worker is reaped by any worker tick or by the Tenant's next start
or stop.

**Never run `migrate down` past 00071 while a process of this release is up.**
The Down step locks the table, deletes the planning rows and drops the columns
that most claim-plane statements of this release name. For a web pod or a worker of
this release that is still running, the whole claim plane is then broken until
it is replaced, Voice Sessions included, not only Planning Calls:

- no Voice Session can be started, claimed or stopped, and no Planning Call
  started, read or stopped: each of those statements fails;
- a worker that hosts a call ends it on its next beat and writes nothing;
- a running Voice Session keeps beating, but it cannot be stopped from the web
  and its finish fails, so its row is reaped `dead` after the expiry instead of
  closing `done`.

All Mode writes no intent rows, so there the Down only drops empty columns.

**The Up step can fail once.** Migration 00071 sets `lock_timeout = 5s` so it
never queues the heartbeats behind itself. If something holds the table for
longer (the backup CronJob's `pg_dump`), the migration fails and is run again:
in all Mode the pod restarts, on a split deployment the migrate hook is retried.

### Metric and log lines

`glyphoxa_planning_call_intents_total{outcome}` counts what became of the
Planning Call offers. Every outcome but `expired` is counted on the voice pod
that handled the offer; `expired` is counted on whichever pod settled the
offer, which is usually the web pod:

| `outcome` | Means |
|---|---|
| `started` | A call was started and reported |
| `refused` | The worker did not start it: a typed refusal (the allowance, the Platform Spend Ceiling, Discord not configured, the Bot token), an admission read that took longer than 10 s, or its own shutdown |
| `aborted` | The call started but could not be reported started (the start was given up or stopped meanwhile, or the write failed) and was stopped again |
| `stopped` | Ended by a stop, or by the worker shutting down |
| `ended` | Ended by itself for a policy reason (Idle Close, a spend cap, the allowance) |
| `failed` | Ended by a fault |
| `superseded` | The row was no longer the worker's; it ended the call and wrote nothing |
| `fenced` | The worker could not beat for two thirds of the expiry and ended the call itself |
| `expired` | An offer nobody claimed. Counted at most once per offer, by the side that settled it: the **web pod** when the start's 20 s ran out and its withdrawal of the offer applied, which is the usual case and is the start the Game Master saw fail with `worker_pending`; or, for an offer older than 20 s that its web pod never withdrew, the sweep that settles it: a **voice pod**'s, or the **web pod**'s at that Tenant's next start. Rising: no capable worker, or all at their cap |

A call that ran counts twice, once as `started` and once under how it ended.
For the capacity signal, sum `expired` over the web and the voice pods. A start
whose request went away or whose status read failed is withdrawn too, but is
not counted as `expired`.

The worker's log lines all start with `claim loop:`. At Info: `planning call
started` (with `intent`, `planning_call`, `tenant`, `campaign`, `thread`,
`open_to_all`, `instance`), `planning call stopped on request`, `planning call
ended by itself` (with `reason`), `planning call offers expired unclaimed` and
`settled planning rows purged` (with `count`). At Warn: `planning call not
started` (with the refusal), `planning heartbeat superseded, stopping the local
call`. At Error: `lost contact with the claim plane, stopping the call`. The
boot line `planning call plane` (`state=on` or `state=off`, see the switch
above) is logged by the web pod and by each worker.

### Checking it

The unit tests run the worker against fakes and the integration tests run both
sides against Postgres without Discord. Production runs all Mode and exercises
none of this, so a release that touches it is checked by hand on a local split
k3d deployment: the checklist is in [voice-tests.md](voice-tests.md), "Planning
Call on a split deployment".

## One-time upgrade transition

The FIRST `helm upgrade` from a pre-#492 chart to this one has a brief transition
window: the old voice pod runs the always-active Registry (no elector), and during
the `RollingUpdate` a new elector pod comes up and wins the `presence_owner` row —
for the surge overlap BOTH the old always-active pod and the new elected owner
dispatch interactions, a short duplicate-reply window. It self-heals the moment the
old pod terminates (its always-active Registry goes with it). Mitigation if a
duplicate reply during the upgrade is unacceptable: scale voice to 1
(`--set voice.replicas=1`) for that first upgrade so there is no surge overlap, then
scale back up. Subsequent upgrades are elector-to-elector and have no such window
(only the one owner ever dispatches).

## Helm

`voice.replicas` (default 1) is now a real tunable; `voice.pdb.minAvailable`
(default 1) arms a PodDisruptionBudget **only** when replicas > 1 (a single-replica
install has no availability to protect and a minAvailable-1 PDB over one pod would
block node drains). The Deployment uses `RollingUpdate{maxSurge:1,maxUnavailable:0}`
— the claim plane and per-Tenant guard make a brief pod overlap safe, replacing the
old single-channel `Recreate`.

`voice.maxVoiceSessions` (default 1) is the voice pod's
`GLYPHOXA_MAX_VOICE_SESSIONS`, rendered only above 1; a Planning Call takes one
slot. `voice.planningCalls` (default true) is the Planning Call switch described
above.

## Manual fleet check

`scripts/k3d-fleet-check.sh` — NOT in CI (needs a live Discord token and a human to
type `/roll`). It installs the chart at `voice.replicas=2` and checks: both
replicas Available; `/roll` handled exactly once (human observation + per-pod log
cross-check); owner-pod kill → survivor elected within ~20s; IDENTIFY counters sane
under cold-start. Env conventions mirror `scripts/e2e-deploy-smoke.sh`
(`RELEASE`/`NAMESPACE`/`IMAGE_*`/`TIMEOUT`); see the script header for the full
recipe.
