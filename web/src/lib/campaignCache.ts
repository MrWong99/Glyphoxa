import type { DescMethodUnary } from "@bufbuild/protobuf";
import type { QueryClient, QueryKey } from "@tanstack/react-query";

import {
  AuthService,
  CampaignService,
  ProviderService,
  SessionService,
  VoiceService,
  type GetSessionResponse,
} from "@gen/glyphoxa/management/v1/management_pb";

// The Active-Campaign cache-invalidation sweep (#267) — the heart of the campaign
// switch. Nearly every read RPC is scoped to the operator's Active Campaign
// SERVER-SIDE (ADR-0039): the request messages are empty or carry only a
// sub-selector (agent id, node id, search string), never the campaign id, so the
// server resolves the campaign per call. When SetActiveCampaign changes that
// selection the cached results silently go stale — nothing in the request key
// changed, so React Query can't know — and this sweep marks them for refetch so
// every campaign-scoped screen follows the new selection without a reload.
//
// The sweep is a DENY-list predicate, not an allow-list: it invalidates every
// cached connect-query read EXCEPT the ones enumerated below as campaign-
// INVARIANT. That makes it fail SAFE — a future campaign-scoped read a screen
// adds without touching this file gets one harmless extra refetch on switch,
// instead of silently serving the previous campaign's data (the worst failure
// mode for a GM mid-prep).
//
// Campaign-invariant reads (identical across campaigns, so a switch must NOT
// refetch them): the operator's own campaign set — only the create flow changes
// it — plus the Tenant-scoped BYOK/provider config, the vendor catalogs, and the
// signed-in operator identity.
const CAMPAIGN_INVARIANT_READS: DescMethodUnary[] = [
  AuthService.method.getCurrentUser,
  CampaignService.method.listCampaigns,
  ProviderService.method.listProviderConfigs,
  ProviderService.method.getSpendCaps,
  VoiceService.method.getProviderHealth,
  VoiceService.method.listModels,
  VoiceService.method.listVoices,
  // The Session screen's voice-channel picker source: the linked guild's
  // channels + the Default Voice Channel are Tenant-scoped (deployment config),
  // identical across campaigns.
  SessionService.method.listSessionVoiceChannels,
];

// methodId renders a method descriptor as the "<service typeName>/<MethodName>"
// pair a connect-query key carries as {serviceName, methodName}.
function methodId(m: DescMethodUnary): string {
  return `${m.parent.typeName}/${m.name}`;
}

const INVARIANT_IDS = new Set(CAMPAIGN_INVARIANT_READS.map(methodId));

// keyMethodId extracts the same "<serviceName>/<MethodName>" pair from a cached
// connect-query key: ["connect-query", {serviceName, methodName, ...}]. Returns
// null for anything that isn't a connect-query method key.
function keyMethodId(queryKey: QueryKey): string | null {
  if (queryKey[0] !== "connect-query") return null;
  const meta = queryKey[1] as { serviceName?: string; methodName?: string } | undefined;
  if (!meta?.serviceName || !meta.methodName) return null;
  return `${meta.serviceName}/${meta.methodName}`;
}

// keyTransport extracts the static transport key (e.g. "campaign:<id>" set by
// campaignTransport.ts) from a connect-query key, if present.
function keyTransport(queryKey: QueryKey): string | undefined {
  if (queryKey[0] !== "connect-query") return undefined;
  return (queryKey[1] as { transport?: string } | undefined)?.transport;
}

// invalidateActiveCampaignScopedQueries marks every Active-Campaign-scoped read
// stale (and refetches the active ones). When `transport` is given (e.g.
// "campaign:<id>" from a scoped getSession entry), only queries backed by that
// transport key are invalidated; when omitted, every non-invariant connect-query
// entry is invalidated (entry screens, default-campaign updates, tests).
// Returns the aggregate promise so a caller — or a test — can await the
// refetch settling.
export function invalidateActiveCampaignScopedQueries(
  queryClient: QueryClient,
  transport?: string,
): Promise<void> {
  return queryClient.invalidateQueries({
    predicate: (query) => {
      const id = keyMethodId(query.queryKey);
      if (id === null || INVARIANT_IDS.has(id)) return false;
      return transport === undefined || keyTransport(query.queryKey) === transport;
    },
  });
}

// resetActiveCampaignScopedQueries is the sweep for the case where the Active
// Campaign has GONE (archived or deleted): the same reads, but RESET — dropped
// back to "no data yet" and refetched — instead of marked stale.
//
// The difference shows when nothing takes the campaign's place. A refetch that
// fails keeps the last successful data on the cache entry (TanStack Query never
// discards data on an error), so after the last campaign was archived every
// invalidated read answered CodeNotFound while still handing its screen the
// archived campaign's name, roster and wiki — the sidebar kept naming a
// campaign that no longer resolves, and the first-campaign card (which waits
// for "no data AND NotFound") never appeared. Resetting removes what there is
// nothing left to be stale ABOUT.
export function resetActiveCampaignScopedQueries(queryClient: QueryClient): Promise<void> {
  return queryClient.resetQueries({
    predicate: (query) => {
      const id = keyMethodId(query.queryKey);
      return id !== null && !INVARIANT_IDS.has(id);
    },
  });
}

const GET_SESSION_ID = methodId(SessionService.method.getSession);
const GET_ACTIVE_CAMPAIGN_ID = methodId(CampaignService.method.getActiveCampaign);

// watchVoiceSessionEnd runs the sweep when a live Voice Session ends. It
// observes each cached getSession entry — regardless of WHICH observer fetched
// it (the Session screen's poll, its SSE patching, or the switcher's own read)
// — and fires the sweep on the active true→false transition, narrowed to the
// transport key of the session that ended (#692). Sweeping on every Voice
// Session end guarantees every screen in that campaign reflects post-session
// state (transcripts, highlights, journals, default resolution).
//
// Returns the unsubscribe function; mount it once from a long-lived component
// (the topbar CampaignSwitcher mounts it).
export function watchVoiceSessionEnd(queryClient: QueryClient): () => void {
  // Last observed `active` per cached getSession entry. Seeded on first sight so
  // mounting onto an already-idle (or already-live) cache never fires a sweep.
  const lastActive = new Map<string, boolean>();
  return queryClient.getQueryCache().subscribe((event) => {
    if (event.type !== "updated" && event.type !== "added") return;
    if (keyMethodId(event.query.queryKey) !== GET_SESSION_ID) return;
    const active = (event.query.state.data as GetSessionResponse | undefined)?.active;
    if (active === undefined) return;
    const prev = lastActive.get(event.query.queryHash);
    lastActive.set(event.query.queryHash, active);
    // true→false only: the sweep's own getSession invalidation re-reports
    // false→false, so this cannot loop.
    if (prev === true && !active) {
      const transport = keyTransport(event.query.queryKey);
      void invalidateActiveCampaignScopedQueries(queryClient, transport);
      if (transport !== undefined) {
        // Unscoped GetActiveCampaign (used by useCampaignLifecycle to resolve
        // the live-first active campaign / durable default) carries no
        // campaign transport, so the scoped sweep above skips it. Invalidate
        // it too so the default campaign refreshes after a live session ends.
        void queryClient.invalidateQueries({
          predicate: (query) =>
            keyMethodId(query.queryKey) === GET_ACTIVE_CAMPAIGN_ID &&
            keyTransport(query.queryKey) === undefined,
        });
      }
    }
  });
}
