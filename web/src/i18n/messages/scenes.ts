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

  // ── Scene cards ──────────────────────────────────────────────────────────
  "scenes.npcsInAria": "NPCs in {name}",
} as const;

export const de: Record<keyof typeof en, string> = {
  "scenes.tab": "Szenen",
  "scenes.lede": "Bereite die Orte deines Abenteuers vor und wer jeweils anwesend ist.",

  "scenes.npcsInAria": "NPCs in {name}",
};
