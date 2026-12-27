package wirenpc

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/address"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agenttool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/retry"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	stteleven "github.com/MrWong99/Glyphoxa/pkg/voice/stt/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/vad"
	"github.com/MrWong99/Glyphoxa/pkg/voice/vad/silero"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/wire"
)

// npcMatcher builds the Address Detection matcher for one NPC: the scoring
// Matcher (ADR-0024) over that single non-Address-Only Character NPC, with the
// shipped stack. The NPC is opened by a name/alias match ("Bart, …"), after which
// the speaker's unnamed follow-ups continue into it inside the Continuation
// Window; there is no lone-NPC fallback, so an unnamed utterance with no open
// exchange routes nowhere.
//
// Multi-NPC wiring goes through [Roster.AddNPC] (the matcher's roster grows past
// the first agent via [address.Matcher.Add]); this single-agent constructor is
// retained as the unit-test seam for the one-NPC routing invariant.
func npcMatcher(npc npcSpec) *address.Matcher {
	return address.NewMatcher(address.Config{Language: "en"}, matcherAgent(npc))
}

// Provider-adapter constructors, injected as package vars so a test can spy on
// the apiKey each component receives (issue #69). The adapters expose no key
// getter, so this is the seam that pins the resolved BYOK key reaching its OWN
// adapter — a slot swap (e.g. groq.New(keys.stt)) or a dropped `cfg.keys = keys`
// would otherwise revert the feature to ENV while every providerKeys{} test
// stayed green. Production always uses the real constructors.
var (
	newLLM = llmbuild.New
	newSTT = stteleven.New
	newTTS = ttseleven.New
	// newAddressDetector is the constructor seam for the address detector (#280):
	// buildConversation dispatches through it so a test can capture the detector —
	// and the Butler GM-gate option threaded onto it — without standing up the
	// whole Conversation. The live path is orchestrator.NewAddressDetector verbatim.
	newAddressDetector = orchestrator.NewAddressDetector
)

// withSessionLLM pins the session to ONE concrete LLM (#272, #702): the provider
// of llmCfg — the effective LLM Provider Config, i.e. the primary Agent's bound
// config, else the Tenant's 'llm' row — or, with no config at all (nil: a
// row-less Tenant, or the env-only [Run] path), the deployment default
// ([Config.LLMDefault]; Groq when the deployment names none, ADR-0036). Every
// model-less NPC then gets the voice model that provider runs, so the adapter
// built, the model requested, the span label and the price row all name the
// same thing. The roster slice is copied: the caller's specs are untouched.
func (cfg Config) withSessionLLM(llmCfg *storage.ProviderConfig) Config {
	cfg.llmProviderID, _ = cfg.LLMDefault.Select(llmCfg)
	cfg.npcs = slices.Clone(cfg.npcs)
	defaultEmptyModels(cfg.npcs, cfg.llmProviderID, cfg.LLMDefault)
	return cfg
}

// llmProviderLabel maps an LLM provider id to its bounded [observe.Provider] metric
// label (#272). The id is [Config.llmProviderID], which [Config.withSessionLLM]
// sets on every session start and is never empty; an empty id is deliberately
// NOT read as Groq (#702). The wired ids equal their observe constants, so the
// cast is exact. It keeps the per-round
// LLM spans AND the spend price lookup keyed to the ACTUAL provider — a non-Groq
// adapter mislabelled groq would price (groq, claude-model) as a miss and trip caps
// on the frontier default.
func llmProviderLabel(providerID string) observe.Provider {
	return observe.Provider(providerID)
}

// The playback pump is the production [orchestrator.LookaheadPump] (#626): the same
// serialized playback path holds and releases a routed turn's pre-synthesized next
// sentence. It is wired as [orchestrator.Barge.Lookahead] in [bargeGroup]; this
// assertion pins the conformance at compile time.
var _ orchestrator.LookaheadPump = (*wire.PlaybackPump)(nil)

