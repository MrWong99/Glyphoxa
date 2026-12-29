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
  ListMapsResponseSchema,
  ListNodesResponseSchema,
  ListScenesResponseSchema,
  MapSchema,
  NodeSchema,
  NodeType,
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

type SceneRow = {
  id: string;
  name: string;
  note: string;
  agentIds: string[];
  backdropMapId?: string;
  backdropNodeId?: string;
  hasBackdrop?: boolean;
  backdropRev?: string;
};

type MapRow = { id: string; name: string; hasImage: boolean };
type NodeRow = { id: string; name: string; nodeType: NodeType; hasPortrait: boolean };

const ROSTER = [
  { id: "butler", role: "butler", name: "Glyphoxa" },
  { id: "a1", role: "character", name: "Bart", speakerColor: 1 },
  { id: "a2", role: "character", name: "Mira", speakerColor: 2 },
  { id: "a3", role: "character", name: "Old Tom", speakerColor: 3 },
];

type Init = {
  scenes?: SceneRow[];
  maps?: MapRow[];
  nodes?: NodeRow[];
  roster?: typeof ROSTER;
  /** A live Voice Session in this campaign, switched to this Scene ("" = none). */
  live?: { sceneId: string };
  failCreate?: ConnectError;
  failUpdate?: ConnectError;
  failSetScene?: ConnectError;
  /** GetCampaignRoster answers only once this settles. */
  holdRoster?: Promise<void>;
  /** ListMaps answers only once this settles. */
  holdMaps?: Promise<void>;
  /** GetCampaignRoster fails while this says so. */
  rosterDown?: () => boolean;
};

