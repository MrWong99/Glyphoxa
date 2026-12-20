# Provider usage metering: event shape, labels, and estimate fallbacks

Implementing #127 (E6, under the ADR-0004 amendment and ADR-0042) required deciding how usage figures travel from provider adapters to counters, what the Prometheus label shape is, and what happens when a provider reports no usage. The operator delegated these decisions to the implementation run (2026-07-07); this ADR records them.

## What this decides

- **Usage rides a new additive `EventUsage` stream event** (`llm.StreamEvent` gains a `Usage{InputTokens, OutputTokens}` field), not a mutated `EventDone`. Old cassettes never contain the event, so they replay unchanged (ADR-0021); consumers already drain streams to close.
- **StageRecorder gains three usage methods** — `LLMTokens(provider, model, in, out)`, `TTSCharacters(provider, chars)`, `STTAudioSeconds(provider, d)`. The `model` parameter exists for the spend meter (ADR-0046 prices per model); **Prometheus drops it** — model is never a label. New series: `glyphoxa_voice_llm_tokens_total{provider, direction=input|output}` (direction is required: Groq prices directions differently), `glyphoxa_voice_tts_characters_total{provider}`, `glyphoxa_voice_stt_audio_seconds_total{provider}`. Bounded labels per ADR-0032.
- **Estimate fallbacks (documented, tested, never zero):** LLM without reported usage → `ceil(chars/4)` per direction over the sent/received text; TTS → `utf8.RuneCountInString(sentence)` on accepted request (ElevenLabs bills submitted characters; counted even if later barged); STT → summed frame durations — batch: submitted audio length; streaming: voiced+pre-roll duration accumulated per utterance, recorded at end-utterance regardless of commit outcome (audio sent is audio billed; a batch fallback after a failed commit truthfully double-records, since both calls billed).
- **`include_usage` is preset-gated in openaicompat**: on for Groq and OpenAI presets, off for Gemini until verified — a gateway that rejects `stream_options` would 400 every turn. The trailing usage chunk arrives with empty `choices`; capture happens before the empty-choices skip guard.
- **Capture is inline at the call sites** (atomic counter adds, nanoseconds); no deferral machinery. Usage capture never blocks or fails a turn. Error/barge paths record provider-reported usage if received, otherwise nothing.

## Considered and rejected

- **Usage on `EventDone`** — mutating an existing event's semantics risks ordering assumptions in consumers and cassette drift.
- **Model as a Prometheus label** — unbounded-ish cardinality for no dashboard need; the spend meter is the only consumer of model granularity.
- **Deferred/batched usage recording** — complexity without measurable hot-path win.

## Relationship to other ADRs

ADR-0004 (amendment 2026-07-04 defines the metering mandate), ADR-0042 (STT duration cost), ADR-0032 (label bounds), ADR-0021 (additive event, cassette stability), ADR-0046 (spend meter consumes these capture points).

## Amendment: a turn barged during playback is metered in full (2026-11-20)

"Error/barge paths record provider-reported usage if received, otherwise
nothing" is unchanged, but what reaches that path changed. The Agent turn used
to read the provider stream in lockstep with playback, so a turn barged or
superseded while it was being *spoken* was still parked mid-stream, never read
the trailing usage chunk, and recorded nothing — although the provider had
generated, and billed, the whole reply. Generation is now drained independently
of playback (ADR-0012 amendment of the same date), so such a turn's round
completes normally and its reported usage is metered like any other. The
"otherwise nothing" branch is left for a turn cut while the provider was still
generating: the request is cancelled, no usage chunk is sent, and none is
invented.

## Amendment: TTS capture carries the model (2026-11-22, #702)

`TTSCharacters(provider, chars)` becomes `TTSCharacters(provider, model, chars)`,
mirroring `LLMTokens`: ElevenLabs bills `eleven_v4_turbo` at about half the
credits per character of `eleven_v3` (ADR-0023 amendment of the same date), so
the spend meter (ADR-0046) prices TTS per (provider, model) and the Usage Ledger
row records the model. **Prometheus still drops it** — model is never a label.
Every `StageRecorder` and `UsageSink` implementer takes the three-argument form;
a TTS ledger row written before this amendment has an empty model.

## Amendment: a zero-audio or pump-failed sentence stays metered (2026-12-02, #690; amended 2026-12-20, #761)

A sentence whose synthesis ends without producing any audio chunk (`tts.ErrNoAudio`,
signalled by the wire tee — ADR-0012 amendment of the same date), or whose audio
chunks the playback pump drained without reaching the wire (`tts.ErrPlaybackFailed`,
#761), keeps its `TTSCharacters` count: characters are counted on the accepted
request, the same rule as a barged sentence, and it additionally counts as a TTS
provider error. The tenant-visible Usage Ledger charge (ADR-0054) for an unheard
sentence is deliberate — ElevenLabs bills submitted characters, so refunding it
would under-report platform cost. It is bounded per sentence and scoped to the
sentence's own tenant; no cross-tenant effect.

## Amendment: the Butler's web search has its own capture point (2026-12-10, ADR-0071)

A web search is a paid provider call made **inside a Tool**, not by the LLM adapter of the turn, so the turn's own usage capture never sees it. `websearch.Service` captures it itself, on the Voice Session's recorder taken from the call's context (the same tee the turn uses, so Prometheus, the spend meter and the Usage Ledger all see it):

- the sub-request's tokens, under the **request** model constant rather than the response's `model` string;
- the number of searches, as a count in the output-token column under the model `web_search`, the way an image is one unit under its model.

A search that timed out or was cancelled after the request was sent records one search and no tokens: the usage block never arrived, but the search was run. A search with no metering on its context is refused rather than run unmetered.
