import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, waitFor, act, within } from "@testing-library/react";
import { createRouterTransport, ConnectError, Code } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }),
  Toaster: () => null,
}));

import { toast } from "sonner";
import {
  ActiveSceneSchema,
  AgentSchema,
  CampaignSchema,
  CampaignService,
  GetActiveCampaignResponseSchema,
  GetCampaignRosterResponseSchema,
  GetSessionResponseSchema,
  ListScenesResponseSchema,
  SceneSchema,
  SessionService,
  SetAgentMuteResponseSchema,
  SetSceneResponseSchema,
  VoiceSessionSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import type { ScreenLocation } from "@/app/screenNav";
import { createConnectQueryKey } from "@connectrpc/connect-query";
import { makeQueryClient } from "@/lib/queryClient";
import { MockEventSource } from "@/test/mockEventSource";
import { Screen } from "./testScreen";

// The live Scene switch on the Session screen (ADR-0072): the Voice panel's
// switcher, the off-scene rows, and the `scene` frame that carries a switch
// made in Discord.

const BUTLER = create(AgentSchema, { id: "butler-1", campaignId: "c1", role: "butler", name: "Butler" });
const BART = create(AgentSchema, { id: "bart-1", campaignId: "c1", role: "character", name: "Bart", speakerColor: 1 });
const GRETA = create(AgentSchema, {
  id: "greta-1",
  campaignId: "c1",
  role: "character",
  name: "Greta",
  speakerColor: 2,
});
const ROSTER = [BUTLER, BART, GRETA];

const SCENES = [
  { id: "s-pub", name: "The Pub", note: "", agentIds: ["greta-1"] },
  { id: "s-shop", name: "The Shop", note: "", agentIds: ["bart-1"] },
];

type Opts = {
  active?: boolean;
  scenes?: typeof SCENES;
  /** The Scene the live session is in ("" = none). */
  sceneId?: string;
  muted?: string[];
  fail?: ConnectError;
  /** SetScene answers only once this settles. */
  hold?: Promise<void>;
  /**
   * A web tier split from the voice worker: GetSession never knows the live
   * Scene layer (scene_known false, no active_scene).
   */
  split?: boolean;
  /** Called on every ListScenes read. */
  onList?: () => void;
};

function mount(opts: Opts = {}) {
  const active = opts.active ?? true;
  const scenes = opts.scenes ?? SCENES;
  const state = { sceneId: opts.sceneId ?? "", muted: opts.muted ?? [] };
  const switches: string[] = [];
  let sessionReads = 0;
  const onNavigate = vi.fn<(next: ScreenLocation, o: { replace: boolean }) => void>();
  const activeOf = () => {
    const s = scenes.find((x) => x.id === state.sceneId);
    return s ? create(ActiveSceneSchema, { id: s.id, name: s.name, agentIds: s.agentIds }) : undefined;
  };
  const offOf = () => {
    const a = activeOf();
    return a ? ["bart-1", "greta-1"].filter((id) => !a.agentIds.includes(id)) : [];
  };
  const current = create(VoiceSessionSchema, {
    id: "vs1",
    campaignId: "c1",
    status: "running",
    startedAt: timestampFromDate(new Date()),
  });
  const transport = createRouterTransport(({ service }) => {
    service(SessionService, {
      getSession: () => {
        sessionReads++;
        return create(GetSessionResponseSchema, {
          session: active ? current : undefined,
          active,
          mutedAgentIds: state.muted,
          sceneKnown: active && !opts.split,
          activeScene: active && !opts.split ? activeOf() : undefined,
          offSceneAgentIds: active && !opts.split ? offOf() : [],
        });
      },
      setScene: async (req) => {
        switches.push(req.sceneId);
        await opts.hold;
        if (opts.fail) throw opts.fail;
        state.sceneId = req.sceneId;
        return create(SetSceneResponseSchema, { activeScene: activeOf(), offSceneAgentIds: offOf() });
      },
      setAgentMute: (req) => {
        state.muted = req.muted ? [...state.muted, req.agentId] : state.muted.filter((id) => id !== req.agentId);
        return create(SetAgentMuteResponseSchema, { mutedAgentIds: state.muted });
      },
    });
    service(CampaignService, {
      getActiveCampaign: () =>
        create(GetActiveCampaignResponseSchema, { campaign: create(CampaignSchema, { id: "c1", name: "Citadel" }) }),
      getCampaignRoster: () =>
        create(GetCampaignRosterResponseSchema, {
          campaign: create(CampaignSchema, { id: "c1", name: "Citadel" }),
          roster: ROSTER,
        }),
      listScenes: () => {
        opts.onList?.();
        return create(ListScenesResponseSchema, { scenes: scenes.map((s) => create(SceneSchema, s)) });
      },
    });
  });
  const queryClient = makeQueryClient();
  const sessionKey = createConnectQueryKey({ schema: SessionService.method.getSession, cardinality: "finite" });
  render(
    <Providers transport={transport} queryClient={queryClient}>
      <Screen onNavigate={onNavigate} />
    </Providers>,
  );
  /** The interval read of the session, run now and awaited until it has landed. */
  const reread = async () => {
    const before = sessionReads;
    await act(() => queryClient.refetchQueries({ queryKey: sessionKey }));
    expect(sessionReads).toBeGreaterThan(before);
    expect(queryClient.isFetching({ queryKey: sessionKey })).toBe(0);
    // Let the screen draw what the read brought before anything is asserted.
    await act(async () => {
      await new Promise((r) => setTimeout(r, 0));
    });
  };
  return { state, switches, onNavigate, reread };
}

const rowOf = (name: string) =>
  within(screen.getByRole("complementary", { name: "Voice control" }))
    .getByText(name)
    .closest('[data-testid="voice-row"]') as HTMLElement;

async function stream() {
  return waitFor(() => {
    const inst = MockEventSource.last();
    if (!inst) throw new Error("EventSource not opened yet");
    return inst;
  });
}

describe("VoicePanel scenes (ADR-0072)", () => {
  beforeEach(() => {
    vi.mocked(toast.error).mockClear();
    globalThis.fetch = (async () =>
      new Response(
        JSON.stringify({ lines: [], status: "live", connection: "connected", typing: { active: false, label: "" } }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      )) as typeof fetch;
  });

  it("marks the NPCs the active Scene leaves out as off scene, apart from muted", async () => {
    mount({ sceneId: "s-shop", muted: ["bart-1"] });
    await waitFor(() => expect(rowOf("Greta")).toHaveAttribute("data-off-scene"));
    expect(within(rowOf("Greta")).getByText("Off scene")).toBeInTheDocument();
    // Bart is in the Scene, and muted: the two layers stay apart.
    expect(rowOf("Bart")).not.toHaveAttribute("data-off-scene");
    expect(rowOf("Bart")).toHaveAttribute("data-muted");
    expect(rowOf("Butler")).not.toHaveAttribute("data-off-scene");
    // An off-scene NPC can still be muted.
    expect(within(rowOf("Greta")).getByRole("button", { name: /mute greta/i })).toBeEnabled();
  });

  it("offers one button per Scene and Everyone, with the active one pressed", async () => {
    mount({ sceneId: "s-shop" });
    const group = await screen.findByRole("group", { name: "Scene" });
    const options = within(group).getAllByRole("button");
    expect(options.map((b) => b.textContent)).toEqual(["Everyone", "The Pub", "The Shop"]);
    await waitFor(() =>
      expect(within(group).getByRole("button", { name: "The Shop" })).toHaveAttribute("aria-pressed", "true"),
    );
    expect(within(group).getByRole("button", { name: "Everyone" })).toHaveAttribute("aria-pressed", "false");
  });

  it("switches the live session with one click, and back to everyone", async () => {
    const s = mount();
    const group = await screen.findByRole("group", { name: "Scene" });
    expect(within(group).getByRole("button", { name: "Everyone" })).toHaveAttribute("aria-pressed", "true");

    fireEvent.click(within(group).getByRole("button", { name: "The Pub" }));
    await waitFor(() => expect(rowOf("Bart")).toHaveAttribute("data-off-scene"));
    expect(within(group).getByRole("button", { name: "The Pub" })).toHaveAttribute("aria-pressed", "true");
    expect(rowOf("Greta")).not.toHaveAttribute("data-off-scene");

    fireEvent.click(within(group).getByRole("button", { name: "Everyone" }));
    await waitFor(() => expect(rowOf("Bart")).not.toHaveAttribute("data-off-scene"));
    expect(s.switches).toEqual(["s-pub", ""]);
  });

  it("follows a switch made in Discord from the scene frame, without a reload", async () => {
    mount();
    const group = await screen.findByRole("group", { name: "Scene" });
    const es = await stream();
    act(() =>
      es.emit("scene", {
        scene_id: "s-shop",
        name: "The Shop",
        agent_ids: ["bart-1"],
        off_scene_agent_ids: ["greta-1"],
      }),
    );
    await waitFor(() => expect(rowOf("Greta")).toHaveAttribute("data-off-scene"));
    expect(within(group).getByRole("button", { name: "The Shop" })).toHaveAttribute("aria-pressed", "true");

    act(() => es.emit("scene", { scene_id: "", name: "", agent_ids: [], off_scene_agent_ids: [] }));
    await waitFor(() => expect(rowOf("Greta")).not.toHaveAttribute("data-off-scene"));
    expect(within(group).getByRole("button", { name: "Everyone" })).toHaveAttribute("aria-pressed", "true");
  });

  it("says when a switch was refused, and keeps the Scene as it was", async () => {
    mount({
      sceneId: "s-shop",
      fail: new ConnectError("no voice session is active", Code.FailedPrecondition, {
        "Glyphoxa-Error-Reason": "no_active_session",
      }),
    });
    const group = await screen.findByRole("group", { name: "Scene" });
    await waitFor(() =>
      expect(within(group).getByRole("button", { name: "The Shop" })).toHaveAttribute("aria-pressed", "true"),
    );
    fireEvent.click(within(group).getByRole("button", { name: "The Pub" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalled());
    expect(String(vi.mocked(toast.error).mock.calls[0][0])).toMatch(/couldn't switch the scene/i);
    expect(within(group).getByRole("button", { name: "The Shop" })).toHaveAttribute("aria-pressed", "true");
  });

  it("holds every option while a switch is on its way, marking the one asked for", async () => {
    let release = () => {};
    const s = mount({ hold: new Promise<void>((r) => (release = r)) });
    const group = await screen.findByRole("group", { name: "Scene" });
    fireEvent.click(within(group).getByRole("button", { name: "The Pub" }));
    await waitFor(() =>
      expect(within(group).getByRole("button", { name: "The Pub" })).toHaveAttribute("aria-busy", "true"),
    );
    for (const b of within(group).getAllByRole("button")) expect(b).toHaveAttribute("aria-disabled", "true");
    // A second click while the first is out sends nothing.
    fireEvent.click(within(group).getByRole("button", { name: "The Shop" }));
    expect(s.switches).toEqual(["s-pub"]);
    await act(async () => release());
    await waitFor(() =>
      expect(within(group).getByRole("button", { name: "The Pub" })).toHaveAttribute("aria-pressed", "true"),
    );
    expect(within(group).getByRole("button", { name: "The Pub" })).not.toHaveAttribute("aria-disabled");
  });

  it("offers a quiet way to the Scenes view when none are prepared", async () => {
    const s = mount({ scenes: [] });
    const link = await screen.findByRole("button", { name: "Prepare scenes" });
    expect(screen.queryByRole("group", { name: "Scene" })).not.toBeInTheDocument();
    fireEvent.click(link);
    expect(s.onNavigate).toHaveBeenCalledWith(
      expect.objectContaining({ screen: "campaign", view: "scenes" }),
      expect.anything(),
    );
  });

  it("shows no switcher while no session is live", async () => {
    mount({ active: false });
    await waitFor(() => expect(rowOf("Bart")).toBeInTheDocument());
    expect(screen.queryByRole("group", { name: "Scene" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Prepare scenes" })).not.toBeInTheDocument();
  });

  // The live Scene is a snapshot taken at the switch: deleted since, it is
  // still the Scene the session is in, and the switcher still says so.
  it("still shows a live Scene that was deleted since the switch", async () => {
    mount();
    const group = await screen.findByRole("group", { name: "Scene" });
    const es = await stream();
    act(() =>
      es.emit("scene", {
        scene_id: "s-gone",
        name: "The Crypt",
        agent_ids: [],
        off_scene_agent_ids: ["bart-1", "greta-1"],
      }),
    );
    const crypt = await within(group).findByRole("button", { name: "The Crypt" });
    expect(crypt).toHaveAttribute("aria-pressed", "true");
    expect(within(group).getByRole("button", { name: "Everyone" })).toHaveAttribute("aria-pressed", "false");
  });

  // Split mode (ADR-0072): the web tier cannot read the worker's Scene, so
  // GetSession answers scene_known false. What the SetScene answer and the
  // `scene` frame said must survive the interval read.
  it("keeps the switched Scene across a session read that does not know it", async () => {
    const s = mount({ split: true });
    const group = await screen.findByRole("group", { name: "Scene" });
    fireEvent.click(within(group).getByRole("button", { name: "The Pub" }));
    await waitFor(() => expect(rowOf("Bart")).toHaveAttribute("data-off-scene"));

    await s.reread();
    await s.reread();
    expect(within(group).getByRole("button", { name: "The Pub" })).toHaveAttribute("aria-pressed", "true");
    expect(rowOf("Bart")).toHaveAttribute("data-off-scene");

    // And the Scene can still be ended.
    fireEvent.click(within(group).getByRole("button", { name: "Everyone" }));
    await waitFor(() => expect(rowOf("Bart")).not.toHaveAttribute("data-off-scene"));
    expect(s.switches).toEqual(["s-pub", ""]);
    await s.reread();
    expect(within(group).getByRole("button", { name: "Everyone" })).toHaveAttribute("aria-pressed", "true");
  });

  it("keeps a Scene the scene frame reported across such a read", async () => {
    const s = mount({ split: true });
    const group = await screen.findByRole("group", { name: "Scene" });
    const es = await stream();
    act(() =>
      es.emit("scene", { scene_id: "s-shop", name: "The Shop", agent_ids: ["bart-1"], off_scene_agent_ids: ["greta-1"] }),
    );
    await waitFor(() => expect(rowOf("Greta")).toHaveAttribute("data-off-scene"));
    await s.reread();
    expect(within(group).getByRole("button", { name: "The Shop" })).toHaveAttribute("aria-pressed", "true");
    expect(rowOf("Greta")).toHaveAttribute("data-off-scene");
  });

  // After a reload in split mode nothing here knows the Scene: "Everyone"
  // reads pressed, and must still send the call that ends it.
  it("always sends the switch to everyone, even when Everyone reads pressed", async () => {
    const s = mount({ split: true, sceneId: "s-shop" });
    const group = await screen.findByRole("group", { name: "Scene" });
    const everyone = within(group).getByRole("button", { name: "Everyone" });
    expect(everyone).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(everyone);
    await waitFor(() => expect(s.switches).toEqual([""]));
  });

  it("says a Scene is gone in its own words and reads the list again", async () => {
    let lists = 0;
    const s = mount({
      fail: new ConnectError("scene not found", Code.NotFound, { "Glyphoxa-Error-Reason": "scene_not_found" }),
      onList: () => lists++,
    });
    const group = await screen.findByRole("group", { name: "Scene" });
    const before = lists;
    fireEvent.click(within(group).getByRole("button", { name: "The Pub" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith("That scene no longer exists."));
    await waitFor(() => expect(lists).toBeGreaterThan(before));
    expect(s.switches).toEqual(["s-pub"]);
  });
});
