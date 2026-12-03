import type { AnchorHTMLAttributes } from "react";
import { Link, Navigate, useParams } from "@tanstack/react-router";

import { OWN_WORKSPACE_SLUG } from "@/app/workspace";

// Where the shell lives (#692). Every screen of a campaign is under
// /c/<campaignId>/…: the campaign is in the URL, so a link, a bookmark and a
// second tab each say which campaign they are about, and every request the tab
// makes names it (lib/campaignTransport). The old /t/<slug>/… tree is the
// ENTRY: it redirects to the Active Campaign's /c/ URL, and only renders a
// shell itself while the Tenant has no campaign yet (Setup, the
// first-campaign card).

export type ShellScope = { kind: "campaign"; campaignId: string } | { kind: "entry"; tenantSlug: string };

/** The scope of the own Workspace's entry tree. */
export const ENTRY_SCOPE: ShellScope = { kind: "entry", tenantSlug: OWN_WORKSPACE_SLUG };

type LinkRest = Omit<AnchorHTMLAttributes<HTMLAnchorElement>, "href"> & { "data-active"?: string };

/**
 * A link to a screen (and, for the Campaign screen, a view) of the scope the
 * shell is in — or, without a screen, to the scope's index.
 */
export function ScreenLink({
  scope,
  screen,
  view,
  ...rest
}: { scope: ShellScope; screen?: string; view?: string } & LinkRest) {
  if (scope.kind === "campaign") {
    const { campaignId } = scope;
    if (screen === undefined) return <Link {...rest} to="/c/$campaignId" params={{ campaignId }} />;
    if (view === undefined)
      return <Link {...rest} to="/c/$campaignId/$screen" params={{ campaignId, screen }} />;
    return <Link {...rest} to="/c/$campaignId/$screen/$view" params={{ campaignId, screen, view }} />;
  }
  const { tenantSlug } = scope;
  if (screen === undefined) return <Link {...rest} to="/t/$tenantSlug" params={{ tenantSlug }} />;
  if (view === undefined) return <Link {...rest} to="/t/$tenantSlug/$screen" params={{ tenantSlug, screen }} />;
  return <Link {...rest} to="/t/$tenantSlug/$screen/$view" params={{ tenantSlug, screen, view }} />;
}

/** The scope the current route is in, or undefined outside both trees. */
export function useShellScope(): ShellScope | undefined {
  const { campaignId, tenantSlug } = useParams({ strict: false }) as { campaignId?: string; tenantSlug?: string };
  if (campaignId) return { kind: "campaign", campaignId };
  if (tenantSlug) return { kind: "entry", tenantSlug };
  return undefined;
}

/** Replaces the current history entry with a screen (and view) of the scope. */
export function ScreenRedirect({ scope, screen, view }: { scope: ShellScope; screen: string; view?: string }) {
  if (scope.kind === "campaign") {
    const { campaignId } = scope;
    return view === undefined ? (
      <Navigate to="/c/$campaignId/$screen" params={{ campaignId, screen }} replace />
    ) : (
      <Navigate to="/c/$campaignId/$screen/$view" params={{ campaignId, screen, view }} replace />
    );
  }
  const { tenantSlug } = scope;
  return view === undefined ? (
    <Navigate to="/t/$tenantSlug/$screen" params={{ tenantSlug, screen }} replace />
  ) : (
    <Navigate to="/t/$tenantSlug/$screen/$view" params={{ tenantSlug, screen, view }} replace />
  );
}