function store(init: Init = {}) {
  const roster = init.roster ?? ROSTER;
  const maps = init.maps ?? [];
  const nodes = init.nodes ?? [];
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
  const reads = { roster: 0, scenes: 0 };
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
      getCampaignRoster: async () => {
        reads.roster++;
        await init.holdRoster;
        // NotFound: the one roster failure the screen does not retry (rosterRetry),
        // so the test sees the failure at once.
        if (init.rosterDown?.()) throw new ConnectError("no campaign", Code.NotFound);
        return create(GetCampaignRosterResponseSchema, { roster: roster.map((a) => create(AgentSchema, a)) });
      },
      listMaps: async () => {
        await init.holdMaps;
        return create(ListMapsResponseSchema, {
          maps: maps.map((m) => create(MapSchema, m)),
        });
      },
      listNodes: () =>
        create(ListNodesResponseSchema, {
          nodes: nodes.map((n) => create(NodeSchema, n)),
        }),
      listScenes: () => {
        reads.scenes++;
        return create(ListScenesResponseSchema, {
          scenes: [...scenes].sort((a, b) => a.name.localeCompare(b.name)).map((s) => create(SceneSchema, s)),
        });
      },
      createScene: (req) => {
        const hasBackdrop =
          (req.backdropMapId !== "" && maps.some((m) => m.id === req.backdropMapId && m.hasImage)) ||
          (req.backdropNodeId !== "" && nodes.some((n) => n.id === req.backdropNodeId && n.hasPortrait));
        const row: SceneRow = {
          id: `s${nextID++}`,
          name: req.name,
          note: req.note,
          agentIds: [...req.agentIds],
          ...(req.backdropMapId ? { backdropMapId: req.backdropMapId } : {}),
          ...(req.backdropNodeId ? { backdropNodeId: req.backdropNodeId } : {}),
          ...(hasBackdrop ? { hasBackdrop: true, backdropRev: "rev1" } : {}),
        };
        creates.push(row);
        if (init.failCreate) throw init.failCreate;
        check(req);
        scenes.push(row);
        return create(CreateSceneResponseSchema, { scene: create(SceneSchema, row) });
      },
      updateScene: (req) => {
        const hasBackdrop =
          (req.backdropMapId !== "" && maps.some((m) => m.id === req.backdropMapId && m.hasImage)) ||
          (req.backdropNodeId !== "" && nodes.some((n) => n.id === req.backdropNodeId && n.hasPortrait));
        const nextRow: SceneRow = {
          id: req.id,
          name: req.name,
          note: req.note,
          agentIds: [...req.agentIds],
          ...(req.backdropMapId ? { backdropMapId: req.backdropMapId } : {}),
          ...(req.backdropNodeId ? { backdropNodeId: req.backdropNodeId } : {}),
          ...(hasBackdrop ? { hasBackdrop: true, backdropRev: "rev2" } : {}),
        };
        updates.push(nextRow);
        if (init.failUpdate) throw init.failUpdate;
        const s = scenes.find((x) => x.id === req.id);
        if (!s) throw new ConnectError("scene not found", Code.NotFound);
        check(req, req.id);
        s.name = req.name;
        s.note = req.note;
        s.agentIds = [...req.agentIds];
        s.backdropMapId = req.backdropMapId || undefined;
        s.backdropNodeId = req.backdropNodeId || undefined;
        s.hasBackdrop = hasBackdrop;
        s.backdropRev = hasBackdrop ? "rev2" : undefined;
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
  return { transport, scenes, creates, updates, deletes, switches, reads };
}

type Store = ReturnType<typeof store>;

/** A QueryClient whose reads report a failure at once instead of backing off. */
function noRetryClient() {
  const qc = makeQueryClient();
  qc.setDefaultOptions({ ...qc.getDefaultOptions(), queries: { ...qc.getDefaultOptions().queries, retry: false } });
  return qc;
}

function mount(s: Store = store(), screenValue: Partial<CampaignScreen> = {}, queryClient = makeQueryClient()) {
  const value: CampaignScreen = {
    campaign: undefined,
    roster: [],
    openNode: () => {},
    openAgent: () => {},
    openView: () => {},
    ...screenValue,
  };
  render(
    <Providers transport={s.transport} queryClient={queryClient}>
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

describe("ScenesPanel empty states", () => {
  it("explains what Scenes are for and offers the first one", async () => {
    mount(store({ scenes: [] }));
    expect(await screen.findByText("No scenes yet")).toBeInTheDocument();
    expect(screen.getByText(/only its NPCs answer/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "New scene" }));
    expect(await screen.findByRole("dialog", { name: "New scene" })).toBeInTheDocument();
  });

  it("says a Scene needs NPCs first, and leads to Cast", async () => {
    const openView = vi.fn();
    mount(store({ scenes: [], roster: [ROSTER[0]] }), { openView });
    expect(await screen.findByText("No NPCs to place yet")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "New scene" })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Go to Cast" }));
    expect(openView).toHaveBeenCalledWith("cast");
  });

  it("reports a list it could not read, with a retry", async () => {
    let fail = true;
    const s = store();
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        getCampaignRoster: () =>
          create(GetCampaignRosterResponseSchema, { roster: ROSTER.map((a) => create(AgentSchema, a)) }),
        listScenes: () => {
          if (fail) throw new ConnectError("database is down", Code.FailedPrecondition);
          return create(ListScenesResponseSchema, { scenes: [create(SceneSchema, s.scenes[0])] });
        },
      });
    });
    mount({ ...s, transport }, {}, noRetryClient());
    expect(await screen.findByText("Couldn't load the scenes")).toBeInTheDocument();
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: /try again/i }));
    expect(await screen.findByRole("heading", { name: "The Shop" })).toBeInTheDocument();
  });
});

/** Opens the New scene dialog from the toolbar. */
async function openNew() {
  fireEvent.click(await screen.findByRole("button", { name: "New scene" }));
  return screen.findByRole("dialog", { name: "New scene" });
}

