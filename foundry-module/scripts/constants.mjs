export const MODULE_ID = "glyphoxa-bridge";

export const EXTERNAL_SOURCE = "foundry";

export const SETTINGS = Object.freeze({
  BASE_URL: "baseUrl",
  // Stored in scope "user" (never "world") so Foundry never syncs the GM's
  // bearer secret to non-GM player clients.
  BEARER_TOKEN: "bearerToken",
  PARTY_MARKER_SYNC: "partyMarkerSync",
  PARTY_TOKEN_NAME: "partyTokenName",
  PARTY_TOKEN_ACTOR_ID: "partyTokenActorId",
  PUSH_MODE: "pushMode",
  DEBOUNCE_MS: "debounceMs",
});

export const PUSH_MODES = Object.freeze({
  PROPOSAL: "proposal",
  NODE: "node",
});

export const DEFAULT_GRID_SIZE = 100;
export const DEFAULT_DEBOUNCE_MS = 750;
export const MIN_DEBOUNCE_MS = 250;
export const MAX_DOC_NAME_RUNES = 200;

// Foundry VTT document ownership levels (CONST.DOCUMENT_OWNERSHIP_LEVELS).
export const OWNERSHIP = Object.freeze({
  INHERIT: -1,
  NONE: 0,
  LIMITED: 1,
  OBSERVER: 2,
  OWNER: 3,
});
