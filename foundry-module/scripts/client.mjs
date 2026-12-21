import { EXTERNAL_SOURCE } from "./constants.mjs";

/**
 * Error returned when a Glyphoxa Bridge API request fails.
 */
export class BridgeError extends Error {
  /**
   * @param {string} message
   * @param {{ status?: number, code?: string, retryAfterSeconds?: number }} [opts]
   */
  constructor(message, { status = 0, code = "request_failed", retryAfterSeconds = 0 } = {}) {
    super(message);
    this.name = "BridgeError";
    this.status = status;
    this.code = code;
    this.retryAfterSeconds = retryAfterSeconds;
  }
}

/**
 * Normalizes and validates a Glyphoxa base URL. Only http: and https: URLs are
 * accepted; trailing slashes are stripped.
 *
 * @param {string} rawUrl
 * @returns {string}
 */
export function normalizeBaseUrl(rawUrl) {
  const trimmed = String(rawUrl ?? "").trim();
  if (!trimmed) {
    throw new BridgeError("Glyphoxa base URL is required", { code: "invalid_base_url" });
  }
  let parsed;
  try {
    parsed = new URL(trimmed);
  } catch {
    throw new BridgeError("Glyphoxa base URL is not a valid URL", { code: "invalid_base_url" });
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new BridgeError("Glyphoxa base URL must use http:// or https://", { code: "invalid_base_url" });
  }
  // Drop query/hash fragments and trailing slashes from the base path.
  const pathname = parsed.pathname.replace(/\/+$/, "");
  return `${parsed.origin}${pathname}`;
}

/**
 * Validates that a bearer token carries the Glyphoxa machine token prefix.
 *
 * @param {string} token
 * @returns {string}
 */
export function validateBearerToken(token) {
  const trimmed = String(token ?? "").trim();
  if (!trimmed.startsWith("glx_") || trimmed.length <= 12) {
    throw new BridgeError("A valid Glyphoxa bearer token (glx_...) is required", {
      code: "missing_token",
    });
  }
  return trimmed;
}

/**
 * Pure HTTP client for the Glyphoxa VTT Live Bridge (/api/bridge/v1/*, ADR-0016
 * amendment, #729).
 *
 * Security invariants:
 * - Always uses `credentials: "omit"` so Foundry cookies are never sent and
 *   requests align with Glyphoxa's strict cookie-free CORS posture.
 * - Sends ONLY known JSON fields matching the backend's DisallowUnknownFields
 *   request decoders.
 */
export class GlyphoxaBridgeClient {
  /**
   * @param {{ baseUrl: string, token?: string, fetchImpl?: typeof fetch }} opts
   */
  constructor({ baseUrl, token = "", fetchImpl = globalThis.fetch } = {}) {
    this.baseUrl = normalizeBaseUrl(baseUrl);
    this.token = String(token ?? "").trim();
    this.fetchImpl = fetchImpl;
  }

