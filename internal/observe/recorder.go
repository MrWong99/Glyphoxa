// Package observe holds Glyphoxa's observability seam: the orchestrator-side
// metric contract (this file) and, in sibling files, the filtering slog.Handler
// that tames the disgo DAVE/codec noise (A1) and the Prometheus adapter that
// implements the recorders (A2, task #3).
//
// Two recording surfaces, deliberately split by where the number is born:
//
//   - pkg/voice's [voice.MetricsRecorder] carries the voice-plumbing counters
//     pkg/voice emits by direct call on the hot path (frame drops, undecodable
//     frames, playback, the session-count gauge, barge cancels).
//   - [StageRecorder] (here) carries the per-stage / per-turn latency histograms
//     and the provider-call counters. The latency spans are derived by a sibling
//     subscriber off the voiceevent bus (out of the hot path) from the [At:]
//     timestamps the events already carry; the provider counters are recorded by
//     the provider adapters directly, because the voiceevent taxonomy stops at
//     vad/stt/address/tts/barge and has no "provider call" event to subscribe to.
//
// Per ADR-0032 §2.1 the only labels that ever reach a series are bounded enums:
// agent_role (butler|character), provider, stage, outcome, round_index,
// had_tool_call. guild/agent_id/turn_id/tenant_id/campaign_id are NEVER labels —
// turn_id is a log/exemplar correlation id only. The Prometheus adapter (task #3)
// is the single implementation; the no-op default ([Discard]) keeps call sites
// nil-check-free, matching pkg/voice's discardMetrics convention.
package observe

import (
	"context"
	"time"
)

// CallOutcome classifies a provider call's terminal state from its error and the
// call ctx, so the STT, TTS and LLM stages record [StageRecorder.ProviderCall]
// with one shared rule: a nil err is [OutcomeOK]; a [context.Canceled] call ctx is
// [OutcomeCanceled] (a caller-driven barge-in / supersede, NOT a vendor fault); a
// [context.DeadlineExceeded] call ctx is [OutcomeTimeout] (a fault); any other
// error is a vendor [OutcomeError] (a fault). The ctx state is checked before the
// err's own type because a cancelled/expired ctx is the authoritative reason the
// call ended even when the adapter surfaces its own wrapped error.
func CallOutcome(ctx context.Context, err error) Outcome {
	if err == nil {
		return OutcomeOK
	}
	switch ctx.Err() {
	case context.Canceled:
		return OutcomeCanceled
	case context.DeadlineExceeded:
		return OutcomeTimeout
	default:
		return OutcomeError
	}
}

// IsFault reports whether an outcome should increment provider_errors: a vendor
// [OutcomeError] or a [OutcomeTimeout], but never [OutcomeOK] or the caller-driven
// [OutcomeCanceled] (a barge-in / supersede is not a provider fault, so it must not
// inflate the error-ratio). The three provider stages gate ProviderError on this.
func (o Outcome) IsFault() bool {
	return o == OutcomeError || o == OutcomeTimeout
}

// AgentRole is the bounded role label substituted for the unbounded agent_id /
// guild on every stage histogram (ADR-0032 §2.1). Exactly three values reach a
// series; anything else collapses to the empty role and is treated as unknown.
type AgentRole string

const (
	// RoleButler is the Tenant's default Butler route.
	RoleButler AgentRole = "butler"
	// RoleCharacter is any Campaign Character NPC (Bart et al.) — a single
	// bounded label value, never the per-NPC agent_id.
	RoleCharacter AgentRole = "character"
	// RoleStandIn is any Stand-in (ADR-0066): a Player Character voiced while its
	// player is away. Not an Agent Role (CONTEXT.md), but its turns ride the same
	// pipeline, so they get their own bounded label value.
	RoleStandIn AgentRole = "standin"
)

// Provider is the bounded provider label on stage/provider-call metrics.
type Provider string

const (
	ProviderElevenLabs Provider = "elevenlabs"
	ProviderOpenAI     Provider = "openai"
	ProviderGemini     Provider = "gemini"
	ProviderAnthropic  Provider = "anthropic"
	ProviderGroq       Provider = "groq"
	// ProviderOllama is the local embeddings default (ADR-0011); it reaches the
	// spend estimate path (#591 query-embed pricing), not a Prometheus series —
	// the ADR-0045 usage trio carries no embeddings kind.
	ProviderOllama Provider = "ollama"
)

