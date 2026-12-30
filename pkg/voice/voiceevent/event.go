// Package voiceevent defines the shared event taxonomy for the voice pipeline.
//
// Per ADR-0020 the same vocabulary is consumed by two transports: voice tests
// observe events directly via [voicetest.Harness], and the SSE relay forwards
// them to browsers (per ADR-0014). Every event type therefore carries a stable
// wire name via [Event.EventName].
package voiceevent

import (
	"sync"
	"time"
)

// Event is anything the voice pipeline emits onto the shared bus.
//
// Implementations must return a stable, dot-namespaced wire name from
// EventName so it round-trips faithfully across the SSE boundary.
type Event interface {
	EventName() string
}

// VADSpeechStart marks the onset of an utterance as detected by the VAD stage.
//
// SpeakerID is the Discord snowflake string of the participant whose Speaker Lane
// detected the onset (ADR-0050), or "" when the transition came off the default
// (unattributed) lane — the single-lane MVP path, byte-identical to before speaker
// lanes existed. Additive per ADR-0039's stated seam.
type VADSpeechStart struct {
	At          time.Time
	Probability float64
	SpeakerID   string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (VADSpeechStart) EventName() string { return "vad.speech_start" }

// VADSpeechEnd marks the end of an utterance as detected by the VAD stage:
// the speech-active state has been left because probability stayed below the
// silence threshold for the configured number of consecutive frames.
// SpeakerID is the Discord snowflake string of the participant whose Speaker Lane
// detected the end-of-speech (ADR-0050), or "" for the default lane. NOTE: unlike
// the ADR-0050 enumeration (VADSpeechStart / STTPartial / STTFinal / BargeDetected),
// VADSpeechEnd also carries SpeakerID — lane routing of the bus-driven speech
// transitions needs the speech-end attributed to disarm the right lane's barge
// window and endpoint the right lane. Additive, in the ADR's spirit.
type VADSpeechEnd struct {
	At          time.Time
	Probability float64
	SpeakerID   string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (VADSpeechEnd) EventName() string { return "vad.speech_end" }

// VADVoicingStopped marks the PROVISIONAL end of voicing inside a still-open
// utterance: the VAD saw its first sub-threshold frame after voiced frames,
// but the end-of-speech hangover has not elapsed, so no [VADSpeechEnd] fires
// yet. It is not a segment boundary — the Segmenter ignores it and keeps
// buffering — but it is the earliest "the speaker actually fell silent"
// signal, which the [BargeIn] confirm window disarms on (#431): under the
// production hangover (longer than the confirm window) the segment-final
// speech_end always arrives too late to disarm, so Soft-overlap (CONTEXT.md)
// would otherwise be unreachable. SpeakerID attribution as in [VADSpeechEnd].
type VADVoicingStopped struct {
	At          time.Time
	Probability float64
	SpeakerID   string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (VADVoicingStopped) EventName() string { return "vad.voicing_stopped" }

// VADVoicingResumed marks voicing picking back up inside a still-open
// utterance after a [VADVoicingStopped], before the hangover elapsed. Because
// the utterance never closed, no fresh [VADSpeechStart] fires — this is the
// only onset signal a mid-utterance resumption produces, and the [BargeIn]
// reactor re-arms its confirm window on it (#431): a participant who pauses
// briefly and then keeps talking over the Agent is still interrupting.
// SpeakerID attribution as in [VADSpeechStart].
type VADVoicingResumed struct {
	At          time.Time
	Probability float64
	SpeakerID   string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (VADVoicingResumed) EventName() string { return "vad.voicing_resumed" }

// STTPartial is the MUTABLE interim hypothesis of the in-progress utterance
// (ADR-0042/0020). Text REPLACES all previous partials for the same UtteranceID —
// it is not cumulative. Only [STTFinal] reaches Address Detection and the
// Transcript (ADR-0012); a partial is a live-view/speculation signal, never
// routed and never persisted.
//
// A partial may be published CONCURRENTLY with other turns' events: it originates
// on the streaming adapter's read goroutine (the [FirstAudio] precedent), so a
// metrics/SSE subscriber may observe it interleaved. Consumers MUST correlate by
// UtteranceID and never assume "latest partial": utterance N+1's partial can
// precede utterance N's STTFinal.
//
// UtteranceID is stamped manager-side from the CURRENT utterance, so for up to
// ~one round-trip after a new speech_start an in-flight partial for the PREVIOUS
// utterance can arrive carrying the new utterance's id (a stale-text partial).
// Speculation consumers must tolerate this: the STTFinal's normalized match
// against the speculated query self-heals it, and a mismatch falls back to inline
// retrieval (ADR-0042).
type STTPartial struct {
	At   time.Time
	Text string
	// UtteranceID is minted at the local VAD speech_start ([NewUtteranceID]) and
	// joins this utterance's partials to the [STTFinal] its manual commit yields.
	UtteranceID string
	// SpeakerID is the Discord snowflake string of the Speaker Lane this partial's
	// stream belongs to (ADR-0050), or "" for the default lane. Stamped by the
	// per-lane [StreamManager] on the partials it publishes.
	SpeakerID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (STTPartial) EventName() string { return "stt.partial" }

// STTFinal is an authoritative transcript for one completed utterance, as
// committed by the STT provider. Per ADR-0021 the same event is emitted on
// the cassette-replay and live paths; the orchestrator does not distinguish.
//
// TurnID is the per-turn correlation id (A3): it originates here, at the start
// of a turn, and propagates through [AddressRouted] → [TTSInvoked] →
// [FirstAudio] so one turn's stage spans join up. It is a log/exemplar
// correlation id only — never a metric label (ADR-0032 §2.1).
//
// SpeechEndAt is the [VADSpeechEnd.At] of the utterance this transcript came
// from, carried forward so the headline response-latency span
// (speech-end → first audio) is self-contained per TurnID — the metrics
// subscriber need not guess which speech-end belongs to this turn under
// concurrent speech. Zero when the utterance was flushed without a speech-end
// transition (end-of-stream).
type STTFinal struct {
	At          time.Time
	Text        string
	TurnID      string
	SpeechEndAt time.Time
	// UtteranceID joins this final to the [STTPartial]s of the utterance it came
	// from (ADR-0042), minted at the local VAD speech_start. It is empty on the
	// batch path (no stream, no partials) — the byte-for-byte no-streaming default.
	UtteranceID string
	// SpeakerID is the Discord snowflake string of the Speaker Lane this utterance
	// was segmented on (ADR-0050) — the attribution Address Detection and the
	// Transcript inherit. "" for the default (unattributed) lane, the single-lane
	// MVP path. Stamped by [STT.PublishFinal] on both the batch and streamed-commit
	// paths.
	SpeakerID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (STTFinal) EventName() string { return "stt.final" }

// AddressTarget identifies the Agent the address detector selected for one
// utterance — the Tenant's Butler or one of the Campaign's Character NPCs
// per CONTEXT.md ("Address Detection", "Agent Role").
//
// AgentID is the stable identifier downstream stages (Hot Context assembly,
// Persona injection, LLM dispatch) use to look up the Agent record. The
// well-known value "butler" is reserved for the Butler default route;
// Character NPCs carry their Agent record's primary key. Name is the
// human-readable display name ("Butler", "Bart") — preserved on the wire
// for SSE consumers and test diagnostics, but not load-bearing for routing.
type AddressTarget struct {
	AgentID   string
	AgentRole string // AgentRoleButler, AgentRoleCharacter or AgentRoleStandIn
	Name      string
}

// The two Agent Role values an [AddressTarget] may carry (CONTEXT.md "Agent
// Role"). With [AgentRoleStandIn] below — which is not an Agent Role — they
// are the sole valid AgentRole strings: the matchers validate
// against them at construction and the Butler GM-address gate
// ([orchestrator.WithButlerGMGate]) keys off AgentRoleButler, so a mistyped or
// empty role is a wiring error caught loudly rather than a silently disarmed
// gate.
const (
	AgentRoleButler    = "butler"
	AgentRoleCharacter = "character"
)

// AgentRoleStandIn is the role string an [AddressTarget] carries when it is a
// Stand-in — the session-scoped AI voice for an absent Player's Character
// (ADR-0066). A Stand-in is NOT an Agent and this is not a third Agent Role:
// there is no agents row behind it, and its AgentID is the CHARACTER's id. It
// shares the field so the one routing path can carry it; the Butler GM-address
// gate keys on [AgentRoleButler] alone and is unaffected.
const AgentRoleStandIn = "standin"

// AddressRouted marks the routing decision for one [STTFinal] utterance.
//
// Per CONTEXT.md the address detector picks exactly one Agent per utterance:
// a Character NPC if the speaker named one, otherwise the Butler. The
// algorithm choice (regex / LLM judge / two-stage / v1 cherry-pick) is
// Q13.4-open in DESIGN.md; this event pins only the resulting decision so
// downstream stages can consume it without depending on the algorithm.
//
// Text carries the utterance text the detector was asked to route, so
// downstream consumers (Hot Context, SSE relay) do not need to re-correlate
// against the originating STTFinal.
type AddressRouted struct {
	At     time.Time
	Text   string
	Target AddressTarget
	// TurnID is the correlation id copied from the [STTFinal] this routing
	// decision answers (A3); see [STTFinal.TurnID].
	TurnID string
	// SpeakerID is the Discord snowflake string of the Speaker Lane the routed
	// utterance was segmented on (ADR-0050), copied from the originating
	// [STTFinal] by the detector exactly like TurnID — the matcher never sees
	// it. It lets the Agent loop attribute the user line to its human speaker
	// ("<Name>: <text>" in Hot Context). "" for the default (unattributed)
	// lane, the single-lane MVP path. Additive.
	SpeakerID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (AddressRouted) EventName() string { return "address.routed" }

// SpeakRequested marks a GM-puppeteered direct-speech request: the `/say <text>
// as:<agent>` slash command (ADR-0010, #295) asks an Agent to speak Text verbatim,
// bypassing Address Detection and the LLM Replier entirely (ADR-0024 — /say is the
// explicit-target path, so it must NOT publish [AddressRouted], which would trigger
// the LLM Replier). It is the seam between the session Manager (which validates the
// active session + agent and publishes this) and the orchestrator's DirectSpeech
// reactor (which takes the barge-in floor and dispatches Text to TTS in the Agent's
// Voice). Target names the Agent whose Voice speaks; TurnID is minted at publish so
// the resulting [TTSInvoked] / [FirstAudio] / [FirstOpus] and the transcript line
// projection correlate exactly as an LLM turn's do (A3, ADR-0012/0040).
type SpeakRequested struct {
	At     time.Time
	TurnID string
	Target AddressTarget
	Text   string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (SpeakRequested) EventName() string { return "speak.requested" }

// TTSInvoked marks the dispatch of one sentence to the TTS stage.
//
// Per ADR-0021's TTS cassette policy the observable contract for TTS is "the
// provider was invoked with sentence N" — synthesized audio is not fed back to
// tests. The orchestrator publishes this event when it hands the sentence to the
// underlying [tts.Synthesizer], BEFORE the Synthesize call returns — so a sentence
// whose Synthesize start-errors (empty VoiceID, auth failure) still emits
// TTSInvoked, the invoked-but-never-spoke signal (#20). It announces the dispatch
// attempt, not a success: whether the sentence was actually spoken is signalled by
// [FirstAudio], not here. Consumers coalesce a turn's sentences by arrival order
// within the TurnID.
type TTSInvoked struct {
	At       time.Time
	Sentence string
	// TurnID is the correlation id of the turn this sentence belongs to (A3),
	// threaded from the reply reactor; see [STTFinal.TurnID].
	TurnID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (TTSInvoked) EventName() string { return "tts.invoked" }

// TTSStreamFailed marks a sentence that failed: its synthesis never started (a
// start-error), its stream terminated ABNORMALLY mid-delivery (#436), it ended
// without producing any audio chunk (tts.ErrNoAudio, #690), or its chunks were
// drained by the playback pump without reaching the wire (tts.ErrPlaybackFailed,
// #761) — its
// [TTSInvoked] fired, possibly its FirstAudio too, but the room heard at most a
// fragment. It always refers to the turn's most recently announced sentence: it
// is published after that sentence's TTSInvoked and before the next one's (by
// the orchestrator TTS stage, or — for a held look-ahead sentence — by the
// pipelined turn once the sentence is released). Published under a live turn ctx
// only — a barge cutting the stream is the caller's cut, not a failure. Consumers use it to keep the
// deliver-then-commit record honest: the Transcript Chunker retracts (or never
// commits) the failed sentence so the Chunk grain agrees with Agent history,
// which omits it (ADR-0012's bias — never record text the room did not hear).
type TTSStreamFailed struct {
	At     time.Time
	TurnID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (TTSStreamFailed) EventName() string { return "tts.stream_failed" }

// FirstAudio marks the moment the first synthesized [tts.AudioChunk] of a
// sentence crosses the TeeSynthesizer→PlaybackPump boundary — "first audio handed
// to the pump" (A3 hook 1). It is published by the wire tee, off its forward
// goroutine, so a metrics subscriber may receive it concurrently with other turns
// and must lock its per-turn state.
//
// It is NO LONGER the headline response-latency boundary — that is [FirstOpus],
// the audible-on-wire moment. FirstAudio still owns two things: the per-sentence
// tts_ttfb pairing ([TTSInvoked]↔FirstAudio by arrival order within a TurnID), and
// the turn-lifecycle success signal ("this turn produced audio", which gates the
// abandoned outcome). There is no sentence index: the metrics subscriber keys on
// TurnID and uses the FIRST FirstAudio per turn for the success signal.
type FirstAudio struct {
	At     time.Time
	TurnID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (FirstAudio) EventName() string { return "voice.first_audio" }

// FirstOpus marks the moment the FIRST Opus packet of a turn is pulled from the
// playback [voice.Source] by disgo's sender to be streamed to Discord — the
// audible-on-wire boundary. It is the END of the headline response-latency SLO
// per Luk's definition ("I stop talking until the first TTS opus packets are
// streamed back to Discord"): strictly later than [FirstAudio] (handed-to-pump),
// it includes the codec encode and the pump's real-time pacing that FirstAudio
// excludes, so the span finally measures what the user experiences.
//
// Published by the wire playback path's Source decorator on the first non-EOF
// frame it yields. Every SENTENCE's Source is decorated, so a turn of several
// sentences publishes one per sentence; a consumer that wants the turn's first
// takes the first per TurnID. It runs on disgo's sender goroutine, so a
// metrics subscriber may receive it concurrently and must lock its per-turn
// state. A turn whose audio is barge-cancelled before any frame reaches the wire
// never emits it (correctly: nothing was audible).
type FirstOpus struct {
	At     time.Time
	TurnID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (FirstOpus) EventName() string { return "voice.first_opus" }

// PlaybackEnded marks the moment the playback of ONE sentence of a turn has
// ended on the wire: its audio played out, it was interrupted, or it failed. It
// is the counterpart of the [FirstOpus] the playback path publishes for every
// sentence's first frame: between the two a sentence of the turn is audible,
// after it nothing of the turn is on the wire until the next sentence's
// FirstOpus. The barge-in reactor of a Planning Call reads the pair as "audible
// now" (ADR-0074); nothing else consumes it.
//
// Published by the wire playback pump's worker for every sentence it played or
// tried to play, whether or not a frame of it reached the wire, and always
// before the next sentence's playback starts — so a turn's PlaybackEnded for
// sentence N precedes its FirstOpus for sentence N+1. A sentence dropped
// unplayed (the pump was closed, a look-ahead sentence was discarded) publishes
// nothing: it never was audible.
type PlaybackEnded struct {
	At     time.Time
	TurnID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (PlaybackEnded) EventName() string { return "voice.playback_ended" }

// TurnEndReason is the bounded cause a turn ended without (or after) audio,
// carried on [TurnEnded]. It is published by the seam that KNOWS the cause — the
// only place the precise reason is available — so the metrics subscriber records
// it instead of guessing. It is a log/exemplar value AND maps to the bounded
// metric reason label (ADR-0032 §2.1): keep this set small.
type TurnEndReason string

const (
	// TurnEndSupersedeCoalesced: the floor's same-utterance grace window folded a
	// late VAD-split segment into the turn already speaking — the late segment is
	// never spoken (latency investigation root cause #2). Coalescing is
	// same-target only: a segment routed to a different agent inside the window
	// supersedes instead (#146), so this reason never marks a cross-target
	// address. [TurnEnded.Text] carries its dropped transcript.
	TurnEndSupersedeCoalesced TurnEndReason = "supersede_coalesced"
	// TurnEndSuperseded: a different-target route took the floor while this turn
	// held it, cancelling it mid-flight — designed behavior (ADR-0038: two turns
	// never speak at once), published for the CUT turn by the floor at the moment
	// of supersession (#443). Distinct from [TurnEndSupersedeCoalesced], which
	// marks the NEW same-target segment the coalesce window folded away; this
	// marks the OLD turn a cross-target take cut, so consumers clean its state on
	// the terminal event instead of a TTL sweep and the outcome metrics stop
	// missing the whole class.
	TurnEndSuperseded TurnEndReason = "superseded"
	// TurnEndBarge: a confirmed human barge-in cancelled the turn (the floor was
	// yielded while this turn held it).
	TurnEndBarge TurnEndReason = "barge"
	// TurnEndTTSError: the turn's TTS synthesis failed (a real provider/synth error,
	// not a context cancel).
	TurnEndTTSError TurnEndReason = "tts_error"
	// TurnEndProviderError: the reply producer (LLM round/tool loop) failed before
	// the turn could produce audio.
	TurnEndProviderError TurnEndReason = "provider_error"
	// TurnEndMute: a GM muted the Agent, cutting its turn (#211). It is a
	// deliberate control action, DISTINCT from a human [BargeDetected] — CONTEXT.md
	// reserves Barge-in for the human-interrupts-Agent case. Transcript and history
	// commit exactly as a barge would (delivered-sentences-only, ADR-0012), but the
	// cause is a mute, never a barge.
	TurnEndMute TurnEndReason = "mute"
	// TurnEndSpendCap: the session's estimated spend crossed its soft cap, so the
	// replier refused a NEW turn before taking the floor (#130, ADR-0046). Like
	// [TurnEndMute] it is a deliberate policy stop, not a barge or a fault — the turn
	// opened no floor, ran no producer, and produced no audio.
	TurnEndSpendCap TurnEndReason = "spend_cap"
	// TurnEndTextDelivered: a Butler turn was delivered as TEXT to the voice
	// channel chat via its TextSink (#299, ADR-0009 #299 amendment) — a voiceless
	// Butler, an explicit text-modality request, or a long answer. It dispatches no
	// TTS, so it emits no FirstAudio; unlike the failure reasons this is a SUCCESS
	// terminal signal, distinguishing a delivered text answer from a turn that
	// vanished (which the TTL sweep would otherwise miscount as
	// abandoned/no_first_audio).
	TurnEndTextDelivered TurnEndReason = "text_delivered"
	// TurnEndCompleted: the turn ran to its natural end — the producer finished,
	// every dispatched sentence resolved, and nothing cut it (a routed reply, a
	// /say, a Highlight replay). Consumers no longer infer the end from silence:
	// the transcript relay drops its "<NPC> is speaking…" label on it. It says
	// nothing about audio — a voiced turn that produced none is still a failure to
	// the metrics subscriber, which keys success on first audio.
	TurnEndCompleted TurnEndReason = "completed"
	// TurnEndCancelled: the turn held the floor but its context was cancelled from
	// ABOVE — the conversation was torn down (a reconnect cycle after a media
	// stall or gateway loss, a session stop) — rather than by a barge, mute or
	// supersede. A cut like those (the relay keeps the in-flight sentence text),
	// but neither a success nor a provider failure.
	TurnEndCancelled TurnEndReason = "cancelled"
	// TurnEndUnaddressed: the utterance was heard (STTFinal) but the Address
	// Detector routed it to no Agent (ordinary table talk, Butler GM-gate drop,
	// or an empty noise-burst final). Published immediately at the routing
	// decision (#748) so metrics close the turn with outcome `unaddressed`
	// instead of waiting for the TTL sweep to miscount it as
	// abandoned/no_first_audio.
	TurnEndUnaddressed TurnEndReason = "unaddressed"
)

// TurnEnded marks a turn's end with its precise [TurnEndReason]: the success
// terminals ([TurnEndCompleted], [TurnEndTextDelivered]) and the failure/cut
// reasons (barge vs supersede vs tts/provider error …), so the metrics subscriber
// records WHY a turn ended rather than the coarse "no first audio" catch-all, and
// the transcript relay knows when an Agent stopped speaking. A turn that vanished
// with no signal at all is reaped by the metrics TTL sweep. Text is the dropped
// transcript, set only for [TurnEndSupersedeCoalesced]; empty otherwise.
//
// Published by the seam that knows the cause: the [orchestrator.Replier],
// [orchestrator.DirectSpeech] and [orchestrator.ClipReplay] (completed,
// cancelled, supersede-coalesced, tts/provider error, mute, spend cap), the
// [orchestrator.Floor] (superseded), the mute reactor (mute) and the
// [orchestrator.BargeIn] (barge). Every turn — routed reply, /say or replay —
// ends with exactly one.
// The subscriber treats first-audio as terminal, so a TurnEnded arriving AFTER
// first audio (e.g. a barge mid-playback, or the natural completion) does not
// re-count the turn.
type TurnEnded struct {
	At     time.Time
	TurnID string
	Reason TurnEndReason
	Text   string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (TurnEnded) EventName() string { return "turn.ended" }

// BargeDetected marks a confirmed human barge-in: a participant reclaimed the
// floor while an Agent was speaking, so the Agent's turn was torn down (ADR-0027).
// It is the observability signal for a yield that actually cancelled an active
// turn — speech that finds no Agent speaking does not emit it.
//
// SpeakerID is the Discord snowflake string of the participant who barged — the
// Speaker Lane whose confirmed speech reclaimed the floor (ADR-0050). It is ""
// when the barge came off the default (single, unattributed) lane, the MVP path.
// With per-speaker lanes the barge window is per-speaker, so this names exactly
// who interrupted (needed by Epic 8's detector and future floor rules).
type BargeDetected struct {
	At        time.Time
	SpeakerID string
	// AgentID names the Agent that was cut — the holder of the yielded turn
	// (ADR-0027 amendment, 2026-07-27). Additive per ADR-0020 (wire names
	// unchanged); "" when the publisher could not attribute the holder, which
	// every consumer must treat as "no attribution" rather than as an Agent.
	// Address Detection consumes it to revoke that Agent's last-speaker
	// continuation claim: being interrupted means the human wants the Agent to
	// stop, so the interrupting utterance must not continue straight back into it.
	AgentID string
	// TurnID is the turn that was cut (ADR-0027 amendment, 2026-11-21). Additive
	// per ADR-0020; "" when the publisher does not know it. Address Detection
	// uses it to judge the barge against the reply that was actually playing.
	TurnID string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (BargeDetected) EventName() string { return "barge.detected" }

// MuteChanged marks a change to one Agent's mute state in the live Voice Session
// (#211). It is the mute-control event on the shared bus: the session Manager
// publishes it AFTER writing its authoritative mute set, and both surfaces react —
// the orchestrator's mute reactor cuts the floor / gates routes, the wirenpc
// wiring prunes the address matcher, and the SSE relay forwards it to the web
// panel. The ordering is load-bearing: the set is written before the event, so a
// reactor reading the set on this event always sees the change.
//
// Muted=true means the Agent is now muted (produces no audio, no transcript);
// Muted=false restores it. AgentID is the Agent's stable id (a Character NPC's
// primary key, or the Butler's).
type MuteChanged struct {
	At      time.Time
	AgentID string
	Muted   bool
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (MuteChanged) EventName() string { return "mute.changed" }

// StandInChanged marks a Stand-in being activated or deactivated in the live
// Voice Session (ADR-0066). The session Manager publishes it AFTER writing its
// authoritative stand-in set (the [MuteChanged] ordering precedent), and the
// surfaces react: the wirenpc wiring adds or removes the Stand-in in the address
// matcher, the orchestrator's stand-in reactor cuts the floor on a deactivation,
// and the SSE relay forwards it to the web panel.
//
// CharacterID is the Player Character's id — the Stand-in's voice-plane id —
// and Name its display name. Active=true means the Stand-in is now live. Reason
// is one of the StandInReason* constants.
type StandInChanged struct {
	At          time.Time
	CharacterID string
	Name        string
	Active      bool
	Reason      string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (StandInChanged) EventName() string { return "standin.changed" }

// SceneChanged marks the GM switching the live Voice Session to a Scene, or
// ending it (ADR-0072). The session Manager publishes it AFTER writing its
// authoritative scene snapshot (the [MuteChanged] ordering precedent), and the
// surfaces react: the wirenpc wiring reconciles the address matcher from the
// mute view (an off-scene NPC is gated like a muted one), the orchestrator's
// mute reactor cuts the floor of a speaker that just left the scene, and the
// SSE relay forwards it to the web panel.
//
// SceneID is "" when the Scene was ended (every NPC present again). AgentIDs
// are the Character NPCs present; OffAgentIDs those the Scene leaves out. The
// off-scene layer is separate from the GM mute: no MuteChanged accompanies it.
//
// NewlyOffAgentIDs is the part of OffAgentIDs this switch took off scene: the
// ids that were present, or under no Scene, the moment before. The floor cut
// reads it, so an NPC that already was off scene and speaks because the GM
// made it (/say) is not cut by a switch that changes nothing for it. The
// roster reconcile and the SSE frame read the whole OffAgentIDs.
type SceneChanged struct {
	At               time.Time
	SceneID          string
	Name             string
	AgentIDs         []string
	OffAgentIDs      []string
	NewlyOffAgentIDs []string
	// HasBackdrop is true when the switched-to Scene had a resolved backdrop
	// image at switch time (ADR-0072 amendment). Raw image bytes are NEVER
	// carried on the event bus.
	HasBackdrop bool
	// BackdropRev is the opaque cache-busting revision token for the backdrop
	// URL (?v=<BackdropRev>), empty when HasBackdrop is false.
	BackdropRev string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (SceneChanged) EventName() string { return "scene.changed" }

// Why a Stand-in changed state ([StandInChanged].Reason).
const (
	// StandInReasonGM: the GM turned it on or off.
	StandInReasonGM = "gm"
	// StandInReasonPlayerSpoke: the player it stands in for spoke — they are
	// present after all, so the Stand-in steps back.
	StandInReasonPlayerSpoke = "player_spoke"
	// StandInReasonWithdrawn: its read-model row is gone — consent was turned
	// off, the Character was rebound or deleted, or the guest was removed.
	StandInReasonWithdrawn = "withdrawn"
)

// TapeConsentChanged marks a change to one Speaker's rollover-tape consent (#306,
// ADR-0051) in the live Voice Session. The presence layer publishes it AFTER
// persisting the consent row (the [MuteChanged] ordering precedent: the durable
// state is written before the event), and the wirenpc wiring reacts by calling
// tape.SetConsent — arming or clearing that Speaker's lane. Granted=true means the
// Speaker just consented (their audio may now be captured); Granted=false is a
// revoke (future capture stops and their existing ring is cleared).
type TapeConsentChanged struct {
	At         time.Time
	CampaignID string
	SpeakerID  string
	Granted    bool
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (TapeConsentChanged) EventName() string { return "tape.consent_changed" }

// ReplayRequested marks a GM request to replay a promoted Session Highlight's clip
// into the live voice channel (#310, Epic 8, ADR-0051 GM-only sharing). It is the
// seam between the session Manager (which validates a live session and publishes
// this) and the orchestrator's ClipReplay reactor (which takes the barge-in floor
// and plays the clip through the outbound playback path — floor rules apply exactly
// like Agent speech, so a human barge cancels the replay mid-clip).
//
// Per ADR-0005 the event carries the clip's BLOB KEY, never audio: the reactor's
// ClipLoader fetches + decodes the blob. TurnID is minted at publish so the floor
// can mark the replay turn speaking (via [FirstOpus]) and a barge attributes to it,
// exactly as an LLM turn does; the replay deliberately runs no TTS, so it publishes
// no [TTSInvoked] and produces NO transcript line (the relay ignores [FirstOpus]).
type ReplayRequested struct {
	At      time.Time
	TurnID  string
	ClipKey string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (ReplayRequested) EventName() string { return "replay.requested" }

// SpendCapLevel names which per-session spend cap a [SpendCapReached] announces
// (#130, ADR-0046): the soft cap (refuse new turns) or the hard cap (end the
// session). It is a bounded enum, DISTINCT from the [TurnEndReason] a refused turn
// carries — this event is about the session-level cap crossing, not one turn.
type SpendCapLevel string

const (
	// SpendCapSoft: the soft cap was crossed — the Session screen shows the
	// spend-cap-reached state; new Agent turns are refused, in-flight ones finish.
	SpendCapSoft SpendCapLevel = "soft"
	// SpendCapHard: the hard cap was crossed — the session is ending itself cleanly.
	SpendCapHard SpendCapLevel = "hard"
)

// SpendCapReached marks the moment a live Voice Session's estimated spend crossed
// one of its per-Tenant caps (#130, ADR-0046). The session Manager publishes it
// from the spend meter's once-firing callback AFTER it has taken effect (the gate
// already refuses new turns for soft; the session is already ending for hard), so a
// subscriber reacting to it sees a consistent state. The SSE relay forwards it as a
// `spendcap` frame so the Session screen renders which cap tripped and the
// (estimated) spend; the terminal reload truth for a hard-capped session is
// GetSession (status + end_reason).
type SpendCapReached struct {
	At    time.Time
	Level SpendCapLevel
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (SpendCapReached) EventName() string { return "spend.cap_reached" }

// ConnectionState is the Voice Session's Discord gateway connection lifecycle as
// seen by the web Session screen (#123, ADR-0020). It is a coarse UI/telemetry
// state DISTINCT from the low-level pkg/voice voice.State: this taxonomy lives in
// voiceevent so both the SSE relay and the deferred split-Mode VoiceControlService
// path (ADR-0039) name the same states.
type ConnectionState string

const (
	// ConnectionConnecting: a connect-and-serve cycle has begun but the voice
	// channel join has not yet succeeded.
	ConnectionConnecting ConnectionState = "connecting"
	// ConnectionConnected: the Bot joined the voice channel and is serving.
	ConnectionConnected ConnectionState = "connected"
	// ConnectionFailed: the session hit a FATAL, non-retryable gateway rejection
	// (invalid Bot token, disallowed intents, …) and reached its terminal failed
	// state — the loop stops retrying rather than backing off forever.
	ConnectionFailed ConnectionState = "failed"
)

// ConnectionStateChanged marks a transition of the Voice Session's gateway
// connection state (#123). connectAndServe publishes {connecting} at the start of
// each cycle and {connected} once the join succeeds; Run publishes {failed} with a
// readable Detail when the loop returns a fatal classification. Detail carries the
// [wirenpc.FatalError.Error] prose on a failed transition and is empty otherwise.
// The SSE relay forwards it to the live Session screen (ADR-0014 Hop-B).
type ConnectionStateChanged struct {
	At     time.Time
	State  ConnectionState
	Detail string
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (ConnectionStateChanged) EventName() string { return "connection.state" }

// ToolExecuted marks a notable Agent tool execution (such as a dice roll) during
// a live Voice Session (#694). Side-consumers like the Session Highlights
// detector subscribe to it so clutch rolls and notable tool results enter their
// rolling dialog window without blocking the Agent turn. Summary is a short,
// human-readable description (never secrets or raw JSON dumps).
type ToolExecuted struct {
	At        time.Time
	AgentName string
	Tool      string
	Summary   string
	SessionID string
}

// EventName implements [Event].
func (ToolExecuted) EventName() string { return "tool.executed" }

// RecordingStateChanged marks the start or stop of a GM-controlled Voice
// Session Audio Recording. Published by the session Manager / recorder AFTER
// the durable state change lands so consumers (the SSE relay) always observe
// consistent state. RecordingID is the recording's UUID string; StartedAt is
// set when Active is true and zero when Active is false.
type RecordingStateChanged struct {
	At          time.Time
	RecordingID string
	Active      bool
	StartedAt   time.Time
	// SessionID is the voice_sessions uuid string of the Voice Session this event
	// originated in (#487, session-scoped attribution). "" means session-local /
	// pre-stamp — the single-session default before [Forward] stamps it onto the
	// process bus. Additive per ADR-0020 (wire names unchanged).
	SessionID string
}

// EventName implements [Event].
func (RecordingStateChanged) EventName() string { return "recording.state_changed" }

// Bus is an in-process pub/sub channel. Subscribers register a callback;
// Publish invokes every callback synchronously in the calling goroutine.
//
// Delivery guarantees:
//   - Synchronous: Publish returns only after every callback has run.
//   - Ordered: callbacks run in subscription order (the order Subscribe was
//     called), so a deterministic pipeline stays deterministic — the same
//     value the [Glyphoxa address matcher] is built around. Tests and the SSE
//     relay therefore observe a stable fan-out order.
//   - Re-entrant: a callback may itself call Publish; the nested delivery runs
//     to completion (depth-first) before the outer fan-out continues. Note this
//     means a subscriber listening to several event types can observe a caused
//     event (e.g. AddressRouted) before the outer cause (STTFinal) finishes
//     fanning out.
//   - Snapshot: the subscriber set is snapshotted under lock at the start of
//     each Publish. A subscriber added or removed concurrently with — or from
//     inside — a Publish either sees that event or doesn't, atomically; one
//     removed mid-fan-out still receives the in-flight event.
//
// Bus is safe for concurrent use. Callbacks must not block — slow consumers
// (e.g. SSE writers) must do their own buffering — and must not panic: a panic
// propagates to the publisher and aborts delivery to the remaining subscribers.
//
// [Glyphoxa address matcher]: github.com/MrWong99/Glyphoxa/pkg/voice/address
type Bus struct {
	mu   sync.Mutex
	subs []*subscription // subscribers in registration order; unsubscribe compacts
}

type subscription struct {
	fn func(Event)
}

// NewBus returns an empty Bus.
func NewBus() *Bus {
	return &Bus{}
}

// Publish delivers e to every current subscriber, in subscription order, in the
// calling goroutine. See [Bus] for the full delivery contract.
func (b *Bus) Publish(e Event) {
	b.mu.Lock()
	fns := make([]func(Event), len(b.subs))
	for i, s := range b.subs {
		fns[i] = s.fn
	}
	b.mu.Unlock()

	for _, fn := range fns {
		fn(e)
	}
}

// Subscribe registers fn for every subsequent Publish, after any
// already-registered subscribers. The returned function removes the
// subscription; calling it more than once is a no-op.
func (b *Bus) Subscribe(fn func(Event)) (unsubscribe func()) {
	s := &subscription{fn: fn}
	b.mu.Lock()
	b.subs = append(b.subs, s)
	b.mu.Unlock()

	return func() {
		b.mu.Lock()
		for i, cur := range b.subs {
			if cur == s {
				// Compact in place; Publish has already copied the fn values it
				// is mid-delivery on, so this never disturbs an in-flight fan-out.
				b.subs = append(b.subs[:i], b.subs[i+1:]...)
				break
			}
		}
		b.mu.Unlock()
	}
}

// On registers fn for every subsequent Publish of an event whose concrete type
// is E, narrowing the bus's untyped delivery to a single event type. Events of
// any other type are ignored. The returned function removes the subscription;
// calling it more than once is a no-op.
//
// On is the typed building block the orchestrator's reactive wiring is composed
// from: it replaces the switch-on-e.(type) a raw [Bus.Subscribe] callback would
// otherwise spell out, the same way one net/http handler binds one route.
func On[E Event](bus *Bus, fn func(E)) (unsubscribe func()) {
	return bus.Subscribe(func(e Event) {
		if typed, ok := e.(E); ok {
			fn(typed)
		}
	})
}
