import type { ReactNode } from "react";
import { cleanup, renderHook, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { createRouterTransport } from "@connectrpc/connect";
import { useQuery } from "@connectrpc/connect-query";
import { create } from "@bufbuild/protobuf";

import {
  GetSessionResponseSchema,
  PartyMarkerSchema,
  SessionService,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { useMuteCache } from "./muteCache";

// patchPartyMarker (ADR-0060, ADR-0070): where the party is, written onto the
// one getSession entry every reader of the live session shares — the Where
// Table Action's result shows on the Action bar without waiting for the next
// interval read, and nothing else on that entry moves.

const DOCKS = create(PartyMarkerSchema, {
  mapId: "m-salt",
  mapName: "Saltmarsh",
  pinId: "p-docks",
  pinLabel: "Docks",
});

function mount(opts: { answer?: boolean } = {}) {
  const transport = createRouterTransport(({ service }) => {
    service(SessionService, {
      getSession: async () => {
        // Never answers: the entry stays empty.
        if (opts.answer === false) await new Promise<never>(() => {});
        return create(GetSessionResponseSchema, {
          active: true,
          mutedAgentIds: ["a-bart"],
          standinCharacterIds: ["ch-kira"],
          spendCapState: "soft",
        });
      },
    });
  });
  const queryClient = makeQueryClient();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <Providers transport={transport} queryClient={queryClient}>
      {children}
    </Providers>
  );
  return renderHook(
    () => ({
      cache: useMuteCache(),
      // The read the Session screen, the shell and the Table Action host share.
      session: useQuery(SessionService.method.getSession, {}),
    }),
    { wrapper },
  );
}

afterEach(cleanup);

describe("useMuteCache patchPartyMarker", () => {
  it("sets where the party is on the shared session entry, and nothing else", async () => {
    const { result } = mount();
    await waitFor(() => expect(result.current.session.data?.active).toBe(true));
    expect(result.current.session.data?.partyMarker).toBeUndefined();

    result.current.cache.patchPartyMarker(DOCKS);
    await waitFor(() => expect(result.current.session.data?.partyMarker?.pinLabel).toBe("Docks"));
    const data = result.current.session.data!;
    expect(data.partyMarker).toEqual(DOCKS);
    expect(data.mutedAgentIds).toEqual(["a-bart"]);
    expect(data.standinCharacterIds).toEqual(["ch-kira"]);
    expect(data.spendCapState).toBe("soft");
    expect(data.active).toBe(true);
  });

  it("takes the party off the map with no marker", async () => {
    const { result } = mount();
    await waitFor(() => expect(result.current.session.data?.active).toBe(true));
    result.current.cache.patchPartyMarker(DOCKS);
    await waitFor(() => expect(result.current.session.data?.partyMarker).toBeDefined());

    result.current.cache.patchPartyMarker(undefined);
    await waitFor(() => expect(result.current.session.data?.partyMarker).toBeUndefined());
    expect(result.current.session.data?.mutedAgentIds).toEqual(["a-bart"]);
  });

  it("the other patchers leave the marker where it is", async () => {
    const { result } = mount();
    await waitFor(() => expect(result.current.session.data?.active).toBe(true));
    result.current.cache.patchPartyMarker(DOCKS);
    result.current.cache.replace(["a-zoe"]);
    result.current.cache.patchOne("a-bart", true);
    result.current.cache.patchSpendCap("hard");
    await waitFor(() => expect(result.current.session.data?.spendCapState).toBe("hard"));
    expect(result.current.session.data?.partyMarker).toEqual(DOCKS);
    expect(result.current.session.data?.mutedAgentIds).toEqual(["a-zoe", "a-bart"]);
  });

  it("writes nothing while the session has not been read yet", async () => {
    const { result } = mount({ answer: false });
    result.current.cache.patchPartyMarker(DOCKS);
    // No entry is invented: the first real read is what fills it.
    expect(result.current.session.data).toBeUndefined();
    expect(result.current.session.isPending).toBe(true);
  });

  it("patches activeScene including hasBackdrop and backdropRev from SSE scene frames, and clears on empty scene_id", async () => {
    const { result } = mount();
    await waitFor(() => expect(result.current.session.data?.active).toBe(true));

    result.current.cache.patchScene({
      scene_id: "sc-1",
      name: "The Yawning Portal",
      agent_ids: ["a-bart"],
      off_scene_agent_ids: ["a-zoe"],
      has_backdrop: true,
      backdrop_rev: "rev99",
    });

    await waitFor(() => expect(result.current.session.data?.activeScene?.id).toBe("sc-1"));
    expect(result.current.session.data?.activeScene?.name).toBe("The Yawning Portal");
    expect(result.current.session.data?.activeScene?.hasBackdrop).toBe(true);
    expect(result.current.session.data?.activeScene?.backdropRev).toBe("rev99");
    expect(result.current.session.data?.offSceneAgentIds).toEqual(["a-zoe"]);

    result.current.cache.patchScene({
      scene_id: "",
      name: "",
      agent_ids: [],
      off_scene_agent_ids: [],
    });
    await waitFor(() => expect(result.current.session.data?.activeScene).toBeUndefined());
    expect(result.current.session.data?.offSceneAgentIds).toEqual([]);
  });

  it("patches activeRecording from SSE recording frames and clears when inactive", async () => {
    const { result } = mount();
    await waitFor(() => expect(result.current.session.data?.active).toBe(true));
    expect(result.current.session.data?.activeRecording).toBeUndefined();

    result.current.cache.patchRecording({
      recording_id: "rec-99",
      active: true,
      started_at: "2026-12-30T20:15:00Z",
    });

    await waitFor(() => expect(result.current.session.data?.activeRecording?.id).toBe("rec-99"));
    expect(result.current.session.data?.activeRecording?.startedAt).toBeDefined();
    expect(result.current.session.data?.mutedAgentIds).toEqual(["a-bart"]);

    result.current.cache.patchRecording({
      recording_id: "rec-99",
      active: false,
    });

    await waitFor(() => expect(result.current.session.data?.activeRecording).toBeUndefined());
  });
});
