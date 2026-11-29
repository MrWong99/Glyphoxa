import { describe, it, expect, vi } from "vitest";
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create, type MessageInitShape } from "@bufbuild/protobuf";

import {
  CampaignService,
  CharacterSchema,
  CreateCharacterResponseSchema,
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
  /** ListNodes fails. */
  failNodes?: boolean;
  /** ListNodes never answers. */
  hangNodes?: boolean;
};

function mockTransport(opts: Opts = {}) {
  const kira = create(CharacterSchema, {
    id: "ch-1",
    name: "Kira",
    discordUserId: "111111111111111111",
    nodeId: "n-kira",
    ...opts.character,
  });
  // The server's rule (linked AND NOT gm_private), unless a test says otherwise.
  if (opts.character?.entryReadable === undefined) kira.entryReadable = kira.nodeId !== "";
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
    // An NPC's voiced entry: a `character` entry no Character holds, but an Agent's.
    create(NodeSchema, { id: "n-marta", nodeType: NodeType.CHARACTER, name: "Old Marta", agentId: "a-1" }),
    // A GM-only entry that already has text: linking it would hand that text to the player.
    create(NodeSchema, {
      id: "n-heir",
      nodeType: NodeType.CHARACTER,
      name: "The Lost Heir",
      body: "Do not tell the player.",
      gmPrivate: true,
    }),
  ];
  let nodeReads = 0;
  // A test parks the entry reads here to look at the screen while one is in flight.
  const nodesGate: { hold?: Promise<void> } = {};
  const standInCalls: StandInCall[] = [];
  const profileCalls: { id: string; profile: string }[] = [];
  const nodeCalls: { id: string; nodeId: string }[] = [];

  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      listCharacters: () => create(ListCharactersResponseSchema, { characters }),
      listDiscordVoiceMembers: () => create(ListDiscordVoiceMembersResponseSchema, { members: [] }),
      listNodes: async () => {
        nodeReads++;
        if (opts.hangNodes) await new Promise(() => {});
        await nodesGate.hold;
        if (opts.failNodes) throw new ConnectError("db is down", Code.Unavailable);
        return create(ListNodesResponseSchema, { nodes });
      },
      // CreateCharacter settles the Character's wiki entry in the same call.
      createCharacter: (req) => {
        const character = create(CharacterSchema, {
          id: "ch-2",
          name: req.name,
          discordUserId: req.discordUserId,
          nodeId: "n-created",
        });
        characters.push(character);
        nodes.push(
          create(NodeSchema, { id: "n-created", nodeType: NodeType.CHARACTER, name: req.name, characterId: "ch-2" }),
        );
        return create(CreateCharacterResponseSchema, { character });
      },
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
  return { transport, kira, standInCalls, profileCalls, nodeCalls, nodesGate, nodeReads: () => nodeReads };
}

async function openKira(opts: Opts = {}) {
  const ctx = mockTransport(opts);
  const openNode = vi.fn();
  const openView = vi.fn();
  const queryClient = makeQueryClient();
  // Keep the app's staleTime: a fresh cache that is NOT re-read on mount is
  // exactly what the invalidation tests below are about.
  queryClient.setDefaultOptions({ queries: { ...queryClient.getDefaultOptions().queries, retry: false } });
  render(
    <Providers transport={ctx.transport} queryClient={queryClient}>
      <CampaignScreenProvider
        value={{ campaign: undefined, roster: [], openNode, openAgent: () => {}, openView }}
      >
        <PlayersPanel />
      </CampaignScreenProvider>
    </Providers>,
  );
  fireEvent.click(await screen.findByText("Kira"));
  const fieldset = await screen.findByRole("group", { name: "Stand-in" });
  // What a window-focus refetch does once the list has gone stale.
  const refetchCharacters = () => act(() => queryClient.invalidateQueries());
  return { ...ctx, openNode, openView, fieldset, refetchCharacters };
}

