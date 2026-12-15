import "./legalFooter.css";

import { useI18n } from "@/i18n";

// The legal footer (#518): Impressum, Datenschutzerklärung and
// Nutzungsbedingungen, reachable from EVERY screen — including the ones a
// visitor sees before signing in (login, signup) — because that is exactly
// where German law expects them to be reachable, and where a player deciding
// whether to join a transcribed table needs them.
//
// The pages themselves are unauthenticated SPA routes, so these links work with
// or without a session. They are plain anchors, not router <Link>s: the footer
// renders on screens that live outside a RouterProvider (and inside unit tests
// that mount a single screen), and a full page load into a static document is
// no loss.

export function LegalFooter({
  className,
  as: Root = "footer",
}: {
  className?: string;
  /** "div" where the footer sits INSIDE a page footer of its own (the
   *  landing's): a second <footer> there would be a second contentinfo
   *  landmark. The labelled <nav> inside stays either way. */
  as?: "footer" | "div";
}) {
  const { t } = useI18n();
  return (
    <Root className={className ? `gx-legalfooter ${className}` : "gx-legalfooter"}>
      <nav aria-label={t("components.legalNavLabel")}>
        <a href="/imprint">{t("components.legalImprint")}</a>
        <a href="/privacy">{t("components.legalPrivacy")}</a>
        <a href="/terms">{t("components.legalTerms")}</a>
      </nav>
    </Root>
  );
}
