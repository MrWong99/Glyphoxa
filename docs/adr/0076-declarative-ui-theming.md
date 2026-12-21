# Declarative UI theming, Theme Packages, and AI-driven theme generation

Glyphoxa's web app currently ships with one visual identity: **Arcane Dark** (`web/src/styles/tokens.css`, ADR-0017). As a multi-campaign TTRPG platform, tables span very different genres and moods — dark fantasy parchment, neon cyberpunk, eldritch noir, sunlit high fantasy — and GMs and Campaign Guests spend real prep and live-session time inside the console.

This ADR defines Glyphoxa's declarative **Theme** architecture, portable **Theme Package** format, strict themeability boundaries, hybrid scoping and precedence rules, server-side Tenant storage and authorization, Campaign Bundle integration, and AI-driven theme generation (Epic #870, slice #871). It is the design contract for implementation slices #872–#876.

## What this decides

### 1. Themeability contract: allowed levers vs. protected invariants

A **Theme** is strictly a declarative visual layer over Glyphoxa's existing semantic CSS token vocabulary (ADR-0017). The boundary between what a Theme may change and what the application protects is explicit and enforced in validation and tests.

| Surface / Aspect | Themeable? | Contract |
| --- | --- | --- |
| Color mode (`dark` / `light`) | **Yes** | Sets `data-theme-mode` on `<html>`, `<meta name="color-scheme">`, `<meta name="theme-color">`, `sonner` `<Toaster theme>`, and mode-appropriate fallback defaults. |
| Color palette (`seeds` + optional `overrides`) | **Yes** | Core seeds drive semantic CSS custom properties (`--surface-*`, `--text-*`, `--border-*`, `--arcane*`, `--rune*`, `--glow-*`, `--gradient-*`, `--status-*`, hover tints). Optional overrides fine-tune specific surfaces, borders, status hues, and dark/light-harmonized speaker & Knowledge Graph node palettes. |
| Full-app & per-surface wallpapers | **Yes** | Three authenticated surfaces only: `app` (full-app backdrop behind `.gx-shell` / `.gx-content`), plus optional overrides for `session` and `planning`. Sanitized `.svg` or raster `.webp`/`.png`/`.jpg`/`.jpeg` with `opacity`, `rendering` (`auto` \| `pixelated`), and bounded readability veil. |
| Surface translucency over wallpapers | **Bounded** | When a wallpaper is active (`data-has-wallpaper="true"`), chrome and cards step to calibrated translucent fills + subtle `backdrop-filter` within app-owned bounds so dense content stays legible. |
| Typography & fonts | **No** | Self-hosted `Zilla Slab`, `Inter`, and `JetBrains Mono` under `/fonts` remain fixed (`web/src/styles/fonts.test.ts`). No custom font uploads and zero third-party font hosts (GDPR). |
| Layout, spacing, geometry, navigation | **No** | `.gx-shell` structure, sidebar/topbar/drawer layout, spacing scale, border radii, control sizes (`--control-*`, `--target-coarse`), breakpoints, and the z-index ladder (`--z-*`) cannot be altered. |
| Executable code or raw CSS | **No** | No JavaScript plugins, no raw `<style>` / CSS selectors, and no external asset URLs. |
| Accessibility & contrast invariants | **No** | WCAG AA contrast ratios (4.5:1 text & primary fills, 3:1 form borders & focus outline), `:focus-visible` outlines, `forced-colors: active`, and `prefers-reduced-motion` / `data-reduce-motion="true"` (#833) cannot be disabled by a Theme. |
| Safety, legal, and domain signals | **No** | Live-session markers, destructive cues, `LegalFooter` reachability, and Campaign Guest capability boundaries remain invariant. |

### 2. Minimal built-in baseline

Exactly two built-in reference Themes ship with the web bundle:

- **`arcane-dark`** (default) — the canonical Arcane Dark palette defined in `web/src/styles/tokens.css`.
- **`arcane-light`** — the canonical Light Mode reference palette, validating that every screen, chart, Knowledge Graph node, and status indicator reads cleanly in Light Mode.

Built-in Themes are not stored in Postgres and do not count against a Tenant's `max_themes` Plan Limit. Built-in IDs (`arcane-dark`, `arcane-light`) and their display labels (`Arcane Dark`, `Arcane Light`) are reserved; Tenant Themes may not shadow them. Additional styles come from portable **Theme Packages** (import/export) or the in-app AI Theme Generator.

### 3. Declarative Theme Package schema and asset rules

A **Theme Package** is a portable, data-only artifact describing one Theme.

#### Manifest (`theme.json`, `<= 64 KiB`)

```json
{
  "schema_version": 1,
  "name": "Saltmarsh Fog",
  "description": "Muted sea-slate surfaces with lantern gold accents.",
  "mode": "dark",
  "seeds": {
    "background": "#121a21",
    "foreground": "#e8eff4",
    "primary": "#26736a",
    "primaryForeground": "#ffffff",
    "accent": "#e3b341"
  },
  "overrides": {
    "sidebar": "#0e151b",
    "card": "#18232c",
    "overlay": "#1f2d38",
    "inset": "#0c1217",
    "border": "#26736a3d",
    "borderStrong": "#26736a6b",
    "link": "#7fe3d8",
    "success": "#3fe1b0",
    "warning": "#ffbd4f",
    "danger": "#ff5c6a"
  },
  "wallpapers": {
    "app": {
      "src": "assets/fog.svg",
      "rendering": "auto",
      "opacity": 0.85,
      "veil": "medium"
    }
  }
}
```

- **Schema rules:**
  - `schema_version`: integer (`1` in v1). Unknown future versions are refused with a clear error; unknown keys inside v1 are rejected on strict API/import validation.
  - `mode`: `"dark"` or `"light"` (required, case-normalized).
  - `seeds` (required): opaque `#rgb` or `#rrggbb` only (alpha rejected on core seeds). Five keys: `background`, `foreground`, `primary`, `primaryForeground`, `accent`.
  - `overrides` (optional): fine-grained token overrides. Solid hex (`#rgb` / `#rrggbb`) for text, surface, status, and palette keys (`sidebar`, `card`, `overlay`, `inset`, `link`, `success`, `warning`, `danger`, optional `speakerPalette` [6 colors], optional `nodePalette` [7 KG Node-type colors]); `#rrggbbaa` permitted only on translucent border keys (`border`, `borderStrong`).
  - `wallpapers` (optional): map accepting only the **three authenticated surface keys**:
    - `app`: default full-app backdrop behind `.gx-shell` and `.gx-content`.
    - `session`: optional override on the Session screen.
    - `planning`: optional override on the Butler Planning Chat view.
    - When `session` or `planning` is omitted, that screen inherits `app`.
    - **Unauthenticated routes stay Arcane Dark:** `/login`, `/landing`, `/imprint`, `/privacy`, `/terms`, and `/join` never render Tenant or Campaign Themes. In a multi-tenant deployment an unauthenticated visitor has no resolved Tenant or Campaign, so branding those pages stays consistent and leaks nothing.
  - Per-wallpaper properties: `src` (relative `assets/<filename>` path inside the package; no `..`, no leading `/`, no URL scheme), `rendering` (`"auto"` default or `"pixelated"`), `opacity` (float in `(0, 1]`, default `1.0`), `veil` (`"subtle" | "medium" | "strong"`, default `"medium"`).

#### Container formats and asset caps

- **Color-only package:** standalone `.json` file (`<= 64 KiB`) with `wallpapers` omitted or empty.
- **Asset-bearing package:** `.zip` archive (`<= 16 MiB` compressed, `<= 20 MiB` uncompressed, max 10 entries) containing `theme.json` at the root and referenced assets under `assets/`. Zip-slip (`..`), symlinks, nested archives, and unreferenced files are rejected.
- **`.svg` (`<= 512 KiB` per surface):**
  - Must be valid UTF-8 XML with root `<svg xmlns="http://www.w3.org/2000/svg">` and an explicit `viewBox`.
  - Server-side XML sanitizer strictly rejects DTD internal subsets (`<!DOCTYPE ... [`), XML entities, `<script>`, `<foreignObject>`, `<iframe>`, `<object>`, `<embed>`, any `on*` event-handler attribute, `javascript:`/`data:` URIs, and any external `href`, `xlink:href`, or CSS `url(...)` reference (only local `#id` fragment references inside the same document are permitted).
  - Rendered on the client **solely** via `<img src="...">` (browser secure image mode: scripts and external subresources are blocked by the browser engine while inline `<style>` `@keyframes` and `@media (prefers-reduced-motion: reduce)` run natively). Never injected as inline DOM `<svg>`.
- **Raster images (`.webp` including animated, `.png`, `.jpg`, `.jpeg`; `<= 4 MiB` per surface):**
  - Verified by magic-byte MIME sniffing matching file extension; `.gif` is rejected.

### 4. Contrast enforcement, token derivation, and wallpaper readability

- **Hard validation on core seeds (import & save):**
  - Both server-side validation and the Theme Studio reject any Theme whose core `foreground` over `background` (or over `overrides.card` / `overrides.overlay` when provided) or `primaryForeground` over `primary` falls below **4.5:1** (WCAG 2.x AA normal text).
  - The Theme Studio surfaces live contrast ratios and offers one-click auto-repair before saving.
- **Deterministic derivation and runtime clamping:**
  - From the validated `mode`, `seeds`, and optional `overrides`, the runtime engine (`web/src/lib/theme/`, #873) derives the full semantic CSS token set (`--surface-void` through `--surface-overlay`, `--text-strong`/`--text-default`/`--text-muted`/`--text-subtle`, `--arcane`/`--arcane-fill`/`--arcane-fill-hover`, `--rune`/`--rune-soft`, `--border-*`, `--border-control`/`--border-control-hover`, `--focus-outline-color`, `--glow-*`, `--gradient-*`, `--status-*`).
  - Contrast-critical derived tokens (`--arcane-fill`, `--arcane-fill-hover`, `--text-subtle`, `--border-control`, `--border-control-hover`, `--focus-outline-color`) are automatically luminance-clamped at runtime so primary button labels and subtle text always reach **>= 4.5:1** and form control borders and focus outlines always reach **>= 3:1**, matching the WCAG math in `web/src/styles/tokens.test.ts`.
- **Plain CSS execution (ADR-0017):**
  - Applying a Theme sets CSS custom properties and root attributes (`data-theme-mode`, `data-has-wallpaper`) on `document.documentElement`, and synchronizes `<meta name="color-scheme">`, `<meta name="theme-color">`, and `sonner` `<Toaster theme={mode}>`. Reverting to a built-in Theme clears all inline custom-property overrides with zero residual state.
- **Wallpaper readability and accessibility:**
  - When `data-has-wallpaper="true"` is set, `.gx-sidebar`, `.gx-topbar`, `.gx-card`, and overlay surfaces use calibrated translucent fills (`color-mix` + subtle `backdrop-filter`) layered over a configurable background veil (`--wallpaper-veil`) so dense tables, transcripts, and Knowledge Graphs stay crisp.
  - A browser-local **Strong contrast veil** toggle intensifies the veil over any active wallpaper.
  - Under `@media (forced-colors: active)`, wallpapers are hidden and system high-contrast colors take precedence.
  - Under `@media (prefers-reduced-motion: reduce)` or `:root[data-reduce-motion="true"]` (#833), animated wallpapers are suppressed or held on their static state.
  - On image load failure, the wallpaper layer hides silently and surfaces revert to opaque fills — never showing a broken-image placeholder.

### 5. Hybrid scoping, precedence, and Campaign Guests

Themes follow a hybrid model pairing a user's personal preference with optional per-Campaign atmosphere:

- **Personal default Theme (server-side per user):** stored on `users.default_theme_id` (nullable string: built-in ID or a Theme UUID belonging to the user's own Tenant) so a user's preference follows them across devices. If the referenced Theme is deleted, the column clears (`ON DELETE SET NULL`) and falls back to `arcane-dark`.
- **Campaign Theme (server-side per Campaign):** stored on `campaigns.theme_id` (nullable FK to `themes.id`, `ON DELETE SET NULL`), managed by the Campaign's GM.
- **Browser-local accessibility toggles & paint cache (`localStorage`, beside Display Language and Reduce Motion):**
  - `gx-theme-force-personal`: boolean (**"Force my personal theme"**). Lets any user — GM or Campaign Guest — opt out of Campaign Themes on this browser for comfort or readability.
  - `gx-theme-strong-veil`: boolean (**"Strong contrast veil"**).
  - `gx-theme-paint-cache`: lightweight cached snapshot of the last resolved `mode` and CSS variables applied synchronously before React mounts to prevent a dark↔light flash on reload.

#### Resolution order (deterministic)

1. **Live Preview** (in-memory only, while open in Theme Studio or previewing a Butler draft) — takes precedence until explicitly applied or discarded.
2. **Local `"Force my personal theme"` override** (`gx-theme-force-personal === "1"`) → user's **Personal default Theme** (fallback `arcane-dark`). Applies identically to GMs and Campaign Guests.
3. **Campaign Theme** — when inside a **Campaign Scope** (`/c/:campaignId/...`, ADR-0075) whose Campaign has a bound `theme_id`, that Campaign Theme applies to both the GM and any **Campaign Guest** viewing that Campaign.
4. **Personal default Theme** (`users.default_theme_id`).
5. **Built-in fallback:** **`arcane-dark`**.

A Campaign Guest who has no Tenant of their own picks from the built-in Themes (`arcane-dark`, `arcane-light`) for their Personal default Theme; a Guest who also owns their own Tenant may pick from their own Tenant's library as their Personal default Theme.

### 6. Storage, authorization, SaaS limits, audit, and GDPR

- **Postgres schema + ADR-0048 blob seam:**
  - `themes` table (`id`, `tenant_id`, `name`, `description`, `mode`, `manifest_json`, `created_at`, `updated_at`), Tenant-scoped with unique `(tenant_id, lower(name))`.
  - `theme_assets` table (`theme_id`, `surface` CHECK `('app', 'session', 'planning')`, `blob_key`, `content_type`, `byte_size`, `sha256`), primary key `(theme_id, surface)`.
  - Blob keys follow ADR-0048's mandatory tenant prefix: `t/<tenant_id>/theme/<theme_id>/<surface>.<ext>`, sealed at rest per ADR-0073.
  - **Lifecycle via seam:** deleting or updating a Theme deletes superseded/removed wallpaper blobs explicitly through `blob.Delete` (ADR-0048); never rely on FK cascade on the `blob` table. Deleting a Theme clears `campaigns.theme_id` and `users.default_theme_id` via `ON DELETE SET NULL`.
- **Guarded wallpaper byte mount:**
  - Served on a plain HTTP mount beside existing map/portrait mounts (ADR-0048, ADR-0075): `GET /api/v1/themes/{themeId}/assets/{surface}` (accepting `?campaign=` for Campaign Guest scoping).
  - Response headers: `X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline'; sandbox`, and ETag / private cache headers.
  - Authorization:
    - A Tenant Member may read assets for any Theme owned by their active Tenant.
    - A **Campaign Guest** may read assets **only** when `?campaign=` matches their active Workspace's Campaign AND that Campaign's `theme_id` equals `{themeId}` (`NotFound` otherwise — strict cross-Tenant and cross-Campaign isolation, ADR-0065 / ADR-0075).
- **Plan Limits, Field Caps, and Rate Limit Classes (ADR-0069):**
  - Adds **`max_themes`** to the Plan Limits bag (14th Plan Limit; beta default **`10`** per Tenant, `0` = unlimited).
  - Wallpaper bytes flow through `blob.Put`, automatically counting toward `max_blob_bytes`.
  - All new proto request fields carry Field Caps; procedures register Rate Limit Classes: `read` (`ListThemes`, `GetTheme`, `ExportThemePackage`), `write` (`CreateTheme`, `UpdateTheme`, `DeleteTheme`, `SetCampaignTheme`, `SetUserDefaultTheme`), `import` (`ImportThemePackage`), and `paid` (`GenerateTheme`).
- **Audit Trail (ADR-0068):** state-changing theme RPCs and package imports write Audit Trail rows naming actor, Tenant, Campaign (when scoped), and Theme ID — never manifest JSON, prompts, or asset bytes.
- **GDPR Art. 17 erasure (#829):** Tenant erasure cascades to all `themes`, `theme_assets`, and their blobs via `blob.Delete`. User erasure clears `users.default_theme_id`.

### 7. Campaign Bundle integration (ADR-0053)

Implemented in Slice 5 (#875):

- Bumps the Campaign Bundle `format_version` to **v8** (`CheckVersion` keeps accepting v1–v8; older builds refuse v8 cleanly).
- Adds an optional `theme` section (`omitempty`) carrying the Campaign's bound Theme: built-in IDs (`arcane-dark` / `arcane-light`) serialize by reference; custom Tenant Themes carry their validated manifest, with wallpaper asset bytes gated behind the existing opt-in media flag (`include_images`, matching Maps so metadata exports stay kilobytes).
- On import: always mints a fresh Theme UUID and fresh destination-Tenant blob keys (`t/<dest_tenant>/theme/...`), re-runs full manifest/SVG/contrast validation and `max_themes` / `max_blob_bytes` enforcement, disambiguates name collisions (`<Name> (2)`), binds the newly imported Campaign to the imported Theme, and runs the detached orphan-blob sweep on transaction rollback (ADR-0053).

### 8. AI-driven Theme generation

Implemented in Slice 6 (#876):

- **One shared backend generator, two GM-only entry points:**
  1. **Theme Studio UI** (inside Appearance / Themes): prompt & iterative refinement, Dark/Light toggle, wallpaper mode (`none` | `svg` | `raster` | `upload`), manual seed/opacity/veil sliders with live WCAG contrast badges, interactive live preview, and Save / Apply / Export actions.
  2. **Butler Planning Chat tool (`propose_theme`):** GM-only tool inside **Planning Threads** (ADR-0062; never granted in Voice Sessions or to Stand-ins). Invokes the shared generator (optionally seeded with the Campaign's name and System) and returns a Theme Draft Card in the thread with palette swatches, wallpaper preview, and explicit **Preview**, **Open in Theme Studio**, and **Save & Apply to Campaign** actions.
- **Provider wiring & metering:**
  - Palette seeds and optional `.svg` wallpapers use the Tenant's resolved **Planning Chat Model** (`llm` Component, ADR-0062 key resolution).
  - Optional raster wallpapers use the Tenant's configured **`image` Component** (`internal/imagegen`, ADR-0004 amendment / #311); if no `image` provider is configured, the API reports a clear degradation hint offering SVG or color-only generation.
  - All calls run under the off-session allowance gate, Platform Spend Ceiling, `paid` Rate Limit Class, and flush metered estimates to the **Usage Ledger** (ADR-0054, ADR-0062, ADR-0069).
- **Draft-review lifecycle & automated contrast repair:**
  - Generating returns a transient draft (manifest + preview asset bytes) to the browser and writes **nothing** to Postgres or blob storage until the GM explicitly saves or applies (matching mapgen #541 and portraits #590).
  - Neither Theme Studio nor the Butler ever silently switches the active Theme without explicit user action.
  - Every AI-generated draft runs through the server-side manifest validator, SVG sanitizer, and WCAG AA contrast check — with at most one automated repair/retry pass — before being returned.

## Considered and rejected

- **Arbitrary CSS / JavaScript theme plugins** — creates XSS and supply-chain risk, leaks across multi-tenant boundaries, and couples user themes to internal `.gx-*` DOM/CSS structure, breaking upgrades and ADR-0017's handoff contract.
- **Browser-only Theme storage (`localStorage` / IndexedDB)** — cannot sync across devices, cannot serve a Campaign Theme to Campaign Guests, and cannot travel inside a Campaign Bundle.
- **Custom font uploads or third-party font CDNs** — violates Glyphoxa's strict self-hosted font posture (`web/src/styles/fonts.css`, German GDPR rulings against third-party font requests) and adds font-parsing attack surface.
- **Unauthenticated `/login` Tenant theming** — ambiguous before sign-in in a multi-tenant deployment and risks exposing Tenant branding/assets without authentication.
- **Shipping a large built-in preset catalog** — expands maintenance and WCAG test surface up front; shipping minimal **Arcane Dark** + **Arcane Light** validates both modes cleanly while letting Theme Packages and the AI generator supply unlimited TTRPG themes.
- **Soft-only contrast warnings with no core-seed gate** — allows saving/sharing completely illegible themes (e.g. light grey text on white) to Campaign Guests; hard-validating the two core pairs while auto-clamping derived tokens gives creative freedom without breaking usability.
- **Auto-saving or auto-applying AI drafts** — clutters the Tenant's `max_themes` quota with intermediate iterations and surprises users by shifting the UI mid-conversation.

## Relationship to other ADRs

- **ADR-0017** (amended alongside this ADR): preserves plain CSS custom properties on `:root` and extends `tokens.test.ts` WCAG enforcement to Dark + Light modes and runtime seed derivation.
- **ADR-0004** (amendment #311): reuses `internal/imagegen` (`image` Component) for optional raster wallpaper generation.
- **ADR-0048** & **ADR-0073**: reuses the Postgres blob seam, tenant-scoped keys, explicit `blob.Delete` lifecycle, and application-level AES-256-GCM sealing for wallpaper assets.
- **ADR-0053**: extends Campaign Bundle to v8 with opt-in Theme and wallpaper media transport.
- **ADR-0054**, **ADR-0062**, **ADR-0069**: reuses off-session Usage Ledger metering, Planning Chat Model resolution, Butler planning tool surface, Plan Limits (`max_themes`, `max_blob_bytes`), Field Caps, and Rate Limit Classes.
- **ADR-0065**, **ADR-0068**, **ADR-0075**: defines Campaign Guest theme visibility, Campaign Scope precedence, cross-Tenant asset isolation, and Audit Trail attribution.
