import { describe, it, expect, vi } from "vitest";
import { render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create, type MessageInitShape } from "@bufbuild/protobuf";

import {
  CampaignService,
  CharacterSchema,
  ListCharactersResponseSchema,
  ListDiscordVoiceMembersResponseSchema,
  ListNodesResponseSchema,
  ListVoicesResponseSchema,
  NodeSchema,
  NodeType,
  SetCharacterNodeResponseSchema,
  SetCharacterProfileResponseSchema,
  SetCharacterStandInResponseSchema,
  VoiceSchema,
  VoiceService,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { CampaignScreenProvider } from "./campaignContext";
import { PlayersPanel } from "./PlayersPanel";

// The Players view's "Stand-in" fieldset (ADR-0066): the GM picks the voice and
// links the wiki entry, but consent and the Player Profile are the PLAYER's
// once that player has an account. The server holds those rails; these pin
// that the GM is not offered what it would refuse, and that a save sends only
// what the GM actually changed — an untouched consent switch must never write
// consent.

type StandInCall = { id: string; voice: string | undefined; consent: boolean | undefined };

type Opts = {
  /** Fields of the one Character on the table. */
  character?: MessageInitShape<typeof CharacterSchema>;
  /** SetCharacterNode is refused with this. */
  refuseNode?: ConnectError;
};

function mockTransport(opts: Opts = {}) {
  const kira = create(CharacterSchema, {
    id: "ch-1",
    name: "Kira",
    discordUserId: "111111111111111111",
    nodeId: "n-kira",
    ...opts.character,
  });
  const characters = [kira];
  const nodes = [
    create(NodeSchema, {
      id: "n-kira",
      nodeType: NodeType.CHARACTER,
      name: "Kira",
      body: "Speaks softly.",
      characterId: kira.nodeId === "n-kira" ? "ch-1" : "",
    }),
    // Unlinked character entries the GM may link…
    create(NodeSchema, { id: "n-zed", nodeType: NodeType.CHARACTER, name: "Zed" }),
    create(NodeSchema, { id: "n-kira-old", nodeType: NodeType.CHARACTER, name: "kira" }),
    // …and what they may not: another Character's entry, and a non-character one.
    create(NodeSchema, { id: "n-bram", nodeType: NodeType.CHARACTER, name: "Bram", characterId: "ch-9" }),
    create(NodeSchema, { id: "n-inn", nodeType: NodeType.LOCATION, name: "Kira's Inn" }),
  ];
  const standInCalls: StandInCall[] = [];
  const profileCalls: { id: string; profile: string }[] = [];
  const nodeCalls: { id: string; nodeId: string }[] = [];

  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      listCharacters: () => create(ListCharactersResponseSchema, { characters }),
      listDiscordVoiceMembers: () => create(ListDiscordVoiceMembersResponseSchema, { members: [] }),
      listNodes: () => create(ListNodesResponseSchema, { nodes }),
      setCharacterStandIn: (req) => {
        standInCalls.push({ id: req.id, voice: req.voice, consent: req.consent });
        if (req.voice !== undefined) kira.standinVoice = req.voice;
        if (req.consent !== undefined) {
          kira.standinConsent = req.consent;
          kira.standinConsentBy = req.consent ? "gm" : "";
          kira.standinAllowed = req.consent;
        }
        return create(SetCharacterStandInResponseSchema, { character: kira });
      },
      setCharacterProfile: (req) => {
        profileCalls.push({ id: req.id, profile: req.profile });
        nodes[0].body = req.profile;
        return create(SetCharacterProfileResponseSchema, { character: kira });
      },
      setCharacterNode: (req) => {
        nodeCalls.push({ id: req.id, nodeId: req.nodeId });
        if (opts.refuseNode) throw opts.refuseNode;
        kira.nodeId = req.nodeId || "n-new";
        return create(SetCharacterNodeResponseSchema, { character: kira });
      },
    });
    service(VoiceService, {
      listVoices: () =>
        create(ListVoicesResponseSchema, {
          voices: [
            create(VoiceSchema, { voiceId: "rachel", name: "Rachel", language: "en", label: "ElevenLabs · Rachel" }),
            create(VoiceSchema, { voiceId: "marcus", name: "Marcus", language: "en", label: "ElevenLabs · Marcus" }),
          ],
        }),
    });
  });
  return { transport, kira, standInCalls, profileCalls, nodeCalls };
}

