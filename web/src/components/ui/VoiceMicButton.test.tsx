import { useState } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { toast } from "sonner";

import { Code, ConnectError } from "@connectrpc/connect";
import { ChipInput } from "@/components/ui/ChipInput";
import { Input, shouldOfferVoiceInput } from "@/components/ui/Input";
import { Textarea } from "@/components/ui/Textarea";
import {
  VoiceRecorderError,
  setAudioRecorderFactory,
  type AudioRecorderCallbacks,
  type RecordedAudio,
} from "@/lib/audioRecorder";
import { setVoiceApiClient } from "@/lib/voiceApi";

function installFakeRecorder(recorded: RecordedAudio = {
  audio: new Uint8Array([1, 2, 3, 4]),
  durationMs: 1200,
  peakLevel: 0.4,
}) {
  const cancelSpy = vi.fn();
  const stopSpy = vi.fn(async () => recorded);
  let lastCallbacks: AudioRecorderCallbacks | undefined;

  setAudioRecorderFactory(async (callbacks) => {
    lastCallbacks = callbacks;
    return {
      stop: stopSpy,
      cancel: cancelSpy,
    };
  });

  return {
    cancelSpy,
    stopSpy,
    getCallbacks: () => lastCallbacks,
  };
}

describe("Input auto-exclusion rules for voice dictation", () => {
  it("excludes password, numeric, url, email, date, disabled, readOnly, and voiceInput={false}", () => {
    expect(shouldOfferVoiceInput({ type: "text" })).toBe(true);
    expect(shouldOfferVoiceInput({ type: "search" })).toBe(true);
    expect(shouldOfferVoiceInput({})).toBe(true);

    for (const type of ["password", "number", "email", "url", "tel", "date", "time", "color", "file", "hidden"]) {
      expect(shouldOfferVoiceInput({ type }), `type=${type}`).toBe(false);
    }
    expect(shouldOfferVoiceInput({ inputMode: "numeric" })).toBe(false);
    expect(shouldOfferVoiceInput({ inputMode: "decimal" })).toBe(false);
    expect(shouldOfferVoiceInput({ disabled: true })).toBe(false);
    expect(shouldOfferVoiceInput({ readOnly: true })).toBe(false);
    expect(shouldOfferVoiceInput({ voiceInput: false })).toBe(false);
  });

  it("renders a mic button on text/search Input and omits it on password/numeric/opted-out Input", () => {
    const { rerender } = render(<Input aria-label="Name" value="" onChange={() => {}} />);
    expect(screen.getByRole("button", { name: "Dictate with microphone" })).toBeInTheDocument();

    rerender(<Input aria-label="API Key" type="password" value="" onChange={() => {}} />);
    expect(screen.queryByRole("button", { name: "Dictate with microphone" })).not.toBeInTheDocument();

    rerender(<Input aria-label="Snowflake" inputMode="numeric" value="" onChange={() => {}} />);
    expect(screen.queryByRole("button", { name: "Dictate with microphone" })).not.toBeInTheDocument();

    rerender(<Input aria-label="Dice" voiceInput={false} value="" onChange={() => {}} />);
    expect(screen.queryByRole("button", { name: "Dictate with microphone" })).not.toBeInTheDocument();
  });
});

