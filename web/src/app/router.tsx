import { lazy, Suspense, useEffect, type ReactNode } from "react";
import { createRootRoute, createRoute, createRouter, redirect, Outlet, useRouterState } from "@tanstack/react-router";

import { AuthGate } from "@/app/AuthGate";
import { CampaignScope } from "@/app/CampaignScope";
import { useCurrentUser, type CurrentUser } from "@/app/currentUser";
import { EntryGate, restOf } from "@/app/EntryGate";
import { campaignDestinationsFor, landingFor, screenDestination } from "@/app/destinations";
import { WorkspaceGate, wantedWorkspace } from "@/app/WorkspaceGate";
import { ENTRY_SCOPE, ScreenRedirect, type ShellScope } from "@/app/shellPaths";
import { slugGuestCampaign } from "@/app/workspace";
import { RouterScreenNav } from "@/app/RouterScreenNav";
import type { ScreenSearch as NavSearch } from "@/app/screenNav";
import { DEFAULT_CAMPAIGN_VIEW, isCampaignView, type CampaignView } from "@/screens/campaign/views";
import { useI18n } from "@/i18n";
import { useTheme } from "@/lib/theme";
import { Placeholder } from "@/screens/Placeholder";
import { NavigationGuard, RouteError, RouteNotFound, RoutePending } from "@/app/RouteFallbacks";

// Route-level code splitting (#832): the authenticated shell, the public entry
// pages, the app screens, and the legal documents are all separate chunks so a
// visitor on /, /login, /join, or /privacy downloads only the router + that
// page, never AppShell, ActionHost, sonner, or screen code.
const AppShell = lazy(() => import("@/components/AppShell").then((m) => ({ default: m.AppShell })));
const Login = lazy(() => import("@/screens/login/Login").then((m) => ({ default: m.Login })));
const CreateTenant = lazy(() =>
  import("@/screens/onboarding/CreateTenant").then((m) => ({ default: m.CreateTenant })),
);
const Join = lazy(() => import("@/screens/join/Join").then((m) => ({ default: m.Join })));
const RootEntry = lazy(() => import("@/screens/landing/RootEntry").then((m) => ({ default: m.RootEntry })));
const screenChunks = {
  configuration: () => import("@/screens/configuration/Configuration"),
  campaign: () => import("@/screens/campaign/Campaign"),
  session: () => import("@/screens/session/Session"),
  campaigns: () => import("@/screens/campaigns/Campaigns"),
};
// The Admin screen is its own chunk too, but NOT part of screenChunks: it
// exists for a Platform Admin only (ADR-0065), so warming it for every GM
// would be a download nobody uses.
const Admin = lazy(() => import("@/screens/admin/Admin").then((m) => ({ default: m.Admin })));
// A Campaign Guest's Session screen (ADR-0065): the read-only archive of past
// sessions. Its own chunk, fetched only by a guest who opens it.
const SessionArchive = lazy(() =>
  import("@/screens/session/SessionArchive").then((m) => ({ default: m.SessionArchive })),
);
const Configuration = lazy(() => screenChunks.configuration().then((m) => ({ default: m.Configuration })));
const Campaign = lazy(() => screenChunks.campaign().then((m) => ({ default: m.Campaign })));
const Session = lazy(() => screenChunks.session().then((m) => ({ default: m.Session })));
const Campaigns = lazy(() => screenChunks.campaigns().then((m) => ({ default: m.Campaigns })));
const Imprint = lazy(() => import("@/screens/legal/Imprint").then((m) => ({ default: m.Imprint })));
const Privacy = lazy(() => import("@/screens/legal/Privacy").then((m) => ({ default: m.Privacy })));
const Terms = lazy(() => import("@/screens/legal/Terms").then((m) => ({ default: m.Terms })));

// preloadScreens fetches the other app screens' chunks once the shell is up,
// so the first click on a sidebar item does not wait on the network. A failed
// warm-up is silent: the real navigation retries and reports through the
// error boundary.
function preloadScreens() {
  for (const load of Object.values(screenChunks)) void load().catch(() => {});
}

