import { readCookie } from "./transport";

// Campaign Bundle export/import over the plain-net/http endpoints that sit beside
// the Connect handler (ADR-0015/0053): GET /api/v1/campaigns/{id}/export streams a
// gzip bundle; POST /api/v1/campaigns/import takes a multipart upload. Both are
// same-origin, so the session cookie rides along by default — we must NOT set
// credentials:'omit', or the operator gate (ADR-0041) rejects the request. The
// import is a state change, so it carries the CSRF double-submit header (ADR-0016).

// ImportSummary is the JSON counts the importer returns (ADR-0053 d7: import does
// NOT auto-activate, so the summary drives an explicit "switch to it?" prompt).
export type ImportSummary = {
  campaignId: string;
  name: string;
  agents: number;
  nodes: number;
  edges: number;
  characters: number;
  sessions: number;
  lines: number;
  chunks: number;
  // Chunk participant refs that mapped to no imported agent/character and were
  // dropped (#381/#388). Not fatal — the import still succeeds; the UI surfaces
  // a warning note when > 0. The field is always present (zero absent-safe).
  droppedParticipantRefs: number;
  // Stand-in caveats of a v4 bundle (ADR-0066), both zero absent-safe: bundled
  // Stand-in Consents are never applied (each player gives it again), and a
  // Journal Entry whose player has no Character in the bundle is dropped.
  standInConsentsReset: number;
  droppedJournalEntries: number;
  // v8 Campaign Theme summary (ADR-0076 §7, #875). Optional string fields are
  // omitted when the bundle carried no Theme (or a pre-v8 server answered);
  // numeric counts default to 0 (zero absent-safe).
  themeId?: string;
  themeBuiltinId?: string;
  themeName?: string;
  themeAssets: number;
  themeWallpapersOmitted: number;
};

// BundleRequestError is what both bundle endpoints throw on a non-OK answer: the
// server's own message plus the HTTP status, so a caller can tell the two
// refusals it has a better answer for than "it failed" apart from the rest:
//
//   503  the pod builds one bundle at a time (import or export, either
//        direction); the answer is "try again in a moment", not an error card;
//   413  the bundle is over the upload cap — a duplicate can retry without the
//        map images, which are almost always what made it that big.
//
// `code` is the stable machine-readable key a JSON error body may carry beside
// its message ({"error": …, "code": "foundry_empty"}); the caller maps a code it
// knows to localized copy and falls back to the message for one it does not.
export class BundleRequestError extends Error {
  readonly status: number;
  readonly code?: string;
  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = "BundleRequestError";
    this.status = status;
    if (code) this.code = code;
  }
}

/** The server is already building or reading another bundle (HTTP 503). */
export function isBundleBusy(err: unknown): boolean {
  return err instanceof BundleRequestError && err.status === 503;
}

/** The bundle is over the upload or decode cap (HTTP 413). */
export function isBundleTooLarge(err: unknown): boolean {
  return err instanceof BundleRequestError && err.status === 413;
}

// What an export carries beyond the campaign's setup. Both default to ON: a
// bundle someone downloads to keep is expected to be the whole campaign, and
// the two things the server leaves out unless asked — the transcript history
// and the map images — are exactly what cannot be rebuilt by hand. A caller
// that wants a lighter bundle (Duplicate copies no history) says so.
export type ExportOptions = {
  /** Voice Sessions with their Transcript Lines, Chunks and Appearances. */
  includeHistory?: boolean;
  /** The image bytes of every map and any theme wallpapers (they can be megabytes each). */
  includeImages?: boolean;
};

// The filename used when the server sends no Content-Disposition (it always does,
// but a proxy could strip it — a sensible name beats a bare "download").
const FALLBACK_FILENAME = "campaign.glyphoxa.json.gz";

// downloadBlob saves a blob to disk by clicking a transient <a download>. The
// anchor is appended (some browsers ignore a click on a detached node), clicked,
// then removed. Defensively no-op outside a real browser (jsdom, where
// URL.createObjectURL is unimplemented) so callers can fire-and-forget — mirrors
// audio.ts's jsdom guard.
//
// The object URL is revoked on a DEFERRED timer, not synchronously: Safari
// historically aborts an in-flight download when its blob URL is revoked in the
// same tick as the click, and bundles run up to the 32 MiB cap (ADR-0048). A
// ~10s delay lets the browser start reading the blob before it's released; the
// leak window is bounded and one-shot.
export function downloadBlob(blob: Blob, filename: string): void {
  if (typeof document === "undefined" || typeof URL?.createObjectURL !== "function") return;
  const url = URL.createObjectURL(blob);
  try {
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    a.style.display = "none";
    document.body.appendChild(a);
    a.click();
    a.remove();
  } finally {
    setTimeout(() => URL.revokeObjectURL(url), 10_000);
  }
}

