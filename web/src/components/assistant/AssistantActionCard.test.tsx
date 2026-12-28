import { afterEach, describe, it, expect, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  CampaignService,
  GuestRight,
  SessionService,
  SetActiveCampaignResponseSchema,
  StartSessionResponseSchema,
  StopSessionResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav, type ScreenLocation } from "@/app/screenNav";
import { makeQueryClient } from "@/lib/queryClient";
import { guestUser } from "@/test/guest";
import { AssistantActionCard, type CardHandlers } from "./AssistantActionCard";
import type { AssistantViewer } from "./assistantPolicy";
import { resetAssistant, sendAssistantMessage, useAssistantState } from "./assistantStore";
import type { ActionCard, AssistantStreamEvent, AssistantTransport } from "./assistantTypes";

// The App Assistant's 1-click action cards (ADR-0080): nothing happens until
// the GM clicks, and then through the same RPC the screen's own button uses.

afterEach(() => {
  // Still mounted here: the reset re-renders the harness.
  act(() => resetAssistant());
  sessionStorage.clear();
});

const GM: AssistantViewer = {};
const GUEST: AssistantViewer = (() => {
  const u = guestUser([GuestRight.WIKI_READ]);
  return { isPlatformAdmin: false, guest: u.guest };
})();

function card(kind: string, params: Record<string, string>, over: Partial<ActionCard> = {}): ActionCard {
  return { id: `card-${kind}`, kind, title: "", description: "", confirmLabel: "", params, destructive: false, ...over };
}

/** Streams these cards into the store as one assistant reply. */
function seed(cards: ActionCard[]) {
  const transport: AssistantTransport = async function* () {
    for (const c of cards) yield { type: "actionCard", card: c } satisfies AssistantStreamEvent;
    yield { type: "done", fullText: "Here you go." };
  };
  sendAssistantMessage({
    transport,
    message: "do it",
    campaignId: "c1",
    pageContext: { screen: "campaign", view: "overview", campaignId: "c1", displayLanguage: "en", currentPath: "/" },
  });
}

/** Renders the last reply's cards from the store, the way the bar does. */
function Harness({ viewer, handlers, currentScreen }: { viewer: AssistantViewer; handlers: CardHandlers; currentScreen?: string }) {
  const st = useAssistantState();
  const m = st.messages.at(-1);
  if (!m || m.role !== "assistant") return null;
  return (
    <div data-testid="cards">
      {m.cards.map((c) => (
        <AssistantActionCard
          key={c.card.id}
          messageId={m.id}
          entry={c}
          viewer={viewer}
          currentCampaignId="c1"
          currentCampaignName="The Sunless Citadel"
          currentScreen={currentScreen}
          handlers={handlers}
        />
      ))}
    </div>
  );
}

async function renderCards(
  cards: ActionCard[],
  opts: { viewer?: AssistantViewer; currentScreen?: string; failStart?: boolean; failSwitch?: boolean } = {},
) {
  const calls = {
    start: [] as { voiceChannelId: string; campaignId: string }[],
    stop: [] as { campaignId: string }[],
    setActive: [] as { campaignId: string }[],
  };
  const transport = createRouterTransport(({ service }) => {
    service(SessionService, {
      startSession: (req) => {
        calls.start.push({ voiceChannelId: req.voiceChannelId, campaignId: req.campaignId });
        if (opts.failStart) throw new ConnectError("the Bot is not in that server", Code.FailedPrecondition);
        return create(StartSessionResponseSchema, {});
      },
      stopSession: (req) => {
        calls.stop.push({ campaignId: req.campaignId });
        return create(StopSessionResponseSchema, {});
      },
    });
    service(CampaignService, {
      setActiveCampaign: (req) => {
        calls.setActive.push({ campaignId: req.campaignId });
        if (opts.failSwitch) throw new ConnectError("campaign archived", Code.FailedPrecondition);
        return create(SetActiveCampaignResponseSchema, {});
      },
    });
  });
  const handlers = { navigate: vi.fn(), openUi: vi.fn(), openPalette: vi.fn() } satisfies CardHandlers;
  const navigations: ScreenLocation[] = [];
  render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <MemoryScreenNav initial={{ campaignId: "c1", screen: "campaign", view: "overview" }} onNavigate={(loc) => navigations.push(loc)}>
        <Harness viewer={opts.viewer ?? GM} handlers={handlers} currentScreen={opts.currentScreen ?? "campaign"} />
      </MemoryScreenNav>
    </Providers>,
  );
  // The reply streams in over a few microtasks; let it land inside act().
  await act(async () => {
    seed(cards);
    await new Promise<void>((r) => setTimeout(r, 0));
  });
  return { calls, handlers, navigations };
}