  /**
   * Exchanges a short-lived pairing code (XXXX-XXXX-XXXX) for a campaign-scoped
   * `glx_` machine bearer token via POST /api/bridge/v1/pair.
   *
   * @param {string} code
   * @returns {Promise<{
   *   token: string,
   *   token_id: string,
   *   campaign_id: string,
   *   name: string,
   *   visibility: string,
   *   scopes: string[],
   *   expires_at?: string
   * }>}
   */
  async pair(code) {
    const cleanCode = String(code ?? "").trim();
    if (!cleanCode) {
      throw new BridgeError("Pairing code is required", { code: "invalid_request" });
    }
    return this.#request("POST", "/api/bridge/v1/pair", {
      auth: false,
      body: { code: cleanCode },
    });
  }

  /**
   * Verifies the stored bearer token and returns campaign/scope metadata via
   * GET /api/bridge/v1/status.
   *
   * @returns {Promise<{
   *   token_id: string,
   *   campaign_id: string,
   *   campaign_name: string,
   *   name: string,
   *   visibility: string,
   *   scopes: string[],
   *   expires_at?: string
   * }>}
   */
  async getStatus() {
    return this.#request("GET", "/api/bridge/v1/status", { auth: true });
  }

  /**
   * Updates (or clears) the Party Marker on the campaign's live Voice Session
   * via PUT /api/bridge/v1/party-marker.
   *
   * @param {{
   *   externalId?: string,
   *   externalSource?: string,
   *   mapId?: string,
   *   pinId?: string,
   *   pinExternalId?: string,
   *   x?: number,
   *   y?: number,
   *   clear?: boolean
   * }} params
   */
  async setPartyMarker(params = {}) {
    /** @type {Record<string, unknown>} */
    const payload = {};
    if (params.clear) {
      payload.clear = true;
    } else {
      if (params.mapId) {
        payload.map_id = String(params.mapId).trim();
      } else if (params.externalId) {
        payload.external_source = String(params.externalSource || EXTERNAL_SOURCE).trim();
        payload.external_id = String(params.externalId).trim();
      } else {
        throw new BridgeError("Either externalId, mapId, or clear=true is required", {
          code: "missing_map",
        });
      }
      if (params.pinId) {
        payload.pin_id = String(params.pinId).trim();
      } else if (params.pinExternalId) {
        payload.pin_external_id = String(params.pinExternalId).trim();
      }
      if (params.x !== undefined || params.y !== undefined) {
        if (
          typeof params.x !== "number" ||
          typeof params.y !== "number" ||
          !Number.isFinite(params.x) ||
          !Number.isFinite(params.y) ||
          params.x < 0 ||
          params.x > 1 ||
          params.y < 0 ||
          params.y > 1
        ) {
          throw new BridgeError("Coordinates x and y must both be finite numbers between 0 and 1", {
            code: "invalid_coordinates",
          });
        }
        payload.x = params.x === 0 ? 0 : params.x;
        payload.y = params.y === 0 ? 0 : params.y;
      }
    }

    return this.#request("PUT", "/api/bridge/v1/party-marker", {
      auth: true,
      body: payload,
    });
  }

  /**
   * Pushes one GM-selected Journal Entry or Actor to Glyphoxa via
   * POST /api/bridge/v1/documents.
   *
   * @param {{
   *   source?: string,
   *   kind: "journal" | "actor",
   *   external_id: string,
   *   name: string,
   *   node_type?: string,
   *   actor_type?: string,
   *   body?: string,
   *   body_html?: string,
   *   gm_private?: boolean,
   *   mode?: "proposal" | "node"
   * }} doc
   */
  async pushDocument(doc) {
    /** @type {Record<string, unknown>} */
    const payload = {
      source: doc.source || EXTERNAL_SOURCE,
      kind: doc.kind,
      external_id: doc.external_id,
      name: doc.name,
      gm_private: Boolean(doc.gm_private),
      mode: doc.mode || "proposal",
    };
    if (doc.node_type) payload.node_type = doc.node_type;
    if (doc.actor_type) payload.actor_type = doc.actor_type;
    if (doc.body) payload.body = doc.body;
    if (doc.body_html) payload.body_html = doc.body_html;

    return this.#request("POST", "/api/bridge/v1/documents", {
      auth: true,
      body: payload,
    });
  }

  /**
   * @param {string} method
   * @param {string} path
   * @param {{ auth: boolean, body?: Record<string, unknown> }} opts
   */
  async #request(method, path, { auth, body }) {
    if (typeof this.fetchImpl !== "function") {
      throw new BridgeError("fetch API is not available in this environment", { code: "no_fetch" });
    }
    /** @type {Record<string, string>} */
    const headers = {
      Accept: "application/json",
    };
    if (auth) {
      headers.Authorization = `Bearer ${validateBearerToken(this.token)}`;
    }
    /** @type {RequestInit} */
    const init = {
      method,
      headers,
      credentials: "omit",
      mode: "cors",
    };
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }

    let resp;
    try {
      resp = await this.fetchImpl(`${this.baseUrl}${path}`, init);
    } catch (err) {
      throw new BridgeError(
        `Network error reaching Glyphoxa: ${err instanceof Error ? err.message : String(err)}`,
        { code: "network_error" },
      );
    }

    let data = null;
    try {
      const text = await resp.text();
      if (text) {
        data = JSON.parse(text);
      }
    } catch {
      data = null;
    }

    if (!resp.ok) {
      const retryHeader = resp.headers?.get?.("Retry-After");
      const retryAfterSeconds = retryHeader ? Math.max(0, Number.parseInt(retryHeader, 10) || 0) : 0;
      const code = typeof data?.error === "string" ? data.error : `http_${resp.status}`;
      const message =
        typeof data?.message === "string" && data.message
          ? data.message
          : `Glyphoxa returned HTTP ${resp.status}`;
      throw new BridgeError(message, {
        status: resp.status,
        code,
        retryAfterSeconds,
      });
    }

    return data;
  }
}
