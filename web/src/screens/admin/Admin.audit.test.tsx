import { describe, it, expect } from "vitest";
import { render, screen, fireEvent } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  AdminService,
  AdmissionMode,
  AuditEventSchema,
  AuditOutcomeCategory,
  GetAccessOverviewResponseSchema,
  ListAuditEventsResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { makeQueryClient } from "@/lib/queryClient";
import { Admin } from "./Admin";

describe("Admin screen Audit trail tab", () => {
  it("keeps Access as default tab and loads deployment-wide audit trail when Audit trail is selected", async () => {
    let auditCalls = 0;
    const transport = createRouterTransport(({ service }) => {
      service(AdminService, {
        getAccessOverview: () =>
          create(GetAccessOverviewResponseSchema, {
            admissionMode: AdmissionMode.ALLOWLIST,
            people: [],
            invitations: [],
          }),
        listAuditEvents: () => {
          auditCalls++;
          return create(ListAuditEventsResponseSchema, {
            events: [
              create(AuditEventSchema, {
                id: 1n,
                at: timestampFromDate(new Date("2026-12-20T10:00:00Z")),
                source: "web",
                action: "/glyphoxa.management.v1.AdminService/GrantAccess",
                outcome: "ok",
                outcomeCategory: AuditOutcomeCategory.OK,
                actorName: "Sora Vance",
                actorDiscordId: "100000000000000001",
                targets: { discord_user_id: "100000000000000002" },
              }),
            ],
          });
        },
      });
    });

    render(
      <Providers transport={transport} queryClient={makeQueryClient()}>
        <Admin />
      </Providers>,
    );

    // Default tab is Access; audit trail is not fetched yet.
    expect(await screen.findByRole("button", { name: "Access", pressed: true })).toBeInTheDocument();
    expect(auditCalls).toBe(0);

    // Switch to Audit trail tab.
    fireEvent.click(screen.getByRole("button", { name: "Audit trail", pressed: false }));
    expect(await screen.findByText("AdminService / GrantAccess")).toBeInTheDocument();
    expect(screen.getByText("Sora Vance")).toBeInTheDocument();
    expect(auditCalls).toBe(1);
  });
});
