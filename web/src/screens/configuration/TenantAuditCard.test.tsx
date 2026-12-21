import { describe, it, expect } from "vitest";
import { render, screen, fireEvent, within } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  AuditEventSchema,
  AuditOutcomeCategory,
  CampaignSchema,
  CampaignService,
  ListCampaignsResponseSchema,
  ListTenantAuditEventsResponseSchema,
  ProviderService,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { TenantAuditCard } from "./TenantAuditCard";

describe("TenantAuditCard", () => {
  it("stays collapsed without querying until opened, then shows tenant-scoped events", async () => {
    let calls = 0;
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        listCampaigns: () =>
          create(ListCampaignsResponseSchema, {
            campaigns: [
              create(CampaignSchema, {
                id: "11111111-1111-1111-1111-111111111111",
                name: "Saltmarsh",
              }),
            ],
          }),
      });
      service(ProviderService, {
        listTenantAuditEvents: () => {
          calls++;
          return create(ListTenantAuditEventsResponseSchema, {
            events: [
              create(AuditEventSchema, {
                id: 7n,
                at: timestampFromDate(new Date("2026-12-20T12:00:00Z")),
                source: "web",
                action: "/glyphoxa.management.v1.CampaignService/UpdateNode",
                outcome: "ok",
                outcomeCategory: AuditOutcomeCategory.OK,
                actorName: "Mira",
                campaignId: "11111111-1111-1111-1111-111111111111",
                campaignName: "Saltmarsh",
                targets: { id: "npc-1" },
              }),
            ],
          });
        },
      });
    });

    render(
      <Providers transport={transport} queryClient={makeQueryClient()}>
        <TenantAuditCard />
      </Providers>,
    );

    const toggle = screen.getByRole("button", { name: /Activity & audit trail/i });
    expect(toggle).toHaveAttribute("aria-expanded", "false");
    expect(calls).toBe(0);

    fireEvent.click(toggle);
    expect(toggle).toHaveAttribute("aria-expanded", "true");
    const table = await screen.findByRole("table", { name: "Audit trail events" });
    expect(within(table).getByText("CampaignService / UpdateNode")).toBeInTheDocument();
    expect(within(table).getByText("Mira")).toBeInTheDocument();
    expect(within(table).getByText("Saltmarsh")).toBeInTheDocument();
    expect(calls).toBe(1);
  });
});
