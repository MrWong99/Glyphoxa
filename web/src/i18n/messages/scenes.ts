// Strings for Scenes (ADR-0072): the Campaign view where the GM prepares them,
// the Session screen's live switch and the `/scene` Table Action.
//
// Add each key to `en` and `de` together: the `de` annotation makes a missing
// German string a compile error, and i18n.test.tsx checks the assembled
// catalogs key for key.

export const en = {
  // ── Destination ──────────────────────────────────────────────────────────
  "scenes.tab": "Scenes",
  "scenes.lede": "Prepare the places of your adventure and who is present in each.",
  "scenes.tileOne": "scene",
  "scenes.tileMany": "scenes",

  // ── The list ─────────────────────────────────────────────────────────────
  "scenes.loading": "Loading scenes…",
  "scenes.loadErrorTitle": "Couldn't load the scenes",
  "scenes.emptyTitle": "No scenes yet",
  "scenes.emptyDesc":
    "A scene is a place of your adventure, like the shop or the pub, with the NPCs who are there. Switch the live session to a scene and only its NPCs answer.",
  "scenes.noNpcsTitle": "No NPCs to place yet",
  "scenes.noNpcsDesc":
    "A scene lines up the NPCs of your cast. Add an NPC in Cast first, then come back to set the scene.",
  "scenes.goToCast": "Go to Cast",
  "scenes.newScene": "New scene",

  // ── Scene cards ──────────────────────────────────────────────────────────
  "scenes.npcsInAria": "NPCs in {name}",
  "scenes.goneNpc": "Removed NPC",
  "scenes.activeNow": "Active now",
  "scenes.switchTo": "Switch to this scene",
  "scenes.endScene": "End scene",
  "scenes.emptyRoom": "Nobody here: no NPC answers in this scene.",
  "scenes.editAria": "Edit {name}",
  "scenes.deleteAria": "Delete {name}",
  "scenes.deleteTitle": "Delete the scene {name}?",
  "scenes.deleteDesc": "Its NPCs stay in your cast. A live session that is in this scene keeps it until you switch.",
  "scenes.deleteConfirm": "Delete scene",
  "scenes.deleteError": "Couldn't delete the scene: {message}",

  // ── The live switch (Session screen) ─────────────────────────────────────
  "scenes.offScene": "Off scene",
  "scenes.switchTitle": "Scene",
  "scenes.everyone": "Everyone",
  "scenes.switchHint": "In a scene only its NPCs answer. Everyone: no scene, every NPC is present.",
  "scenes.switchNone": "No scenes prepared.",
  "scenes.prepare": "Prepare scenes",
  "scenes.couldntSwitch": "Couldn't switch the scene: {message}",
  "scenes.errUnconfirmed": "The scene switch was not confirmed yet. It may still take effect.",
  "scenes.errSceneGone": "That scene no longer exists.",

  // ── The dialog ───────────────────────────────────────────────────────────
  "scenes.newTitle": "New scene",
  "scenes.editTitle": "Edit scene",
  "scenes.dialogDesc": "Who is present here? With the scene active, only these NPCs answer.",
  "scenes.nameLabel": "Name",
  "scenes.namePlaceholder": "The Yawning Portal",
  "scenes.noteLabel": "Note",
  "scenes.notePlaceholder": "Smoky taproom, a well in the middle of the floor.",
  "scenes.noteHint": "The NPCs in this scene know it. Keep it to what they may say.",
  "scenes.noteCount": "{n} / {max}",
  "scenes.noteTooLong": "Keep the note to {max} characters.",
  "scenes.npcsLabel": "NPCs present",
  "scenes.npcsHint": "Leave all unticked for an empty room.",
  "scenes.tooManyNpcs": "A scene holds at most {max} NPCs.",
  "scenes.create": "Create scene",
  "scenes.save": "Save",
  "scenes.saveErrorTitle": "Couldn't save the scene",
  "scenes.errNameRequired": "Give the scene a name.",
  "scenes.errNameTaken": "There is already a scene called {name}.",
  "scenes.errNameReserved": 'A scene can\'t be called "none": that word ends the scene.',
  "scenes.errInvalid": "Something in the scene was refused: {message}",
  "scenes.rosterLoading": "Loading the cast…",
  "scenes.rosterErrorTitle": "Couldn't load the cast",
  "scenes.rosterErrorDesc": "The scene's line-up can't be saved without it. Try again.",
} as const;