// conversationDeps carries everything [buildConversation] assembles the
// orchestrator pipeline from, with named fields instead of a positional
// parameter list: connectAndServe populates it from the cycle's [Config] plus
// the per-cycle constructions (tee'd synthesizer, text poster, playback pump),
// and tests populate only the fields they exercise (the zero value of every
// optional field is that feature's off state).
type conversationDeps struct {
	// bus is the cycle's voiceevent bus every stage publishes on. Required.
	bus *voiceevent.Bus
	// log receives structured logs. Required (callers pass a discard logger,
	// never nil).
	log *slog.Logger

	// npcs supplies the INITIAL Character NPCs the loop voices — their
	// addressable identity, Persona, and Voice (from the in-code seed or, via
	// [RunFromDB], the database). buildConversation assembles them into a
	// [Roster] (one address Matcher + one Cast): the detector routes against the
	// Matcher and the reply stream multiplexes across the Cast, so an utterance
	// naming an NPC is answered in that NPC's Voice and a lone NPC still catches
	// unaddressed speech. Must be non-empty.
	npcs []npcSpec
	// language is the Campaign Language of the campaign the npcs belong to: it
	// selects the Roster matcher's phonetic encoder (#199). A code with no
	// registered encoder — including the env-only path's "" — resolves to "en"
	tenantID   uuid.UUID
	campaignID uuid.UUID
	// (see matcherLanguage).
	language string

	// synth is the [tts.Synthesizer] the TTS stage drives. [Run] passes a
	// [wire.TeeSynthesizer] wrapping the real ElevenLabs synthesizer so the
	// synthesized audio is tee'd to the playback path while the orchestrator
	// keeps draining-and-dropping it (ADR-0021); a bare ElevenLabs synthesizer
	// also works (no audio is played). Must not be nil.
	synth tts.Synthesizer
	// stageMetrics receives the per-stage latency spans (A3); nil records
	// nothing (normalized to [observe.Discard]).
	stageMetrics observe.StageRecorder

	// keys are the resolved BYOK provider keys (issue #69, hybrid policy
	// ADR-0039): each adapter is constructed with its component's key, which
	// OVERRIDES that adapter's *_API_KEY env var — except an empty key (the env
	// placeholder, or the env-only [Run] path) keeps today's behavior, where the
	// adapter reads its env var at request time (ADR-0004). So a saved key
	// drives the session and an unconfigured component falls back to ENV.
	keys providerKeys
	// llmProviderID dispatches the LLM adapter off the primary Agent's
	// provider_config.provider via [newLLM] ([llmbuild.New], #272): the seed's
	// groq config (model openai/gpt-oss-120b, the #424 default, via the
	// OpenAI-compat endpoint) and the env-only "" both resolve to Groq
	// (ADR-0036), while a saved non-Groq LLM config gets its own adapter.
	// Keyless cassette tests replay the Anthropic adapter behind the same
	// llm.Provider interface.
	llmProviderID string
	// sttStreaming selects the streaming-STT transport (ADR-0042); false is the
	// byte-for-byte batch path. See [Config.STTStreaming].
	sttStreaming bool
	// sttHints are the Voice Session's recognition hints (#701): the names at the
	// table as keyterms, and optionally the Campaign Language. buildSTT hands them
	// to both STT transports. The zero value sends none. See [Config.STTKeyterms].
	sttHints sttHints

	// memory / facts / directives fill the per-turn Hot Context slots on every
	// NPC's Agent loop (#122/#126/ADR-0059); nil disables the slot (the prompt
	// is byte-identical).
	memory     agent.MemoryRecaller
	facts      agent.FactsRecaller
	directives agent.DirectiveRecaller
	location   agent.LocationRecaller

	// standInMemory / standInFacts are what a Stand-in's loop gets in place of
	// memory / facts (ADR-0066): its own player's exchanges and its own
	// Character's profile and journal. See [Config.StandInMemory].
	standInMemory func(discordUserID string) agent.MemoryRecaller
	standInFacts  agent.FactsRecaller

	// speakerName resolves a route's SpeakerID to the human speaker's display
	// name for the agent-facing transcript (the transcript-names seam); it is
	// set as [agent.Config.SpeakerName] on every NPC's loop. Must be cache-only
	// and never block; nil disables attribution (byte-identical prompt).
	speakerName func(speakerID string) string

	// playerCharacters are the campaign's bound player-character names
	// ([agent.Config.PlayerCharacters]): together with the sibling NPC names
	// derived from npcs, they render the system prompt's speaker-attribution
	// section so the model can read the speakerName prefixes. Loaded beside the
	// roster (RunFromDB, once per session start); empty — with speakerName also
	// nil on the env-only paths — keeps the prompt byte-identical.
	playerCharacters []string

	// mutes is the live per-Agent mute view (#211) and gate the live spend
	// turn gate (#130); nil is each feature's off default.
	mutes orchestrator.MuteView
	gate  orchestrator.TurnGate

	// gmSpeaker arms the Butler GM-only voice-address gate (#280, ADR-0024);
	// nil leaves the gate off. textPoster is the Butler's text-delivery sink
	// (#299), wired on butler-role specs only; nil keeps the pure-TTS path.
	gmSpeaker  func(speakerID string) bool
	textPoster func(ctx context.Context, text string) error

	// toolDeps injects the built-in knowledge Tools' read sources (S1, #296);
	// the zero value registers the Tools but reports them unavailable at
	// Execute.
	toolDeps tool.Deps

	// clipReplayLoad + clipReplaySink wire the Highlight voice-replay reactor
	// (#310); a nil loader leaves a ReplayRequested inert.
	clipReplayLoad orchestrator.ClipLoader
	clipReplaySink orchestrator.ClipSink

	// lookahead is this cycle's playback pump as the look-ahead lane (#626):
	// with it, every routed turn pre-synthesizes its NEXT sentence into the lane
	// while the current one plays, so the inter-sentence gap collapses from a cold
	// TTS TTFB to pacing overhead. nil is the feature-off default (bench / voice
	// standalone), which keeps every dispatch synchronous.
	lookahead orchestrator.LookaheadPump

	// tableTalk is the Voice Session's Table Talk ring (#696): bound as this
	// cycle's first reactor and read by every Character NPC and Stand-in loop —
	// never the Butler's (ADR-0024). nil is the feature-off default.
	tableTalk *orchestrator.TableTalk

	// replyCompleteMark builds every NPC engine with the reply_complete mark
	// (#687, [Config.ReplyCompleteMark]). false is the pre-#687 default.
	replyCompleteMark bool

	// planning is the Planning Call this cycle belongs to ([Config.planning],
	// ADR-0074): with it the roster is assembled by [rosterDepsForPlanning] — the
	// Butler answered by the call's engine — no voice LLM is built, and the floor
	// does not coalesce. nil is a Voice Session.
	planning *planningRun
}

