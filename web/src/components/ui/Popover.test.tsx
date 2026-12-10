import { useRef, useState } from "react";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";

import { Button } from "./Button";
import { Combobox } from "./Combobox";
import { Popover, PopoverClose } from "./Popover";
import { usePopoverDismiss } from "./usePopoverDismiss";

function Filter({ onOpenChange }: { onOpenChange?: (open: boolean) => void }) {
  return (
    <Popover
      label="Filter entries"
      trigger={<Button variant="secondary">Filter</Button>}
      onOpenChange={onOpenChange}
    >
      <label>
        Tag <input aria-label="Tag" />
      </label>
      <PopoverClose>
        <Button size="sm">Done</Button>
      </PopoverClose>
    </Popover>
  );
}

describe("Popover", () => {
  it("opens from its trigger, which announces the expanded state", () => {
    render(<Filter />);
    const trigger = screen.getByRole("button", { name: "Filter" });
    expect(trigger).toHaveAttribute("aria-expanded", "false");
    expect(screen.queryByRole("dialog")).toBeNull();

    fireEvent.click(trigger);
    expect(trigger).toHaveAttribute("aria-expanded", "true");
    const panel = screen.getByRole("dialog", { name: "Filter entries" });
    expect(trigger).toHaveAttribute("aria-controls", panel.id);
  });

  it("is keyboard operable: focus moves in, Escape closes and focus returns", async () => {
    const onOpenChange = vi.fn();
    render(<Filter onOpenChange={onOpenChange} />);
    const trigger = screen.getByRole("button", { name: "Filter" });
    act(() => trigger.focus());
    // Enter and Space on a button are a click.
    fireEvent.click(trigger);

    const field = screen.getByRole("textbox", { name: "Tag" });
    await waitFor(() => expect(field).toHaveFocus());

    fireEvent.keyDown(field, { key: "Escape" });
    expect(onOpenChange).toHaveBeenLastCalledWith(false);
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => expect(trigger).toHaveFocus());
  });

  it("closes from a PopoverClose inside it", () => {
    render(<Filter />);
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("does not make the page behind it inert", () => {
    render(
      <>
        <button>elsewhere</button>
        <Filter />
      </>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    expect(screen.getByRole("button", { name: "elsewhere" })).toBeInTheDocument();
  });

  // A Radix Popover's panel is role=dialog + data-state=open, exactly what
  // usePopoverDismiss reads as a MODAL layer. It is not one: a hand-rolled
  // popover elsewhere on the page must keep closing on outside clicks.
  it("is not mistaken for a modal layer by usePopoverDismiss", () => {
    function HandRolled() {
      const ref = useRef<HTMLDivElement>(null);
      const [open, setOpen] = useState(true);
      usePopoverDismiss(ref, open, () => setOpen(false));
      return <div ref={ref}>{open && <p>hand-rolled open</p>}</div>;
    }
    render(
      <>
        <HandRolled />
        <button>elsewhere</button>
        <Filter />
      </>,
    );
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    expect(screen.getByRole("dialog", { name: "Filter entries" })).toBeInTheDocument();

    // A press inside the portalled panel is not "outside" the other popover …
    fireEvent.mouseDown(screen.getByRole("textbox", { name: "Tag" }));
    expect(screen.getByText("hand-rolled open")).toBeInTheDocument();
    // … and a press on the page still dismisses it while the panel is up.
    fireEvent.mouseDown(screen.getByRole("button", { name: "elsewhere" }));
    expect(screen.queryByText("hand-rolled open")).toBeNull();
  });

  // A hand-rolled picker INSIDE the panel is the layer on top of it.
  describe("with a Combobox inside", () => {
    function FilterWithPicker({ onOpenChange }: { onOpenChange: (open: boolean) => void }) {
      return (
        <Popover label="Filter entries" trigger={<Button>Filter</Button>} onOpenChange={onOpenChange}>
          <input aria-label="Tag" />
          <Combobox label="Kind" options={[{ value: "npc", label: "NPC" }]} />
        </Popover>
      );
    }

    function openBoth() {
      fireEvent.click(screen.getByRole("button", { name: "Filter" }));
      fireEvent.click(screen.getByRole("button", { name: "Kind" }));
      expect(screen.getByRole("option", { name: "NPC" })).toBeInTheDocument();
    }

    it("Escape closes the list first, then the panel", () => {
      const onOpenChange = vi.fn();
      render(<FilterWithPicker onOpenChange={onOpenChange} />);
      openBoth();
      onOpenChange.mockClear();

      fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
      expect(screen.queryByRole("option")).toBeNull();
      expect(onOpenChange).not.toHaveBeenCalled();
      expect(screen.getByRole("dialog", { name: "Filter entries" })).toBeInTheDocument();

      fireEvent.keyDown(document.activeElement ?? document.body, { key: "Escape" });
      expect(onOpenChange).toHaveBeenLastCalledWith(false);
    });

    it("a press elsewhere in the panel closes the list", () => {
      const onOpenChange = vi.fn();
      render(<FilterWithPicker onOpenChange={onOpenChange} />);
      openBoth();
      onOpenChange.mockClear();

      fireEvent.mouseDown(screen.getByRole("textbox", { name: "Tag" }));
      expect(screen.queryByRole("option")).toBeNull();
      expect(onOpenChange).not.toHaveBeenCalled();
    });
  });
});

describe("Popover onCloseAutoFocus", () => {
  // A panel opened from somewhere other than its trigger (the Action bar opens
  // a form from its typed line) sends focus back there instead.
  it("lets the caller send focus somewhere else than the trigger as the panel closes", async () => {
    function Panel() {
      const origin = useRef<HTMLInputElement>(null);
      return (
        <>
          <input aria-label="Line" ref={origin} />
          <Popover
            label="Filter entries"
            trigger={<Button variant="secondary">Filter</Button>}
            onCloseAutoFocus={(event) => {
              event.preventDefault();
              origin.current?.focus();
            }}
          >
            <input aria-label="Tag" />
          </Popover>
        </>
      );
    }
    render(<Panel />);
    fireEvent.click(screen.getByRole("button", { name: "Filter" }));
    const field = screen.getByRole("textbox", { name: "Tag" });
    await waitFor(() => expect(field).toHaveFocus());
    fireEvent.keyDown(field, { key: "Escape" });
    await waitFor(() => expect(screen.getByRole("textbox", { name: "Line" })).toHaveFocus());
  });
});
