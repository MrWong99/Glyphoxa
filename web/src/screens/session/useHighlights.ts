import { useQuery } from "@connectrpc/connect-query";
import { timestampMs } from "@bufbuild/protobuf/wkt";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import type { Highlight } from "@gen/glyphoxa/management/v1/management_pb";

// HIGHLIGHTS_LIVE_MS is the ListHighlights poll cadence while a session is live —
// promotions land server-side (a candidate flips to promoted, #308) and the strip
// must show them "as they're promoted" (AC) without a reload. Modest: highlights
// are coarse-grained, so 10s catches them promptly without hammering the RPC.
export const HIGHLIGHTS_LIVE_MS = 10_000;

// HIGHLIGHTS_IMAGE_MS is the poll cadence for an ENDED session that still holds a
// promoted Highlight without an image: the AI scene (#311) is enriched
// asynchronously after promotion, so a slower 15s poll lets the <img> appear once
// the generation lands, then stops once every promoted Highlight has its image.
export const HIGHLIGHTS_IMAGE_MS = 15_000;

// IMAGE_WAIT_MAX_MS bounds how long after promotion the strip keeps polling for a
// promoted Highlight's async image. A TIME bound (vs a poll counter) because the
// counter is cumulative per cache entry — live 10s polls, focus refetches and
// invalidations all increment it, so a long live session would exhaust a poll cap
// before it even ends, and failed fetches increment errorUpdateCount not
// dataUpdateCount, so a permanently-500ing session would never hit the cap. Time
// keyed on promotedAt closes both: 10 min is far past any real generation
// latency, so an unconfigured enricher (imageContentType never fills, #311)
// settles the strip instead of polling forever.
export const IMAGE_WAIT_MAX_MS = 10 * 60_000;

// highlightsRefetchInterval is the ListHighlights refetchInterval policy, kept a
// PURE function of (live, highlights, now) so its branches are pinned by a unit
// test (mirrors sessionRefetchInterval, Session.tsx). While live, poll to catch
// promotions as they happen — even on an empty list, since the FIRST highlight
// must appear. Once ended, poll only while a promoted Highlight is still WITHIN
// an await-media window — its post-promotion image wait (#311) or its
// post-request sound wait (#312) — otherwise the list is settled, so stop.
export function highlightsRefetchInterval(
  live: boolean,
  highlights: Highlight[],
  now: number = Date.now(),
  retriedAt?: ReadonlyMap<string, number>,
): number | false {
  if (live) return HIGHLIGHTS_LIVE_MS;
  if (highlights.length === 0) return false;
  const awaitingMedia = highlights.some((h) => {
    if (h.status !== "promoted") return false;
    // Image (#311, #694): terminal "failed" or "skipped" stops polling
    // immediately so the strip settles and shows the manual Retry button.
    // Otherwise poll within the 10-minute wait window keyed on promotedAt (or
    // on the latest manual Retry timestamp if the GM retried an older row).
    if (h.imageContentType === "") {
      const status = h.imageEnrichmentStatus;
      if (status !== "failed" && status !== "skipped") {
        const retriedMs = retriedAt?.get(h.id) ?? null;
        if (retriedMs != null && now - retriedMs < IMAGE_WAIT_MAX_MS) return true;
        const promotedMs = h.promotedAt ? Number(timestampMs(h.promotedAt)) : null;
        if (promotedMs != null && now - promotedMs < IMAGE_WAIT_MAX_MS) return true;
      }
    }
    // Sound (#312): a requested-but-unlanded sound waits the same window,
    // keyed on the request stamp (re-running Add sound re-opens it).
    if (h.soundKind !== "" && h.soundContentType === "") {
      const requestedMs = h.soundRequestedAt ? Number(timestampMs(h.soundRequestedAt)) : null;
      if (requestedMs != null && now - requestedMs < IMAGE_WAIT_MAX_MS) return true;
    }
    return false;
  });
  return awaitingMedia ? HIGHLIGHTS_IMAGE_MS : false;
}

// useHighlights loads one Voice Session's Session Highlights (#308) into the
// connect-query cache — the single state tree (ADR-0018), never a parallel
// useState list. Disabled until a session id is known; the refetch cadence is the
// pure policy above. `live` reflects whether the rendered session is the running
// one (promotions stream in) versus a settled ended session.
export function useHighlights(
  sessionId: string | undefined,
  live: boolean,
  retriedAt?: ReadonlyMap<string, number>,
) {
  return useQuery(
    SessionService.method.listHighlights,
    { voiceSessionId: sessionId ?? "" },
    {
      enabled: !!sessionId,
      // retry:false settles a failure into isError at once instead of backing off
      // silently — the strip surfaces it inline (never a false empty state, #270),
      // and while live the refetch interval re-fires the read on its own.
      retry: false,
      refetchInterval: (query) =>
        highlightsRefetchInterval(live, query.state.data?.highlights ?? [], Date.now(), retriedAt),
    },
  );
}
