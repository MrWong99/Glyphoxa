import { afterEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { toast } from "sonner";
import { Code, ConnectError } from "@connectrpc/connect";

import * as audioMod from "@/lib/audio";
import { stopReadAloud } from "@/lib/readAloud";
import { setVoiceApiClient, type ReadAloudResponse } from "@/lib/voiceApi";
import { ReadAloudButton } from "./ReadAloudButton";

describe("ReadAloudButton", () => {
  afterEach(() => {
    stopReadAloud();
    setVoiceApiClient(null);
    vi.restoreAllMocks();
  });

  it("transitions idle -> loading -> playing -> stopped on click (labeled variant)", async () => {
    let resolveFetch: (() => void) | undefined;
    let endPlayback: (() => void) | undefined;

    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async (_audio, _mime, opts) => {
      endPlayback = opts?.onEnded;
    });

    setVoiceApiClient({
      transcribeAudio: vi.fn(),
      readAloud: vi.fn(
        () =>
          new Promise<ReadAloudResponse>((resolve) => {
            resolveFetch = () =>
              resolve({
                audio: new Uint8Array([1, 2, 3]),
                contentType: "audio/wav",
                provider: "elevenlabs",
                durationMs: 700,
              });
          }),
      ),
    });

    render(<ReadAloudButton text="The tavern door creaks open." variant="labeled" />);
    const btn = screen.getByRole("button", { name: "Listen in browser" });
    fireEvent.click(btn);

    expect(screen.getByRole("button", { name: "Preparing audio…" })).toHaveAttribute(
      "aria-busy",
      "true",
    );

    resolveFetch?.();
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Stop listening" })).toHaveAttribute(
        "aria-pressed",
        "true",
      ),
    );

    // Clicking again stops playback.
    fireEvent.click(screen.getByRole("button", { name: "Stop listening" }));
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Listen in browser" })).toBeInTheDocument(),
    );
    expect(endPlayback).toBeDefined();
  });

  it("stops the first ReadAloudButton when a second button starts", async () => {
    vi.spyOn(audioMod, "playAudioBlob").mockImplementation(async () => {});
    setVoiceApiClient({
      transcribeAudio: vi.fn(),
      readAloud: vi.fn(async () => ({
        audio: new Uint8Array([1, 2]),
        contentType: "audio/wav",
        provider: "elevenlabs",
        durationMs: 400,
      })),
    });

    render(
      <div>
        <ReadAloudButton text="First" ariaLabel="Listen first" />
        <ReadAloudButton text="Second" ariaLabel="Listen second" />
      </div>,
    );

    fireEvent.click(screen.getByRole("button", { name: "Listen first" }));
    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Stop listening" })).toBeInTheDocument(),
    );

    fireEvent.click(screen.getByRole("button", { name: "Listen second" }));
    await waitFor(() => {
      expect(screen.getByRole("button", { name: "Listen first" })).toBeInTheDocument();
      expect(screen.getByRole("button", { name: "Stop listening" })).toBeInTheDocument();
    });
  });

  it("disables on blank text and surfaces errors via toast", async () => {
    const errorToast = vi.spyOn(toast, "error").mockImplementation(() => "1");
    setVoiceApiClient({
      transcribeAudio: vi.fn(),
      readAloud: vi.fn(async () => {
        throw new ConnectError("no tts", Code.FailedPrecondition);
      }),
    });

    const { rerender } = render(<ReadAloudButton text="   " variant="labeled" />);
    expect(screen.getByRole("button", { name: "Listen in browser" })).toBeDisabled();

    rerender(<ReadAloudButton text="Speak now" variant="labeled" />);
    fireEvent.click(screen.getByRole("button", { name: "Listen in browser" }));
    await waitFor(() =>
      expect(errorToast).toHaveBeenCalledWith("Text-to-speech is not configured for this table yet."),
    );
  });
});
