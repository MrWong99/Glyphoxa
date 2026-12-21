import { DEFAULT_GRID_SIZE, MODULE_ID } from "./constants.mjs";

/**
 * Extracts numeric grid size from a Foundry v13 or v14 Scene object.
 *
 * @param {any} scene
 * @returns {number}
 */
export function sceneGridSize(scene) {
  const raw = typeof scene?.grid === "number" ? scene.grid : scene?.grid?.size;
  return typeof raw === "number" && Number.isFinite(raw) && raw > 0 ? raw : DEFAULT_GRID_SIZE;
}

/**
 * Computes the Foundry scene rectangle origin and size using the exact
 * arithmetic of Glyphoxa's Foundry map importer (`internal/foundry/maps.go`):
 *
 *   inv     = 1 / gridSize
 *   originX = Math.ceil((padding * width) * inv) * gridSize - offsetX
 *   originY = Math.ceil((padding * height) * inv) * gridSize - offsetY
 *
 * Falls back cleanly when optional background/padding fields are omitted.
 *
 * @param {any} scene
 * @returns {{ originX: number, originY: number, width: number, height: number, gridSize: number } | null}
 */
export function sceneRect(scene) {
  const width = Number(scene?.width);
  const height = Number(scene?.height);
  if (!Number.isFinite(width) || !Number.isFinite(height) || width <= 0 || height <= 0) {
    return null;
  }
  const gridSize = sceneGridSize(scene);
  const padding = Number.isFinite(Number(scene?.padding)) ? Math.max(0, Number(scene.padding)) : 0;
  const offsetX = Number.isFinite(Number(scene?.background?.offsetX)) ? Number(scene.background.offsetX) : 0;
  const offsetY = Number.isFinite(Number(scene?.background?.offsetY)) ? Number(scene.background.offsetY) : 0;

  const inv = 1 / gridSize;
  const originX = Math.ceil(padding * width * inv) * gridSize - offsetX;
  const originY = Math.ceil(padding * height * inv) * gridSize - offsetY;
  return { originX, originY, width, height, gridSize };
}

/**
 * Normalizes a Foundry Token's center position onto `[0, 1] x [0, 1]` relative
 * to its Scene rectangle, matching Glyphoxa's map pin coordinates.
 *
 * Returns `null` when the scene or token coordinates are invalid/non-finite.
 * Finite coordinates slightly outside the scene rectangle (e.g., dragged into
 * canvas padding) are clamped to `[0, 1]` so the Party Marker stays pinned to
 * the map edge rather than failing server validation.
 *
 * @param {any} scene
 * @param {{ x?: number, y?: number, width?: number, height?: number }} token
 * @returns {{ x: number, y: number } | null}
 */
export function normalizeTokenPosition(scene, token) {
  const rect = sceneRect(scene);
  if (!rect || !token) {
    return null;
  }
  const tx = Number(token.x);
  const ty = Number(token.y);
  if (!Number.isFinite(tx) || !Number.isFinite(ty)) {
    return null;
  }
  const tw = Number.isFinite(Number(token.width)) && Number(token.width) > 0 ? Number(token.width) : 1;
  const th = Number.isFinite(Number(token.height)) && Number(token.height) > 0 ? Number(token.height) : 1;

  // Token (x, y) in Foundry is its top-left corner in canvas pixels.
  const centerX = tx + (tw * rect.gridSize) / 2;
  const centerY = ty + (th * rect.gridSize) / 2;

  const rawX = (centerX - rect.originX) / rect.width;
  const rawY = (centerY - rect.originY) / rect.height;
  if (!Number.isFinite(rawX) || !Number.isFinite(rawY)) {
    return null;
  }

  const x = clampUnit(rawX);
  const y = clampUnit(rawY);
  return { x, y };
}

function clampUnit(v) {
  if (v <= 0) return 0;
  if (v >= 1) return 1;
  // Round to 6 decimal places to keep payloads compact and deterministic.
  const rounded = Math.round(v * 1e6) / 1e6;
  return rounded === 0 ? 0 : rounded;
}

/**
 * Resolves the Glyphoxa `external_id` for a Foundry v13 or v14 Scene.
 *
 * Matches `internal/foundry/maps.go`:
 * - Single-level or primary level (index 0): `<scene._id>`
 * - Foundry v14 secondary level (level index > 0): `<scene._id>:<level._id>`
 *
 * @param {any} scene
 * @param {string} [activeLevelId]
 * @returns {string}
 */
export function sceneExternalId(scene, activeLevelId = "") {
  const id = String(scene?.id ?? scene?._id ?? "").trim();
  if (!id) return "";

  const levelId = String(activeLevelId || scene?.activeLevel?.id || "").trim();
  if (!levelId) {
    return id;
  }

  const levels = toArray(scene?.levels);
  if (levels.length <= 1) {
    return id;
  }
  const primaryId = String(levels[0]?.id ?? levels[0]?._id ?? "").trim();
  if (!primaryId || levelId === primaryId) {
    return id;
  }
  return `${id}:${levelId}`;
}

/**
 * Checks whether a Foundry Token represents the designated Party Token.
 *
 * Matching order:
 * 1. Explicit module flag `flags["glyphoxa-bridge"].isPartyToken === true`
 * 2. Configured Actor ID (`partyTokenActorId`) matching `token.actorId`
 * 3. Configured Token/Actor name (`partyTokenName`, case-insensitive exact match)
 *
 * @param {any} token
 * @param {{ partyTokenActorId?: string, partyTokenName?: string }} config
 * @returns {boolean}
 */
export function isPartyToken(token, { partyTokenActorId = "", partyTokenName = "" } = {}) {
  if (!token) return false;
  if (token.flags?.[MODULE_ID]?.isPartyToken === true) {
    return true;
  }
  const wantedActorId = String(partyTokenActorId ?? "").trim();
  if (wantedActorId) {
    const tokenActorId = String(token.actorId ?? token.actor?.id ?? "").trim();
    return tokenActorId !== "" && tokenActorId === wantedActorId;
  }
  const wantedName = String(partyTokenName ?? "").trim().toLowerCase();
  if (!wantedName) {
    return false;
  }
  const tokenName = String(token.name ?? "").trim().toLowerCase();
  const actorName = String(token.actor?.name ?? "").trim().toLowerCase();
  return tokenName === wantedName || actorName === wantedName;
}

/**
 * Finds the designated Party Token on a Scene, or returns null when absent.
 *
 * @param {any} scene
 * @param {{ partyTokenActorId?: string, partyTokenName?: string }} config
 * @returns {any | null}
 */
export function findPartyTokenOnScene(scene, config) {
  const tokens = toArray(scene?.tokens);
  for (const tok of tokens) {
    if (isPartyToken(tok, config)) {
      return tok;
    }
  }
  return null;
}

/**
 * Converts a Foundry Collection, Map, Set, or Array to a plain array.
 *
 * @param {any} collection
 * @returns {any[]}
 */
export function toArray(collection) {
  if (!collection) return [];
  if (Array.isArray(collection)) return collection;
  if (typeof collection.contents !== "undefined" && Array.isArray(collection.contents)) {
    return collection.contents;
  }
  if (typeof collection.values === "function") {
    return Array.from(collection.values());
  }
  return [];
}