describe("ScenesPanel create", () => {
  it("creates a Scene with a name, a note and the NPCs ticked, in roster order", async () => {
    const s = mount();
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "  The Docks " } });
    fireEvent.change(within(dialog).getByLabelText("Note"), { target: { value: "Fog, gulls." } });
    // The Butler is never part of a Scene.
    expect(within(dialog).queryByRole("checkbox", { name: "Glyphoxa" })).not.toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Old Tom" }));
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Bart" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));

    expect(await card("The Docks")).toBeInTheDocument();
    expect(s.creates).toEqual([{ id: "s3", name: "The Docks", note: "Fog, gulls.", agentIds: ["a1", "a3"] }]);
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("allows an empty room, and says nobody answers there", async () => {
    mount();
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "The Void" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    const empty = await card("The Void");
    expect(within(empty).getByText("Nobody here: no NPC answers in this scene.")).toBeInTheDocument();
  });

  it("asks for a name before it sends anything", async () => {
    const s = mount();
    const dialog = await openNew();
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    expect(await within(dialog).findByText("Give the scene a name.")).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/^Name/)).toHaveAttribute("aria-invalid", "true");
    expect(s.creates).toEqual([]);
  });

  it("puts a duplicate name on the name field", async () => {
    mount();
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "the shop" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    expect(await within(dialog).findByText("There is already a scene called the shop.")).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/^Name/)).toHaveAttribute("aria-invalid", "true");
    // The dialog stays open on what was typed.
    expect(within(dialog).getByLabelText(/^Name/)).toHaveValue("the shop");
  });

  it("puts a server's blank-name refusal on the name field too", async () => {
    mount(store({ failCreate: new ConnectError("scene name is required", Code.InvalidArgument) }));
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "​" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    expect(await within(dialog).findByText("Give the scene a name.")).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/^Name/)).toHaveAttribute("aria-invalid", "true");
  });

  // The reason header decides, whatever the server's sentence says.
  const refusal = (reason: string, code = Code.InvalidArgument) =>
    new ConnectError("refused for a reason this text does not give away", code, { "Glyphoxa-Error-Reason": reason });

  async function refusedCreate(failCreate: ConnectError, typed = "The Docks") {
    const s = mount(store({ failCreate }));
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: typed } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    return { s, dialog };
  }

  it("puts a taken name on the name field by its reason", async () => {
    const { dialog } = await refusedCreate(refusal("scene_name_taken", Code.AlreadyExists));
    expect(await within(dialog).findByText("There is already a scene called The Docks.")).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/^Name/)).toHaveAttribute("aria-invalid", "true");
  });

  it("puts a blank name on the name field by its reason", async () => {
    const { dialog } = await refusedCreate(refusal("scene_name_blank"));
    expect(await within(dialog).findByText("Give the scene a name.")).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/^Name/)).toHaveAttribute("aria-invalid", "true");
  });

  it("says the name none is reserved, on the name field", async () => {
    const { dialog } = await refusedCreate(refusal("scene_name_reserved"), "None");
    expect(
      await within(dialog).findByText("A scene can't be called \"none\": that word ends the scene."),
    ).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/^Name/)).toHaveAttribute("aria-invalid", "true");
    expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();
  });

  it("reports an NPC that is gone in the alert and reads the cast again", async () => {
    const { s, dialog } = await refusedCreate(refusal("scene_agent_invalid"));
    const alert = await within(dialog).findByRole("alert");
    expect(alert).toHaveTextContent("Something in the scene was refused");
    expect(within(dialog).getByLabelText(/^Name/)).not.toHaveAttribute("aria-invalid", "true");
    await waitFor(() => expect(s.reads.roster).toBe(2));
  });

  it("does not read another reason's refusal as a name problem, whatever its words", async () => {
    const { dialog } = await refusedCreate(
      new ConnectError("name of the agent is odd", Code.InvalidArgument, { "Glyphoxa-Error-Reason": "scene_agent_invalid" }),
    );
    expect(await within(dialog).findByRole("alert")).toBeInTheDocument();
    expect(within(dialog).queryByText("Give the scene a name.")).not.toBeInTheDocument();
  });

  it("counts the note against its cap and refuses one that is too long", async () => {
    const s = mount();
    const dialog = await openNew();
    expect(within(dialog).getByText("0 / 600")).toBeInTheDocument();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Long" } });
    fireEvent.change(within(dialog).getByLabelText("Note"), { target: { value: "x".repeat(601) } });
    expect(within(dialog).getByText("601 / 600")).toBeInTheDocument();
    expect(within(dialog).getByText("Keep the note to 600 characters.")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    await act(async () => {});
    expect(s.creates).toEqual([]);
  });
});

