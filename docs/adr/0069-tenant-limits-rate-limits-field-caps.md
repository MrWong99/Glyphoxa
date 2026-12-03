# Tenant limits, request rate limits and field caps

Open Admission Mode (ADR-0055) lets any Discord User found a Tenant. Before
the flip (#522) nothing in the product bounded what one signed-in actor can
make the deployment store, buffer or spend:

- **No request field has a length cap.** A Node body, an Agent persona or a
  planning message is as long as the 1 MiB read limit (48 MiB on
  CampaignService) allows. A Campaign Bundle import has no cap on text or
  History at all (`bundle/codec.go`, `import.go`).
- **No request rate limit exists.** `golang.org/x/time/rate` is imported
  nowhere. Every authenticated refusal writes one Audit Trail row (ADR-0068),
  kept 180 days (#737).
- **A Plan's limits bag is never read** (ADR-0054 declared it, nothing
  consumed it). A Tenant can create any number of Nodes, Maps, edges, guests,
  and store any number of blob bytes.
- **The monthly allowance check races.** Concurrent off-session paid calls
  each pass the check before any of them flushes (ADR-0054 #658 decision 3).
  Nothing bounds Platform Key spend across Tenants.
- **Signup has no bound.** One person with many Discord accounts can found
  Tenants, each with a fresh platform trial.
- **CampaignService buffers 48 MiB for every procedure**, not just the three
  uploads, because the handler is built once with the upload read limit, and
  connect-go buffers and gzip-inflates before any interceptor runs.

This ADR records one design for all of it (#685). It is implemented in slices
(S1 Field Caps … S5 Signup Throttle, S6 operator docs); each slice's section
below is the contract that slice implements.

## What this decides

### Field Caps: declared in the proto, enforced once at the edge (S1)

Every string, bytes, repeated and map field of every request message of the
seven Connect services carries a **Field Cap** as a proto field option:

```proto
message FieldLimit { uint32 max_len = 1; uint32 max_items = 2; }
extend google.protobuf.FieldOptions { FieldLimit limit = 50685; }
```

- `string` → `max_len` counts **runes**; `bytes` → `max_len` counts bytes;
  repeated and map → `max_items` counts entries, and `max_len` applies to each
  string element. Message-typed fields are walked recursively, and an error
  names the dotted path (`aspects[3].value`).
- One reflection interceptor (`internal/fieldcap`) validates every unary
  request and every message a client stream receives. It sits inside the
  policy interceptor, so a refusal is audited like any other handler error
  (`invalid_argument`). The error is `InvalidArgument` with the metadata
  `Glyphoxa-Error-Reason: field_too_long | too_many_items` and
  `Glyphoxa-Error-Field: <path>`. The surfaces in front of a paid AI call
  (`apiErrorMessage`) key a translated sentence on the reason; every other
  surface shows the server's English message as is, which names the field
  and the cap.
- **Every request field must be annotated**, and a test walking all seven
  services' input messages fails CI for any field without a cap or with a cap
  above the global bounds (100 000 runes, 32 MiB). A field a future change
  adds without a cap is refused by that test, not discovered in production.
  At runtime an unannotated field still fails closed with tight defaults
  (string 256 runes, bytes 0, 64 entries).
- **An edge cap is never below a handler's own cap.** Existing handler caps
  and their tailored messages stay; the edge cap is the outer bound that
  holds for every procedure, including ones that never had a check. A test
  pairs each edge cap with the handler constant it fronts.
- **Imports read the same numbers.** `fieldcap.MustCap(fieldName)` returns a
  field's declared cap from the descriptors; the bundle and Foundry imports
  validate every text field through it (S3). There is no second Go table of
  lengths, because two numbers for one field drift.
- Node name is 200 runes everywhere: the RPC, the bundle and the Foundry
  converter (`internal/foundry/text.go`). Node body is 100 000 runes, the
  Foundry converter's existing bound.
- Identifier fields (`id`, `*_id`, and each element of `*_ids`) are 64. A
  UUID is 36; a Discord snowflake at most 20.

Rejected: **protovalidate.** It brings `cel-go` into a static `FROM scratch`
binary for what is a length table. Rejected: **per-handler checks** as the
only line. Seven services, about 130 procedures; the first new field without a
check is the hole.

### Rate Limits: in `auth.Policy.Evaluate`, one bucket set (S2)

Rate limiting lives inside `Policy.Evaluate`, beside the session, CSRF and
guest checks, so a new procedure is limited the day it ships (the #446
no-drift rule). Buckets are in-process `x/time/rate` token buckets.

Each procedure has a **Rate Limit Class**: `read`, `write`, `search`, `paid`,
`heavy`, `import`. A table lists every procedure that is not
`NO_SIDE_EFFECTS`; an unlisted mutation is treated as `paid` (tightest), an
unlisted `NO_SIDE_EFFECTS` procedure as `read`.

| Bucket | Key | Defaults (per minute / burst) |
|---|---|---|
| actor | user id, by class | read 600/300, write 60/120, search 60/30, paid 10/5, heavy 6/6, import 0.1/3 (6 per hour) |
| actor daily | user id | 5000 mutations per day |
| guests | host Tenant id, by class: **all** Campaign Guests of one Tenant share it | read 1200/400, write 60/120, search 60/30, paid 10/5, heavy 6/6 |
| guests daily | host Tenant id | 5000 mutations per day |
| ip | client address (IPv4 /32, IPv6 /64) | 1200/600, before the body is read, on every mount |
| auth | client address, OAuth mounts | 20/10; the callback also 120/60 process-wide |
| deny | user id | 1/10 audited denials |
| slash | Discord user | 20/10 slash commands |

- **The actor-daily bucket exists for the Audit Trail.** Every successful
  mutation writes an `audit_event` row kept 180 days; at the 60/min write
  rate one hostile actor adds ~26 MB a day. 5000 a day bounds that without
  lowering the per-minute rate legitimate bursty prep needs.
- **No operator-Tenant bucket.** A Tenant has exactly one operator
  (`storage/signup.go`), so a Tenant bucket for operators is the actor bucket
  again: dead configuration.
- **Guests share one bucket per host Tenant**, so inviting many guests does
  not multiply what a Tenant can make the deployment do.
- **The client address key** is the socket peer when the peer is public (a
  forged `X-Forwarded-For` on an exposed pod is ignored) and the forwarded
  address only when the peer is private or loopback (the trusted ingress /
  Cloudflare Tunnel shape). An in-cluster caller with no forwarded public
  address skips the per-IP bucket. `clientIPFrom`, which feeds the Audit
  Trail and session rows, is unchanged.
- **One key map per scope**, so an IP flood cannot evict actor buckets. At
  50 000 keys a scope stops adding keys and new keys share one overflow
  bucket: no eviction, because eviction resets other callers' buckets and is
  itself a lever.
- A refusal is `ResourceExhausted` with `Glyphoxa-Error-Reason: rate_limited`
  and `Retry-After`. **Rate-limit refusals are never audited**; other
  authenticated denials are audited up to the per-actor `deny` budget
  (#737 item 1).
- `GLYPHOXA_RATE_LIMIT=off` disables it (forced off in dev mode);
  `GLYPHOXA_RATE_LIMIT_SCALE` multiplies every rate.

Rejected: **Postgres counters.** One web pod, and a database write per
request to count requests.

### Memory bounds (S2b)

- **CampaignService is built twice and routed by path**: the upload read limit
  (48 MiB) applies only to `CreateMap`, `ReplaceMapImage` and
  `SetNodePortrait`; every other CampaignService procedure reads at most
  2 MiB, every other service 1 MiB. A wire-level byte limit alone was
  rejected: gzip inflates past it under a 48 MiB read limit. The 2 MiB is
  sized by a test that fills every request to its Field Caps in six-byte JSON
  escapes: the largest non-upload CampaignService request is ~1.49 MiB
  (`ApplyGeneratedKnowledge`), the largest on any other service ~26 KB.
- **Uploads hold a Gate**: 2 in flight per actor, 4 per process, acquired after
  the session check and the actor bucket, before the body (worst case
  4 × 48 MiB buffered). Refusal `uploads_busy`.
- **SSE streams**: 8 concurrent per actor on the session events mount.

### Plan Limits: the limits bag is read (S3)

A **Plan Limit** is a per-Tenant maximum read from the Plan's limits bag
(ADR-0054). Thirteen keys are known; `0` means unlimited; an absent key takes
the default; unknown keys are still ignored, and the catalog rejects a
negative or fractional known key.

| Key | Beta default | Counted |
|---|---|---|
| `max_campaigns` | 5 | campaigns |
| `max_agents` | 40 | agents |
| `max_nodes` | 3000 | Knowledge Graph Nodes |
| `max_maps` | 40 | maps |
| `max_edges` | 20000 | edges (= the Foundry converter's bound) |
| `max_pins` | 2000 | pins |
| `max_boards` | 200 | boards |
| `max_planning_threads` | 200 | Planning Threads |
| `max_characters` | 100 | Characters |
| `max_guests` | 25 | Campaign Guests; live campaign invitations are compared separately |
| `max_blob_bytes` | 256 MiB | `SUM(blob.size)` |
| `max_text_bytes` | 32 MiB | authored text, below |
| `max_history_bytes` | 64 MiB | imported History, below |

- **Authored text** = `octet_length` of every Node body and Aspect value, plus
  every planning message + 256 bytes. Checked on every authoring write and on
  import.
- **History** = every Transcript Line's text + 256 bytes, plus every Chunk's
  content + 4096 bytes (vector, tsvector and row), plus 256 bytes per Node
  Appearance and every Journal Entry's text + 256 bytes, so every row an import
  writes is weighed. Checked on import only: a
  long-playing Tenant does not lose wiki writes because of real speech, and
  summing Lines on every Node write is the expensive part. The 4096 weight
  bounds Chunk rows, vectors and embedding work with one number.
- **Exact at the edge.** A per-Tenant in-process keyed lock wraps check +
  handler for unary procedures that check a Plan Limit, so concurrent creates
  cannot each pass the check. A procedure that counts only `max_blob_bytes`
  (uploads, image renders) is checked for headroom without the lock: `Put` is
  exact by itself, and a render would hold the Tenant's writes across a
  provider call. Rejected: check-then-insert, whose overshoot
  under a text budget is write burst × request size, more than the cap.
  Rejected: enforcement inside every storage Create, which has many
  transaction shapes.
- **Blob bytes are exact inside `blob.Postgres.Put`** (one transaction, tenant
  row lock, sum, upsert), wired in both the web and the voice-worker process.
  The operator CLI paths (seed, export) stay unlimited.
- **Imports** validate every text field against the Field Caps, cap History
  structure, and check the Plan Limits for the whole bundle before writing.
  The refusal names the limit ("this import needs N; your plan allows M").
- **Guests at redemption.** Redemption runs in the OAuth callback, not through
  the interceptor, so the redeem transaction counts the Tenant's guests itself.
- A refusal is `ResourceExhausted`, `Glyphoxa-Error-Reason:
  plan_limit_reached`, `Glyphoxa-Limit: <key>`. A read error fails closed.

**Which Tenants are limited.** In `open` Admission Mode a Tenant with an
active Plan gets its Plan's limits; a Tenant **without** one gets the beta
defaults, not unlimited, because `billing cancel` ends a subscription and
would otherwise un-limit the Tenant. That includes Platform Admin Tenants: bind
them to a Plan with zeroed limits before the flip. In `allowlist` mode a
grant-founded Tenant has no Plan and therefore no Plan Limits, no allowance
gate and no Platform Spend Ceiling: those Tenants are vetted by a Platform
Admin (ADR-0065). Field Caps, Rate Limits and the read limits apply in every
mode.

### Allowance: reserve-then-settle, busy is not exhausted (S4)

`billing.OffSession.Begin` registers the call **before** reading the
allowance, so concurrent callers see each other, and admits or refuses it
**after** the read under one lock, so admissions are serialised. Only
admitted calls count: each open one at `max(0.05 USD, its running estimate)`
against the allowance, and against the slots below; an attempt still reading
the allowance (maybe about to be refused) holds neither. Then:

- **At most 3 paid calls in flight per Tenant that a plan allowance or the
  Platform Spend Ceiling binds** (BYOK Tenants and `allowlist` mode: no cap),
  of which Campaign Guests together hold at most 1, so the GM always keeps 2.
  Over → the separate,
  retryable sentinel `billing.ErrPaidCallsBusy` (`paid_calls_busy`,
  `Retry-After`). It does **not** wrap `ErrAllowanceExhausted`: a busy refusal
  is not a spent budget, and a job must retry it, not skip.
- **Background jobs** are marked once at job registration
  (`billing.Background(ctx)`); they are exempt from the slot count (the job
  runner already bounds their concurrency) and still reserve. Guests are
  marked in the rpc layer (`billing.AsGuest(ctx)`); billing never imports auth.
  Rejected: a new `Begin` parameter, which changes eight call sites and five
  consumer interfaces.
- Reservations older than 10 minutes are pruned; `Close` flushes the ledger
  first, then unregisters.

### Platform Spend Ceiling (S4)

A **Platform Spend Ceiling** bounds the deployment's monthly Platform Key spend
across all Tenants: `GLYPHOXA_PLATFORM_SPEND_CEILING_USD`, default 50 in
`open` mode, explicit 0 turns it off (with a WARN). It is part of
`spend.PlanAllowance`, so both decision points (session Start and every
off-session call) inherit it. It binds a Tenant whose Plan carries an included
allowance or uses Platform Keys; BYOK is never bound. The month sum counts a
Usage Ledger row only when its **day lies inside one of the Tenant's
platform subscriptions** (UTC days, both ends inclusive), so a trial's spend
stays counted after the Tenant moves to BYOK while its own-key days before
joining or after leaving are not; the ledger carries no key source, so the
switch day itself counts whole (the one over-count, on the safe side). The
sum is cached 10 s in one shared instance. A
read error fails closed. The refusal travels wrapped with
`ErrAllowanceExhausted` (jobs skip quietly as for an exhausted allowance) and
is reported as `platform_budget_exhausted`; in split mode the session start
carries one pre-wrapped value through the start-failure code table.
"The ledger never gates" still stands: the ceiling is the gate, reading it.

A live session's hard cap remains a Start-time snapshot: off-session spend
during a live session is not deducted from it (ADR-0046, unchanged).

### Signup Throttle (S5)

A **Signup Throttle** bounds Tenant foundings in `open` mode, inside the
signup transaction under one advisory lock:

- `GLYPHOXA_MAX_TENANTS` (150): total Tenants.
- `GLYPHOXA_SIGNUPS_PER_DAY` (25): foundings in 24 h.
- `GLYPHOXA_YOUNG_SIGNUPS_PER_DAY` (5): foundings by **Young Accounts** in 24 h,
  checked first, so throwaway accounts exhaust their own small budget and
  cannot close signup for aged accounts.
- `GLYPHOXA_TRIAL_GRANTS_PER_DAY` (10) and `GLYPHOXA_TRIAL_MIN_ACCOUNT_AGE`
  (720h): a **Young Account** (a Discord account younger than the floor, read
  from its snowflake, or of unknown age) and every signup past the daily
  **Trial Grant** budget is bound to `GLYPHOXA_SIGNUP_FALLBACK_PLAN_SLUG`, a
  BYOK Plan, instead of being refused. BYOK costs the deployment nothing.
- A returning user is never affected. `0` disables a numeric guard.

**The throttle is a lockout lever, and that is stated, not hidden.** Anyone
who can make Discord accounts can fill the day's young budget, or eventually
`MAX_TENANTS`. The operator lifts a pause by raising the env value; a refusal
is logged at ERROR (prod has no metrics storage, the log line is the alert),
counted, audited as `login.rejected` (`denied_signups_paused`), and
`glyphoxa billing signups` prints today's counts against the caps. No Tenant
deletion command is built: no deletion path exists, blob and highlight
foreign keys to `tenant` do not cascade, and erasure is its own design
(follow-up issue). Rejected: refusing Young Accounts outright; a per-IP trial
rule (households share an address); requesting the Discord email scope (new
personal data).

### All of this is in-process, and depends on one web pod

Buckets, the keyed Tenant lock, the Gates and the off-session reservations live
in the web process. They are exact because the web tier is one pod
(`deploy/charts/glyphoxa/templates/web-deployment.yaml`, ADR-0039), and they
**reset on every pod restart, which is every release**. A burst right after a
deploy gets fresh buckets; that is accepted. A multi-replica web tier must
move the buckets and the Tenant lock to a shared store (Postgres advisory
locks, Redis) before it scales out; the reservations would need the ledger to
carry open calls.

## Considered and rejected

Listed in each section above. Two cross-cutting ones:

- **One combined text-and-History byte budget.** A long-playing Tenant would
  lose wiki writes because of real speech.
- **A History row-count key.** The Chunk weight bounds rows, vectors and
  embedding work with one number.

## Worst case per hostile Tenant

~0.4 GiB: 256 MiB blobs + 32 MiB authored text + 64 MiB History + ~45 MiB of
rows. 150 Tenants ≈ 59 GiB; 25 foundings a day ≈ 10 GiB a day at most. If the
VM has under ~80 GiB free for Postgres and backups, halve `max_blob_bytes`.

## Relationship to other ADRs

- **ADR-0054** (Plans, Usage Ledger): the limits bag gets a reader and 13
  known keys; #658 decision (3) is superseded by reserve-then-settle; the
  Platform Spend Ceiling joins the gate. Amended.
- **ADR-0055** (Admission Modes): open mode no longer admits every Discord User
  unconditionally; the default Plan bind may bind the BYOK fallback; a
  Plan-less Tenant in open mode gets the beta limits. Amended.
- **ADR-0068** (Audit Trail): "every authenticated refusal" becomes "up to a
  per-actor budget"; rate-limit refusals are not recorded; the daily mutation
  bucket bounds rows per actor. Amended.
- **ADR-0048** (blob seam): the `max_blob_bytes` Plan Limit inside `Put`. Amended.
- **ADR-0053 / ADR-0067** (bundle, Foundry import): imports apply the Field
  Caps, History structural caps and Plan Limits before writing (S3). Amended.
- **ADR-0065** (web-managed access): guests share one rate bucket per host
  Tenant; `max_guests` is enforced at redemption. **Flagged:** in `allowlist`
  mode a grant-founded Tenant on Platform Keys has no Plan, so no Plan Limits,
  no allowance gate and no ceiling. Safe only while allowlist admits vetted
  people; it needs its own amendment if that ever changes (SaaS-first).
- **ADR-0039** (single web pod): everything in-process above depends on it.
- **ADR-0046** (hard cap): unchanged, see the ceiling section.
- **ADR-0011** (Chunks, embeddings): the embed worker drains oldest-first
  across Tenants, so one Tenant's imported Chunks delay others. Bounded here
  by `max_history_bytes` and the `import` class; fairness is a follow-up.