// Stage is the bounded stage label on the provider-call counters (which stage of
// the turn issued the vendor call). It mirrors the per-stage histogram family so
// a provider error can be attributed to the stage it broke.
type Stage string

const (
	StageSTT Stage = "stt"
	StageLLM Stage = "llm"
	StageTTS Stage = "tts"
	// StageWebSearch is the Butler's web search (ADR-0071): one count per search
	// sub-request, so a failing or slow Search Backend is visible on the same
	// provider-call counters as the three pipeline stages.
	StageWebSearch Stage = "web_search"
)

// Outcome is the bounded result label on ProviderCall.
type Outcome string

const (
	OutcomeOK      Outcome = "ok"
	OutcomeError   Outcome = "error"
	OutcomeTimeout Outcome = "timeout"
	// OutcomeCanceled is a caller-driven cancel (a barge-in / supersede cutting the
	// call's ctx), distinct from a vendor error or a timeout: it counts the call but
	// is NOT a provider fault (see [Outcome.IsFault]). A bounded enum value per
	// ADR-0032.
	OutcomeCanceled Outcome = "canceled"
)

// TurnOutcome is the bounded result label on the turn-lifecycle counter
// (glyphoxa_voice_turn_total). It is the survivorship counterpart to
// response_latency: that histogram records ONLY turns that reached first audio,
// so a turn cancelled / errored / abandoned before audio emits no sample and is
// invisible. This counter records EVERY turn's terminal state, so the
// failed/abandoned rate — the headline operational signal for a real-time voice
// product — is observable next to the survivor latency (ADR-0032; latency
// investigation root cause #3).
type TurnOutcome string

const (
	// TurnFirstAudio: the turn reached first audio (it also recorded a
	// response_latency sample). The success state.
	TurnFirstAudio TurnOutcome = "first_audio"
	// TurnAbandoned: the turn opened (STTFinal) but never reached first audio and
	// was reaped by the TTL sweep — cancelled (barge/supersede), errored in TTS, or
	// never synthesized. These are the turns the survivorship-biased
	// response_latency cannot see.
	TurnAbandoned TurnOutcome = "abandoned"
	// TurnYielded: a late segment of one VAD-over-split utterance that the floor's
	// coalesce grace window folded into the turn already speaking (root cause #2).
	// It was never spoken — distinct from abandoned so the over-split rate (and the
	// dropped-text residual) is observable on its own.
	TurnYielded TurnOutcome = "yielded"
	// TurnTextDelivered: a Butler turn delivered as TEXT to the voice channel chat
	// (#299) — no TTS, so no first audio and no response_latency sample, yet a
	// SUCCESS. Distinct from first_audio (never reached the wire) and from abandoned
	// (it DID deliver its whole answer), so voiceless/long Butler replies do not
	// pollute the abandoned rate.
	TurnTextDelivered TurnOutcome = "text_delivered"
	// TurnUnaddressed: the utterance opened (STTFinal) but the Address Detector
	// routed it to no Agent (ordinary table talk, Butler GM-gate drop, or an empty
	// noise-burst final). Closed immediately at routing (#748) so table talk never
	// waits for the TTL sweep or pollutes abandoned/no_first_audio.
	TurnUnaddressed TurnOutcome = "unaddressed"
)

// TurnReason is the bounded sub-reason label on the turn-lifecycle counter,
// narrowing WHY a turn ended in its outcome. Kept deliberately small (ADR-0032
// cardinality): each value is published by the seam that knows the cause (the
// orchestrator's BargeIn / Replier via [voiceevent.TurnEnded]); only a turn that
// vanishes with no signal at all falls back to the coarse no_first_audio.
type TurnReason string

