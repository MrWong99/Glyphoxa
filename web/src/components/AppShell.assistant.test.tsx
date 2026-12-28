import { describe, it, expect, vi, afterEach, beforeEach } from "vitest";
import { act, render, screen, fireEvent, within } from "@testing-library/react";
import type { AnchorHTMLAttributes, ReactNode } from "react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  CampaignService,
  SessionService,
  UserSchema,
  GetCurrentUserResponseSchema,
  CampaignSchema,
  ListCampaignsResponseSchema,
  GetActiveCampaignResponseSchema,
  GetSessionResponseSchema,
  GuestRight,
  ListKnowledgeProposalsResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { toCurrentUser, type CurrentUser } from "@/app/currentUser";
import { makeQueryClient } from "@/lib/queryClient";
import { guestUser, GUEST_CAMPAIGN_ID } from "@/test/guest";
import { resetAssistant } from "./assistant/assistantStore";
import { dismissSpotlight } from "./assistant/GuideSpotlight";

// The App Assistant inside the real shell (ADR-0080): it is mounted for the GM
// and for a Campaign Guest, sits in the main column after the content, makes
// room at the content's bottom edge, and the shell's chrome carries the guide
// targets the assistant points at. (The bar's own behaviour is
// assistant/AssistantBar.test.tsx.) The router is mocked like AppShell.test.tsx.
const { route } = vi.hoisted(() => ({
  route: { screen: "campaign" as string | undefined, view: "cast" as string | undefined },
}));
vi.mock("@tanstack/react-router", () => ({
  Link: ({
    to,
    params,
    children,
    ...rest
  }: {
    to: string;
    params?: Record<string, string>;
    children: ReactNode;
  } & AnchorHTMLAttributes<HTMLAnchorElement>) => (
    <a href={to.replace(/\$(\w+)/g, (_, name: string) => params?.[name] ?? "")} {...rest}>
      {children}
    </a>
  ),
  Outlet: () => <div data-testid="outlet" />,
  useParams: () => ({ ...route }),
  useNavigate: () => vi.fn(),
}));

import { AppShell } from "./AppShell";

const SCOPE = { kind: "campaign", campaignId: "c1" } as const;

const gm = toCurrentUser(
  create(GetCurrentUserResponseSchema, {
    user: create(UserSchema, { id: "u-sora", name: "Sora Vance", role: "operator", avatar: "" }),
  }),
) as CurrentUser;

const campaign = create(CampaignSchema, { id: "c1", name: "The Sunless Citadel", system: "dnd5e", language: "en" });

function renderShell(as: CurrentUser = gm, scope: Parameters<typeof AppShell>[0]["scope"] = SCOPE) {
  // No ChatService handler: an exchange fails Unimplemented, with today's
  // gen/ (no such method) and with one that has it alike.
  const transport = createRouterTransport(({ service }) => {
    service(CampaignService, {
      listCampaigns: () => create(ListCampaignsResponseSchema, { campaigns: [campaign] }),
      getActiveCampaign: () => create(GetActiveCampaignResponseSchema, { campaign }),
      listKnowledgeProposals: () => create(ListKnowledgeProposalsResponseSchema, { proposals: [] }),
    });
    service(SessionService, {
      getSession: () => create(GetSessionResponseSchema, { active: false }),
    });
  });
  return render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <AppShell scope={scope} user={as} />
    </Providers>,
  );
}

const guideTarget = (container: HTMLElement, id: string) => container.querySelector(`[data-guide-target="${id}"]`);

beforeEach(() => {
  route.screen = "campaign";
  route.view = "cast";
  localStorage.clear();
  sessionStorage.clear();
});

afterEach(() => {
  resetAssistant();
  dismissSpotlight();
  localStorage.clear();
  sessionStorage.clear();
});