// filenameFromDisposition pulls the filename out of a Content-Disposition header,
// falling back to a stable default when it's absent or unparseable.
function filenameFromDisposition(header: string | null): string {
  if (!header) return FALLBACK_FILENAME;
  const match = header.match(/filename\*?=(?:UTF-8'')?"?([^";]+)"?/i);
  return match ? decodeURIComponent(match[1]) : FALLBACK_FILENAME;
}

// bodylessFailure names a non-OK response that carried no message of its own — a
// proxy 502/504 is the everyday case. It is deliberately the language-NEUTRAL
// "HTTP 502" and not a sentence: this module runs outside React and holds no
// translation, and the callers already wrap it in a localized template ("Couldn't
// export campaign: {message}"), so a sentence here would be both untranslated and
// redundant with the one around it.
function bodylessFailure(status: number): string {
  return `HTTP ${status}`;
}

// fetchCampaignExport downloads a campaign's bundle. Returns the blob plus the
// server-chosen filename (from Content-Disposition). A non-OK response throws a
// BundleRequestError carrying the server's plain-text error and the status, so
// the caller can surface it — or act on a 503/413.
//
// The two opt-ins ride as include_history=true / include_images=true; one that
// is off is LEFT OUT rather than sent as "false" (the server reads anything but
// "true" as off, and an absent parameter is the one spelling it cannot
// misread).
export async function fetchCampaignExport(
  campaignId: string,
  options: ExportOptions = {},
): Promise<{ blob: Blob; filename: string }> {
  const { includeHistory = true, includeImages = true } = options;
  const params = new URLSearchParams();
  if (includeHistory) params.set("include_history", "true");
  if (includeImages) params.set("include_images", "true");
  const query = params.toString();
  const res = await fetch(`/api/v1/campaigns/${campaignId}/export${query ? `?${query}` : ""}`);
  if (!res.ok) {
    const text = (await res.text()).trim();
    throw new BundleRequestError(text || bodylessFailure(res.status), res.status);
  }
  const blob = await res.blob();
  return { blob, filename: filenameFromDisposition(res.headers.get("Content-Disposition")) };
}

// importCampaignBundle uploads a bundle file to the importer. The file rides a
// multipart field named "bundle"; the CSRF token mirrors the glyphoxa_csrf cookie
// into X-CSRF-Token (ADR-0016 double-submit). On success it returns the counts;
// on any error (400 bad bundle, 413 too large, 503 busy, 500) it throws a
// BundleRequestError with the server's {"error": …} message and the status, so
// the caller shows exactly why it failed.
//
// `bundle` is a File from a file picker, or the Blob fetchCampaignExport just
// returned (Duplicate pipes one into the other); a bare Blob takes `filename`,
// which is what makes its multipart part a file part.
export async function importCampaignBundle(bundle: Blob, filename?: string): Promise<ImportSummary> {
  const form = new FormData();
  if (filename) form.append("bundle", bundle, filename);
  else form.append("bundle", bundle);
  const token = readCookie("glyphoxa_csrf");
  const res = await fetch("/api/v1/campaigns/import", {
    method: "POST",
    body: form,
    headers: token ? { "X-CSRF-Token": token } : {},
  });
  if (!res.ok) throw await importFailure(res);
  return importSummary((await res.json()) as ImportResponseBody);
}

// The importer's answer on the wire. Both import endpoints send the same counts;
// the Foundry one adds `notices`.
type ImportResponseBody = {
  campaign_id: string;
  name: string;
  agents: number;
  nodes: number;
  edges: number;
  characters: number;
  sessions: number;
  lines: number;
  chunks: number;
  maps?: number;
  pins?: number;
  // Optional: a pre-#386 server omits it; default to 0 (zero absent-safe).
  dropped_participant_refs?: number;
  // Optional: a pre-ADR-0066 server omits both.
  standin_consents_reset?: number;
  dropped_journal_entries?: number;
  // Optional: a pre-v8 server (or a bundle without a Theme) omits these.
  theme_id?: string;
  theme_builtin_id?: string;
  theme_name?: string;
  theme_assets?: number;
  theme_wallpapers_omitted?: number;
  notices?: unknown;
};

// importFailure turns a non-OK import answer into the error to throw. The
// importer's JSON errors carry {"error": …} (400 bad bundle, 500) and, from the
// Foundry converter, a "code" beside it; but the MaxBytesReader 413 is plain
// text ("bundle exceeds maximum upload size"). Read the body ONCE as text and
// prefer its JSON error field when it parses, else fall back to the raw text —
// so BOTH shapes surface cleanly (AC: oversized).
async function importFailure(res: Response): Promise<BundleRequestError> {
  const text = (await res.text()).trim();
  let message = text || bodylessFailure(res.status);
  let code: string | undefined;
  try {
    const body = JSON.parse(text) as { error?: unknown; code?: unknown } | null;
    if (typeof body?.error === "string" && body.error) message = body.error;
    if (typeof body?.code === "string" && body.code) code = body.code;
  } catch {
    // Non-JSON body (the plain-text 413) — keep the raw text.
  }
  return new BundleRequestError(message, res.status, code);
}

