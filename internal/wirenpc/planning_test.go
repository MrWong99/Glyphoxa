package wirenpc

import (
	"context"
	"encoding/base64"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/snowflake/v2"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/address"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// silentEngine is a planning engine that is never asked anything.
type silentEngine struct{}

func (silentEngine) Generate(context.Context, []llm.Message) (string, error) { return "", nil }
func (silentEngine) GenerateStream(context.Context, []llm.Message, func(string) error) (string, error) {
	return "", nil
}

// gmOnly is a speaker predicate that knows one GM.
func gmOnly(gm string) func(string) bool { return func(id string) bool { return id == gm } }

// anyone is the predicate of a call opened to all: it says yes to everything,
// the empty id included — refusing that one is the loop's job, not the caller's.
func anyone(string) bool { return true }

// TestRunPlanning_RefusesACallItCouldOnlyRunWrongly: a call with no engine has
// nothing to answer with, and a call with no speaker predicate would hear the
// whole channel. Neither starts — and neither gets as far as a connect cycle.
func TestRunPlanning_RefusesACallItCouldOnlyRunWrongly(t *testing.T) {
	ctx, served := captureFirstCycle(t)
	roster := planningRoster{butler: specFor("butler", "Glyphoxa", ""), language: "en"}

	err := runPlanning(ctx, Config{Guild: "1", Channel: "2", GMSpeaker: anyone}, PlanningCall{}, roster)
	if err == nil || !strings.Contains(err.Error(), "engine") {
		t.Errorf("a call with no engine: err = %v, want a refusal naming the engine", err)
	}
	err = runPlanning(ctx, Config{Guild: "1", Channel: "2"}, PlanningCall{Engine: silentEngine{}}, roster)
	if err == nil || !strings.Contains(err.Error(), "GMSpeaker") {
		t.Errorf("a call with no speaker predicate: err = %v, want a refusal naming Config.GMSpeaker", err)
	}
	if _, ok := served(); ok {
		t.Error("a refused call still reached a connect cycle")
	}
}

// TestPlanningConfig_SwitchesOffTheGameSession hands planningConfig a Config
// with every game-session seam armed, as a careless caller would, and reads what
// the cycles will be handed: the Butler alone, and none of the seams.
func TestPlanningConfig_SwitchesOffTheGameSession(t *testing.T) {
	armedTape := tape.New(tape.Window, nil, discard())
	t.Cleanup(armedTape.Close)
	armed := Config{
		// A predicate that, like an opened call's, does not itself refuse the
		// empty speaker id.
		GMSpeaker:          func(id string) bool { return id != "player-9" },
		Tape:               armedTape,
		TapeConsent:        struct{ TapeConsentStore }{},
		Highlights:         struct{ highlight.Sink }{},
		ClipReplayLoader:   func(context.Context, string) ([]tts.AudioChunk, error) { return nil, nil },
		StandIns:           struct{ StandInView }{},
		StandInMemory:      func(string) agent.MemoryRecaller { return nil },
		StandInFacts:       struct{ agent.FactsRecaller }{},
		Mutes:              struct{ orchestrator.MuteView }{},
		Directives:         struct{ agent.DirectiveRecaller }{},
		Location:           struct{ agent.LocationRecaller }{},
		TableTalk:          true,
		tableTalk:          orchestrator.NewTableTalk(orchestrator.TableTalkConfig{}),
		Memory:             struct{ agent.MemoryRecaller }{},
		Facts:              struct{ agent.FactsRecaller }{},
		SpeakerName:        func(string) string { return "Lukas" },
		ToolDeps:           tool.Deps{Transcripts: struct{ tool.TranscriptSearcher }{}},
		WebSearchAvailable: func(context.Context, uuid.UUID) bool { return true },
		ReplyCompleteMark:  true,
		OnRosterLoaded:     func([]string) {},
		// What a call keeps.
		Gate:             struct{ orchestrator.TurnGate }{},
		Activity:         func() {},
		PrivacyPolicyURL: "https://glyphoxa.example/privacy",
		STTKeyterms:      true,
	}
	butler := specFor("butler", "Glyphoxa", "")
	butler.role, butler.addressOnly = string(storage.AgentRoleButler), true
	butler.grants = []tool.Grant{{ToolName: tool.WebSearchName}}
	cast := []npcSpec{{agentID: "npc-1", name: "Bart", aliases: []string{"Bartholomew"}}}
	players := []storage.Character{{Name: "Artusas"}}

	got := planningConfig(armed, PlanningCall{Engine: silentEngine{}, OpenToAll: true},
		planningRoster{butler: butler, cast: cast, players: players, language: "de"})

	off := map[string]bool{
		"Tape": got.Tape == nil, "TapeConsent": got.TapeConsent == nil, "Highlights": got.Highlights == nil,
		"ClipReplayLoader": got.ClipReplayLoader == nil, "StandIns": got.StandIns == nil,
		"StandInMemory": got.StandInMemory == nil, "StandInFacts": got.StandInFacts == nil,
		"Mutes": got.Mutes == nil, "Directives": got.Directives == nil, "Location": got.Location == nil,
		"TableTalk": !got.TableTalk && got.tableTalk == nil, "Memory": got.Memory == nil, "Facts": got.Facts == nil,
		"SpeakerName": got.SpeakerName == nil, "ToolDeps": reflect.DeepEqual(got.ToolDeps, tool.Deps{}),
		"WebSearchAvailable": got.WebSearchAvailable == nil, "ReplyCompleteMark": !got.ReplyCompleteMark,
		"OnRosterLoaded": got.OnRosterLoaded == nil,
	}
	for seam, isOff := range off {
		if !isOff {
			t.Errorf("planningConfig left %s armed", seam)
		}
	}
	// With the tape and the sink gone, no cycle builds a highlight detector or
	// taps the inbound audio for the tape.
	if d := buildHighlightDetector(got, voiceevent.NewBus(), discard()); d != nil {
		t.Error("a planning cycle would still build a highlight detector")
	}
	if opts := tapeInboundOptions(got.Tape); len(opts) != 0 {
		t.Errorf("a planning cycle would still tap inbound audio for the tape (%d options)", len(opts))
	}

	if got.Gate == nil || got.Activity == nil || got.PrivacyPolicyURL == "" || !got.STTKeyterms {
		t.Error("planningConfig dropped something the call needs (spend gate, activity mark, privacy URL or keyterms)")
	}
	if got.planning == nil || !got.planning.call.OpenToAll {
		t.Fatalf("the call was not threaded onto the Config: %+v", got.planning)
	}
	if len(got.npcs) != 1 {
		t.Fatalf("roster = %d Agents, want the Butler alone", len(got.npcs))
	}
	b := got.npcs[0]
	if b.name != "Glyphoxa" || b.role != string(storage.AgentRoleButler) || b.addressOnly {
		t.Errorf("the call's Butler = {name %q, role %q, addressOnly %v}, want Glyphoxa as a Butler that is NOT Address-Only", b.name, b.role, b.addressOnly)
	}
	if len(b.grants) != 0 {
		t.Errorf("the call's Butler kept voice Tool Grants %v; the planning engine has its own tools", b.grants)
	}
	if !reflect.DeepEqual(got.sttExtraNPCs, cast) || !reflect.DeepEqual(got.players, players) || got.language != "de" {
		t.Errorf("the Campaign's names or language were not handed on: cast %v, players %v, language %q", got.sttExtraNPCs, got.players, got.language)
	}

	// The loop's two address gates now ask the call's predicate — with the
	// empty id refused although the caller's own predicate lets it through.
	if !got.GMSpeaker("gm-1") || got.GMSpeaker("player-9") || got.GMSpeaker("") {
		t.Errorf("the address gates' predicate = (gm %v, player %v, empty %v), want (true, false, false)",
			got.GMSpeaker("gm-1"), got.GMSpeaker("player-9"), got.GMSpeaker(""))
	}
}

// TestPlanningRun_NeverHearsTheEmptySpeaker: the predicate of a call opened to
// all says yes to everything. An utterance nobody is attributed to is still not
// heard — at every gate, because they all read planningRun.allow.
func TestPlanningRun_NeverHearsTheEmptySpeaker(t *testing.T) {
	run := newPlanningRun(PlanningCall{Engine: silentEngine{}, OpenToAll: true}, anyone)
	if run.allow("") {
		t.Error("an open call heard the empty speaker id")
	}
	if !run.allow("900000000000000001") {
		t.Error("an open call refused a speaker with an id")
	}
}

// TestPlanningButler_SpeaksWithTheDefaultVoiceWhenItHasNone: the auto-created
// Butler has no voice. In a call it gets the default voice in the Campaign
// Language; a Butler the GM gave a voice keeps exactly that one.
func TestPlanningButler_SpeaksWithTheDefaultVoiceWhenItHasNone(t *testing.T) {
	voiceless := npcSpec{agentID: "butler", name: "Glyphoxa", addressOnly: true}
	got := planningButler(voiceless, "de")
	want := ttseleven.DefaultVoice(elevenGeorgeVoiceID, "de")
	if got.voice.VoiceID != elevenGeorgeVoiceID || got.voice.Language != "de" || got.voice.ProviderID != want.ProviderID {
		t.Errorf("voiceless Butler's voice = %+v, want the default voice in German", got.voice)
	}
	if string(got.voice.Settings) != string(want.Settings) {
		t.Errorf("voiceless Butler's voice settings = %s, want the default %s", got.voice.Settings, want.Settings)
	}
	if got.persona != defaultButlerPersona {
		t.Errorf("a Butler with no persona got %q, want the default Butler persona", got.persona)
	}

	own := tts.Voice{ProviderID: "elevenlabs", VoiceID: "the-gms-pick", Language: "en"}
	if got := planningButler(npcSpec{name: "Glyphoxa", voice: own, persona: "Dry."}, "de"); !reflect.DeepEqual(got.voice, own) || got.persona != "Dry." {
		t.Errorf("a Butler with its own voice and persona was changed: %+v", got)
	}
}

// TestPlanningFallbackLine_FollowsTheCampaignLanguage: what the Butler says when
// an exchange failed, in the Campaign Language; English for anything else.
func TestPlanningFallbackLine_FollowsTheCampaignLanguage(t *testing.T) {
	const (
		en = "Sorry, that did not work. Please ask me again."
		de = "Entschuldige, das hat gerade nicht geklappt. Frag mich bitte noch einmal."
	)
	for language, want := range map[string]string{"en": en, "en-GB": en, "de": de, "de-AT": de, "": en, "fr": en} {
		if got := planningFallbackLine(language); got != want {
			t.Errorf("planningFallbackLine(%q) = %q, want %q", language, got, want)
		}
	}
}

// TestRosterDepsForPlanning_RoutesWithoutAWakeWordAndStreams reads the two
// things the roster assembly decides for a call: the address stack — the name
// match plus the sole-NPC rule at full weight, so the lone Butler is addressed
// by anything said — and the Replier's shape, which must keep it on the
// streaming path.
func TestRosterDepsForPlanning_RoutesWithoutAWakeWordAndStreams(t *testing.T) {
	run := newPlanningRun(PlanningCall{Engine: silentEngine{}}, gmOnly("gm-1"))
	deps := rosterDepsForPlanning(conversationDeps{log: discard(), language: "de", planning: run, gmSpeaker: run.allow}, &muteSynth{})

	want := []address.Heuristic{
		address.NameMatch{Weight: 1.0, Threshold: 0.6},
		address.SoleActiveNPC{Weight: 1.0},
	}
	if len(deps.heuristics) != len(want) {
		t.Fatalf("address stack = %d heuristics, want %d", len(deps.heuristics), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(deps.heuristics[i], want[i]) {
			t.Errorf("address stack[%d] = %#v, want %#v", i, deps.heuristics[i], want[i])
		}
	}
	if deps.butlerGate == nil || !deps.butlerGate("gm-1") || deps.butlerGate("player-9") {
		t.Error("the matcher's Butler gate is not the call's speaker predicate")
	}
	if deps.replierFor(planningButler(npcSpec{agentID: "butler", name: "Glyphoxa"}, "de")) == nil {
		t.Fatal("no Replier for the Butler")
	}
}

// TestBargeGroup_PlanningCallDoesNotCoalesce: in a call every final is for the
// Butler, so the floor's coalesce window would drop real speech. A Voice
// Session keeps its window.
func TestBargeGroup_PlanningCallDoesNotCoalesce(t *testing.T) {
	if got := bargeGroup(conversationDeps{}).Coalesce; got != floorCoalesceWindow {
		t.Errorf("a Voice Session's coalesce window = %v, want %v", got, floorCoalesceWindow)
	}
	run := newPlanningRun(PlanningCall{Engine: silentEngine{}}, anyone)
	if got := bargeGroup(conversationDeps{planning: run}).Coalesce; got != 0 {
		t.Errorf("a Planning Call's coalesce window = %v, want 0", got)
	}
}

// TestBargeGroup_PlanningCallBargesOnlyWhileAudible: a call's barge group asks
// for the audible-only gate; a Voice Session's does not. What the gate does is
// pinned over the call's real loop in planning_barge_test.go.
func TestBargeGroup_PlanningCallBargesOnlyWhileAudible(t *testing.T) {
	if bargeGroup(conversationDeps{}).AudibleOnly {
		t.Error("a Voice Session's barge group is audible-only; its turns must stay barge-able from their first frame on")
	}
	run := newPlanningRun(PlanningCall{Engine: silentEngine{}}, anyone)
	if !bargeGroup(conversationDeps{planning: run}).AudibleOnly {
		t.Error("a Planning Call's barge group is not audible-only: a sound in the thinking pause would cancel the pending answer")
	}
}

// TestBargeGroup_PlanningCallConfirmsABargeLater: a sound that cuts a call's
// Butler mid-sentence and is no speech opens no new turn, so the rest of the
// answer is lost. A backchannel over a playing sentence ("mhm", a cough: a few
// hundred milliseconds of voicing) must therefore not cut it, as it would at a
// Voice Session's window. A sustained interruption still does.
func TestBargeGroup_PlanningCallConfirmsABargeLater(t *testing.T) {
	if got := bargeGroup(conversationDeps{}).Confirm; got != bargeConfirmWindow {
		t.Errorf("a Voice Session's confirm window = %v, want %v", got, bargeConfirmWindow)
	}
	run := newPlanningRun(PlanningCall{Engine: silentEngine{}}, anyone)
	confirm := bargeGroup(conversationDeps{planning: run}).Confirm
	if confirm != planningBargeConfirmWindow {
		t.Fatalf("a Planning Call's confirm window = %v, want %v", confirm, planningBargeConfirmWindow)
	}

	// A backchannel longer than a Voice Session's window and shorter than the
	// call's, replayed with production VAD timing against the BargeIn of a call.
	const burst = 350 * time.Millisecond
	if burst <= bargeConfirmWindow || burst+prodFrame >= confirm {
		t.Fatalf("premise broken: a %v burst must outlast %v and stop (%v) inside %v", burst, bargeConfirmWindow, burst+prodFrame, confirm)
	}
	bus := voiceevent.NewBus()
	floor := orchestrator.NewFloor()
	turnCtx, release, _ := floor.Take(voiceevent.WithTurnID(context.Background(), "T1"), "butler")
	defer release()
	t.Cleanup(orchestrator.NewBargeIn(floor, confirm, orchestrator.AudibleOnly()).Bind(context.Background(), bus))

	bus.Publish(voiceevent.FirstOpus{TurnID: "T1"}) // a sentence of the answer is playing
	bus.Publish(voiceevent.VADSpeechStart{At: time.Now()})
	time.Sleep(burst + prodFrame)
	bus.Publish(voiceevent.VADVoicingStopped{At: time.Now()})
	time.Sleep(confirm) // well past where the window would have fired
	if turnCtx.Err() != nil {
		t.Fatal("a backchannel over a playing sentence cut the Planning Call's answer")
	}

	// Someone who keeps talking still interrupts.
	bus.Publish(voiceevent.VADSpeechStart{At: time.Now()})
	select {
	case <-turnCtx.Done():
	case <-time.After(confirm + 2*time.Second):
		t.Fatal("sustained speech past the confirm window must still cut the Butler")
	}
}

// TestPlanningDisclosure_SaysWhoIsHeard: the notice names the GM, or everyone
// present, by whom the call hears — and tells the channel where the words go
// and where they do not.
func TestPlanningDisclosure_SaysWhoIsHeard(t *testing.T) {
	const url = "https://glyphoxa.example/privacy"
	gm, open := planningDisclosure(url, false), planningDisclosure(url, true)

	if !strings.Contains(gm, "Everything the GM says in this channel during the call, also when it is not addressed to the assistant, is transcribed by AI services") {
		t.Errorf("GM-only notice = %q, want it to say the GM is who is heard", gm)
	}
	if strings.Contains(gm, "anyone here") {
		t.Errorf("GM-only notice = %q, must not claim everyone is heard", gm)
	}
	if !strings.Contains(open, "Everything anyone here says in this channel during the call, also when it is not addressed to the assistant, is transcribed by AI services") {
		t.Errorf("open notice = %q, want it to say everyone present is heard", open)
	}
	for name, notice := range map[string]string{"GM-only": gm, "open": open} {
		for _, must := range []string{
			"Planning call:",
			"this campaign's assistant is listening in this voice channel to help the GM prepare.",
			"saved in the GM's planning notes.",
			"It is not added to the session transcript.",
			"The GM can end the call at any time.",
			url,
		} {
			if !strings.Contains(notice, must) {
				t.Errorf("%s notice = %q, want %q in it", name, notice, must)
			}
		}
	}
	if got := planningDisclosure("  ", false); strings.Contains(got, "http") || strings.Contains(got, "Privacy policy") {
		t.Errorf("notice with no URL configured = %q, want no link at all", got)
	}
}

// TestDiscloseSession_PlanningCallPostsItsOwnNoticeOnce: a call posts the
// planning notice — not the transcription notice, which would be false — once
// across its reconnect cycles, and never with the tape's consent buttons, even
// when a tape reached the Config.
func TestDiscloseSession_PlanningCallPostsItsOwnNoticeOnce(t *testing.T) {
	for _, openToAll := range []bool{false, true} {
		spy := &disclosureSpy{}
		spy.install(t)
		armedTape := tape.New(tape.Window, nil, discard())
		t.Cleanup(armedTape.Close)
		cfg := Config{
			CampaignID:       uuid.New(),
			PrivacyPolicyURL: "https://glyphoxa.example/privacy",
			Tape:             armedTape,
			planning:         newPlanningRun(PlanningCall{Engine: silentEngine{}, OpenToAll: openToAll}, anyone),
		}

		var disclosed sessionOnce
		for range 3 {
			discloseSession(context.Background(), nil, snowflake.ID(7), cfg, &disclosed, discard())
		}
		if len(spy.posts) != 1 {
			t.Fatalf("open=%v: %d notices posted over three cycles, want exactly 1", openToAll, len(spy.posts))
		}
		if want := planningDisclosure(cfg.PrivacyPolicyURL, openToAll); spy.posts[0] != want {
			t.Errorf("open=%v: posted %q, want the planning notice %q", openToAll, spy.posts[0], want)
		}
		if strings.Contains(spy.posts[0], transcriptionDisclosureContent) || strings.Contains(spy.posts[0], tapeDisclosureContent) {
			t.Errorf("open=%v: the planning notice carries a Voice Session's notice: %q", openToAll, spy.posts[0])
		}
		if spy.buttons[0] {
			t.Errorf("open=%v: the planning notice was posted with consent buttons", openToAll)
		}
	}
}

// TestSpeechKeys_NeverTouchesTheVoiceLLMSlot: a call resolves a TTS and an STT
// key and nothing else. A Tenant with both saved starts a call under an
// entitlement that refuses every Platform Key — which it could not if the call
// also asked for the voice LLM's key, as a Voice Session does.
func TestSpeechKeys_NeverTouchesTheVoiceLLMSlot(t *testing.T) {
	cipher := newUnitCipher(t)
	tenant := uuid.New()
	ttsCfg := sealedConfig(t, cipher, "tts-key-bbbb")
	sttCfg := sealedConfig(t, cipher, "stt-key-cccc")

	keys, err := speechKeys(context.Background(), refusingEntitlement{}, tenant, cipher, ttsCfg, sttCfg)
	if err != nil {
		t.Fatalf("speechKeys(TTS and STT saved, no Platform Key entitlement): %v", err)
	}
	if keys.tts != "tts-key-bbbb" || keys.stt != "stt-key-cccc" {
		t.Errorf("keys = {tts %q, stt %q}, want both decrypted", keys.tts, keys.stt)
	}
	if keys.llm != "" {
		t.Errorf("keys.llm = %q, want none: a call has no voice LLM", keys.llm)
	}
	// The same Tenant could NOT start a Voice Session: that needs the LLM key.
	if _, err := resolveProviderKeys(context.Background(), refusingEntitlement{}, tenant, cipher, nil, ttsCfg, sttCfg); !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
		t.Fatalf("control: a Voice Session with no LLM key resolved with err = %v, want ErrNoPlatformKeyEntitlement", err)
	}
	// A speech key the Tenant may not fall back on still refuses the call.
	if _, err := speechKeys(context.Background(), refusingEntitlement{}, tenant, cipher, ttsCfg, nil); !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
		t.Errorf("no STT key and no entitlement: err = %v, want ErrNoPlatformKeyEntitlement", err)
	}
}

