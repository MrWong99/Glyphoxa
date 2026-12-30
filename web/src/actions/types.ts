import type { LucideIcon } from "lucide-react";

import type { MessageKey } from "@/i18n";
import type { ActionEnv } from "./availability";

// Table Actions (ADR-0070): the web form of the Slash Commands. One engine —
// a registry, a parser, a binder that turns typed names into ids, and the rows
// a surface lists — used by the command palette's action mode and by the
// Session screen's Action bar. Everything in this file is data; nothing here
// reads the network or React.

export type ActionId =
  | "roll"
  | "say"
  | "direct"
  | "where"
  | "scene"
  | "clip"
  | "record"
  | "standin"
  | "use"
  | "start"
  | "end"
  | "mute"
  | "muteall"
  | "recap"
  | "search";

export type ArgKind =
  | "dice"
  | "rest"
  | "turns"
  | "clipSeconds"
  | "recordMode"
  | "flag"
  | "puppet"
  | "muteTarget"
  | "character"
  | "campaign"
  | "map"
  | "pin"
  | "scene"
  | "voiceChannel"
  | "textChannel"
  | "session"
  | "delivery";

/** The argument kinds whose value is picked from a list the server holds. */
export type EntityKind = Extract<
  ArgKind,
  | "puppet"
  | "muteTarget"
  | "character"
  | "campaign"
  | "map"
  | "pin"
  | "scene"
  | "voiceChannel"
  | "textChannel"
  | "session"
>;

export type ArgSpec = {
  /** The Discord option name; also the key of `key:value`. */
  name: string;
  kind: ArgKind;
  required: boolean;
  /** False = keyed or trailing only (turns, in). */
  positional: boolean;
  /** Literals this slot also accepts (none, off, latest, me, aloud, post). */
  keywords?: readonly string[];
  /** Never kept in history, never handed to a form (say text, direct note). */
  sensitive?: boolean;
  /**
   * A target the source marks `blocked` may still be chosen here: the server
   * takes a GM Directive for an NPC that has no voice yet.
   */
  allowBlocked?: boolean;
};

export type ActionDef = {
  id: ActionId;
  /** The first is canonical: ["end", "stop"]. */
  names: readonly string[];
  icon: LucideIcon;
  title: MessageKey;
  description: MessageKey;
  /** The argument hint: "‹NPC› ‹text›". Absent for an action that takes none. */
  usage?: MessageKey;
  args: readonly ArgSpec[];
  needs: "none" | "campaign" | "live" | "idle";
  /** member = anyone but a Campaign Guest (the dice roll); manage = the GM. */
  capability: "member" | "manage";
  form?: "roll" | "say" | "direct" | "where";
  /** The palette stays open after running (roll, search). */
  keepsOpen?: boolean;
};

export type Token = {
  /** The source slice, with its key prefix and quotes. */
  text: string;
  /** The value: unquoted and unescaped, without the key. */
  value: string;
  quoted: boolean;
  /** An opening quote with no closing one yet (still being typed). */
  open?: boolean;
  /** A `key:` prefix naming one of the action's arguments. */
  key?: string;
  /** Offsets into the line. */
  start: number;
  end: number;
  /** Where the value starts: `start`, or just after `key:`. */
  valueStart: number;
};

export type ParsedLine = {
  slash: boolean;
  glyphoxa: boolean;
  /** As typed, lower-cased. */
  nameText: string;
  /** Exact name or alias match. */
  def: ActionDef | null;
  /** A space follows the name. */
  nameComplete: boolean;
  /** Everything after the name, from `restOffset` to the end of the line. */
  rest: string;
  restOffset: number;
  tokens: Token[];
};

export type Entity = {
  id: string;
  label: string;
  aliases?: string[];
  hint?: string;
  /** Why this one cannot be used right now ("No voice picked"). */
  blocked?: string;
};

export type LookupState = "idle" | "loading" | "error" | "ready";
export type Lookup = Partial<Record<ArgKind, { state: LookupState; items: Entity[] }>>;

/** A completion the GM accepted: valid while the token text equals `text` and the list still holds `id`. */
export type Binding = { id: string; label: string; text: string };
/** Accepted completions, by argument name. */
export type Bindings = Readonly<Record<string, Binding>>;

export type RecapDelivery = "me" | "aloud" | "post";

