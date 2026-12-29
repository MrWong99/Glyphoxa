// Strings for the Campaigns page (every campaign at the table, lifecycle
// actions), the campaign's Settings view and the topbar quick switcher.
//
// Registered empty with the shell skeleton (ADR-0063 amendment) so the package
// that fills it only ever edits THIS file — never i18n/index.tsx or i18n/de.ts,
// which several packages would otherwise all have to touch. Add each key to
// `en` and `de` together: the `de` annotation makes a missing German string a
// compile error, and i18n.test.tsx checks the assembled catalogs key for key.
//
// Vocabulary (CONTEXT.md): the exported file is a "Campaign Bundle" ("bundle"
// once it is clear which), never a "backup" or an "export" on its own; the
// campaign in use is the "active campaign"; "archive" means the archived state
// of a campaign and nothing else.

export const en = {
  // ── Campaigns page ───────────────────────────────────────────────────────
  "campaigns.metaSystem": "System",
  "campaigns.metaLanguage": "Language",
  "campaigns.metaCreated": "Created",
  // updated_at is when the campaign's own row last changed (a rename, a
  // setting) — NOT when it was last played. Never label it "last played".
  "campaigns.metaEdited": "Edited",
  "campaigns.metaArchived": "Archived",
  "campaigns.metaNone": "Not set",
  "campaigns.working": "Working…",
  "campaigns.archivedSection": "Archived ({count})",
  "campaigns.archivedList": "Archived campaigns",
  "campaigns.unarchiveNamed": "Unarchive {name}",
  "campaigns.searchLabel": "Search campaigns",
  "campaigns.searchPlaceholder": "Search by name or system…",
  "campaigns.sortLabel": "Sort campaigns by",
  "campaigns.sortName": "Name",
  "campaigns.sortEdited": "Recently edited",
  "campaigns.noMatchesTitle": "No campaign matches “{query}”",
  "campaigns.noMatchesDesc": "Check the spelling, or clear the search to see every campaign again.",
  "campaigns.clearSearch": "Clear search",
  "campaigns.emptyTitle": "No campaigns yet",
  "campaigns.emptyDesc":
    "A campaign holds your cast of NPCs, the world wiki, the maps and the sessions you play. Create your first one, or import a Campaign Bundle from another table.",
  "campaigns.allArchivedTitle": "Every campaign is archived",
  "campaigns.allArchivedDesc": "Unarchive one below to work in it again, or start a new campaign.",
  "campaigns.loadErrorTitle": "Couldn't load your campaigns",

  // ── Card menu ────────────────────────────────────────────────────────────
  "campaigns.menuSettings": "Settings",
  "campaigns.menuExport": "Export bundle…",
  "campaigns.menuDuplicate": "Duplicate…",
  "campaigns.menuArchiveAsk": "Archive…",

  // ── New campaign ─────────────────────────────────────────────────────────
  "campaigns.newCampaignDesc":
    "A campaign gets its own Butler, cast, world wiki and maps. Everything here can be changed later.",
  "campaigns.creating": "Creating…",
  "campaigns.created": "Created {name} — your Butler is ready",
  "campaigns.createdDeferred":
    "Created {name}. A voice session is live — it becomes the active campaign when the session ends.",

  // ── Settings (dialog and view) ───────────────────────────────────────────
  "campaigns.settingsTitle": "Settings — {name}",
  "campaigns.sectionGeneral": "General",
  "campaigns.sectionRecap": "Session Recaps",
  "campaigns.recapLede":
    "Shape the tone and format of recaps for this campaign. Your Butler stays the narrator, while these instructions guide the style.",
  "campaigns.sectionHighlights": "Session Highlights",
  "campaigns.highlightsLede":
    "Glyphoxa can clip the best moments of a session. Nothing is recorded until you switch recording on, and then only for the players who consent.",
  "campaigns.sectionScenes": "Scenes & Discord",
  "campaigns.scenesLede":
    "Optionally share scene transitions in a Discord text channel so players see the backdrop image right in chat.",
  "campaigns.nameRequired": "A campaign needs a name.",
  "campaigns.sectionData": "Data",
  "campaigns.dataExportTitle": "Campaign Bundle",
  "campaigns.dataExportDesc":
    "One file with this campaign's NPCs, world wiki, maps, players, theme and planning chats — and, if you want, its session history, map images and theme wallpapers. Keep it as a copy, or import it at another table.",
  "campaigns.sectionBridge": "VTT & API access",
  "campaigns.bridgeLede":
    "Connect Foundry VTT or external tools to this campaign with scoped machine tokens. Tokens never use your browser session and can be revoked at any time.",
  "campaigns.bridgeLoadError": "Couldn't load this campaign's machine tokens",
  "campaigns.bridgeLoading": "Loading machine tokens…",
  "campaigns.bridgePairAction": "Pair VTT…",
  "campaigns.bridgeCreateAction": "Create token…",
  "campaigns.bridgeEmpty": "No machine tokens or active pairing codes for this campaign yet.",
  "campaigns.bridgePairingHeading": "Active pairing codes",
  "campaigns.bridgeTokensHeading": "Machine tokens",
  "campaigns.bridgeStateActive": "Active",
  "campaigns.bridgeStateExpired": "Expired",
  "campaigns.bridgeStateRevoked": "Revoked",
  "campaigns.bridgeVisibilityGM": "GM",
  "campaigns.bridgeVisibilityPlayer": "Player",
  "campaigns.bridgeVisibilityLabel": "Visibility",
  "campaigns.bridgeVisibilityGMDesc": "Can read and write GM-private material when granted matching scopes.",
  "campaigns.bridgeVisibilityPlayerDesc": "Never sees GM-private material; knowledge writes always go to review proposals.",
  "campaigns.bridgeScopesLabel": "Scopes",
  "campaigns.bridgeScopeMapWrite": "map:write — update the live Party Marker",
  "campaigns.bridgeScopeKgRead": "kg:read — read world wiki entries",
  "campaigns.bridgeScopeKgWrite": "kg:write — push documents or proposals to the world wiki",
  "campaigns.bridgeScopeRecapRead": "recap:read — read session recaps",
  "campaigns.bridgeScopeGlyphoxaRead":
    "glyphoxa:read — read Glyphoxa help, cast, players, scenes, campaign info, session status, and highlights (GM tokens also proposals)",
  "campaigns.bridgeScopeCastWrite": "cast:write — manage NPCs, tool grants, and player characters",
  "campaigns.bridgeScopeCampaignWrite":
    "campaign:write — update campaign settings, scenes, and wiki entries",
  "campaigns.bridgeScopeSessionWrite":
    "session:write — control live voice session: switch scene, mute NPCs, stand-ins, party marker",
  "campaigns.bridgeNameLabel": "Label",
  "campaigns.bridgeNamePlaceholder": "e.g. Foundry VTT table",
  "campaigns.bridgeNameRequired": "Enter a label so you can recognize this token later.",
  "campaigns.bridgeScopesRequired": "Choose at least one scope.",
  "campaigns.bridgeExpiryLabel": "Token expiry (days, 0 = never)",
  "campaigns.bridgeExpiryInvalid": "Expiry must be between 0 and 365 days.",
  "campaigns.bridgeLastUsed": "Last used {date}",
  "campaigns.bridgeNeverUsed": "Never used",
  "campaigns.bridgeExpires": "Expires {date}",
  "campaigns.bridgeNeverExpires": "Never expires",
  "campaigns.bridgeCodeExpires": "Code expires {date}",
  "campaigns.bridgeRevoke": "Revoke",
  "campaigns.bridgeCancelCode": "Cancel code",
  "campaigns.bridgeRevokeTitle": "Revoke “{name}”?",
  "campaigns.bridgeRevokeDesc":
    "Any VTT module or client using this token will lose access immediately. This cannot be undone.",
  "campaigns.bridgeRevoked": "Revoked token {name}",
  "campaigns.bridgeCancelCodeTitle": "Cancel pairing code for “{name}”?",
  "campaigns.bridgeCancelCodeDesc": "The code will no longer be redeemable.",
  "campaigns.bridgeCodeCancelled": "Cancelled pairing code for {name}",
  "campaigns.bridgePairDialogTitle": "Pair a VTT client",
  "campaigns.bridgePairDialogDesc":
    "Creates a single-use pairing code valid for 10 minutes. Paste it into your VTT module to exchange it for a campaign token.",
  "campaigns.bridgePairSubmit": "Generate pairing code",
  "campaigns.bridgePairCreatedTitle": "Pairing code ready",
  "campaigns.bridgePairCreatedWarn":
    "Copy this code now — it will not be shown again and expires in 10 minutes.",
  "campaigns.bridgeCreateDialogTitle": "Create a machine token",
  "campaigns.bridgeCreateDialogDesc":
    "Mints a bearer token scoped to this campaign for scripts, VTT integrations, or MCP clients.",
  "campaigns.bridgeCreateSubmit": "Create token",
  "campaigns.bridgeTokenCreatedTitle": "Machine token created",
  "campaigns.bridgeTokenCreatedWarn":
    "Copy this token now — Glyphoxa only stores its hash and cannot show it again.",
  "campaigns.bridgeActionFailed": "Couldn't complete that action: {message}",
  "campaigns.sectionDanger": "Danger zone",
  "campaigns.archiveRowTitle": "Archive this campaign",
  "campaigns.archiveRowDesc":
    "Hides it from the campaign switcher and from Discord. Nothing is deleted, and you can unarchive it on the Campaigns page.",
  "campaigns.deleteRowTitle": "Delete this campaign",
  "campaigns.deleteRowDesc":
    "Permanently removes the campaign and everything in it. This cannot be undone.",
  "campaigns.settingsLoadErrorTitle": "Couldn't load this campaign's settings",

  // ── Export ───────────────────────────────────────────────────────────────
  "campaigns.exportTitle": "Export “{name}”",
  "campaigns.exportDesc":
    "Downloads a Campaign Bundle: one file with the campaign's NPCs, world wiki, maps, players, theme and planning chats. API keys are never part of it.",
  "campaigns.exportHistory": "Session history",
  "campaigns.exportHistoryHint": "Every voice session with its transcript, and where each NPC appeared.",
  "campaigns.exportHistoryOpenCallHint":
    "Planning chats that hold speech from a voice call open to everyone are exported only together with the session history.",
  "campaigns.exportImages": "Map images & theme wallpapers",
  "campaigns.exportImagesHint":
    "The picture behind every map and any wallpapers on the campaign's theme. Without them, maps keep their pins and the theme keeps its color palette, but both arrive without images.",
  "campaigns.exportSizeNote":
    "With map images, theme wallpapers and a long history a bundle can reach many megabytes, and packing it takes a moment.",
  "campaigns.exportDownload": "Download bundle",
  "campaigns.exportPacking": "Packing…",
  "campaigns.exported": "Bundle of {name} downloaded",
  "campaigns.exportFailed": "Couldn't export the campaign",
  "campaigns.bundleBusyTitle": "The server is busy with another bundle",
  "campaigns.bundleBusy":
    "Another import or export is running right now. Wait a few seconds, then try again.",

  // ── Archive / delete ─────────────────────────────────────────────────────
  "campaigns.archived": "Archived {name}",
  "campaigns.restored": "Unarchived {name}",
  "campaigns.restoredActive": "Unarchived {name} — it is your active campaign again",
  "campaigns.deleted": "Deleted {name}",
  "campaigns.archivedNotDeleted": "{name} is archived now, but couldn't be deleted: {message}",
  "campaigns.liveRefusal":
    "{name} is in a live voice session. End the session first, then try again.",
  "campaigns.archiveTitle": "Archive “{name}”?",
  "campaigns.archiveActiveDesc":
    "This is the campaign you are working in. Archiving hides it from the campaign switcher and from Discord; nothing is deleted, and you can unarchive it at any time.",
  "campaigns.archiveDefaultDesc":
    "This is your active campaign — the one Discord and the web start page open. Archiving hides it from the campaign switcher and from Discord; nothing is deleted, and you can unarchive it at any time.",
  "campaigns.nextActive": "“{name}” becomes the active campaign.",
  "campaigns.nextActiveNone":
    "It is your only campaign that is not archived, so no campaign will be active afterwards.",
  "campaigns.nextActiveUnknown": "Another campaign becomes the active one.",
  "campaigns.deleteDescActive":
    "This archives the campaign and then permanently deletes it with everything in it — NPCs, world wiki, maps, players, planning chats, transcripts and voice sessions. This cannot be undone.",
  "campaigns.backupFirst": "Download full bundle first",
  "campaigns.backupDone": "Bundle downloaded.",

  // ── Duplicate ────────────────────────────────────────────────────────────
  "campaigns.duplicate": "Duplicate",
  "campaigns.duplicateTitle": "Duplicate “{name}”?",
  // A copy is a bundle exported without the session history: what that leaves
  // out (campaigns.exportHistoryOpenCallHint) is left out of the copy too.
  "campaigns.duplicateDesc":
    "Creates “{copy}” with the same NPCs, world wiki, maps (with their images), players and planning chats. The session history is not copied. Planning chats that hold speech from a voice call open to everyone are not copied either.",
  "campaigns.copyName": "{name} (copy)",
  "campaigns.duplicating": "Duplicating {name}…",
  "campaigns.duplicated": "Duplicated as {name}",
  "campaigns.duplicatedNoImages":
    "Duplicated as {name} — without the map images, which were too large to copy.",
  "campaigns.duplicatedNotRenamed": "A copy of {name} was created, but couldn't be renamed: {message}",
  "campaigns.couldntDuplicate": "Couldn't duplicate {name}: {message}",

  // ── Quick switcher ───────────────────────────────────────────────────────
  "campaigns.allCampaigns": "All campaigns",
  "campaigns.switcherLive": "Switch campaign — live voice session in {name}",
  "campaigns.changedElsewhere": "Active campaign changed to {name} (another tab or Discord)",
  "campaigns.switchBack": "Switch back",
} as const;

