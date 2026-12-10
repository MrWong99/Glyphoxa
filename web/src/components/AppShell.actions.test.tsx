import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import type { AnchorHTMLAttributes, ReactNode } from "react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";

import {
  CampaignSchema,
  CampaignService,
  GetActiveCampaignResponseSchema,
  GetCurrentUserResponseSchema,
  GetSessionResponseSchema,
  GuestRight,
  ListCampaignsResponseSchema,
  ListKnowledgeProposalsResponseSchema,
  SessionService,
  UserSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { useActionHost } from "@/actions/ActionHost";
import { Providers } from "@/app/Providers";
import { CurrentUserProvider, toCurrentUser, type CurrentUser } from "@/app/currentUser";
import { makeQueryClient } from "@/lib/queryClient";
import { guestUser } from "@/test/guest";

// Table Actions (ADR-0070) reach a screen through the shell: it mounts the
// host around the screen and the palette for the GM, and not at all for a
// Campaign Guest. The router mock mirrors AppShell.test.tsx; here the Outlet —
// the screen — reports whether it has a host.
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
  Outlet: () => <ScreenProbe />,
  useParams: () => ({ screen: "session", view: undefined }),
  useNavigate: () => vi.fn(),
}));

import { AppShell } from "./AppShell";

function ScreenProbe() {
  const host = useActionHost();
  return <div data-testid="screen">{host ? "table actions" : "no table actions"}</div>;
}

const gm = toCurrentUser(
  create(GetCurrentUserResponseSchema, { user: create(UserSchema, { name: "Sora Vance", role: "operator" }) }),
) as CurrentUser;

function renderShell(user: CurrentUser) {
  const calls: string[] = [];
  const campaign = create(CampaignSchema, { id: "c1", name: "The Sunless Citadel" });
  // Every call that leaves the shell is noted, answered or not.
  const transport = createRouterTransport(
    ({ service }) => {
      service(CampaignService, {
        listCampaigns: () => create(ListCampaignsResponseSchema, { campaigns: [campaign] }),
        getActiveCampaign: () => create(GetActiveCampaignResponseSchema, { campaign }),
        listKnowledgeProposals: () => create(ListKnowledgeProposalsResponseSchema, {}),
      });
      service(SessionService, { getSession: () => create(GetSessionResponseSchema, {}) });
    },
    {
      transport: {
        interceptors: [
          (next) => (req) => {
            calls.push(req.method.name);
            return next(req);
          },
        ],
      },
    },
  );
  render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <CurrentUserProvider user={user}>
        <AppShell scope={{ kind: "campaign", campaignId: "c1" }} user={user} />
      </CurrentUserProvider>
    </Providers>,
  );
  return { calls };
}

/** What the shell reads for its own chrome. */
const SHELL_READS = ["GetSession", "GetActiveCampaign", "ListKnowledgeProposals", "ListCampaigns"];

afterEach(cleanup);

describe("AppShell and Table Actions", () => {
  it("gives the GM's screen a Table Action host, and reads nothing more for it", async () => {
    const { calls } = renderShell(gm);
    expect(screen.getByTestId("screen")).toHaveTextContent("table actions");
    await waitFor(() => expect(calls).toContain("GetSession"));
    await waitFor(() => expect(calls).toContain("GetActiveCampaign"));
    // One live-session read, shared by the shell and the host; and nothing
    // the shell does not read for itself.
    expect(calls.filter((rpc) => rpc === "GetSession")).toHaveLength(1);
    expect(calls.filter((rpc) => rpc === "GetActiveCampaign")).toHaveLength(1);
    for (const rpc of calls) expect(SHELL_READS).toContain(rpc);
  });

  it("gives a Campaign Guest none", () => {
    renderShell(guestUser([GuestRight.WIKI_READ, GuestRight.MAPS_EDIT]));
    expect(screen.getByTestId("screen")).toHaveTextContent("no table actions");
  });
});