// loaded wraps a lazily loaded screen in its own Suspense boundary, so a chunk
// in flight shows the pending placeholder INSIDE the shell instead of blanking
// the sidebar and topbar around it.
function loaded(screen: ReactNode) {
  return <Suspense fallback={<RoutePending />}>{screen}</Suspense>;
}

// Code-based route tree (ADR-0018). The campaign lives in the path
// (/c/:campaignId/..., #692) so URLs are bookmarkable and a tab is about ONE
// campaign; the old /t/:tenantSlug/... tree is the entry that forwards there.
// The shell is wrapped in the AuthGate (ADR-0016): it probes GetCurrentUser at
// boot and redirects to /login on a 401, then hands the real operator identity
// to the shell. The path authorizes nothing: the WorkspaceGate under the
// AuthGate makes the server-side session follow it (ADR-0065), and the server
// checks the campaign every request names.

function RootLayout() {
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const { setRoutePathname } = useTheme();
  useEffect(() => {
    setRoutePathname(pathname);
  }, [pathname, setRoutePathname]);
  return <Outlet />;
}

const rootRoute = createRootRoute({
  component: RootLayout,
});

// /login — the Discord-only OAuth entry (ADR-0016). It lives OUTSIDE the tenant
// shell so it never triggers the AuthGate (which would loop). The OAuth callback
// bounces an operator-allowlist rejection here with ?error=not_authorized
// (ADR-0041), and the server-side AUP gate (#518) bounces an unacknowledged
// open-mode OAuth start/round-trip with ?error=aup_required, and the Signup
// Throttle (ADR-0069) a refused founding with ?error=signups_paused, and a
// campaign join past the host's max_guests Plan Limit with ?error=guest_limit;
// validateSearch surfaces them as a typed search param so the screen can render
// the matching banner.
const loginRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/login",
  validateSearch: (search: Record<string, unknown>): { error?: string } => ({
    error: typeof search.error === "string" ? search.error : undefined,
  }),
  component: function LoginScreen() {
    const { error } = loginRoute.useSearch();
    return loaded(
      <Login
        notAuthorized={error === "not_authorized"}
        aupRequired={error === "aup_required"}
        signupsPaused={error === "signups_paused"}
        guestLimit={error === "guest_limit"}
      />,
    );
  },
});

// /onboarding/create-tenant — the ADR-0055 open-mode name-your-Tenant step. The
// OAuth callback 302s a FRESH open-mode signup here (onboardingRedirect in
// internal/auth/oauth.go), so the path is a Go↔TS contract pinned by
// router.test.tsx. A top-level sibling of /login: it lives OUTSIDE the tenant
// shell, so no AppShell chrome and no AuthGate (the screen runs its own session
// probe and bounces an unauthenticated visit to /login itself).
const onboardingRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/onboarding/create-tenant",
  component: () => loaded(<CreateTenant />),
});

// /join/$token — the public face of an invitation link (ADR-0065), for both
// kinds: an access invitation (a Platform Admin lets someone onto the
// instance) and a campaign invitation (a GM lets someone into one Campaign).
// A top-level sibling of /login, OUTSIDE the tenant shell and the AuthGate: the
// visitor has no session yet. Three things here are a Go↔TS contract with the
// OAuth carve-out, pinned by router.test.tsx:
//   - the path itself, which the server mints links for and bounces back to;
//   - ?error=invalid (the link no longer works, or is pinned to a different
//     Discord account) and ?error=aup_required (the acknowledgment was not
//     given), which the callback appends when it refuses a join;
//   - the OAuth start the page links to: /auth/discord/login?join=<token>&aup=1.
const joinRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/join/$token",
  validateSearch: (search: Record<string, unknown>): { error?: string } => ({
    error: typeof search.error === "string" ? search.error : undefined,
  }),
  component: function JoinScreen() {
    const { token } = joinRoute.useParams();
    const { error } = joinRoute.useSearch();
    return loaded(<Join token={token} refused={error === "invalid"} aupRequired={error === "aup_required"} />);
  },
});

