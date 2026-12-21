import { PUSH_MODES } from "./constants.mjs";
import { mapActorToDocument, mapJournalEntryToDocument } from "./mapper.mjs";

/**
 * Sends ONE explicitly GM-selected Foundry JournalEntry or Actor to Glyphoxa
 * via POST /api/bridge/v1/documents.
 *
 * Strictly complies with Foundry VTT's AI Content Policy: never called
 * automatically on document hooks and never iterates over world collections.
 *
 * @param {any} doc
 * @param {"journal" | "actor"} kind
 * @param {{
 *   isGM: () => boolean,
 *   getClient: () => import("./client.mjs").GlyphoxaBridgeClient | null,
 *   getPushMode: () => "proposal" | "node",
 *   notify: { info: (msg: string) => void, warn: (msg: string) => void, error: (msg: string) => void },
 *   localize: (key: string, data?: Record<string, string>) => string
 * }} deps
 */
export async function sendSelectedDocument(doc, kind, deps) {
  if (!deps.isGM()) {
    deps.notify.warn(deps.localize("GLYPHOXA.Notifications.GMOnly"));
    return null;
  }
  if (!doc || (kind !== "journal" && kind !== "actor")) {
    return null;
  }
  const client = deps.getClient();
  if (!client) {
    deps.notify.warn(deps.localize("GLYPHOXA.Notifications.NotConfigured"));
    return null;
  }

  const mode = deps.getPushMode() === PUSH_MODES.NODE ? PUSH_MODES.NODE : PUSH_MODES.PROPOSAL;
  const payload =
    kind === "journal"
      ? mapJournalEntryToDocument(doc, { mode })
      : mapActorToDocument(doc, { mode });

  if (!payload.body && !payload.body_html) {
    deps.notify.warn(deps.localize("GLYPHOXA.Notifications.EmptyDocument", { name: payload.name }));
    return null;
  }

  try {
    const resp = await client.pushDocument(payload);
    switch (resp?.status) {
      case "created":
        deps.notify.info(deps.localize("GLYPHOXA.Notifications.SentNodeCreated", { name: payload.name }));
        break;
      case "updated":
        deps.notify.info(deps.localize("GLYPHOXA.Notifications.SentNodeUpdated", { name: payload.name }));
        break;
      default:
        deps.notify.info(deps.localize("GLYPHOXA.Notifications.SentProposal", { name: payload.name }));
        break;
    }
    return resp;
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err);
    deps.notify.error(deps.localize("GLYPHOXA.Notifications.SendFailed", { name: payload.name, message }));
    return null;
  }
}

/**
 * Resolves the Foundry document ID from a sidebar context menu target element
 * across both Foundry v13 (jQuery or HTMLElement) and v14 (HTMLElement).
 *
 * @param {any} target
 * @returns {string}
 */
export function extractContextEntryId(target) {
  const el = target?.[0] && typeof target[0] === "object" ? target[0] : target;
  if (!el) return "";
  const id =
    el.dataset?.entryId ??
    el.dataset?.documentId ??
    el.closest?.("[data-entry-id], [data-document-id]")?.dataset?.entryId ??
    el.closest?.("[data-entry-id], [data-document-id]")?.dataset?.documentId ??
    "";
  return String(id).trim();
}

/**
 * Registers selective, GM-only "Send to Glyphoxa" UI controls on individual
 * Journal Entries and Actors (header controls for Foundry v13/v14 ApplicationV2
 * + v13 legacy sheet fallback, plus sidebar context menu entries).
 *
 * Deliberately registers NO world-level bulk export or auto-collection hooks.
 *
 * @param {{
 *   hooks: { on: (name: string, fn: Function) => void },
 *   isGM: () => boolean,
 *   getJournalById: (id: string) => any,
 *   getActorById: (id: string) => any,
 *   localize: (key: string, data?: Record<string, string>) => string,
 *   onSend: (doc: any, kind: "journal" | "actor") => Promise<unknown>
 * }} deps
 */
export function registerSelectivePushHooks(deps) {
  const { hooks, isGM, getJournalById, getActorById, localize, onSend } = deps;

  // Foundry v13 & v14 ApplicationV2 sheet header controls.
  hooks.on("getHeaderControlsApplicationV2", (app, controls) => {
    if (!isGM() || !Array.isArray(controls)) return;
    const doc = app?.document;
    const docName = doc?.documentName;
    if (docName !== "JournalEntry" && docName !== "Actor") return;
    const kind = docName === "JournalEntry" ? "journal" : "actor";
    if (controls.some((c) => c?.action === "glyphoxa-send")) return;
    controls.push({
      action: "glyphoxa-send",
      icon: "fa-solid fa-paper-plane",
      label: localize("GLYPHOXA.Actions.SendToGlyphoxa"),
      visible: () => isGM(),
      onClick: () => void onSend(doc, kind),
    });
  });

  // Foundry v13 legacy AppV1 sheet header fallback (ignored on v14 AppV2 sheets).
  for (const [hookName, kind] of [
    ["getJournalEntrySheetHeaderButtons", "journal"],
    ["getActorSheetHeaderButtons", "actor"],
  ]) {
    hooks.on(hookName, (sheet, buttons) => {
      if (!isGM() || !Array.isArray(buttons)) return;
      const doc = sheet?.object ?? sheet?.document;
      if (!doc) return;
      if (buttons.some((b) => b?.class === "glyphoxa-send")) return;
      buttons.unshift({
        class: "glyphoxa-send",
        icon: "fa-solid fa-paper-plane",
        label: localize("GLYPHOXA.Actions.SendToGlyphoxa"),
        onclick: () => void onSend(doc, /** @type {"journal" | "actor"} */ (kind)),
      });
    });
  }

  // Sidebar directory context menus (v13 & v14 hook names).
  const addDirectoryOption = (options, kind, getById) => {
    if (!Array.isArray(options)) return;
    const label = localize("GLYPHOXA.Actions.SendToGlyphoxa");
    if (options.some((o) => o?.name === label)) return;
    options.push({
      name: label,
      icon: '<i class="fa-solid fa-paper-plane"></i>',
      condition: () => isGM(),
      callback: (target) => {
        const id = extractContextEntryId(target);
        if (!id) return;
        const doc = getById(id);
        if (doc) {
          void onSend(doc, kind);
        }
      },
    });
  };

  for (const hookName of ["getJournalEntryContextOptions", "getJournalDirectoryEntryContext"]) {
    hooks.on(hookName, (_appOrHtml, options) => addDirectoryOption(options, "journal", getJournalById));
  }
  for (const hookName of ["getActorContextOptions", "getActorDirectoryEntryContext"]) {
    hooks.on(hookName, (_appOrHtml, options) => addDirectoryOption(options, "actor", getActorById));
  }
}
