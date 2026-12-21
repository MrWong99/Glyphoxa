package wirenpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/address"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/wire"
)

// Planning Call (ADR-0074): the voice loop with the Campaign's Butler as its one
// Agent, answering by voice the planning thread the call was started from. It is
// the SAME loop a Voice Session runs — Discord join, Speaker Lanes, VAD, STT,
// Address Detection, the floor, barge-in, TTS, reconnects — with four things
// swapped, all hanging off [Config.planning]:
//
//   - the roster is the Butler alone and it is not Address-Only: whatever an
//     allowed speaker says is said to it, no name needed;
//   - the Butler's answers come from [PlanningCall.Engine] (the planning chat
//     engine), not from a voice LLM this loop builds;
//   - who is heard is [Config.GMSpeaker] and nobody else, enforced where the
//     audio arrives as well as where an utterance is routed;
//   - the Bot opens the call itself ([planningRun.runOpening]) and posts the
//     planning notice instead of the Voice Session's transcription notice.
//
// Everything that belongs to a game session is off: see [planningConfig].

// PlanningCall is what [RunPlanningFromDB] needs beyond the loop's [Config].
type PlanningCall struct {
	// Engine answers every utterance the Butler is addressed with. It is handed
	// the Agent loop's assembled messages and streams its answer back; the loop
	// speaks that sentence by sentence. Required.
	Engine agent.StreamingEngine
	// Greeting returns what the Butler says to open the call. It is asked right
	// before the opening is spoken — normally once, and again only when the room
	// stopped being ready while it was being fetched. A nil func or an empty
	// result means the call has no opening.
	Greeting func(ctx context.Context) string
	// OnGreeted is called once, when the opening was actually heard: its first
	// audio went out, or its turn ran to the end. It is NOT called for an opening
	// that was skipped, refused or cut before any audio. May be nil.
	OnGreeted func()
	// OpenToAll says the call hears everyone in the channel. It selects the
	// wording of the planning notice and lets the opening count the voice
	// gateway's own peer count as presence. Who is heard is decided by
	// [Config.GMSpeaker] alone, never by this flag.
	OpenToAll bool
}

const (
	// planningTurnTimeout bounds one answer's generation. The planning chat
	// engine carries its own deadline of 180 s per exchange; this sits above it
	// so the engine's own error — which says what went wrong — is the one that
	// ends a stuck exchange, not the Agent loop's bare deadline.
	planningTurnTimeout = 200 * time.Second

	// planningHistoryTurns bounds the Agent loop's own conversation window. The
	// engine answers from the planning thread and reads only the newest user
	// message of what the loop assembles, so the window is kept as small as the
	// loop allows instead of growing for the length of the call.
	planningHistoryTurns = 2

	// planningNameThreshold is the fuzzy-name score at which a name counts as
	// heard, the shipped default ([address.DefaultHeuristicsWithin]).
	planningNameThreshold = 0.6
)

// planningRun is one Planning Call's state as the loop holds it: the call, the
// predicate for who is heard, and what has happened to the opening. [Run] hands
// the same value to every reconnect cycle through [Config.planning], which is
// what makes "once per call" hold across a Discord drop.
type planningRun struct {
	call PlanningCall
	// allow reports whether the speaker with this Discord id is heard. It is
	// [Config.GMSpeaker] with the empty id refused, so no caller needs to
	// remember that an unattributed utterance is nobody's.
	allow func(speakerID string) bool

	// opened is set once the opening is settled for this call, whichever way:
	// the greeting was published, or it was given up for good because an
	// utterance was routed first or there is no greeting. No cycle opens again
	// after that.
	opened atomic.Bool
	// openMu orders "an utterance was routed" against "the greeting is
	// published", so the two can never interleave: see [planningRun.wireOpening].
	openMu sync.Mutex

	// mu guards greetingTurn and greeted.
	mu sync.Mutex
	// greetingTurn is the TurnID the greeting was published under; "" before.
	greetingTurn string
	// greeted is set once [PlanningCall.OnGreeted] was called.
	greeted bool
}