// The legal documents (#518): Impressum, Datenschutzerklärung and
// Nutzungsbedingungen. Top-level siblings of /login — OUTSIDE the tenant shell
// and the AuthGate — because they must be readable with no session at all: by a
// visitor deciding whether to sign up, and by a player at a transcribed table
// who will never open the app. /privacy is additionally a Go↔ops contract: the
// chart derives GLYPHOXA_PRIVACY_POLICY_URL as <host>/privacy for the Bot's
// in-channel transcription disclosure (#519), so the path must not drift.
// The German aliases are there because that is what people type.
// Each route is declared individually rather than mapped from a list: TanStack
// Router infers the typed route registry from the literal `addChildren` tree, so
// a spread of mapped routes would compile but leave <Link to="/privacy"> a type
// error (and unnavigable).
const ImprintPage = () => loaded(<Imprint />);
const PrivacyPage = () => loaded(<Privacy />);
const TermsPage = () => loaded(<Terms />);
const imprintRoute = createRoute({ getParentRoute: () => rootRoute, path: "/imprint", component: ImprintPage });
const impressumRoute = createRoute({ getParentRoute: () => rootRoute, path: "/impressum", component: ImprintPage });
const privacyRoute = createRoute({ getParentRoute: () => rootRoute, path: "/privacy", component: PrivacyPage });
const datenschutzRoute = createRoute({ getParentRoute: () => rootRoute, path: "/datenschutz", component: PrivacyPage });
const termsRoute = createRoute({ getParentRoute: () => rootRoute, path: "/terms", component: TermsPage });
const nutzungsbedingungenRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/nutzungsbedingungen",
  component: TermsPage,
});

// "/" → the public landing page for a visitor with no session, and a straight
// redirect into the app for one who has (#521). The decision needs the session
// probe's answer, so it lives in the component rather than a beforeLoad
// redirect — a redirect here could only ever guess.
const indexRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  component: () => loaded(<RootEntry />),
});

// The shell's layout, shared by both trees: the navigation seam (ADR-0063
// amendment) sits ABOVE the shell, so the sidebar, the campaign switcher and
// the screen in the Outlet all move through the same useScreenNav() and none
// of them imports the router.
function ShellLayout({ scope, children }: { scope: ShellScope; children: (user: CurrentUser) => ReactNode }) {
  // Warm the other screens' chunks shortly after the shell paints. Skipped
  // under test, where a stray late import only produces act() noise.
  useEffect(() => {
    if (import.meta.env.MODE === "test") return;
    const timer = setTimeout(preloadScreens, 1500);
    return () => clearTimeout(timer);
  }, []);
  return (
    <RouterScreenNav scope={scope}>
      <AuthGate>{children}</AuthGate>
      {/* Holds a navigation away while an editor has unsaved edits (W10). */}
      <NavigationGuard />
    </RouterScreenNav>
  );
}

// /c/:campaignId — the shell of ONE campaign (#692). The campaign is in the
// path, so a tab, a bookmark and a shared link each say which campaign they
// are about, and every request below names it (the CampaignScope's transport).
// The AuthGate (ADR-0016) redirects an unauthenticated visit to /login; the
// WorkspaceGate makes the session act as the Workspace this campaign belongs
// to (ADR-0065: a guest Campaign, or the own Tenant); the CampaignScope checks
// the campaign exists there and keys the shell by it.
const campaignRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "c/$campaignId",
  component: function CampaignLayout() {
    const { campaignId } = campaignRoute.useParams();
    const scope: ShellScope = { kind: "campaign", campaignId };
    return (
      <ShellLayout scope={scope}>
        {(user) => (
          <WorkspaceGate wanted={wantedWorkspace(user, campaignId)} user={user}>
            {(shown) => (
              <CampaignScope campaignId={campaignId}>
                {loaded(<AppShell scope={scope} user={shown} />)}
              </CampaignScope>
            )}
          </WorkspaceGate>
        )}
      </ShellLayout>
    );
  },
});