function importSummary(body: ImportResponseBody): ImportSummary {
  const out: ImportSummary = {
    campaignId: body.campaign_id,
    name: body.name,
    agents: body.agents,
    nodes: body.nodes,
    edges: body.edges,
    characters: body.characters,
    sessions: body.sessions,
    lines: body.lines,
    chunks: body.chunks,
    droppedParticipantRefs: body.dropped_participant_refs ?? 0,
    standInConsentsReset: body.standin_consents_reset ?? 0,
    droppedJournalEntries: body.dropped_journal_entries ?? 0,
    themeAssets: body.theme_assets ?? 0,
    themeWallpapersOmitted: body.theme_wallpapers_omitted ?? 0,
  };
  if (typeof body.theme_id === "string" && body.theme_id) out.themeId = body.theme_id;
  if (typeof body.theme_builtin_id === "string" && body.theme_builtin_id) out.themeBuiltinId = body.theme_builtin_id;
  if (typeof body.theme_name === "string" && body.theme_name) out.themeName = body.theme_name;
  return out;
}

// ── Foundry VTT import (#289) ────────────────────────────────────────────────
// POST /api/v1/campaigns/import/foundry takes a Foundry VTT export — a zip of
// the world folder, or the JSON files of right-click → Export Data — converts
// it to a bundle on the server and imports that as a NEW campaign. Same guard,
// same single slot (503) and the same answer as the bundle import, plus the
// converter's notices.

// The server's cap on one Foundry upload (internal/foundry MaxUploadBytes). It
// is a cap on the WHOLE multipart body, not on the files in it, and it is the
// number the copy names ("64 MB").
export const FOUNDRY_MAX_UPLOAD_BYTES = 64 * 1024 * 1024;

// What the picked files may add up to. The body is the files plus a boundary
// and headers for every part plus the visibility field; a megabyte is far more
// than 64 parts need (a few hundred bytes each, even with long names), and it
// keeps a pick the dialog accepts from being answered with a 413. The dialog
// refuses a larger pick before it uploads; the server enforces its cap anyway.
export const FOUNDRY_MAX_PICK_BYTES = FOUNDRY_MAX_UPLOAD_BYTES - 1024 * 1024;

// How many files one upload takes (internal/bundle maxConvertUploads): the
// server refuses when a 65th file part arrives. A world of loose files beyond
// that goes up as a zip of its folder, which is one part.
export const FOUNDRY_MAX_FILES = 64;

// How Foundry's ownership becomes GM-only: "foundry" keeps what players could
// not read there private; "open" makes everything but secret blocks and GM
// notes public (so NPCs can draw on it).
export type FoundryVisibility = "foundry" | "open";

// One thing the converter wants the GM to know about a SUCCESSFUL import:
// content it skipped, cut or could not place. `code` is a stable key the UI
// maps to a localized sentence; `count` is absent when it is not countable.
export type FoundryNotice = { code: string; count?: number };

export type FoundryImportSummary = ImportSummary & {
  maps: number;
  pins: number;
  notices: FoundryNotice[];
};

// A notice that is not {code: string, count?: number} is dropped rather than
// trusted: the list is rendered, and a malformed entry must not break the
// success view of an import that went through.
function foundryNotices(raw: unknown): FoundryNotice[] {
  if (!Array.isArray(raw)) return [];
  const notices: FoundryNotice[] = [];
  for (const entry of raw as unknown[]) {
    if (typeof entry !== "object" || entry === null) continue;
    const { code, count } = entry as { code?: unknown; count?: unknown };
    if (typeof code !== "string" || code === "") continue;
    notices.push(typeof count === "number" && Number.isFinite(count) ? { code, count } : { code });
  }
  return notices;
}

// importFoundryExport uploads the picked files — one multipart file part named
// "export" per file — with the visibility choice as a plain field. Errors throw
// a BundleRequestError exactly like importCampaignBundle, with the converter's
// `code` when the body carries one.
export async function importFoundryExport(
  files: File[],
  opts: { visibility: FoundryVisibility },
): Promise<FoundryImportSummary> {
  const form = new FormData();
  for (const file of files) form.append("export", file, file.name);
  form.append("visibility", opts.visibility);
  const token = readCookie("glyphoxa_csrf");
  const res = await fetch("/api/v1/campaigns/import/foundry", {
    method: "POST",
    body: form,
    headers: token ? { "X-CSRF-Token": token } : {},
  });
  if (!res.ok) throw await importFailure(res);
  const body = (await res.json()) as ImportResponseBody;
  return {
    ...importSummary(body),
    maps: body.maps ?? 0,
    pins: body.pins ?? 0,
    notices: foundryNotices(body.notices),
  };
}
