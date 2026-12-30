// Package wirenpc constructs the one hardcoded Character NPC live voice loop for
// the MVP `voice` mode (task #4): it builds the Discord audio Manager, joins a
// voice channel, assembles the orchestrator pipeline with the production Agent
// loop as the StreamReplyFunc, and runs the audio loop via pkg/voice/wire.
//
// "Hardcoded" means the NPC's Persona, Voice, and provider selection live in
// code here (no DB); task #5 swaps this for a DB-loaded Agent. Credentials are
// runtime-only and never compiled in: the Discord token and provider API keys
// come from the environment or, on the DB-load path, from the decrypted saved
// provider_config (BYOK, ADR-0004/0039, issue #69).
package wirenpc

import (
	"context"
	"log/slog"
	"time"

	"github.com/disgoorg/disgo/bot"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/recording"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

const (
	// vadSampleRate is the PCM rate the VAD/STT stages run at; Silero v5 accepts
	// 8 kHz or 16 kHz, and the STT cassettes were recorded at 16 kHz.
	vadSampleRate = 16000
	// vadFrameMs is the orchestrator frame size; the inbound codec must reframe
	// Discord's 48 kHz Opus to this 16 kHz / 32 ms (512-sample) cadence.
	vadFrameMs = 32
	// vadMinSilenceFrames is the consecutive sub-threshold frames Silero needs to
	// leave the speaking state — the end-of-speech hangover, a fixed cost on every
	// turn before STT can start (B3). Lowered from silero's default 15 (480 ms) to
	// 12 (384 ms), a ~96 ms per-turn win.
	//
	// The plan proposed 8 (256 ms), but the corpus validation
	// (TestB3_HangoverTuning_CorpusSegmentation) refuted it: at 8 the purpose-built
	// two-utterance-test clip splits a single utterance at an internal pause
	// (3 segments instead of its designed 2) — the exact clipped-tail / premature-
	// cut failure mode the task warned against. That clip only recovers its correct
	// count at 11; 12 keeps it correct with one frame of margin against real-mic
	// variation. The longer natural ttrpg intros have inter-sentence pauses that
	// any value below 15 splits, so they are excluded from the equality gate — that
	// is a (benign) extra turn boundary at a real pause, not a mid-word cut.
	vadMinSilenceFrames = 12

	// elevenGeorgeVoiceID is the ElevenLabs "George" public preset — a neutral
	// stand-in voice for the NPC.
	elevenGeorgeVoiceID = "JBFqnCBsd6RMkjVDRZzb"

	// bargeConfirmWindow is how long continuous inbound speech must persist before
	// it counts as a barge and yields Bart's floor (ADR-0027). It must be > 0
	// against a live mic: with a single shared VAD session (ADR-0019) the events
	// carry no speaker identity, so the addressing user's OWN continued speech —
	// or a VAD split of one utterance into two segments — fires a fresh
	// speech_start while Bart holds the floor. A zero window yields on that instant
	// and cancels the in-flight TTS POST (the "context canceled" self-cancel that
	// produced the 20s wait — see the #19 latency investigation).
	// 250ms debounces a speaker finishing their own sentence from a genuine
	// interruption; it is the minimum until per-participant VAD (ADR-0019) can gate
	// barge on speaker != the turn's addresser.
	bargeConfirmWindow = 250 * time.Millisecond

	// planningBargeConfirmWindow is the confirm window of a Planning Call
	// (ADR-0074). A call's barge fires only while a sentence of the answer is
	// on the wire ([bargeGroup]), and a sound that cuts it there and is no
	// speech — an "mhm", a cough, a laugh — opens no new turn: the rest of the
	// answer is lost and nothing follows. The longer the window, the fewer
	// such sounds outlast it: a backchannel of 350 ms, which a Voice Session's
	// 250 ms would cut on, has ended (VADVoicingStopped disarms the window)
	// before 600 ms. The price is that a real interruption cuts the Butler
	// 350 ms later, which matters less at a desk than at the table.
	planningBargeConfirmWindow = 600 * time.Millisecond

	// floorCoalesceWindow closes root cause #2 of the latency investigation: a
	// turn's unit is a VAD segment, not a user utterance, so one utterance split by
	// VAD into two STT segments opens two turns and the second's Floor.Take cancels
	// the first mid-synthesis (a self-cancel with no barge). A Floor.Take landing
	// within this window of the previous one is treated as the same utterance
	// continuing and yields to the in-flight turn instead of superseding it, so one
	// utterance maps to one turn. Sized a hair above the end-of-speech hangover
	// (vadMinSilenceFrames*vadFrameMs = 12*32 = 384ms) so two segments split at an
	// internal pause coalesce, while a genuine new utterance after a real
	// conversational gap (turn-taking pauses run hundreds of ms longer) still opens
	// its own turn.
	floorCoalesceWindow = 600 * time.Millisecond
)

// BartPersona is the Character NPC Persona (CONTEXT.md "Persona") for the MVP
// slice. Exported so the `seed` command writes the same Persona text the in-code
// NPC used, and the DB-load equivalence test can compare against it.
const BartPersona = `You are Bart, the gruff but warm-hearted innkeeper of the Prancing Pony.
You speak in short, vivid sentences with a tavern-keeper's cadence. You know the
local rumors, the regulars, and the price of a room. Stay in character; never
mention being an AI.`

// npcSpec is everything needed to bring one Character NPC to life: its
// addressable identity, Persona, Voice, and aliases. The hardcoded slice (#4)
// built this from consts; task #5 loads it from the DB (see agentspec.go), and
// both paths produce the same Conversation.
type npcSpec struct {
	agentID string
	name    string
	persona string
	voice   tts.Voice
	aliases []string
	// grants are this NPC's Tool Grants (ADR-0029): the DB-path (RunFromDB)
	// hydrates them from the Agent's tool_agent_grant rows, the env-only path
	// uses the in-code default. buildConversation resolves each into a
	// per-NPC GrantSet against the shared Registry, so the LLM only ever sees the
	// Tools this NPC is granted (#113). nil ⇒ granted nothing.
	grants []tool.Grant
	// role is this Agent's Role (CONTEXT.md "Agent Role"): "butler" or "character"
	// (empty ⇒ character, the pre-#299 default). It flows into the routing target's
	// AgentRole so the matcher's Butler GM-gate and the detector can tell the two
	// apart, and it gates the Butler-only wiring (default persona, text delivery,
	// voice-gap logging) in loadCampaignRoster / rosterDepsForLive.
	role string
	// addressOnly marks an Agent reachable only by an explicit name match (the
	// Butler, ADR-0024): matcherAgent stamps it onto the address.Agent so ambient
	// heuristics (continuation, single-NPC fallback) never route to it. false ⇒ a
	// normal Character NPC (the pre-#299 default).
	addressOnly bool
	// model is the Groq model id this NPC's engine runs (#227): loadCampaignNPCs
	// resolves it from the Agent's LLM provider_config, falling back to the
	// tenant-level LLM row. Empty means "adapter default" — it flows verbatim into
	// [llm.Request.Model], where the openaicompat adapter fills [groq.DefaultModel]
	// — so there is no defaulting duplicated here. Read once per session start
	// (like keys and grants); a change applies on the NEXT Voice Session.
	model string
	// speakerID is set on a Stand-in only (ADR-0066): the Discord id of the
	// Character's player. matcherAgent makes it the one speaker who can never
	// address this entry, and the Replier recalls that speaker's exchanges.
	speakerID string
}

// hardcodedNPC is the original in-code "Bart" definition. It is the seed source
// for the DB row (the `seed` command) and the equivalence target for the
// DB-load path: loading Bart from a seeded DB must reproduce exactly this.
func hardcodedNPC() npcSpec {
	return npcSpec{
		agentID: "bart",
		name:    "Bart",
		persona: BartPersona,
		// npcVoice() carries pcm_48000 plus the conversational default-model settings
		// (ttseleven.DefaultSettings: eleven_v4_turbo, stability/similarity/speaker-boost). It is both the
		// seed source for the DB row and the #14 live-voice value, so the outbound
		// codec path is encode-only (Discord Opus is 48 kHz — no resampler).
		voice:   npcVoice(),
		aliases: []string{"innkeeper", "barkeep"},
		// The env-only path has no DB to hydrate from, so it carries the in-code
		// default grant (dice) directly — the persisted equivalent the seed writes
		// for the DB path (#113).
		grants: []tool.Grant{{ToolName: diceToolName}},
	}
}

// ClientProvider yields the standing shared Discord client a Voice Session cycle
// borrows (ADR-0010 amendment, #102). It returns an error while the presence is
// in its wait-state (no Bot token) or rebuilding; the reconnect loop treats that
// as a transient failure and retries. See [Config.Client].
type ClientProvider func(ctx context.Context) (*bot.Client, error)

// Config configures a [Run] of the live NPC voice loop.
type Config struct {
	// Token is the Discord bot token (from DISCORD_BOT_TOKEN). Required.
	Token string
	// Guild and Channel are the Discord snowflake IDs of the server and voice
	// channel to join. Required.
	Guild   string
	Channel string
	// TenantID is the owning Tenant of the active Voice Session, stamped onto
	// per-turn GlyphoxaCaller contexts alongside CampaignID.
	TenantID uuid.UUID
	// CampaignID is the bound Active Campaign whose roster this loop voices (#323).
	// RunFromDB loads THIS campaign's Character NPCs + Language via the
	// campaign-scoped loader — it never resolves the seed campaign by name. The
	// session Manager sets it in Start alongside Token/Guild/Channel (the id is
	// already in hand from CreateVoiceSession); the standalone voice-mode entrypoint
	// resolves it from the Active-Campaign policy before calling RunFromDB. An
	// uuid.Nil value is a caller bug: RunFromDB refuses to start loudly rather than
	// silently voicing the wrong (seed) roster.
	CampaignID uuid.UUID
	// PrivacyPolicyURL is the deployment's published privacy-policy page
	// (GLYPHOXA_PRIVACY_POLICY_URL, #518's SPA route in the reference deployment).
	// The Bot links it from the transcription disclosure it posts at Voice Session
	// start (#519) — the players at the table are data subjects who may never open
	// the web app, so the voice channel is the only place that reaches them. Empty
	// posts the disclosure WITHOUT a link rather than a broken one.
	PrivacyPolicyURL string
	// Client, when non-nil, is the standing shared Discord client the boot-owned
	// presence owns (ADR-0010 amendment, #102): connectAndServe borrows it per
	// cycle instead of constructing its own with disgo.New / OpenGateway, and does
	// NOT close it at cycle end (the presence owns its lifecycle). A provider error
	// (the presence is in its wait-state, or rebuilding) fails the cycle, so
	// runWithReconnect backs off and retries — self-healing across presence
	// rebuilds. nil keeps today's per-cycle client (env-only voice mode, unchanged).
	Client ClientProvider
	// GatewayBudget observes this loop's gateway session establishments, classifying
	// IDENTIFY vs RESUME and warning as the per-application IDENTIFY budget nears
	// Discord's 1000/token/24h limit (#486). It is attached ONLY to a per-cycle
	// (owned) client this loop builds; the borrowed standing client (Client != nil)
	// is instrumented by the presence that owns it, so it is not double-counted. nil
	// disables the observation (env-only bench paths).
	GatewayBudget GatewayBudgetRecorder
	// IdentifyBudgetStore persists the per-application IDENTIFY token bucket in
	// Postgres so multiple processes share one budget and restarts do not refill
	// the burst (#686). Nil falls back to the process-wide in-memory pacer.
	// RunFromDB populates this from its pool when left nil.
	IdentifyBudgetStore IdentifyBudgetStore
	// Logger receives structured logs; nil discards them.
	Logger *slog.Logger
	// Metrics receives the hot-path voice counters/gauges (A2): inbound frame
	// drops/undecodables and the sessions gauge. nil discards them. The same
	// recorder is handed to the audio Manager (Session open/close, playback) and
	// the inbound [wire.Pipeline] (undecodable frames) so one run's counters share
	// a single sink. The orchestrator-sibling latency recorder (the SLO
	// histograms) is wired separately off the bus — see buildConversation.
	Metrics gxvoice.MetricsRecorder
	// StageMetrics receives the orchestrator-side per-stage / per-turn latency
	// spans (A3): the per-LLM-round span from the agenttool adapter, and (once
	// the bus subscriber lands) the derived stage histograms. nil records
	// nothing. The live binary injects the Prometheus adapter; the benchmark
	// injects its own; the keyless default is the no-op recorder.
	StageMetrics observe.StageRecorder
	// STTStreaming puts the voice loop on the streaming-STT transport (ADR-0042):
	// when the wired STT recognizer supports it, utterances stream over a
	// persistent websocket and finalize on a local-VAD manual commit, with the
	// batch adapter as automatic fallback. The zero value is OFF — the batch path
	// byte-for-byte, which is what tests and rigs that build a Config get — while
	// the binary turns it ON unless GLYPHOXA_STT_STREAMING says otherwise
	// (cmd/glyphoxa sttStreaming, default on since #702).
	STTStreaming bool
	// STTKeyterms biases the recognizer towards the names at the table (#701,
	// ADR-0042 amendment 2026-11-22): the Cast NPCs' names and aliases, the
	// Butler's and the player characters' are sent as keyterms on BOTH STT
	// transports, so "Flo" stops arriving as "So" or "Flow". The list is built
	// once per Voice Session ([sessionSTTTerms]); a roster edit applies on the next
	// session. The zero value is OFF — the pre-#701 requests, which is what tests
	// and rigs that build a Config get — while the binary turns it ON unless
	// GLYPHOXA_STT_KEYTERMS says otherwise (cmd/glyphoxa sttKeyterms).
	STTKeyterms bool
	// STTLanguageHint pins the recognizer to the Campaign Language (language_code
	// on both transports) instead of letting it detect the language per utterance.
	// OFF by default and in the binary (GLYPHOXA_STT_LANGUAGE_HINT opts in): a
	// table that mixes languages needs auto-detection.
	STTLanguageHint bool
	// TTSTransport selects how the cycle's ElevenLabs client synthesizes (#702):
	// the zero value and [ttseleven.TransportHTTP] are the per-sentence HTTP
	// stream, byte-for-byte; [ttseleven.TransportWS] moves sentences of the v3/v4
	// model families onto pooled Text-to-Dialogue websockets. Parsed from
	// GLYPHOXA_TTS_TRANSPORT in cmd/glyphoxa.
	TTSTransport ttseleven.Transport
	// TableTalk gives every Character NPC and Stand-in of the Voice Session the
	// Table Talk block (CONTEXT.md "Table Talk", ADR-0059 amendment 2026-12-03):
	// what the room heard in the last few minutes, read from one session-lived
	// ring [Run] builds and every reconnect cycle rebinds. The Butler never gets it
	// (ADR-0024). The zero value is OFF — the pre-#696 prompts, which is what tests
	// and rigs that build a Config get — while the binary turns it ON unless
	// GLYPHOXA_TABLE_TALK says otherwise (cmd/glyphoxa tableTalk).
	TableTalk bool
	// tableTalk is this Voice Session's ring, built by [Run] when TableTalk is
	// set and copied by value into every cycle; nil = off.
	tableTalk *orchestrator.TableTalk
	// ReplyCompleteMark lets an Agent end its Turn on the round that spoke the
	// answer and filed a Knowledge Proposal (#687, ADR-0028 amendment
	// 2026-12-03): the Engine's tool loops declare and honor the optional
	// reply_complete mark ([agenttool.WithReplyCompleteMark]), so a marked
	// proposal round is not followed by a second generation that answers again.
	// OFF by default and in the binary — the pre-#687 follow-up round;
	// GLYPHOXA_REPLY_COMPLETE_MARK opts in (cmd/glyphoxa replyCompleteMark).
	ReplyCompleteMark bool
	// Bus, when non-nil, is the process-wide voiceevent.Bus the orchestrator
	// publishes onto INSTEAD of a fresh per-cycle bus (issue #73, ADR-0014).
	// The web tier injects ONE bus so the SSE transcript relay can subscribe
	// once and keep seeing events across reconnect cycles AND across sessions
	// (single active session, ADR-0039). nil (the env-only voice/bench paths)
	// keeps today's behavior: connectAndServe makes its own per-cycle bus.
	Bus *voiceevent.Bus
	// npcs are the Character NPCs this loop voices. Run resolves them: RunFromDB
	// loads all Character NPCs in the campaign from storage; the env-only Run path
	// seeds the single hardcoded NPC when the slice is empty. The roster the loop
	// assembles from these is the INITIAL membership; NPCs join and leave at
	// runtime via the programmatic [Roster] API (issue #49).
	npcs []npcSpec
	// keys are the resolved per-component BYOK API keys (issue #69): RunFromDB
	// decrypts the saved provider_config credentials into them under the hybrid
	// policy (ADR-0039), and connectAndServe/buildConversation hand them to the
	// adapters. An empty key means "adapter ENV fallback", so the zero value (the
	// env-only Run path) reproduces today's behavior untouched.
	keys providerKeys
	// llmProviderID is the primary Agent's LLM Provider Config provider id (#272):
	// buildConversation dispatches [newLLM] off it so a DB Agent bound to a non-Groq
	// LLM provider gets that adapter. [Config.withSessionLLM] sets it, to the
	// deployment default ([Config.LLMDefault]) when no config names a provider,
	// so it is never empty once a session runs.
	llmProviderID string
	// language is the Campaign Language (CONTEXT.md) of the campaign the npcs
	// were loaded from: it selects the Roster matcher's phonetic encoder (#199).
	// RunFromDB sets it from the campaign row; the env-only Run path leaves it
	// "", which — like any code without a registered encoder — resolves to "en"
	// (see matcherLanguage), preserving the pre-#199 behavior.
	language string
	// highlightBar / highlightConfirmWindows are the campaign's Session-Highlights
	// tuning knobs (#632 follow-up), read once per session start like language.
	// RunFromDB sets them from the campaign row; 0 (an unset column, or the
	// env-only Run path) flows into highlight.Config, whose withDefaults resolves
	// non-positive to the engine defaults (8.0 / 2). Inert wherever Highlights is
	// nil (standalone -mode voice builds no Saver), exactly like Tape.
	highlightBar            float64
	highlightConfirmWindows int
	// playerCharacters are the campaign's bound player-character names (#276's
	// `character` table): with SpeakerName wired they render the system prompt's
	// speaker-attribution section ([agent.Config.PlayerCharacters]) beside the
	// sibling-NPC names derived from npcs, so the model can read the "<Name>:"
	// user-line prefixes instead of guessing from its persona. RunFromDB loads
	// them beside the roster — once per session start, so a Character created
	// mid-session appears on the next session (re)start, exactly the roster's
	// refresh cadence. Empty (the env-only Run path) renders no section.
	playerCharacters []string
	// players are the campaign's player characters as loaded ([RunFromDB]), on the
	// same once-per-session cadence. [sessionConfig] derives playerCharacters from
	// them, and their names and aliases are the player half of the STT keyterm
	// list (#701).
	players []storage.Character
	// sttHints are this Voice Session's recognition hints, resolved once by [Run]
	// from the fields above ([resolveSTTHints]) so every reconnect cycle of the
	// session sends the same list on both STT transports.
	sttHints sttHints
	// sttExtraNPCs are Agents whose names the recognizer is told about although
	// this loop does not voice them: a Planning Call's roster is the Butler alone,
	// but the GM talks to it about the Campaign's Character NPCs. They feed the
	// keyterm list ([keytermSpecs]) and nothing else — they are never routed to.
	sttExtraNPCs []npcSpec
	// planning, when non-nil, makes this loop a Planning Call (ADR-0074) instead
	// of a Voice Session: [RunPlanningFromDB] sets it, and every cycle reads its
	// mode off it — the Butler-only roster answered by the call's engine, the
	// inbound speaker filter, the planning notice and the opening. It is one value
	// for the whole call, shared by every reconnect cycle. nil is a Voice Session,
	// byte-identical to before Planning Calls existed.
	planning *planningRun

	// Memory is the NPC memory recaller injected into every NPC's Agent loop
	// (#122, ADR-0011/0042): it fills the Hot Context memory slot each turn. The
	// web tier resolves one recaller (over the shared embeddings provider + the
	// process store/bus) and sets it on the session Manager's base config; it flows
	// through connectAndServe → buildConversation → the Roster. nil (voice/bench
	// standalone, or an unavailable embeddings/DB path) disables recall entirely,
	// so Agent turns behave exactly as before (AC6).
	Memory agent.MemoryRecaller

	// Facts is the NPC KG-facts recaller injected into every NPC's Agent loop (#126,
	// ADR-0008): it fills the reserved Hot Context KG-facts slot each turn with the
	// Campaign's gm-public Node facts. The web tier resolves one recaller (over the
	// process store + session Manager) and sets it on the session Manager's base
	// config; it flows through connectAndServe → buildConversation → the Roster like
	// Memory. nil (voice/bench standalone) disables facts entirely, so the prompt is
	// byte-identical to the pre-facts behavior (#126).
	Facts agent.FactsRecaller

	// Directives is the GM-directive recaller injected into every NPC's Agent loop
	// (ADR-0059): it fills the GM-directive slot of the volatile Hot Context tail
	// each turn with the /direct steering note active for the addressed Agent. The
	// session Manager satisfies it (its volatile, session-local directive set —
	// the MuteView pattern) and sets it on the base voice config; it flows through
	// connectAndServe → buildConversation → the Roster like Memory/Facts. nil
	// (voice/bench standalone) disables directives entirely, so the prompt is
	// byte-identical to the pre-directive behavior.
	Directives agent.DirectiveRecaller
	// Location is the party-location recaller injected into every NPC's Agent loop
	// (#540, ADR-0060). It fills the location slot of the volatile Hot Context tail,
	// AFTER the cache-stable prefix, so a party that moves mid-session never
	// invalidates the cached prompt. nil (voice/bench standalone) leaves the clause
	// off and the prompt byte-identical to the pre-marker behaviour.
	Location agent.LocationRecaller

	// StandIns is the live view of the session's active Stand-ins (ADR-0066): the
	// session Manager satisfies it. Each cycle reconciles its roster to it at the
	// start and on every StandInChanged ([wireStandIns]), so a Stand-in survives a
	// mid-session reconnect. nil (voice/bench standalone) wires no Stand-ins.
	StandIns StandInView
	// StandInMemory returns the memory recaller of the Stand-in for the Character
	// played by discordUserID: exchanges that player took part in, and nothing
	// campaign-wide. A nil func, or a nil result (a Character bound to nobody),
	// leaves the Stand-in without recalled memory.
	StandInMemory func(discordUserID string) agent.MemoryRecaller
	// StandInFacts is the facts recaller of every Stand-in: its own Character's
	// profile and Session Journal, keyed by the Character id it is asked for. It
	// replaces — never joins — Facts in a Stand-in's prompt. nil leaves a Stand-in
	// with its persona alone.
	StandInFacts agent.FactsRecaller
	// OnRosterLoaded, when non-nil, is called once per session — before the first
	// connect cycle — with every routing name (name and aliases) of the Agents
	// this session's Matcher holds. The roster is a session-start snapshot: an
	// Agent renamed or created mid-session reaches the Matcher only on the next
	// session, so the database stops being the truth about the live names the
	// moment the loop starts. The session Manager keeps the list for the Stand-in
	// name rail (ADR-0066), which must refuse a name the LIVE Matcher already
	// routes elsewhere.
	OnRosterLoaded func(routingNames []string)

	// SpeakerName resolves a route's SpeakerID (ADR-0050) to the human speaker's
	// display name for the agent-facing transcript: every NPC's Agent loop
	// prefixes its user lines "<Name>: <text>" (the transcript-names seam,
	// [agent.Config.SpeakerName]). The web tier wires the speaker.Resolver's
	// cache-only Lookup over the active session's Campaign — it must never
	// block (it runs on the turn's hot path; the resolver is warmed on
	// VADSpeechStart). nil (voice/bench standalone) disables attribution: the
	// prompt is byte-identical to the pre-seam behavior.
	SpeakerName func(speakerID string) string

	// Mutes is the live per-Agent mute view (#211): the session Manager satisfies it
	// (its volatile, session-local mute set), and the web tier sets it on the base
	// voice config so every manager-started session copies it. It flows through
	// connectAndServe (which subscribes roster.SetMuted to MuteChanged and seeds the
	// current mute state on connect — a mid-session Discord reconnect re-applies the
	// mutes) → buildConversation (orchestrator.Barge.Mutes). nil is the feature-off
	// default: voice standalone / the benchmark are byte-for-byte unchanged.
	Mutes orchestrator.MuteView

	// Gate is the live turn gate (#130, ADR-0046): the session Manager's spend meter
	// satisfies it (AllowTurn() false once the soft cap is crossed), and Start sets
	// it on the per-session config copy so buildConversation wires it via
	// orchestrator.Barge.Gate. It flows straight into the replier's pre-Take gate,
	// beside the mute check. nil is the feature-off default: no caps configured, so
	// voice standalone / the benchmark / an uncapped session are byte-for-byte
	// unchanged.
	Gate orchestrator.TurnGate

	// ToolDeps injects the built-in knowledge Tools' read sources (S1, #296): the
	// transcript-search and KG-query retrieval paths the tool-use loop calls. The
	// web tier builds the internal/knowledge adapter over the process store +
	// session Manager and sets it on the session Manager's base config; it flows
	// through connectAndServe → buildConversation → tool.BuiltinRegistry(cfg.ToolDeps),
	// so a live NPC granted kg_query/transcript_search actually reaches the DB. The
	// zero value (voice/bench standalone) registers the Tools but reports them
	// unavailable at Execute — the loop feeds that back and continues, never panics.
	ToolDeps tool.Deps

	// WebSearchAvailable reports whether a web search could run for a Tenant
	// (ADR-0071): a Search Backend is on for the deployment and a key resolves.
	// RunFromDB asks it once per session start and offers web_search to the
	// Butler only on true ([scopeGrants]). nil is the feature-off default (voice
	// standalone, the benchmark, GLYPHOXA_WEB_SEARCH_BACKEND=off): web_search is
	// then offered to no one, whatever the grant rows say.
	WebSearchAvailable func(ctx context.Context, tenantID uuid.UUID) bool

	// Tape, when non-nil, is the rollover tape (#306, ADR-0051) this Voice Session
	// captures into: connectAndServe wires the inbound Opus tap (consented Speaker
	// audio) and the outbound Opus tap (agent speech, always on) into it, posts the
	// in-channel consent disclosure after joining, and subscribes tape.SetConsent to
	// TapeConsentChanged. nil means the Campaign is not armed (default OFF) — NO
	// tape, NO taps, NO disclosure, so the loop is byte-identical to the pre-tape
	// path. RunFromDB constructs it (from campaign.tape_armed + the consent set) and
	// owns its Close; it lives across reconnect cycles for the whole session.
	Tape *tape.Tape
	// TapeConsent is the durable consent surface the tape reseeds from and the
	// voice-mode consent buttons write to (#306): ListTapeConsent authoritatively
	// reseeds the tape each cycle (so a revoke during a reconnect gap still lands),
	// and Upsert/DeleteTapeConsent back the standalone voice-mode client's own
	// consent-button listener (all mode's presence owns its own). Set by RunFromDB
	// alongside Tape; nil when the campaign is not armed.
	TapeConsent TapeConsentStore
	// TapeConsentBlobs, when non-nil, deletes blob objects for still-unpromoted
	// Highlight Candidates removed when a Speaker revokes Rollover Tape consent
	// (#694, ADR-0051 amendment) in standalone voice mode.
	TapeConsentBlobs BlobDeleter
	// TapeConsentReconcileInterval is how often the per-cycle consent poller re-reads
	// the durable tape_consent rows (#492): a consent button is dispatched by the
	// elected presence OWNER, which publishes TapeConsentChanged on ITS OWN process
	// bus — but in the fleet the tape may run on a DIFFERENT pod (a claim-plane
	// worker) whose bus never sees that event. The poller closes that cross-pod gap
	// so a grant/revoke converges on the tape within one interval, bounding staleness.
	// Read from GLYPHOXA_TAPE_CONSENT_RECONCILE_INTERVAL by RunFromDB; <=0 takes the
	// 5s default. Wired only when Tape is non-nil.
	TapeConsentReconcileInterval time.Duration

	// Highlights, when non-nil, is the Session Highlights trigger sink (#307/#308,
	// ADR-0051): connectAndServe builds the moment detector ONLY when both Tape and
	// Highlights are set (a detector with no tape to cut clips from is pointless) and
	// wires its PCM tap into the inbound pipeline. The detector watches STTFinal, runs
	// the #305 classifier over the recent transcript window, and hands promoted
	// [highlight.Trigger]s to this sink. nil (default) = highlights off, so the loop
	// is byte-identical. The detector is per Voice Session cycle; connectAndServe
	// owns its Close.
	Highlights highlight.Sink
	// HighlightState shares session-scoped auto-detector limits (candidate count,
	// cooldown, spend-gate disarm latch) and a bounded ring of recent resolved
	// lines across reconnect cycles (#694). RunFromDB allocates it alongside
	// Tape when the Campaign is tape-armed.
	HighlightState *highlight.SessionState
	// BindTape, when non-nil, is called by RunFromDB once the session's Rollover
	// Tape and HighlightState are constructed (and with (nil, nil) on session
	// exit) so the session Manager can cut manual GM `/clip [seconds]` snapshots
	// from the live tape (#694).
	BindTape func(t *tape.Tape, state *highlight.SessionState)

	// Recorder, when non-nil, is the session's GM-controlled Ogg/Opus audio
	// recorder (ADR-0081). connectAndServe fans inbound Speaker Opus frames and
	// outbound agent Opus frames out to both Tape (if armed) and Recorder (if
	// non-nil), independent of campaign.TapeArmed so mid-session recording start
	// works without reconnecting Discord. wireTapeConsent also reconciles
	// Recorder's consent set alongside Tape. Always ignored on Planning Calls.
	Recorder *recording.Recorder
	// OnRecordingDisclosure, when non-nil, is called on each Voice Session
	// reconnect cycle with a closure bound to that cycle's Discord client and
	// voice channel text chat that posts the recording consent disclosure (with
	// the shared Consent/Revoke buttons), and with nil when the cycle ends.
	// Ignored on Planning Calls.
	OnRecordingDisclosure func(fn func(context.Context) error)
	// OnConsentDisclosed, when non-nil, is called whenever the session posts a
	// disclosure carrying the Consent/Revoke buttons (either the combined
	// session-start disclosure for a tape-armed Campaign or a mid-session
	// recording disclosure), so the session Manager avoids duplicate notices.
	OnConsentDisclosed func()

	// ClipReplayLoader, when non-nil, loads a promoted Session Highlight's clip by
	// its blob key and decodes it into playable chunks for the voice-replay path
	// (#310, ADR-0005: the ReplayRequested event carries the KEY, this resolves it).
	// The live binary sets it to blob.Get + mixdown.DecodeWAV; nil (default) leaves
	// the ClipReplay reactor unwired, so a ReplayRequested is inert. The playback
	// sink is always the session's own PlaybackPump.
	ClipReplayLoader orchestrator.ClipLoader

	// GMSpeaker reports whether a Discord SpeakerID belongs to a Game Master —
	// the tenant-operator binding union the env allowlist per ADR-0055 (amending
	// ADR-0050's allowlist-membership clause; the deterministic GM identity with
	// no per-session binding stands). When non-nil it arms the Butler GM-only
	// voice-address gate (ADR-0024): a Butler-addressed utterance routes only
	// from a GM SpeakerID, and fails closed on any other or empty one; Character
	// NPC routing is untouched. The predicate must never block — it runs inside
	// address detection; the live binary sets it to auth.GMIdentity's
	// snapshot-cached check (cmd/glyphoxa, web/all AND standalone voice mode).
	// nil is the feature-off default (the -hardcoded no-DB smoke path / the
	// benchmark), so the gate is absent and every Butler route publishes as
	// before.
	//
	// For a Planning Call ([RunPlanningFromDB]) it is REQUIRED and decides who
	// the call hears at all: the session Manager sets it per call — this GM
	// check, or "anyone" for a call opened to all — and the loop applies it to
	// the inbound audio as well as to both address gates, always refusing the
	// empty id. There it runs on the audio loop too, so the no-blocking rule
	// holds doubly.
	GMSpeaker func(speakerID string) bool

	// Activity, when non-nil, is called once per audio frame this Voice Session
	// processes — the Idle Close activity signal (ADR-0061). The Voice Instance's
	// idleclose.Guard satisfies it (idleclose.Session.Mark, a single atomic
	// increment), and its watchdog closes the session once the signal has been
	// silent for the Idle Close Window.
	//
	// It is wired ONLY onto the inbound room-audio branch (wire.WithInboundActivityTap):
	// the outbound half — a GM /say, a voiced recap, a Highlight replay, the three
	// ways this Bot can speak with nobody talking to it — marks at its request seam
	// in internal/session instead, which is both cheaper than tapping every Opus
	// frame and starts the window from the moment the GM asked rather than from the
	// last packet of the resulting speech.
	//
	// nil is the feature-off default: no tap is added, so the audio loop is
	// byte-identical to the pre-Idle-Close path (voice standalone with the window
	// disabled, the benchmark, the -hardcoded smoke path).
	Activity func()

	// ConnectCycle, when non-nil, is called once per Discord connect cycle this
	// Voice Session runs — the Idle Close reconnect-churn signal (ADR-0061), which
	// the Voice Instance's watchdog closes a session on once it passes its ceiling.
	//
	// A cycle is the unit that leaks: connectAndServe rebuilds the voice connection,
	// the codec, every provider adapter with its own http.Transport, a Silero
	// session per Speaker Lane and (with streaming STT) a realtime websocket, and
	// not all of that is reclaimed. Counting cycles is therefore the closest thing
	// to a direct per-session resource measurement this process has.
	//
	// nil is the feature-off default. Like [Config.Activity] it is satisfied by the
	// session's idleclose.Session handle (a single atomic increment).
	ConnectCycle func()

	// MediaSuspect, when non-nil, is called when the media watchdog (#633)
	// declares the inbound media path dead — remote participants kept announcing
	// speech while no RTP arrived for the stall window. The session's
	// idleclose.Session handle satisfies it (Session.MediaSuspect, one atomic
	// store): if the rebuilds the watchdog triggers never bring audio back and
	// Idle Close ends the session anyway, the end_reason reads media_path_dead
	// instead of blaming a quiet table. Frames flowing again clear the flag on
	// the next idleclose sweep.
	//
	// nil is the feature-off default (no Idle Close watchdog armed); the media
	// watchdog still rebuilds, it just cannot annotate the close reason.
	MediaSuspect func()

	// MediaStallWindow overrides how long inbound RTP may be absent — while
	// remote Speaking announcements keep arriving — before the media watchdog
	// (#633) declares the path dead and ends the cycle for a rebuild. Zero takes
	// the 45s default; negative disables the verdict entirely (the once-a-minute
	// liveness log keeps running). Parsed from GLYPHOXA_VOICE_MEDIA_STALL_WINDOW
	// in the composition root, like the Idle Close knobs.
	MediaStallWindow time.Duration

	// KeyEntitlement gates the session's provider-key env fallback behind the
	// tenant's platform-key entitlement (ADR-0054 seam (a), ADR-0055): a
	// resolution landing on "" (no Provider Config row, or the seeded "env"
	// placeholder) is refused for a tenant the entitlement does not grant,
	// instead of silently spending the deployment's *_API_KEY Platform Keys.
	// nil (default — the legacy standalone voice node and tests) grants
	// everything, the ungated ADR-0039 hybrid policy. The composition root
	// wires llmbuild.TenantFlagKeyGate in `allowlist` Admission Mode (the
	// per-Tenant Platform Keys switch, ADR-0065) and
	// llmbuild.SubscriptionKeyGate in `open` mode.
	KeyEntitlement llmbuild.PlatformKeyEntitlement

	// LLMDefault is the deployment-default LLM (GLYPHOXA_LLM_DEFAULT_PROVIDER /
	// _MODEL, read once at boot; #702): the provider and model a session runs
	// when neither its primary Agent nor its Tenant saved an LLM Provider
	// Config. The zero value is the code default (Groq, openai/gpt-oss-120b).
	// A saved row always wins. The platform-key entitlement above gates the
	// default provider's env key exactly as it gates Groq's.
	LLMDefault llmbuild.DeploymentDefault
}

// npcNames returns the NPCs' display names for a log line.
func npcNames(npcs []npcSpec) []string {
	names := make([]string, len(npcs))
	for i, n := range npcs {
		names[i] = n.name
	}
	return names
}

// npcVoice is the hardcoded NPC's TTS Voice (the [hardcodedNPC] seed source).
// The DB-loaded NPC carries its own Voice from the seed; this is only used by
// the `-hardcoded` escape path.
//
// Settings overrides the ElevenLabs output format to pcm_48000 (keeping the rest
// of the conversational ttseleven.DefaultSettings). Discord's Opus encoder runs at
// 48 kHz, so emitting 48 kHz PCM makes the outbound codec path encode-only — no
// resampling on the live demo, which removes a resampler quality/artefact risk.
// The codec still resamples arbitrary AudioChunk.SampleRate for tests and other
// voices; this voice simply does not exercise it.
func npcVoice() tts.Voice {
	// Delegate to the canonical ElevenLabs default (the same one the web editor's
	// first save writes) and add the seed's display Name, so this seed source and
	// the RPC first-save default stay byte-identical (#224).
	v := ttseleven.DefaultVoice(elevenGeorgeVoiceID, "en")
	v.Name = "Bart"
	return v
}
