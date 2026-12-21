import { render } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { Avatar } from "./Avatar";

describe("Avatar", () => {
  it("uses semantic --avatar-bg-* tokens for deterministic initials backgrounds", () => {
    const { container } = render(<Avatar name="Sora Vance" />);
    const el = container.querySelector<HTMLElement>(".gx-avatar");
    expect(el).not.toBeNull();
    expect(el?.textContent).toBe("SV");
    expect(el?.style.background).toMatch(/^var\(--avatar-bg-[1-6]\)$/);
  });

  it("omits inline gradient background when an image src is provided", () => {
    const { container } = render(<Avatar name="Sora Vance" src="/portrait.webp" />);
    const el = container.querySelector<HTMLElement>(".gx-avatar");
    expect(el?.style.background).toBe("");
    expect(el?.querySelector("img")).toHaveAttribute("src", "/portrait.webp");
  });
});