const (
	// ReasonNone is the no-further-detail reason (the success path).
	ReasonNone TurnReason = "none"
	// ReasonNoFirstAudio: reaped by the TTL sweep without ever emitting first audio
	// AND with no turn-end signal — the coarse fallback for a turn that simply
	// vanished (the precise reasons below cover turns that ended for a known cause).
	ReasonNoFirstAudio TurnReason = "no_first_audio"
	// ReasonSupersessionGrace: the yielded outcome's reason — the floor's
	// same-utterance coalesce window folded this late segment into the in-flight
	// turn (it did not supersede it).
	ReasonSupersessionGrace TurnReason = "supersession_grace"
	// ReasonBarge: the turn was cut by a confirmed human barge-in before audio.
	ReasonBarge TurnReason = "barge"
	// ReasonSuperseded: a different-target route took the floor and cut this turn
	// mid-flight before audio (#443, ADR-0038 designed supersession) — distinct
	// from ReasonSupersessionGrace (the yielded outcome's same-target coalesce
	// fold) and from ReasonBarge (a human interruption).
	ReasonSuperseded TurnReason = "superseded"
	// ReasonTTSError: the turn's TTS synthesis failed (a real provider/synth error,
	// not a context cancel).
	ReasonTTSError TurnReason = "tts_error"
	// ReasonProviderError: the reply producer (LLM round / tool loop) failed before
	// the turn could produce audio.
	ReasonProviderError TurnReason = "provider_error"
	// ReasonMute: a GM muted the Agent, cutting its turn (#211) — distinct from
	// ReasonBarge (human interruption), so a mute does not collapse into
	// no_first_audio.
	ReasonMute TurnReason = "mute"
	// ReasonSpendCap: the session's estimated spend crossed the soft cap, so the
	// replier refused this NEW turn before it opened (#130) — a deliberate policy
	// stop, distinct from a fault or a barge.
	ReasonSpendCap TurnReason = "spend_cap"
	// ReasonCancelled: the turn held the floor when its conversation was torn
	// down under it (a reconnect after a media stall or gateway loss, a session
	// stop) — a cut from above, neither a human interruption nor a provider fault.
	ReasonCancelled TurnReason = "cancelled"
)

// MalformedPath is the bounded label naming WHICH detection site caught a
// malformed tool generation on the [StageRecorder.MalformedToolGen] counter
// (#398/#399/#410/#438). The value set is closed so the series' label space is
// fixed (ADR-0032 bounded labels).
type MalformedPath string

const (
	// MalformedStreamError: the provider surfaced a tool_use_failed — as an
	// in-stream error frame or a 400 start error — and the agenttool bridge caught it
	// (#398). The malformed generation never reached the transcript.
	MalformedStreamError MalformedPath = "stream_error"
	// MalformedTextLeak: pseudo-XML arrived as ordinary assistant prose with NO
	// provider error, caught by the text-path scrubber (#410, pkg/tool).
	MalformedTextLeak MalformedPath = "text_leak"
	// MalformedRollClaim: the model narrated a dice result it never actually rolled
	// via the tool, caught by the roll-claim guard (#399).
	MalformedRollClaim MalformedPath = "roll_claim"
	// MalformedRegenMismatch: the forced dice regeneration (#399) narrated a roll
	// value contradicting the dice Tool's ACTUAL result, caught by the regen
	// consistency check (#438). The contradicting draft was discarded.
	MalformedRegenMismatch MalformedPath = "regen_mismatch"
)

