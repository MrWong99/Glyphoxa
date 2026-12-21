import { DEFAULT_DEBOUNCE_MS, EXTERNAL_SOURCE, MIN_DEBOUNCE_MS } from "./constants.mjs";
import { findPartyTokenOnScene, isPartyToken, normalizeTokenPosition, sceneExternalId } from "./coordinates.mjs";

/**
 * Debounced, opt-in, GM-only controller that keeps Glyphoxa's live Voice
 * Session Party Marker in sync with the active Foundry Scene and designated
 * Party Token (#730).
 *
 * Design notes:
 * - Only runs when `isEnabled()` AND `isResponsibleGM()` both return true.
 * - Coalesces rapid token drags / arrow-key nudges with a configurable debounce
 *   (default 750 ms, minimum 250 ms) to stay well within ADR-0069 rate limits.
 * - Deduplicates identical consecutive payloads so no-op updates send nothing.
 * - Handles `409 no_active_session` and `404 map_not_found` quietly (logged via
 *   `onQuietNotice` instead of spamming error toasts on every drag).
 */
export class PartyMarkerSyncController {
  /**
   * @param {{
   *   getClient: () => import("./client.mjs").GlyphoxaBridgeClient | null,
   *   isEnabled: () => boolean,
   *   isResponsibleGM: () => boolean,
   *   getPartyTokenConfig: () => { partyTokenActorId: string, partyTokenName: string },
   *   getDebounceMs?: () => number,
   *   onSynced?: (resp: any, scene: any) => void,
   *   onQuietNotice?: (code: string, scene: any) => void,
   *   onError?: (err: Error, scene: any) => void,
   *   setTimeoutFn?: typeof setTimeout,
   *   clearTimeoutFn?: typeof clearTimeout
   * }} deps
   */
  constructor(deps) {
    this.deps = deps;
    this.timer = null;
    this.pending = null;
    this.lastSentKey = "";
  }

  /**
   * Cancels any scheduled debounced sync.
   */
  cancel() {
    if (this.timer !== null) {
      (this.deps.clearTimeoutFn ?? globalThis.clearTimeout)(this.timer);
      this.timer = null;
    }
    this.pending = null;
  }

  /**
   * Resets deduplication state (e.g. after re-pairing or toggling sync back on).
   */
  reset() {
    this.cancel();
    this.lastSentKey = "";
  }

  /**
   * Called when the active Scene becomes ready or switches.
   *
   * @param {any} scene
   * @param {{ immediate?: boolean, activeLevelId?: string }} [opts]
   */
  handleSceneActive(scene, { immediate = false, activeLevelId = "" } = {}) {
    if (!scene || !this.deps.isEnabled() || !this.deps.isResponsibleGM()) {
      return;
    }
    const tokenCfg = this.deps.getPartyTokenConfig();
    const partyToken = findPartyTokenOnScene(scene, tokenCfg);
    this.#schedule(scene, partyToken, { immediate, activeLevelId });
  }

  /**
   * Called from Foundry's `updateToken` hook. Ignores non-movement updates and
   * tokens that are not the designated Party Token.
   *
   * @param {any} tokenDoc
   * @param {Record<string, unknown>} change
   * @param {{ activeLevelId?: string }} [opts]
   */
  handleTokenUpdate(tokenDoc, change, { activeLevelId = "" } = {}) {
    if (!this.deps.isEnabled() || !this.deps.isResponsibleGM()) {
      return;
    }
    if (!change || (change.x === undefined && change.y === undefined)) {
      return;
    }
    const scene = tokenDoc?.parent;
    if (!scene?.active) {
      return;
    }
    const tokenCfg = this.deps.getPartyTokenConfig();
    if (!isPartyToken(tokenDoc, tokenCfg)) {
      return;
    }
    this.#schedule(scene, tokenDoc, { immediate: false, activeLevelId });
  }

  /**
   * Explicitly syncs the given Scene right now (e.g. from a GM macro or button),
   * bypassing the opt-in toggle and deduplication cache.
   *
   * @param {any} scene
   * @param {{ activeLevelId?: string }} [opts]
   */
  async syncNow(scene, { activeLevelId = "" } = {}) {
    if (!scene || !this.deps.isResponsibleGM()) {
      return null;
    }
    this.cancel();
    const tokenCfg = this.deps.getPartyTokenConfig();
    const partyToken = findPartyTokenOnScene(scene, tokenCfg);
    const payload = buildPartyMarkerPayload(scene, partyToken, activeLevelId);
    if (!payload) return null;
    return this.#send(payload, scene, { force: true });
  }

  #schedule(scene, tokenDoc, { immediate, activeLevelId }) {
    const payload = buildPartyMarkerPayload(scene, tokenDoc, activeLevelId);
    if (!payload) {
      return;
    }
    this.cancel();
    if (immediate) {
      void this.#send(payload, scene, { force: false });
      return;
    }
    const rawDelay = Number(this.deps.getDebounceMs?.() ?? DEFAULT_DEBOUNCE_MS);
    const delay = Number.isFinite(rawDelay) ? Math.max(MIN_DEBOUNCE_MS, rawDelay) : DEFAULT_DEBOUNCE_MS;
    this.pending = { payload, scene };
    this.timer = (this.deps.setTimeoutFn ?? globalThis.setTimeout)(() => {
      const next = this.pending;
      this.timer = null;
      this.pending = null;
      if (next) {
        void this.#send(next.payload, next.scene, { force: false });
      }
    }, delay);
  }

  async #send(payload, scene, { force }) {
    const client = this.deps.getClient();
    if (!client) {
      return null;
    }
    const dedupeKey = JSON.stringify(payload);
    if (!force && dedupeKey === this.lastSentKey) {
      return null;
    }
    try {
      const resp = await client.setPartyMarker(payload);
      this.lastSentKey = dedupeKey;
      this.deps.onSynced?.(resp, scene);
      return resp;
    } catch (err) {
      const code = err?.code ?? "";
      if (code === "no_active_session" || code === "map_not_found") {
        this.deps.onQuietNotice?.(code, scene);
        return null;
      }
      this.deps.onError?.(err instanceof Error ? err : new Error(String(err)), scene);
      return null;
    }
  }
}

/**
 * Builds the `setPartyMarker` payload for a Foundry Scene and optional Party
 * Token.
 *
 * @param {any} scene
 * @param {any | null} tokenDoc
 * @param {string} [activeLevelId]
 */
export function buildPartyMarkerPayload(scene, tokenDoc, activeLevelId = "") {
  const externalId = sceneExternalId(scene, activeLevelId);
  if (!externalId) {
    return null;
  }
  /** @type {{ externalSource: string, externalId: string, x?: number, y?: number }} */
  const payload = {
    externalSource: EXTERNAL_SOURCE,
    externalId,
  };
  if (tokenDoc) {
    const pos = normalizeTokenPosition(scene, tokenDoc);
    if (pos) {
      payload.x = pos.x;
      payload.y = pos.y;
    }
  }
  return payload;
}