describe("AppShell · App Assistant (ADR-0080)", () => {
  it("mounts the assistant bar for the GM, in the main column after the content", async () => {
    const { container } = renderShell();
    await within(container.querySelector(".gx-sidebar") as HTMLElement).findByText("The Sunless Citadel");
    const main = container.querySelector(".gx-main") as HTMLElement;
    const bar = within(main).getByRole("region", { name: "Glyphoxa Assistant" });
    expect(main.lastElementChild).toBe(bar);
    expect(within(bar).getByRole("textbox", { name: "Ask the Glyphoxa Assistant" })).toHaveAttribute(
      "placeholder",
      "Ask Glyphoxa anything — find a feature, start a session…",
    );
    // The content keeps room for it at its bottom edge.
    expect(main).toHaveAttribute("data-assistant", "collapsed");
  });

  it("carries the guide targets on the shell's chrome", async () => {
    const { container } = renderShell(gm.isPlatformAdmin ? gm : { ...gm, isPlatformAdmin: true });
    await within(container.querySelector(".gx-sidebar") as HTMLElement).findByText("The Sunless Citadel");
    for (const id of [
      "nav.overview",
      "nav.cast",
      "nav.scenes",
      "nav.knowledge",
      "nav.maps",
      "nav.players",
      "nav.proposals",
      "nav.planning",
      "nav.sharing",
      "nav.settings",
      "nav.session",
      "nav.campaigns",
      "nav.configuration",
      "nav.admin",
      "topbar.search",
      "topbar.campaign-switcher",
      "topbar.sidebar-toggle",
      "sidebar.user-menu",
    ]) {
      expect(guideTarget(container, id), id).not.toBeNull();
    }
    expect(guideTarget(container, "nav.cast")).toHaveAttribute("href", "/c/c1/campaign/cast");
    expect(guideTarget(container, "topbar.search")).toHaveAccessibleName(/search/i);
  });

  it("mounts for a Campaign Guest too, with only their shared views targetable and guest prompts", async () => {
    route.view = "knowledge";
    const guest = guestUser([GuestRight.WIKI_READ]);
    const { container } = renderShell(guest, { kind: "campaign", campaignId: GUEST_CAMPAIGN_ID });
    const bar = await screen.findByRole("region", { name: "Glyphoxa Assistant" });
    expect(guideTarget(container, "nav.knowledge")).not.toBeNull();
    expect(guideTarget(container, "nav.cast")).toBeNull();
    expect(guideTarget(container, "nav.configuration")).toBeNull();
    expect(guideTarget(container, "nav.campaigns")).toBeNull();

    fireEvent.click(within(bar).getByRole("button", { name: "Open the assistant" }));
    const chips = within(bar).getByRole("group", { name: "Suggestions" });
    expect(within(chips).getByRole("button", { name: "How do I find something in the wiki?" })).toBeInTheDocument();
    expect(within(chips).queryByRole("button", { name: /start a voice session/i })).not.toBeInTheDocument();
    expect(within(bar).getByText(/where to find something in this campaign/i)).toBeInTheDocument();
  });

  it("opens on Ctrl+Shift+A from anywhere in the shell and collapses on Escape", async () => {
    route.screen = "session";
    route.view = undefined;
    renderShell();
    const bar = await screen.findByRole("region", { name: "Glyphoxa Assistant" });
    const input = within(bar).getByRole("textbox", { name: "Ask the Glyphoxa Assistant" });

    fireEvent.keyDown(document.body, { key: "A", ctrlKey: true, shiftKey: true });
    expect(within(bar).getByRole("heading", { name: "Glyphoxa Assistant" })).toBeInTheDocument();
    expect(input).toHaveFocus();
    // On the Session screen the GM is offered the session prompts.
    expect(within(bar).getByRole("button", { name: "Help me start a Voice Session" })).toBeInTheDocument();
    expect(within(bar).getByRole("button", { name: "Explain the Voice Desk & Table Actions" })).toBeInTheDocument();

    fireEvent.keyDown(input, { key: "Escape" });
    expect(within(bar).queryByRole("heading", { name: "Glyphoxa Assistant" })).not.toBeInTheDocument();
  });

  it("tucks away into a tiny pill and gives the content its room back", async () => {
    const { container } = renderShell();
    const bar = await screen.findByRole("region", { name: "Glyphoxa Assistant" });
    fireEvent.click(within(bar).getByRole("button", { name: "Tuck the assistant away" }));
    const main = container.querySelector(".gx-main") as HTMLElement;
    expect(main).toHaveAttribute("data-assistant", "minimized");
    const pill = screen.getByRole("button", { name: "Show the assistant" });
    expect(pill).toHaveFocus();
    fireEvent.click(pill);
    expect(main).toHaveAttribute("data-assistant", "collapsed");
    expect(screen.getByRole("textbox", { name: "Ask the Glyphoxa Assistant" })).toHaveFocus();
  });

  it("says so when the server has no assistant yet, instead of failing silently", async () => {
    renderShell();
    const bar = await screen.findByRole("region", { name: "Glyphoxa Assistant" });
    const input = within(bar).getByRole("textbox", { name: "Ask the Glyphoxa Assistant" });
    fireEvent.change(input, { target: { value: "How do I create an NPC?" } });
    await act(async () => {
      fireEvent.submit(input.closest("form")!);
    });
    expect(await within(bar).findByText("The assistant isn't available on this server yet.")).toBeInTheDocument();
    // The question stays in the conversation.
    expect(within(bar).getByText("How do I create an NPC?")).toBeInTheDocument();
  });

  it("does not break the palette: Ctrl+K still opens it with an empty field", async () => {
    renderShell();
    await screen.findByRole("region", { name: "Glyphoxa Assistant" });
    fireEvent.keyDown(document.body, { key: "k", ctrlKey: true });
    const field = await screen.findByRole("combobox");
    expect(field).toHaveValue("");
  });
});
