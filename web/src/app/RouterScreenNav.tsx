import { useMemo, type ReactNode } from "react";
import { useNavigate, useParams, useSearch } from "@tanstack/react-router";

import { DEFAULT_CAMPAIGN_VIEW, isCampaignView } from "@/screens/campaign/views";
import type { ShellScope } from "./shellPaths";
import { OWN_WORKSPACE_SLUG } from "./workspace";
import {
  SCREENS,
  ScreenNavProvider,
  compactSearch,
  type ScreenName,
  type ScreenNav,
  type ScreenSearch,
} from "./screenNav";

// RouterScreenNav is the route layer's half of the navigation seam: it turns
// the router-free ScreenNav vocabulary (./screenNav.tsx) into TanStack Router
// navigations within the scope's tree (/c/:campaignId or the /t/ entry tree).
// Mounted once by each layout, ABOVE the shell, so shell
// components (the sidebar, the campaign switcher) and the screens in the
// Outlet share one implementation.
//
// It reads params and search non-strictly: the layout route itself matches
// neither $screen nor $view, but the hooks answer for the deepest match, which
// is what "where is the app right now" means here.

function isScreen(v: unknown): v is ScreenName {
  return typeof v === "string" && (SCREENS as readonly string[]).includes(v);
}

type Search = ScreenSearch | ((prev: Record<string, unknown>) => ScreenSearch);
type Go = (
  navigate: ReturnType<typeof useNavigate>,
  scope: ShellScope,
  search: Search,
  replace?: boolean,
  ignoreBlocker?: boolean,
) => void;

// The two trees the shell lives in (app/shellPaths.tsx): a campaign's
// /c/:campaignId/… and the entry tree /t/:tenantSlug/…. Each move is spelled
// out per tree so the router keeps type-checking the paths.
function goScreenIn(screen: string): Go {
  return (navigate, scope, search, replace, ignoreBlocker) =>
    void (scope.kind === "campaign"
      ? navigate({
          to: "/c/$campaignId/$screen",
          params: { campaignId: scope.campaignId, screen },
          search,
          replace,
          ignoreBlocker,
        })
      : navigate({
          to: "/t/$tenantSlug/$screen",
          params: { tenantSlug: scope.tenantSlug, screen },
          search,
          replace,
          ignoreBlocker,
        }));
}

function goViewIn(screen: string, view: string): Go {
  return (navigate, scope, search, replace, ignoreBlocker) =>
    void (scope.kind === "campaign"
      ? navigate({
          to: "/c/$campaignId/$screen/$view",
          params: { campaignId: scope.campaignId, screen, view },
          search,
          replace,
          ignoreBlocker,
        })
      : navigate({
          to: "/t/$tenantSlug/$screen/$view",
          params: { tenantSlug: scope.tenantSlug, screen, view },
          search,
          replace,
          ignoreBlocker,
        }));
}

export function RouterScreenNav({ scope, children }: { scope: ShellScope; children: ReactNode }) {
  const navigate = useNavigate();
  const params = useParams({ strict: false }) as { screen?: string; view?: string };
  const rawSearch = useSearch({ strict: false }) as Record<string, unknown>;

  const screen = isScreen(params.screen) ? params.screen : undefined;
  const view = screen === "campaign" && isCampaignView(params.view) ? params.view : undefined;

  // Rebuilt from the raw search each render, then memoized on its VALUE: the
  // router hands out a fresh object per navigation even when nothing a screen
  // reads has changed, and an effect keyed on `search` must not re-fire then.
  const search = compactSearch(rawSearch as ScreenSearch);
  const searchKey = JSON.stringify(search);
  // The scope as a value too: the layout hands a fresh object every render.
  const scopeKey = scope.kind === "campaign" ? `c:${scope.campaignId}` : `t:${scope.tenantSlug}`;

  const nav = useMemo<ScreenNav>(
    () => {
      const here: ShellScope = scopeKey.startsWith("c:")
        ? { kind: "campaign", campaignId: scopeKey.slice(2) }
        : { kind: "entry", tenantSlug: scopeKey.slice(2) };
      const current: ScreenSearch = JSON.parse(searchKey) as ScreenSearch;
      const goCampaignView: ScreenNav["goCampaignView"] = (next, s) =>
        goViewIn("campaign", next)(navigate, here, compactSearch(s ?? {}));
      return {
        campaignId: here.kind === "campaign" ? here.campaignId : undefined,
        screen,
        view,
        search: current,
        setSearch: (patch, opts) => {
          // A function of the LIVE search, not of the snapshot this closure
          // captured: two patches issued in the same tick must both land.
          const merge = (prev: Record<string, unknown>) =>
            compactSearch({ ...(prev as ScreenSearch), ...patch });
          if (params.screen && params.view) {
            goViewIn(params.screen, params.view)(navigate, here, merge, opts?.replace);
          } else if (params.screen) {
            goScreenIn(params.screen)(navigate, here, merge, opts?.replace);
          }
        },
        goScreen: (next, s) => {
          // The Campaign screen has no view-less URL: go straight to its
          // default view rather than through the /campaign redirect, so the
          // search params arrive untouched.
          if (next === "campaign") {
            goCampaignView(DEFAULT_CAMPAIGN_VIEW, s);
            return;
          }
          goScreenIn(next)(navigate, here, compactSearch(s ?? {}));
        },
        goCampaignView,
        // Another campaign, same place in it (#692) — but never the same
        // selection: an id in the search names a row of the campaign left.
        goCampaign: (campaignId, next, opts) => {
          const target: ShellScope = { kind: "campaign", campaignId };
          const to = next ?? screen ?? "campaign";
          const force = opts?.discarded;
          if (to === "campaign") {
            const v = next === undefined && view ? view : DEFAULT_CAMPAIGN_VIEW;
            goViewIn("campaign", v)(navigate, target, {}, false, force);
          } else {
            goScreenIn(to)(navigate, target, {}, false, force);
          }
        },
        // The index of the other Workspace: its route decides where that
        // Workspace opens (the first view this user may see there). The own
        // Workspace opens through the entry tree, on the Active Campaign.
        goWorkspace: (guestCampaignId, opts) => {
          const ignoreBlocker = opts?.discarded;
          void (guestCampaignId
            ? navigate({ to: "/c/$campaignId", params: { campaignId: guestCampaignId }, ignoreBlocker })
            : navigate({ to: "/t/$tenantSlug", params: { tenantSlug: OWN_WORKSPACE_SLUG }, ignoreBlocker }));
        },
      };
    },
    [navigate, scopeKey, screen, view, searchKey, params.screen, params.view],
  );

  return <ScreenNavProvider value={nav}>{children}</ScreenNavProvider>;
}
