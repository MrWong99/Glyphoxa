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
