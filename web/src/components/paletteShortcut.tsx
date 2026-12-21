import { useI18n, type TFunc } from "@/i18n";

// Lightweight Ctrl/Cmd+K shortcut helpers split out of CommandPalette.tsx
// (#832) so AppShell renders the topbar search hint without pulling cmdk,
// Markdown, CreateCampaignForm, and @radix-ui/react-select into the initial
// shell bundle.

export function isApplePlatform(): boolean {
  if (typeof navigator === "undefined") return false;
  const uaData = (navigator as Navigator & { userAgentData?: { platform?: string } }).userAgentData;
  return /mac|iphone|ipad|ipod/i.test(uaData?.platform ?? navigator.platform ?? "");
}

/** The palette chord as text: "⌘K", "Ctrl+K" or, in German, "Strg+K". */
export function paletteShortcut(t: TFunc): string {
  return isApplePlatform() ? "⌘K" : `${t("palette.keyCtrl")}+K`;
}

/** The palette chord as a key-cap chip, for the topbar's search button. */
export function PaletteShortcut({ className = "", decorative = false }: { className?: string; decorative?: boolean }) {
  const { t } = useI18n();
  return (
    <kbd
      className={className ? `gx-palette-kbd ${className}` : "gx-palette-kbd"}
      // decorative: the control it sits in already states the chord
      // (aria-keyshortcuts), so the key cap stays out of its accessible name.
      aria-hidden={decorative || undefined}
    >
      {paletteShortcut(t)}
    </kbd>
  );
}
