import { describe, it, expect } from "vitest";
import { act, render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { RouterProvider, createBrowserHistory, createRouter, createMemoryHistory } from "@tanstack/react-router";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  AdminService,
  AuthService,
  CampaignService,
  SessionService,
  VoiceService,
  AdmissionMode,
  AgentSchema,
  CampaignSchema,
  GetAccessOverviewResponseSchema,
  GetActiveCampaignResponseSchema,
  GetAdmissionModeResponseSchema,
  GetCampaignRosterResponseSchema,
  GetCampaignTagsResponseSchema,
  GetCurrentUserResponseSchema,
  GetInvitationResponseSchema,
  GetSessionResponseSchema,
  InvitationKind,
  ListCampaignsResponseSchema,
  ListKnowledgeProposalsResponseSchema,
  ListNodesResponseSchema,
  ListVoicesResponseSchema,
  NodeSchema,
  NodeType,
  SetActiveCampaignResponseSchema,
  UserSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { routeTree } from "./router";

// Pins the Go↔TS URL contracts owned by internal/auth/oauth.go:
//   - /login?error=not_authorized (notAuthorizedRedirect): the admission
//     denial signal — an allowlist miss (ADR-0041) or an open-mode suspension
//     (ADR-0055) — the login route must surface as the banner.
//   - /onboarding/create-tenant (onboardingRedirect, ADR-0055): where the OAuth
//     callback 302s a fresh open-mode signup; the route must exist top-level and
//     render the name-your-Tenant screen.
//   - /join/<token> (ADR-0065): the page an invitation link opens, where the
//     callback bounces a refused join with ?error=invalid or
//     ?error=aup_required, and whose Discord start is
//     /auth/discord/login?join=<token>&aup=1.
// The component tests cover the screens' props/behaviour; these cover the
// URL→screen wiring, so a drift on either side of a contract fails a test.

// A minimal backend for the routes under test: the login screen probes
// GetAdmissionMode (allowlist keeps today's framing), the onboarding screen and
// the AuthGate probe GetCurrentUser (answered with the pre-provisioned Tenant
// name), and the campaign routes read one campaign — a Butler, one NPC and that
// NPC's wiki entry — so a deep link has something real to land on.
// `access` tunes the ADR-0065 answers: whether the signed-in user is a Platform
// Admin, and which AdminService calls were made (none may be, for a non-admin).
// `scopes` records the campaign_id every ListNodes call named (#692), and
// `noCampaign` answers the ambient Active Campaign with NotFound (a Tenant with
// no campaign yet). Two campaigns exist: c1 (the Active Campaign) and c2; a
// scope naming "c-archived" is refused as archived, any other as not found.
type Access = {
  platformAdmin?: boolean;
  adminCalls?: string[];
  invitationTokens?: string[];
  scopes?: string[];
  noCampaign?: boolean;
  /** The GM's default (the unscoped answer); c1 when unset. Read per call, so a test can move it. */
  defaultCampaign?: "c1" | "c2";
  /** Campaigns archived since the test began (read per call). */
  archived?: Set<string>;
  /** Holds unscoped GetActiveCampaign until resolved (tests forward guard, #778). */
  holdUnscopedActive?: Promise<void>;
};

const campaigns = {
  c1: create(CampaignSchema, { id: "c1", name: "The Sunless Citadel", system: "5e", language: "en" }),
  c2: create(CampaignSchema, { id: "c2", name: "Tides over Saltmarsh", system: "5e", language: "en" }),
};

function scoped(campaignId: string, access: Access = {}) {
  if (campaignId === "") {
    if (access.noCampaign) throw new ConnectError("no active campaign", Code.NotFound);
    return campaigns[access.defaultCampaign ?? "c1"];
  }
  if (campaignId === "c-archived" || access.archived?.has(campaignId)) {
    throw new ConnectError(
      "campaign is archived",
      Code.FailedPrecondition,
      new Headers({ "Glyphoxa-Error-Reason": "campaign_archived" }),
    );
  }
  // The server parses the id as a UUID first (internal/rpc campaign scope).
  if (campaignId === "not a uuid") throw new ConnectError("invalid campaign_id", Code.InvalidArgument);
  const c = campaigns[campaignId as keyof typeof campaigns];
  if (!c) throw new ConnectError("campaign not found", Code.NotFound);
  return c;
}

function testTransport(access: Access = {}) {
  const campaign = campaigns.c1;
  return createRouterTransport(({ service }) => {
    service(AuthService, {
      getAdmissionMode: () =>
        create(GetAdmissionModeResponseSchema, { admissionMode: AdmissionMode.ALLOWLIST }),
      getCurrentUser: () =>
        create(GetCurrentUserResponseSchema, {
          user: create(UserSchema, { name: "Rin", role: "operator", avatar: "" }),
          tenantId: "5b3f7c1e-0000-0000-0000-000000000000",
          tenantName: "Rin's Table",
          hasOwnTenant: true,
          isPlatformAdmin: access.platformAdmin ?? false,
        }),
      // Any token previews as a live access invitation, except "dead".
      getInvitation: (req) => {
        access.invitationTokens?.push(req.token);
        return create(GetInvitationResponseSchema, {
          valid: req.token !== "dead",
          kind: InvitationKind.ACCESS,
          inviterName: "Sora Vance",
        });
      },
    });
    service(AdminService, {
      getAccessOverview: () => {
        access.adminCalls?.push("getAccessOverview");
        return create(GetAccessOverviewResponseSchema, { admissionMode: AdmissionMode.ALLOWLIST });
      },
    });
    service(VoiceService, { listVoices: () => create(ListVoicesResponseSchema, { voices: [] }) });
    service(SessionService, { getSession: () => create(GetSessionResponseSchema, { active: false }) });
    service(CampaignService, {
      getActiveCampaign: async (req) => {
        if (req.campaignId === "" && access.holdUnscopedActive) await access.holdUnscopedActive;
        return create(GetActiveCampaignResponseSchema, { campaign: scoped(req.campaignId, access) });
      },
      listCampaigns: () =>
        create(ListCampaignsResponseSchema, { campaigns: access.noCampaign ? [] : [campaign, campaigns.c2] }),
      listKnowledgeProposals: () => create(ListKnowledgeProposalsResponseSchema, { proposals: [] }),
      getCampaignRoster: (req) =>
        create(GetCampaignRosterResponseSchema, {
          campaign: scoped(req.campaignId, access),
          roster: [
            create(AgentSchema, { id: "butler-1", campaignId: "c1", role: "butler", name: "Glyphoxa", addressOnly: true }),
            create(AgentSchema, { id: "npc-1", campaignId: "c1", role: "character", name: "Bart", persona: "Grumbles." }),
          ],
        }),
      listNodes: (req) => {
        access.scopes?.push(req.campaignId);
        return create(ListNodesResponseSchema, {
          nodes: [create(NodeSchema, { id: "n-bart", nodeType: NodeType.NPC, name: "Bart of the Tankard", body: "" })],
        });
      },
      getCampaignTags: () => create(GetCampaignTagsResponseSchema, { entries: [] }),
      setActiveCampaign: (req) => {
        access.defaultCampaign = req.campaignId as "c1" | "c2";
        return create(SetActiveCampaignResponseSchema, { campaign: scoped(req.campaignId, access) });
      },
    });
  });
}

// The query client of the last renderAt, for a test that refetches.
let lastQueryClient = makeQueryClient();

function renderAt(path: string, access: Access = {}) {
  const router = createRouter({
    routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  lastQueryClient = makeQueryClient();
  render(
    <Providers transport={testTransport(access)} queryClient={lastQueryClient}>
      <RouterProvider router={router} />
    </Providers>,
  );
  return router;
}

describe("loginRoute ?error=not_authorized contract", () => {
  it("renders the not-authorized banner for /login?error=not_authorized", async () => {
    renderAt("/login?error=not_authorized");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      /isn't authorized here/i,
    );
  });

  it("renders the signups-paused banner for /login?error=signups_paused (ADR-0069)", async () => {
    renderAt("/login?error=signups_paused");
    expect(await screen.findByRole("alert")).toHaveTextContent(/new signups are paused/i);
  });

  it("renders the guest-limit banner for /login?error=guest_limit (ADR-0069)", async () => {
    renderAt("/login?error=guest_limit");
    expect(await screen.findByRole("alert")).toHaveTextContent(/as many guests as its plan allows/i);
  });

  it("renders no banner on a plain /login visit", async () => {
    renderAt("/login");
    await screen.findByRole("link", { name: /continue with discord/i });
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("renders no banner for an unrecognized error value", async () => {
    renderAt("/login?error=server_flu");
    await screen.findByRole("link", { name: /continue with discord/i });
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });
});

describe("onboardingRoute /onboarding/create-tenant contract", () => {
  it("renders the name-your-Tenant screen at /onboarding/create-tenant", async () => {
    renderAt("/onboarding/create-tenant");
    expect(await screen.findByLabelText(/name your table/i)).toHaveValue("Rin's Table");
  });
});

// The join page's three URL contracts with the OAuth carve-out (ADR-0065). The
// component tests cover what the page says; these pin that the URLs mean it.
describe("joinRoute /join/$token contract", () => {
  it("renders the join page for /join/<token>, outside the shell, and previews THAT token", async () => {
    const invitationTokens: string[] = [];
    renderAt("/join/tok-moonlit-harbor", { invitationTokens });
    expect(await screen.findByRole("heading", { name: "Sora Vance invited you to Glyphoxa" })).toBeInTheDocument();
    expect(invitationTokens).toEqual(["tok-moonlit-harbor"]);
    // No AuthGate, no shell chrome: the visitor has no session.
    expect(screen.queryByRole("navigation", { name: "Main navigation" })).not.toBeInTheDocument();
  });

  it("starts Discord OAuth at /auth/discord/login?join=<token>&aup=1 once the terms are ticked", async () => {
    renderAt("/join/tok-moonlit-harbor");
    await screen.findByRole("heading", { name: "Sora Vance invited you to Glyphoxa" });
    expect(screen.queryByRole("link", { name: "Continue with Discord" })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("checkbox"));
    expect(screen.getByRole("link", { name: "Continue with Discord" })).toHaveAttribute(
      "href",
      "/auth/discord/login?join=tok-moonlit-harbor&aup=1",
    );
  });

  it("surfaces ?error=invalid: the link no longer works or is for a different Discord account", async () => {
    renderAt("/join/tok-moonlit-harbor?error=invalid");
    expect(await screen.findByRole("alert")).toHaveTextContent(
      /the link no longer works, or it is for a different Discord account/,
    );
  });

  it("surfaces ?error=aup_required", async () => {
    renderAt("/join/tok-moonlit-harbor?error=aup_required");
    expect(await screen.findByRole("alert")).toHaveTextContent(/accept the Terms of Use below before joining/);
  });

  it("renders the dead-link page for a token that no longer works", async () => {
    renderAt("/join/dead");
    expect(await screen.findByRole("heading", { name: "This invitation link no longer works" })).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("shows no banner for an error code it does not know", async () => {
    renderAt("/join/tok-moonlit-harbor?error=something_else");
    await screen.findByRole("heading", { name: "Sora Vance invited you to Glyphoxa" });
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });
});

// The Admin screen (ADR-0065) exists for a Platform Admin only. For anyone
// else /admin is a URL that does not exist: the app's normal not-found page,
// and not one AdminService call.
describe("admin route (ADR-0065)", () => {
  it("renders the Admin screen for a Platform Admin", async () => {
    const adminCalls: string[] = [];
    renderAt("/c/c1/admin", { platformAdmin: true, adminCalls });
    expect(await screen.findByRole("heading", { level: 1, name: "Admin" })).toBeInTheDocument();
    expect(await screen.findByRole("heading", { level: 2, name: "People" })).toBeInTheDocument();
    expect(adminCalls).toEqual(["getAccessOverview"]);
    const nav = screen.getByRole("navigation", { name: "Main navigation" });
    expect(within(nav).getByRole("link", { name: "Admin" })).toHaveAttribute("aria-current", "page");
  });

  it("gives a non-admin who types the URL the not-found page, and never calls AdminService", async () => {
    const adminCalls: string[] = [];
    renderAt("/c/c1/admin", { adminCalls });
    expect(await screen.findByRole("heading", { level: 1, name: "Not found" })).toBeInTheDocument();
    // The not-found page lists where one CAN go — and Admin is not among it.
    const nav = screen.getByRole("navigation", { name: "Go somewhere that exists" });
    expect(within(nav).getByRole("link", { name: "Setup" })).toBeInTheDocument();
    expect(within(nav).queryByRole("link", { name: "Admin" })).not.toBeInTheDocument();
    expect(
      within(screen.getByRole("navigation", { name: "Main navigation" })).queryByRole("link", { name: "Admin" }),
    ).not.toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "People" })).not.toBeInTheDocument();
    // Settle every read the shell started before concluding none was Admin's.
    await screen.findByRole("group", { name: /campaign.*the sunless citadel/i });
    expect(adminCalls).toEqual([]);
  });
});

// Where the app opens (ADR-0063 amendment): a signed-in GM lands on the home of
// their campaign, not on API keys.
describe("campaign-first landing", () => {
  it("opens the campaign index on the campaign's Overview", async () => {
    const router = renderAt("/c/c1/");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"),
    );
    // The Overview itself renders — campaign header and a tile per view.
    expect(await screen.findByRole("heading", { level: 1, name: "The Sunless Citadel" })).toBeInTheDocument();
    expect(screen.getByRole("list", { name: "Sections of this campaign" })).toBeInTheDocument();
  });

  it("the redirect replaces the index entry, so Back does not bounce", async () => {
    const router = renderAt("/c/c1");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"),
    );
    expect(router.history.length).toBe(1);
  });
});

// The Campaign view lives in the path (ADR-0063): /campaign/:view. A bare
// /campaign visit — and any pre-ADR-0063 ?view=/?node= deep link (#591) — must
// redirect onto the path so old bookmarks and palette links keep working.
describe("campaign view path (ADR-0063)", () => {
  it("redirects a bare /campaign to the Overview", async () => {
    const router = renderAt("/c/c1/campaign");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"),
    );
  });

  it("redirects an unknown view to the Overview instead of a dead end", async () => {
    const router = renderAt("/c/c1/campaign/npcs");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"),
    );
    expect(screen.queryByRole("heading", { name: "Not found" })).not.toBeInTheDocument();
  });

  it.each(["overview", "cast", "scenes", "knowledge", "maps", "players", "proposals", "planning", "settings"])(
    "serves /campaign/%s as itself",
    async (view) => {
      const router = renderAt(`/c/c1/campaign/${view}`);
      expect(await screen.findByRole("heading", { level: 1, name: "The Sunless Citadel" })).toBeInTheDocument();
      expect(router.state.location.pathname).toBe(`/c/c1/campaign/${view}`);
    },
  );

  it("maps a legacy ?view= deep link onto the path", async () => {
    const router = renderAt("/c/c1/campaign?view=players");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/players"),
    );
    expect(router.state.location.search).toEqual({});
  });

  it("an unknown ?view= value falls back to the Overview", async () => {
    const router = renderAt("/c/c1/campaign?view=nonsense");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"),
    );
  });

  it("a hand-edited ?node= on another view redirects to knowledge", async () => {
    // ?node= only means something on the knowledge view; subviewRoute's
    // beforeLoad owns the correction. The param rides along: on the wiki it IS
    // the open entry (the panel's controlled selection), so it stays.
    const router = renderAt("/c/c1/campaign/cast?node=n-bart");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/knowledge"),
    );
    expect(router.state.location.search).toEqual({ node: "n-bart" });
  });

  it("a legacy ?node= link lands on knowledge and opens that entry's page, keeping the param", async () => {
    const router = renderAt("/c/c1/campaign?node=n-bart");
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/knowledge"),
    );
    // The redirect carries ?node= along and the wiki opens that entry's read
    // page from it. The URL keeps naming the entry, so the link is shareable
    // and Back steps through the entries the GM followed. This is the whole
    // chain through the real route layer.
    const page = await screen.findByTestId("entry-view");
    expect(within(page).getByRole("heading", { level: 2, name: "Bart of the Tankard" })).toBeInTheDocument();
    expect(router.state.location.search).toEqual({ node: "n-bart" });
  });

  // The wiki registers ?node= as guarded selection state: browser Back that
  // would replace an editor holding unsaved typing asks first, through the
  // real route layer, and Cancel keeps both the entry and the typing. Back is a
  // real popstate here (browser history): TanStack's memory history consults
  // blockers only on push/replace, so it cannot stand in for the Back button.
  it("browser Back away from an entry with unsaved edits asks first", async () => {
    window.history.replaceState(null, "", "/c/c1/campaign/knowledge");
    const router = createRouter({ routeTree, history: createBrowserHistory() });
    try {
      render(
        <Providers transport={testTransport()} queryClient={makeQueryClient()}>
          <RouterProvider router={router} />
        </Providers>,
      );
      fireEvent.click(await screen.findByRole("button", { name: "Bart of the Tankard" }));
      await waitFor(() => expect(router.state.location.search).toEqual({ node: "n-bart" }));
      const page = await screen.findByTestId("entry-view");
      fireEvent.click(within(page).getByRole("button", { name: "Edit" }));
      fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Bart the Bold" } });

      act(() => window.history.back());
      expect(await screen.findByText("Discard unsaved changes?")).toBeInTheDocument();
      fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
      await waitFor(() => expect(screen.queryByText("Discard unsaved changes?")).not.toBeInTheDocument());
      expect(router.state.location.search).toEqual({ node: "n-bart" });
      expect((screen.getByLabelText("Name") as HTMLInputElement).value).toBe("Bart the Bold");
    } finally {
      router.history.destroy();
      window.history.replaceState(null, "", "/");
    }
  });

  it("?agent= belongs on Cast: any other view redirects there, and Cast consumes it", async () => {
    const router = renderAt("/c/c1/campaign/overview?agent=npc-1");
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaign/cast"));
    // Cast opens on that NPC (not the Butler, the default selection)…
    await waitFor(() =>
      expect((screen.getByLabelText("Personality & backstory") as HTMLTextAreaElement).value).toBe("Grumbles."),
    );
    // …and the param is consumed.
    await waitFor(() => expect(router.state.location.search).toEqual({}));
  });

  it("a URL carrying both ?node= and ?agent= stays on the wiki: the losing ?agent= is dropped, not followed later", async () => {
    // ?node= wins the view. Were ?agent= left in the URL, it would resurface
    // the moment the GM closes the entry (which clears ?node=): beforeLoad
    // would then see only ?agent= and bounce them off the wiki, onto Cast.
    const router = renderAt("/c/c1/campaign/knowledge?node=n-bart&agent=npc-1");
    const page = await screen.findByTestId("entry-view");
    expect(within(page).getByRole("heading", { level: 2, name: "Bart of the Tankard" })).toBeInTheDocument();
    await waitFor(() => expect(router.state.location.search).toEqual({ node: "n-bart" }));

    fireEvent.click(within(page).getByRole("button", { name: "Close entry" }));
    await waitFor(() => expect(router.state.location.search).toEqual({}));
    expect(router.state.location.pathname).toBe("/c/c1/campaign/knowledge");
  });

  it("a bare /campaign?agent= link goes straight to Cast", async () => {
    const router = renderAt("/c/c1/campaign?agent=npc-1");
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaign/cast"));
  });
});

