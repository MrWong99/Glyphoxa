import { describe, it, expect } from "vitest";
import { render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  CampaignService,
  CharacterJournalEntrySchema,
  DeleteMyJournalEntryResponseSchema,
  GetMyCharacterResponseSchema,
  GuestWorkspaceSchema,
  MyCharacterSchema,
  SetMyStandInConsentResponseSchema,
  UpdateMyCharacterResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { CurrentUserProvider } from "@/app/currentUser";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav } from "@/app/screenNav";
import { hasUnsavedEdits } from "@/lib/navigationGuard";
import { makeQueryClient } from "@/lib/queryClient";
import { guestUser } from "@/test/guest";
import { Campaign } from "./Campaign";
import { MAX_PROFILE_CHARS, MyCharacterPanel } from "./MyCharacterPanel";

// "My character" (ADR-0066): what a player edits about the Character they
// play. The server resolves WHICH Character from the session — no request here
// carries an id — so these pin what is sent, and that giving consent is its own
// call, never a side effect of saving the form.

const reason = (code: Code, r: string) =>
  new ConnectError("SERVER ENGLISH", code, { "Glyphoxa-Error-Reason": r });

type CharacterInit = MessageInitShape<typeof MyCharacterSchema>;

type Opts = {
  /** The caller's Character; null = the GM has bound none to them. */
  character?: CharacterInit | null;
  /** GetMyCharacter fails until this is flipped. */
  failLoad?: { on: boolean };
  /** UpdateMyCharacter is refused with this. */
  refuseSave?: ConnectError;
  /** GetMyCharacter never answers. */
  hang?: boolean;
};

function mockTransport(opts: Opts = {}) {
  // Kept as plain fields and turned into a message per answer.
  let stored: CharacterInit | undefined =
    opts.character === null
      ? undefined
      : {
          id: "ch-1",
          name: "Kira",
          aliases: ["the Bold"],
          profile: "Speaks softly.",
          hasEntry: true,
          journal: [
            create(CharacterJournalEntrySchema, {
              id: "j-1",
              voiceSessionId: "vs-1",
              sessionStartedAt: timestampFromDate(new Date(Date.UTC(2026, 10, 20, 19, 0))),
              wasAt: "On the pier at Saltmarsh",
              wanted: "To find the smuggler",
              lastDid: "Bribed the harbourmaster",
            }),
          ],
          ...opts.character,
        };
  const character = () => (stored ? create(MyCharacterSchema, stored) : undefined);
  const saves: { name: string; aliases: string[]; profile: string }[] = [];
  const consents: boolean[] = [];
  const deleted: string[] = [];

  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      getMyCharacter: async () => {
        if (opts.hang) await new Promise(() => {});
        if (opts.failLoad?.on) throw new ConnectError("db is down", Code.Unavailable);
        return create(GetMyCharacterResponseSchema, { character: character() });
      },
      updateMyCharacter: (req) => {
        saves.push({ name: req.name, aliases: req.aliases, profile: req.profile });
        if (opts.refuseSave) throw opts.refuseSave;
        stored = { ...stored, name: req.name, aliases: req.aliases, profile: req.profile };
        return create(UpdateMyCharacterResponseSchema, { character: character() });
      },
      setMyStandInConsent: (req) => {
        consents.push(req.consent);
        stored = { ...stored, standinConsent: req.consent, standinConsentBy: req.consent ? "player" : "" };
        return create(SetMyStandInConsentResponseSchema, { character: character() });
      },
      deleteMyJournalEntry: (req) => {
        deleted.push(req.id);
        stored = { ...stored, journal: (character()?.journal ?? []).filter((j) => j.id !== req.id) };
        return create(DeleteMyJournalEntryResponseSchema, {});
      },
    });
  });
  return { transport, saves, consents, deleted };
}

