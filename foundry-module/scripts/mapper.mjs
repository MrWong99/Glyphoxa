import { EXTERNAL_SOURCE, MAX_DOC_NAME_RUNES, OWNERSHIP, PUSH_MODES } from "./constants.mjs";
import { toArray } from "./coordinates.mjs";

/**
 * Escapes HTML special characters for safe embedding inside generated markup.
 *
 * @param {string} value
 * @returns {string}
 */
export function escapeHtml(value) {
  return String(value ?? "")
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

/**
 * Truncates a string to at most `maxRunes` Unicode code points.
 *
 * @param {string} value
 * @param {number} maxRunes
 * @returns {string}
 */
export function truncateRunes(value, maxRunes) {
  const str = String(value ?? "").trim();
  if (!str || maxRunes <= 0) return "";
  const chars = Array.from(str);
  if (chars.length <= maxRunes) return str;
  return chars.slice(0, maxRunes).join("").trim();
}

/**
 * Determines whether a Foundry document is GM-private from its ownership map,
 * matching Glyphoxa's fail-closed Foundry import rule (`internal/foundry/fvtt/ownership.go`):
 * only documents whose default ownership is OBSERVER (2) or higher are
 * player-visible; missing ownership or NONE/LIMITED defaults to GM-private.
 *
 * @param {any} ownership
 * @param {number} [inheritedLevel]
 * @returns {boolean}
 */
export function isOwnershipGMPrivate(ownership, inheritedLevel = OWNERSHIP.NONE) {
  if (!ownership || typeof ownership !== "object") {
    return inheritedLevel < OWNERSHIP.OBSERVER;
  }
  const rawDefault = ownership.default;
  let effective = typeof rawDefault === "number" ? rawDefault : inheritedLevel;
  if (effective === OWNERSHIP.INHERIT) {
    effective = inheritedLevel;
  }
  return effective < OWNERSHIP.OBSERVER;
}

/**
 * Maps a single Foundry VTT JournalEntry into a `/api/bridge/v1/documents`
 * payload, preserving Foundry import semantics:
 * - `external_id` is `journal.id` (matching `internal/foundry/nodes.go`).
 * - Text pages are ordered by `page.sort` ascending.
 * - Pages whose ownership is GM-private on an otherwise player-visible journal
 *   are wrapped in `<section class="secret">` so Glyphoxa's `htmlmd` converter
 *   extracts them into `gm_private` Aspects rather than exposing them in the
 *   public body.
 *
 * @param {any} journal
 * @param {{ mode?: "proposal" | "node" }} [opts]
 */
export function mapJournalEntryToDocument(journal, { mode = PUSH_MODES.PROPOSAL } = {}) {
  const externalId = String(journal?.id ?? journal?._id ?? "").trim();
  const name = truncateRunes(journal?.name || "Untitled Journal", MAX_DOC_NAME_RUNES);
  const parentDefault =
    typeof journal?.ownership?.default === "number" && journal.ownership.default !== OWNERSHIP.INHERIT
      ? journal.ownership.default
      : OWNERSHIP.NONE;
  const gmPrivate = parentDefault < OWNERSHIP.OBSERVER;

  const pages = toArray(journal?.pages)
    .filter((p) => p && (p.type === "text" || p.type === undefined))
    .slice()
    .sort((a, b) => (Number(a.sort) || 0) - (Number(b.sort) || 0));

  const htmlParts = [];
  const markdownParts = [];
  const includePageHeadings = pages.length > 1;

  for (const page of pages) {
    const pagePrivate = isOwnershipGMPrivate(page.ownership, parentDefault);
    const wrapSecret = !gmPrivate && pagePrivate;
    const headingText = String(page.name ?? "").trim();

    const htmlContent = String(page.text?.content ?? "").trim();
    const mdContent = String(page.text?.markdown ?? "").trim();

    if (htmlContent) {
      const heading = includePageHeadings && headingText ? `<h2>${escapeHtml(headingText)}</h2>\n` : "";
      const block = `${heading}${htmlContent}`;
      htmlParts.push(wrapSecret ? `<section class="secret">${block}</section>` : block);
    } else if (mdContent) {
      if (wrapSecret) {
        // Wrap GM-only markdown pages in a secret HTML block so the backend's
        // htmlmd converter isolates them as GM-private Aspects.
        const heading = includePageHeadings && headingText ? `<h2>${escapeHtml(headingText)}</h2>\n` : "";
        htmlParts.push(`<section class="secret">${heading}<p>${escapeHtml(mdContent)}</p></section>`);
      } else {
        const heading = includePageHeadings && headingText ? `## ${headingText}\n\n` : "";
        markdownParts.push(`${heading}${mdContent}`);
      }
    }
  }

  /** @type {Record<string, unknown>} */
  const payload = {
    source: EXTERNAL_SOURCE,
    kind: "journal",
    external_id: externalId,
    name,
    gm_private: gmPrivate,
    mode: mode === PUSH_MODES.NODE ? PUSH_MODES.NODE : PUSH_MODES.PROPOSAL,
  };
  if (markdownParts.length > 0) {
    payload.body = markdownParts.join("\n\n");
  }
  if (htmlParts.length > 0) {
    payload.body_html = htmlParts.join("\n\n");
  }
  return payload;
}

/**
 * Extracts biography and GM-only note blocks from a Foundry Actor across common
 * game systems (dnd5e, pf2e, generic/custom systems).
 *
 * GM-private fields (`privateNotes`, `gmNotes`) are always wrapped inside
 * `<section class="secret">` so the Glyphoxa backend isolates them as
 * `gm_private` Aspects and never merges them into player-visible body text.
 *
 * @param {any} actor
 * @returns {string}
 */
export function extractActorHtml(actor) {
  const sys = actor?.system ?? actor?.data?.data ?? {};
  const details = sys?.details ?? {};
  const parts = [];
  const seen = new Set();

  const pushHtml = (raw, heading = "", secret = false) => {
    const content = extractRichString(raw);
    if (!content) return;
    const dedupeKey = `${secret ? "S" : "P"}:${content}`;
    if (seen.has(dedupeKey)) return;
    seen.add(dedupeKey);
    const prefix = heading ? `<h2>${escapeHtml(heading)}</h2>\n` : "";
    const block = `${prefix}${content}`;
    parts.push(secret ? `<section class="secret">${block}</section>` : block);
  };

  // Primary biography fields across dnd5e, pf2e, and generic Foundry systems.
  pushHtml(details?.biography?.value ?? details?.biography);
  pushHtml(details?.biography?.public);
  pushHtml(details?.blurb);
  pushHtml(details?.publicNotes, "Notes");
  pushHtml(sys?.biography);
  if (parts.length === 0) {
    pushHtml(sys?.description?.value ?? sys?.description);
  }

  // Common dnd5e roleplay traits (appended when present).
  pushHtml(details?.appearance, "Appearance");
  pushHtml(details?.trait, "Personality");
  pushHtml(details?.ideal, "Ideals");
  pushHtml(details?.bond, "Bonds");
  pushHtml(details?.flaw, "Flaws");

  // System GM-only notes are ALWAYS wrapped as secret blocks.
  pushHtml(details?.privateNotes, "GM Notes", true);
  pushHtml(details?.gmNotes, "GM Notes", true);
  pushHtml(sys?.gmNotes, "GM Notes", true);

  return parts.join("\n\n");
}

function extractRichString(value) {
  if (typeof value === "string") {
    return value.trim();
  }
  if (value && typeof value === "object" && typeof value.value === "string") {
    return value.value.trim();
  }
  return "";
}

/**
 * Maps a single Foundry VTT Actor into a `/api/bridge/v1/documents` payload,
 * reusing Glyphoxa's Foundry import mapping semantics.
 *
 * @param {any} actor
 * @param {{ mode?: "proposal" | "node" }} [opts]
 */
export function mapActorToDocument(actor, { mode = PUSH_MODES.PROPOSAL } = {}) {
  const externalId = String(actor?.id ?? actor?._id ?? "").trim();
  const name = truncateRunes(actor?.name || "Unnamed Actor", MAX_DOC_NAME_RUNES);
  const actorType = String(actor?.type ?? "").trim();
  const gmPrivate = isOwnershipGMPrivate(actor?.ownership, OWNERSHIP.NONE);
  const bodyHtml = extractActorHtml(actor);

  /** @type {Record<string, unknown>} */
  const payload = {
    source: EXTERNAL_SOURCE,
    kind: "actor",
    external_id: externalId,
    name,
    gm_private: gmPrivate,
    mode: mode === PUSH_MODES.NODE ? PUSH_MODES.NODE : PUSH_MODES.PROPOSAL,
  };
  if (actorType) {
    payload.actor_type = actorType;
  }
  if (bodyHtml) {
    payload.body_html = bodyHtml;
  }
  return payload;
}