// bargeGroup builds the barge-in group (ADR-0027) and everything that rides its
// floor for one live cycle (#453): the confirm/coalesce windows, the mute view,
// the spend gate, and the pump look-ahead lane.
//
// The live matcher is single-target (Config.MaxTargets unset ⇒ 1, ADR-0038):
// one utterance opens one turn. Ensemble Turns (ADR-0025) are not implemented.
//
// A Planning Call (d.planning) runs the floor WITHOUT the coalesce window. In a
// game session a same-target take inside the window is almost always one
// utterance the VAD split in two, and dropping the second half is the lesser
// evil. In a call every final is addressed to the Butler, so the window would
// drop real speech — the short tail of a question ("…oder?"), a "hallo" right
// after the greeting — with nothing left to answer it. With no window the tail
// supersedes the turn before it, and the call's engine merges the two
// utterances into one exchange.
//
// A call also barges differently (ADR-0074). Its Butler says "One moment." and
// then thinks in silence, and the sentence before a Tool call is spoken too, so
// a call's turn is silent for seconds after it was first heard. A Voice
// Session's barge would cut it there on any sustained sound, and a sound that
// is no speech opens no new turn: the question would go unanswered. So a call's
// barge fires only while a sentence is on the wire (AudibleOnly), and confirms
// later ([planningBargeConfirmWindow]). In the silence the pending answer is
// cancelled by a routed follow-up alone, which supersedes it.
func bargeGroup(d conversationDeps) orchestrator.Barge {
	confirm, coalesce := bargeConfirmWindow, floorCoalesceWindow
	if d.planning != nil {
		confirm, coalesce = planningBargeConfirmWindow, 0
	}
	return orchestrator.Barge{
		Confirm:     confirm,
		Coalesce:    coalesce,
		AudibleOnly: d.planning != nil,
		// Per-Agent mute (#211): the replier discards a muted addressee's route
		// before taking the floor, and a MuteCut reactor cuts the floor when the
		// speaking Agent is muted. A nil view is the feature-off default (voice
		// standalone / bench).
		Mutes: d.mutes,
		// Per-session spend soft cap (#130, ADR-0046): the replier refuses a NEW
		// turn once the session's estimated spend crosses the soft cap. A nil gate
		// is the feature-off default (no caps configured).
		Gate: d.gate,
		// Pre-synthesis pipelining (#626) over the session's playback pump.
		Lookahead: d.lookahead,
	}
}