function renderPanel(opts: Opts = {}) {
  const ctx = mockTransport(opts);
  const queryClient = makeQueryClient();
  queryClient.setDefaultOptions({ queries: { retry: false } });
  render(
    <Providers transport={ctx.transport} queryClient={queryClient}>
      <MyCharacterPanel />
    </Providers>,
  );
  return ctx;
}

const profileBox = () => screen.getByRole("textbox", { name: "Profile" });
const consentSwitch = () => screen.getByRole("switch", { name: /Allow an AI stand-in/ });

describe("MyCharacterPanel states", () => {
  it("says it is loading", () => {
    renderPanel({ hang: true });
    expect(screen.getByRole("status", { name: "Loading your character…" })).toBeInTheDocument();
  });

  it("tells a guest with no character bound whom to ask", async () => {
    renderPanel({ character: null });
    expect(await screen.findByText("No character linked yet")).toBeInTheDocument();
    expect(screen.getByText(/Ask your GM to link your Discord account to a character/)).toBeInTheDocument();
    expect(screen.queryByRole("textbox", { name: "Profile" })).toBeNull();
  });

  it("a failed load offers a retry that works", async () => {
    const failLoad = { on: true };
    renderPanel({ failLoad });
    expect(await screen.findByText("Couldn't load your character")).toBeInTheDocument();
    failLoad.on = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(await screen.findByLabelText("Character name")).toHaveValue("Kira");
  });

  it("opens on the character as stored, with the profile's length against the limit", async () => {
    renderPanel();
    expect(await screen.findByLabelText("Character name")).toHaveValue("Kira");
    expect(screen.getByText("the Bold")).toBeInTheDocument();
    expect(profileBox()).toHaveValue("Speaks softly.");
    expect(screen.getByText(`14 / ${MAX_PROFILE_CHARS}`)).toBeInTheDocument();
    expect(MAX_PROFILE_CHARS).toBe(3000);
  });

  it("without a linked wiki entry the profile cannot be written, and says why", async () => {
    renderPanel({ character: { hasEntry: false, profile: "" } });
    await screen.findByLabelText("Character name");
    expect(profileBox()).toBeDisabled();
    expect(screen.getByText("Your GM needs to link a wiki entry first.")).toBeInTheDocument();
    // The name and the aliases are still the player's to change.
    expect(screen.getByLabelText("Character name")).toBeEnabled();
  });
});