// /c/:campaignId/ → the campaign's Overview (ADR-0063 amendment): a returning
// GM lands on the home of their campaign, not on API keys.
const campaignIndexRoute = createRoute({
  getParentRoute: () => campaignRoute,
  path: "/",
  beforeLoad: ({ params }) => {
    throw redirect({
      to: "/c/$campaignId/$screen/$view",
      params: { campaignId: params.campaignId, screen: "campaign", view: DEFAULT_CAMPAIGN_VIEW },
      replace: true,
    });
  },
});

// /t/:tenantSlug — the ENTRY tree (#692). Every link the app ever handed out
// starts here (/t/default/…, a guest's /t/guest-<id>/…, the sign-in landing,
// Setup after a fresh signup), and it forwards each to the /c/ URL of the same
// screen, view, search and hash:
//
//   - /t/guest-<id>/… is that guest Campaign: straight to /c/<id>/…;
//   - anything else is the own Workspace (the WorkspaceGate makes the session
//     follow), forwarded to the Active Campaign — the GM's default, the one
//     Discord acts on — or, for a guest-only account, to the Campaign the
//     session acts as;
//   - a Tenant with no campaign yet stays here, on a campaign-less shell (the
//     first-campaign card, Setup) under the canonical /t/default/ prefix.
const tenantRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "t/$tenantSlug",
  beforeLoad: ({ params, location }) => {
    const guestCampaign = slugGuestCampaign(params.tenantSlug);
    if (guestCampaign === null) return;
    throw redirect({ href: `/c/${guestCampaign}${restOf(location)}`, replace: true });
  },
  component: function TenantLayout() {
    const { tenantSlug } = tenantRoute.useParams();
    const scope: ShellScope = { kind: "entry", tenantSlug };
    return (
      <ShellLayout scope={scope}>
        {(user) => (
          <WorkspaceGate wanted={null} user={user}>
            {(shown) => (
              <EntryGate tenantSlug={tenantSlug} user={shown}>
                {loaded(<AppShell scope={ENTRY_SCOPE} user={shown} />)}
              </EntryGate>
            )}
          </WorkspaceGate>
        )}
      </ShellLayout>
    );
  },
});

// /t/:tenantSlug/ → the Overview, which the entry gate then forwards to the
// campaign's own /c/ URL. A Tenant with no campaign yet lands there too — the
// Campaign screen shows the create-first-campaign card on CodeNotFound — and a
// FRESH signup still goes to Setup, because CreateTenant navigates there itself.
const tenantIndexRoute = createRoute({
  getParentRoute: () => tenantRoute,
  path: "/",
  beforeLoad: ({ params }) => {
    throw redirect({
      to: "/t/$tenantSlug/$screen/$view",
      params: { tenantSlug: params.tenantSlug, screen: "campaign", view: DEFAULT_CAMPAIGN_VIEW },
      replace: true,
    });
  },
});

// ScreenSearch is the search vocabulary of the app screens — every key an id
// (app/screenNav.tsx owns the typed shape screens read and write):
//
//   node      a World-wiki entry        (Campaign · knowledge)
//   agent     a cast member             (Campaign · cast)
//   map       a map                     (Campaign · maps)
//   thread    a planning-chat thread    (Campaign · planning)
//   session   a Voice Session           (Session)
//   line      a Transcript Line         (Session, with session — line ids
//                                        restart per session, never alone)
//   highlight a Session Highlight       (Session, with session)
//
// Two lifetimes exist (ADR-0063 amendment). ONE-SHOT keys are a deep link the
// screen applies and then STRIPS (replace, no history entry), so a later jump
// to the same target re-fires and a copied URL acts once: line, highlight and
// — today — node and agent. STICKY keys are a screen's selection held in the
// URL for as long as it is selected, so Back steps through selections and a
// reload restores them: map, thread and session are reserved for that, and
// node becomes sticky when the wiki adopts it. The route does not care which
// is which; the screen that owns a key decides when to strip it.
//
// `view` is legacy vocabulary only: the Campaign sub-view moved into the path
// (ADR-0063), and the screen routes' beforeLoad rewrites an old ?view= link onto it.
type ScreenSearch = NavSearch & { view?: string };