// StageRecorder records the orchestrator's per-stage / per-turn latency
// histograms and the provider-call counters. It is the contract the bus-driven
// sibling subscriber (latency spans) and the provider adapters (provider calls,
// LLM rounds) code against; the Prometheus adapter (task #3) implements it and
// the no-op [Discard] is the default.
//
// All methods must be safe for concurrent use. Durations are reported as
// time.Duration; the Prometheus adapter exports them in the base unit _seconds
// (Prometheus convention) — a benchmark may print ms but the series is seconds,
// so a bench number maps 1:1 to its histogram (the C1 harness reads the same bus
// timestamps these spans are derived from).
type StageRecorder interface {
	// ResponseLatency is the headline SLO span: VAD speech-end → first
	// tts.AudioChunk handed to the PlaybackPump, for the addressed agent_role.
	// (glyphoxa_voice_response_latency_seconds{agent_role})
	ResponseLatency(role AgentRole, d time.Duration)

	// VADHangover is the speech-end detection lag (minSilenceFrames*frameMs),
	// a fixed per-turn cost B3 tunes. (glyphoxa_voice_vad_hangover_seconds)
	// WIRED (#125) by the VAD stage: one span per VADSpeechEnd, the constant the
	// stage is constructed with.
	VADHangover(d time.Duration)
	// AddressDetect is the address-detection stage duration.
	// (glyphoxa_voice_address_detect_seconds) — WIRED by the bus subscriber.
	AddressDetect(d time.Duration)
	// CodecDecode / CodecEncode are the per-direction Opus<->PCM costs.
	// (glyphoxa_voice_codec_decode_seconds / _codec_encode_seconds) — WIRED (#125)
	// by the wire codec: CodecDecode per inbound frame decoded, CodecEncode per
	// outbound frame encoded (the enc.Encode section only, never the chunk wait).
	CodecDecode(d time.Duration)
	CodecEncode(d time.Duration)

	// STTRequest is the STT provider POST round-trip.
	// (glyphoxa_voice_stt_request_seconds{provider}) — WIRED by the STT stage
	// (batch Transcribe and the streamed commit path).
	STTRequest(provider Provider, d time.Duration)
	// TTSTimeToFirstByte is the Synthesize call → first AudioChunk span
	// (glyphoxa_voice_tts_ttfb_seconds{provider}) — WIRED by the bus subscriber.
	TTSTimeToFirstByte(provider Provider, d time.Duration)
	// TTSTotal is the per-sentence TTS DELIVER span, NOT synthesis time.
	// (glyphoxa_voice_tts_total_seconds{provider}) WIRED (#125) by the TTS stage:
	// one span per successful Dispatch (Synthesize call through the full audio-chunk
	// drain). Under the lockstep TeeSynthesizer the drain is paced by the playback
	// pump (disgo's 20 ms sender), so this span tracks synthesis PLUS paced playback
	// delivery of the sentence — true synthesis time is unobservable at this seam.
	// The provider-latency signal lives in [StageRecorder.TTSTimeToFirstByte]; this
	// series carries its own wide buckets (ADR-0044 amendment, #239 review).
	TTSTotal(provider Provider, d time.Duration)

	// LLMRound is one Provider.Complete round inside the agenttool loop. roundIndex
	// is 0-based within the turn; hadToolCall separates "thinking time" (H1) from
	// "extra tool rounds" (H2) — the cut B2 needs. Recorded by the provider
	// adapter, one call per Complete.
	// (glyphoxa_voice_llm_round_seconds{provider,round_index,had_tool_call})
	// — WIRED by agenttool.providerAdapter.Generate.
	LLMRound(provider Provider, roundIndex int, hadToolCall bool, d time.Duration)
	// LLMTurn is the full agenttool loop (all rounds + tool exec) for the turn.
	// (glyphoxa_voice_llm_turn_seconds{provider}) — WIRED (#125) by the agenttool
	// Engine: one span per Generate/GenerateStream, spanning every round, recorded
	// on the success AND error path so a failed turn's latency is still visible.
	LLMTurn(provider Provider, d time.Duration)

	// ProviderCall counts one vendor call at stage with its outcome; ProviderError
	// is the error-only sibling for the convenience error-ratio query. The adapter
	// records ProviderCall on every call and additionally ProviderError when the
	// outcome is not OutcomeOK, so rate(errors)/rate(calls) is well-defined.
	// (glyphoxa_voice_provider_calls_total{stage,provider,outcome},
	//  glyphoxa_voice_provider_errors_total{stage,provider})
	ProviderCall(stage Stage, provider Provider, outcome Outcome)
	ProviderError(stage Stage, provider Provider)

	// TurnOutcome counts one turn's terminal state, the survivorship counterpart
	// to ResponseLatency: every turn records exactly one outcome, so the
	// failed/abandoned rate is visible next to the survivor latency.
	// (glyphoxa_voice_turn_total{outcome,reason}) — WIRED by the bus subscriber
	// (first_audio on the first FirstAudio per turn, abandoned on a TTL reap).
	TurnOutcome(outcome TurnOutcome, reason TurnReason)

	// LLMTokens counts one completion's token usage split by direction (#127,
	// ADR-0045): the provider-reported input/output counts, or a documented
	// ceil(chars/4) estimate per direction when the provider reports none — never
	// zero. model is carried for the per-model spend meter (ADR-0046) ONLY; the
	// Prometheus adapter DROPS it — model is never a label (ADR-0032). direction is
	// required because Groq prices input and output differently.
	// (glyphoxa_voice_llm_tokens_total{provider,direction=input|output}) — WIRED by
	// agenttool.providerAdapter after each Complete drain.
	LLMTokens(provider Provider, model string, inputTokens, outputTokens int)
	// TTSCharacters counts the characters (utf8 runes, not bytes) submitted to a
	// TTS synthesizer (#127, ADR-0045): ElevenLabs bills submitted characters, so a
	// sentence is counted on an accepted Synthesize even if a later barge cuts its
	// audio. (glyphoxa_voice_tts_characters_total{provider}) — WIRED by the TTS
	// stage after a successful Synthesize start. model is the synthesis model id
	// (e.g. eleven_v4_turbo) the spend meter and Usage Ledger price on (#702); like
	// LLMTokens' model, the Prometheus adapter DROPS it (ADR-0032).
	TTSCharacters(provider Provider, model string, chars int)
	// MalformedToolGen counts one malformed tool generation by provider and the
	// detection path that caught it (#398/#399/#410): a provider tool_use_failed the
	// agenttool bridge retried ([MalformedStreamError]), a pseudo-XML text leak, or a
	// fabricated roll claim. It keeps provider-flake frequency observable even when
	// the retry / fallback fully recovers the turn (an operator sees a healthy turn
	// but the meter still ticks). (glyphoxa_llm_malformed_toolgen_total{provider,path})
	// — WIRED by agenttool.providerAdapter per malformed generation.
	MalformedToolGen(provider Provider, path MalformedPath)

	// STTAudioSeconds counts the audio duration submitted to an STT recognizer
	// (#127, ADR-0045/0042): the batch path bills the submitted clip length, the
	// streaming path the voiced+pre-roll duration accumulated per utterance and
	// recorded at end-utterance regardless of commit outcome (audio sent is audio
	// billed; a batch fallback after a failed commit truthfully double-records,
	// since both calls billed). (glyphoxa_voice_stt_audio_seconds_total{provider})
	// — WIRED by the STT batch stage and the StreamManager.
	STTAudioSeconds(provider Provider, d time.Duration)

	// STTFinal counts one utterance by the transport that produced — or was asked
	// to produce — its final transcript, and why (#702, ADR-0042 amendment
	// 2026-11-22). It is what tells a streamed final from a batch fallback: the
	// latency histograms and provider counters record both identically, so without
	// it streaming can quietly stop streaming.
	// (glyphoxa_voice_stt_final_total{provider,transport,reason}) — WIRED by the
	// StreamManager (every utterance of a lane that has a stream) and the Segmenter
	// (lanes without one). It is a method of this interface, not a capability found
	// by type assertion, so it survives [TeeUsage].
	STTFinal(provider Provider, transport STTTransport, reason STTFinalReason)
}