describe("MyCharacterPanel save", () => {
  it("saves name, aliases and profile in one call — and never touches consent", async () => {
    const { saves, consents } = renderPanel();
    fireEvent.change(await screen.findByLabelText("Character name"), { target: { value: "Kira Vance" } });
    fireEvent.change(profileBox(), { target: { value: "Speaks softly. Hates boats." } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));

    await waitFor(() =>
      expect(saves).toEqual([
        { name: "Kira Vance", aliases: ["the Bold"], profile: "Speaks softly. Hates boats." },
      ]),
    );
    expect(await screen.findByText("Saved")).toBeInTheDocument();
    expect(consents).toEqual([]);
  });

  it("guards unsaved typing, and is clean again once saved", async () => {
    renderPanel();
    await screen.findByLabelText("Character name");
    expect(hasUnsavedEdits()).toBe(false);
    fireEvent.change(profileBox(), { target: { value: "Something new." } });
    expect(hasUnsavedEdits()).toBe(true);
    expect(screen.getByText("Unsaved changes")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(hasUnsavedEdits()).toBe(false));
  });

  it("is clean after saving an alias that was typed but not entered", async () => {
    const { saves } = renderPanel();
    await screen.findByLabelText("Character name");
    fireEvent.change(screen.getByLabelText("Aliases"), { target: { value: "Kiri" } });
    expect(hasUnsavedEdits()).toBe(true);
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(saves).toEqual([{ name: "Kira", aliases: ["the Bold", "Kiri"], profile: "Speaks softly." }]));
    await waitFor(() => expect(hasUnsavedEdits()).toBe(false));
    // The alias is a chip now, not also text still sitting in the box.
    expect(screen.getByLabelText("Aliases")).toHaveValue("");
    expect(screen.getByRole("button", { name: "Save changes" })).toBeDisabled();
  });

  it("is clean after saving a name with stray spaces: the form takes the stored name", async () => {
    const { saves } = renderPanel();
    fireEvent.change(await screen.findByLabelText("Character name"), { target: { value: "Kira Vance " } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    await waitFor(() => expect(saves).toHaveLength(1));
    await waitFor(() => expect(hasUnsavedEdits()).toBe(false));
    expect(screen.getByLabelText("Character name")).toHaveValue("Kira Vance");
  });

  it("will not send a profile over the limit", async () => {
    const { saves } = renderPanel();
    await screen.findByLabelText("Character name");
    fireEvent.change(profileBox(), { target: { value: "x".repeat(MAX_PROFILE_CHARS + 1) } });
    expect(screen.getByText(`${MAX_PROFILE_CHARS + 1} / ${MAX_PROFILE_CHARS}`)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save changes" })).toBeDisabled();
    expect(saves).toEqual([]);
  });

  it.each([
    [
      "character_name_taken",
      reason(Code.AlreadyExists, "character_name_taken"),
      "Another character in this campaign already has that name.",
    ],
    [
      "character_no_entry",
      reason(Code.FailedPrecondition, "character_no_entry"),
      "Your character has no wiki entry yet, so the profile can't be saved. Ask your GM to link one.",
    ],
    [
      "character_save_too_soon",
      reason(Code.ResourceExhausted, "character_save_too_soon"),
      "You saved a moment ago. Wait a few seconds and try again.",
    ],
  ])("words a refusal by its reason, not the server's English: %s", async (_name, refuseSave, sentence) => {
    renderPanel({ refuseSave });
    fireEvent.change(await screen.findByLabelText("Character name"), { target: { value: "Bram" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(sentence);
    expect(screen.queryByText(/SERVER ENGLISH/)).toBeNull();
    // The typing is still there to fix.
    expect(screen.getByLabelText("Character name")).toHaveValue("Bram");
  });

  it("shows any other failure in the server's words", async () => {
    renderPanel({ refuseSave: new ConnectError("name has a character that is not allowed", Code.InvalidArgument) });
    fireEvent.change(await screen.findByLabelText("Character name"), { target: { value: "K<i>ra" } });
    fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("name has a character that is not allowed");
  });
});

describe("MyCharacterPanel stand-in consent", () => {
  it("explains what consenting means before it is given", async () => {
    renderPanel();
    await screen.findByLabelText("Character name");
    const section = screen.getByRole("region", { name: "Stand-in" });
    expect(section).toHaveTextContent(/an AI voice, never your own/);
    expect(section).toHaveTextContent(/Your GM switches it on for one session at a time/);
    expect(section).toHaveTextContent(/posted in the channel/);
    expect(section).toHaveTextContent(/switch this off at any time/);
    expect(section).toHaveTextContent(/Everyone who can read the campaign wiki can see your profile/);
    expect(consentSwitch()).not.toBeChecked();
  });

  it("is its own, immediate call — the form is not saved with it", async () => {
    const { saves, consents } = renderPanel();
    await screen.findByLabelText("Character name");
    // Unsaved typing in the form does not ride along.
    fireEvent.change(profileBox(), { target: { value: "Half a thought" } });

    fireEvent.click(consentSwitch());
    await waitFor(() => expect(consents).toEqual([true]));
    await waitFor(() => expect(consentSwitch()).toBeChecked());
    expect(saves).toEqual([]);
    expect(profileBox()).toHaveValue("Half a thought");

    await waitFor(() => expect(consentSwitch()).toBeEnabled());
    fireEvent.click(consentSwitch());
    await waitFor(() => expect(consents).toEqual([true, false]));
    await waitFor(() => expect(consentSwitch()).not.toBeChecked());
  });

  it("consent the GM gave on the player's behalf reads as not yet theirs", async () => {
    const { consents } = renderPanel({ character: { standinConsent: true, standinConsentBy: "gm" } });
    await screen.findByLabelText("Character name");
    expect(consentSwitch()).not.toBeChecked();
    expect(screen.getByText(/Your GM switched this on for you/)).toBeInTheDocument();
    fireEvent.click(consentSwitch());
    await waitFor(() => expect(consents).toEqual([true]));
    await waitFor(() => expect(consentSwitch()).toBeChecked());
  });
});

describe("MyCharacterPanel: declining consent the GM gave", () => {
  it("lets the player say no outright, which the off-reading switch cannot send", async () => {
    const { consents } = renderPanel({ character: { standinConsent: true, standinConsentBy: "gm" } });
    await screen.findByLabelText("Character name");
    fireEvent.click(screen.getByRole("button", { name: "Decline" }));
    await waitFor(() => expect(consents).toEqual([false]));
    // The GM's yes is gone: nothing left to decline.
    await waitFor(() => expect(screen.queryByRole("button", { name: "Decline" })).toBeNull());
    expect(screen.queryByText(/Your GM switched this on for you/)).toBeNull();
  });

  it("offers no decline for consent that is the player's own, or off", async () => {
    renderPanel({ character: { standinConsent: true, standinConsentBy: "player" } });
    await screen.findByLabelText("Character name");
    expect(screen.queryByRole("button", { name: "Decline" })).toBeNull();
  });
});

describe("MyCharacterPanel session journal", () => {
  it("shows the journal read-only, marked as automatic and not canon", async () => {
    renderPanel();
    const journal = await screen.findByRole("region", { name: "Session journal" });
    expect(journal).toHaveTextContent(/Written automatically after each session/);
    expect(journal).toHaveTextContent(/not part of the world's canon/);
    expect(within(journal).getByText("On the pier at Saltmarsh")).toBeInTheDocument();
    expect(within(journal).getByText("To find the smuggler")).toBeInTheDocument();
    expect(within(journal).getByText("Bribed the harbourmaster")).toBeInTheDocument();
    expect(within(journal).queryByRole("textbox")).toBeNull();
  });

  it("deletes one entry, after asking", async () => {
    const { deleted } = renderPanel();
    const journal = await screen.findByRole("region", { name: "Session journal" });
    fireEvent.click(within(journal).getByRole("button", { name: /Delete the journal entry/ }));
    expect(deleted).toEqual([]);
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Delete entry" }));
    await waitFor(() => expect(deleted).toEqual(["j-1"]));
    await waitFor(() => expect(screen.queryByText("On the pier at Saltmarsh")).toBeNull());
    expect(screen.getByText(/No journal entries yet/)).toBeInTheDocument();
  });
});

// The view as the Campaign host mounts it for a guest whose only way in is the
// Character the GM bound to them: no Guest Right, no roster, no cast.
describe("My character, on the Campaign screen", () => {
  it("a guest with nothing shared but a character gets the view, under the campaign's name", async () => {
    const ctx = mockTransport();
    const queryClient = makeQueryClient();
    queryClient.setDefaultOptions({ queries: { retry: false } });
    const guest = create(GuestWorkspaceSchema, {
      campaignId: "c-guest",
      campaignName: "The Sunless Citadel",
      tenantName: "Mira's Table",
      rights: [],
      hasCharacter: true,
    });
    render(
      <Providers transport={ctx.transport} queryClient={queryClient}>
        <CurrentUserProvider user={guestUser([], { guest, guestWorkspaces: [guest] })}>
          <MemoryScreenNav initial={{ screen: "campaign", view: "character" }}>
            {(loc) => <Campaign view={loc.view} />}
          </MemoryScreenNav>
        </CurrentUserProvider>
      </Providers>,
    );
    expect(screen.getByRole("heading", { level: 1, name: "The Sunless Citadel" })).toBeInTheDocument();
    expect(screen.getByText("The character you play in this campaign, in your own words.")).toBeInTheDocument();
    expect(await screen.findByLabelText("Character name")).toHaveValue("Kira");
  });
});