// newPlanningRun builds the call's loop state. allow must not be nil.
func newPlanningRun(call PlanningCall, allow func(speakerID string) bool) *planningRun {
	return &planningRun{
		call: call,
		allow: func(speakerID string) bool {
			return speakerID != "" && allow(speakerID)
		},
	}
}

// RunPlanningFromDB runs a Planning Call's voice loop until ctx is cancelled:
// it loads the bound Campaign's Butler (cfg.CampaignID), resolves the speech
// keys, and runs the loop with the Butler answered by call.Engine. pool and
// cipher are as for [RunFromDB].
//
// cfg.GMSpeaker decides who is heard and is REQUIRED: a call with no predicate
// would hear everybody, so it refuses to start instead. The session Manager sets
// it per call — the Tenant's GM check, or "anyone with an id" when the call was
// opened to all.
//
// A Butler with no voice of its own speaks with the default voice for the
// Campaign Language: the auto-created Butler has none, and a call that could
// only stay silent until the GM found the voice picker would be no feature.
func RunPlanningFromDB(ctx context.Context, cfg Config, pool *pgxpool.Pool, cipher *crypto.Cipher, call PlanningCall) error {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if err := validatePlanning(cfg, call); err != nil {
		return err
	}
	// The same stale-schema refusal as RunFromDB, before any other query
	// (ADR-0031).
	if err := ensureSchemaCurrent(ctx, pool.Config().ConnString()); err != nil {
		return err
	}

	st := storage.New(pool)
	roster, butler, campaign, err := loadPlanningRoster(ctx, st, cfg.CampaignID)
	if err != nil {
		return err
	}
	log.Info("planning call: loaded the Butler", "butler", roster.butler.name, "agentID", roster.butler.agentID,
		"own_voice", roster.butler.voice.VoiceID != "", "open_to_all", call.OpenToAll)

	keys, err := resolveSpeechKeys(ctx, st, campaign.TenantID, butler, cipher, cfg.KeyEntitlement)
	if err != nil {
		return err
	}
	cfg.keys = keys
	return runPlanning(ctx, cfg, call, roster)
}

// validatePlanning refuses a call the loop could only run wrongly.
func validatePlanning(cfg Config, call PlanningCall) error {
	if call.Engine == nil {
		return errors.New("wirenpc: planning call: no engine to answer with")
	}
	if cfg.GMSpeaker == nil {
		return errors.New("wirenpc: planning call: no speaker predicate (Config.GMSpeaker); refusing to hear everyone")
	}
	return nil
}

// planningRoster is what a Planning Call takes from the Campaign.
type planningRoster struct {
	// butler is the Campaign's Butler as stored; [planningButler] turns it into
	// the spec the call voices.
	butler npcSpec
	// cast are the Campaign's Character NPCs, by name and aliases only: the
	// recognizer is told their names, the loop never voices them.
	cast []npcSpec
	// players are the Campaign's player characters, again for the recognizer.
	players []storage.Character
	// language is the Campaign Language.
	language string
}