async function pickVoice(name: RegExp) {
  fireEvent.click(screen.getByRole("button", { name: "Browse voices" }));
  const picker = await screen.findByRole("dialog", { name: "Choose a voice" });
  fireEvent.click(await within(picker).findByRole("button", { name }));
  fireEvent.click(within(picker).getByRole("button", { name: "Use this voice" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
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

  it("is not ready while the linked entry is GM-only: a stand-in cannot read it", async () => {
    const { fieldset } = await openKira({
      character: { standinConsent: true, standinAllowed: true, standinVoice: "rachel", entryReadable: false },
    });
    expect(row()).toHaveTextContent("Stand-in: wiki entry is GM-only");
    expect(row()).not.toHaveTextContent("Stand-in ready");
    expect(within(fieldset).getByText(/make it visible to players/)).toBeInTheDocument();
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

  // The editor stays open while the GM asks the player in Discord; the list is
  // re-read on window focus. The switch must follow the player's answer, and a
  // Save for something else must not send a consent the GM never chose.
  it("follows the player's own consent given while the editor is open, and a voice save leaves it alone", async () => {
    const { kira, standInCalls, fieldset, refetchCharacters } = await openKira({
      character: { playerHasAccount: true },
    });
    expect(consent()).not.toBeChecked();

    // The player switches consent on under My character.
    kira.standinConsent = true;
    kira.standinConsentBy = "player";
    kira.standinAllowed = true;
    await refetchCharacters();
    await within(fieldset).findByText("Given by the player.");

    expect(consent()).toBeChecked();
    // Nothing was edited here: no Save on offer.
    expect(saveStandIn()).toBeDisabled();

    await pickVoice(/^Marcus\b/);
    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toHaveLength(1));
    expect(standInCalls[0]).toEqual({ id: "ch-1", voice: "marcus", consent: undefined });
  });

  it("follows the player's withdrawal while the editor is open, and a voice save does not give it back", async () => {
    const { kira, standInCalls, fieldset, refetchCharacters } = await openKira({
      character: { playerHasAccount: true, standinConsent: true, standinConsentBy: "player", standinAllowed: true },
    });
    expect(consent()).toBeChecked();

    kira.standinConsent = false;
    kira.standinConsentBy = "";
    kira.standinAllowed = false;
    await refetchCharacters();
    await waitFor(() => expect(fieldset).not.toHaveTextContent("Given by the player."));

    expect(consent()).not.toBeChecked();
    expect(saveStandIn()).toBeDisabled();

    await pickVoice(/^Marcus\b/);
    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toHaveLength(1));
    expect(standInCalls[0]).toEqual({ id: "ch-1", voice: "marcus", consent: undefined });
  });

  it("drops the GM's unsaved flip when the player decides in the meantime", async () => {
    // The GM gave consent for a player without an account, then flips it off
    // without saving; meanwhile it is withdrawn elsewhere.
    const { kira, standInCalls, fieldset, refetchCharacters } = await openKira({
      character: { standinConsent: true, standinConsentBy: "gm", standinAllowed: true },
    });
    fireEvent.click(consent());
    expect(consent()).not.toBeChecked();
    expect(saveStandIn()).toBeEnabled();

    kira.standinConsent = false;
    kira.standinConsentBy = "";
    kira.standinAllowed = false;
    await refetchCharacters();
    await waitFor(() => expect(fieldset).toHaveTextContent("Stand-in: no consent"));
    // The stored value is what the GM wanted: nothing left to save.
    expect(saveStandIn()).toBeDisabled();
    expect(standInCalls).toEqual([]);
  });

  it("drops the GM's unsaved flip even when the stored consent ends where it began", async () => {
    // Given on the player's behalf; the GM flips it off without saving. In
    // another tab it is withdrawn and then given again: stored is back to ON,
    // which is NOT what the draft says. The draft was made against a value
    // that has moved since, so it must not survive to withdraw the new consent.
    const { kira, standInCalls, fieldset, refetchCharacters } = await openKira({
      character: { standinConsent: true, standinConsentBy: "gm", standinAllowed: true },
    });
    fireEvent.click(consent());
    expect(consent()).not.toBeChecked();

    kira.standinConsent = false;
    kira.standinConsentBy = "";
    kira.standinAllowed = false;
    await refetchCharacters();
    await waitFor(() => expect(fieldset).toHaveTextContent("Stand-in: no consent"));

    kira.standinConsent = true;
    kira.standinConsentBy = "gm";
    kira.standinAllowed = true;
    await refetchCharacters();
    await waitFor(() => expect(fieldset).not.toHaveTextContent("Stand-in: no consent"));

    expect(consent()).toBeChecked();
    expect(saveStandIn()).toBeDisabled();

    await pickVoice(/^Marcus\b/);
    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toHaveLength(1));
    expect(standInCalls[0]).toEqual({ id: "ch-1", voice: "marcus", consent: undefined });
  });

  it("drops an unsaved consent the GM may no longer give: the player now has an account", async () => {
    // No account yet, so the GM flips consent on — and has not saved when the
    // player signs in (or the Character is rebound to an account holder).
    const { kira, standInCalls, fieldset, refetchCharacters } = await openKira();
    fireEvent.click(consent());
    expect(consent()).toBeChecked();
    expect(saveStandIn()).toBeEnabled();

    kira.playerHasAccount = true;
    await refetchCharacters();
    await within(fieldset).findByText("This player decides this under My character.");

    // The switch is locked now, so a draft left on it could never be undone
    // and every Save would be refused whole.
    expect(consent()).toBeDisabled();
    expect(consent()).not.toBeChecked();
    expect(saveStandIn()).toBeDisabled();

    await pickVoice(/^Marcus\b/);
    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toHaveLength(1));
    expect(standInCalls[0]).toEqual({ id: "ch-1", voice: "marcus", consent: undefined });
  });

  it("points at Sharing for a player who has an account: My character only exists for a guest", async () => {
    const { fieldset, openView } = await openKira({ character: { playerHasAccount: true } });
    expect(fieldset).toHaveTextContent(
      "They only see My character once this campaign is shared with them — if they can't find it, add them under Sharing.",
    );
    fireEvent.click(within(fieldset).getByRole("button", { name: "Open Sharing" }));
    expect(openView).toHaveBeenCalledWith("sharing");
  });

  it("does not send the GM to Sharing for a player the campaign is already shared with", async () => {
    const { fieldset } = await openKira({ character: { playerHasAccount: true, playerIsGuest: true } });
    expect(within(fieldset).getByText("This player decides this under My character.")).toBeInTheDocument();
    expect(within(fieldset).queryByRole("button", { name: "Open Sharing" })).toBeNull();
  });

  it("does not send the GM to Sharing for a player without an account", async () => {
    const { fieldset } = await openKira();
    expect(within(fieldset).queryByRole("button", { name: "Open Sharing" })).toBeNull();
  });

  it("does not send the GM to Sharing for their own Character: they are no guest of their own campaign", async () => {
    const { fieldset } = await openKira({ character: { playerHasAccount: true, isOwn: true } });
    expect(fieldset).toHaveTextContent("This is your own Character, so the choice is yours.");
    expect(within(fieldset).queryByRole("button", { name: "Open Sharing" })).toBeNull();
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
    await pickVoice(/^Marcus\b/);

    fireEvent.click(saveStandIn());
    await waitFor(() => expect(standInCalls).toHaveLength(1));
    // `consent` absent on the wire: the server leaves the player's own consent alone.
    expect(standInCalls[0]).toEqual({ id: "ch-1", voice: "marcus", consent: undefined });
    await waitFor(() => expect(row()).toHaveTextContent("Stand-in ready"));
  });

  it("drops the GM's unsaved pick when the stored voice moves to another one", async () => {
    const { kira, standInCalls, fieldset, refetchCharacters } = await openKira();
    await pickVoice(/^Marcus\b/);
    expect(fieldset).toHaveTextContent("ElevenLabs · Marcus");
    expect(saveStandIn()).toBeEnabled();

    // Saved from another tab: a different voice than the one drafted here.
    kira.standinVoice = "rachel";
    await refetchCharacters();
    await waitFor(() => expect(fieldset).toHaveTextContent("ElevenLabs · Rachel"));

    expect(fieldset).not.toHaveTextContent("ElevenLabs · Marcus");
    expect(saveStandIn()).toBeDisabled();
    expect(standInCalls).toEqual([]);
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
    // An NPC's voiced entry is not a Player Character's entry.
    expect(within(picker).queryByRole("button", { name: /Marta/ })).toBeNull();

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

  it("does not offer a GM-only entry that already has text: it would become the player's page", async () => {
    await openKira({ character: { nodeId: "" } });
    fireEvent.click(screen.getByRole("button", { name: "Link existing entry…" }));
    const picker = await screen.findByRole("dialog", { name: "Link a wiki entry to Kira" });
    expect(await within(picker).findByRole("button", { name: "The Lost Heir" })).toBeDisabled();
    expect(within(picker).getByText(/GM-only with text — can't be linked/)).toBeInTheDocument();
    expect(within(picker).getByRole("button", { name: "Zed" })).toBeEnabled();
  });

  it("says why the server refused to link a GM-only entry with text", async () => {
    await openKira({
      character: { nodeId: "" },
      refuseNode: new ConnectError("refused", Code.FailedPrecondition, {
        "Glyphoxa-Error-Reason": "character_node_private_text",
      }),
    });
    fireEvent.click(screen.getByRole("button", { name: "Create entry" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "This entry is GM-only and already has text, which would become the player's profile.",
    );
  });

  it("does not claim there is nothing to link while the entries are still loading", async () => {
    await openKira({ character: { nodeId: "" }, hangNodes: true });
    fireEvent.click(screen.getByRole("button", { name: "Link existing entry…" }));
    const picker = await screen.findByRole("dialog", { name: "Link a wiki entry to Kira" });
    expect(picker).not.toHaveTextContent("There is no unlinked character entry.");
    expect(within(picker).getByRole("status")).toBeInTheDocument();
  });

  it("says the entries could not be loaded, with a retry, rather than that there are none", async () => {
    const { nodeReads } = await openKira({ character: { nodeId: "" }, failNodes: true });
    fireEvent.click(screen.getByRole("button", { name: "Link existing entry…" }));
    const picker = await screen.findByRole("dialog", { name: "Link a wiki entry to Kira" });
    const retry = await within(picker).findByRole("button", { name: "Try again" });
    expect(picker).not.toHaveTextContent("There is no unlinked character entry.");
    const before = nodeReads();
    fireEvent.click(retry);
    await waitFor(() => expect(nodeReads()).toBeGreaterThan(before));
  });

  it("shows a new Character's profile at once: creating it also created its wiki entry", async () => {
    const { nodesGate } = await openKira();
    // The entry list is cached and fresh — exactly when a re-read is skipped.
    expect(await screen.findByRole("textbox", { name: "Player profile" })).toHaveValue("Speaks softly.");

    fireEvent.click(screen.getByRole("button", { name: "Add player" }));
    fireEvent.change(screen.getByLabelText("Character name"), { target: { value: "Bram" } });
    fireEvent.change(screen.getByLabelText("Discord user ID"), { target: { value: "222222222222222222" } });
    // The re-read of the entries that creating starts is held in flight.
    let release = () => {};
    nodesGate.hold = new Promise<void>((resolve) => (release = resolve));
    fireEvent.click(screen.getByRole("button", { name: "Create player" }));

    // The new Character's editor is open on a list from before its entry
    // existed: that is "still reading", not "couldn't be loaded".
    const fieldset = await screen.findByRole("group", { name: "Stand-in" });
    await waitFor(() => expect(screen.queryByRole("textbox", { name: "Player profile" })).toBeNull());
    const entry = fieldset.querySelector(".gx-standin__entry") as HTMLElement;
    expect(within(entry).getByRole("status", { name: "Loading…" })).toBeInTheDocument();
    expect(screen.queryByText(/The profile couldn't be loaded/)).toBeNull();

    release();
    await waitFor(() => expect(screen.getByRole("textbox", { name: "Player profile" })).toHaveValue(""));
    expect(screen.queryByText(/The profile couldn't be loaded/)).toBeNull();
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
