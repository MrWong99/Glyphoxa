# Campaign Scope on requests and in the URL

Every `CampaignService` and `SessionService` RPC used to act on whatever
Campaign was ambiently active for the caller (live Voice Session →
`/glyphoxa use` durable selection → newest). Updates by id failed safe with
`NotFound`, but creates did not: a second browser tab, a Discord `/glyphoxa use`,
or a Voice Session going live could silently redirect `CreateNode`, `CreateAgent`,
`CreateMap`, or `ApplyGeneratedKnowledge` into another Campaign. No React Query
key carried a campaign id, the `/t/:tenantSlug` URL prefix carried a placeholder
`default` slug, and the web tier accumulated compensations (deferred-switch
notices, `pendingSwitch` state, deny-list cache sweeps) to live with ambient
scope.

Issue #692 landed in four slices: S1 (`#765`) added the request field and
single resolver; S2 (`#771`) aligned session live semantics, byte mounts, and
audit attribution; S3 (`#777`) moved SPA routes under `/c/:campaignId`; S4
retired the dead ambient-switch compensations and records the decision here.

## What this decides

### 1. Explicit Campaign Scope on the wire and in the URL

- **Web routes carry the campaign id.** All campaign-scoped shell screens live
  under `/c/$campaignId/$screen[/$view]`. The `/t/$tenantSlug/...` tree remains
  as an entry/redirect tree (old `/t/default/...` links forward; `guest-<id>`
  redirects to `/c/<id>`).
- **Requests carry an optional `campaign_id`.** `CampaignService` and
  `SessionService` request messages accept an optional `campaign_id` field
  (following the ADR-0062 `ChatService` precedent). The policy interceptor
  extracts the scope once into the request context; `resolveActiveCampaign`
  validates it once against the session's Tenant, guest pin, and archive state.
  Handlers do not thread the id separately.
- **Byte mounts opt in with `?campaign=`.** Resolver-backed byte mounts carry
  `GuardedMount.CampaignScope` and accept `?campaign=`; mounts that never read a
  campaign (imports, SSE relay) leave it unset.
- **Ambient walk is fallback only.** When `campaign_id` is empty (legacy
  callers, Discord slash commands, unscoped entry reads), resolution still walks
  live Voice Session → durable selection → newest. The Tenant remains
  server-resolved and is never client-supplied.

### 2. Isolation, errors, and session semantics

- **Guest pin applies to explicit scopes.** A Campaign Guest naming another
  Campaign of the host Tenant receives `NotFound` before any store read
  (ADR-0065).
- **Archived scopes fail closed.** `errCampaignArchived` wraps
  `storage.ErrNotFound`, so callers that do not distinguish it degrade to
  not-found/idle/404; `campaignFor` and `StartSession` return
  `FailedPrecondition` (`campaign_archived`).
- **Session live semantics follow the scope.** `GetSession.active` is scoped to
  the requested Campaign; `GetSession.live_campaign_id` stays Tenant-wide so
  shell-wide live cues (`Campaigns`, `SidebarUser`, `CampaignSwitcher`,
  `CommandPalette`, logout confirmation) stay accurate.
- **Control calls guard against `BoundCampaign`.** `Stop`, `SetAgentMute`,
  `SetAllMute`, and `SetStandIn` refuse when a session is bound to a different
  Campaign than the request's scope, reading the claim-plane intent row in split
  mode (ADR-0057) so pending/claimed starts remain stoppable.

### 3. SPA transport, shell keying, and retired compensations

- **Campaign-scoped transport.** `CampaignScope` wraps the base Connect
  transport with `campaignTransport(base, campaignId)`, injecting `campaign_id`
  on unary calls (except target-id RPCs `SetActiveCampaign` and
  `SwitchWorkspace`) and tagging every query key with static key
  `campaign:<id>`. Two campaigns' cache entries never collide.
- **Shell keyed by campaign id.** `CampaignScope` renders
  `<Fragment key={campaignId}>`, remounting the shell subtree on route switches
  so no draft, selection, or open dialog crosses campaigns.
- **Switching is a navigation.** Choosing another campaign in the switcher writes
  `SetActiveCampaign` (updating the GM's default for Discord and web landing)
  and navigates straight to `/c/:campaignId`. A live Voice Session in another
  campaign no longer defers a web switch.
- **Retired compensations (Slice 4).** `pendingSwitch`,
  `usePendingCampaignSwitch`, `clearPendingCampaignSwitch`,
  `SwitchResult.deferred`, the `sessionLiveNotice` /
  `sessionCheckFailedNotice` switcher notes, and the `shell.switchDeferred`,
  `campaigns.next`, `campaigns.nextBadge`, `campaigns.nextCancelled`, and
  `campaigns.switcherLiveNext` messages are deleted.
- **`watchVoiceSessionEnd` stays, narrowed.** It remains mounted to refresh
  post-session state (transcripts, highlights, journals) on the `active`
  true→false edge, narrowed to the transport key (`campaign:<id>`) of the
  session that ended.

### 4. Audit attribution

- For `web`/`http` rows, `audit_event.campaign_id` records the resolved Campaign
  Scope. When a request named a Campaign Scope that failed to resolve,
  `NoCampaignFallback` prevents `COALESCE($9, actor.active_campaign_id)` from
  attributing the row to the actor's durable Active Campaign; the column stays
  `NULL` and the attempted id remains in `targets`.

## Relationship to other ADRs

- **Amends ADR-0039** — supersedes ambient-only Active Campaign resolution for
  the web tier (the Tenant stays server-resolved).
- **Amends ADR-0063** — replaces the ambient-switch and deferred-switch design
  with `/c/:campaignId` navigation and `CampaignScope` keying.
- **Amends ADR-0065** — retires the `guest-<id>` slug and extends the guest pin
  to explicit `campaign_id` / `?campaign=` scopes.
- **Amends ADR-0068** — records resolved Campaign Scope in `audit_event` and
  forbids falling back to `actor.active_campaign_id` on failed explicit scopes.
- **Unchanged** — ADR-0009 (Discord live-first then `/glyphoxa use`), ADR-0057
  (claim-plane intent row read by `BoundCampaign`), ADR-0062 (`ChatService`
  explicit `campaign_id` precedent).