export type Invocation =
  | { action: "roll"; expression: string }
  | { action: "say"; agentId: string; name: string; text: string }
  /** note "" = clear. */
  | { action: "direct"; agentId: string; name: string; note: string; turns: number }
  /** mapId "" = nowhere. */
  | { action: "where"; mapId: string; mapName: string; pinId: string; pinLabel: string }
  /** sceneId "" = no Scene: every NPC is present again (ADR-0072). */
  | { action: "scene"; sceneId: string; name: string }
  /** seconds 0 = server default (45s); otherwise 15..120 (#694). */
  | { action: "clip"; seconds: number }
  /** Start or stop Voice Session Audio Recording (ADR-0081). */
  | { action: "record"; mode: "start" | "stop" }
  | { action: "standin"; characterId: string; name: string; active: boolean }
  | { action: "use"; campaignId: string; name: string }
  /** channelId "" = the Session screen's precedence. */
  | { action: "start"; channelId: string }
  | { action: "end" }
  | { action: "mute"; agentId: string; name: string; muted: boolean }
  | { action: "muteall"; muted: boolean }
  /** sessionId "" = the session on screen, else the newest; "latest" = the newest. */
  | { action: "recap"; sessionId: string; delivery: RecapDelivery; channelId: string }
  | { action: "search"; query: string };

/** What a form is opened with: argument name to id (or keyword, or number). Never a sensitive value. */
export type Prefill = Partial<Record<string, string>>;

export type Bound =
  | { state: "ready"; invocation: Invocation }
  | { state: "incomplete"; missing: ArgSpec; partial: Prefill }
  /** Unknown NPC, ambiguous name, turns out of range … */
  | { state: "problem"; message: string; partial: Prefill };

export type Availability =
  | { ok: true }
  | { ok: false; reason: string; remedy?: { label: string; run: () => void } };

export type ActionRow =
  /** Name completion. */
  | { kind: "action"; def: ActionDef; availability: Availability }
  /** What Enter does. `meta` is a quiet note beside it ("Uses your AI allowance"). */
  | { kind: "run"; def: ActionDef; label: string; bound: Bound; availability: Availability; meta?: string }
  /** A value for the argument at the end of the line; `insert` replaces [start, end). */
  | { kind: "completion"; arg: ArgSpec; entity: Entity; insert: string; start: number; end: number }
  /** "Loading NPCs…", "Couldn't load the maps." */
  | { kind: "state"; text: string };

export type RunRow = Extract<ActionRow, { kind: "run" }>;
export type CompletionRow = Extract<ActionRow, { kind: "completion" }>;

export type RollEntry = {
  /** As rolled: "2d6", "d20". */
  expression: string;
  count: number;
  sides: number;
  rolls: number[];
  total: number;
  /** When the result arrived, epoch ms. */
  at: number;
};

export type Outcome =
  | { kind: "done"; message: string; roll?: RollEntry }
  /**
   * The input is kept. `code` names a refusal a surface can act on:
   * "pick_channel" — a Start needs a voice channel chosen first.
   */
  | { kind: "refused"; message: string; remedy?: { label: string; run: () => void }; code?: "pick_channel" }
  /** The input is kept, and no retry is offered: it may still take effect. */
  | { kind: "unconfirmed"; message: string }
  /** A form, a dialog or a navigation took over. */
  | { kind: "handoff" }
  | { kind: "cancelled"; message?: string };

export type Reporter = { pending(msg: string): void; settle(o: Outcome): void };
export type Surface = "palette" | "bar" | "form";

export type FormName = NonNullable<ActionDef["form"]>;

/** What the host remembers of the last GM Directive sent from this browser. Never the note. */
export type DirectRecord = { turns: number; cleared: boolean; at: number };

export type ActionHostApi = {
  /**
   * Runs one Table Action and reports it through `reporter` — exactly once.
   * The only place a Table Action mutates.
   */
  run(inv: Invocation, reporter: Reporter, surface: Surface): Promise<Outcome>;
  /** Asks for a form to be shown, prefilled. `seq` grows with every request, so asking twice opens it twice. */
  openForm(form: FormName, prefill?: Prefill): void;
  /** Withdraws the request: the surface showed the form, or the GM closed it. */
  closeForm(): void;
  /** The form a surface asked for; the Action bar renders it. */
  formRequest: { form: FormName; prefill: Prefill; seq: number } | null;
  /** Newest first, at most 20, memory only. */
  rolls: readonly RollEntry[];
  /** Sanitised lines, newest first, at most 20, memory only. */
  history: readonly string[];
  /** Adds a line to `history`. Pass what historyLine() returns, never the raw line. */
  remember(line: string): void;
  isPending(key: string): boolean;
  /** What the availability of every action is judged against, on every surface. */
  env: ActionEnv;
  /** The last GM Directive sent to this NPC from this browser in the running session. */
  lastDirect(agentId: string): DirectRecord | undefined;
  /**
   * The Session screen's transcript search announces itself here; a `search`
   * run is handed to it. A query that was run before anything registered is
   * delivered on registration. Returns the unregister function.
   */
  registerSearch(handler: (query: string) => void): () => void;
  /**
   * The Session screen's voice-channel picker announces what it shows, while
   * it is on screen: a Start with no channel typed joins THAT channel (the GM
   * sees it), from whichever surface it was asked. `channelId` is "" while the
   * picker shows its placeholder; `focusPicker` is called when a Start then has
   * to ask for a pick. Returns the unregister function.
   */
  registerStartChannel(channelId: string, focusPicker?: () => void): () => void;
};