// TestRunPlanning_TellsTheRecognizerTheCampaignsNames drives a call up to its
// first connect cycle and reads the keyterms that cycle gets: the Butler, the
// Character NPCs the call does not voice (with their aliases) and the player
// characters — the names the GM will say while preparing.
func TestRunPlanning_TellsTheRecognizerTheCampaignsNames(t *testing.T) {
	ctx, served := captureFirstCycle(t)
	butler := specFor("butler", "Glyphoxa", "")
	butler.role, butler.addressOnly = string(storage.AgentRoleButler), true
	err := runPlanning(ctx, Config{Guild: "1", Channel: "2", STTKeyterms: true, GMSpeaker: anyone},
		PlanningCall{Engine: silentEngine{}},
		planningRoster{
			butler:   butler,
			cast:     []npcSpec{{agentID: "npc-1", name: "Bart", aliases: []string{"Bartholomew"}}, {agentID: "npc-2", name: "Greta"}},
			players:  []storage.Character{{Name: "Artusas", Aliases: []string{"Artie"}}},
			language: "en",
		})
	if err != nil {
		t.Fatalf("runPlanning: %v", err)
	}
	cfg, ok := served()
	if !ok {
		t.Fatal("the call never reached a connect cycle")
	}
	for _, name := range []string{"Glyphoxa", "Bart", "Bartholomew", "Greta", "Artusas", "Artie"} {
		if !slices.Contains(cfg.sttHints.terms, name) {
			t.Errorf("keyterms %q lack %q", cfg.sttHints.terms, name)
		}
	}
	if len(cfg.npcs) != 1 || cfg.npcs[0].name != "Glyphoxa" {
		t.Errorf("the cycle's roster = %d Agents, want the Butler alone — the Character NPCs are keyterms, not voices", len(cfg.npcs))
	}
}