describe("campaigns screen", () => {
  it("serves the list of campaigns at /c/:campaignId/campaigns", async () => {
    renderAt("/c/c1/campaigns");
    expect(await screen.findByRole("heading", { level: 1, name: "Campaigns" })).toBeInTheDocument();
    const list = await screen.findByRole("list", { name: "Your campaigns" });
    expect(list).toHaveTextContent("The Sunless Citadel");
    expect(screen.getByRole("button", { name: "Open The Sunless Citadel" })).toBeInTheDocument();
  });

  it("still answers an unknown screen with the in-shell not-found page", async () => {
    renderAt("/c/c1/nonsense");
    expect(await screen.findByRole("heading", { name: "Not found" })).toBeInTheDocument();
    // …which lists the real destinations.
    expect(screen.getByRole("navigation", { name: "Go somewhere that exists" })).toBeInTheDocument();
  });
});

// The navigation seam in the REAL tree: screens are router-free and move
// through useScreenNav(), which the tenant layout provides (RouterScreenNav).
// screenNav.test.tsx covers the seam's rules on a stand-in tree; these pin that
// the app's own layout actually wires it — a screen that navigated into the
// inert default would do nothing at all.
describe("navigation seam wiring", () => {
  it("a router-free screen navigates: Open on the Campaigns screen lands on the Overview", async () => {
    const router = renderAt("/c/c1/campaigns");
    fireEvent.click(await screen.findByRole("button", { name: "Open The Sunless Citadel" }));
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"),
    );
  });

  it("a panel's cross-view jump navigates: an Overview tile opens its view", async () => {
    const router = renderAt("/c/c1/campaign/overview");
    const tiles = await screen.findByRole("list", { name: "Sections of this campaign" });
    fireEvent.click(within(tiles).getByRole("button", { name: /^World wiki/ }));
    await waitFor(() =>
      expect(router.state.location.pathname).toBe("/c/c1/campaign/knowledge"),
    );
    expect(await screen.findByRole("button", { name: "Edit Bart of the Tankard" })).toBeInTheDocument();
  });
});