export const de: Record<keyof typeof en, string> = {
  "campaigns.metaSystem": "System",
  "campaigns.metaLanguage": "Sprache",
  "campaigns.metaCreated": "Erstellt",
  "campaigns.metaEdited": "Geändert",
  "campaigns.metaArchived": "Archiviert",
  "campaigns.metaNone": "Nicht festgelegt",
  "campaigns.working": "Wird bearbeitet…",
  "campaigns.archivedSection": "Archiviert ({count})",
  "campaigns.archivedList": "Archivierte Kampagnen",
  "campaigns.unarchiveNamed": "{name} wiederherstellen",
  "campaigns.searchLabel": "Kampagnen durchsuchen",
  "campaigns.searchPlaceholder": "Nach Name oder System suchen…",
  "campaigns.sortLabel": "Kampagnen sortieren nach",
  "campaigns.sortName": "Name",
  "campaigns.sortEdited": "Zuletzt geändert",
  "campaigns.noMatchesTitle": "Keine Kampagne passt zu „{query}“",
  "campaigns.noMatchesDesc":
    "Prüfe die Schreibweise oder leere die Suche, um wieder alle Kampagnen zu sehen.",
  "campaigns.clearSearch": "Suche leeren",
  "campaigns.emptyTitle": "Noch keine Kampagnen",
  "campaigns.emptyDesc":
    "Eine Kampagne enthält deine NPCs, das Welt-Wiki, die Karten und die Sessions, die ihr spielt. Erstelle deine erste oder importiere ein Kampagnen-Bundle von einem anderen Tisch.",
  "campaigns.allArchivedTitle": "Alle Kampagnen sind archiviert",
  "campaigns.allArchivedDesc":
    "Stelle unten eine wieder her, um darin weiterzuarbeiten, oder beginne eine neue Kampagne.",
  "campaigns.loadErrorTitle": "Deine Kampagnen konnten nicht geladen werden",

  "campaigns.menuSettings": "Einstellungen",
  "campaigns.menuExport": "Bundle exportieren…",
  "campaigns.menuDuplicate": "Duplizieren…",
  "campaigns.menuArchiveAsk": "Archivieren…",

  "campaigns.newCampaignDesc":
    "Eine Kampagne bekommt ihren eigenen Butler, ihre NPCs, ihr Welt-Wiki und ihre Karten. Alles hier lässt sich später ändern.",
  "campaigns.creating": "Wird erstellt…",
  "campaigns.created": "{name} erstellt — dein Butler ist bereit",
  "campaigns.createdDeferred":
    "{name} erstellt. Gerade läuft eine Session — sie wird zur aktiven Kampagne, sobald die Session endet.",

  "campaigns.settingsTitle": "Einstellungen — {name}",
  "campaigns.sectionGeneral": "Allgemein",
  "campaigns.sectionRecap": "Session-Recaps",
  "campaigns.recapLede":
    "Bestimme Tonfall und Format der Recaps für diese Kampagne. Dein Butler bleibt der Erzähler, folgt aber vorrangig deinen Stilvorgaben.",
  "campaigns.sectionHighlights": "Session-Highlights",
  "campaigns.highlightsLede":
    "Glyphoxa kann die besten Momente einer Session als Clip festhalten. Aufgenommen wird erst, wenn du die Aufnahme einschaltest — und dann nur, wer zustimmt.",
  "campaigns.sectionScenes": "Szenen & Discord",
  "campaigns.scenesLede":
    "Teile Szenenwechsel optional in einem Discord-Textkanal, damit Spieler das Hintergrundbild direkt im Chat sehen.",
  "campaigns.nameRequired": "Eine Kampagne braucht einen Namen.",
  "campaigns.sectionData": "Daten",
  "campaigns.dataExportTitle": "Kampagnen-Bundle",
  "campaigns.dataExportDesc":
    "Eine Datei mit den NPCs, dem Welt-Wiki, den Karten, Spielern, dem Theme und den Planungs-Chats dieser Kampagne — und, wenn du willst, mit dem Session-Verlauf, den Kartenbildern und den Theme-Hintergründen. Behalte sie als Kopie oder importiere sie an einem anderen Tisch.",
  "campaigns.sectionBridge": "VTT- & API-Zugriff",
  "campaigns.bridgeLede":
    "Verbinde Foundry VTT oder externe Werkzeuge mit dieser Kampagne über eingeschränkte Maschinen-Tokens. Tokens nutzen nie deine Browser-Sitzung und lassen sich jederzeit widerrufen.",
  "campaigns.bridgeLoadError": "Die Maschinen-Tokens dieser Kampagne konnten nicht geladen werden",
  "campaigns.bridgeLoading": "Maschinen-Tokens werden geladen…",
  "campaigns.bridgePairAction": "VTT koppeln…",
  "campaigns.bridgeCreateAction": "Token erstellen…",
  "campaigns.bridgeEmpty": "Für diese Kampagne gibt es noch keine Maschinen-Tokens oder aktiven Kopplungscodes.",
  "campaigns.bridgePairingHeading": "Aktive Kopplungscodes",
  "campaigns.bridgeTokensHeading": "Maschinen-Tokens",
  "campaigns.bridgeStateActive": "Aktiv",
  "campaigns.bridgeStateExpired": "Abgelaufen",
  "campaigns.bridgeStateRevoked": "Widerrufen",
  "campaigns.bridgeVisibilityGM": "SL",
  "campaigns.bridgeVisibilityPlayer": "Spieler",
  "campaigns.bridgeVisibilityLabel": "Sichtbarkeit",
  "campaigns.bridgeVisibilityGMDesc": "Kann SL-private Inhalte lesen und schreiben, sofern passende Scopes gewährt sind.",
  "campaigns.bridgeVisibilityPlayerDesc": "Sieht nie SL-private Inhalte; Wiki-Schreibzugriffe werden immer als Vorschläge eingereicht.",
  "campaigns.bridgeScopesLabel": "Berechtigungen",
  "campaigns.bridgeScopeMapWrite": "map:write — live Party-Marker aktualisieren",
  "campaigns.bridgeScopeKgRead": "kg:read — Welt-Wiki-Einträge lesen",
  "campaigns.bridgeScopeKgWrite": "kg:write — Dokumente oder Vorschläge ans Welt-Wiki senden",
  "campaigns.bridgeScopeRecapRead": "recap:read — Session-Rückblicke lesen",
  "campaigns.bridgeScopeGlyphoxaRead":
    "glyphoxa:read — Glyphoxa-Hilfe, Besetzung, Spieler, Szenen, Kampagneninfos, Session-Status und Highlights lesen (SL-Tokens auch Vorschläge)",
  "campaigns.bridgeScopeCastWrite": "cast:write — NPCs, Tool-Berechtigungen und Spielercharaktere verwalten",
  "campaigns.bridgeScopeCampaignWrite":
    "campaign:write — Kampagneneinstellungen, Szenen und Wiki-Einträge aktualisieren",
  "campaigns.bridgeScopeSessionWrite":
    "session:write — Live-Sprachsession steuern: Szene wechseln, NPCs stummschalten, Stand-ins, Party-Marker",
  "campaigns.bridgeNameLabel": "Bezeichnung",
  "campaigns.bridgeNamePlaceholder": "z. B. Foundry-VTT-Tisch",
  "campaigns.bridgeNameRequired": "Gib eine Bezeichnung ein, damit du dieses Token später wiedererkennst.",
  "campaigns.bridgeScopesRequired": "Wähle mindestens eine Berechtigung aus.",
  "campaigns.bridgeExpiryLabel": "Token-Ablauf (Tage, 0 = nie)",
  "campaigns.bridgeExpiryInvalid": "Der Ablauf muss zwischen 0 und 365 Tagen liegen.",
  "campaigns.bridgeLastUsed": "Zuletzt genutzt {date}",
  "campaigns.bridgeNeverUsed": "Nie genutzt",
  "campaigns.bridgeExpires": "Läuft ab {date}",
  "campaigns.bridgeNeverExpires": "Läuft nie ab",
  "campaigns.bridgeCodeExpires": "Code läuft ab {date}",
  "campaigns.bridgeRevoke": "Widerrufen",
  "campaigns.bridgeCancelCode": "Code abbrechen",
  "campaigns.bridgeRevokeTitle": "„{name}“ widerrufen?",
  "campaigns.bridgeRevokeDesc":
    "Jedes VTT-Modul oder jeder Client mit diesem Token verliert sofort den Zugriff. Das kann nicht rückgängig gemacht werden.",
  "campaigns.bridgeRevoked": "Token {name} widerrufen",
  "campaigns.bridgeCancelCodeTitle": "Kopplungscode für „{name}“ abbrechen?",
  "campaigns.bridgeCancelCodeDesc": "Der Code kann dann nicht mehr eingelöst werden.",
  "campaigns.bridgeCodeCancelled": "Kopplungscode für {name} abgebrochen",
  "campaigns.bridgePairDialogTitle": "VTT-Client koppeln",
  "campaigns.bridgePairDialogDesc":
    "Erzeugt einen einmaligen Kopplungscode, gültig für 10 Minuten. Füge ihn in dein VTT-Modul ein, um ein Kampagnen-Token zu erhalten.",
  "campaigns.bridgePairSubmit": "Kopplungscode erzeugen",
  "campaigns.bridgePairCreatedTitle": "Kopplungscode bereit",
  "campaigns.bridgePairCreatedWarn":
    "Kopiere diesen Code jetzt — er wird nicht noch einmal angezeigt und läuft in 10 Minuten ab.",
  "campaigns.bridgeCreateDialogTitle": "Maschinen-Token erstellen",
  "campaigns.bridgeCreateDialogDesc":
    "Erstellt ein Bearer-Token für diese Kampagne — für Skripte, VTT-Integrationen oder MCP-Clients.",
  "campaigns.bridgeCreateSubmit": "Token erstellen",
  "campaigns.bridgeTokenCreatedTitle": "Maschinen-Token erstellt",
  "campaigns.bridgeTokenCreatedWarn":
    "Kopiere dieses Token jetzt — Glyphoxa speichert nur den Hash und kann es nicht noch einmal anzeigen.",
  "campaigns.bridgeActionFailed": "Aktion fehlgeschlagen: {message}",
  "campaigns.sectionDanger": "Gefahrenzone",
  "campaigns.archiveRowTitle": "Diese Kampagne archivieren",
  "campaigns.archiveRowDesc":
    "Blendet sie in der Kampagnen-Auswahl und in Discord aus. Nichts wird gelöscht, und du kannst sie auf der Kampagnen-Seite wiederherstellen.",
  "campaigns.deleteRowTitle": "Diese Kampagne löschen",
  "campaigns.deleteRowDesc":
    "Entfernt die Kampagne und alles darin endgültig. Das kann nicht rückgängig gemacht werden.",
  "campaigns.settingsLoadErrorTitle":
    "Die Einstellungen dieser Kampagne konnten nicht geladen werden",

  "campaigns.exportTitle": "„{name}“ exportieren",
  "campaigns.exportDesc":
    "Lädt ein Kampagnen-Bundle herunter: eine Datei mit den NPCs, dem Welt-Wiki, den Karten, Spielern, dem Theme und den Planungs-Chats der Kampagne. API-Schlüssel sind nie enthalten.",
  "campaigns.exportHistory": "Session-Verlauf",
  "campaigns.exportHistoryHint":
    "Jede Session mit ihrer Mitschrift und den Auftritten der einzelnen NPCs.",
  "campaigns.exportHistoryOpenCallHint":
    "Planungs-Chats mit Gesprochenem aus einem für alle offenen Sprachanruf werden nur zusammen mit dem Session-Verlauf exportiert.",
  "campaigns.exportImages": "Kartenbilder & Theme-Hintergründe",
  "campaigns.exportImagesHint":
    "Das Bild hinter jeder Karte sowie eventuelle Hintergründe des Kampagnen-Themes. Ohne sie behalten Karten ihre Pins und das Theme seine Farbpalette, kommen aber ohne Bilder an.",
  "campaigns.exportSizeNote":
    "Mit Kartenbildern, Theme-Hintergründen und langem Verlauf kann ein Bundle viele Megabyte groß werden, und das Packen dauert einen Moment.",
  "campaigns.exportDownload": "Bundle herunterladen",
  "campaigns.exportPacking": "Wird gepackt…",
  "campaigns.exported": "Bundle von {name} heruntergeladen",
  "campaigns.exportFailed": "Die Kampagne konnte nicht exportiert werden",
  "campaigns.bundleBusyTitle": "Der Server ist mit einem anderen Bundle beschäftigt",
  "campaigns.bundleBusy":
    "Gerade läuft ein anderer Import oder Export. Warte ein paar Sekunden und versuch es dann noch einmal.",

  "campaigns.archived": "{name} archiviert",
  "campaigns.restored": "{name} wiederhergestellt",
  "campaigns.restoredActive": "{name} wiederhergestellt — sie ist wieder deine aktive Kampagne",
  "campaigns.deleted": "{name} gelöscht",
  "campaigns.archivedNotDeleted":
    "{name} ist jetzt archiviert, konnte aber nicht gelöscht werden: {message}",
  "campaigns.liveRefusal":
    "In {name} läuft gerade eine Session. Beende zuerst die Session und versuch es dann noch einmal.",
  "campaigns.archiveTitle": "„{name}“ archivieren?",
  "campaigns.archiveActiveDesc":
    "Das ist die Kampagne, in der du gerade arbeitest. Archivieren blendet sie in der Kampagnen-Auswahl und in Discord aus; nichts wird gelöscht, und du kannst sie jederzeit wiederherstellen.",
  "campaigns.archiveDefaultDesc":
    "Das ist deine aktive Kampagne — die, die Discord und die Startseite öffnen. Archivieren blendet sie in der Kampagnen-Auswahl und in Discord aus; nichts wird gelöscht, und du kannst sie jederzeit wiederherstellen.",
  "campaigns.nextActive": "„{name}“ wird zur aktiven Kampagne.",
  "campaigns.nextActiveNone":
    "Sie ist deine einzige nicht archivierte Kampagne — danach ist keine Kampagne aktiv.",
  "campaigns.nextActiveUnknown": "Eine andere Kampagne wird zur aktiven.",
  "campaigns.deleteDescActive":
    "Das archiviert die Kampagne und löscht sie dann endgültig — mit allen NPCs, dem Welt-Wiki, Karten, Spielern, Planungs-Chats, Mitschriften und Sessions. Das kann nicht rückgängig gemacht werden.",
  "campaigns.backupFirst": "Zuerst vollständiges Bundle herunterladen",
  "campaigns.backupDone": "Bundle heruntergeladen.",

  "campaigns.duplicate": "Duplizieren",
  "campaigns.duplicateTitle": "„{name}“ duplizieren?",
  "campaigns.duplicateDesc":
    "Erstellt „{copy}“ mit denselben NPCs, demselben Welt-Wiki, den Karten (samt Bildern), Spielern und Planungs-Chats. Der Session-Verlauf wird nicht kopiert. Planungs-Chats mit Gesprochenem aus einem für alle offenen Sprachanruf werden ebenfalls nicht kopiert.",
  "campaigns.copyName": "{name} (Kopie)",
  "campaigns.duplicating": "{name} wird dupliziert…",
  "campaigns.duplicated": "Dupliziert als {name}",
  "campaigns.duplicatedNoImages":
    "Dupliziert als {name} — ohne die Kartenbilder, die zum Kopieren zu groß waren.",
  "campaigns.duplicatedNotRenamed":
    "Eine Kopie von {name} wurde erstellt, konnte aber nicht umbenannt werden: {message}",
  "campaigns.couldntDuplicate": "{name} konnte nicht dupliziert werden: {message}",

  "campaigns.allCampaigns": "Alle Kampagnen",
  "campaigns.switcherLive": "Kampagne wechseln — Session läuft in {name}",
  "campaigns.changedElsewhere":
    "Aktive Kampagne wurde zu {name} gewechselt (anderer Tab oder Discord)",
  "campaigns.switchBack": "Zurückwechseln",
};
