import { en, type MsgParams, type TFunc } from "@/i18n";
import { de as actionsDe } from "@/i18n/messages/actions";
import { de as sessionDe } from "@/i18n/messages/session";
import type { ActionEnv } from "./availability";
import { analyze, type Analysis } from "./bind";
import { parseLine } from "./parse";
import type { Bindings, Entity, Lookup, ParsedLine } from "./types";

// Test-only: what the pure Table Action engine is exercised with — plain
// translate functions (the engine takes `t` as an argument), a small world of
// NPCs, maps and channels, and the three environments a GM can be in.

function format(template: string, params?: MsgParams): string {
  if (!params) return template;
  return template.replace(/\{(\w+)\}/g, (match, name: string) =>
    name in params ? String(params[name]) : match,
  );
}

export const tEn: TFunc = (key, params) => format(en[key], params);

const german: Record<string, string> = { ...sessionDe, ...actionsDe };
export const tDe: TFunc = (key, params) => format(german[key] ?? en[key], params);

export const BART: Entity = { id: "a-bart", label: "Bart", aliases: ["Bartholomew the Bold"] };
export const OLD_BART: Entity = { id: "a-old-bart", label: "Old Bart" };
export const ZOE: Entity = { id: "a-zoe", label: "Zoë" };
export const MUTE_NPC: Entity = { id: "a-mute", label: "Whisper", blocked: "No voice picked" };

export const SALTMARSH: Entity = { id: "m-salt", label: "Saltmarsh" };
export const UNDERCITY: Entity = { id: "m-under", label: "The Undercity", hint: "GM-only" };
export const NONE_MAP: Entity = { id: "m-none", label: "none" };
export const DOCKS: Entity = { id: "p-docks", label: "Docks" };

export const PUB: Entity = { id: "sc-pub", label: "The Pub" };
export const SHOP: Entity = { id: "sc-shop", label: "The Shop", hint: "Active now" };

export const MIRA: Entity = { id: "c-mira", label: "Mira" };
export const THORN: Entity = { id: "c-thorn", label: "Thorn", blocked: "No consent" };

export const GENERAL: Entity = { id: "t-general", label: "#general", aliases: ["general"] };
export const TAVERN: Entity = { id: "v-tavern", label: "The Tavern" };
export const SESSION_OLD: Entity = { id: "vs-old", label: "Aug 3, 19:30", hint: "42 lines" };

const ready = (...items: Entity[]) => ({ state: "ready" as const, items });

/** Every list loaded. */
export const WORLD: Lookup = {
  puppet: ready(BART, OLD_BART, ZOE, MUTE_NPC),
  muteTarget: ready(BART, OLD_BART, ZOE),
  character: ready(MIRA, THORN),
  campaign: ready({ id: "c1", label: "Citadel", hint: "current" }, { id: "c2", label: "Saltmarsh Nights" }),
  map: ready(SALTMARSH, UNDERCITY, NONE_MAP),
  pin: ready(DOCKS, { id: "p-inn", label: "The Wicker Goat" }),
  voiceChannel: ready(TAVERN, { id: "v-war", label: "War-Room" }),
  textChannel: ready(GENERAL, { id: "t-recaps", label: "#recaps", aliases: ["recaps"] }),
  session: ready(SESSION_OLD),
  scene: ready(PUB, SHOP),
};

const GM = { guest: false, manage: true } as const;

/** No session anywhere. */
export const IDLE: ActionEnv = { can: GM, live: false, liveAnywhere: false, liveCampaignId: "", hasCampaign: true };
/** A session live in this tab's campaign. */
export const LIVE: ActionEnv = { can: GM, live: true, liveAnywhere: true, liveCampaignId: "c1", hasCampaign: true };
/** A session live in another campaign of the Tenant. */
export const LIVE_ELSEWHERE: ActionEnv = {
  can: GM,
  live: false,
  liveAnywhere: true,
  liveCampaignId: "c2",
  hasCampaign: true,
};
/** A Tenant with no campaign yet. */
export const NO_CAMPAIGN: ActionEnv = {
  can: GM,
  live: false,
  liveAnywhere: false,
  liveCampaignId: "",
  hasCampaign: false,
};
/** A Campaign Guest. */
export const GUEST: ActionEnv = {
  can: { guest: true, manage: false },
  live: false,
  liveAnywhere: false,
  liveCampaignId: "",
  hasCampaign: true,
};

/** Parses and analyses a line in one go. The line must name an action. */
export function read(
  text: string,
  lookup: Lookup = WORLD,
  bindings: Bindings = {},
): { parsed: ParsedLine; analysis: Analysis } {
  const parsed = parseLine(text);
  if (!parsed.def) throw new Error(`not a table action: ${text}`);
  return { parsed, analysis: analyze(parsed.def, parsed, lookup, bindings, tEn) };
}