describe("ScenesPanel with a live session", () => {
  it("marks the active Scene and switches to another from its card", async () => {
    const s = mount(store({ live: { sceneId: "s1" } }));
    const shop = await card("The Shop");
    await waitFor(() => expect(shop).toHaveAttribute("data-active", "true"));
    expect(within(shop).getByText("Active now")).toBeInTheDocument();
    expect(within(shop).queryByRole("button", { name: "Switch to this scene" })).not.toBeInTheDocument();

    const pub = await card("The Pub");
    fireEvent.click(within(pub).getByRole("button", { name: "Switch to this scene" }));
    await waitFor(() => expect(pub).toHaveAttribute("data-active", "true"));
    expect(shop).not.toHaveAttribute("data-active");
    expect(s.switches).toEqual(["s2"]);
  });

  it("ends the active Scene from its card", async () => {
    const s = mount(store({ live: { sceneId: "s1" } }));
    const shop = await card("The Shop");
    fireEvent.click(await within(shop).findByRole("button", { name: "End scene" }));
    await waitFor(() => expect(shop).not.toHaveAttribute("data-active"));
    expect(s.switches).toEqual([""]);
  });

  it("offers no switch while no session is live", async () => {
    mount();
    const pub = await card("The Pub");
    await act(async () => {});
    expect(within(pub).queryByRole("button", { name: "Switch to this scene" })).not.toBeInTheDocument();
  });

  it("says when a switch was refused", async () => {
    const errSpy = vi.spyOn(toast, "error");
    mount(
      store({
        live: { sceneId: "" },
        failSetScene: new ConnectError("not confirmed", Code.Unavailable, {
          "Glyphoxa-Error-Reason": "control_pending",
        }),
      }),
    );
    const pub = await card("The Pub");
    fireEvent.click(await within(pub).findByRole("button", { name: "Switch to this scene" }));
    await waitFor(() =>
      expect(errSpy).toHaveBeenCalledWith("The scene switch was not confirmed yet. It may still take effect."),
    );
    errSpy.mockRestore();
  });
});

describe("ScenesPanel edit and delete", () => {
  it("edits a Scene's name, note and line-up", async () => {
    const s = mount();
    const shop = await card("The Shop");
    fireEvent.click(within(shop).getByRole("button", { name: "Edit The Shop" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit scene" });
    expect(within(dialog).getByLabelText(/^Name/)).toHaveValue("The Shop");
    expect(within(dialog).getByRole("checkbox", { name: "Bart" })).toBeChecked();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "The Old Shop" } });
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Bart" }));
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Mira" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));

    const renamed = await card("The Old Shop");
    expect(within(renamed).getByRole("list", { name: "NPCs in The Old Shop" })).toHaveTextContent("Mira");
    expect(s.updates).toEqual([
      { id: "s1", name: "The Old Shop", note: "Dusty shelves, a bell over the door.", agentIds: ["a2"] },
    ]);
  });

  it("deletes a Scene only once the GM confirms", async () => {
    const s = mount();
    const pub = await card("The Pub");
    fireEvent.click(within(pub).getByRole("button", { name: "Delete The Pub" }));
    const ask = await screen.findByRole("alertdialog", { name: "Delete the scene The Pub?" });
    expect(s.deletes).toEqual([]);
    fireEvent.click(within(ask).getByRole("button", { name: "Delete scene" }));
    await waitFor(() => expect(screen.queryByRole("heading", { name: "The Pub" })).not.toBeInTheDocument());
    expect(s.deletes).toEqual(["s2"]);
  });
});