// TestKeytermSpecs_VoiceSessionUnchanged: with no extra names the keyterm
// specs are the roster itself — a Voice Session's list is what it was.
func TestKeytermSpecs_VoiceSessionUnchanged(t *testing.T) {
	roster := []npcSpec{{name: "Bart"}, {name: "Greta"}}
	if got := keytermSpecs(Config{npcs: roster}); !reflect.DeepEqual(got, roster) {
		t.Errorf("keytermSpecs with no extras = %v, want the roster %v", got, roster)
	}
}

// TestSpeakerFilter_RemembersOnlyAnAdmission is the reason the filter caches
// one-sidedly. The GM check answers from a snapshot that is refreshed in the
// background, so its first answer for a real GM can be "no". The filter must ask
// again on the very next frame instead of holding that refusal — and once it
// admitted somebody it must stop asking for a while, the audio loop being no
// place for a lookup per frame.
func TestSpeakerFilter_RemembersOnlyAnAdmission(t *testing.T) {
	const gm, player = snowflake.ID(900000000000000001), snowflake.ID(900000000000000002)
	var (
		asked   []string
		gmKnown bool
	)
	now := time.Unix(1_700_000_000, 0)
	f := newSpeakerFilter(func(id string) bool {
		asked = append(asked, id)
		return id == gm.String() && gmKnown
	})
	f.now = func() time.Time { return now }

	// The snapshot is cold: the GM is refused. Nothing of that is remembered.
	if f.hears(gm) {
		t.Fatal("the filter admitted the GM although the predicate said no")
	}
	gmKnown = true
	if !f.hears(gm) {
		t.Fatal("a refusal was remembered: the GM stayed unheard after the predicate started saying yes")
	}
	if len(asked) != 2 {
		t.Fatalf("the predicate was asked %d times for two frames after a refusal, want 2", len(asked))
	}

	// Admitted: the next frames ask nobody.
	for range 50 {
		if !f.hears(gm) {
			t.Fatal("an admitted speaker was dropped inside the admission's lifetime")
		}
	}
	if len(asked) != 2 {
		t.Errorf("the predicate was asked %d more times for an admitted speaker, want 0", len(asked)-2)
	}

	// A refused speaker is asked about on every frame, and never admitted.
	for range 3 {
		if f.hears(player) {
			t.Fatal("the filter admitted somebody the predicate refuses")
		}
	}
	if got := len(asked) - 2; got != 3 {
		t.Errorf("the predicate was asked %d times for three frames of a refused speaker, want 3", got)
	}

	// The admission runs out: someone who stopped being a GM is dropped.
	gmKnown = false
	now = now.Add(speakerVerdictTTL + time.Millisecond)
	if f.hears(gm) {
		t.Error("the filter still hears a speaker whose admission ran out and whom the predicate now refuses")
	}

	// A frame Discord has not attributed to anybody is nobody's, and the
	// predicate is not even asked.
	before := len(asked)
	if newSpeakerFilter(anyone).hears(0) || f.hears(0) {
		t.Error("the filter heard a frame with no speaker id")
	}
	if len(asked) != before {
		t.Error("the predicate was asked about a frame with no speaker id")
	}
}

