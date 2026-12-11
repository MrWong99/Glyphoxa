import { describe, expect, it } from "vitest";
import { create } from "@bufbuild/protobuf";
import { createRouterTransport } from "@connectrpc/connect";
import { createConnectQueryKey } from "@connectrpc/connect-query";

import {
  ActiveSceneSchema,
  GetSessionResponseSchema,
  SessionService,
  VoiceSessionSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { makeQueryClient } from "./queryClient";
import { keepSceneLayer } from "./sceneLayer";

// keepSceneLayer (ADR-0072): a getSession answer that does not know the live
// Scene layer (a web tier split from the voice worker) must not erase the
// Scene a SetScene answer or a `scene` frame put in the cache.

const PUB = create(ActiveSceneSchema, { id: "s-pub", name: "The Pub", agentIds: ["greta-1"] });

function answer(over: { sessionId?: string; active?: boolean; sceneKnown?: boolean; scene?: boolean } = {}) {
  const active = over.active ?? true;
  return create(GetSessionResponseSchema, {
    active,
    session: active ? create(VoiceSessionSchema, { id: over.sessionId ?? "vs1" }) : undefined,
    sceneKnown: over.sceneKnown ?? false,
    activeScene: over.scene ? PUB : undefined,
    offSceneAgentIds: over.scene ? ["bart-1"] : [],
  });
}

describe("keepSceneLayer", () => {
  it("keeps the cached Scene when the same session's answer does not know the layer", () => {
    const merged = keepSceneLayer(answer({ scene: true, sceneKnown: true }), answer());
    expect(merged.activeScene?.id).toBe("s-pub");
    expect(merged.offSceneAgentIds).toEqual(["bart-1"]);
  });

  it("keeps it across any number of such answers", () => {
    const once = keepSceneLayer(answer({ scene: true, sceneKnown: true }), answer());
    const twice = keepSceneLayer(once, answer());
    expect(twice.activeScene?.id).toBe("s-pub");
    expect(twice.offSceneAgentIds).toEqual(["bart-1"]);
  });

  it("takes an answer that knows the layer at its word, an unset Scene included", () => {
    const merged = keepSceneLayer(answer({ scene: true, sceneKnown: true }), answer({ sceneKnown: true }));
    expect(merged.activeScene).toBeUndefined();
    expect(merged.offSceneAgentIds).toEqual([]);
  });

  it("starts a new session clean", () => {
    const merged = keepSceneLayer(answer({ scene: true, sceneKnown: true }), answer({ sessionId: "vs2" }));
    expect(merged.activeScene).toBeUndefined();
    expect(merged.offSceneAgentIds).toEqual([]);
  });

  it("clears on an idle answer", () => {
    const merged = keepSceneLayer(answer({ scene: true, sceneKnown: true }), answer({ active: false }));
    expect(merged.activeScene).toBeUndefined();
    expect(merged.offSceneAgentIds).toEqual([]);
  });

  it("passes an answer through untouched when there is nothing to keep", () => {
    const first = answer();
    expect(keepSceneLayer(undefined, first)).toBe(first);
    const second = answer();
    expect(keepSceneLayer(first, second)).toBe(second);
  });
});

// The watcher every QueryClient of the app carries (makeQueryClient): the
// rule above, applied to the shared getSession entry whoever fetches it.
describe("watchSceneLayer", () => {
  function entry(first: ReturnType<typeof answer>) {
    let next = first;
    const transport = createRouterTransport(({ service }) => {
      service(SessionService, { getSession: () => next });
    });
    const queryClient = makeQueryClient();
    const queryKey = createConnectQueryKey({
      schema: SessionService.method.getSession,
      transport,
      input: {},
      cardinality: "finite",
    });
    // A read as any observer or invalidation makes it: fetched, not patched.
    const fetchNext = (a: ReturnType<typeof answer>) => {
      next = a;
      return queryClient.fetchQuery({ queryKey, queryFn: () => next, staleTime: 0 });
    };
    const data = () => queryClient.getQueryData<ReturnType<typeof answer>>(queryKey);
    const patch = (scene: boolean) =>
      queryClient.setQueryData<ReturnType<typeof answer>>(queryKey, (prev) =>
        prev ? { ...prev, activeScene: scene ? PUB : undefined, offSceneAgentIds: scene ? ["bart-1"] : [] } : prev,
      );
    return { fetchNext, data, patch };
  }

  it("keeps a patched Scene across fetched answers that do not know the layer", async () => {
    const e = entry(answer());
    await e.fetchNext(answer());
    e.patch(true);
    await e.fetchNext(answer());
    await e.fetchNext(answer());
    expect(e.data()?.activeScene?.id).toBe("s-pub");
    expect(e.data()?.offSceneAgentIds).toEqual(["bart-1"]);
  });

  it("lets a patch end the Scene, and keeps it ended", async () => {
    const e = entry(answer());
    await e.fetchNext(answer());
    e.patch(true);
    await e.fetchNext(answer());
    e.patch(false);
    expect(e.data()?.activeScene).toBeUndefined();
    await e.fetchNext(answer());
    expect(e.data()?.activeScene).toBeUndefined();
    expect(e.data()?.offSceneAgentIds).toEqual([]);
  });

  it("drops the Scene when the session ends or another one starts", async () => {
    const e = entry(answer());
    await e.fetchNext(answer());
    e.patch(true);
    await e.fetchNext(answer({ sessionId: "vs2" }));
    expect(e.data()?.activeScene).toBeUndefined();
    e.patch(true);
    await e.fetchNext(answer({ active: false }));
    expect(e.data()?.activeScene).toBeUndefined();
    // The next session does not inherit it either.
    await e.fetchNext(answer({ sessionId: "vs2" }));
    expect(e.data()?.activeScene).toBeUndefined();
  });

  it("follows an answer that knows the layer", async () => {
    const e = entry(answer());
    await e.fetchNext(answer());
    e.patch(true);
    await e.fetchNext(answer({ sceneKnown: true }));
    expect(e.data()?.activeScene).toBeUndefined();
  });
});