// loadPlanningRoster reads what a Planning Call needs of one Campaign: the
// Butler (with its bound TTS config, for the key), and the names at the table.
// Unlike [loadCampaignRoster] it does not need a Character NPC to exist — a
// Campaign with none is exactly the one being prepared.
func loadPlanningRoster(ctx context.Context, st *storage.Store, campaignID uuid.UUID) (planningRoster, storage.LoadedAgent, storage.Campaign, error) {
	fail := func(err error) (planningRoster, storage.LoadedAgent, storage.Campaign, error) {
		return planningRoster{}, storage.LoadedAgent{}, storage.Campaign{}, err
	}
	if campaignID == uuid.Nil {
		return fail(errors.New("wirenpc: planning call: no Campaign bound (empty campaign id)"))
	}
	campaign, err := st.GetCampaign(ctx, campaignID)
	if err != nil {
		return fail(fmt.Errorf("wirenpc: planning call: get campaign %s: %w", campaignID, err))
	}
	butlerRow, err := st.GetButler(ctx, campaign.ID)
	if err != nil {
		return fail(fmt.Errorf("wirenpc: planning call: get butler: %w", err))
	}
	butler, err := st.LoadAgent(ctx, butlerRow.ID)
	if err != nil {
		return fail(fmt.Errorf("wirenpc: planning call: load butler: %w", err))
	}
	spec, err := npcSpecFromAgent(butler.Agent)
	if err != nil {
		return fail(err)
	}
	chars, err := st.CharacterAgents(ctx, campaign.ID)
	if err != nil {
		return fail(fmt.Errorf("wirenpc: planning call: list character NPCs: %w", err))
	}
	cast := make([]npcSpec, 0, len(chars))
	for _, c := range chars {
		// Names only: a Character NPC's voice or persona that does not parse is no
		// reason to refuse a call that never voices it.
		cast = append(cast, npcSpec{agentID: c.ID.String(), name: c.Name, aliases: c.Aliases})
	}
	players, err := st.ListCharacters(ctx, campaign.ID)
	if err != nil {
		return fail(fmt.Errorf("wirenpc: planning call: load player characters: %w", err))
	}
	return planningRoster{butler: spec, cast: cast, players: players, language: campaign.Language}, butler, campaign, nil
}

// runPlanning is the Planning Call below the database: it turns cfg into the
// call's loop config and runs the loop. [RunPlanningFromDB] ends here, and so do
// the tests that run a call with no database.
func runPlanning(ctx context.Context, cfg Config, call PlanningCall, roster planningRoster) error {
	if err := validatePlanning(cfg, call); err != nil {
		return err
	}
	return Run(ctx, planningConfig(cfg, call, roster))
}

// planningConfig is cfg as a Planning Call runs it. Beside putting the Butler
// in as the whole roster it switches OFF everything of a game session that is
// this loop's to switch off, whatever the caller left set (the session Manager
// strips its own copy too; a call must not depend on every caller remembering):
//
//   - no rollover tape, no consent buttons, no highlight detector, no clip
//     replay (ADR-0051);
//   - no Stand-ins, no mutes, no GM directives, no party location, no Table
//     Talk ring (ADR-0066, ADR-0059, ADR-0060);
//   - no memory or facts recall and no speaker names in the Agent loop: the
//     planning chat engine assembles its own context;
//   - no voice Tools: no Tool deps, no web search, no reply_complete mark — the
//     engine runs the planning chat's tool belt, not the voice one;
//   - no roster report to the Manager (it is for the Stand-in name rail).
//
// What stays is what the call still needs from its caller: the Discord side,
// the bus, the metrics and usage recorders, the spend gate, Idle Close marks
// and the media watchdog.
func planningConfig(cfg Config, call PlanningCall, roster planningRoster) Config {
	run := newPlanningRun(call, cfg.GMSpeaker)
	cfg.planning = run
	// From here on the loop's two address gates read the call's predicate, with
	// the empty speaker id refused.
	cfg.GMSpeaker = run.allow

	cfg.npcs = []npcSpec{planningButler(roster.butler, roster.language)}
	cfg.sttExtraNPCs = roster.cast
	cfg.players = roster.players
	cfg.language = roster.language

	cfg.Tape, cfg.TapeConsent, cfg.TapeConsentBlobs, cfg.Highlights, cfg.HighlightState, cfg.BindTape, cfg.ClipReplayLoader = nil, nil, nil, nil, nil, nil, nil
	cfg.StandIns, cfg.StandInMemory, cfg.StandInFacts = nil, nil, nil
	cfg.Mutes, cfg.Directives, cfg.Location = nil, nil, nil
	cfg.TableTalk, cfg.tableTalk = false, nil
	cfg.Memory, cfg.Facts, cfg.SpeakerName = nil, nil, nil
	cfg.ToolDeps, cfg.WebSearchAvailable, cfg.ReplyCompleteMark = tool.Deps{}, nil, false
	cfg.OnRosterLoaded = nil
	return cfg
}

