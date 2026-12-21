# Audit Trail: one append-only row per state-changing request

On 2026-11-29 the operator asked of production: "was I the only one who
created stuff, and can I tell?" Production could only half answer it:

- **Who** existed was answerable (`users`, `campaign_guest`, `invitation`,
  `access_grant`, `sessions`), and so were a few creators (`invitation.created_by`,
  `planning_thread.created_by`, `access_grant.granted_by`, `campaign_guest.added_by`).
- **Who changed what** was not. Wiki entries, aspects, edges, maps, pins,
  Characters, Agents, provider settings and campaigns carry `created_at` /
  `updated_at` and nothing about the actor. A delete leaves nothing at all. A
  Voice Session does not record who started it.
- **Logs** could not fill the gap: there is no request log, no log line names
  an actor, and stdout is lost on every pod restart. The 2026-11-29 upgrade
  restarted the pod, so the previous day's guest activity was already gone.
- **Sign-ins** live only as long as their `sessions` row, which a logout
  deletes and the housekeeping pass purges a day after expiry.

Reconstructing the one guest's activity took diffing two nightly `pg_dump`s.
That doesn't scale past one guest, and it can't attribute a change made between
two dumps.

## What this decides

### One table, written by the entry points, not by each handler

`audit_event` gets one row per state-changing request, written where the actor
is already known:

| Source | Where | What is recorded |
|---|---|---|
| `web` | the Connect policy interceptor | every procedure that is not `NO_SIDE_EFFECTS`, success or failure, plus authenticated refusals (CSRF, guest gate) |
| `http` | the plain-mount guard | every non-GET/HEAD/OPTIONS mount (bundle import, uploads), with its HTTP status |
| `auth` | the OAuth callback | every sign-in by route (`login.platform_admin`, `login.campaign_join`, `login.guest_login`, `login.signup[_new_tenant]`, `login.access_grant[_new_tenant]`) and every refusal (`login.rejected` with the reason) |
| `discord` | the slash-command registry | every dispatched command: ok, error, or refused by the Gate |

Putting it in the policy layer means a new RPC is audited the day it ships, the
same way the guest gate (ADR-0065) covers it without a declaration. Handlers
stay unchanged.

**Reads are not recorded.** The trail answers "who changed this". Recording
every read RPC, SSE reconnect and image fetch would make it a traffic log ten
times the size, and that's a different tool.

**Anonymous refusals are not recorded.** Any scanner can produce them at will.
An *authenticated* refusal (a guest calling a GM-only procedure, a cross-site
POST riding a real session) is recorded, because that's what an audit is for.

### Identifiers, never payloads

A row records the procedure, outcome, actor (user id, Discord id, display name
snapshot), Tenant, Campaign (the guest Campaign, else the actor's Active
Campaign at the time), client address, user agent and duration. From the
request it copies only **identifier fields**: string fields named `id` / `*_id`
and repeated ones named `ids` / `*_ids`, top-level and one level deep, read
with protoreflect. Provider keys, invitation tokens, note text and new names
never reach the trail. To learn what an entry looked like before a change, join
the ids against a nightly dump.

### No foreign keys

Ids are copied, not referenced, so deleting a user, Tenant or Campaign leaves
the trail intact. That's the case someone most often asks about later.

### Recording never fails the request

The structured `audit` log line is emitted synchronously, and the table insert
is enqueued onto a bounded in-memory queue drained by a single writer goroutine
on a context detached from the request's cancellation (each insert and the
graceful-shutdown drain are bounded at 5 s). Rows are therefore durable **shortly
after**, not before, the response: a slow or stalled database does not delay
mutations, uploads, sign-ins or slash commands. When the queue is full (or
closed during shutdown), or when an insert fails, the event is logged at ERROR
(and queue drops are counted in `audit_events_dropped_total`) while the request
still succeeds; the structured `audit` log line remains the record of last
resort. Recorded values are stripped of NUL and other control characters, which
Postgres would refuse, so a caller cannot make their own row fail to insert.
Slash-command events share the same recorder and queue.

### Bounded retention

Rows carry IP addresses and user agents, so the web tier purges rows older than
`GLYPHOXA_AUDIT_RETENTION` (default **180 days**) at boot and then daily, on the
same cadence as expired sessions. The privacy policy (§2, §7) discloses the
trail and its retention under Art. 6(1)(f) GDPR.

## Consequences

- Every mutation enqueues one async INSERT (sub-millisecond on the home VM,
  off the response path) drained by a single writer goroutine; the busiest
  mutation paths are the GM editing the wiki, at human speed.
- The client address comes from the same `GLYPHOXA_TRUSTED_CLIENT_IP_HEADER`
  decision as the session row, so the two always agree.
- There is no UI yet. Platform Admins query it with SQL (see
  `docs/deploy/saas-operations.md` §8). An Admin-screen view is a follow-up.
- Voice-pipeline actions that no request triggers (an NPC's tool writing a
  wiki fact mid-session) are not in the trail: their actor is an Agent, and
  the Voice Session row and transcript already record them.

*Amended by ADR-0069 (2026-12-02, #685; decided here, lands with slice S2): "every authenticated refusal" is recorded only up to a per-actor budget (1 per minute, burst 10); rate-limit refusals are never recorded. A per-actor (and per-guest-set) daily mutation bucket of 5000 bounds the rows one actor can add per day.*

*Amended by ADR-0075 (2026-12-20, #692): for `web`/`http` rows, `campaign_id` records the resolved Campaign Scope. A request that named an explicit Campaign Scope and failed to resolve it records `NULL` (never falling back to the actor's durable Active Campaign via `COALESCE`), while keeping the attempted id in `targets`.*

*Amended 2026-12-20 (#750): panicking handlers record outcome `panic` (or `aborted` for `http.ErrAbortHandler`) via `defer` before re-raising unchanged; streaming procedures capture id-only targets from the first received request message.*

*Amended 2026-12-20 (#749): `audit.Recorder` moves DB inserts off the response path onto a bounded in-memory queue with a single writer goroutine and graceful shutdown drain (`writeTimeout`). Rows are durable shortly after, not before, the response; queue overflows are logged at ERROR and counted in `audit_events_dropped_total`, with the synchronous `audit` log line as the record of last resort. Slash commands share the same non-blocking path.*

*Amended 2026-12-21 (#751): read-only Audit Trail UI exposure for both **Platform Admins** (deployment-wide view on the Admin screen via `AdminService.ListAuditEvents`) and **Tenant GMs / Owners** (lightweight Tenant-scoped view on the Setup screen via `ProviderService.ListTenantAuditEvents`, strictly pinned to the caller's own Tenant for "who changed what and when"). **Campaign Guests remain denied** (enforced by the Guest Gate and handler defense-in-depth); cross-tenant access is never permitted. Under GDPR data minimization, both UI RPCs project a minimal wire `AuditEvent` (timestamp, actor display name, source, action/procedure, campaign, target IDs, and outcome — plus actor Discord ID and Tenant on the Admin view) and **strictly exclude IP addresses (`ip`), user agents (`ua`), and request payloads**, which remain SQL-only. There is **no CSV export**. Both RPCs are `NO_SIDE_EFFECTS` (never audited themselves), default to the last 30 days, and enforce a server-side page-size cap (default 50, max 100) with keyset pagination backed by `storage.ListAuditEvents`.*
