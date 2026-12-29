// Filled by the per-area localization pass. `en` is the key source of truth;
// `de` must cover every key (compile-checked).

export const en = {
  // — CampaignSwitcher (topbar quick switcher, #266/#267) —
  "components.campaignOverline": "Campaign",
  "components.createFirstCampaign": "Create your first campaign",
  "components.selectCampaign": "Select campaign",
  "components.switchCampaign": "Switch campaign",
  "components.switchCampaignActive": "Switch campaign — active: {name}",
  "components.campaignsGroupLabel": "Campaigns",
  "components.archivedBadge": "Archived",
  "components.newCampaign": "New campaign",
  "components.couldntLoadCampaigns": "Couldn't load campaigns: {message}",
  "components.couldntSwitchCampaign": "Couldn't switch campaign: {message}",

  // — Campaign lifecycle actions (card menu and dialogs, #269) —
  "components.campaignActionsFor": "Actions for {name}",
  "components.archive": "Archive",
  "components.unarchive": "Unarchive",
  "components.deleteEllipsis": "Delete…",
  "components.couldntExportCampaign": "Couldn't export campaign: {message}",
  "components.couldntArchiveCampaign": "Couldn't archive campaign: {message}",
  "components.couldntUnarchiveCampaign": "Couldn't unarchive campaign: {message}",
  "components.couldntDeleteCampaign": "Couldn't delete campaign: {message}",
  "components.deleteCampaignTitle": "Delete “{name}”?",
  "components.deleteCampaignDescription":
    "This permanently deletes the campaign and everything in it — NPCs, world wiki, maps, players, planning chats, transcripts and voice sessions. This cannot be undone.",
  "components.deleteCampaignConfirm": "Delete campaign",
  "components.typeCampaignNameToConfirm": "Type the campaign name to confirm",

  // — Create / settings forms (shared field labels, #267/#268) —
  "components.nameLabel": "Name",
  "components.namePlaceholder": "e.g. The Sunless Citadel",
  "components.gameSystemLabel": "Game system",
  "components.spokenLanguageLabel": "Spoken language",
  "components.createLanguageHint": "The language your group plays in — you can change it later.",
  "components.createCampaign": "Create campaign",
  "components.retryActivation": "Retry activation",
  "components.couldntCreateCampaignToast": "Couldn't create the campaign: {message}",
  "components.createdCampaignCouldntSwitchToast":
    "Created the campaign, but couldn't switch to it: {message}",
  "components.createdCouldntSwitchInline": "Created it, but couldn't switch to it: {message}",
  "components.couldntCreateInline": "Couldn't create: {message}",
  "components.settingsSystemHint": "e.g. D&D 5e, Pathfinder 2e",
  "components.spokenLanguageHint":
    "The language your group plays in — applies from the next voice session.",
  "components.languageUnsupported": "{label} (unsupported)",
  "components.couldntLoadLanguages": "Couldn't load the language choices: {message}",
  "components.couldntSaveCampaignSettings": "Couldn't save campaign settings: {message}",
  "components.highlightRecordingLabel": "Highlight recording",
  "components.highlightRecordingHint":
    "Posts a consent message in the voice channel; only speakers who consent are recorded. Applies from the next session.",
  "components.highlightBarLabel": "Highlight score bar (0–10)",
  "components.highlightBarPlaceholder": "8 (default)",
  "components.highlightBarHint":
    "Minimum classifier score a moment needs to count toward a highlight. Empty = default.",
  "components.highlightConfirmLabel": "Confirmation windows",
  "components.highlightConfirmPlaceholder": "2 (default)",
  "components.highlightConfirmHint":
    "Consecutive passes at or above the bar before a clip is cut. Empty = default.",
  "components.highlightTuningApplyHint":
    "Tuning only acts while highlight recording is on, and applies from the next session.",
  "components.recapStyleLabel": "Recap style",
  "components.recapStylePlaceholder":
    "e.g. Write like a sarcastic tavern rumor sheet, or summarize the session as three rhyming riddles…",
  "components.recapStyleHint":
    "Leave empty for the default Butler recap style. Takes effect on the next recap.",
  "components.recapStyleTooLong": "Keep the recap style under {max} characters.",
  "components.recapStyleCharCount": "{count} / {max}",
  "components.recapStylePresetsLabel": "Quick templates",
  "components.recapStyleClear": "Use default",
  "components.recapPresetHumorousLabel": "Playful & funny",
  "components.recapPresetHumorousText":
    "Write the recap in a witty, lighthearted, and slightly mischievous tone. Play up the party's blunders, chaotic plans, and comedic timing while still covering the key events.",
  "components.recapPresetSeriousLabel": "Grim & serious",
  "components.recapPresetSeriousText":
    "Write the recap in a solemn, atmospheric, and serious tone. Emphasize danger, tension, and the weight of the party's choices, without jokes or lighthearted asides.",
  "components.recapPresetRiddleLabel": "Riddle-based",
  "components.recapPresetRiddleText":
    "Frame the recap as a sequence of short poetic riddles or cryptic clues hinting at the session's key events, encounters, and choices, so the players can piece together what happened.",
  "components.recapPresetChronicleLabel": "Bardic chronicle",
  "components.recapPresetChronicleText":
    "Tell the recap like a dramatic tavern ballad or heroic chronicle, with vivid imagery and a short closing hook teasing what awaits the party next.",
  "components.sceneChannelLabel": "Scene announcements Discord channel",
  "components.sceneChannelHint":
    "Switching to a scene with a linked image automatically posts the scene name and image to this channel.",
  "components.sceneChannelNone": "None (disabled)",
  "components.sceneChannelLoading": "Loading channels…",
  "components.sceneChannelEmpty": "No text channels found on the linked Discord server.",
  "components.sceneChannelUnavailable": "Discord channels unavailable: {message}",
  "components.sceneChannelSavedUnknown": "#{id} (not in channel list)",

  // — ImportCampaignButton (bundle restore, #294) —
  "components.importing": "Importing…",
  "components.importConfirmTitle": "Import this bundle?",
  "components.importConfirmBefore": "Create a new campaign from ",
  "components.importConfirmAfter": ". Nothing existing is overwritten.",
  "components.importConfirmAction": "Import",
  "components.importedTitle": "Imported “{name}”",
  "components.importedSwitchPrompt":
    "“{name}” was imported as a new campaign — switch to it now?",
  "components.importSwitch": "Switch",
  "components.importNotNow": "Not now",
  "components.couldntImportCampaign": "Couldn't import campaign: {message}",
  "components.importedCouldntSwitch": "Imported it, but couldn't switch to it: {message}",
  "components.importDroppedRefOne":
    "1 participant reference could not be mapped and was dropped.",
  "components.importDroppedRefMany":
    "{n} participant references could not be mapped and were dropped.",
  "components.importThemeCustom":
    "Imported custom theme “{name}” into your theme library.",
  "components.importThemeCustomWithAssetsOne":
    "Imported custom theme “{name}” with 1 wallpaper into your theme library.",
  "components.importThemeCustomWithAssetsMany":
    "Imported custom theme “{name}” with {n} wallpapers into your theme library.",
  "components.importThemeBuiltin":
    "Bundle referenced built-in theme “{name}”.",
  "components.importThemeWallpapersOmittedOne":
    "1 theme wallpaper was not included in this bundle; the theme's color palette was imported without it.",
  "components.importThemeWallpapersOmittedMany":
    "{n} theme wallpapers were not included in this bundle; the theme's color palette was imported without them.",

  // — Import menu + FoundryImportDialog (Foundry VTT import, #289) —
  // The header action is a menu: a Campaign Bundle, or a Foundry VTT export.
  // Vocabulary as in knowledge.ts: Knowledge Graph nodes are "entries", edges
  // "connections", gm_private is "GM-only".
  "components.importMenu": "Import",
  "components.importMenuBundle": "Campaign Bundle…",
  "components.importMenuFoundry": "Foundry VTT export…",
  "components.foundryTitle": "Import from Foundry VTT",
  "components.foundryDesc":
    "Creates a new campaign from a Foundry VTT world. Nothing existing is overwritten.",
  "components.foundryWhatComes":
    "Journal entries and actors become wiki entries, scenes become maps with their pins.",
  "components.foundryUploadHelp":
    "Upload a zip of your world folder, or the JSON files you get from right-click → Export Data. Scene images come along only when they are inside the zip.",
  "components.foundryRights":
    "Only import content you have the right to use. Purchased adventures and modules stay under their own licence.",
  "components.foundryFilesLabel": "Files",
  "components.foundryChooseFiles": "Choose files…",
  "components.foundryChooseOtherFiles": "Choose other files…",
  "components.foundryNoFiles": "Nothing chosen yet. Zip and JSON files are accepted.",
  "components.foundryChosenFiles": "Chosen files",
  "components.foundryFilesTotalOne": "1 file, {size}",
  "components.foundryFilesTotalMany": "{n} files, {size} in total",
  "components.foundryMoreFiles": "…and {n} more",
  "components.foundrySizeMB": "{n} MB",
  "components.foundrySizeKB": "{n} KB",
  "components.foundryOverLimit":
    "These files are {size} together. One import takes at most {max}, and the upload itself needs a little of that. Leave out large images or videos, or import the world in parts.",
  "components.foundryTooManyFiles":
    "One import takes at most {max} files. Zip your world folder and upload the zip, or import the files in batches.",
  "components.foundryVisibilityLabel": "Visibility",
  "components.foundryVisibilityFoundry": "Keep Foundry's visibility",
  "components.foundryVisibilityOpen": "Let NPCs know everything",
  "components.foundryVisibilityFoundryHint":
    "Entries your players could not read in Foundry become GM-only and stay hidden from your NPCs.",
  "components.foundryVisibilityOpenHint":
    "Every entry is public, so your NPCs can draw on it. Only secret blocks and GM notes stay GM-only.",
  "components.foundryImportAction": "Import",
  "components.foundryFailedTitle": "Couldn't import the Foundry export",
  "components.foundryTooLarge":
    "This upload is too large, or unpacks to more than one import can take. Leave out large images or videos, or import the world in parts.",
  "components.foundryErrorEmpty":
    "No journal entries, actors or scenes were found in these files. Upload a zip of the world folder, or JSON files from Export Data.",
  // The Foundry CLI's `fvtt package unpack --yaml`; without the option it
  // writes JSON.
  "components.foundryErrorOnlyYaml":
    "These files hold no journal entries, actors or scenes that could be read, only YAML files, which are not read. Unpack the compendium again without the --yaml option (JSON is the Foundry CLI's default) and upload those files.",
  "components.foundryErrorTooManyEntries":
    "This export holds more entries than one import can take (2,000). Import it in parts, for example folder by folder.",
  "components.foundryErrorTooMuchText":
    "This export holds more text than one import can take. Import it in parts, for example folder by folder.",
  "components.foundryErrorTooSlow":
    "Converting this export took too long and was stopped. Import it in parts, for example folder by folder.",
  "components.foundryErrorBadOption":
    "The visibility choice was not understood. Reload the page and try again.",
  "components.foundryCountsLabel": "What was imported",
  "components.foundryCountEntries": "Entries",
  "components.foundryCountConnections": "Connections",
  "components.foundryCountMaps": "Maps",
  "components.foundryCountPins": "Pins",
  "components.foundryNoticesTitle": "Worth knowing",
  // One sentence per converter notice code; each ends in its count so one
  // wording holds for 1 and for many.
  "components.foundryNoticePagesSkipped":
    "Journal pages without text (images, PDFs, videos) that were left out: {count}",
  "components.foundryNoticeJournalsEmpty": "Journal entries without any text that were left out: {count}",
  "components.foundryNoticeActorsSkipped":
    "Actors that are neither characters nor NPCs (vehicles, groups, loot) and were left out: {count}",
  "components.foundryNoticeActorsNoBio": "Actors without a biography that were left out: {count}",
  "components.foundryNoticeScenesSkipped":
    "Scenes with neither a usable image nor pins that were left out: {count}",
  "components.foundryNoticeImagesMissing":
    "Map images that were not in the upload: {count}. These maps came in without a picture.",
  "components.foundryNoticeImagesUnsupported":
    "Map images in a format that can't be shown (video, SVG): {count}. These maps came in without a picture.",
  "components.foundryNoticeImagesOverBudget":
    "Map images left out because the import already carried as many as it can: {count}",
  "components.foundryNoticePinsDropped": "Map notes that could not be placed as pins: {count}",
  "components.foundryNoticePinsApproximate":
    "Maps whose pins may sit slightly off (hex grid, or a scaled or rotated background): {count}",
  "components.foundryNoticeTextTruncated": "Texts that were too long and were shortened: {count}",
  "components.foundryNoticeModuleContent":
    "Entries that come from a compendium or module: {count}. Make sure you have the right to use them.",
  // The second sentence, here and in the two notices below: an entry can be
  // stored twice in an upload (a NeDB database keeps older versions, a zip a
  // backup). The import follows the copy it could read, which may be shared
  // more widely than the one it could not.
  "components.foundryNoticeFilesIgnored":
    "Files that were not recognised and were ignored: {count}. An entry that is also in one of these files was imported from the copy that could be read, so check how it is shared.",
  // The limits are the converter's (1000 link targets per entry, 20,000
  // connections per import).
  "components.foundryNoticeLinksDropped":
    "Links between entries left out because the import had more than it keeps (1,000 targets per entry, 20,000 connections per import): {count}. The text of the entries is unaffected.",
  // Names the visibility choice by its label (foundryVisibilityOpen).
  "components.foundryNoticeOwnershipMissing":
    "Documents with no sharing information (Foundry's single-document exports leave it out) that therefore came in GM-only: {count}. Choose “Let NPCs know everything” to import them as public.",
  // See foundryErrorOnlyYaml. (A map note that points at a journal entry
  // missing from the import is GM-only whether or not a file was skipped:
  // internal/foundry, place.)
  "components.foundryNoticeYamlSkipped":
    "YAML files are not read: {count}. Unpack the compendium again without the --yaml option (JSON is the Foundry CLI's default) and import those files. An entry that is also in a file that was read came from that copy alone, so check how it is shared.",
  // Lines of a NeDB file or values of a LevelDB that are no JSON object or
  // are over the size one document may have (fvtt.World.DroppedDocuments).
  // "Could not be read as stored", not "left out": the count includes
  // records whose document was imported all the same, from another record.
  "components.foundryNoticeDocumentsDropped":
    "Records in a database that were damaged or too large and could not be read: {count}. An entry that is also stored elsewhere in the upload was imported from the copy that could be read, which may be an older version, so check its text and how it is shared.",
  // Pins on maps players can see whose note names a journal entry, or a page
  // of one, that is not in the import (internal/foundry, place).
  "components.foundryNoticeNotesPrivate":
    "Map notes that came in GM-only because the journal entry or page they point to is not in the import: {count}. Share those pins yourself if your players should see them.",
  "components.foundryNoticeLegacyDbUnverified":
    "Legacy database files (*.db) read without a world.json manifest: {count}. They may predate a Foundry v11 migration; upload the whole world folder to be sure.",

  // — PlayerBindForm (Character bind, #279) —
  "components.characterNameLabel": "Character name",
  "components.characterNamePlaceholder": "Who does the player play?",
  "components.aliasesLabel": "Aliases",
  "components.removeAlias": "Remove alias {alias}",
  "components.addAliasLabel": "Add alias",
  "components.addAliasPlaceholder": "Add an alias…",
  "components.add": "Add",
  "components.discordUserLabel": "Discord user",
  "components.discordUserIdLabel": "Discord user ID",
  "components.discordUserIdPlaceholder": "Discord user ID (numbers only)",
  "components.discordUserIdDigitsOnly": "A Discord user ID is digits only.",
  "components.fromVoice": "From voice",
  "components.voiceChannelMembers": "Voice channel members",
  "components.bindsTo": "Links to {name}.",
  "components.bindHint": "Pick a voice-channel member, or paste a Discord user ID.",

  // — SidebarUser / LegalFooter —
  "components.logOut": "Log out",
  "components.legalNavLabel": "Legal",
  // "Impressum" stays in both languages: it is the name German law made known.
  "components.legalImprint": "Impressum",
  "components.legalPrivacyPolicy": "Privacy Policy",
  // The short form, for the footer and the account menu.
  "components.legalPrivacy": "Privacy Policy",
  "components.legalTerms": "Terms of Use",

  // — ui primitives (Select / Combobox / ConfirmDialog defaults) —
  "components.selectPlaceholder": "Select…",
  "components.searchPlaceholder": "Search…",
  "components.noMatches": "No matches",
  "components.useCustomValue": 'Use "{text}"',
  "components.comboboxOptionsLabel": "Options",
  "components.typeToConfirm": "Type “{text}” to confirm",

  "components.logOutFailed": "Couldn't log out: {message}",
  // ── Import: stand-in notes (ADR-0066) ─────────────────────────────────────
  "components.importConsentsResetOne": "1 player's stand-in consent was not imported. Consent is never copied: the player gives it again.",
  "components.importConsentsResetMany": "{n} players' stand-in consent was not imported. Consent is never copied: each player gives it again.",
  "components.importJournalDroppedOne": "1 session journal entry belonged to no imported character and was left out.",
  "components.importJournalDroppedMany": "{n} session journal entries belonged to no imported character and were left out.",
} as const;