const str = (v: unknown): string | undefined => (typeof v === "string" && v !== "" ? v : undefined);

const validateScreenSearch = (search: Record<string, unknown>): ScreenSearch => ({
  view: str(search.view),
  node: str(search.node),
  session: str(search.session),
  line: str(search.line),
  highlight: str(search.highlight),
  tab: str(search.tab),
  map: str(search.map),
  thread: str(search.thread),
  agent: str(search.agent),
});

// campaignViewFor says which sub-view a set of search params belongs on, or
// undefined when they leave the choice open. ?node= only means something on
// the wiki and ?agent= only on Cast; owning that correction at the ROUTE keeps
// each screen's deep-link handling a single consume-then-strip — a
// screen-issued "switch view, then strip" pair would race (the strip would
// carry the pre-switch :view and undo the switch).
function campaignViewFor(search: ScreenSearch) {
  if (search.node) return "knowledge" as const;
  if (search.agent) return "cast" as const;
  return undefined;
}

// carried keeps only the param that decided the view, so a redirect never
// drags an unrelated key along.
function carried(search: ScreenSearch): NavSearch {
  if (search.node) return { node: search.node };
  if (search.agent) return { agent: search.agent };
  return {};
}

type ViewFix = { view: string; search: ScreenSearch };

// bareCampaignFix: the Campaign screen has no view-less URL. A bare /campaign
// visit redirects to a sub-view — the one its search params belong on (a
// legacy ?node= link, #591, or ?agent=), else a legacy ?view= value, else the
// Overview. Undefined for every other screen.
function bareCampaignFix(screen: string, search: ScreenSearch): ViewFix | undefined {
  if (screen !== "campaign") return undefined;
  const view = campaignViewFor(search) ?? (isCampaignView(search.view) ? search.view : DEFAULT_CAMPAIGN_VIEW);
  return { view, search: carried(search) };
}

// subviewFix corrects a /campaign/:view URL, or answers undefined when it
// stands as it is.
function subviewFix(screen: string, view: string, search: ScreenSearch): ViewFix | undefined {
  if (screen !== "campaign") return undefined;
  const wanted = campaignViewFor(search);
  // An unknown view (a typo, a view that was renamed away) lands on the
  // Overview rather than a dead end — unless its search params say where the
  // link meant to go.
  if (!isCampaignView(view)) return { view: wanted ?? DEFAULT_CAMPAIGN_VIEW, search: carried(search) };
  // A hand-edited URL pairing ?node= / ?agent= with another view goes to the
  // view the param belongs on (see campaignViewFor).
  if (wanted && view !== wanted) return { view: wanted, search: carried(search) };
  // Both at once: ?node= decides the view, so ?agent= is dropped here, on
  // the first pass. Left in the URL it would resurface the moment the wiki
  // strips ?node= — this hook would then see only ?agent= and bounce the GM
  // from the entry they just opened onto Cast.
  if (search.node && search.agent) return { view, search: { ...search, agent: undefined } };
  return undefined;
}

// AdminScreen is the /admin screen's gate (ADR-0065). Only a Platform Admin
// has an Admin screen; for everyone else the URL is one that does not exist —
// the same not-found page a typo gets, and the screen is never mounted, so no
// AdminService call is made on their behalf. (The server refuses those calls
// anyway; this keeps a curious GM from seeing a broken page instead.)
function AdminScreen() {
  const { t } = useI18n();
  const user = useCurrentUser();
  if (!user?.isPlatformAdmin) return <Placeholder title={t("auth.notFoundTitle")} />;
  return loaded(<Admin />);
}