// planningButler is the Butler as a Planning Call voices it: the stored Agent,
// NOT Address-Only (in a game session it answers to its name alone, ADR-0024;
// here it is the only one being talked to), with no Tool Grants of the voice
// surface (the engine has its own), and with the default voice for the Campaign
// Language when it has none.
func planningButler(spec npcSpec, language string) npcSpec {
	spec.role = string(storage.AgentRoleButler)
	spec.addressOnly = false
	spec.grants = nil
	spec.speakerID = ""
	if strings.TrimSpace(spec.persona) == "" {
		spec.persona = defaultButlerPersona
	}
	if spec.voice.VoiceID == "" {
		name := spec.voice.Name
		spec.voice = ttseleven.DefaultVoice(elevenGeorgeVoiceID, language)
		spec.voice.Name = name
	}
	return spec
}

// butlerTarget is the call's one Agent as an address target: what the opening
// names as the speaker of the greeting.
func (cfg Config) butlerTarget() voiceevent.AddressTarget {
	return matcherAgent(cfg.npcs[0]).Target
}

// rosterDepsForPlanning is [rosterDepsForLive] for a Planning Call.
//
// Routing: the stack is the name match plus [address.SoleActiveNPC] at full
// weight, so with the Butler as the one, non-Address-Only Agent every utterance
// reaches the address threshold without a wake word. The matcher's substance
// gate stays in force — a final that is nothing but filler ("mhm", "äh") still
// opens no turn, while "ja" and "okay" do, being answers. The Butler gate is the
// call's speaker predicate, so an utterance of somebody who is not heard is
// dropped matcher-side; the detector applies the same predicate again.
//
// Replier: its engine is the call's, in streaming mode, so an answer is spoken
// sentence by sentence as it is generated. For that the Replier must have NO
// text sink (one makes it complete the whole answer first and post long ones to
// the channel chat instead of speaking them) and no recallers, speaker names or
// Table Talk — the engine assembles its own context from the planning thread.
func rosterDepsForPlanning(d conversationDeps, synth tts.Synthesizer) rosterDeps {
	return rosterDeps{
		language:   d.language,
		butlerGate: d.gmSpeaker,
		heuristics: []address.Heuristic{
			address.NameMatch{Weight: 1.0, Threshold: planningNameThreshold},
			address.SoleActiveNPC{Weight: 1.0},
		},
		replierFor: func(spec npcSpec) *agent.Replier {
			return agent.NewReplier(agent.Config{
				Persona: agent.Persona{
					AgentID:  spec.agentID,
					Name:     spec.name,
					Markdown: spec.persona,
					Voice:    spec.voice,
				},
				Engine:            d.planning.call.Engine,
				Synthesizer:       synth,
				HistoryTurns:      planningHistoryTurns,
				TurnTimeout:       planningTurnTimeout,
				FallbackLine:      planningFallbackLine(d.language),
				SentenceIdleFlush: agent.DefaultSentenceIdleFlush,
				OnError: func(err error) {
					d.log.Warn("planning call: the Butler's answer failed", "err", err)
				},
			})
		},
	}
}

// planningFallbackLines are what the Butler says when an exchange failed and
// nothing was spoken, by Campaign Language (primary subtag); English otherwise.
// A game session's fallback is an in-character stall; here the caller is the GM
// at their desk, who is better served by being told to ask again.
var planningFallbackLines = map[string]string{
	"en": "Sorry, that did not work. Please ask me again.",
	"de": "Entschuldige, das hat gerade nicht geklappt. Frag mich bitte noch einmal.",
}

// planningFallbackLine picks the fallback line for a Campaign Language.
func planningFallbackLine(language string) string {
	if line, ok := planningFallbackLines[sttLanguageCode(language)]; ok {
		return line
	}
	return planningFallbackLines["en"]
}