// buildConversation assembles the orchestrator reactive pipeline: VAD (Silero)
// → STT (ElevenLabs) → Address Detection → production Reply (the Agent loop over
// Groq, with the dice Tool granted via the tool-use loop) → TTS (d.synth).
//
// All NPCs share ONE tool-engine (one client, the `dice` grant in code — Tool
// Grants are a #6 table, not yet seeded); only the per-NPC GrantSet and model
// differ (see [conversationDeps] for the per-field contracts). The returned
// Roster is the programmatic control surface for adding/removing NPCs at
// runtime (#49); the caller owns it for the cycle's lifetime.
func buildConversation(d conversationDeps) (*orchestrator.Conversation, *Roster, func(), error) {
	bus, log := d.bus, d.log
	stageMetrics := d.stageMetrics
	if stageMetrics == nil {
		stageMetrics = observe.Discard{}
	}
	if len(d.npcs) == 0 {
		return nil, nil, nil, fmt.Errorf("wirenpc: buildConversation needs at least one NPC")
	}

	engine, err := silero.New(silero.WithMinSilenceFrames(vadMinSilenceFrames))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("init Silero VAD: %w", err)
	}
	vadSession, err := engine.NewSession(vad.Config{
		SampleRate:       vadSampleRate,
		FrameSizeMs:      vadFrameMs,
		SpeechThreshold:  0.5,
		SilenceThreshold: 0.35,
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("open VAD session: %w", err)
	}
	// cleanup releases ONLY the per-cycle VAD session, which a reconnect cycle
	// (issue #44) would otherwise leak on every loop. It must NOT close the
	// engine: silero.Engine fronts the process-global parsed model (a
	// sync.Once singleton since the pure-Go forward pass, #468), and the
	// engine-is-a-singleton discipline predates that — it lives for the
	// process and is never closed here. session.Close is idempotent.
	cleanup := func() {
		_ = vadSession.Close()
	}
	// vad_hangover (#125): the fixed end-of-speech detection lag is a constant the
	// stage cannot read off the Silero session (vad.Session doesn't expose
	// minSilenceFrames), so compute it here from the same consts the session is
	// configured with — vadMinSilenceFrames*vadFrameMs (= 384 ms).
	vadHangover := vadMinSilenceFrames * vadFrameMs * time.Millisecond
	vadStage := orchestrator.NewVAD(bus, vadSession,
		orchestrator.WithVADMetrics(stageMetrics, vadHangover))

	// Speaker Lanes (ADR-0050): each Discord participant's already-separated frame
	// stream (codec stamps Frame.UserID) opens its own VAD lane, so utterances are
	// segmented and attributed per speaker. The lane factory builds a fresh Silero
	// session PER lane from the SAME process-global engine (NewSession is cheap; the
	// engine is a process singleton, never re-created) and its close releases that
	// lane's inferencer on reap (risk (b)). The default lane keeps vadSession;
	// the factory builds only the non-default lanes.
	laneVADFactory := func() (*orchestrator.VAD, func(), error) {
		sess, err := engine.NewSession(vad.Config{
			SampleRate:       vadSampleRate,
			FrameSizeMs:      vadFrameMs,
			SpeechThreshold:  0.5,
			SilenceThreshold: 0.35,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("open lane VAD session: %w", err)
		}
		v := orchestrator.NewVAD(bus, sess, orchestrator.WithVADMetrics(stageMetrics, vadHangover))
		return v, func() { _ = sess.Close() }, nil
	}

	// Bounded transient-error retry (#124, ADR-0044): one shared policy threaded
	// into all three provider stages (STT, TTS, LLM). Log-only per-attempt detail;
	// the injected time is the production timer (a live run, not a cassette), and the
	// per-stage deadlines stay the hard bound the loop never extends.
	retryPolicy := retry.Policy{Log: log}

	sttWiring := buildSTT(d, stageMetrics, retryPolicy)
	sttStage, streamMgr, laneStreamFactory := sttWiring.stage, sttWiring.stream, sttWiring.laneStreams
	ttsStage := orchestrator.NewTTS(bus, d.synth, ttsStageOptions(stageMetrics, retryPolicy)...)

	// Tool Grants are now DB-backed and hydrated per NPC (#113, ADR-0029): each
	// NPC carries its own grants (spec.grants — from its tool_agent_grant rows on
	// the DB path, the in-code default on the env-only path), resolved into a
	// per-NPC GrantSet against ONE shared Registry. So the LLM only ever sees the
	// Tools that NPC is granted, and an NPC with no grant rows is shown no Tool at
	// all — least-privilege, data-driven, not compiled in.
	//
	// Groq is the live LLM provider (see the function doc). Its key is keys.llm:
	// the decrypted saved BYOK key (issue #69) when one is configured, otherwise
	// "" so the adapter falls back to GROQ_API_KEY at request time (BYOK,
	// ADR-0004) — export it from the keyring before an env-only live run
	// (docs/agents/live-npc-run.md). There is no Anthropic key, so wiring the
	// Anthropic adapter here would pass the keyless cassette tests (which replay
	// Anthropic) but fail the live run — Groq is the only correct default for a
	// runnable NPC. The Groq client and the Registry are shared across every NPC
	// — only the GrantSet differs per NPC — so N NPCs reuse one client rather than
	// each opening their own.
	// Dispatch the LLM adapter off the session's resolved provider id (#272, #702):
	// the Agent's or Tenant's Provider Config, else the deployment default
	// ([Config.withSessionLLM]) — Groq when the deployment names none (ADR-0036),
	// so the seed's groq config and the keyless cassette gate are unchanged. The
	// bare "" a unit test may hand in here is still the code default.
	//
	// A Planning Call (ADR-0074) builds none of that: its Butler is answered by
	// the call's own engine, so there is no voice LLM to construct, no voice-LLM
	// key to hold and no Tool registry of the voice surface.
	var deps rosterDeps
	if d.planning != nil {
		deps = rosterDepsForPlanning(d, newTTS(d.keys.tts))
	} else {
		provider, err := newLLM(d.llmProviderID, d.keys.llm)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("wirenpc: build LLM provider: %w", err)
		}
		reg := tool.BuiltinRegistry(d.toolDeps)
		engineFor := cycleEngineFactory(d, bus, provider, reg, stageMetrics, retryPolicy)
		deps = rosterDepsForLive(d, engineFor, newTTS(d.keys.tts), 16)
	}

	// Assemble the initial roster: each AddNPC registers the NPC's routing Agent
	// in the Matcher and its Replier (over a per-NPC engine carrying that NPC's
	// GrantSet) in the Cast. The Matcher is built from the first NPC and grown for
	// the rest.
	roster := newRoster(deps)
	for _, npc := range d.npcs {
		roster.AddNPC(npc)
	}

	// Butler GM-only voice-address gate (#280, ADR-0024): WithButlerGMGate reads
	// the utterance's SpeakerID (ADR-0050 attribution) to keep the Butler a
	// GM-only voice address. A nil gmSpeaker (voice standalone / bench) passes a
	// nil gate — off, so every Butler route publishes exactly as before.
	detector := newAddressDetector(roster.matcher, orchestrator.WithButlerGMGate(d.gmSpeaker))

	conv, err := orchestrator.NewConversation(bus, vadStage, sttStage, ttsStage,
		orchestrator.WithDetector(detector),
		// B1: stream the reply sentence-by-sentence so first audio begins after the
		// first sentence, not the whole completion. The agenttool Engine implements
		// agent.StreamingEngine (it streams the final answer round), so the Cast's
		// reply stream dispatches each sentence as it lands, to the addressed NPC.
		orchestrator.WithReply(orchestrator.ReplyStrategy{Stream: roster.cast.ReplyStream()}),
		// Barge-in (ADR-0027) and everything that rides its floor, declared as one
		// group (#453). A human talking over Bart cancels his turn: the confirm
		// window must be > 0 against a live mic — a zero window let the addressing
		// user's own continued speech (single shared VAD session, no speaker
		// identity) cancel the turn it had just triggered, which is the 20s
		// self-cancel the latency investigation found. With B1 a confirmed barge
		// cancels mid-generation, not just pending dispatch.
		orchestrator.WithBargeIn(bargeGroup(d)),
		// Streaming STT (ADR-0042, issue #180): a nil manager is byte-for-byte the
		// batch path, so this option is unconditional — buildStreamManager returns nil
		// when streaming is switched off (GLYPHOXA_STT_STREAMING=0) or the adapter is
		// not a StreamingRecognizer.
		orchestrator.WithStreamingSTT(streamMgr),
		// Speaker Lanes (ADR-0050): attributed inbound frames open per-speaker VAD
		// lanes so utterances are segmented and attributed independently. A single
		// participant still gets one lane transcribed exactly as today; the default
		// (unattributed) lane carries the silence clock. Unconditional — the factory is
		// only invoked for a non-empty SpeakerID.
		orchestrator.WithSpeakerLanes(laneVADFactory),
		// Per-lane streaming STT under the env cap (ADR-0042 × ADR-0050). A nil factory
		// (batch default) leaves the lanes batch-only, so this is unconditional.
		orchestrator.WithLaneStreamingSTT(laneStreamFactory, streamMaxLanes()),
		// GM /say direct speech (#295, ADR-0010): a DirectSpeech reactor renders a
		// SpeakRequested (the /say slash command) to TTS in the addressed NPC's Voice,
		// looked up from THIS roster. It shares the barge-in floor (so a human barge
		// cancels a /say) and the barge group's spend gate, but bypasses mute (GM
		// puppeteering). The session Manager publishes SpeakRequested; the lookup is
		// always wired so /say works whenever a session is live.
		orchestrator.WithDirectSpeech(roster.Voice),
		// Highlight voice replay (#310, ADR-0051): a ClipReplay reactor plays a promoted
		// Highlight's clip into the live voice channel on a ReplayRequested, loading the
		// clip via clipReplayLoad and pushing its chunks to the session's PlaybackPump.
		// It shares the barge-in floor (so a human barge cancels a replay). A nil loader
		// is the feature-off default — the sink is always the live pump, so this is safe
		// to wire unconditionally; Register only binds the reactor when the loader is set.
		orchestrator.WithClipReplay(d.clipReplayLoad, d.clipReplaySink),
		// Table Talk (#696, ADR-0059): the Voice Session's ring, bound first on this
		// cycle's bus so it folds every final and delivered sentence the room
		// heard. nil (GLYPHOXA_TABLE_TALK=0, tests, bench) binds nothing.
		orchestrator.WithTableTalk(d.tableTalk),
		// Handles failures the reactors fire off the audio loop: the replier's TTS
		// dispatch and the segmenter's off-loop STT call (#24). The wrapped error
		// names its stage (orchestrator.TTS.Dispatch / orchestrator.STT.Transcribe).
		orchestrator.WithErrorHandler(func(err error) {
			log.Warn("voice pipeline stage failed", "err", err)
		}),
	)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("wirenpc: assemble conversation: %w", err)
	}
	return conv, roster, cleanup, nil
}

