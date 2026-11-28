import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, fireEvent, waitFor, act, within, cleanup } from "@testing-library/react";
import { createRouterTransport, ConnectError, Code } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

vi.mock("sonner", () => ({
  toast: Object.assign(vi.fn(), { error: vi.fn(), success: vi.fn(), warning: vi.fn(), dismiss: vi.fn() }),
  Toaster: () => null,
}));

import { toast } from "sonner";
import {
  SessionService,
  CampaignService,
  VoiceSessionSchema,
  GetSessionResponseSchema,
  SetStandInResponseSchema,
  GetActiveCampaignResponseSchema,
  GetCampaignRosterResponseSchema,
  ListCharactersResponseSchema,
  CampaignSchema,
  AgentSchema,
  CharacterSchema,
  type Character,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import type { ScreenLocation } from "@/app/screenNav";
import { makeQueryClient } from "@/lib/queryClient";
import { MockEventSource } from "@/test/mockEventSource";
import { Screen } from "./testScreen";

const BART = create(AgentSchema, { id: "bart-1", campaignId: "c1", role: "character", name: "Bart", speakerColor: 1 });

const character = (id: string, name: string, over: Partial<Omit<Character, "$typeName" | "$unknown">> = {}) =>
  create(CharacterSchema, {
    id,
    name,
    nodeId: `node-${id}`,
    entryReadable: true,
    discordUserId: `1000${id.length}`,
    standinConsent: true,
    standinConsentBy: "player",
    standinVoice: "voice-1",
    standinAllowed: true,
    ...over,
  });

// Kira is ready; the other three each miss exactly one precondition.
const KIRA = character("kira-1", "Kira");
const NO_CONSENT = character("thorn-1", "Thorn", { standinConsent: false, standinConsentBy: "", standinAllowed: false });
const NO_VOICE = character("mira-1", "Mira", { standinVoice: "" });
const NO_ENTRY = character("odo-1", "Odo", { nodeId: "", entryReadable: false });

type Opts = {
  active: boolean;
  characters?: Character[];
  standins?: string[];
  /** The live session's id (the SSE cursor is kept per session). */
  sessionId?: string;
  /** Makes every SetStandIn call fail with this error. */
  fail?: ConnectError;
};

function mount(opts: Opts) {
  const state = { standins: opts.standins ?? [] };
  const setStandIn = vi.fn();
  const onNavigate = vi.fn<(next: ScreenLocation, o: { replace: boolean }) => void>();
  const current = create(VoiceSessionSchema, {
    id: opts.sessionId ?? "vs1",
    campaignId: "c1",
    status: "running",
    startedAt: timestampFromDate(new Date()),
  });
  const transport = createRouterTransport(({ service }) => {
    service(SessionService, {
      getSession: () =>
        create(GetSessionResponseSchema, {
          session: opts.active ? current : undefined,
          active: opts.active,
          standinCharacterIds: state.standins,
        }),
      setStandIn: (req) => {
        setStandIn({ characterId: req.characterId, active: req.active });
        if (opts.fail) throw opts.fail;
        state.standins = req.active
          ? [...new Set([...state.standins, req.characterId])]
          : state.standins.filter((id) => id !== req.characterId);
        return create(SetStandInResponseSchema, { standinCharacterIds: state.standins });
      },
    });
    service(CampaignService, {
      getActiveCampaign: () =>
        create(GetActiveCampaignResponseSchema, { campaign: create(CampaignSchema, { id: "c1", name: "Citadel" }) }),
      getCampaignRoster: () =>
        create(GetCampaignRosterResponseSchema, {
          campaign: create(CampaignSchema, { id: "c1", name: "Citadel" }),
          roster: [BART],
        }),
      listCharacters: () => create(ListCharactersResponseSchema, { characters: opts.characters ?? [KIRA] }),
    });
  });
  const queryClient = makeQueryClient();
  render(
    <Providers transport={transport} queryClient={queryClient}>
      <Screen onNavigate={onNavigate} />
    </Providers>,
  );
  return { state, setStandIn, onNavigate, queryClient };
}

const rowOf = (name: string) => screen.getByText(name).closest('[data-testid="standin-row"]') as HTMLElement;
const switchOf = (name: string) => screen.getByRole("switch", { name: `Stand-in for ${name}` });

async function stream() {
  return waitFor(() => {
    const inst = MockEventSource.last();
    if (!inst) throw new Error("EventSource not opened yet");
    return inst;
  });
}

// A frame as the relay sends it: with the SSE `id:` the browser reports as
// lastEventId. MockEventSource.emit carries none, so this reaches past it.
function emitWithId(es: MockEventSource, id: number, data: unknown) {
  const listeners = (es as unknown as { listeners: Record<string, ((e: MessageEvent) => void)[]> }).listeners;
  const e = { data: JSON.stringify(data), lastEventId: String(id) } as MessageEvent;
  (listeners["standin"] ?? []).forEach((cb) => cb(e));
}

const reasonError = (reason: string) =>
  new ConnectError("refused", Code.FailedPrecondition, { "Glyphoxa-Error-Reason": reason });

describe("VoicePanel stand-ins (ADR-0066)", () => {
  beforeEach(() => {
    vi.mocked(toast).mockClear();
    vi.mocked(toast.error).mockClear();
    globalThis.fetch = (async () =>
      new Response(
        JSON.stringify({ lines: [], status: "live", connection: "connected", typing: { active: false, label: "" } }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      )) as typeof fetch;
  });

  it("lists the campaign's Characters under the NPC rows, a ready one with a live switch", async () => {
    mount({ active: true });
    expect(await screen.findByRole("heading", { name: "Stand-ins" })).toBeInTheDocument();
    expect(screen.getAllByTestId("standin-row")).toHaveLength(1);
    expect(switchOf("Kira")).toBeEnabled();
    expect(switchOf("Kira")).not.toBeChecked();
    expect(within(rowOf("Kira")).getByText("Ready")).toBeInTheDocument();
    // A stand-in is not an NPC voice: the count stays over the cast.
    expect(screen.getByTestId("voicing-count")).toHaveTextContent("1 of 1 voices on");
  });

  it("shows no section when the campaign has no Characters", async () => {
    mount({ active: true, characters: [] });
    await screen.findByText("Bart");
    await waitFor(() => expect(screen.queryByRole("heading", { name: "Stand-ins" })).not.toBeInTheDocument());
    expect(screen.queryAllByTestId("standin-row")).toHaveLength(0);
  });

  it("says why a Character is not ready and links the reason to Players", async () => {
    const { onNavigate } = mount({ active: true, characters: [KIRA, NO_CONSENT, NO_VOICE, NO_ENTRY] });
    await screen.findByRole("heading", { name: "Stand-ins" });

    expect(switchOf("Thorn")).toBeDisabled();
    expect(switchOf("Mira")).toBeDisabled();
    expect(switchOf("Odo")).toBeDisabled();
    expect(within(rowOf("Thorn")).getByRole("button", { name: /no consent/i })).toBeInTheDocument();
    expect(within(rowOf("Mira")).getByRole("button", { name: /no voice/i })).toBeInTheDocument();
    expect(within(rowOf("Kira")).queryByRole("button")).toBeNull();

    fireEvent.click(within(rowOf("Odo")).getByRole("button", { name: /no wiki entry/i }));
    expect(onNavigate).toHaveBeenCalledWith(expect.objectContaining({ screen: "campaign", view: "players" }), {
      replace: false,
    });
  });

  it("disables every switch while no session is live", async () => {
    mount({ active: false });
    await screen.findByRole("heading", { name: "Stand-ins" });
    expect(switchOf("Kira")).toBeDisabled();
  });

  it("asks before switching a stand-in on, quoting the public notice", async () => {
    const { setStandIn } = mount({ active: true });
    await screen.findByRole("heading", { name: "Stand-ins" });

    fireEvent.click(switchOf("Kira"));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("Kira is voiced by an AI stand-in for this session");
    expect(setStandIn).not.toHaveBeenCalled();

    // Cancel leaves it off.
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument());
    expect(setStandIn).not.toHaveBeenCalled();

    fireEvent.click(switchOf("Kira"));
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Switch on" }));
    await waitFor(() => expect(setStandIn).toHaveBeenCalledWith({ characterId: "kira-1", active: true }));
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());
    expect(rowOf("Kira")).toHaveAttribute("data-on");
    expect(within(rowOf("Kira")).getByText("Stand-in on")).toBeInTheDocument();
  });

  it("shows a live stand-in from the session read and switches it off without asking", async () => {
    const { setStandIn } = mount({ active: true, standins: ["kira-1"] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());

    fireEvent.click(switchOf("Kira"));
    await waitFor(() => expect(setStandIn).toHaveBeenCalledWith({ characterId: "kira-1", active: false }));
    expect(screen.queryByRole("alertdialog")).not.toBeInTheDocument();
    await waitFor(() => expect(switchOf("Kira")).not.toBeChecked());
    // The GM did this: no "stepped back" toast.
    expect(toast).not.toHaveBeenCalled();
  });

  it("can still switch off a live stand-in whose preconditions have since lapsed", async () => {
    mount({ active: true, characters: [NO_CONSENT], standins: ["thorn-1"] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    await waitFor(() => expect(switchOf("Thorn")).toBeChecked());
    expect(switchOf("Thorn")).toBeEnabled();
  });

  it.each([
    ["standin_no_consent", /has not allowed a stand-in/i],
    ["standin_voiceless", /has no stand-in voice/i],
    ["standin_no_entry", /has no wiki entry a stand-in can read.*isn't GM-only/i],
    ["standin_name_collision", /can't be used to call a stand-in/i],
    ["standin_notice_failed", /notice could not be posted/i],
  ])("explains a %s refusal with its remedy", async (reason, text) => {
    mount({ active: true, fail: reasonError(reason) });
    await screen.findByRole("heading", { name: "Stand-ins" });
    fireEvent.click(switchOf("Kira"));
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Switch on" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.stringMatching(text)));
    expect(switchOf("Kira")).not.toBeChecked();
  });

  it("quotes the GM-given wording when the GM allowed it on the player's behalf", async () => {
    mount({ active: true, characters: [character("finn-1", "Finn", { standinConsentBy: "gm" })] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    fireEvent.click(switchOf("Finn"));
    const dialog = await screen.findByRole("alertdialog");
    expect(within(dialog).getByText(/the GM has allowed it on their behalf/)).toBeInTheDocument();
    expect(within(dialog).queryByText(/player is away and has allowed it/)).toBeNull();
  });

  it("does not offer a stand-in for a Character bound to no player", async () => {
    mount({ active: true, characters: [character("orphan-1", "Orphan", { discordUserId: "" })] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    expect(await within(rowOf("Orphan")).findByRole("button", { name: /not bound to a player/i })).toBeInTheDocument();
    expect(switchOf("Orphan")).toBeDisabled();
  });

  it("says an unconfirmed change was not confirmed", async () => {
    mount({ active: true, fail: new ConnectError("control pending", Code.Unavailable) });
    await screen.findByRole("heading", { name: "Stand-ins" });
    fireEvent.click(switchOf("Kira"));
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Switch on" }));
    await waitFor(() =>
      expect(toast.error).toHaveBeenCalledWith(expect.stringMatching(/not confirmed.*try again/i)),
    );
  });

  it("falls back to the server's message for a refusal it does not know", async () => {
    mount({ active: true, fail: new ConnectError("no live session", Code.FailedPrecondition) });
    await screen.findByRole("heading", { name: "Stand-ins" });
    fireEvent.click(switchOf("Kira"));
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Switch on" }));
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith(expect.stringContaining("no live session")));
  });

  it("tells the GM when a stand-in is gone on the next poll (split mode: no frame)", async () => {
    const { state, queryClient } = mount({ active: true, standins: ["kira-1"] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());

    // The player spoke on another worker: only the session read says so.
    state.standins = [];
    await act(() => queryClient.invalidateQueries());

    await waitFor(() => expect(switchOf("Kira")).not.toBeChecked());
    expect(toast).toHaveBeenCalledTimes(1);
    expect(toast).toHaveBeenCalledWith("Kira's stand-in stepped back");
  });

  it("flips a row from an SSE standin frame without a reload", async () => {
    mount({ active: true });
    await screen.findByRole("heading", { name: "Stand-ins" });
    const es = await stream();

    // Switched on from Discord (/glyphoxa standin).
    act(() => es.emit("standin", { character_id: "kira-1", name: "Kira", active: true, reason: "gm" }));
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());
    expect(toast).not.toHaveBeenCalled();

    // The player speaks: the stand-in steps back and the GM is told why — once.
    act(() => es.emit("standin", { character_id: "kira-1", name: "Kira", active: false, reason: "player_spoke" }));
    await waitFor(() => expect(switchOf("Kira")).not.toBeChecked());
    expect(toast).toHaveBeenCalledTimes(1);
    expect(toast).toHaveBeenCalledWith(expect.stringMatching(/Kira's player is here/));
  });

  it("names a withdrawn stand-in, and stays quiet when the GM switched it off elsewhere", async () => {
    mount({ active: true, standins: ["kira-1"] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());
    const es = await stream();

    act(() => es.emit("standin", { character_id: "kira-1", name: "Kira", active: false, reason: "gm" }));
    await waitFor(() => expect(switchOf("Kira")).not.toBeChecked());
    expect(toast).not.toHaveBeenCalled();

    act(() => es.emit("standin", { character_id: "kira-1", name: "Kira", active: true, reason: "gm" }));
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());
    act(() => es.emit("standin", { character_id: "kira-1", name: "Kira", active: false, reason: "withdrawn" }));
    await waitFor(() => expect(switchOf("Kira")).not.toBeChecked());
    expect(toast).toHaveBeenCalledTimes(1);
    expect(toast).toHaveBeenCalledWith(expect.stringMatching(/Kira's stand-in was switched off/));
  });
  it("does not call a Character ready whose wiki entry is GM-only", async () => {
    // The server refuses it, and says so on the Character (entry_readable:
    // linked AND NOT gm_private).
    const { onNavigate } = mount({
      active: true,
      characters: [KIRA, character("vex-1", "Vex", { entryReadable: false })],
    });
    await screen.findByRole("heading", { name: "Stand-ins" });

    const fix = await within(rowOf("Vex")).findByRole("button", { name: /wiki entry is GM-only/i });
    expect(within(rowOf("Vex")).queryByText("Ready")).toBeNull();
    expect(switchOf("Vex")).toBeDisabled();
    // A public entry is still ready.
    expect(within(rowOf("Kira")).getByText("Ready")).toBeInTheDocument();
    expect(switchOf("Kira")).toBeEnabled();

    fireEvent.click(fix);
    expect(onNavigate).toHaveBeenCalledWith(expect.objectContaining({ screen: "campaign", view: "players" }), {
      replace: false,
    });
  });

  it("does not replay old stand-in toasts when the stream is opened again", async () => {
    sessionStorage.clear();
    mount({ active: true, sessionId: "vs-replay" });
    await screen.findByRole("heading", { name: "Stand-ins" });
    const es = await stream();

    // Live: on, the player speaks (told once), the GM switches it on again.
    act(() => emitWithId(es, 3, { character_id: "kira-1", name: "Kira", active: true, reason: "gm" }));
    act(() => emitWithId(es, 7, { character_id: "kira-1", name: "Kira", active: false, reason: "player_spoke" }));
    act(() => emitWithId(es, 9, { character_id: "kira-1", name: "Kira", active: true, reason: "gm" }));
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());
    expect(toast).toHaveBeenCalledTimes(1);

    // The page is opened again: a fresh EventSource has no Last-Event-ID, so
    // the relay replays its whole ring.
    cleanup();
    vi.mocked(toast).mockClear();
    mount({ active: true, sessionId: "vs-replay", standins: ["kira-1"] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());
    const again = await stream();
    expect(again).not.toBe(es);

    act(() => emitWithId(again, 3, { character_id: "kira-1", name: "Kira", active: true, reason: "gm" }));
    act(() => emitWithId(again, 7, { character_id: "kira-1", name: "Kira", active: false, reason: "player_spoke" }));
    // The replayed stand-down neither toasts nor flips the live row.
    expect(switchOf("Kira")).toBeChecked();
    act(() => emitWithId(again, 9, { character_id: "kira-1", name: "Kira", active: true, reason: "gm" }));
    expect(toast).not.toHaveBeenCalled();
    expect(switchOf("Kira")).toBeChecked();

    // A frame past the replay is news.
    act(() => emitWithId(again, 12, { character_id: "kira-1", name: "Kira", active: false, reason: "withdrawn" }));
    await waitFor(() => expect(switchOf("Kira")).not.toBeChecked());
    expect(toast).toHaveBeenCalledTimes(1);
    expect(toast).toHaveBeenCalledWith(expect.stringMatching(/Kira's stand-in was switched off/));
  });

  it("keeps the replay cursor across a page reload", async () => {
    // What an earlier page load of this session left behind.
    sessionStorage.setItem("gx-standin-seq:vs-reload", "7");
    mount({ active: true, sessionId: "vs-reload", standins: ["kira-1"] });
    await screen.findByRole("heading", { name: "Stand-ins" });
    await waitFor(() => expect(switchOf("Kira")).toBeChecked());
    const es = await stream();

    act(() => emitWithId(es, 7, { character_id: "kira-1", name: "Kira", active: false, reason: "player_spoke" }));
    expect(toast).not.toHaveBeenCalled();
    expect(switchOf("Kira")).toBeChecked();
  });
});