// GuestGuard is the deep-link half of the guest shell (ADR-0065). The sidebar
// and the palette only OFFER a Campaign Guest what their Guest Rights open;
// this makes a typed or bookmarked URL obey the same list (app/destinations.ts),
// so a screen whose every call would be refused is never mounted:
//
//   - a destination that is shared renders;
//   - the Workspace's front door (the Overview, where the campaign index and
//     every "unknown view" redirect land) forwards to the first destination
//     that is shared;
//   - anything else is the not-found page, worded for a guest and listing
//     what they can open;
//   - a guest nothing is shared with yet is told exactly that.
//
// For the GM it is a pass-through.
function GuestGuard({
  scope,
  screen,
  view,
  children,
}: {
  scope: ShellScope;
  screen: string;
  view?: CampaignView;
  children: ReactNode;
}) {
  const { t } = useI18n();
  const user = useCurrentUser();
  if (!user?.guest) return children;
  const allowed = view
    ? campaignDestinationsFor(user).some((d) => d.view === view)
    : screenDestination(screen, user) !== undefined;
  if (allowed) return children;
  const landing = landingFor(user);
  if (!landing) {
    return (
      <Placeholder
        title={t("access.nothingSharedTitle")}
        lede={t("access.nothingSharedBody", {
          campaign: user.guest.campaignName,
          tenant: user.guest.tenantName,
        })}
      />
    );
  }
  if (screen === "campaign" && view === DEFAULT_CAMPAIGN_VIEW) {
    return landing.screen === "campaign" ? (
      <ScreenRedirect scope={scope} screen="campaign" view={landing.view} />
    ) : (
      <ScreenRedirect scope={scope} screen={landing.screen} />
    );
  }
  return <Placeholder title={t("access.notSharedTitle")} lede={t("access.notSharedBody")} />;
}

// The screen a /:screen URL selects: Setup (configuration), Session, the
// Campaigns list and — for a Platform Admin — Admin. The Campaign screen never
// renders here: its sub-view is a path segment (ADR-0063), and the route's
// beforeLoad redirects a bare /campaign (bareCampaignFix).
function ScreenContent({ scope, screen }: { scope: ShellScope; screen: string }) {
  // useI18n is called unconditionally (hook rules) even though only the
  // notFound branch renders localized copy of its own.
  const { t } = useI18n();
  const guest = useCurrentUser()?.guest !== undefined;
  const content = () => {
    switch (screen) {
      case "configuration":
        return loaded(<Configuration />);
      case "session":
        // The Session screen owns its search keys through useScreenNav(), like
        // the Campaign screen: ?session= is the session on screen (sticky),
        // ?line= and ?highlight= are applied once and stripped by the screen.
        // A Campaign Guest gets the archive instead: past sessions, read-only.
        return guest ? loaded(<SessionArchive />) : loaded(<Session />);
      case "campaigns":
        return loaded(<Campaigns />);
      case "admin":
        return <AdminScreen />;
      default:
        return <Placeholder title={t("auth.notFoundTitle")} />;
    }
  };
  return (
    <GuestGuard scope={scope} screen={screen}>
      {content()}
    </GuestGuard>
  );
}

// The Campaign screen with its sub-view in the path (ADR-0063), so the sidebar
// can link to and highlight it and a bookmark restores it. Declared as a
// generic $screen/$view sibling of the screen route (only Campaign defines
// sub-views today; any other screen with a second segment is a notFound).
// Sub-view changes are param-only navigations within this one route, so the
// screen stays mounted across a sidebar switch.
function SubviewContent({ scope, screen, view }: { scope: ShellScope; screen: string; view: string }) {
  const { t } = useI18n();
  if (screen === "campaign" && isCampaignView(view)) {
    // The screen is told only WHICH view the path names. Everything it used
    // to be handed as callbacks — view changes, the ?node= focus, the jump to
    // a Transcript Line on the Session screen — it now reaches through
    // useScreenNav(), provided by the layout above (ADR-0063 amendment), so
    // the screens stay router-free (and router-mock-free in tests).
    return (
      <GuestGuard scope={scope} screen={screen} view={view}>
        {loaded(<Campaign view={view} />)}
      </GuestGuard>
    );
  }
  return <Placeholder title={t("auth.notFoundTitle")} />;
}

