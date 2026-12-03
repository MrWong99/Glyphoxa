import { useEffect, useRef, type ReactNode } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { useNavigate, useRouterState } from "@tanstack/react-router";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { CurrentUser } from "@/app/currentUser";
import { OWN_WORKSPACE_SLUG } from "@/app/workspace";
import { useI18n } from "@/i18n";
import { isNotFound } from "@/lib/connectError";

// EntryGate is the /t/:tenantSlug tree's forwarder (#692). Every link the app
// ever handed out — /t/default/campaign/cast?agent=…, a bookmark, the sign-in
// landing — lands here, and goes on to the /c/ URL of the SAME screen, view,
// search and hash in the campaign it means:
//
//   - a session acting as a guest Campaign → that Campaign;
//   - the own Workspace → the Active Campaign (the GM's default, the one
//     Discord acts on), read WITHOUT a Campaign Scope so the server resolves
//     it as ever;
//   - no campaign yet → the entry shell itself renders, campaign-less (the
//     first-campaign card, Setup), under the canonical /t/default/ prefix.
//
// Every forward replaces the history entry, so Back never bounces through it.

/** The part of a /t/<slug>/… URL after the slug: path, search and hash. */
export function restOf(location: { pathname: string; searchStr: string; hash: string }): string {
  const hash = location.hash === "" ? "" : location.hash.startsWith("#") ? location.hash : `#${location.hash}`;
  return `${location.pathname.replace(/^\/[tc]\/[^/]+/, "")}${location.searchStr}${hash}`;
}

export function EntryGate({
  tenantSlug,
  user,
  children,
}: {
  tenantSlug: string;
  user: CurrentUser;
  children: ReactNode;
}) {
  const { t } = useI18n();
  const navigate = useNavigate();
  const location = useRouterState({ select: (s) => s.location });
  const guestCampaign = user.guest?.campaignId;
  // retry:false like every other observer of this entry: "no campaign yet"
  // (CodeNotFound) is an answer, not a failure to back off from.
  // Refetched on every mount, and only an answer fetched SINCE this gate
  // mounted is followed: the cached one can be the default as it was at
  // sign-in, before a switch, another tab or Discord moved it.
  const activeQ = useQuery(
    CampaignService.method.getActiveCampaign,
    {},
    { retry: false, enabled: !guestCampaign, refetchOnMount: "always" },
  );
  const fresh = activeQ.isFetchedAfterMount;
  const target = guestCampaign ?? (fresh ? activeQ.data?.campaign?.id : undefined);
  const noCampaign = !target && fresh && activeQ.isError && isNotFound(activeQ.error);
  const canonical = noCampaign && tenantSlug !== OWN_WORKSPACE_SLUG;
  const rest = restOf(location);

  useEffect(() => {
    if (target) void navigate({ href: `/c/${target}${rest}`, replace: true });
    else if (canonical) void navigate({ href: `/t/${OWN_WORKSPACE_SLUG}${rest}`, replace: true });
  }, [target, canonical, rest, navigate]);

  // Answered once is answered: the campaign-less shell's own observers refetch
  // this entry, and a refetch of an answer without data reads as pending again
  // — which must not take the shell down under them.
  const answered = useRef(false);
  if (fresh && (activeQ.isError || activeQ.isSuccess)) answered.current = true;

  if (target || canonical || (!guestCampaign && !answered.current)) {
    return <div className="gx-auth-boot" aria-busy="true" aria-label={t("common.loading")} />;
  }
  return children;
}