export const de: Record<keyof typeof en, string> = {
  "scenes.tab": "Szenen",
  "scenes.lede": "Bereite die Orte deines Abenteuers vor und wer jeweils anwesend ist.",
  "scenes.tileOne": "Szene",
  "scenes.tileMany": "Szenen",

  "scenes.loading": "Szenen werden geladen…",
  "scenes.loadErrorTitle": "Die Szenen konnten nicht geladen werden",
  "scenes.emptyTitle": "Noch keine Szenen",
  "scenes.emptyDesc":
    "Eine Szene ist ein Ort deines Abenteuers, etwa der Laden oder die Taverne, mit den NPCs, die dort sind. Schaltest du die laufende Session auf eine Szene, antworten nur ihre NPCs.",
  "scenes.noNpcsTitle": "Noch keine NPCs zum Platzieren",
  "scenes.noNpcsDesc":
    "Eine Szene stellt NPCs deiner Besetzung zusammen. Lege zuerst unter Besetzung einen NPC an und komm dann zurück.",
  "scenes.goToCast": "Zur Besetzung",
  "scenes.newScene": "Neue Szene",

  "scenes.npcsInAria": "NPCs in {name}",
  "scenes.goneNpc": "Entfernter NPC",
  "scenes.activeNow": "Gerade aktiv",
  "scenes.switchTo": "Zu dieser Szene wechseln",
  "scenes.endScene": "Szene beenden",
  "scenes.emptyRoom": "Niemand da: In dieser Szene antwortet kein NPC.",
  "scenes.editAria": "{name} bearbeiten",
  "scenes.deleteAria": "{name} löschen",
  "scenes.deleteTitle": "Die Szene {name} löschen?",
  "scenes.deleteDesc":
    "Ihre NPCs bleiben in deiner Besetzung. Eine laufende Session in dieser Szene behält sie, bis du wechselst.",
  "scenes.deleteConfirm": "Szene löschen",
  "scenes.deleteError": "Die Szene konnte nicht gelöscht werden: {message}",

  "scenes.offScene": "Nicht in der Szene",
  "scenes.switchTitle": "Szene",
  "scenes.everyone": "Alle",
  "scenes.switchHint": "In einer Szene antworten nur ihre NPCs. Alle: keine Szene, jeder NPC ist anwesend.",
  "scenes.switchNone": "Keine Szenen vorbereitet.",
  "scenes.prepare": "Szenen vorbereiten",
  "scenes.couldntSwitch": "Die Szene konnte nicht gewechselt werden: {message}",
  "scenes.errUnconfirmed": "Der Szenenwechsel wurde noch nicht bestätigt. Er kann trotzdem noch wirksam werden.",
  "scenes.errSceneGone": "Diese Szene gibt es nicht mehr.",

  "scenes.newTitle": "Neue Szene",
  "scenes.editTitle": "Szene bearbeiten",
  "scenes.dialogDesc": "Wer ist hier anwesend? Ist die Szene aktiv, antworten nur diese NPCs.",
  "scenes.nameLabel": "Name",
  "scenes.namePlaceholder": "Das Gähnende Portal",
  "scenes.noteLabel": "Notiz",
  "scenes.notePlaceholder": "Verrauchte Schankstube, ein Brunnen mitten im Raum.",
  "scenes.noteHint": "Die NPCs in dieser Szene kennen sie. Schreib nur, was sie sagen dürfen.",
  "scenes.noteCount": "{n} / {max}",
  "scenes.noteTooLong": "Die Notiz darf höchstens {max} Zeichen lang sein.",
  "scenes.npcsLabel": "Anwesende NPCs",
  "scenes.npcsHint": "Lass alle leer für einen leeren Raum.",
  "scenes.tooManyNpcs": "Eine Szene fasst höchstens {max} NPCs.",
  "scenes.create": "Szene anlegen",
  "scenes.save": "Speichern",
  "scenes.saveErrorTitle": "Die Szene konnte nicht gespeichert werden",
  "scenes.errNameRequired": "Gib der Szene einen Namen.",
  "scenes.errNameTaken": "Es gibt schon eine Szene namens {name}.",
  "scenes.errNameReserved": "Eine Szene kann nicht „none“ heißen: Mit diesem Wort beendest du die Szene.",
  "scenes.errInvalid": "Etwas an der Szene wurde abgelehnt: {message}",
  "scenes.rosterLoading": "Besetzung wird geladen…",
  "scenes.rosterErrorTitle": "Die Besetzung konnte nicht geladen werden",
  "scenes.rosterErrorDesc": "Ohne sie kann die Aufstellung der Szene nicht gespeichert werden. Versuch es noch einmal.",
};