describe("VoiceMicButton dictation flows", () => {
  afterEach(() => {
    setAudioRecorderFactory(null);
    setVoiceApiClient(null);
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  it("toggles recording on click and inserts transcript into a controlled Input", async () => {
    const rec = installFakeRecorder();
    const transcribeSpy = vi.fn(async () => ({
      text: "The Sunless Citadel",
      language: "en",
      provider: "elevenlabs",
      durationMs: 1200,
    }));
    setVoiceApiClient({ transcribeAudio: transcribeSpy, readAloud: vi.fn() });

    function Form() {
      const [name, setName] = useState("Campaign:");
      return <Input aria-label="Campaign name" value={name} onChange={(e) => setName(e.target.value)} />;
    }

    render(<Form />);
    const mic = screen.getByRole("button", { name: "Dictate with microphone" });
    fireEvent.click(mic);

    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Stop dictating" })).toHaveAttribute(
        "aria-pressed",
        "true",
      ),
    );

    fireEvent.click(screen.getByRole("button", { name: "Stop dictating" }));

    await waitFor(() =>
      expect((screen.getByLabelText("Campaign name") as HTMLInputElement).value).toBe(
        "Campaign: The Sunless Citadel",
      ),
    );
    expect(rec.stopSpy).toHaveBeenCalledTimes(1);
    expect(transcribeSpy).toHaveBeenCalledTimes(1);
  });

  it("supports hold-to-talk (pointerdown >= 250ms then pointerup) on Textarea", async () => {
    vi.useFakeTimers();
    const rec = installFakeRecorder();
    setVoiceApiClient({
      transcribeAudio: vi.fn(async () => ({
        text: "He guards the northern gate.",
        language: "en",
        provider: "elevenlabs",
        durationMs: 900,
      })),
      readAloud: vi.fn(),
    });

    function Notes() {
      const [text, setText] = useState("");
      return <Textarea aria-label="Notes" value={text} onChange={(e) => setText(e.target.value)} />;
    }

    render(<Notes />);
    const mic = screen.getByRole("button", { name: "Dictate with microphone" });
    fireEvent.pointerDown(mic, { pointerType: "mouse", button: 0 });
    await act(async () => {
      vi.advanceTimersByTime(300);
      await Promise.resolve();
    });
    expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument();

    await act(async () => {
      fireEvent.pointerUp(mic);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(rec.stopSpy).toHaveBeenCalledTimes(1);
    expect((screen.getByLabelText("Notes") as HTMLTextAreaElement).value).toBe(
      "He guards the northern gate.",
    );
  });

  it("cancels recording on Escape without calling transcribeAudio", async () => {
    const rec = installFakeRecorder();
    const transcribeSpy = vi.fn();
    setVoiceApiClient({ transcribeAudio: transcribeSpy, readAloud: vi.fn() });

    render(<Input aria-label="Search" value="" onChange={() => {}} />);
    fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument());

    fireEvent.keyDown(window, { key: "Escape" });

    await waitFor(() =>
      expect(screen.getByRole("button", { name: "Dictate with microphone" })).toBeInTheDocument(),
    );
    expect(rec.cancelSpy).toHaveBeenCalledTimes(1);
    expect(transcribeSpy).not.toHaveBeenCalled();
  });

  it("splits comma-separated dictation into chips in ChipInput", async () => {
    installFakeRecorder();
    setVoiceApiClient({
      transcribeAudio: vi.fn(async () => ({
        text: "blacksmith, tavern keeper, dwarf",
        language: "en",
        provider: "elevenlabs",
        durationMs: 1000,
      })),
      readAloud: vi.fn(),
    });

    function Tags() {
      const [values, setValues] = useState<string[]>([]);
      return <ChipInput aria-label="Aliases" values={values} onChange={setValues} />;
    }

    render(<Tags />);
    fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Stop dictating" }));

    await waitFor(() => {
      expect(screen.getByText("blacksmith")).toBeInTheDocument();
      expect(screen.getByText("tavern keeper")).toBeInTheDocument();
      expect(screen.getByText("dwarf")).toBeInTheDocument();
    });
  });

  it("surfaces permission denied and server precondition errors cleanly", async () => {
    const errorToast = vi.spyOn(toast, "error").mockImplementation(() => "1");
    setAudioRecorderFactory(async () => {
      throw new VoiceRecorderError("permission_denied");
    });

    render(<Input aria-label="Field" value="" onChange={() => {}} />);
    fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));

    await waitFor(() =>
      expect(errorToast).toHaveBeenCalledWith(
        "Microphone access was denied. Allow microphone access in your browser settings.",
      ),
    );

    installFakeRecorder();
    setVoiceApiClient({
      transcribeAudio: vi.fn(async () => {
        throw new ConnectError("stt missing", Code.FailedPrecondition);
      }),
      readAloud: vi.fn(),
    });

    fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument());
    fireEvent.click(screen.getByRole("button", { name: "Stop dictating" }));

    await waitFor(() =>
      expect(errorToast).toHaveBeenCalledWith("Speech-to-text is not configured for this table yet."),
    );
  });

  it("releases hold-to-talk when pointerup occurs outside the button without swallowing the next click", async () => {
    vi.useFakeTimers();
    const rec = installFakeRecorder();
    setVoiceApiClient({
      transcribeAudio: vi.fn(async () => ({
        text: "Released outside",
        language: "en",
        provider: "elevenlabs",
        durationMs: 500,
      })),
      readAloud: vi.fn(),
    });

    render(<Input aria-label="Outside" value="" onChange={() => {}} />);
    const mic = screen.getByRole("button", { name: "Dictate with microphone" });
    fireEvent.pointerDown(mic, { pointerType: "mouse", button: 0, pointerId: 1 });
    await act(async () => {
      vi.advanceTimersByTime(300);
      await Promise.resolve();
    });
    expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument();

    // Pointer drifts outside button and releases on document.body.
    await act(async () => {
      fireEvent.pointerUp(document.body, { pointerId: 1 });
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(rec.stopSpy).toHaveBeenCalledTimes(1);

    // Subsequent ordinary click immediately starts a new recording (not swallowed).
    await act(async () => {
      fireEvent.click(screen.getByRole("button", { name: "Dictate with microphone" }));
      await Promise.resolve();
    });
    expect(screen.getByRole("button", { name: "Stop dictating" })).toBeInTheDocument();
  });

  it("cancels an earlier active dictation when a second VoiceMicButton starts", async () => {
    const cancelSpies: Array<ReturnType<typeof vi.fn>> = [];
    setAudioRecorderFactory(async () => {
      const cancelSpy = vi.fn();
      cancelSpies.push(cancelSpy);
      return {
        stop: vi.fn(async () => ({ audio: new Uint8Array([1, 2]), durationMs: 300, peakLevel: 0.4 })),
        cancel: cancelSpy,
      };
    });
    setVoiceApiClient({ transcribeAudio: vi.fn(), readAloud: vi.fn() });

    render(
      <div>
        <Input aria-label="First" value="" onChange={() => {}} />
        <Input aria-label="Second" value="" onChange={() => {}} />
      </div>,
    );
    const mics = screen.getAllByRole("button", { name: "Dictate with microphone" });
    fireEvent.click(mics[0]);
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Stop dictating" })).toHaveLength(1));

    // Clicking the second mic cancels the first session before starting the second.
    fireEvent.click(mics[1]);
    await waitFor(() => expect(cancelSpies[0]).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.getAllByRole("button", { name: "Stop dictating" })).toHaveLength(1));
  });
});