async function openKira(opts: Opts = {}) {
  const ctx = mockTransport(opts);
  const openNode = vi.fn();
  const queryClient = makeQueryClient();
  queryClient.setDefaultOptions({ queries: { retry: false } });
  render(
    <Providers transport={ctx.transport} queryClient={queryClient}>
      <CampaignScreenProvider
        value={{ campaign: undefined, roster: [], openNode, openAgent: () => {}, openView: () => {} }}
      >
        <PlayersPanel />
      </CampaignScreenProvider>
    </Providers>,
  );
  fireEvent.click(await screen.findByText("Kira"));
  const fieldset = await screen.findByRole("group", { name: "Stand-in" });
  return { ...ctx, openNode, fieldset };
}

const consent = () => screen.getByRole("switch", { name: "The player agrees to a stand-in" });
const saveStandIn = () => screen.getByRole("button", { name: "Save stand-in" });
const row = () => document.querySelector(".gx-players__row") as HTMLElement;

describe("Players: stand-in readiness", () => {
  it("says on the row what is still missing, and when nothing is", async () => {
    await openKira();
    // One chip on the row: the first thing to sort out.
    expect(row()).toHaveTextContent("Stand-in: no consent");
    expect(row()).not.toHaveTextContent("Stand-in: no voice");
  });

  it("names every blocker in the fieldset", async () => {
    const { fieldset } = await openKira({ character: { nodeId: "" } });
    expect(fieldset).toHaveTextContent("Stand-in: no consent");
    expect(fieldset).toHaveTextContent("Stand-in: no voice");
    expect(fieldset).toHaveTextContent("Stand-in: no wiki entry");
  });

  it("reads ready once consent counts, a voice is picked and an entry is linked", async () => {
    const { fieldset } = await openKira({
      character: { standinConsent: true, standinConsentBy: "player", standinAllowed: true, standinVoice: "rachel", playerHasAccount: true },
    });
    expect(row()).toHaveTextContent("Stand-in ready");
    expect(fieldset).toHaveTextContent("Stand-in ready");
    expect(fieldset).not.toHaveTextContent("Stand-in: no");
  });
});

describe("Players: stand-in consent", () => {
  it("is not the GM's to give for a player who has an account", async () => {
    const { fieldset } = await openKira({ character: { playerHasAccount: true } });
    expect(consent()).toBeDisabled();
    expect(consent()).not.toBeChecked();
    expect(fieldset).toHaveTextContent("This player decides this under My character.");
  });

  it("is the GM's to give for the Character they play themselves", async () => {
    const { standInCalls, fieldset } = await openKira({ character: { playerHasAccount: true, isOwn: true } });
    expect(consent()).toBeEnabled();
    expect(fieldset).toHaveTextContent("This is your own Character, so the choice is yours.");
    expect(fieldset).not.toHaveTextContent("This player decides this under My character.");
    fireEvent.click(consent());
    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toEqual([{ id: "ch-1", voice: undefined, consent: true }]));
  });

  it("can be given on behalf of a player without an account", async () => {
    const { standInCalls, fieldset } = await openKira();
    expect(consent()).toBeEnabled();
    fireEvent.click(consent());
    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toEqual([{ id: "ch-1", voice: undefined, consent: true }]));
    expect(await within(fieldset).findByText("Given by you, on the player's behalf.")).toBeInTheDocument();
  });

  it("can always be switched off, whoever gave it", async () => {
    const { standInCalls, fieldset } = await openKira({
      character: { playerHasAccount: true, standinConsent: true, standinConsentBy: "player", standinAllowed: true },
    });
    expect(fieldset).toHaveTextContent("Given by the player.");
    expect(consent()).toBeChecked();
    expect(consent()).toBeEnabled();
    fireEvent.click(consent());
    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toEqual([{ id: "ch-1", voice: undefined, consent: false }]));
  });

  it("says when the GM's consent stopped counting because the player now has an account", async () => {
    const { fieldset } = await openKira({
      character: { playerHasAccount: true, standinConsent: true, standinConsentBy: "gm", standinAllowed: false },
    });
    expect(fieldset).toHaveTextContent("Needs the player's own confirmation — they now have an account.");
    expect(fieldset).toHaveTextContent("Stand-in: no consent");
  });

  it("a switch flipped and flipped back is not a change", async () => {
    await openKira();
    fireEvent.click(consent());
    expect(saveStandIn()).toBeEnabled();
    fireEvent.click(consent());
    expect(saveStandIn()).toBeDisabled();
  });
});

