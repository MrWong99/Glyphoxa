import { act, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it } from "vitest";

import {
  BUILTIN_THEME_COLORS,
  DEFAULT_THEME_MODE,
  applyThemeMode,
  getThemeMode,
  initThemeMode,
  useThemeMode,
} from "./mode";

function metaContent(name: string): string | null {
  return document.head.querySelector(`meta[name="${name}"]`)?.getAttribute("content") ?? null;
}

function ModeProbe() {
  const mode = useThemeMode();
  return <output data-testid="mode">{mode}</output>;
}

describe("theme mode synchronization", () => {
  beforeEach(() => {
    delete document.documentElement.dataset.themeMode;
    document.documentElement.style.removeProperty("--surface-base");
    document.head.querySelectorAll('meta[name="color-scheme"], meta[name="theme-color"]').forEach((el) => el.remove());
  });

  afterEach(() => {
    delete document.documentElement.dataset.themeMode;
    document.documentElement.style.removeProperty("--surface-base");
  });

  it("defaults to dark (Arcane Dark) when unset", () => {
    expect(getThemeMode()).toBe(DEFAULT_THEME_MODE);
    expect(initThemeMode()).toBe("dark");
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    expect(metaContent("color-scheme")).toBe("dark");
    expect(metaContent("theme-color")).toBe(BUILTIN_THEME_COLORS.dark);
  });

  it("updates html dataset and meta tags when switching between light and dark", () => {
    applyThemeMode("light");
    expect(document.documentElement.dataset.themeMode).toBe("light");
    expect(metaContent("color-scheme")).toBe("light");
    expect(metaContent("theme-color")).toBe(BUILTIN_THEME_COLORS.light);

    applyThemeMode("dark");
    expect(document.documentElement.dataset.themeMode).toBe("dark");
    expect(metaContent("color-scheme")).toBe("dark");
    expect(metaContent("theme-color")).toBe(BUILTIN_THEME_COLORS.dark);
  });

  it("reuses existing meta tags rather than duplicating them", () => {
    const scheme = document.createElement("meta");
    scheme.setAttribute("name", "color-scheme");
    scheme.setAttribute("content", "dark light");
    document.head.appendChild(scheme);

    const color = document.createElement("meta");
    color.setAttribute("name", "theme-color");
    color.setAttribute("content", "#1d1133");
    document.head.appendChild(color);

    applyThemeMode("light");
    expect(document.head.querySelectorAll('meta[name="color-scheme"]')).toHaveLength(1);
    expect(document.head.querySelectorAll('meta[name="theme-color"]')).toHaveLength(1);
    expect(metaContent("color-scheme")).toBe("light");
    expect(metaContent("theme-color")).toBe(BUILTIN_THEME_COLORS.light);
  });

  it("accepts an explicit themeColor override for custom themes", () => {
    applyThemeMode("dark", { themeColor: "#121a21" });
    expect(metaContent("theme-color")).toBe("#121a21");
  });

  it("reads computed --surface-base when set on the document root", () => {
    document.documentElement.style.setProperty("--surface-base", "#faf6ee");
    applyThemeMode("light");
    expect(metaContent("theme-color")).toBe("#faf6ee");
  });

  it("keeps React useThemeMode subscribers synchronized with mode changes", () => {
    render(<ModeProbe />);
    expect(screen.getByTestId("mode")).toHaveTextContent("dark");

    act(() => {
      applyThemeMode("light");
    });
    expect(screen.getByTestId("mode")).toHaveTextContent("light");

    act(() => {
      applyThemeMode("dark");
    });
    expect(screen.getByTestId("mode")).toHaveTextContent("dark");
  });
});