describe("ScenesPanel when a Scene is gone", () => {
  it("says so on a refused switch and stops offering the Scene", async () => {
    const errSpy = vi.spyOn(toast, "error");
    const s = mount(store({ live: { sceneId: "" } }));
    const pub = await card("The Pub");
    const go = await within(pub).findByRole("button", { name: "Switch to this scene" });
    // Deleted elsewhere since this list was read.
    s.scenes.splice(
      s.scenes.findIndex((x) => x.id === "s2"),
      1,
    );
    fireEvent.click(go);
    await waitFor(() => expect(errSpy).toHaveBeenCalledWith("That scene no longer exists."));
    await waitFor(() => expect(screen.queryByRole("heading", { name: "The Pub" })).not.toBeInTheDocument());
    errSpy.mockRestore();
  });

  it("says so in the edit dialog and reads the list again", async () => {
    const s = mount(
      store({
        failUpdate: new ConnectError("scene not found", Code.NotFound, { "Glyphoxa-Error-Reason": "scene_not_found" }),
      }),
    );
    const shop = await card("The Shop");
    fireEvent.click(within(shop).getByRole("button", { name: "Edit The Shop" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit scene" });
    const before = s.reads.scenes;
    fireEvent.click(await within(dialog).findByRole("button", { name: "Save" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("That scene no longer exists.");
    await waitFor(() => expect(s.reads.scenes).toBeGreaterThan(before));
  });
});

// The dialog can only vouch for a line-up it can draw: ids the roster does not
// hold are dropped on save, so a roster that is not there yet must not be
// taken for an empty cast.
describe("ScenesPanel dialog without the roster", () => {
  it("holds the save until the roster has loaded, and then keeps the line-up", async () => {
    let release = () => {};
    const s = mount(store({ holdRoster: new Promise<void>((r) => (release = r)) }));
    const pub = await card("The Pub");
    fireEvent.click(within(pub).getByRole("button", { name: "Edit The Pub" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit scene" });
    expect(within(dialog).getByText("Loading the cast…")).toBeInTheDocument();
    const save = within(dialog).getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    // Enter in the name field submits the form past a disabled button.
    fireEvent.submit(dialog.querySelector("form")!);
    await act(async () => {});
    expect(s.updates).toEqual([]);

    await act(async () => release());
    expect(await within(dialog).findByRole("checkbox", { name: "Mira" })).toBeChecked();
    expect(within(dialog).getByRole("checkbox", { name: "Bart" })).toBeChecked();
    await waitFor(() => expect(save).toBeEnabled());
    fireEvent.click(save);
    await waitFor(() => expect(s.updates).toEqual([{ id: "s2", name: "The Pub", note: "", agentIds: ["a1", "a2"] }]));
  });

  it("says the cast could not be loaded, offers a retry, and saves nothing until it is there", async () => {
    let down = true;
    const s = mount(store({ rosterDown: () => down }), {}, noRetryClient());
    const pub = await card("The Pub");
    fireEvent.click(within(pub).getByRole("button", { name: "Edit The Pub" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit scene" });
    expect(await within(dialog).findByText("Couldn't load the cast")).toBeInTheDocument();
    expect(within(dialog).getByText(/can't be saved without it/i)).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Save" })).toBeDisabled();
    fireEvent.submit(dialog.querySelector("form")!);
    await act(async () => {});
    expect(s.updates).toEqual([]);

    down = false;
    fireEvent.click(within(dialog).getByRole("button", { name: /try again/i }));
    expect(await within(dialog).findByRole("checkbox", { name: "Mira" })).toBeChecked();
    fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(s.updates).toEqual([{ id: "s2", name: "The Pub", note: "", agentIds: ["a1", "a2"] }]));
  });
});

describe("ScenesPanel backdrop linking", () => {
  const MAPS: MapRow[] = [
    { id: "m1", name: "Saltmarsh Town", hasImage: true },
    { id: "m2", name: "Blank Sketch", hasImage: false },
  ];
  const NODES: NodeRow[] = [
    { id: "n-npc", name: "Bart the Smith", nodeType: NodeType.NPC, hasPortrait: true },
    { id: "n-loc", name: "The Yawning Portal", nodeType: NodeType.LOCATION, hasPortrait: true },
    { id: "n-no-img", name: "Unillustrated Alley", nodeType: NodeType.LOCATION, hasPortrait: false },
  ];

  it("links a Map with image, shows preview in SceneDialog and thumbnail on SceneCard, and clears back to None", async () => {
    const s = mount(store({ maps: MAPS, nodes: NODES }));
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Harbour Pier" } });

    // Open backdrop combobox: maps with images + Location nodes first + other portrait nodes; excludes imageless entries.
    fireEvent.click(within(dialog).getByRole("button", { name: /backdrop image/i }));
    const options = await within(dialog).findAllByRole("option");
    expect(options.map((o) => o.textContent)).toEqual([
      "None",
      "Saltmarsh Town (Map)",
      "The Yawning Portal (Location)",
      "Bart the Smith (Wiki)",
    ]);

    fireEvent.click(within(dialog).getByRole("option", { name: "Saltmarsh Town (Map)" }));
    const preview = within(dialog).getByTestId("scene-backdrop-preview");
    expect(preview.querySelector("img")).toHaveAttribute("src", "/api/v1/maps/m1/image?v=0");

    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    const createdCard = await card("Harbour Pier");
    const thumb = within(createdCard).getByTestId("scene-card-backdrop");
    expect(thumb.querySelector("img")).toHaveAttribute("src", "/api/v1/scenes/s3/backdrop?v=rev1");
    expect(s.creates[0]?.backdropMapId).toBe("m1");
    expect(s.creates[0]?.backdropNodeId).toBeUndefined();

    // Edit and switch to a Wiki Location portrait, then clear back to None.
    fireEvent.click(within(createdCard).getByRole("button", { name: "Edit Harbour Pier" }));
    const editDialog = await screen.findByRole("dialog", { name: "Edit scene" });
    fireEvent.click(within(editDialog).getByRole("button", { name: "Clear backdrop" }));
    expect(within(editDialog).queryByTestId("scene-backdrop-preview")).not.toBeInTheDocument();

    fireEvent.click(within(editDialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(within(await card("Harbour Pier")).queryByTestId("scene-card-backdrop")).not.toBeInTheDocument();
  });

  it("links a Wiki Location portrait and hides card thumbnail gracefully on img error", async () => {
    const s = mount(store({ maps: MAPS, nodes: NODES }));
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Taproom" } });
    fireEvent.click(within(dialog).getByRole("button", { name: /backdrop image/i }));
    fireEvent.click(await within(dialog).findByRole("option", { name: "The Yawning Portal (Location)" }));
    expect(within(dialog).getByTestId("scene-backdrop-preview").querySelector("img")).toHaveAttribute(
      "src",
      "/api/v1/knowledge/nodes/n-loc/portrait?v=0",
    );
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));

    const taproom = await card("Taproom");
    expect(s.creates[0]?.backdropNodeId).toBe("n-loc");
    const img = within(taproom).getByTestId("scene-card-backdrop").querySelector("img")!;
    fireEvent.error(img);
    expect(within(taproom).queryByTestId("scene-card-backdrop")).not.toBeInTheDocument();
  });

  it("surfaces scene_backdrop_invalid refusal cleanly inside SceneDialog", async () => {
    mount(
      store({
        maps: MAPS,
        failCreate: new ConnectError("map gone", Code.InvalidArgument, {
          "Glyphoxa-Error-Reason": "scene_backdrop_invalid",
        }),
      }),
    );
    const dialog = await openNew();
    fireEvent.change(within(dialog).getByLabelText(/^Name/), { target: { value: "Stale Backdrop" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Create scene" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      /linked backdrop image no longer exists/i,
    );
  });

  it("shows loading label instead of unavailable while editing a Scene whose linked Map is still loading", async () => {
    let releaseMaps = () => {};
    mount(
      store({
        scenes: [
          {
            id: "s1",
            name: "The Shop",
            note: "",
            agentIds: ["a1"],
            backdropMapId: "m1",
            hasBackdrop: true,
            backdropRev: "r1",
          },
        ],
        maps: MAPS,
        holdMaps: new Promise<void>((r) => (releaseMaps = r)),
      }),
    );
    const shop = await card("The Shop");
    fireEvent.click(within(shop).getByRole("button", { name: "Edit The Shop" }));
    const dialog = await screen.findByRole("dialog", { name: "Edit scene" });
    const trigger = within(dialog).getByRole("button", { name: /backdrop image/i });
    expect(trigger).toHaveTextContent("Loading maps and wiki portraits…");
    expect(trigger).not.toHaveTextContent(/unavailable/i);

    await act(async () => releaseMaps());
    await waitFor(() => expect(trigger).toHaveTextContent("Saltmarsh Town (Map)"));
  });
});
