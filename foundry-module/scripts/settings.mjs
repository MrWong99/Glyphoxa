import {
  DEFAULT_DEBOUNCE_MS,
  MIN_DEBOUNCE_MS,
  MODULE_ID,
  PUSH_MODES,
  SETTINGS,
} from "./constants.mjs";
import { GlyphoxaBridgeClient, normalizeBaseUrl } from "./client.mjs";
import { escapeHtml } from "./mapper.mjs";

/**
 * Registers all module settings and the GM-only Connection & Pairing menu.
 *
 * Security note:
 * - Non-secret configuration (`baseUrl`, `partyMarkerSync`, `partyTokenName`,
 *   `partyTokenActorId`, `pushMode`, `debounceMs`) uses `scope: "world"`.
 * - The `glx_` bearer token (`bearerToken`) uses `scope: "user"` (Foundry
 *   v12+/v13/v14 server-persisted per-user setting) with `config: false` so
 *   Foundry NEVER broadcasts the GM's bearer secret to non-GM player clients.
 *
 * @param {() => void} onConfigChanged
 */
export function registerModuleSettings(onConfigChanged) {
  game.settings.registerMenu(MODULE_ID, "connectionMenu", {
    name: "GLYPHOXA.Menu.Name",
    label: "GLYPHOXA.Menu.Label",
    hint: "GLYPHOXA.Menu.Hint",
    icon: "fa-solid fa-link",
    type: createConnectionMenuClass(onConfigChanged),
    restricted: true,
  });

  game.settings.register(MODULE_ID, SETTINGS.BASE_URL, {
    name: "GLYPHOXA.Settings.BaseUrlName",
    hint: "GLYPHOXA.Settings.BaseUrlHint",
    scope: "world",
    config: true,
    type: String,
    default: "",
    onChange: onConfigChanged,
  });

  // Strictly user-scoped and hidden from settings UI so non-GM players never
  // receive the GM's glx_ bearer token in game.data.settings.
  game.settings.register(MODULE_ID, SETTINGS.BEARER_TOKEN, {
    scope: "user",
    config: false,
    type: String,
    default: "",
    onChange: onConfigChanged,
  });

  game.settings.register(MODULE_ID, SETTINGS.PARTY_MARKER_SYNC, {
    name: "GLYPHOXA.Settings.PartyMarkerSyncName",
    hint: "GLYPHOXA.Settings.PartyMarkerSyncHint",
    scope: "world",
    config: true,
    type: Boolean,
    default: false,
    onChange: onConfigChanged,
  });

  game.settings.register(MODULE_ID, SETTINGS.PARTY_TOKEN_NAME, {
    name: "GLYPHOXA.Settings.PartyTokenName",
    hint: "GLYPHOXA.Settings.PartyTokenHint",
    scope: "world",
    config: true,
    type: String,
    default: "Party",
    onChange: onConfigChanged,
  });

  game.settings.register(MODULE_ID, SETTINGS.PARTY_TOKEN_ACTOR_ID, {
    name: "GLYPHOXA.Settings.PartyTokenActorIdName",
    hint: "GLYPHOXA.Settings.PartyTokenActorIdHint",
    scope: "world",
    config: true,
    type: String,
    default: "",
    onChange: onConfigChanged,
  });

  game.settings.register(MODULE_ID, SETTINGS.PUSH_MODE, {
    name: "GLYPHOXA.Settings.PushModeName",
    hint: "GLYPHOXA.Settings.PushModeHint",
    scope: "world",
    config: true,
    type: String,
    choices: {
      [PUSH_MODES.PROPOSAL]: "GLYPHOXA.Settings.PushModeProposal",
      [PUSH_MODES.NODE]: "GLYPHOXA.Settings.PushModeNode",
    },
    default: PUSH_MODES.PROPOSAL,
  });

  game.settings.register(MODULE_ID, SETTINGS.DEBOUNCE_MS, {
    name: "GLYPHOXA.Settings.DebounceMsName",
    hint: "GLYPHOXA.Settings.DebounceMsHint",
    scope: "world",
    config: true,
    type: Number,
    range: {
      min: MIN_DEBOUNCE_MS,
      max: 5000,
      step: 50,
    },
    default: DEFAULT_DEBOUNCE_MS,
  });
}

