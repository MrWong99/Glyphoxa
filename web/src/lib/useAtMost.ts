import { useEffect, useState } from "react";

import { isAtMost, watchBreakpoint, type Breakpoint } from "@/lib/breakpoints";

// useAtMost follows one of the app's breakpoints (lib/breakpoints.ts — the
// same numbers the stylesheets use). False where matchMedia is absent (jsdom),
// which is the desktop layout.
export function useAtMost(breakpoint: Breakpoint): boolean {
  const [atMost, setAtMost] = useState(() => isAtMost(breakpoint));
  useEffect(() => watchBreakpoint(breakpoint, setAtMost), [breakpoint]);
  return atMost;
}
