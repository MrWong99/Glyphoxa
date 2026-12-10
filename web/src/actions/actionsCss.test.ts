import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

// What jsdom cannot see: it runs no cascade and no layout. Each of these was a
// defect found in a real browser and fixed in a stylesheet; the declarations
// that fix it are pinned here, with the reason, so that a tidy-up does not
// quietly bring the defect back.

const read = (path: string) => readFileSync(fileURLToPath(new URL(path, import.meta.url)), "utf8");
const actionBar = read("../screens/session/actionBar.css");
const actions = read("./actions.css");
const palette = read("../components/commandPalette.css");

/** The declarations of the rule with exactly this selector (comments removed). */
function rule(css: string, selector: string): string {
  const plain = css.replace(/\/\*[\s\S]*?\*\//g, "");
  for (const match of plain.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    const selectors = match[1]!.split(",").map((s) => s.trim().replace(/\s+/g, " "));
    if (selectors.includes(selector)) return match[2]!;
  }
  throw new Error(`no rule for ${selector}`);
}

describe("the Table Action stylesheets", () => {
  // The list is shown and hidden with `hidden` as the rows come and go; a fade
  // from opacity 0 restarted every time, and the transcript showed through.
  it("the Action bar's list is opaque from the first frame: no fade on its surface", () => {
    const list = rule(actionBar, '.gx-actionbar__list.gx-select__content[role="listbox"]');
    expect(list).toMatch(/animation:\s*none/);
    expect(list).not.toMatch(/gx-fade-in/);
    expect(list).toMatch(/opacity:\s*1/);
  });

  // "The Rusty Anchor — ground floor" took 192px of the bar from the line.
  it("the Where tile's place is cut short, and the line keeps a command's worth of room", () => {
    const note = rule(actionBar, ".gx-actionbar__tile-note");
    expect(note).toMatch(/max-inline-size:\s*16ch/);
    expect(note).toMatch(/text-overflow:\s*ellipsis/);
    expect(note).toMatch(/white-space:\s*nowrap/);
    expect(note).toMatch(/overflow:\s*hidden/);
    expect(rule(actionBar, ".gx-actionbar__line")).toMatch(/min-width:\s*max\(var\(--content-xs\),\s*20rem\)/);
  });

  // A live region that is display: none while empty is, to a screen reader,
  // inserted together with its first sentence — which is then not announced.
  it.each([
    ["the bar's status", actionBar, ".gx-actionbar__status-text:empty"],
    ["a form's status", actions, ".gx-action-form__status:empty"],
    ["the palette's result", palette, ".gx-palette__result-text:empty"],
  ])("%s stays in the accessibility tree while it is empty", (_name, css, selector) => {
    const empty = rule(css, selector);
    expect(empty).not.toMatch(/display:\s*none/);
    expect(empty).not.toMatch(/visibility:\s*hidden/);
    // Out of flow, so it is no flex item and adds no gap.
    expect(empty).toMatch(/position:\s*absolute/);
    expect(empty).toMatch(/clip-path:\s*inset\(50%\)/);
  });

  // The NPC picker of Say and Direct opens in place and is taller than the
  // panel has room below it: a panel that scrolls its overflow cuts it off.
  it("a tile's panel does not clip the picker that opens inside it", () => {
    const panel = rule(actionBar, ".gx-popover.gx-actionbar__popover");
    expect(panel).toMatch(/overflow:\s*visible/);
    expect(panel).toMatch(/max-height:\s*none/);
    // What could have needed the scrolling bounds itself instead.
    expect(rule(actions, ".gx-roll-history")).toMatch(/overflow-y:\s*auto/);
    // In the phone sheet the picker is in the flow of the scrolling body.
    expect(rule(actionBar, ".gx-actionbar__inline-form .gx-combobox__content")).toMatch(/position:\s*static/);
  });

  // "Needs a live session." was the first thing an ellipsis took.
  it("why a row cannot run, and what a run costs, are never what gets cut", () => {
    expect(rule(actions, '.gx-action-row[data-unavailable="true"] .gx-action-row__meta')).toMatch(/flex-shrink:\s*0/);
    expect(rule(actions, '.gx-action-row[data-kind="run"] .gx-action-row__meta')).toMatch(/flex-shrink:\s*0/);
  });

  // The post dialog is narrower than the forms' minimum on a phone.
  it("a form in a dialog takes the dialog's width", () => {
    expect(rule(actions, ".gx-dialog .gx-action-form")).toMatch(/min-width:\s*0/);
  });

  it("a natural 1 is marked on its tile as a natural 20 is", () => {
    expect(rule(actions, '.gx-roll__die[data-crit="nat20"]')).toMatch(/box-shadow/);
    expect(rule(actions, '.gx-roll__die[data-crit="nat1"]')).toMatch(/box-shadow/);
  });
});