// sttWiring is the STT half of one cycle's pipeline: the batch stage, the default
// lane's stream manager and the per-Speaker-Lane manager factory. The last two
// are nil on the batch-only path.
type sttWiring struct {
	stage       *orchestrator.STT
	stream      *orchestrator.StreamManager
	laneStreams func(speakerID string) *orchestrator.StreamManager
}

// buildSTT assembles the STT half of the pipeline. ONE recognizer instance backs
// both the batch stage and — when streaming is enabled and the adapter supports
// it — the stream managers (the ElevenLabs Client is both a batch stt.Recognizer
// and a stt.StreamingRecognizer, ADR-0042).
//
// It is a named function because the session's recognition hints (d.sttHints,
// #701) cross here THREE times — into the batch client at construction and into
// both stream-manager builders — and dropping any one has no other observable
// consequence: everything still transcribes, the names are just misheard again on
// that transport.
func buildSTT(d conversationDeps, stageMetrics observe.StageRecorder, retryPolicy retry.Policy) sttWiring {
	// The client gets the session's logger for the one thing it decides alone: to
	// carry on without keyterms after the provider refused the list (fail open).
	var recognizer stt.Recognizer = newSTT(d.keys.stt, append(d.sttHints.clientOptions(), stteleven.WithLogger(d.log))...)
	return sttWiring{
		stage: orchestrator.NewSTT(d.bus, recognizer,
			orchestrator.WithSTTMetrics(stageMetrics, observe.ProviderElevenLabs),
			orchestrator.WithSTTRetry(retryPolicy)),
		stream: buildStreamManager(recognizer, d.sttStreaming, stageMetrics, d.log, d.sttHints.streamOptions()...),
		// Per-lane streaming STT (ADR-0042 × ADR-0050): each Speaker Lane opens its
		// own stream (stamping its SpeakerID on partials) under a concurrency cap, so
		// concurrent sockets track concurrent speakers, not channel size. Nil unless
		// streaming is on AND the adapter streams — the byte-for-byte batch default.
		laneStreams: buildLaneStreamFactory(recognizer, d.sttStreaming, stageMetrics, d.log, d.sttHints.streamOptions()...),
	}
}

