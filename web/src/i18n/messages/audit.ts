// Audit Trail strings (ADR-0068 amendment, #751) — shared by the Platform
// Admin deployment-wide view and the Tenant GM lightweight activity overview.

export const en = {
  "audit.tabAccess": "Access",
  "audit.tabAudit": "Audit trail",
  "audit.viewSwitchLabel": "Admin view",

  "audit.adminLede":
    "Read-only record of state-changing actions across this instance. IP addresses, user agents, and request payloads are not shown here.",
  "audit.tenantLede":
    "Read-only record of who changed what and when across your table and campaigns. IP addresses, user agents, and request payloads are not shown here.",

  "audit.tenantCardTitle": "Activity & audit trail",
  "audit.tenantCardHint": "Who changed what and when across your campaigns",

  "audit.filterRange": "Time range",
  "audit.range24h": "Last 24 hours",
  "audit.range7d": "Last 7 days",
  "audit.range30d": "Last 30 days",
  "audit.range90d": "Last 90 days",
  "audit.range180d": "Last 180 days",

  "audit.filterCampaign": "Campaign",
  "audit.allCampaigns": "All campaigns",
  "audit.campaignIdPlaceholder": "Campaign UUID",

  "audit.filterOutcome": "Outcome",
  "audit.outcomeAll": "All outcomes",
  "audit.outcomeOk": "OK",
  "audit.outcomeDenied": "Denied",
  "audit.outcomeError": "Error",

  "audit.filterAction": "Action",
  "audit.actionPlaceholder": "e.g. DeleteNode, /glyphoxa",

  "audit.filterActor": "Actor",
  "audit.actorPlaceholder": "Display name or Discord ID",

  "audit.applyFilters": "Apply",
  "audit.clearFilters": "Reset",
  "audit.refresh": "Refresh",

  "audit.colTime": "Time",
  "audit.colActor": "Actor",
  "audit.colSource": "Source",
  "audit.colAction": "Action",
  "audit.colCampaign": "Campaign",
  "audit.colTargets": "Targets",
  "audit.colOutcome": "Outcome",

  "audit.sourceWeb": "Web",
  "audit.sourceHttp": "HTTP",
  "audit.sourceAuth": "Auth",
  "audit.sourceDiscord": "Discord",

  "audit.actorSystem": "System",
  "audit.guestBadge": "Guest",
  "audit.none": "—",

  "audit.loading": "Loading audit trail",
  "audit.loadErrorTitle": "Could not load audit trail",
  "audit.emptyTitle": "No matching events",
  "audit.emptyBody": "No recorded changes match the current filters in this time window.",
  "audit.loadMore": "Load older events",
  "audit.invalidCampaignId": "Enter a valid campaign UUID to filter by campaign.",
  "audit.tableCaption": "Audit trail events",
} as const;

export const de: Record<keyof typeof en, string> = {
  "audit.tabAccess": "Zugang",
  "audit.tabAudit": "Audit-Protokoll",
  "audit.viewSwitchLabel": "Admin-Ansicht",

  "audit.adminLede":
    "Schreibgeschütztes Protokoll zustandsändernder Aktionen auf dieser Instanz. IP-Adressen, User-Agents und Anfrageinhalte werden hier nicht angezeigt.",
  "audit.tenantLede":
    "Schreibgeschützte Übersicht, wer an deinem Tisch und in deinen Kampagnen wann etwas geändert hat. IP-Adressen, User-Agents und Anfrageinhalte werden hier nicht angezeigt.",

  "audit.tenantCardTitle": "Aktivität & Audit-Protokoll",
  "audit.tenantCardHint": "Wer in deinen Kampagnen wann etwas geändert hat",

  "audit.filterRange": "Zeitraum",
  "audit.range24h": "Letzte 24 Stunden",
  "audit.range7d": "Letzte 7 Tage",
  "audit.range30d": "Letzte 30 Tage",
  "audit.range90d": "Letzte 90 Tage",
  "audit.range180d": "Letzte 180 Tage",

  "audit.filterCampaign": "Kampagne",
  "audit.allCampaigns": "Alle Kampagnen",
  "audit.campaignIdPlaceholder": "Kampagnen-UUID",

  "audit.filterOutcome": "Ergebnis",
  "audit.outcomeAll": "Alle Ergebnisse",
  "audit.outcomeOk": "OK",
  "audit.outcomeDenied": "Verweigert",
  "audit.outcomeError": "Fehler",

  "audit.filterAction": "Aktion",
  "audit.actionPlaceholder": "z. B. DeleteNode, /glyphoxa",

  "audit.filterActor": "Akteur",
  "audit.actorPlaceholder": "Anzeigename oder Discord-ID",

  "audit.applyFilters": "Anwenden",
  "audit.clearFilters": "Zurücksetzen",
  "audit.refresh": "Aktualisieren",

  "audit.colTime": "Zeitpunkt",
  "audit.colActor": "Akteur",
  "audit.colSource": "Quelle",
  "audit.colAction": "Aktion",
  "audit.colCampaign": "Kampagne",
  "audit.colTargets": "Ziele",
  "audit.colOutcome": "Ergebnis",

  "audit.sourceWeb": "Web",
  "audit.sourceHttp": "HTTP",
  "audit.sourceAuth": "Anmeldung",
  "audit.sourceDiscord": "Discord",

  "audit.actorSystem": "System",
  "audit.guestBadge": "Gast",
  "audit.none": "—",

  "audit.loading": "Audit-Protokoll wird geladen",
  "audit.loadErrorTitle": "Audit-Protokoll konnte nicht geladen werden",
  "audit.emptyTitle": "Keine passenden Einträge",
  "audit.emptyBody": "In diesem Zeitraum wurden keine passenden Änderungen protokolliert.",
  "audit.loadMore": "Ältere Einträge laden",
  "audit.invalidCampaignId": "Bitte gib eine gültige Kampagnen-UUID ein.",
  "audit.tableCaption": "Audit-Protokolleinträge",
};
