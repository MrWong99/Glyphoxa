import { useEffect, useState } from "react";
import { useQuery } from "@connectrpc/connect-query";
import { useNavigate } from "@tanstack/react-router";

import { AuthService, AdmissionMode } from "@gen/glyphoxa/management/v1/management_pb";
import { useI18n } from "@/i18n";
import { OWN_WORKSPACE_SLUG } from "@/app/workspace";
import { consumeReturnTo } from "@/lib/returnTo";
import { Landing } from "./Landing";

// What the ROOT path serves (#521).
//
// Before: "/" redirected straight into the app, so an unauthenticated visitor
// bounced off the AuthGate into a bare login form — no explanation of what this
// is, no path into signup. Now the root probes the session once:
//
//   - signed in  → straight to the app, exactly as before (no landing detour);
//   - otherwise  → the public landing page, whose CTA goes to /login, leaving
//     the OAuth flow (and #518's open-mode acknowledgment) untouched.
//
// A backend that is down or erroring resolves to the landing page rather than a
// spinner: it is a static document, so the marketing surface stays up even when
// the API is not. A backend that HANGS (accepts, never answers — e.g. a wedged
// origin behind the launch topology's Tunnel) is bounded the same way: after
// PROBE_GRACE_MS of pending, the landing renders anyway, and the signed-in
// redirect still fires if the probe eventually resolves.
//
// The deployment's Admission Mode (ADR-0055) is probed alongside the session —
// the same public GetAdmissionMode Login uses — so the landing only advertises
// the free-beta signup on an explicitly OPEN deployment (fail-safe: neutral
// copy, plain sign-in CTA).


// How long the boot placeholder may hold the public root before the static
// landing page wins over a still-pending session probe.
const PROBE_GRACE_MS = 2500;

export function RootEntry() {
  const { t } = useI18n();
  const navigate = useNavigate();
  // retry off so an unauthenticated visitor sees the landing page immediately
  // rather than after react-query's default backoff.
  const { data, status } = useQuery(AuthService.method.getCurrentUser, {}, { retry: false });
  const admission = useQuery(AuthService.method.getAdmissionMode, {}, { retry: false });
  const signedIn = status === "success" && Boolean(data?.user);
  // A session acting as a Campaign Guest (ADR-0065) lands in that Campaign,
  // at its own URL (#692); landing anywhere else would read as a request to
  // switch.
  const guestCampaign = data?.guest?.campaignId;
  const open = admission.data?.admissionMode === AdmissionMode.OPEN;

  const [graceOver, setGraceOver] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setGraceOver(true), PROBE_GRACE_MS);
    return () => clearTimeout(t);
  }, []);

  useEffect(() => {
    if (signedIn) {
      // A sign-in that follows a lapsed session goes back to where the
      // operator was (parked by the AuthGate; same-origin in-app paths only).
      const back = consumeReturnTo();
      if (back) {
        void navigate({ href: back, replace: true });
        return;
      }
      if (guestCampaign) {
        void navigate({ to: "/c/$campaignId", params: { campaignId: guestCampaign }, replace: true });
        return;
      }
      // The own Workspace's entry decides where the app opens (the Active
      // Campaign's Overview, ADR-0063 amendment) — one place owns that, not
      // this component.
      void navigate({
        to: "/t/$tenantSlug",
        params: { tenantSlug: OWN_WORKSPACE_SLUG },
        replace: true,
      });
    }
  }, [signedIn, guestCampaign, navigate]);

  if ((status === "pending" && !graceOver) || signedIn) {
    return <div className="gx-auth-boot" aria-busy="true" aria-label={t("common.loading")} />;
  }
  return <Landing open={open} />;
}