// engineFactory builds the per-NPC engine constructor buildConversation hands the
// Roster: one shared Groq provider + Registry, one engine per NPC differing only
// by GrantSet and model. It is a named function (not an inline closure) so the
// model-threading contract (#227) is unit-testable with a fake provider that
// captures the [llm.Request].
//
// spec.model — resolved from the Agent's LLM provider_config (loadCampaignNPCs),
// tenant-level row as fallback — flows verbatim into the request. Empty passes
// through as "" so the openaicompat adapter fills [groq.DefaultModel]; there is
// NO defaulting duplicated here (the AC "empty → provider default" is proven at
// the adapter). language selects the dice gate's keyword set (#226). provName is
// the ACTUAL LLM provider (#272): it labels the per-round LLM spans (A3) AND keys
// the spend price lookup, so a non-Groq adapter is not mispriced as groq.
// extra are appended after the defaults: the live cycle passes
// [agenttool.WithReplyCompleteMark] when [Config.ReplyCompleteMark] is on (#687).
func engineFactory(provider llm.Provider, reg *tool.Registry, language string, stageMetrics observe.StageRecorder, provName observe.Provider, retryPolicy retry.Policy, extra ...agenttool.EngineOption) func(npcSpec) agent.Engine {
	return func(spec npcSpec) agent.Engine {
		opts := []agenttool.EngineOption{
			// The per-round LLM spans (A3) and the spend price lookup are labelled with
			// the actual provider (#272). The no-op recorder keeps the keyless path
			// silent; the live binary / benchmark inject a real one.
			agenttool.WithMetrics(stageMetrics, provName),
			// The dice gate selects its keyword set by Campaign Language (#226), so a
			// German campaign arms the dice Tool for German roll requests instead of
			// gating it out and forcing the model to improvise the roll.
			agenttool.WithLanguage(language),
			// Bounded transient-error retry around the LLM start call (#124, ADR-0044):
			// the same shared policy the STT/TTS stages carry, so one 429/5xx rides
			// through inside the per-turn deadline.
			agenttool.WithRetry(retryPolicy),
			// ADR-0071 amendment: the Butler keeps the lookup-intent gate (its
			// web_search grant is on by default); Character NPCs that explicitly
			// opted into web_search decide for themselves when to search.
			agenttool.WithWebSearchLookupGate(spec.role == string(storage.AgentRoleButler)),
			// ADR-0030 amendment (2026-12-27): allow DirectWrite tools inline
			// only on the Butler's voice loop (never Character NPCs or Stand-ins).
			// AllowWritesAfterUntrusted remains strictly false in live voice.
			agenttool.WithAllowButlerDirectWrite(spec.role == string(storage.AgentRoleButler)),
		}
		return agenttool.NewEngine(provider, tool.NewGrantSet(reg, spec.grants...), spec.agentID, spec.model, 0, 0,
			append(opts, extra...)...)
	}
}

