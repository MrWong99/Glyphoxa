# Glyphoxa Bridge — Foundry VTT Module (v13 & v14)

GM-side Foundry VTT module connecting a Foundry world to a [Glyphoxa](https://github.com/MrWong99/Glyphoxa) campaign over Glyphoxa's VTT Live Bridge API (`/api/bridge/v1/*`, ADR-0016 amendment, #729):

- **Pairing-code authentication:** pair using a 10-minute single-use pairing code generated in Glyphoxa (`Campaign → Settings → VTT & API access`). Exchanges for a campaign-scoped `glx_` bearer token stored privately in your GM user settings (`scope: "user"` — never broadcast to players).
- **Opt-in Live Party Marker sync:** when enabled by the GM, switching the active Scene or moving the designated Party Token updates the Party Marker on your live Glyphoxa Voice Session using the exact Scene `external_id` and normalized `(x, y)` coordinates from Glyphoxa's Foundry map import.
- **Selective GM-triggered push:** adds a GM-only **Send to Glyphoxa** action to individual Journal Entry and Actor sheets and sidebar context menus. Preserves Foundry ownership (`gm_private`) and isolates hidden pages / `<section class="secret">` / GM-only note blocks into GM-private Aspects.

## Foundry VTT AI Content Policy & Package Listing Decision

> **Recorded Decision (Issue #730, 2026-12-21):**
> - **Official Foundry VTT Package Directory Listing:** **No** (manifest-URL distribution only).
> - **Code Attestation Owner:** Project maintainer (`@MrWong99`) must review and attest the module source code before any future submission to the official Foundry package directory.
> - **Rationale:** Foundry VTT's AI Content Policy (revised 2026-03-18, enforced since 2026-09-14) requires a human maintainer to understand and attest all listed package code. Until formal human attestation is completed for directory submission, this module is distributed by **manifest URL only**.
> - **Built-in Policy Compliance:**
>   - **No automatic world collection:** no hooks listen to `createJournalEntry`, `updateJournalEntry`, `createActor`, or `updateActor`.
>   - **No bulk sync:** there is deliberately no "sync all" or "sync whole world" button — every document sent to Glyphoxa is explicitly chosen by the GM.
>   - **No Foundry hosting/proxying:** the module runs in the GM's browser and calls Glyphoxa directly over cookie-free CORS (`credentials: "omit"`).

## Installation (Manifest URL Only)

Requires **Foundry VTT v13 or v14**.

### Option A — Install by Manifest URL

1. In Foundry VTT Setup, go to **Add-on Modules → Install Module**.
2. Paste the Manifest URL at the bottom of the dialog:
   ```text
   https://raw.githubusercontent.com/MrWong99/Glyphoxa/main/foundry-module/module.json
   ```
   *(Or point to your self-hosted release archive / `module.json` URL.)*
3. Click **Install**, then enable **Glyphoxa Bridge** inside your world's **Manage Modules** dialog.

### Option B — Local / Development Install

Copy or symlink `foundry-module/` directly into your Foundry data directory:

```bash
ln -s /path/to/Glyphoxa/foundry-module /path/to/foundrydata/Data/modules/glyphoxa-bridge
```

Restart Foundry VTT (or refresh Setup) and enable **Glyphoxa Bridge** in your world.

## Pairing with Glyphoxa

1. In Glyphoxa, open your Campaign and go to **Settings → VTT & API access** (GM-only).
2. Click **Pair VTT**, pick the desired scopes (`map:write` for Party Marker sync, `kg:write` for sending Journals/Actors) and visibility (`gm` for direct wiki upserts or `player` for Butler Knowledge Proposals only), and copy the 10-minute pairing code (`XXXX-XXXX-XXXX`).
3. In Foundry VTT (logged in as a GM), open **Game Settings → Configure Settings → Glyphoxa Bridge → Glyphoxa Connection & Pairing**.
4. Enter your **Glyphoxa Base URL** (e.g. `https://glyphoxa.example.com` or `http://localhost:8080` in local dev) and the **Pairing Code**, then click **Pair with Glyphoxa**.
5. Your `glx_` bearer token is saved privately in your GM user settings and can be revoked at any time from either Foundry (**Disconnect**) or Glyphoxa (**Settings → VTT & API access**).

## Using Live Party Marker Sync

1. Import your Foundry scenes into Glyphoxa (via Foundry world import) so each Glyphoxa Map carries its Foundry Scene `external_id`.
2. In Foundry **Module Settings → Glyphoxa Bridge**:
   - Enable **Enable Live Party Marker Sync** (off by default).
   - Set **Party Token Name** (default `Party`) or **Party Actor ID** (takes precedence), or set the token flag `flags["glyphoxa-bridge"].isPartyToken = true`.
   - Optionally tune **Party Marker Debounce (ms)** (default `750 ms`, minimum `250 ms`).
3. Start a live **Voice Session** in Glyphoxa. Activating a scene or dragging the Party Token updates the Party Marker automatically (when no Voice Session is live or a scene is not linked to a Glyphoxa Map, sync skips quietly without error spam).

## Using Selective "Send to Glyphoxa"

1. Open any **Journal Entry** or **Actor** sheet (or right-click one in the sidebar directory) as a GM.
2. Click **Send to Glyphoxa**.
3. By default (`Send to Glyphoxa Mode = Proposal`), Glyphoxa files a reviewable **Knowledge Proposal** under the campaign's Butler (ADR-0052). Switching the mode to **Direct wiki entry** (requires a `gm`-visibility token) creates or updates the matching Knowledge Graph node keyed by Foundry `_id`, while keeping `<section class="secret">`, hidden journal pages, and GM-only actor notes (`privateNotes` / `gmNotes`) isolated as `gm_private` Aspects.

## Running Module Tests

The module uses pure ES modules with zero runtime or build dependencies and Node's built-in test runner (Node 24+):

```bash
node --test foundry-module/test/*.test.mjs
```