// STTTransport is the bounded transport label on the stt_final counter.
type STTTransport string

const (
	// STTTransportStream: the final is the streamed session's committed transcript.
	STTTransportStream STTTransport = "stream"
	// STTTransportBatchFallback: the lane streams, but this utterance went to the
	// batch recognizer — reason says why.
	STTTransportBatchFallback STTTransport = "batch_fallback"
	// STTTransportBatch: the lane has no stream at all, so batch is its only path.
	STTTransportBatch STTTransport = "batch"
)

// STTFinalReason is the bounded reason label on the stt_final counter. Each value
// belongs to exactly one [STTTransport].
type STTFinalReason string

const (
	// STTFinalCommitted (stream): the manual commit resolved with a transcript.
	STTFinalCommitted STTFinalReason = "committed"

	// STTFinalStreamDown (batch_fallback): no live session when speech started —
	// still dialing, backing off, or it died while the speaker was silent.
	STTFinalStreamDown STTFinalReason = "stream_down"
	// STTFinalStreamDied (batch_fallback): the session died, or a send failed,
	// while the utterance was streaming.
	STTFinalStreamDied STTFinalReason = "stream_died"
	// STTFinalCommitError (batch_fallback): the commit was refused or resolved
	// with an error.
	STTFinalCommitError STTFinalReason = "commit_error"
	// STTFinalCommitTimeout (batch_fallback): the commit did not resolve in time.
	STTFinalCommitTimeout STTFinalReason = "commit_timeout"

	// STTFinalStreamingOff (batch): streaming STT is disabled, or the wired
	// recognizer cannot stream.
	STTFinalStreamingOff STTFinalReason = "streaming_off"
	// STTFinalLaneCap (batch): the Speaker Lane is past the concurrent-stream cap
	// (GLYPHOXA_STT_STREAM_MAX_LANES).
	STTFinalLaneCap STTFinalReason = "lane_cap"
)