// cycleEngineFactory is [engineFactory] as one live cycle configures it from its
// conversation deps: the Campaign Language, the session's provider label, the
// reply_complete mark (#687, ADR-0028 amendment 2026-12-03) when
// d.replyCompleteMark is on, and notable tool-result publishing onto bus (#694).
func cycleEngineFactory(d conversationDeps, bus *voiceevent.Bus, provider llm.Provider, reg *tool.Registry, stageMetrics observe.StageRecorder, retryPolicy retry.Policy) func(npcSpec) agent.Engine {
	var extra []agenttool.EngineOption
	if d.replyCompleteMark {
		extra = append(extra, agenttool.WithReplyCompleteMark())
	}
	base := engineFactory(provider, reg, d.language, stageMetrics, llmProviderLabel(d.llmProviderID), retryPolicy, extra...)
	if bus == nil {
		return base
	}
	return func(spec npcSpec) agent.Engine {
		onTool := agenttool.WithOnToolExecuted(func(name, content string) {
			if name != "dice" {
				return
			}
			summary := content
			if runes := []rune(summary); len(runes) > 160 {
				summary = string(runes[:160])
			}
			bus.Publish(voiceevent.ToolExecuted{
				At:        time.Now(),
				AgentName: spec.name,
				Tool:      name,
				Summary:   summary,
			})
		})
		opts := make([]agenttool.EngineOption, 0, len(extra)+1)
		opts = append(opts, extra...)
		opts = append(opts, onTool)
		return engineFactory(provider, reg, d.language, stageMetrics, llmProviderLabel(d.llmProviderID), retryPolicy, opts...)(spec)
	}
}

// buildStreamManager returns the streaming-STT manager when streaming is enabled
// AND the wired recognizer implements [stt.StreamingRecognizer], else nil (the
// byte-for-byte batch default). It is the selection seam (ADR-0042, issue #180):
// keeping it a small pure function lets the gating be unit-tested without standing
// up the whole Silero VAD pipeline. The provider label is elevenlabs (the only
// streaming STT adapter in the MVP matrix, ADR-0039). log receives the manager's
// dial-failure / reconnect / session-ended lines. hints are the session's
// recognition hints as manager options ([sttHints.streamOptions]); every session
// the manager dials is opened with them.
func buildStreamManager(recognizer stt.Recognizer, streaming bool, stageMetrics observe.StageRecorder, log *slog.Logger, hints ...orchestrator.StreamManagerOption) *orchestrator.StreamManager {
	if !streaming {
		return nil
	}
	sr, ok := recognizer.(stt.StreamingRecognizer)
	if !ok {
		// Opting in but the wired provider can't stream is a misconfiguration worth
		// surfacing — otherwise the operator sees the batch path with no hint why.
		if log != nil {
			log.Warn("STT streaming requested but provider does not support it; using batch")
		}
		return nil
	}
	return orchestrator.NewStreamManager(sr, append([]orchestrator.StreamManagerOption{
		orchestrator.WithStreamMetrics(stageMetrics, observe.ProviderElevenLabs),
		orchestrator.WithStreamLogger(log),
		// This is the DEFAULT (unattributed) lane. Inbound Discord frames are
		// speaker-stamped, so real speech lands on the per-speaker lanes and this
		// lane normally never speaks: dial it on its first speech rather than hold
		// a kept-alive realtime connection open for the whole Voice Session (#702).
		orchestrator.WithStreamDialOnDemand(),
	}, hints...)...)
}

// defaultStreamMaxLanes caps the per-lane streaming-STT sockets of one Voice
// Session (ADR-0050, amended 2026-11-22). A lane holds its connection for as long
// as it lives — kept alive across silence, released when the lane is reaped — so
// live connections equal the Speaker Lanes alive, not the concurrent speakers and
// not the channel size. Sized for a typical active table; past it a lane
// transcribes pure batch.
const defaultStreamMaxLanes = 4

// streamMaxLanes reads the per-lane streaming concurrency cap from
// GLYPHOXA_STT_STREAM_MAX_LANES. Absent, empty, or unparseable → [defaultStreamMaxLanes]
// (a typo must not silently change behaviour). An explicit "0" IS honoured — it
// disables per-lane streaming (0 lanes stream) while the default lane keeps its own
// stream; a negative value is invalid and falls back to the default (finding 7).
func streamMaxLanes() int {
	v := os.Getenv("GLYPHOXA_STT_STREAM_MAX_LANES")
	if v == "" {
		return defaultStreamMaxLanes
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return defaultStreamMaxLanes
	}
	return n // 0 = explicitly disabled
}