const cardEl = (kind: string) => screen.findByTestId(`assistant-card-${kind}`);

describe("start_session", () => {
  const START = card("start_session", {
    campaign_id: "c1",
    campaign_name: "The Sunless Citadel",
    voice_channel_id: "123456789012345678",
    voice_channel_name: "table",
  });

  it("shows what would happen, starts through SessionService.StartSession, and offers the session", async () => {
    const { calls, handlers } = await renderCards([START]);
    const el = await cardEl("start_session");
    expect(within(el).getByText("The Sunless Citadel")).toBeInTheDocument();
    expect(within(el).getByText("#table")).toBeInTheDocument();
    expect(calls.start).toEqual([]);

    fireEvent.click(within(el).getByRole("button", { name: "Start session" }));
    await waitFor(() => expect(within(el).getByText("Session started!")).toBeInTheDocument());
    expect(calls.start).toEqual([{ voiceChannelId: "123456789012345678", campaignId: "c1" }]);
    expect(el).toHaveAttribute("data-state", "done");
    // Runs once: the button is gone.
    expect(within(el).queryByRole("button", { name: "Start session" })).not.toBeInTheDocument();

    fireEvent.click(within(el).getByRole("button", { name: "Open session" }));
    expect(handlers.navigate).toHaveBeenCalledWith({ screen: "session" });
  });

  it("falls back to this campaign and the default channel", async () => {
    const { calls } = await renderCards([card("start_session", {})]);
    const el = await cardEl("start_session");
    expect(within(el).getByText("The Sunless Citadel")).toBeInTheDocument();
    expect(within(el).getByText("Default voice channel")).toBeInTheDocument();
    fireEvent.click(within(el).getByRole("button", { name: "Start session" }));
    await waitFor(() => expect(calls.start).toEqual([{ voiceChannelId: "", campaignId: "c1" }]));
  });

  it("says why a start failed and stays clickable", async () => {
    const { calls } = await renderCards([START], { failStart: true });
    const el = await cardEl("start_session");
    fireEvent.click(within(el).getByRole("button", { name: "Start session" }));
    await waitFor(() => expect(within(el).getByText(/^Couldn't do it: /)).toBeInTheDocument());
    expect(el).toHaveAttribute("data-state", "failed");
    expect(calls.start).toHaveLength(1);
    expect(within(el).getByRole("button", { name: "Start session" })).toBeEnabled();
  });

  it("does not offer Open session on the Session screen itself", async () => {
    await renderCards([START], { currentScreen: "session" });
    const el = await cardEl("start_session");
    fireEvent.click(within(el).getByRole("button", { name: "Start session" }));
    await waitFor(() => expect(within(el).getByText("Session started!")).toBeInTheDocument());
    expect(within(el).queryByRole("button", { name: "Open session" })).not.toBeInTheDocument();
  });

  it("uses the server's own title and confirm label when it sent them", async () => {
    await renderCards([{ ...START, title: "Start in #table", confirmLabel: "Go live" }]);
    const el = await cardEl("start_session");
    expect(within(el).getByText("Start in #table")).toBeInTheDocument();
    expect(within(el).getByRole("button", { name: "Go live" })).toBeInTheDocument();
  });
});

describe("stop_session", () => {
  it("is styled destructive, warns, and stops through SessionService.StopSession", async () => {
    const { calls } = await renderCards([card("stop_session", { campaign_id: "c1", campaign_name: "The Sunless Citadel" })]);
    const el = await cardEl("stop_session");
    expect(el).toHaveAttribute("data-destructive", "true");
    expect(within(el).getByText("This ends the Voice Session for everyone at the table.")).toBeInTheDocument();
    const button = within(el).getByRole("button", { name: "Stop session" });
    expect(button).toHaveClass("gx-btn--danger");

    fireEvent.click(button);
    await waitFor(() => expect(within(el).getByText("Session stopped.")).toBeInTheDocument());
    expect(calls.stop).toEqual([{ campaignId: "c1" }]);
    expect(within(el).queryByText("This ends the Voice Session for everyone at the table.")).not.toBeInTheDocument();
  });
});

describe("switch_campaign", () => {
  it("switches through CampaignService.SetActiveCampaign and opens the campaign", async () => {
    const { calls, navigations } = await renderCards([card("switch_campaign", { campaign_id: "c2", campaign_name: "Curse of Strahd" })]);
    const el = await cardEl("switch_campaign");
    expect(within(el).getByText("Curse of Strahd")).toBeInTheDocument();
    fireEvent.click(within(el).getByRole("button", { name: "Switch campaign" }));
    await waitFor(() => expect(calls.setActive).toEqual([{ campaignId: "c2" }]));
    await waitFor(() => expect(navigations.some((loc) => loc.campaignId === "c2")).toBe(true));
    await waitFor(() => expect(within(el).getByText("Switched to Curse of Strahd.")).toBeInTheDocument());
  });

  it("says why a switch failed", async () => {
    const { navigations } = await renderCards([card("switch_campaign", { campaign_id: "c2", campaign_name: "Curse of Strahd" })], {
      failSwitch: true,
    });
    const el = await cardEl("switch_campaign");
    fireEvent.click(within(el).getByRole("button", { name: "Switch campaign" }));
    await waitFor(() => expect(within(el).getByText(/^Couldn't do it: /)).toBeInTheDocument());
    expect(navigations.some((loc) => loc.campaignId === "c2")).toBe(false);
  });
});

describe("the repeatable cards", () => {
  it("run_table_action opens the command palette with the line typed in", async () => {
    const { handlers } = await renderCards([card("run_table_action", { line: " /roll 2d6 " })]);
    const el = await cardEl("run_table_action");
    expect(el.querySelector("code")).toHaveTextContent("/roll 2d6");
    fireEvent.click(within(el).getByRole("button", { name: "Open in the command palette" }));
    expect(handlers.openPalette).toHaveBeenCalledWith("/roll 2d6");
    // Repeatable: still there.
    fireEvent.click(within(el).getByRole("button", { name: "Open in the command palette" }));
    expect(handlers.openPalette).toHaveBeenCalledTimes(2);
  });

  it("navigate goes to the destination, named the way the sidebar names it", async () => {
    const { handlers } = await renderCards([card("navigate", { screen: "campaign", view: "cast" })]);
    const el = await cardEl("navigate");
    fireEvent.click(within(el).getByRole("button", { name: "Go to Cast" }));
    expect(handlers.navigate).toHaveBeenCalledWith({ screen: "campaign", view: "cast" });
  });

  it("open_ui opens the named UI", async () => {
    const { handlers } = await renderCards([card("open_ui", { ui_action: "appearance" })]);
    const el = await cardEl("open_ui");
    fireEvent.click(within(el).getByRole("button", { name: "Open Appearance & themes" }));
    expect(handlers.openUi).toHaveBeenCalledWith("appearance");
  });
});

describe("for a Campaign Guest", () => {
  it("renders no GM-only card, whatever the stream said", async () => {
    await renderCards(
      [
        card("start_session", { voice_channel_id: "1" }),
        card("stop_session", {}),
        card("switch_campaign", { campaign_id: "c2" }),
        card("run_table_action", { line: "/roll d20" }),
        card("open_ui", { ui_action: "new_npc" }),
        card("navigate", { screen: "campaign", view: "knowledge" }),
      ],
      { viewer: GUEST },
    );
    // The one card a guest may have proves the reply rendered.
    await cardEl("navigate");
    for (const kind of ["start_session", "stop_session", "switch_campaign", "run_table_action", "open_ui"]) {
      expect(screen.queryByTestId(`assistant-card-${kind}`), kind).not.toBeInTheDocument();
    }
  });

  it("renders a navigate card only within their share", async () => {
    await renderCards(
      [
        { ...card("navigate", { screen: "setup" }), id: "to-setup" },
        { ...card("navigate", { screen: "campaign", view: "cast" }), id: "to-cast" },
        { ...card("open_ui", { ui_action: "command_palette" }), id: "palette" },
      ],
      { viewer: GUEST },
    );
    await cardEl("open_ui");
    expect(screen.queryByTestId("assistant-card-navigate")).not.toBeInTheDocument();
  });
});
