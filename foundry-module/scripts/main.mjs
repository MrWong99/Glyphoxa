import { DEFAULT_DEBOUNCE_MS, MODULE_ID, PUSH_MODES, SETTINGS } from "./constants.mjs";
import { PartyMarkerSyncController } from "./party-marker.mjs";
import { registerSelectivePushHooks, sendSelectedDocument } from "./push.mjs";
import { createConfiguredClient, openConnectionDialog, registerModuleSettings } from "./settings.mjs";

let partyMarkerController = null;

function isGM() {
  return Boolean(globalThis.game?.user?.isGM);
}

/**
 * In multi-GM worlds, only the designated activeGM sends automatic Party Marker
 * sync events so two logged-in GMs do not send duplicate PUT requests.
 */
function isResponsibleGM() {
  if (!isGM()) return false;
  const activeGM = globalThis.game?.users?.activeGM;
  if (activeGM && activeGM.id !== globalThis.game.user.id) {
    return false;
  }
  return true;
}

function localize(key, data) {
  if (!globalThis.game?.i18n) return key;
  return data ? globalThis.game.i18n.format(key, data) : globalThis.game.i18n.localize(key);
}

function getPushDeps() {
  return {
    isGM,
    getClient: createConfiguredClient,
    getPushMode: () => {
      const val = String(globalThis.game?.settings?.get(MODULE_ID, SETTINGS.PUSH_MODE) ?? PUSH_MODES.PROPOSAL);
      return val === PUSH_MODES.NODE ? PUSH_MODES.NODE : PUSH_MODES.PROPOSAL;
    },
    notify: {
      info: (msg) => globalThis.ui?.notifications?.info(msg),
      warn: (msg) => globalThis.ui?.notifications?.warn(msg),
      error: (msg) => globalThis.ui?.notifications?.error(msg),
    },
    localize,
  };
}

function initPartyMarkerController() {
  partyMarkerController = new PartyMarkerSyncController({
    getClient: createConfiguredClient,
    isEnabled: () => Boolean(globalThis.game?.settings?.get(MODULE_ID, SETTINGS.PARTY_MARKER_SYNC)),
    isResponsibleGM,
    getPartyTokenConfig: () => ({
      partyTokenActorId: String(globalThis.game?.settings?.get(MODULE_ID, SETTINGS.PARTY_TOKEN_ACTOR_ID) ?? ""),
      partyTokenName: String(globalThis.game?.settings?.get(MODULE_ID, SETTINGS.PARTY_TOKEN_NAME) ?? ""),
    }),
    getDebounceMs: () => Number(globalThis.game?.settings?.get(MODULE_ID, SETTINGS.DEBOUNCE_MS) ?? DEFAULT_DEBOUNCE_MS),
    onSynced: (resp, scene) => {
      console.debug(`${MODULE_ID} | Party Marker synced`, {
        scene: scene?.name,
        map: resp?.map_name || resp?.map_id,
        x: resp?.x,
        y: resp?.y,
      });
    },
    onQuietNotice: (code, scene) => {
      if (code === "no_active_session") {
        console.debug(`${MODULE_ID} | Party Marker skipped: no live Voice Session`);
      } else if (code === "map_not_found") {
        console.debug(`${MODULE_ID} | Party Marker skipped: scene "${scene?.name ?? ""}" not mapped in Glyphoxa`);
      }
    },
    onError: (err) => {
      globalThis.ui?.notifications?.warn(
        localize("GLYPHOXA.Notifications.PartyMarkerFailed", { message: err.message }),
      );
    },
  });
}

Hooks.once("init", () => {
  registerModuleSettings(() => {
    partyMarkerController?.reset();
  });

  initPartyMarkerController();

  // Register selective, GM-only "Send to Glyphoxa" controls on individual
  // Journal Entries and Actors. Strictly no automatic document hooks and no
  // bulk world sync (Foundry VTT AI Content Policy).
  registerSelectivePushHooks({
    hooks: Hooks,
    isGM,
    getJournalById: (id) => globalThis.game?.journal?.get(id) ?? null,
    getActorById: (id) => globalThis.game?.actors?.get(id) ?? null,
    localize,
    onSend: (doc, kind) => sendSelectedDocument(doc, kind, getPushDeps()),
  });
});

Hooks.once("ready", () => {
  const mod = globalThis.game?.modules?.get(MODULE_ID);
  if (mod) {
    mod.api = Object.freeze({
      openConnectionDialog: () => openConnectionDialog(() => partyMarkerController?.reset()),
      syncActiveSceneNow: async () => {
        const scene = globalThis.canvas?.scene ?? globalThis.game?.scenes?.active ?? null;
        return partyMarkerController?.syncNow(scene) ?? null;
      },
      sendDocument: (doc) => {
        const kind = doc?.documentName === "Actor" ? "actor" : "journal";
        return sendSelectedDocument(doc, kind, getPushDeps());
      },
    });
  }

  if (isResponsibleGM() && globalThis.canvas?.scene) {
    partyMarkerController?.handleSceneActive(globalThis.canvas.scene, { immediate: true });
  }
});

Hooks.on("canvasReady", (canvasObj) => {
  const scene = canvasObj?.scene ?? globalThis.canvas?.scene;
  if (scene?.active) {
    partyMarkerController?.handleSceneActive(scene, { immediate: true });
  }
});

Hooks.on("updateScene", (scene, change) => {
  if (change?.active === true) {
    partyMarkerController?.handleSceneActive(scene, { immediate: true });
  }
});

Hooks.on("updateToken", (tokenDoc, change) => {
  partyMarkerController?.handleTokenUpdate(tokenDoc, change);
});