// buildLaneStreamFactory returns the per-Speaker-Lane [orchestrator.StreamManager]
// factory when streaming is enabled AND the wired recognizer streams, else nil (the
// batch default). It is the lane analogue of [buildStreamManager]: each lane's
// manager stamps its SpeakerID on partials (ADR-0050). The provider label is
// elevenlabs (the only streaming STT adapter in the MVP matrix, ADR-0039).
func buildLaneStreamFactory(recognizer stt.Recognizer, streaming bool, stageMetrics observe.StageRecorder, log *slog.Logger, hints ...orchestrator.StreamManagerOption) func(speakerID string) *orchestrator.StreamManager {
	if !streaming {
		return nil
	}
	sr, ok := recognizer.(stt.StreamingRecognizer)
	if !ok {
		return nil
	}
	return func(speakerID string) *orchestrator.StreamManager {
		return orchestrator.NewStreamManager(sr, append([]orchestrator.StreamManagerOption{
			orchestrator.WithStreamMetrics(stageMetrics, observe.ProviderElevenLabs),
			orchestrator.WithStreamLogger(log),
			orchestrator.WithStreamSpeakerID(speakerID),
		}, hints...)...)
	}
}

// playbackPump is the live cycle's playback pump at the seam the pipeline needs
// it: a playback sink (the Highlight clip-replay target, #310) that is ALSO the
// held look-ahead lane (#375, #626). The production implementation is
// [wire.PlaybackPump]; the interface exists so the hand-off below is testable
// without a Discord voice Session.
type playbackPump interface {
	HandleSentence(ctx context.Context, chunks <-chan tts.AudioChunk)
	orchestrator.LookaheadPump
}

// cycleConversationDeps assembles the pipeline's dependencies for one live cycle:
// the run Config's long-lived collaborators plus the three objects this cycle
// built — the tee'd synthesizer, the playback pump, and the Butler's text poster.
//
// It is a named function rather than an inline literal because the pump crosses
// here TWICE, as the clip-replay sink and as the look-ahead lane, and the lane
// hand-off has no other observable consequence in tests: drop it and everything
// still builds and passes while routed turns quietly stop pre-synthesizing and the
// inter-sentence gap grows back by one cold TTS TTFB.
func cycleConversationDeps(bus *voiceevent.Bus, log *slog.Logger, cfg Config, synth tts.Synthesizer, pump playbackPump, textPoster func(ctx context.Context, text string) error) conversationDeps {
	return conversationDeps{
		bus:              bus,
		log:              log,
		tenantID:         cfg.TenantID,
		campaignID:       cfg.CampaignID,
		npcs:             cfg.npcs,
		language:         cfg.language,
		synth:            synth,
		stageMetrics:     cfg.StageMetrics,
		keys:             cfg.keys,
		llmProviderID:    cfg.llmProviderID,
		sttStreaming:     cfg.STTStreaming,
		sttHints:         cfg.sttHints,
		memory:           cfg.Memory,
		facts:            cfg.Facts,
		directives:       cfg.Directives,
		location:         cfg.Location,
		standInMemory:    cfg.StandInMemory,
		standInFacts:     cfg.StandInFacts,
		speakerName:      cfg.SpeakerName,
		playerCharacters: cfg.playerCharacters,
		mutes:            cfg.Mutes,
		gate:             cfg.Gate,
		gmSpeaker:        cfg.GMSpeaker,
		toolDeps:         cfg.ToolDeps,
		textPoster:       textPoster,
		clipReplayLoad:   cfg.ClipReplayLoader,
		clipReplaySink:   orchestrator.ClipSink(pump.HandleSentence),
		// The same pump is the look-ahead lane: a routed turn holds its NEXT sentence
		// there while the current one plays, so that sentence's TTS startup burns
		// during playback instead of opening an audible gap (#626).
		lookahead:         pump,
		tableTalk:         cfg.tableTalk,
		replyCompleteMark: cfg.ReplyCompleteMark,
		planning:          cfg.planning,
	}
}

// ttsStageOptions are the live TTS stage's options. tts_total + tts-stage
// provider health (#125): ElevenLabs is the wired TTS provider (ADR-0039), so the
// spans are labelled elevenlabs. Usage metering stamps each sentence with the
// model the adapter synthesizes it on (#702, ttseleven.ModelOf — the voice's
// model_id or the adapter default), so the spend meter and the Usage Ledger
// price eleven_v4_turbo at its half-credit rate.
func ttsStageOptions(rec observe.StageRecorder, retryPolicy retry.Policy) []orchestrator.TTSOption {
	return []orchestrator.TTSOption{
		orchestrator.WithTTSMetrics(rec, observe.ProviderElevenLabs),
		orchestrator.WithTTSModel(ttseleven.ModelOf),
		orchestrator.WithTTSRetry(retryPolicy),
	}
}