// Discard is the no-op StageRecorder used when none is configured, so call sites
// never nil-check. It mirrors pkg/voice's discardMetrics.
type Discard struct{}

func (Discard) ResponseLatency(AgentRole, time.Duration)    {}
func (Discard) VADHangover(time.Duration)                   {}
func (Discard) AddressDetect(time.Duration)                 {}
func (Discard) CodecDecode(time.Duration)                   {}
func (Discard) CodecEncode(time.Duration)                   {}
func (Discard) STTRequest(Provider, time.Duration)          {}
func (Discard) TTSTimeToFirstByte(Provider, time.Duration)  {}
func (Discard) TTSTotal(Provider, time.Duration)            {}
func (Discard) LLMRound(Provider, int, bool, time.Duration) {}
func (Discard) LLMTurn(Provider, time.Duration)             {}
func (Discard) ProviderCall(Stage, Provider, Outcome)       {}
func (Discard) ProviderError(Stage, Provider)               {}
func (Discard) TurnOutcome(TurnOutcome, TurnReason)         {}
func (Discard) LLMTokens(Provider, string, int, int)        {}
func (Discard) MalformedToolGen(Provider, MalformedPath)    {}
func (Discard) TTSCharacters(Provider, string, int)         {}
func (Discard) STTAudioSeconds(Provider, time.Duration)     {}
func (Discard) STTFinal(Provider, STTTransport, STTFinalReason) {
}

// Static assertion that the no-op satisfies the contract.
var _ StageRecorder = Discard{}

// --- #606 playback gap ---

// LookaheadEvent is the bounded event label on the look-ahead lane counter
// (glyphoxa_voice_playback_lookahead_total, #606). Exactly three values reach a
// series (ADR-0032): the lane's gap-hiding (#626) is only visible if a release,
// a latch and a discard are counted apart.
type LookaheadEvent string

const (
	// LookaheadReleased: a held sentence was moved into the play queue,
	// so its pre-paid TTS startup hid what would otherwise be an audible gap.
	LookaheadReleased LookaheadEvent = "released"
	// LookaheadLatched: the release arrived BEFORE the sentence was primed
	// (release-before-prime), so the imminent prime bypasses the lane.
	LookaheadLatched LookaheadEvent = "latched"
	// LookaheadDiscarded: a held-but-unplayed sentence was drained and dropped
	// (barge/yield tore the turn down) — pre-rendered audio nobody heard.
	LookaheadDiscarded LookaheadEvent = "discarded"
)

// --- #632 Session-Highlights persist outcomes ---

// HighlightPersistOutcome is the bounded outcome label on the Session-Highlights
// persist counter (glyphoxa_voice_highlight_persist_total, #632). One increment per
// detector Trigger handed to the Saver's Sink, so the series is the confirmed-
// trigger funnel the classify counter cannot see: highlight_classify_total says
// the classifier ran, this says whether a confirmed moment reached a row. A
// scrape where classify ok grows while this stays flat means no window cleared
// Bar for ConfirmWindows consecutive passes — tuning, not a persistence fault.
// Exactly five values reach a series (ADR-0032).
type HighlightPersistOutcome string

const (
	// HighlightPersistSaved: the clip blob and the candidate highlight row are
	// both durable.
	HighlightPersistSaved HighlightPersistOutcome = "saved"
	// HighlightPersistClipFailed: the trigger died before any I/O — the blob key
	// could not be built or the tape snapshot would not encode to WAV.
	HighlightPersistClipFailed HighlightPersistOutcome = "clip_failed"
	// HighlightPersistBlobFailed: the WAV encoded but the blob.Put failed, so no
	// row was attempted.
	HighlightPersistBlobFailed HighlightPersistOutcome = "blob_failed"
	// HighlightPersistRowFailed: the clip stored but CreateHighlight failed; the
	// orphaned blob is compensated away (#435).
	HighlightPersistRowFailed HighlightPersistOutcome = "row_failed"
	// HighlightPersistDropped: the trigger never reached the save worker — the
	// session's mailbox was full, or it arrived after that session's Finalize.
	HighlightPersistDropped HighlightPersistOutcome = "dropped"
)
