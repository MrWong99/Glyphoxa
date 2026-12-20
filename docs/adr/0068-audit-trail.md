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

The write runs once the handler has returned, but before its response is
sent (a Connect interceptor's return gates the send), on a context detached
from the request's cancellation and bounded at 5 s. A mutation therefore pays
one INSERT round trip; a stalled database delays it by at most the bound. A
failed write is logged at ERROR and the request still succeeds. Recorded values
are stripped of NUL and other control characters, which Postgres would
refuse, so a caller cannot make their own row fail to insert. Every event is also logged as one structured
`audit` line, so it survives a database outage for as long as the logs do.
Slash-command events are written off the disgo event goroutine.

### Bounded retention

Rows carry IP addresses and user agents, so the web tier purges rows older than
`GLYPHOXA_AUDIT_RETENTION` (default **180 days**) at boot and then daily, on the
same cadence as expired sessions. The privacy policy (§2, §7) discloses the
trail and its retention under Art. 6(1)(f) GDPR.

## Consequences

- Every mutation now costs one extra INSERT (sub-millisecond on the home VM);
  the busiest mutation paths are the GM editing the wiki, at human speed.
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
