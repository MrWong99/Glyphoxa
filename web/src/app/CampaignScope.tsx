import { createContext, Fragment, lazy, Suspense, useContext, useMemo, type ReactNode } from "react";
import { Code, ConnectError, type Transport } from "@connectrpc/connect";
import { TransportProvider, useQuery, useTransport } from "@connectrpc/connect-query";
import { Link } from "@tanstack/react-router";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import { OWN_WORKSPACE_SLUG } from "@/app/workspace";
import { useI18n } from "@/i18n";
import { campaignTransport } from "@/lib/campaignTransport";
import { errorReason } from "@/lib/connectError";

const WorkspaceNotice = lazy(() =>
  import("@/app/WorkspaceNotice").then((m) => ({ default: m.WorkspaceNotice })),
);

// CampaignScope is the Campaign Scope of a /c/:campaignId tab (#692): the
// campaign the URL names, put on every request below it (lib/campaignTransport
// — and so into every query key) and checked once before anything mounts.
//
//   - the check is GetActiveCampaign through the scoped transport: the server
//     validates the named campaign against the session's Workspace (Tenant,
//     guest pin, archived) and answers with it;
//   - a campaign this Workspace does not have — deleted, a typo, another
//     account's link — or one that is archived gets a plain page saying so,
//     and no shell;
//   - everything below is keyed by the campaign: moving to another campaign
//     remounts the whole shell, so no draft, selection or open dialog of one
//     campaign survives into the next (the WorkspaceGate's pattern, one level
//     down).

type Scope = { campaignId: string; base: Transport };

const ScopeContext = createContext<Scope | undefined>(undefined);

/** The campaign this tab is about; undefined outside a /c/ tree (the entry shell, a test). */
export function useCampaignId(): string | undefined {
  return useContext(ScopeContext)?.campaignId;
}

/**
 * The transport WITHOUT the Campaign Scope: for the few reads that are about
 * the GM's default campaign rather than this tab's (the Active Campaign that
 * Discord and the web landing follow). Outside a scope it is the app's own.
 */
export function useUnscopedTransport(): Transport {
  const scope = useContext(ScopeContext);
  const transport = useTransport();
  return scope?.base ?? transport;
}

export function CampaignScope({ campaignId, children }: { campaignId: string; children: ReactNode }) {
  const base = useTransport();
  const scope = useMemo<Scope>(() => ({ campaignId, base }), [campaignId, base]);
  const scoped = useMemo(() => campaignTransport(base, campaignId), [base, campaignId]);
  return (
    <ScopeContext.Provider value={scope}>
      <TransportProvider transport={scoped}>
        <ScopeGate campaignId={campaignId}>{children}</ScopeGate>
      </TransportProvider>
    </ScopeContext.Provider>
  );
}

// unavailable says which page a refused probe gets, or null when the refusal
// is not about the campaign (a network blip: the shell has its own errors).
function unavailable(error: unknown): "gone" | "archived" | null {
  const ce = ConnectError.from(error);
  if (ce.code === Code.FailedPrecondition && errorReason(ce) === "campaign_archived") return "archived";
  if (ce.code === Code.NotFound || ce.code === Code.InvalidArgument) return "gone";
  return null;
}

function ScopeGate({ campaignId, children }: { campaignId: string; children: ReactNode }) {
  const { t } = useI18n();
  // The same cache entry the shell reads for the campaign's name, so a
  // passing check costs no second request.
  const probe = useQuery(CampaignService.method.getActiveCampaign, {}, { retry: false });

  if (probe.isPending) return <div className="gx-auth-boot" aria-busy="true" aria-label={t("common.loading")} />;

  // A refusal about the campaign counts even with an earlier answer still in
  // the cache: archived or deleted from another tab or device, the campaign is
  // gone from under this tab, and its shell must not stay up. (A network blip
  // is no such refusal — unavailable() says null — and leaves the shell alone.)
  const refused = probe.isError ? unavailable(probe.error) : null;
  if (refused) {
    return (
      <Suspense fallback={<div className="gx-auth-boot" aria-busy="true" aria-label={t("common.loading")} />}>
        <WorkspaceNotice
          title={t("access.campaignUnavailableTitle")}
          body={refused === "archived" ? t("access.campaignArchivedBody") : t("access.campaignUnavailableBody")}
        >
          <Link className="gx-btn gx-btn--secondary gx-btn--sm" to="/t/$tenantSlug" params={{ tenantSlug: OWN_WORKSPACE_SLUG }}>
            {t("access.openMyTable")}
          </Link>
        </WorkspaceNotice>
      </Suspense>
    );
  }

  return <Fragment key={campaignId}>{children}</Fragment>;
}
