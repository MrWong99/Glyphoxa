import { describe, it, expect, vi, afterEach } from "vitest";
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { toast, Toaster } from "sonner";

import {
  ActiveSceneSchema,
  AgentSchema,
  CampaignService,
  CreateSceneResponseSchema,
  DeleteSceneResponseSchema,
  GetCampaignRosterResponseSchema,
  GetSessionResponseSchema,
  ListScenesResponseSchema,
  SceneSchema,
  SessionService,
  SetSceneResponseSchema,
  UpdateSceneResponseSchema,
  VoiceSessionSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { CampaignScreenProvider, type CampaignScreen } from "./campaignContext";
import { ScenesPanel } from "./ScenesPanel";

// Scenes (ADR-0072) against a small in-memory store: CreateScene and
// UpdateScene really change what ListScenes answers, so every test reads the
// result of its write off the screen after the re-read.

type SceneRow = { id: string; name: string; note: string; agentIds: string[] };

const ROSTER = [
  { id: "butler", role: "butler", name: "Glyphoxa" },
  { id: "a1", role: "character", name: "Bart", speakerColor: 1 },
  { id: "a2", role: "character", name: "Mira", speakerColor: 2 },
  { id: "a3", role: "character", name: "Old Tom", speakerColor: 3 },
];

type Init = {
  scenes?: SceneRow[];
  roster?: typeof ROSTER;
  /** A live Voice Session in this campaign, switched to this Scene ("" = none). */
  live?: { sceneId: string };
  failCreate?: ConnectError;
  failUpdate?: ConnectError;
  failSetScene?: ConnectError;
};

function store(init: Init = {}) {
  const roster = init.roster ?? ROSTER;
  const scenes: SceneRow[] = (
    init.scenes ?? [
      { id: "s1", name: "The Shop", note: "Dusty shelves, a bell over the door.", agentIds: ["a1"] },
      { id: "s2", name: "The Pub", note: "", agentIds: ["a1", "a2"] },
    ]
  ).map((s) => ({ ...s, agentIds: [...s.agentIds] }));
  const creates: SceneRow[] = [];
  const updates: SceneRow[] = [];
  const deletes: string[] = [];
  const switches: string[] = [];
  let live = init.live ? { ...init.live } : null;
  let nextID = 3;

  const npcIds = new Set(roster.filter((a) => a.role !== "butler").map((a) => a.id));
  const check = (req: { name: string; agentIds: string[] }, id = "") => {
    if (req.name.trim() === "") throw new ConnectError("scene name is required", Code.InvalidArgument);
    if (req.agentIds.some((a) => !npcIds.has(a))) {
      throw new ConnectError("agent is not a Character NPC of the campaign", Code.InvalidArgument);
    }
    const lower = req.name.trim().toLowerCase();
    if (scenes.some((s) => s.id !== id && s.name.toLowerCase() === lower)) {
      throw new ConnectError("a scene of that name already exists", Code.AlreadyExists);
    }
  };
  const activeOf = () => {
    const s = live && live.sceneId ? scenes.find((x) => x.id === live!.sceneId) : undefined;
    return s ? create(ActiveSceneSchema, { id: s.id, name: s.name, agentIds: s.agentIds }) : undefined;
  };
  const offOf = () => {
    const a = activeOf();
    return a ? [...npcIds].filter((id) => !a.agentIds.includes(id)) : [];
  };

  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      getCampaignRoster: () =>
        create(GetCampaignRosterResponseSchema, { roster: roster.map((a) => create(AgentSchema, a)) }),
      listScenes: () =>
        create(ListScenesResponseSchema, {
          scenes: [...scenes].sort((a, b) => a.name.localeCompare(b.name)).map((s) => create(SceneSchema, s)),
        }),
      createScene: (req) => {
        const row = { id: `s${nextID++}`, name: req.name, note: req.note, agentIds: [...req.agentIds] };
        creates.push(row);
        if (init.failCreate) throw init.failCreate;
        check(req);
        scenes.push(row);
        return create(CreateSceneResponseSchema, { scene: create(SceneSchema, row) });
      },
      updateScene: (req) => {
        updates.push({ id: req.id, name: req.name, note: req.note, agentIds: [...req.agentIds] });
        if (init.failUpdate) throw init.failUpdate;
        const s = scenes.find((x) => x.id === req.id);
        if (!s) throw new ConnectError("scene not found", Code.NotFound);
        check(req, req.id);
        Object.assign(s, { name: req.name, note: req.note, agentIds: [...req.agentIds] });
        return create(UpdateSceneResponseSchema, { scene: create(SceneSchema, s) });
      },
      deleteScene: (req) => {
        deletes.push(req.id);
        const i = scenes.findIndex((x) => x.id === req.id);
        if (i >= 0) scenes.splice(i, 1);
        return create(DeleteSceneResponseSchema, {});
      },
    });
    service(SessionService, {
      getSession: () =>
        create(GetSessionResponseSchema, {
          active: live !== null,
          session: live ? create(VoiceSessionSchema, { id: "vs1" }) : undefined,
          activeScene: activeOf(),
          offSceneAgentIds: offOf(),
        }),
      setScene: (req) => {
        switches.push(req.sceneId);
        if (init.failSetScene) throw init.failSetScene;
        if (req.sceneId !== "" && !scenes.some((s) => s.id === req.sceneId)) {
          throw new ConnectError("scene not found", Code.NotFound);
        }
        live = { sceneId: req.sceneId };
        return create(SetSceneResponseSchema, { activeScene: activeOf(), offSceneAgentIds: offOf() });
      },
    });
  });
  return { transport, scenes, creates, updates, deletes, switches };
}

type Store = ReturnType<typeof store>;

function mount(s: Store = store(), screenValue: Partial<CampaignScreen> = {}) {
  const value: CampaignScreen = {
    campaign: undefined,
    roster: [],
    openNode: () => {},
    openAgent: () => {},
    openView: () => {},
    ...screenValue,
  };
  render(
    <Providers transport={s.transport} queryClient={makeQueryClient()}>
      <CampaignScreenProvider value={value}>
        <ScenesPanel />
      </CampaignScreenProvider>
      <Toaster />
    </Providers>,
  );
  return s;
}

afterEach(() => {
  act(() => {
    toast.dismiss();
  });
});

/** The card of one Scene, found by its heading. */
async function card(name: string) {
  const heading = await screen.findByRole("heading", { name });
  return heading.closest<HTMLElement>("[data-scene-id]")!;
}

describe("ScenesPanel list", () => {
  it("shows each Scene with its note and the NPCs in it", async () => {
    mount();
    const shop = await card("The Shop");
    expect(within(shop).getByText("Dusty shelves, a bell over the door.")).toBeInTheDocument();
    expect(within(shop).getByRole("list", { name: "NPCs in The Shop" })).toHaveTextContent("Bart");
    const pub = await card("The Pub");
    const people = within(within(pub).getByRole("list", { name: "NPCs in The Pub" })).getAllByRole("listitem");
    expect(people.map((li) => li.textContent)).toEqual(["Bart", "Mira"]);
  });
});
