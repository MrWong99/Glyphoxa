import {
  ArrowRightLeft,
  Clapperboard,
  Dices,
  Disc,
  Drama,
  MapPin,
  MessageSquareQuote,
  Play,
  Scissors,
  ScrollText,
  Search,
  Square,
  UserRoundCheck,
  VolumeOff,
  VolumeX,
} from "lucide-react";

import type { ActionDef, ActionId } from "./types";

// The thirteen Table Actions. Names, keys and keywords are the fixed English
// literals Discord uses, in every display language (ADR-0070): a GM who knows
// `/say` there types `/say` here. Titles, descriptions and hints are
// translated.
//
// The order is the order a bare "/" lists them in: the five commands of their
// own first, then the ones Discord nests under `/glyphoxa`.

/** What a text may be at most, as the server's Field Caps have it (Say text, Direct note). */
export const TEXT_MAX = 1000;
/** A GM Directive lasts at most this many replies; 0 = until cleared. */
export const TURNS_MAX = 25;
/** Manual Highlight clip duration bounds in seconds (#694). */
export const CLIP_MIN_SECONDS = 15;
export const CLIP_MAX_SECONDS = 120;
export const CLIP_DEFAULT_SECONDS = 45;
/** The Dice Tool's bounds (ADR-0028). */
export const DICE_MAX_COUNT = 100;
export const DICE_MIN_SIDES = 2;
export const DICE_MAX_SIDES = 1000;