describe("Players: stand-in voice", () => {
  it("a voice-only save sends the voice and NO consent", async () => {
    const { standInCalls } = await openKira({
      character: { playerHasAccount: true, standinConsent: true, standinConsentBy: "player", standinAllowed: true },
    });
    expect(saveStandIn()).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Browse voices" }));
    const picker = await screen.findByRole("dialog", { name: "Choose a voice" });
    fireEvent.click(await within(picker).findByRole("button", { name: /^Marcus\b/ }));
    fireEvent.click(within(picker).getByRole("button", { name: "Use this voice" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());

    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toHaveLength(1));
    // `consent` absent on the wire: the server leaves the player's own consent alone.
    expect(standInCalls[0]).toEqual({ id: "ch-1", voice: "marcus", consent: undefined });
    await waitFor(() => expect(row()).toHaveTextContent("Stand-in ready"));
  });
});

describe("Players: the character's wiki entry", () => {
  it("opens the linked entry", async () => {
    const { openNode } = await openKira();
    fireEvent.click(screen.getByRole("button", { name: "Open wiki entry" }));
    expect(openNode).toHaveBeenCalledWith("n-kira");
    expect(screen.queryByRole("button", { name: "Create entry" })).toBeNull();
  });

  it("links an existing unlinked character entry — same-named first — after saying what that means", async () => {
    const { nodeCalls } = await openKira({ character: { nodeId: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Link existing entry…" }));
    const picker = await screen.findByRole("dialog", { name: "Link a wiki entry to Kira" });
    // Only unlinked character entries, the one carrying the Character's name first.
    expect(within(picker).getAllByRole("button", { name: /^(kira|Zed)\b/ }).map((b) => b.textContent)).toEqual([
      expect.stringContaining("kira"),
      expect.stringContaining("Zed"),
    ]);
    expect(within(picker).queryByRole("button", { name: /Bram/ })).toBeNull();
    expect(within(picker).queryByRole("button", { name: /Inn/ })).toBeNull();

    fireEvent.click(within(picker).getByRole("button", { name: /^kira\b/ }));
    const confirm = await screen.findByRole("alertdialog");
    expect(confirm).toHaveTextContent(
      "This entry's text becomes the player's profile; only the player can change it afterwards.",
    );
    expect(nodeCalls).toEqual([]);
    fireEvent.click(within(confirm).getByRole("button", { name: "Link entry" }));
    await waitFor(() => expect(nodeCalls).toEqual([{ id: "ch-1", nodeId: "n-kira-old" }]));
    expect(await screen.findByRole("button", { name: "Open wiki entry" })).toBeInTheDocument();
  });

  it("creates an entry by sending no node id", async () => {
    const { nodeCalls } = await openKira({ character: { nodeId: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Create entry" }));
    await waitFor(() => expect(nodeCalls).toEqual([{ id: "ch-1", nodeId: "" }]));
    expect(await screen.findByRole("button", { name: "Open wiki entry" })).toBeInTheDocument();
  });

  it("says what to do when an entry of that name already exists", async () => {
    const { fieldset } = await openKira({
      character: { nodeId: "" },
      refuseNode: new ConnectError("SERVER ENGLISH", Code.FailedPrecondition, {
        "Glyphoxa-Error-Reason": "character_entry_name_taken",
      }),
    });
    fireEvent.click(screen.getByRole("button", { name: "Create entry" }));
    expect(await within(fieldset).findByRole("alert")).toHaveTextContent(
      "An entry with this name exists — link it or rename it.",
    );
    expect(fieldset).not.toHaveTextContent("SERVER ENGLISH");
  });
});

describe("Players: the player profile", () => {
  it("the GM writes it for a player without an account", async () => {
    const { profileCalls } = await openKira();
    const box = await screen.findByRole("textbox", { name: "Player profile" });
    expect(box).toHaveValue("Speaks softly.");
    fireEvent.change(box, { target: { value: "Speaks softly. Hates boats." } });
    fireEvent.click(screen.getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(profileCalls).toEqual([{ id: "ch-1", profile: "Speaks softly. Hates boats." }]));
  });

  it("is read-only once the player has an account — the GM may only clear it", async () => {
    const { profileCalls, fieldset } = await openKira({ character: { playerHasAccount: true } });
    expect(await within(fieldset).findByText("Speaks softly.")).toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: "Player profile" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Save profile" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Clear profile" }));
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Clear profile" }));
    await waitFor(() => expect(profileCalls).toEqual([{ id: "ch-1", profile: "" }]));
  });

  it("stays editable for the GM's own Character, account or not", async () => {
    await openKira({ character: { playerHasAccount: true, isOwn: true } });
    expect(await screen.findByRole("textbox", { name: "Player profile" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save profile" })).toBeInTheDocument();
  });

  it("has nowhere to live without a wiki entry", async () => {
    const { fieldset } = await openKira({ character: { nodeId: "" } });
    expect(screen.queryByRole("textbox", { name: "Player profile" })).toBeNull();
    expect(fieldset).toHaveTextContent(/Link or create a wiki entry first/);
  });
});