// /c/:campaignId/:screen and /c/:campaignId/:screen/:view — the screens of
// one campaign.
const campaignScreenRoute = createRoute({
  getParentRoute: () => campaignRoute,
  path: "$screen",
  validateSearch: validateScreenSearch,
  beforeLoad: ({ params, search }) => {
    const fix = bareCampaignFix(params.screen, search);
    if (!fix) return;
    throw redirect({
      to: "/c/$campaignId/$screen/$view",
      params: { campaignId: params.campaignId, screen: "campaign", view: fix.view },
      search: fix.search,
      replace: true,
    });
  },
  component: function Screen() {
    const { campaignId, screen } = campaignScreenRoute.useParams();
    return <ScreenContent scope={{ kind: "campaign", campaignId }} screen={screen} />;
  },
});

const campaignSubviewRoute = createRoute({
  getParentRoute: () => campaignRoute,
  path: "$screen/$view",
  validateSearch: validateScreenSearch,
  beforeLoad: ({ params, search }) => {
    const fix = subviewFix(params.screen, params.view, search);
    if (!fix) return;
    throw redirect({
      to: "/c/$campaignId/$screen/$view",
      params: { campaignId: params.campaignId, screen: "campaign", view: fix.view },
      search: fix.search,
      replace: true,
    });
  },
  component: function SubviewScreen() {
    const { campaignId, screen, view } = campaignSubviewRoute.useParams();
    return <SubviewContent scope={{ kind: "campaign", campaignId }} screen={screen} view={view} />;
  },
});

// /t/:tenantSlug/:screen and /t/:tenantSlug/:screen/:view — the same screens
// on the entry tree: what a Tenant with no campaign yet sees, and what every
// old link is corrected on before the entry gate forwards it.
const screenRoute = createRoute({
  getParentRoute: () => tenantRoute,
  path: "$screen",
  validateSearch: validateScreenSearch,
  beforeLoad: ({ params, search }) => {
    const fix = bareCampaignFix(params.screen, search);
    if (!fix) return;
    throw redirect({
      to: "/t/$tenantSlug/$screen/$view",
      params: { tenantSlug: params.tenantSlug, screen: "campaign", view: fix.view },
      search: fix.search,
      replace: true,
    });
  },
  component: function Screen() {
    const { screen } = screenRoute.useParams();
    return <ScreenContent scope={ENTRY_SCOPE} screen={screen} />;
  },
});

const subviewRoute = createRoute({
  getParentRoute: () => tenantRoute,
  path: "$screen/$view",
  validateSearch: validateScreenSearch,
  beforeLoad: ({ params, search }) => {
    const fix = subviewFix(params.screen, params.view, search);
    if (!fix) return;
    throw redirect({
      to: "/t/$tenantSlug/$screen/$view",
      params: { tenantSlug: params.tenantSlug, screen: "campaign", view: fix.view },
      search: fix.search,
      replace: true,
    });
  },
  component: function SubviewScreen() {
    const { screen, view } = subviewRoute.useParams();
    return <SubviewContent scope={ENTRY_SCOPE} screen={screen} view={view} />;
  },
});

// Exported so tests can mount the real tree on a memory history and pin the
// Go↔TS ?error=not_authorized contract (see router.test.tsx).
export const routeTree = rootRoute.addChildren([
  indexRoute,
  loginRoute,
  onboardingRoute,
  joinRoute,
  imprintRoute,
  impressumRoute,
  privacyRoute,
  datenschutzRoute,
  termsRoute,
  nutzungsbedingungenRoute,
  tenantRoute.addChildren([tenantIndexRoute, screenRoute, subviewRoute]),
  campaignRoute.addChildren([campaignIndexRoute, campaignScreenRoute, campaignSubviewRoute]),
]);

// The fallbacks every route inherits (ADR-0018): a thrown render/loader error
// and an unmatched URL both render in the app's own styling and language
// instead of the router's bare English defaults. Exported with the tree so
// tests mount the same configuration production runs.
export const routerDefaults = {
  defaultErrorComponent: RouteError,
  defaultNotFoundComponent: RouteNotFound,
  defaultPendingComponent: RoutePending,
} as const;

export const router = createRouter({
  routeTree,
  defaultPreload: "intent",
  ...routerDefaults,
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