// The Campaign Scope in the URL (#692): /c/<id>/… is about that campaign, every
// request says so, and every link the app ever handed out under /t/… still
// lands on the same screen — now in the campaign it means.
describe("campaign scope routes (#692)", () => {
  it("serves /c/<id>/campaign/overview as that campaign, and its requests name it", async () => {
    const scopes: string[] = [];
    renderAt("/c/c2/campaign/knowledge", { scopes });
    expect(await screen.findByRole("heading", { level: 1, name: "Tides over Saltmarsh" })).toBeInTheDocument();
    await waitFor(() => expect(scopes.length).toBeGreaterThan(0));
    expect(new Set(scopes)).toEqual(new Set(["c2"]));
  });

  it("forwards an old /t/default/ deep link to the Active Campaign's /c/ URL, keeping view and search", async () => {
    const router = renderAt("/t/default/campaign/cast?agent=npc-1");
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaign/cast"));
    // Cast consumes ?agent= — it arrived.
    await waitFor(() =>
      expect((screen.getByLabelText("Personality & backstory") as HTMLTextAreaElement).value).toBe("Grumbles."),
    );
    expect(router.history.length).toBe(1);
  });

  it("forwards on the CURRENT default, not the one cached at sign-in (the default moved since)", async () => {
    const access: Access = {};
    const router = renderAt("/t/default", access);
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"));
    await screen.findByRole("navigation", { name: "Main navigation" });
    // Another tab, or Discord, makes c2 the default; this tab then follows an
    // in-app link back to the entry ("Open my table", the not-found home).
    access.defaultCampaign = "c2";
    await act(() => router.navigate({ to: "/t/default" } as never));
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c2/campaign/overview"));
  });

  it("shows no Main navigation while the unscoped /t/default forward read is held (#778)", async () => {
    let release!: () => void;
    const access: Access = {
      holdUnscopedActive: new Promise<void>((resolve) => {
        release = resolve;
      }),
    };
    const router = renderAt("/t/default", access);
    expect(screen.queryByRole("navigation", { name: "Main navigation" })).not.toBeInTheDocument();
    await act(async () => {
      release();
    });
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"));
    await screen.findByRole("navigation", { name: "Main navigation" });
  });

  it("keeps the hash on the forward", async () => {
    const router = renderAt("/t/default/campaign/overview#recent");
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"));
    expect(router.state.location.hash).toBe("recent");
  });

  it("forwards any old tenant slug and screen (/t/acme/session)", async () => {
    const router = renderAt("/t/acme/session");
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/session"));
  });

  it("forwards the old tenant index to the campaign's Overview", async () => {
    const router = renderAt("/t/default");
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaign/overview"));
    expect(router.history.length).toBe(1);
  });

  it("forwards a /t/guest-<id>/ link to /c/<id>/", async () => {
    const router = renderAt("/t/guest-c2/session?session=s9");
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c2/session"));
    expect(router.state.location.search).toEqual({ session: "s9" });
  });

  it("keeps a Tenant with no campaign yet on the entry shell, with the first-campaign card", async () => {
    const router = renderAt("/t/default/campaign/overview", { noCampaign: true });
    expect(await screen.findByRole("heading", { name: /create your first campaign/i })).toBeInTheDocument();
    expect(router.state.location.pathname).toBe("/t/default/campaign/overview");
  });

  it("canonicalises any other slug to /t/default/ when there is no campaign", async () => {
    const router = renderAt("/t/anything/configuration", { noCampaign: true });
    await waitFor(() => expect(router.state.location.pathname).toBe("/t/default/configuration"));
  });

  it("says a campaign this Workspace does not have is unavailable, and mounts no shell", async () => {
    renderAt("/c/nope/campaign/overview");
    expect(await screen.findByRole("heading", { name: "This campaign isn't available" })).toBeInTheDocument();
    expect(screen.queryByRole("navigation", { name: "Main navigation" })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Open my table" })).toHaveAttribute("href", "/t/default");
  });

  it("says an archived campaign is archived", async () => {
    renderAt("/c/c-archived/session");
    expect(await screen.findByRole("heading", { name: "This campaign isn't available" })).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent(/archived/i);
    expect(screen.queryByRole("navigation", { name: "Main navigation" })).not.toBeInTheDocument();
  });

  it("says a malformed campaign id is unavailable", async () => {
    renderAt("/c/not a uuid/campaign/overview");
    expect(await screen.findByRole("heading", { name: "This campaign isn't available" })).toBeInTheDocument();
    expect(screen.queryByRole("navigation", { name: "Main navigation" })).not.toBeInTheDocument();
  });

  it("takes the shell down when the open campaign is archived elsewhere (another tab, another device)", async () => {
    const access: Access = { archived: new Set() };
    renderAt("/c/c2/campaign/knowledge", access);
    await screen.findByRole("navigation", { name: "Main navigation" });

    access.archived?.add("c2");
    await act(() => lastQueryClient.invalidateQueries());
    expect(await screen.findByRole("heading", { name: "This campaign isn't available" })).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent(/archived/i);
    expect(screen.queryByRole("navigation", { name: "Main navigation" })).not.toBeInTheDocument();
  });

  it("remounts the shell on another campaign: nothing a tab holds crosses over, even with that campaign cached", async () => {
    const router = renderAt("/c/c2/campaigns");
    await screen.findByRole("heading", { level: 1, name: "Campaigns" });
    await act(() => router.navigate({ to: "/c/c1/campaigns" } as never));
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c1/campaigns"));
    fireEvent.click(await screen.findByRole("button", { name: /search or jump to/i }));
    fireEvent.change(await screen.findByPlaceholderText("Search or jump to…"), { target: { value: "Bart" } });

    // c2's probe is cached, so the scope check passes at once: only the key
    // on the shell stands between c1's open palette and c2's page.
    await act(() => router.navigate({ to: "/c/c2/campaigns" } as never));
    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c2/campaigns"));
    await screen.findByRole("heading", { level: 1, name: "Campaigns" });
    expect(screen.queryByPlaceholderText("Search or jump to…")).not.toBeInTheDocument();
  });

  it("a switch over unsaved edits asks once, then moves the tab without the route guard asking again", async () => {
    const router = renderAt("/c/c1/campaign/cast?agent=npc-1");
    const persona = await screen.findByLabelText("Personality & backstory");
    await waitFor(() => expect((persona as HTMLTextAreaElement).value).toBe("Grumbles."));
    fireEvent.change(persona, { target: { value: "Grumbles louder." } });

    fireEvent.click(screen.getByTestId("campaign-switcher-trigger"));
    fireEvent.click(await screen.findByRole("button", { name: /Tides over Saltmarsh/ }));
    fireEvent.click(within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Discard changes" }));

    await waitFor(() => expect(router.state.location.pathname).toBe("/c/c2/campaign/cast"));
    // The GM said yes once; the navigation must not ask a second time.
    expect(screen.queryByText("Discard unsaved changes?")).not.toBeInTheDocument();
  });

  it("links the sidebar within the campaign", async () => {
    renderAt("/c/c2/session");
    const nav = await screen.findByRole("navigation", { name: "Main navigation" });
    expect(within(nav).getByRole("link", { name: "World wiki" })).toHaveAttribute("href", "/c/c2/campaign/knowledge");
    expect(within(nav).getByRole("link", { name: "Setup" })).toHaveAttribute("href", "/c/c2/configuration");
  });
});