export const de: Record<keyof typeof en, string> = {
  // — CampaignSwitcher —
  "components.campaignOverline": "Kampagne",
  "components.createFirstCampaign": "Erstelle deine erste Kampagne",
  "components.selectCampaign": "Kampagne auswählen",
  "components.switchCampaign": "Kampagne wechseln",
  "components.switchCampaignActive": "Kampagne wechseln — aktiv: {name}",
  "components.campaignsGroupLabel": "Kampagnen",
  "components.archivedBadge": "Archiviert",
  "components.newCampaign": "Neue Kampagne",
  "components.couldntLoadCampaigns": "Kampagnen konnten nicht geladen werden: {message}",
  "components.couldntSwitchCampaign": "Kampagne konnte nicht gewechselt werden: {message}",

  // — CampaignRowActions —
  "components.campaignActionsFor": "Aktionen für {name}",
  "components.archive": "Archivieren",
  "components.unarchive": "Wiederherstellen",
  "components.deleteEllipsis": "Löschen…",
  "components.couldntExportCampaign": "Export fehlgeschlagen: {message}",
  "components.couldntArchiveCampaign": "Archivieren fehlgeschlagen: {message}",
  "components.couldntUnarchiveCampaign": "Wiederherstellen fehlgeschlagen: {message}",
  "components.couldntDeleteCampaign": "Löschen fehlgeschlagen: {message}",
  "components.deleteCampaignTitle": "„{name}“ löschen?",
  "components.deleteCampaignDescription":
    "Das löscht die Kampagne endgültig — mit allen NPCs, dem Welt-Wiki, Karten, Spielern, Planungs-Chats, Mitschriften und Sessions. Das kann nicht rückgängig gemacht werden.",
  "components.deleteCampaignConfirm": "Kampagne löschen",
  "components.typeCampaignNameToConfirm": "Gib den Kampagnennamen ein, um zu bestätigen",

  // — Create / settings forms —
  "components.nameLabel": "Name",
  "components.namePlaceholder": "z. B. The Sunless Citadel",
  "components.gameSystemLabel": "Spielsystem",
  "components.spokenLanguageLabel": "Gesprochene Sprache",
  "components.createLanguageHint":
    "Die Sprache, in der eure Gruppe spielt — du kannst sie später ändern.",
  "components.createCampaign": "Kampagne erstellen",
  "components.retryActivation": "Aktivierung wiederholen",
  "components.couldntCreateCampaignToast":
    "Kampagne konnte nicht erstellt werden: {message}",
  "components.createdCampaignCouldntSwitchToast":
    "Kampagne erstellt, aber der Wechsel ist fehlgeschlagen: {message}",
  "components.createdCouldntSwitchInline":
    "Erstellt, aber der Wechsel ist fehlgeschlagen: {message}",
  "components.couldntCreateInline": "Erstellen fehlgeschlagen: {message}",
  "components.settingsSystemHint": "z. B. D&D 5e, Pathfinder 2e",
  "components.spokenLanguageHint":
    "Die Sprache, in der eure Gruppe spielt — gilt ab der nächsten Session.",
  "components.languageUnsupported": "{label} (nicht unterstützt)",
  "components.couldntLoadLanguages":
    "Sprachauswahl konnte nicht geladen werden: {message}",
  "components.couldntSaveCampaignSettings":
    "Einstellungen konnten nicht gespeichert werden: {message}",
  "components.highlightRecordingLabel": "Highlight-Aufnahme",
  "components.highlightRecordingHint":
    "Postet eine Zustimmungsnachricht im Sprachkanal; aufgenommen wird nur, wer zustimmt. Gilt ab der nächsten Session.",
  "components.highlightBarLabel": "Highlight-Schwelle (0–10)",
  "components.highlightBarPlaceholder": "8 (Standard)",
  "components.highlightBarHint":
    "Mindestbewertung des Klassifikators, damit ein Moment als Highlight zählt. Leer = Standard.",
  "components.highlightConfirmLabel": "Bestätigungsfenster",
  "components.highlightConfirmPlaceholder": "2 (Standard)",
  "components.highlightConfirmHint":
    "Aufeinanderfolgende Durchläufe auf oder über der Schwelle, bevor ein Clip geschnitten wird. Leer = Standard.",
  "components.highlightTuningApplyHint":
    "Die Feineinstellung wirkt nur bei aktiver Highlight-Aufnahme und gilt ab der nächsten Session.",
  "components.recapStyleLabel": "Recap-Stil",
  "components.recapStylePlaceholder":
    "z. B. Schreibe wie ein sarkastisches Tavernen-Gerüchteblatt oder fasse die Session als drei gereimte Rätsel zusammen…",
  "components.recapStyleHint":
    "Leer lassen für den Standard-Stil deines Butlers. Gilt ab dem nächsten Recap.",
  "components.recapStyleTooLong": "Der Recap-Stil darf höchstens {max} Zeichen lang sein.",
  "components.recapStyleCharCount": "{count} / {max}",
  "components.recapStylePresetsLabel": "Schnell-Vorlagen",
  "components.recapStyleClear": "Standard nutzen",
  "components.recapPresetHumorousLabel": "Lustig & chaotisch",
  "components.recapPresetHumorousText":
    "Schreibe den Recap locker, humorvoll und mit einer Prise Schelmerei. Hebe chaotische Pläne, Patzer und lustige Momente der Gruppe hervor, ohne die wichtigsten Ereignisse auszulassen.",
  "components.recapPresetSeriousLabel": "Düster & ernst",
  "components.recapPresetSeriousText":
    "Schreibe den Recap ernst, atmosphärisch und düster. Betone Gefahr, Spannung und die Tragweite der Entscheidungen der Gruppe — ohne Witze oder lockere Kommentare.",
  "components.recapPresetRiddleLabel": "Auf Rätselbasis",
  "components.recapPresetRiddleText":
    "Formuliere den Recap als Folge kurzer poetischer Rätsel oder kryptischer Hinweise auf die wichtigsten Ereignisse, Begegnungen und Entscheidungen der Session, damit die Gruppe das Geschehene wiedererkennt.",
  "components.recapPresetChronicleLabel": "Barden-Chronik",
  "components.recapPresetChronicleText":
    "Erzähle den Recap wie eine schwungvolle Tavernen-Ballade oder Heldenchronik, mit bildhafter Sprache und einem kurzen Ausblick am Ende auf das, was die Gruppe als Nächstes erwartet.",
  "components.sceneChannelLabel": "Discord-Kanal für Szenen-Ankündigungen",
  "components.sceneChannelHint":
    "Beim Wechsel zu einer Szene mit verknüpftem Bild werden Szenenname und Bild automatisch in diesen Kanal gepostet.",
  "components.sceneChannelNone": "Keiner (deaktiviert)",
  "components.sceneChannelLoading": "Kanäle werden geladen…",
  "components.sceneChannelEmpty": "Auf dem verknüpften Discord-Server wurden keine Textkanäle gefunden.",
  "components.sceneChannelUnavailable": "Discord-Kanäle nicht verfügbar: {message}",
  "components.sceneChannelSavedUnknown": "#{id} (nicht in der Kanalliste)",

  // — ImportCampaignButton —
  "components.importing": "Wird importiert…",
  "components.importConfirmTitle": "Dieses Bundle importieren?",
  "components.importConfirmBefore": "Erstellt eine neue Kampagne aus ",
  "components.importConfirmAfter": ". Bestehendes wird nicht überschrieben.",
  "components.importConfirmAction": "Importieren",
  "components.importedTitle": "„{name}“ importiert",
  "components.importedSwitchPrompt":
    "„{name}“ wurde als neue Kampagne importiert — jetzt zu ihr wechseln?",
  "components.importSwitch": "Wechseln",
  "components.importNotNow": "Nicht jetzt",
  "components.couldntImportCampaign": "Import fehlgeschlagen: {message}",
  "components.importedCouldntSwitch":
    "Importiert, aber der Wechsel ist fehlgeschlagen: {message}",
  "components.importDroppedRefOne":
    "1 Teilnehmer-Verknüpfung konnte nicht zugeordnet werden und wurde entfernt.",
  "components.importDroppedRefMany":
    "{n} Teilnehmer-Verknüpfungen konnten nicht zugeordnet werden und wurden entfernt.",
  "components.importThemeCustom":
    "Eigenes Theme „{name}“ wurde in deine Theme-Bibliothek importiert.",
  "components.importThemeCustomWithAssetsOne":
    "Eigenes Theme „{name}“ mit 1 Hintergrundbild wurde in deine Theme-Bibliothek importiert.",
  "components.importThemeCustomWithAssetsMany":
    "Eigenes Theme „{name}“ mit {n} Hintergrundbildern wurde in deine Theme-Bibliothek importiert.",
  "components.importThemeBuiltin":
    "Das Bundle verwies auf das eingebaute Theme „{name}“.",
  "components.importThemeWallpapersOmittedOne":
    "1 Theme-Hintergrundbild war in diesem Bundle nicht enthalten; die Farbpalette des Themes wurde ohne Bild importiert.",
  "components.importThemeWallpapersOmittedMany":
    "{n} Theme-Hintergrundbilder waren in diesem Bundle nicht enthalten; die Farbpalette des Themes wurde ohne Bilder importiert.",

  // — Import-Menü + FoundryImportDialog (#289) —
  // gm_private heißt wie überall „nur für GM“ (knowledge.gmOnlyBadge), ohne Artikel.
  "components.importMenu": "Importieren",
  "components.importMenuBundle": "Kampagnen-Bundle…",
  "components.importMenuFoundry": "Foundry-VTT-Export…",
  "components.foundryTitle": "Aus Foundry VTT importieren",
  "components.foundryDesc":
    "Erstellt eine neue Kampagne aus einer Foundry-VTT-Welt. Bestehendes wird nicht überschrieben.",
  "components.foundryWhatComes":
    "Aus Journaleinträgen und Akteuren werden Wiki-Einträge, aus Szenen Karten mit ihren Pins.",
  "components.foundryUploadHelp":
    "Lade ein Zip deines Weltordners hoch oder die JSON-Dateien, die du per Rechtsklick → „Daten exportieren“ bekommst. Szenenbilder kommen nur mit, wenn sie im Zip liegen.",
  "components.foundryRights":
    "Importiere nur Inhalte, die du verwenden darfst. Gekaufte Abenteuer und Module bleiben unter ihrer eigenen Lizenz.",
  "components.foundryFilesLabel": "Dateien",
  "components.foundryChooseFiles": "Dateien auswählen…",
  "components.foundryChooseOtherFiles": "Andere Dateien auswählen…",
  "components.foundryNoFiles": "Noch nichts ausgewählt. Möglich sind Zip- und JSON-Dateien.",
  "components.foundryChosenFiles": "Ausgewählte Dateien",
  "components.foundryFilesTotalOne": "1 Datei, {size}",
  "components.foundryFilesTotalMany": "{n} Dateien, insgesamt {size}",
  "components.foundryMoreFiles": "…und {n} weitere",
  "components.foundrySizeMB": "{n} MB",
  "components.foundrySizeKB": "{n} KB",
  "components.foundryOverLimit":
    "Diese Dateien sind zusammen {size} groß. Ein Import fasst höchstens {max}, und ein wenig davon braucht der Upload selbst. Lass große Bilder oder Videos weg oder importiere die Welt in Teilen.",
  "components.foundryTooManyFiles":
    "Ein Import fasst höchstens {max} Dateien. Packe deinen Weltordner in ein Zip und lade es hoch, oder importiere die Dateien in mehreren Durchgängen.",
  "components.foundryVisibilityLabel": "Sichtbarkeit",
  "components.foundryVisibilityFoundry": "Wie in Foundry belassen",
  "components.foundryVisibilityOpen": "NPCs alles wissen lassen",
  "components.foundryVisibilityFoundryHint":
    "Einträge, die deine Spieler in Foundry nicht lesen konnten, werden zu Einträgen nur für GM und bleiben deinen NPCs verborgen.",
  "components.foundryVisibilityOpenHint":
    "Alle Einträge sind öffentlich, deine NPCs können also darauf zurückgreifen. Lediglich geheime Abschnitte und GM-Notizen bleiben nur für GM.",
  "components.foundryImportAction": "Importieren",
  "components.foundryFailedTitle": "Der Foundry-Export konnte nicht importiert werden",
  "components.foundryTooLarge":
    "Dieser Upload ist zu groß oder wird entpackt größer, als ein Import fasst. Lass große Bilder oder Videos weg oder importiere die Welt in Teilen.",
  "components.foundryErrorEmpty":
    "In diesen Dateien wurden keine Journaleinträge, Akteure oder Szenen gefunden. Lade ein Zip des Weltordners hoch oder JSON-Dateien aus „Daten exportieren“.",
  "components.foundryErrorOnlyYaml":
    "Diese Dateien enthalten keine lesbaren Journaleinträge, Akteure oder Szenen, nur YAML-Dateien, und die werden nicht gelesen. Entpacke das Kompendium noch einmal ohne die Option --yaml (JSON ist der Standard der Foundry-CLI) und lade diese Dateien hoch.",
  "components.foundryErrorTooManyEntries":
    "Dieser Export enthält mehr Einträge, als ein Import fasst (2.000). Importiere ihn in Teilen, zum Beispiel Ordner für Ordner.",
  "components.foundryErrorTooMuchText":
    "Dieser Export enthält mehr Text, als ein Import fasst. Importiere ihn in Teilen, zum Beispiel Ordner für Ordner.",
  "components.foundryErrorTooSlow":
    "Die Umwandlung dieses Exports hat zu lange gedauert und wurde abgebrochen. Importiere ihn in Teilen, zum Beispiel Ordner für Ordner.",
  "components.foundryErrorBadOption":
    "Die gewählte Sichtbarkeit konnte nicht verarbeitet werden. Lade die Seite neu und versuche es noch einmal.",
  "components.foundryCountsLabel": "Was importiert wurde",
  "components.foundryCountEntries": "Einträge",
  "components.foundryCountConnections": "Verbindungen",
  "components.foundryCountMaps": "Karten",
  "components.foundryCountPins": "Pins",
  "components.foundryNoticesTitle": "Gut zu wissen",
  "components.foundryNoticePagesSkipped":
    "Ausgelassene Journalseiten ohne Text (Bilder, PDFs, Videos): {count}",
  "components.foundryNoticeJournalsEmpty": "Ausgelassene Journaleinträge ganz ohne Text: {count}",
  "components.foundryNoticeActorsSkipped":
    "Ausgelassene Akteure, die weder Charaktere noch NPCs sind (Fahrzeuge, Gruppen, Beute): {count}",
  "components.foundryNoticeActorsNoBio": "Ausgelassene Akteure ohne Biografie: {count}",
  "components.foundryNoticeScenesSkipped":
    "Ausgelassene Szenen ohne brauchbares Bild und ohne Pins: {count}",
  "components.foundryNoticeImagesMissing":
    "Kartenbilder, die im Upload fehlten: {count}. Diese Karten wurden ohne Bild importiert.",
  "components.foundryNoticeImagesUnsupported":
    "Kartenbilder in einem Format, das sich nicht anzeigen lässt (Video, SVG): {count}. Diese Karten wurden ohne Bild importiert.",
  "components.foundryNoticeImagesOverBudget":
    "Kartenbilder, die ausgelassen wurden, weil das Bildkontingent des Imports ausgeschöpft war: {count}",
  "components.foundryNoticePinsDropped":
    "Kartennotizen, die sich nicht als Pins platzieren ließen: {count}",
  "components.foundryNoticePinsApproximate":
    "Karten, deren Pins leicht versetzt sitzen können (Hexfeld-Raster oder skalierter bzw. gedrehter Hintergrund): {count}",
  "components.foundryNoticeTextTruncated": "Zu lange Texte, die gekürzt wurden: {count}",
  "components.foundryNoticeModuleContent":
    "Einträge, die aus einem Kompendium oder Modul stammen: {count}. Stell sicher, dass du sie verwenden darfst.",
  "components.foundryNoticeFilesIgnored":
    "Dateien, die nicht erkannt und deshalb übergangen wurden: {count}. Ein Eintrag, der auch in einer dieser Dateien steht, wurde aus der lesbaren Kopie importiert. Prüfe deshalb, wie er freigegeben ist.",
  "components.foundryNoticeLinksDropped":
    "Verknüpfungen zwischen Einträgen, die ausgelassen wurden, weil der Import mehr enthielt, als er behält (1.000 Ziele pro Eintrag, 20.000 Verbindungen pro Import): {count}. Der Text der Einträge ist davon nicht betroffen.",
  "components.foundryNoticeOwnershipMissing":
    "Dokumente ohne Freigabe-Informationen (Einzelexporte aus Foundry lassen sie weg), die deshalb nur für GM importiert wurden: {count}. Wähle „NPCs alles wissen lassen“, um sie als öffentlich zu importieren.",
  "components.foundryNoticeYamlSkipped":
    "YAML-Dateien werden nicht gelesen: {count}. Entpacke das Kompendium noch einmal ohne die Option --yaml (JSON ist der Standard der Foundry-CLI) und importiere diese Dateien. Ein Eintrag, der auch in einer gelesenen Datei steht, stammt allein aus dieser Kopie. Prüfe deshalb, wie er freigegeben ist.",
  "components.foundryNoticeDocumentsDropped":
    "Datensätze in einer Datenbank, die beschädigt oder zu groß waren und nicht gelesen werden konnten: {count}. Ein Eintrag, der an anderer Stelle im Upload noch einmal gespeichert ist, wurde aus der lesbaren Kopie importiert, die eine ältere Fassung sein kann. Prüfe deshalb seinen Text und wie er freigegeben ist.",
  "components.foundryNoticeNotesPrivate":
    "Kartennotizen, die nur für GM importiert wurden, weil der Journaleintrag oder die Seite, auf die sie zeigen, nicht im Import enthalten ist: {count}. Gib diese Pins selbst frei, wenn deine Spieler sie sehen sollen.",
  "components.foundryNoticeLegacyDbUnverified":
    "Ältere Datenbankdateien (*.db), die ohne world.json gelesen wurden: {count}. Sie könnten aus der Zeit vor einer Foundry-v11-Migration stammen; lade den ganzen Weltordner hoch, um sicherzugehen.",

  // — PlayerBindForm —
  "components.characterNameLabel": "Charaktername",
  "components.characterNamePlaceholder": "Wen spielt der Spieler?",
  "components.aliasesLabel": "Aliasse",
  "components.removeAlias": "Alias {alias} entfernen",
  "components.addAliasLabel": "Alias hinzufügen",
  "components.addAliasPlaceholder": "Alias hinzufügen…",
  "components.add": "Hinzufügen",
  "components.discordUserLabel": "Discord-Nutzer",
  "components.discordUserIdLabel": "Discord-Nutzer-ID",
  "components.discordUserIdPlaceholder": "Discord-Nutzer-ID (nur Ziffern)",
  "components.discordUserIdDigitsOnly": "Eine Discord-Nutzer-ID besteht nur aus Ziffern.",
  "components.fromVoice": "Aus dem Sprachkanal",
  "components.voiceChannelMembers": "Mitglieder im Sprachkanal",
  "components.bindsTo": "Wird mit {name} verknüpft.",
  "components.bindHint":
    "Wähle jemanden aus dem Sprachkanal oder füge eine Discord-Nutzer-ID ein.",

  // — SidebarUser / LegalFooter —
  "components.logOut": "Abmelden",
  "components.legalNavLabel": "Rechtliches",
  "components.legalImprint": "Impressum",
  "components.legalPrivacyPolicy": "Datenschutzerklärung",
  "components.legalPrivacy": "Datenschutz",
  "components.legalTerms": "Nutzungsbedingungen",

  // — ui primitives —
  "components.selectPlaceholder": "Auswählen…",
  "components.searchPlaceholder": "Suchen…",
  "components.noMatches": "Keine Treffer",
  "components.useCustomValue": "„{text}“ verwenden",
  "components.comboboxOptionsLabel": "Optionen",
  "components.typeToConfirm": "Gib „{text}“ ein, um zu bestätigen",

  "components.logOutFailed": "Abmelden fehlgeschlagen: {message}",
  // ── Import: stand-in notes (ADR-0066) ─────────────────────────────────────
  "components.importConsentsResetOne": "Die Vertretungs-Einwilligung von 1 Person wurde nicht importiert. Einwilligungen werden nie kopiert: Die Person erteilt sie neu.",
  "components.importConsentsResetMany": "Die Vertretungs-Einwilligungen von {n} Personen wurden nicht importiert. Einwilligungen werden nie kopiert: Jede Person erteilt sie neu.",
  "components.importJournalDroppedOne": "1 Eintrag im Sitzungsjournal gehörte zu keinem importierten Charakter und wurde ausgelassen.",
  "components.importJournalDroppedMany": "{n} Einträge im Sitzungsjournal gehörten zu keinem importierten Charakter und wurden ausgelassen.",
};
