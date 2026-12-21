# Radix + plain CSS tokens; class vocabulary anchored to Claude Design

Roll trivial primitives by hand (button, card, input, tag, telemetry strip, sidebar nav, NPC sigil, latency bars, waveform, live-dot — all already styled in the prototype). Use Radix Primitives for the hard accessibility-heavy components (Dialog, Popover, DropdownMenu, Select, Tabs, Tooltip, ToggleGroup, Switch, Checkbox); `cmdk` for the ⌘K palette; `sonner` for toasts; `lucide-react` for icons (port the prototype's bespoke brand/NPC sigil components by hand).

CSS authoring is plain CSS files:

- `web/src/styles/tokens.css` — `:root` tokens + `[data-accent]` overrides
- `web/src/styles/base.css` — resets, scrollbars, body type
- `web/src/styles/components.css` — `.btn`, `.card`, `.input`, `.tag`, `.field`, `.telemetry`, `.live-dot`, etc.
- Co-located CSS per screen.

No Tailwind, no CSS-in-JS, no theme-context plumbing. Density / accent / reduce-motion are root attributes (`data-accent`, `data-density`, `data-reduce-motion`); CSS selectors flip token values.

**Claude Design integration constraints:**

- Tokens MUST stay in plain CSS files so Claude Design can read them on the next iteration. Do not move into TS / CSS-in-JS / theme objects.
- The class-name vocabulary in React components mirrors the prototype's so future handoff bundles drop in with minimal porting friction.
- Each handoff bundle is **committed** at `web/design-handoff/<YYYY-MM-DD>/` (not gitignored). Diffing successive bundles drives iteration planning.
- Claude Design does not import component libraries — each bundle re-rolls dialog/popover/select inline. We port those onto our Radix-backed wrappers at handoff time. One-time porting cost per design iteration; minimised by keeping class-name vocabulary stable.
- Link `web/` (not the whole monorepo) into Claude Design to avoid lag.

**Considered options:**

- **shadcn/ui** — rejected. Forces re-doing the prototype's tokens against Tailwind.
- **Base UI** — rejected. Smaller 2026 community than Radix.
- **Roll everything** — rejected. Combobox / dialog accessibility eats sprints.

Forms use plain `useState` for v1.0; reach for `react-hook-form + zod` only when a form genuinely needs it (multi-step wizards, shared validation).

## Amendment: `d3-force` as a layout dependency (2026-08-03, #534)

The Knowledge Graph view (ADR-0008 fourth amendment) adds **`d3-force`** — the first frontend dependency that is neither Radix, `cmdk`/`sonner`, nor an icon set. Small (~30 KB, no transitive React), but it is a posture change and deserves the paragraph.

**Why a dependency at all.** Force-directed layout is the one part of the graph view that is genuinely hard. A hand-rolled simulation is ~150 lines and tempting, but collision resolution and link-distance settling are exactly what make a 300-node graph legible rather than a hairball — and getting them wrong is not a bug you notice in review, it is a picture nobody can read.

**What it does NOT change.** `d3-force` computes numbers; it renders nothing. The graph is SVG authored by our own components against the existing token/class vocabulary, so the constraints above hold in full: no Tailwind, no CSS-in-JS, tokens stay in plain CSS, and the 7-type palette is the same one the list view uses (now shared, in `knowledgeVocab.ts`). We deliberately did not take `d3-selection`, `d3-zoom`, or any renderer — pan and zoom are our own arithmetic on the SVG `viewBox`, ~15 lines.

**The bar for the next one.** A frontend dependency is justified when it solves a hard, well-specified, *non-visual* problem and stays out of the DOM. Anything that renders, themes, or owns layout markup remains ours.

## Amendment: the primitive layer, the feedback rule, and what was never built (2026-11-22)

The decision above named the Radix primitives, but only three were ever installed (alert-dialog, select, switch). Menus, popovers and the palette modal were hand-rolled per screen, every query's loading state was the same 10-character shimmer bar, empty states were a grey sentence in a dozen bespoke classes, and a failed load was red text with no way to retry. This amendment records the layer that closes that gap, the rule for which kind of feedback goes where, and three things the original text promised that do not exist.

**The primitives, all in `web/src/components/ui/`.** Each is a thin wrapper that emits `gx-` classes styled in `styles/components.css`; none carries styles of its own.

| Kind | Primitive | Backed by |
| --- | --- | --- |
| Overlay | `Dialog` (variants `modal` and `sheet`), `DialogClose` | `@radix-ui/react-dialog` |
| Overlay | `ConfirmDialog` | `@radix-ui/react-alert-dialog` |
| Overlay | `Popover`, `PopoverClose` | `@radix-ui/react-popover` |
| Overlay | `Menu`, `MenuItem`, `MenuLabel`, `MenuSeparator` | `@radix-ui/react-dropdown-menu` |
| Overlay | `Tooltip`, `TooltipProvider` | `@radix-ui/react-tooltip` |
| State | `Skeleton` (lines, `Skeleton.Row`, `Skeleton.Block`), `Spinner` | hand-rolled |
| State | `QueryBoundary`, `EmptyState`, `ErrorState`, `Alert` | hand-rolled |
| Layout | `Page`, `PageHeader`, `Card`, `AdvancedCard` | hand-rolled |
| Form | `Button` (with `loading`, `iconOnly`), `IconButton`, `Input`, `Textarea`, `Field`, `ChipInput`, `SegmentedControl` | hand-rolled |
| Form | `Select`, `Switch` | `@radix-ui/react-select`, `@radix-ui/react-switch` |
| Form | `Combobox` | `cmdk` |
| Feedback | `toastUndo` (`ui/toast.ts`) | `sonner` |
| Display | `Badge`, `Avatar`, `Markdown` | hand-rolled |

Three notes on that table:

- **`SegmentedControl` is hand-rolled, not a Radix ToggleGroup.** The screens' existing view switches are a `role="group"` of buttons with `aria-pressed`, and their tests query exactly that. A ToggleGroup renders radio semantics with roving focus; adopting it would have changed what a screen reader hears and broken those tests for no gain. Radix Tabs, ToggleGroup and Checkbox, named in the original decision, are still not installed: nothing uses them, and the sidebar sub-navigation (ADR-0063) replaced the in-page tabs.
- **The sheet variant of `Dialog` is a right-edge drawer, and a bottom sheet at 880px and below.** It shares one surface with the modal variant and `ConfirmDialog`.
- **A Radix modal driven controlled has no Trigger to return focus to**, so closing one left focus on `<body>`. `Dialog` and `ConfirmDialog` return focus to whatever had it when they opened (`ui/useRestoreFocus.ts`), including the trigger of a `Menu` whose item opened the dialog. Two cases are deliberate exceptions: when the opener no longer exists focus is left to Radix, and when the confirmed action has already put focus somewhere (a form that opens with its first field focused) it stays there.
- **A hand-rolled picker inside a `Dialog` or `Popover` is the layer on top of it.** `Combobox` and the other `usePopoverDismiss` popovers close on their own Escape and on a press elsewhere in the dialog; the dialog stands back for that one Escape (`popoverOpenWithin`) and closes on the next. A modal layer only suspends the dismissal of popovers it does not contain.

**The feedback rule.** Four situations, four answers, so the same event looks the same on every screen:

| Situation | Answer |
| --- | --- |
| A read failed and there is nothing to show | `ErrorState` in place of the content, with **Try again** (usually through `QueryBoundary`) |
| A mutation failed | `toast.error` with the reason |
| A save succeeded inside an editor that stays open | an inline status beside the Save button ("Saved", "Unsaved changes"), no toast |
| A success that removed something or navigated away | `toast.success`, or `toastUndo` when it can be taken back |

A failed read that still has data on screen (a background refetch) is not an error state: the data stays and the next refetch can succeed. A state that persists, such as a missing setup step, is an `Alert`, not a toast. A toast reports an event that has passed.

One exception to the second row: **a mutation that fails inside an open `Dialog` or sheet is reported with an inline `Alert` in that dialog, not a toast.** While a modal is open Radix hides everything outside it from assistive technology, and that includes the toast region, so a `toast.error` raised there is never announced. The dialog also stays open on a failure, which makes the error a state of the form the GM is still looking at.

While a retry started from **Try again** is in flight, `QueryBoundary` keeps the `ErrorState` in place with its button busy instead of going back to the skeleton, so the button that was pressed keeps keyboard focus.

**Token changes.** `tokens.css` is no longer a verbatim copy of the 2026-06-24 handoff, and the next handoff must take these back rather than overwrite them:

- `--text-subtle` is light-gray-80 (was marketing-gray-60, 3.6 to 4.4:1 on the app's surfaces; now 4.8:1 or better).
- `--arcane-fill` and `--arcane-fill-hover` (violet-60 and violet-70) fill anything that carries white text. White on `--arcane` is 4.15:1.
- `--border-control` and `--border-control-hover` edge inputs, selects and the switch track at 3:1 or better against the card and overlay surfaces. They are solid colours, computed as violet-20 over `--surface-card`, because an alpha border has a different contrast on every surface.
- A z-index ladder (`--z-sticky` 20, `--z-scrim` 55, `--z-drawer` 60, `--z-dropdown` 70, `--z-overlay` 90, `--z-modal` 91, `--z-popover` 100, `--z-tooltip` 110). Portalled floating surfaces (the Radix select list, popover, menu, tooltip) sit above the modal pair so a dropdown inside a dialog opens over it. `--z-dropdown` is for a panel that opens in place under its trigger (the `Combobox` list, the campaign switcher): on the page it stays below the modal pair, so a dialog opened while it is up covers it.
- `--page-gutter` (32px, 24px at 880 and below, 16px at 640 and below), the page widths, the control sizes and the focus-outline tokens.

`styles/tokens.test.ts` recomputes the WCAG ratios from the hex values, so a later palette change that drops below AA fails a test instead of shipping.

**Three breakpoints.** 1100px (two-column editors stack), 880px (the sidebar becomes a drawer, sheets dock to the bottom), 640px (phone gutters). They are documented in `tokens.css` and exported from `web/src/lib/breakpoints.ts`; a custom property cannot be used in a media query, so stylesheets repeat the numbers. Two leftovers remain: the topbar's phone squeeze in `components.css` keeps 480, and the screens' co-located CSS still uses 520, 720 and 900 in places. They move to the three as each is next touched.

**Focus, touch and forced colours.** Keyboard focus is a 2px outline on `:focus-visible`, not a box-shadow: a selected row's own box-shadow used to replace the ring, so focus disappeared on the item it was on. A rule that resets the outline has to name what shows focus instead; `styles/tokens.test.ts` keeps that list and fails on an unlisted `outline: none`. One `(pointer: coarse)` block gives small controls a 40px target. One `(forced-colors: active)` block restates, with outlines and system colours, what the theme otherwise says with fills and shadows.

**Root attributes (`data-reduce-motion` implemented; `data-accent`, `data-density` unbuilt).** The original text named density, accent and reduced motion as root attributes whose selectors flip token values. There is still one accent and one density (`data-accent` and `data-density` remain unbuilt). Reduced motion is honoured both automatically via `@media (prefers-reduced-motion: reduce)` and via the explicit `data-reduce-motion="true"` attribute on `<html>` (`web/src/lib/reducedMotion.ts`, toggled from the account menu and persisted in `localStorage`, #833), flipping the `--duration-*` tokens in `tokens.css` and disabling animations, transitions and smooth scrolling across the stylesheets.

## Amendment: declarative runtime theming, Light Mode, and wallpaper surfaces (2026-12-21, #871, ADR-0076)

ADR-0076 supersedes the unbuilt `data-accent` placeholder with a full declarative **Theme** architecture while preserving every structural constraint of this ADR:

- **Plain CSS tokens stay canonical.** Runtime theming does not introduce Tailwind, CSS-in-JS, or arbitrary CSS injection. Built-in **Arcane Dark** (`:root`) and **Arcane Light** (`:root[data-theme-mode="light"]`) live in `web/src/styles/tokens.css`; custom Tenant Themes apply derived semantic token values as inline CSS custom properties on `:root` (`document.documentElement`) together with `data-theme-mode="dark"|"light"` and `data-has-wallpaper="true"`.
- **Zero raw palette leaks outside `tokens.css`.** Component, layout, and screen stylesheets — plus TypeScript color tables (`Avatar.tsx`, `knowledgeVocab.ts`) — consume semantic tokens rather than raw `--color-*` palette steps or hardcoded violet `rgba(...)` literals (#872). Derived border, glow, gradient, and hover-tint tokens derive via `color-mix()` from semantic seeds so overriding seeds re-tints the entire UI cleanly.
- **Wallpaper layer and surface translucency.** When `data-has-wallpaper="true"` is active, authenticated surfaces (`.gx-sidebar`, `.gx-topbar`, `.gx-card`, overlays) step to calibrated translucent fills over a readability veil while keeping typography (self-hosted `/fonts`), layout geometry, breakpoints, the z-index ladder (`--z-*`), `:focus-visible` outlines, `forced-colors: active`, and `data-reduce-motion="true"` invariant (#873).
- **WCAG AA contrast stays machine-checked.** `web/src/styles/tokens.test.ts` expands to validate both built-in modes (**Arcane Dark** and **Arcane Light**) and shares its WCAG 2.x luminance/contrast math with the runtime Theme Engine's core-seed validation and derived-token clamping.
