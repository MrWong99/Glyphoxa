import { useLayoutEffect, type RefObject } from "react";

// aria-activedescendant for a cmdk line whose highlight a surface controls
// (the Action bar, the palette's action mode).
//
// cmdk writes the attribute on its input from a field it refreshes only on
// its OWN moves (an arrow key, the pointer). A highlight set through the
// controlled `value` — which is how both surfaces put it back on the first
// row whenever the rows change — never reaches that field: the attribute then
// says nothing, or still names the option an arrow key last landed on while
// Enter takes another.
//
// What IS always right is the option cmdk marks aria-selected (it renders that
// from the value, whichever way the value was set). So the attribute is taken
// from there: whenever the options or their selection change, and whenever
// something — React, re-rendering cmdk's input with cmdk's idea of it —
// writes the attribute.

/**
 * Keeps `aria-activedescendant` of a cmdk input on the option that is
 * highlighted in the list it controls, and removes it while none is (the list
 * is closed or empty).
 */
export function useActiveOption(input: RefObject<HTMLInputElement | null>): void {
  useLayoutEffect(() => {
    const el = input.current;
    const list = el ? document.getElementById(el.getAttribute("aria-controls") ?? "") : null;
    if (!el || !list) return;
    const sync = () => {
      const id = list.querySelector('[cmdk-item][aria-selected="true"]')?.id ?? "";
      if (id === "") {
        if (el.hasAttribute("aria-activedescendant")) el.removeAttribute("aria-activedescendant");
      } else if (el.getAttribute("aria-activedescendant") !== id) {
        el.setAttribute("aria-activedescendant", id);
      }
    };
    sync();
    // A write made here is seen here again, and by then changes nothing.
    const observer = new MutationObserver(sync);
    observer.observe(el, { attributes: true, attributeFilter: ["aria-activedescendant"] });
    observer.observe(list, { subtree: true, childList: true, attributes: true, attributeFilter: ["aria-selected"] });
    return () => observer.disconnect();
  }, [input]);
}