// planningDisclosureLead and planningDisclosureTail are the planning notice
// around the one clause that depends on who the call hears.
const (
	planningDisclosureLead = "**Planning call:** this campaign's assistant is listening in this voice channel to help the GM prepare. Everything "
	planningDisclosureTail = " in this channel during the call, also when it is not addressed to the assistant, " +
		"is transcribed by AI services and saved in the GM's planning notes. " +
		"It is not added to the session transcript. The GM can end the call at any time."
)

// planningDisclosure renders the notice a Planning Call posts to the voice
// channel's text chat when it starts, in place of a Voice Session's
// transcription notice: who is listening, whose words are processed and where
// they end up. The people in the channel may never open the web app, so this is
// the one place that tells them. It says "the GM" or "anyone here" by whom the
// call hears, and links the deployment's privacy policy when one is configured.
func planningDisclosure(privacyPolicyURL string, openToAll bool) string {
	who := "the GM says"
	if openToAll {
		who = "anyone here says"
	}
	content := planningDisclosureLead + who + planningDisclosureTail
	if u := strings.TrimSpace(privacyPolicyURL); u != "" {
		content += " Privacy policy: <" + u + ">"
	}
	return content
}

// speakerVerdictTTL is how long the inbound filter trusts a speaker it admitted
// before asking the predicate again: long enough to keep the per-frame cost off
// the audio loop, short enough that someone who stops being a GM is no longer
// heard within seconds.
const speakerVerdictTTL = 5 * time.Second

// speakerFilter adapts a call's speaker predicate (Discord ids as strings) to
// the inbound loop's per-frame filter ([wire.WithInboundSpeakerFilter]).
//
// Only an ADMISSION is remembered. The GM check behind the predicate answers
// from a snapshot it refreshes in the background, so right after a start it can
// say "no" once for somebody who is a GM; a remembered refusal would then drop
// the GM's first words. A refusal is asked again on the next frame.
//
// A filter belongs to one cycle's audio loop and is used from that goroutine
// alone, so it needs no lock.
type speakerFilter struct {
	allow func(speakerID string) bool
	now   func() time.Time
	// admitted maps a speaker to when their admission runs out.
	admitted map[snowflake.ID]time.Time
	// ids caches a speaker's id as the string the predicate takes, so a refused
	// speaker does not cost an allocation per frame.
	ids map[snowflake.ID]string
}

// newSpeakerFilter builds the filter over allow, which must already refuse the
// empty id ([planningRun.allow] does).
func newSpeakerFilter(allow func(speakerID string) bool) *speakerFilter {
	return &speakerFilter{allow: allow, now: time.Now,
		admitted: map[snowflake.ID]time.Time{}, ids: map[snowflake.ID]string{}}
}

// hears reports whether a frame from id is heard. The zero id — a frame Discord
// has not attributed to anyone yet — never is.
func (f *speakerFilter) hears(id snowflake.ID) bool {
	if id == 0 {
		return false
	}
	now := f.now()
	if until, ok := f.admitted[id]; ok && now.Before(until) {
		return true
	}
	s, ok := f.ids[id]
	if !ok {
		s = id.String()
		f.ids[id] = s
	}
	if !f.allow(s) {
		delete(f.admitted, id)
		return false
	}
	f.admitted[id] = now.Add(speakerVerdictTTL)
	return true
}

// planningInboundOptions returns the inbound-loop option of a Planning Call:
// the speaker filter, so audio of somebody the call does not hear is dropped
// before it is decoded, transcribed or counted as activity. nil (a Voice
// Session) returns nothing, so the inbound loop is unchanged.
func planningInboundOptions(run *planningRun) []wire.Option {
	if run == nil {
		return nil
	}
	return []wire.Option{wire.WithInboundSpeakerFilter(newSpeakerFilter(run.allow).hears)}
}
