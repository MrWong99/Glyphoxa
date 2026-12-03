import { useCurrentUser } from "@/app/currentUser";
import { campaignDestinationsFor, screenDestinationsFor } from "@/app/destinations";
import { ScreenLink, useShellScope } from "@/app/shellPaths";
import { Card, CardBody } from "@/components/ui/Card";
import { useI18n } from "@/i18n";

import "./placeholder.css";

// The in-shell "page not found" screen: a /c/:campaignId/:screen visit for a
// screen that does not exist. It says so plainly and then lists every place
// that DOES exist — the campaign's views and the other screens, the same
// destinations the sidebar offers THIS viewer (app/destinations.ts: the Admin
// screen is listed for a Platform Admin only, and a Campaign Guest is listed
// exactly what is shared with them, ADR-0065) — so a mistyped or
// outdated link is one click from wherever it was meant to go. The title
// arrives pre-translated (the caller picks the key); this screen owns its lede
// and the list.
export function Placeholder({ title, lede }: { title: string; lede?: string }) {
  const { t } = useI18n();
  const scope = useShellScope();
  const user = useCurrentUser();
  const views = campaignDestinationsFor(user);
  const screens = screenDestinationsFor(user);
  return (
    <div className="gx-providers">
      <h1>{title}</h1>
      <p className="gx-providers__lede">{lede ?? t("auth.placeholderLede")}</p>
      {scope && views.length + screens.length > 0 && (
        <Card>
          <CardBody>
            <nav className="gx-placeholder" aria-label={t("shell.placeholderGoTo")}>
              <h2 className="gx-placeholder__heading">{t("shell.placeholderGoTo")}</h2>
              <ul className="gx-placeholder__list">
                {views.map((d) => {
                  const Icon = d.icon;
                  return (
                    <li key={d.view}>
                      <ScreenLink className="gx-placeholder__link" scope={scope} screen="campaign" view={d.view}>
                        <Icon size={16} aria-hidden="true" />
                        {t(d.label)}
                      </ScreenLink>
                    </li>
                  );
                })}
                {screens.map((d) => {
                  const Icon = d.icon;
                  return (
                    <li key={d.screen}>
                      <ScreenLink className="gx-placeholder__link" scope={scope} screen={d.screen}>
                        <Icon size={16} aria-hidden="true" />
                        {t(d.label)}
                      </ScreenLink>
                    </li>
                  );
                })}
              </ul>
            </nav>
          </CardBody>
        </Card>
      )}
    </div>
  );
}
