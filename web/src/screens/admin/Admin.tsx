import { useState } from "react";
import { useQuery } from "@connectrpc/connect-query";

import {
  AdminService,
  AdmissionMode,
  type GetAccessOverviewResponse,
} from "@gen/glyphoxa/management/v1/management_pb";
import { AuditTrailView } from "@/components/audit/AuditTrailView";
import { Alert } from "@/components/ui/Alert";
import { Page, PageHeader } from "@/components/ui/Page";
import { QueryBoundary } from "@/components/ui/QueryBoundary";
import { SegmentedControl } from "@/components/ui/SegmentedControl";
import { Skeleton } from "@/components/ui/Skeleton";
import { useI18n } from "@/i18n";
import { AddPersonCard } from "./AddPersonCard";
import { InvitationLinks } from "./InvitationLinks";
import { PeopleSection } from "./PeopleSection";

import "@/components/access/access.css";

// The Admin screen (ADR-0065 + ADR-0068 amendment): who may use this instance,
// whose tables may spend its Platform Keys, and the deployment-wide read-only
// Audit Trail. It exists for a Platform Admin only — the route (app/router.tsx)
// renders the not-found page for anyone else and never mounts this component,
// and every AdminService procedure re-checks on the server.
//
// Access tab: one read feeds the whole tab, AdminService.GetAccessOverview.
// Audit trail tab: deployment-wide GDPR-minimal trail via AdminService.ListAuditEvents
// (IP, user agent, and request payloads are excluded).
//
// What it deliberately does not do: open another table's Campaigns. A Platform
// Admin can cut a table off from here but cannot read it (ADR-0065, "no
// impersonation").
type AdminTab = "access" | "audit";

export function Admin() {
  const { t } = useI18n();
  const [tab, setTab] = useState<AdminTab>("access");
  const overview = useQuery(AdminService.method.getAccessOverview, {}, { enabled: tab === "access" });

  return (
    <Page className="gx-admin">
      <PageHeader title={t("shell.titleAdmin")} description={t("access.adminLede")} />
      <div className="gx-audit__tabs">
        <SegmentedControl
          label={t("audit.viewSwitchLabel")}
          value={tab}
          onChange={setTab}
          options={[
            { value: "access", label: t("audit.tabAccess") },
            { value: "audit", label: t("audit.tabAudit") },
          ]}
        />
      </div>
      {tab === "access" ? (
        <QueryBoundary
          query={overview}
          skeleton={<Skeleton.Row count={5} label={t("access.loading")} />}
          errorTitle={t("access.loadErrorTitle")}
        >
          {(data) => <AccessOverview data={data} />}
        </QueryBoundary>
      ) : (
        <AuditTrailView mode="admin" />
      )}
    </Page>
  );
}

function AccessOverview({ data }: { data: GetAccessOverviewResponse }) {
  const { t } = useI18n();
  // Only an explicit OPEN answer is treated as open sign-up. An unspecified
  // mode (a server that predates the field) reads as invite-only, the default
  // and the stricter of the two — the same fail-safe the login screen takes.
  const open = data.admissionMode === AdmissionMode.OPEN;

  return (
    <>
      {/* Part of the page, not an event: read in place (role=note), and in open
          mode it is the sentence that keeps the rest of the screen honest —
          grants and links are recorded there but do not gate sign-in. */}
      <Alert tone="info" role="note" className="gx-admin__mode">
        {open ? t("access.modeOpen") : t("access.modeInviteOnly")}
      </Alert>

      <PeopleSection people={data.people} open={open} />
      <AddPersonCard open={open} people={data.people} />
      <InvitationLinks invitations={data.invitations} open={open} />
    </>
  );
}
