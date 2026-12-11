import type { QueryClient, QueryKey } from "@tanstack/react-query";

import { SessionService } from "@gen/glyphoxa/management/v1/management_pb";
import type { GetSessionResponse } from "@gen/glyphoxa/management/v1/management_pb";

// The live Scene layer of the shared getSession cache entry (ADR-0072).
//
// GetSession says with `scene_known` whether it carries that layer. On a web
// tier split from the voice worker it never does: its answer has no
// active_scene whatever the worker is doing. Taking that at its word would
// erase, on every interval read, the Scene a SetScene answer or the relay's
// `scene` frame just put in the cache — the switcher would read "Everyone"
// while the NPCs stay off scene.

// keepSceneLayer returns what the entry should hold when `next` is fetched
// over `prev`. An answer for a live session that does not know the layer keeps
// the cached active_scene and off_scene_agent_ids of the SAME session. A new
// session id starts clean, an idle answer clears, and an answer that knows the
// layer is the truth, an unset Scene included. `next` itself comes back when
// there is nothing to keep.
export function keepSceneLayer(
  prev: GetSessionResponse | undefined,
  next: GetSessionResponse,
): GetSessionResponse {
  if (!prev || prev === next || !prev.active || !next.active || next.sceneKnown) return next;
  if (next.session === undefined || prev.session?.id !== next.session.id) return next;
  if (prev.activeScene === undefined && prev.offSceneAgentIds.length === 0) return next;
  return { ...next, activeScene: prev.activeScene, offSceneAgentIds: prev.offSceneAgentIds };
}

function isGetSession(queryKey: QueryKey): boolean {
  const meta = queryKey[1] as { serviceName?: string; methodName?: string } | undefined;
  return (
    queryKey[0] === "connect-query" &&
    meta?.serviceName === SessionService.typeName &&
    meta.methodName === SessionService.method.getSession.name
  );
}

// watchSceneLayer applies keepSceneLayer to every FETCHED getSession answer of
// one QueryClient, by writing the kept layer back onto the entry. It watches
// the cache rather than wrapping the read, so the entry is right whichever
// observer fetched it (the shell's poll, the Session screen's, an
// invalidation), and every reader agrees.
//
// A write made by hand (setQueryData: the mute, Stand-in and Scene patchers of
// muteCache) is never second-guessed. It is the newest word, and for the Scene
// an authoritative one: a SetScene answer that ends the Scene must stand.
//
// Mounted once per client by makeQueryClient. Returns the unsubscribe function.
export function watchSceneLayer(queryClient: QueryClient): () => void {
  // What each getSession entry held before the answer now arriving.
  const held = new Map<string, GetSessionResponse>();
  return queryClient.getQueryCache().subscribe((event) => {
    if (!isGetSession(event.query.queryKey)) return;
    const hash = event.query.queryHash;
    if (event.type === "removed") {
      held.delete(hash);
      return;
    }
    if (event.type !== "updated") return;
    const data = event.query.state.data as GetSessionResponse | undefined;
    if (data === undefined) {
      held.delete(hash);
      return;
    }
    const fetched = event.action.type === "success" && !event.action.manual;
    const kept = fetched ? keepSceneLayer(held.get(hash), data) : data;
    held.set(hash, kept);
    // The write-back is a manual update: it comes round here once more and
    // settles on the line above.
    if (kept !== data) queryClient.setQueryData<GetSessionResponse>(event.query.queryKey, kept);
  });
}
