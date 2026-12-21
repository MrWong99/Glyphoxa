import { describe, it, expect } from "vitest";
import { render, screen, fireEvent, waitFor, within } from "@testing-library/react";
import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { timestampDate, timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  AdminService,
  AuditEventSchema,
  AuditOutcomeCategory,
  CampaignSchema,
  CampaignService,
  ListAuditEventsResponseSchema,
  ListCampaignsResponseSchema,
  ListTenantAuditEventsResponseSchema,
  ProviderService,
  type AuditEvent,
  type ListAuditEventsRequest,
  type ListTenantAuditEventsRequest,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { AuditTrailView } from "./AuditTrailView";

const CAMP_A = "11111111-1111-1111-1111-111111111111";
const CAMP_B = "22222222-2222-2222-2222-222222222222";
const DAY_MS = 24 * 60 * 60 * 1000;

const event = (init: MessageInitShape<typeof AuditEventSchema>): AuditEvent =>
  create(AuditEventSchema, {
    at: timestampFromDate(new Date("2026-12-20T15:30:00Z")),
    source: "web",
    outcome: "ok",
    outcomeCategory: AuditOutcomeCategory.OK,
    ...init,
  });

function renderAudit(mode: "admin" | "tenant", transport: ReturnType<typeof createRouterTransport>) {
  return render(
    <Providers transport={transport} queryClient={makeQueryClient()}>
      <AuditTrailView mode={mode} />
    </Providers>,
  );
}

describe("AuditTrailView", () => {
  it("renders GDPR-minimal admin columns, filters by actor/action/campaign, paginates, and exposes no IP/UA/CSV UI", async () => {
    const requests: ListAuditEventsRequest[] = [];
    const transport = createRouterTransport(({ service }) => {
      service(AdminService, {
        listAuditEvents: (req) => {
          requests.push(req);
          if (req.pageToken === "page-2") {
            return create(ListAuditEventsResponseSchema, {
              events: [
                event({
                  id: 100n,
                  source: "discord",
                  action: "/glyphoxa start",
                  outcome: "ok",
                  outcomeCategory: AuditOutcomeCategory.OK,
                  actorName: "Ada Quill",
                  actorDiscordId: "31337",
                  tenantName: "Ada's Table",
                  campaignId: CAMP_A,
                  campaignName: "Saltmarsh",
                  targets: { guild_id: "999" },
                }),
              ],
            });
          }
          return create(ListAuditEventsResponseSchema, {
            events: [
              event({
                id: 101n,
                source: "web",
                action: "/glyphoxa.management.v1.CampaignService/DeleteNode",
                outcome: "denied_guest",
                outcomeCategory: AuditOutcomeCategory.DENIED,
                actorName: "Guest Gil",
                actorDiscordId: "40404",
                guest: true,
                tenantName: "Ada's Table",
                campaignId: CAMP_A,
                campaignName: "Saltmarsh",
                targets: { id: "node-7" },
              }),
            ],
            nextPageToken: "page-2",
          });
        },
      });
    });

    renderAudit("admin", transport);

    const table = await screen.findByRole("table", { name: "Audit trail events" });
    // Columns are strictly GDPR-minimal: no IP, no User-Agent, no CSV export button.
    const headers = within(table)
      .getAllByRole("columnheader")
      .map((h) => h.textContent);
    expect(headers).toEqual(["Time", "Actor", "Source", "Action", "Campaign", "Targets", "Outcome"]);
    expect(screen.queryByRole("button", { name: /csv|export/i })).toBeNull();

    // Row renders actor, guest badge, formatted procedure, campaign, target IDs, and outcome.
    expect(within(table).getByText("Guest Gil")).toBeInTheDocument();
    expect(within(table).getByText("Guest")).toBeInTheDocument();
    expect(within(table).getByText("CampaignService / DeleteNode")).toBeInTheDocument();
    expect(within(table).getByText("Saltmarsh")).toBeInTheDocument();
    expect(within(table).getByText("id=node-7")).toBeInTheDocument();
    expect(within(table).getByText("Denied")).toBeInTheDocument();
    expect(within(table).getByText("denied_guest")).toBeInTheDocument();

    // Default window is ~30 days before now.
    expect(requests.length).toBeGreaterThanOrEqual(1);
    const firstSince = requests[0].since ? timestampDate(requests[0].since).getTime() : 0;
    const diffDays = (Date.now() - firstSince) / DAY_MS;
    expect(diffDays).toBeGreaterThan(29.5);
    expect(diffDays).toBeLessThan(30.5);

    // Load older events appends page 2 cleanly and hides the Load more button.
    fireEvent.click(screen.getByRole("button", { name: "Load older events" }));
    await waitFor(() => expect(within(table).getByText("/glyphoxa start")).toBeInTheDocument());
    expect(within(table).getByText("CampaignService / DeleteNode")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load older events" })).toBeNull();

    // Invalid campaign UUID shows inline error without issuing an RPC.
    const beforeInvalid = requests.length;
    fireEvent.change(screen.getByLabelText("Campaign"), { target: { value: "not-a-uuid" } });
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));
    expect(screen.getByText("Enter a valid campaign UUID to filter by campaign.")).toBeInTheDocument();
    expect(requests.length).toBe(beforeInvalid);

    // Valid campaign UUID + action + actor filters are sent to AdminService.ListAuditEvents.
    fireEvent.change(screen.getByLabelText("Campaign"), { target: { value: CAMP_B } });
    fireEvent.change(screen.getByLabelText("Action"), { target: { value: "DeleteNode" } });
    fireEvent.change(screen.getByLabelText("Actor"), { target: { value: "Ada" } });
    fireEvent.click(screen.getByRole("button", { name: "Apply" }));

    await waitFor(() => {
      const last = requests[requests.length - 1];
      expect(last.campaignId).toBe(CAMP_B);
      expect(last.action).toBe("DeleteNode");
      expect(last.actor).toBe("Ada");
      expect(last.pageToken).toBe("");
    });
  });

  it("renders Tenant GM view without Actor filter and supports empty and error states", async () => {
    let fail = true;
    const tenantRequests: ListTenantAuditEventsRequest[] = [];
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        listCampaigns: () =>
          create(ListCampaignsResponseSchema, {
            campaigns: [create(CampaignSchema, { id: CAMP_A, name: "Saltmarsh" })],
          }),
      });
      service(ProviderService, {
        listTenantAuditEvents: (req) => {
          tenantRequests.push(req);
          if (fail) {
            throw new ConnectError("db down", Code.Unavailable);
          }
          return create(ListTenantAuditEventsResponseSchema, { events: [] });
        },
      });
    });

    const qc = makeQueryClient();
    qc.setDefaultOptions({ queries: { retry: false } });
    render(
      <Providers transport={transport} queryClient={qc}>
        <AuditTrailView mode="tenant" />
      </Providers>,
    );

    // Tenant view does not render the admin-only Actor filter or any CSV export.
    expect(screen.queryByLabelText("Actor")).toBeNull();
    expect(screen.queryByRole("button", { name: /csv|export/i })).toBeNull();

    // Error state renders with Retry.
    expect(await screen.findByText("Could not load audit trail")).toBeInTheDocument();

    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));

    // Empty state renders once retry succeeds with zero events.
    expect(await screen.findByText("No matching events")).toBeInTheDocument();
    expect(tenantRequests.length).toBeGreaterThanOrEqual(2);
  });
});