// TestPlanningInboundOptions_OnlyACallFiltersItsInbound: a Voice Session's
// inbound loop gets no filter option at all.
func TestPlanningInboundOptions_OnlyACallFiltersItsInbound(t *testing.T) {
	if opts := planningInboundOptions(nil); len(opts) != 0 {
		t.Errorf("a Voice Session got %d inbound filter options, want none", len(opts))
	}
	run := newPlanningRun(PlanningCall{Engine: silentEngine{}}, gmOnly("1"))
	if opts := planningInboundOptions(run); len(opts) != 1 {
		t.Errorf("a Planning Call got %d inbound options, want the speaker filter", len(opts))
	}
}

// voiceStates builds a voice-state cache as a client with the given flags
// keeps it, holding the given states.
func voiceStates(flags cache.Flags, states ...discord.VoiceState) cache.Caches {
	caches := cache.New(cache.WithCaches(flags))
	for _, vs := range states {
		caches.AddVoiceState(vs)
	}
	return caches
}

func inChannel(guild, channel, user snowflake.ID) discord.VoiceState {
	return discord.VoiceState{GuildID: guild, ChannelID: &channel, UserID: user}
}

// TestAllowedOccupant_ReadsTheVoiceStateCache: somebody the call hears has to
// be in THIS guild's channel, and the Bot does not count as its own audience.
func TestAllowedOccupant_ReadsTheVoiceStateCache(t *testing.T) {
	const (
		guild, channel = snowflake.ID(10), snowflake.ID(20)
		bot            = snowflake.ID(1)
		gm, player     = snowflake.ID(900000000000000001), snowflake.ID(900000000000000002)
	)
	gmPredicate := newPlanningRun(PlanningCall{}, gmOnly(gm.String())).allow
	openPredicate := newPlanningRun(PlanningCall{}, anyone).allow

	cases := []struct {
		name   string
		states []discord.VoiceState
		allow  func(string) bool
		want   bool
	}{
		{"the GM is in the channel", []discord.VoiceState{inChannel(guild, channel, bot), inChannel(guild, channel, gm)}, gmPredicate, true},
		{"only a player is in the channel", []discord.VoiceState{inChannel(guild, channel, bot), inChannel(guild, channel, player)}, gmPredicate, false},
		{"the GM is in another channel", []discord.VoiceState{inChannel(guild, channel+1, gm)}, gmPredicate, false},
		{"the GM is in another guild's channel", []discord.VoiceState{inChannel(guild+1, channel, gm)}, gmPredicate, false},
		{"the GM left voice", []discord.VoiceState{{GuildID: guild, UserID: gm}}, gmPredicate, false},
		{"open call, the Bot alone", []discord.VoiceState{inChannel(guild, channel, bot)}, openPredicate, false},
		{"open call, a player is there", []discord.VoiceState{inChannel(guild, channel, bot), inChannel(guild, channel, player)}, openPredicate, true},
		{"nobody at all", nil, openPredicate, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caches := voiceStates(cache.FlagVoiceStates, tc.states...)
			if got := allowedOccupant(caches, bot, guild, channel, tc.allow); got != tc.want {
				t.Errorf("allowedOccupant = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("the cache's own self user wins over the application id", func(t *testing.T) {
		caches := voiceStates(cache.FlagVoiceStates, inChannel(guild, channel, bot))
		caches.SetSelfUser(discord.OAuth2User{User: discord.User{ID: bot}})
		if allowedOccupant(caches, snowflake.ID(999), guild, channel, openPredicate) {
			t.Error("the Bot counted as its own audience although the cache knows who it is")
		}
	})

	// Why the cache flag matters: a client built without it drops every voice
	// state on the floor, and the GM sitting in the channel is never seen.
	t.Run("a cache without the voice-state flag sees nobody", func(t *testing.T) {
		caches := voiceStates(cache.FlagsNone, inChannel(guild, channel, gm))
		if allowedOccupant(caches, bot, guild, channel, gmPredicate) {
			t.Error("a flagless cache reported an occupant; this test's premise about disgo is wrong")
		}
	})
}

// TestLiveOpeningProbe_PresenceAndReadiness pins what the opening believes
// about the room from the DAVE session's report: in an OPEN call the voice
// gateway's peer count is presence on its own (the cache may lag or be empty);
// in a GM-only call it is not, because a peer is not necessarily the GM. And
// the media path is ready when DAVE says so, or when nothing reports at all.
func TestLiveOpeningProbe_PresenceAndReadiness(t *testing.T) {
	const guild, channel, bot = snowflake.ID(10), snowflake.ID(20), snowflake.ID(1)
	empty := voiceStates(cache.FlagVoiceStates)
	report := func(ml gxvoice.MediaLiveness, ok bool) func() (gxvoice.MediaLiveness, bool) {
		return func() (gxvoice.MediaLiveness, bool) { return ml, ok }
	}
	open := newPlanningRun(PlanningCall{OpenToAll: true}, anyone)
	gmCall := newPlanningRun(PlanningCall{}, gmOnly("900000000000000001"))

	cases := []struct {
		name         string
		run          *planningRun
		liveness     func() (gxvoice.MediaLiveness, bool)
		wantOccupied bool
		wantReady    bool
	}{
		{"open call, a peer announced, cache empty", open, report(gxvoice.MediaLiveness{DaveReady: true, DavePeers: 1}, true), true, true},
		{"open call, no peer", open, report(gxvoice.MediaLiveness{DaveReady: true}, true), false, true},
		{"open call, a peer but the group is not ready", open, report(gxvoice.MediaLiveness{DavePeers: 2}, true), true, false},
		{"GM-only call, a peer announced, cache empty", gmCall, report(gxvoice.MediaLiveness{DaveReady: true, DavePeers: 3}, true), false, true},
		{"alone in an encrypted channel", gmCall, report(gxvoice.MediaLiveness{}, true), false, false},
		{"no transport monitor: no peers known, treated as ready", open, report(gxvoice.MediaLiveness{DavePeers: 4}, false), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			probe := liveOpeningProbe(empty, bot, guild, channel, tc.liveness, tc.run)
			if got := probe.occupied(); got != tc.wantOccupied {
				t.Errorf("occupied = %v, want %v", got, tc.wantOccupied)
			}
			if got := probe.mediaReady(); got != tc.wantReady {
				t.Errorf("mediaReady = %v, want %v", got, tc.wantReady)
			}
		})
	}

	t.Run("GM-only call, the GM in the cache", func(t *testing.T) {
		gm := snowflake.ID(900000000000000001)
		caches := voiceStates(cache.FlagVoiceStates, inChannel(guild, channel, gm))
		probe := liveOpeningProbe(caches, bot, guild, channel, report(gxvoice.MediaLiveness{DaveReady: true}, true), gmCall)
		if !probe.ready() {
			t.Error("the GM is in the channel and DAVE is ready, but the room is not")
		}
	})
}

// TestAcquireClient_KeepsVoiceStates builds the per-cycle Discord client from
// the REAL option list acquireClient assembles and checks what the opening
// depends on: the client's cache keeps voice states. disgo's default keeps
// none, so without [ClientCacheOpt] in that list the cache would stay empty
// with the gateway intent set and everything else green.
func TestAcquireClient_KeepsVoiceStates(t *testing.T) {
	token := base64.RawStdEncoding.EncodeToString([]byte(snowflake.ID(42).String())) + ".x.y"
	stop := errors.New("built; not dialing Discord")
	var (
		flags cache.Flags
		kept  bool
	)
	orig := newDiscordClient
	t.Cleanup(func() { newDiscordClient = orig })
	newDiscordClient = func(token string, opts ...bot.ConfigOpt) (*bot.Client, error) {
		// disgo's default REST rate limiter starts a goroutine it never stops.
		opts = append(opts, bot.WithRestClientConfigOpts(rest.WithRateLimiter(rest.NewNoopRateLimiter())))
		client, err := disgo.New(token, opts...)
		if err != nil {
			return nil, err
		}
		defer client.Close(context.Background())
		flags = client.Caches.CacheFlags()
		channel := snowflake.ID(20)
		client.Caches.AddVoiceState(discord.VoiceState{GuildID: 10, ChannelID: &channel, UserID: 30})
		_, kept = client.Caches.VoiceState(10, 30)
		return nil, stop
	}

	if _, _, err := acquireClient(context.Background(), Config{Token: token}, voiceevent.NewBus(), discard()); !errors.Is(err, stop) {
		t.Fatalf("acquireClient = %v, want the test's stop error (did disgo.New fail on the real option list?)", err)
	}
	if !flags.Has(cache.FlagVoiceStates) {
		t.Errorf("the per-cycle client's cache flags = %v, want the voice-state flag", flags)
	}
	if !kept {
		t.Error("the per-cycle client's cache dropped a voice state")
	}
}

// muteSynth is a synthesizer that says nothing: the roster-assembly test
// needs one to build a Replier.
type muteSynth struct{}

func (*muteSynth) AudioMarkupPrompt(tts.Voice) string { return "" }

func (*muteSynth) Synthesize(context.Context, tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	ch := make(chan tts.AudioChunk)
	close(ch)
	return ch, nil
}