export const ACTIONS: readonly ActionDef[] = [
  {
    id: "roll",
    names: ["roll"],
    icon: Dices,
    title: "actions.rollTitle",
    description: "actions.rollDesc",
    usage: "actions.rollUsage",
    args: [{ name: "dice", kind: "dice", required: true, positional: true }],
    needs: "none",
    capability: "member",
    form: "roll",
    keepsOpen: true,
  },
  {
    id: "say",
    names: ["say"],
    icon: MessageSquareQuote,
    title: "actions.sayTitle",
    description: "actions.sayDesc",
    usage: "actions.sayUsage",
    args: [
      { name: "as", kind: "puppet", required: true, positional: true },
      { name: "text", kind: "rest", required: true, positional: true, sensitive: true },
    ],
    needs: "live",
    capability: "manage",
    form: "say",
  },
  {
    id: "direct",
    names: ["direct"],
    icon: Clapperboard,
    title: "actions.directTitle",
    description: "actions.directDesc",
    usage: "actions.directUsage",
    args: [
      { name: "as", kind: "puppet", required: true, positional: true, allowBlocked: true },
      {
        name: "note",
        kind: "rest",
        required: true,
        positional: true,
        keywords: ["off", "clear"],
        sensitive: true,
      },
      { name: "turns", kind: "turns", required: false, positional: false },
    ],
    needs: "live",
    capability: "manage",
    form: "direct",
  },
  {
    id: "where",
    names: ["where"],
    icon: MapPin,
    title: "actions.whereTitle",
    description: "actions.whereDesc",
    usage: "actions.whereUsage",
    args: [
      { name: "map", kind: "map", required: true, positional: true, keywords: ["none"] },
      { name: "at", kind: "pin", required: false, positional: true },
    ],
    needs: "live",
    capability: "manage",
    form: "where",
  },
  {
    // ADR-0072: the live Scene switch. `none` ends the Scene, as `/where none`
    // takes the party off the map.
    id: "scene",
    names: ["scene"],
    icon: Drama,
    title: "actions.sceneTitle",
    description: "actions.sceneDesc",
    usage: "actions.sceneUsage",
    args: [{ name: "scene", kind: "scene", required: true, positional: true, keywords: ["none"] }],
    needs: "live",
    capability: "manage",
  },
  {
    id: "clip",
    names: ["clip"],
    icon: Scissors,
    title: "actions.clipTitle",
    description: "actions.clipDesc",
    usage: "actions.clipUsage",
    args: [{ name: "seconds", kind: "clipSeconds", required: false, positional: true }],
    needs: "live",
    capability: "manage",
  },
  {
    id: "record",
    names: ["record"],
    icon: Disc,
    title: "actions.recordTitle",
    description: "actions.recordDesc",
    usage: "actions.recordUsage",
    args: [
      {
        name: "mode",
        kind: "recordMode",
        required: true,
        positional: true,
        keywords: ["start", "stop"],
      },
    ],
    needs: "live",
    capability: "manage",
  },
  {
    id: "standin",
    names: ["standin"],
    icon: UserRoundCheck,
    title: "actions.standinTitle",
    description: "actions.standinDesc",
    usage: "actions.standinUsage",
    args: [
      { name: "character", kind: "character", required: true, positional: true },
      { name: "off", kind: "flag", required: false, positional: true, keywords: ["off"] },
    ],
    needs: "live",
    capability: "manage",
  },
  {
    id: "use",
    names: ["use"],
    icon: ArrowRightLeft,
    title: "actions.useTitle",
    description: "actions.useDesc",
    usage: "actions.useUsage",
    args: [{ name: "campaign", kind: "campaign", required: true, positional: true }],
    needs: "none",
    capability: "manage",
  },
  {
    id: "start",
    names: ["start"],
    icon: Play,
    title: "actions.startTitle",
    description: "actions.startDesc",
    usage: "actions.startUsage",
    args: [{ name: "channel", kind: "voiceChannel", required: false, positional: true }],
    needs: "idle",
    capability: "manage",
  },
  {
    id: "end",
    names: ["end", "stop"],
    icon: Square,
    title: "actions.endTitle",
    description: "actions.endDesc",
    args: [],
    needs: "live",
    capability: "manage",
  },
  {
    id: "mute",
    names: ["mute"],
    icon: VolumeX,
    title: "actions.muteTitle",
    description: "actions.muteDesc",
    usage: "actions.muteUsage",
    args: [
      { name: "npc", kind: "muteTarget", required: true, positional: true },
      { name: "off", kind: "flag", required: false, positional: true, keywords: ["off"] },
    ],
    needs: "live",
    capability: "manage",
  },
  {
    id: "muteall",
    names: ["muteall"],
    icon: VolumeOff,
    title: "actions.muteallTitle",
    description: "actions.muteallDesc",
    usage: "actions.muteallUsage",
    args: [{ name: "off", kind: "flag", required: false, positional: true, keywords: ["off"] }],
    needs: "live",
    capability: "manage",
  },
  {
    id: "recap",
    names: ["recap"],
    icon: ScrollText,
    title: "actions.recapTitle",
    description: "actions.recapDesc",
    usage: "actions.recapUsage",
    args: [
      { name: "session", kind: "session", required: false, positional: true, keywords: ["latest"] },
      {
        name: "delivery",
        kind: "delivery",
        required: false,
        positional: true,
        keywords: ["me", "aloud", "post"],
      },
      { name: "in", kind: "textChannel", required: false, positional: false },
    ],
    needs: "campaign",
    capability: "manage",
  },
  {
    id: "search",
    names: ["search"],
    icon: Search,
    title: "actions.searchTitle",
    description: "actions.searchDesc",
    usage: "actions.searchUsage",
    args: [{ name: "query", kind: "rest", required: true, positional: true }],
    needs: "campaign",
    capability: "manage",
    keepsOpen: true,
  },
];

/** The actions Discord nests under `/glyphoxa`; here the prefix is optional for every action. */
export const GLYPHOXA_SUBCOMMANDS: ReadonlySet<ActionId> = new Set<ActionId>([
  "use",
  "start",
  "end",
  "mute",
  "muteall",
  "recap",
  "search",
]);

const BY_NAME: ReadonlyMap<string, ActionDef> = new Map(
  ACTIONS.flatMap((def) => def.names.map((name) => [name, def] as const)),
);

/** The action with exactly this name or alias (case-insensitive), or null. */
export function findAction(name: string): ActionDef | null {
  return BY_NAME.get(name.toLowerCase()) ?? null;
}

/** The action with this id. */
export function actionById(id: ActionId): ActionDef {
  const def = ACTIONS.find((a) => a.id === id);
  if (!def) throw new Error(`unknown table action: ${id}`);
  return def;
}