/**
 * Builds a configured GlyphoxaBridgeClient for the current GM, or returns null
 * if either baseUrl or bearerToken is missing/invalid.
 *
 * @returns {GlyphoxaBridgeClient | null}
 */
export function createConfiguredClient() {
  if (!game?.user?.isGM) {
    return null;
  }
  const baseUrl = String(game.settings.get(MODULE_ID, SETTINGS.BASE_URL) ?? "").trim();
  const token = String(game.settings.get(MODULE_ID, SETTINGS.BEARER_TOKEN) ?? "").trim();
  if (!baseUrl || !token) {
    return null;
  }
  try {
    return new GlyphoxaBridgeClient({ baseUrl, token });
  } catch {
    return null;
  }
}

/**
 * Opens the GM-only Pairing & Connection dialog using Foundry v13/v14
 * ApplicationV2 / DialogV2 APIs.
 *
 * @param {() => void} onConfigChanged
 */
export async function openConnectionDialog(onConfigChanged) {
  if (!game?.user?.isGM) {
    ui.notifications?.warn(game.i18n.localize("GLYPHOXA.Notifications.GMOnly"));
    return;
  }

  const DialogV2 = foundry?.applications?.api?.DialogV2;
  const currentUrl = String(game.settings.get(MODULE_ID, SETTINGS.BASE_URL) ?? "").trim();
  const currentToken = String(game.settings.get(MODULE_ID, SETTINGS.BEARER_TOKEN) ?? "").trim();

  let statusClass = "";
  let statusText = game.i18n.localize("GLYPHOXA.Dialog.StatusDisconnected");
  if (currentUrl && currentToken) {
    try {
      const client = new GlyphoxaBridgeClient({ baseUrl: currentUrl, token: currentToken });
      const status = await client.getStatus();
      statusClass = "glyphoxa-dialog__status--connected";
      statusText = game.i18n.format("GLYPHOXA.Dialog.StatusConnected", {
        campaign: status.campaign_name || status.campaign_id,
        visibility: status.visibility,
        scopes: (status.scopes ?? []).join(", "),
      });
    } catch (err) {
      statusClass = "glyphoxa-dialog__status--error";
      statusText = game.i18n.format("GLYPHOXA.Dialog.StatusInvalid", {
        message: err instanceof Error ? err.message : String(err),
      });
    }
  }

  const content = `
    <div class="glyphoxa-dialog">
      <div class="glyphoxa-dialog__status ${statusClass}">${escapeHtml(statusText)}</div>
      <div class="glyphoxa-dialog__field">
        <label for="glyphoxa-base-url">${escapeHtml(game.i18n.localize("GLYPHOXA.Dialog.BaseUrlLabel"))}</label>
        <input id="glyphoxa-base-url" name="baseUrl" type="url" value="${escapeHtml(currentUrl)}" placeholder="${escapeHtml(game.i18n.localize("GLYPHOXA.Dialog.BaseUrlPlaceholder"))}" />
      </div>
      <div class="glyphoxa-dialog__field">
        <label for="glyphoxa-pairing-code">${escapeHtml(game.i18n.localize("GLYPHOXA.Dialog.PairingCodeLabel"))}</label>
        <input id="glyphoxa-pairing-code" name="pairingCode" type="text" autocomplete="off" placeholder="${escapeHtml(game.i18n.localize("GLYPHOXA.Dialog.PairingCodePlaceholder"))}" />
        <p class="glyphoxa-dialog__hint">${escapeHtml(game.i18n.localize("GLYPHOXA.Dialog.PairingCodeHint"))}</p>
      </div>
      <p class="glyphoxa-dialog__hint">${escapeHtml(game.i18n.localize("GLYPHOXA.Dialog.PolicyNote"))}</p>
    </div>
  `;

  if (!DialogV2) {
    return;
  }

  const buttons = [
    {
      action: "pair",
      label: game.i18n.localize("GLYPHOXA.Dialog.PairButton"),
      icon: "fa-solid fa-link",
      default: true,
      callback: async (_event, button, dialog) => {
        const form = button?.form;
        const rootEl = dialog?.element;
        const rawUrl =
          form?.elements?.namedItem("baseUrl")?.value ??
          rootEl?.querySelector?.('input[name="baseUrl"]')?.value ??
          "";
        const rawCode =
          form?.elements?.namedItem("pairingCode")?.value ??
          rootEl?.querySelector?.('input[name="pairingCode"]')?.value ??
          "";
        try {
          const normalizedUrl = normalizeBaseUrl(rawUrl);
          const client = new GlyphoxaBridgeClient({ baseUrl: normalizedUrl });
          const res = await client.pair(rawCode);
          await game.settings.set(MODULE_ID, SETTINGS.BASE_URL, normalizedUrl);
          await game.settings.set(MODULE_ID, SETTINGS.BEARER_TOKEN, res.token);
          onConfigChanged();
          ui.notifications?.info(
            game.i18n.format("GLYPHOXA.Notifications.Paired", { name: res.name || res.token_id }),
          );
        } catch (err) {
          ui.notifications?.error(
            game.i18n.format("GLYPHOXA.Notifications.PairFailed", {
              message: err instanceof Error ? err.message : String(err),
            }),
          );
        }
      },
    },
  ];

  if (currentToken) {
    buttons.push({
      action: "verify",
      label: game.i18n.localize("GLYPHOXA.Dialog.TestButton"),
      icon: "fa-solid fa-plug-circle-check",
      callback: async (_event, button, dialog) => {
        const form = button?.form;
        const rootEl = dialog?.element;
        const rawUrl =
          form?.elements?.namedItem("baseUrl")?.value ??
          rootEl?.querySelector?.('input[name="baseUrl"]')?.value ??
          currentUrl;
        try {
          const client = new GlyphoxaBridgeClient({ baseUrl: rawUrl, token: currentToken });
          const status = await client.getStatus();
          ui.notifications?.info(
            game.i18n.format("GLYPHOXA.Notifications.ConnectionValid", {
              campaign: status.campaign_name || status.campaign_id,
            }),
          );
        } catch (err) {
          ui.notifications?.error(
            game.i18n.format("GLYPHOXA.Notifications.StatusFailed", {
              message: err instanceof Error ? err.message : String(err),
            }),
          );
        }
      },
    });
    buttons.push({
      action: "disconnect",
      label: game.i18n.localize("GLYPHOXA.Dialog.DisconnectButton"),
      icon: "fa-solid fa-unlink",
      callback: async () => {
        await game.settings.set(MODULE_ID, SETTINGS.BEARER_TOKEN, "");
        onConfigChanged();
        ui.notifications?.info(game.i18n.localize("GLYPHOXA.Notifications.Disconnected"));
      },
    });
  }

  buttons.push({
    action: "close",
    label: game.i18n.localize("GLYPHOXA.Dialog.CloseButton"),
  });

  await DialogV2.wait({
    window: { title: game.i18n.localize("GLYPHOXA.Dialog.Title") },
    content,
    buttons,
    rejectClose: false,
  });
}

/**
 * Returns a Foundry v13/v14 ApplicationV2-compatible settings menu launcher
 * class that opens the Pairing & Connection dialog when clicked.
 *
 * @param {() => void} onConfigChanged
 */
function createConnectionMenuClass(onConfigChanged) {
  const Base = foundry?.applications?.api?.ApplicationV2 ?? class {};
  return class GlyphoxaConnectionMenu extends Base {
    render() {
      void openConnectionDialog(onConfigChanged);
      return this;
    }
  };
}
