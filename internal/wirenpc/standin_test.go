package wirenpc

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/retry"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

const (
	thorinID      = "7b0c9a52-3f0e-4f0e-9a43-0d3a3f5f2c11"
	thorinSpeaker = "222"
)

// thorin is an active Stand-in as the session Manager hands it over.
func thorin() StandIn {
	return StandIn{
		CharacterID:   thorinID,
		Name:          "Thorin",
		Aliases:       []string{"Eichenschild"},
		Voice:         tts.Voice{ProviderID: "test", VoiceID: "thorin-voice", Name: "Thorin"},
		DiscordUserID: thorinSpeaker,
		ActivatedAt:   time.Unix(1700000000, 0),
	}
}

// fixedStandIns is a StandInView over a mutable set.
type fixedStandIns struct {
	mu     sync.Mutex
	active []StandIn
}

func (v *fixedStandIns) ActiveStandIns(uuid.UUID) []StandIn {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]StandIn(nil), v.active...)
}

func (v *fixedStandIns) set(active ...StandIn) {
	v.mu.Lock()
	v.active = active
	v.mu.Unlock()
}

// TestRoster_ApplyStandIns_AddsAndRemovesIdempotently: the roster is reconciled
// to the active set — a Stand-in in the set is routable by its Character's name
// (for everyone but its own player), one that left the set is gone, and applying
// the same set twice changes nothing. A Character NPC is never touched.
func TestRoster_ApplyStandIns_AddsAndRemovesIdempotently(t *testing.T) {
	synth := &recordingSynth{}
	r := newRosterFor([]npcSpec{specFor("npc-bart", "Bart", "")},
		[]*agent.Replier{replierFor(specFor("npc-bart", "Bart", ""), "Aye.", synth)}, synth)

	r.ApplyStandIns([]StandIn{thorin()})
	r.ApplyStandIns([]StandIn{thorin()}) // a second event for the same set

	if got := routedFrom(r, "111", "Thorin, what do you think?"); got != thorinID {
		t.Fatalf("another player naming the Stand-in routed to %q, want %q", got, thorinID)
	}
	if got := routedFrom(r, "111", "Eichenschild, was meinst du?"); got != thorinID {
		t.Errorf("the kept alias routed to %q, want %q", got, thorinID)
	}
	if got := routedFrom(r, thorinSpeaker, "Thorin, what do you think?"); got == thorinID {
		t.Error("the Character's own player was routed to their Stand-in")
	}
	if got := routedTo(r, "Thorin, what do you think?"); got == thorinID {
		t.Error("an unattributed utterance was routed to a Stand-in, want it to fail closed")
	}
	if got := routedFrom(r, "111", "Bart, a drink"); got != "npc-bart" {
		t.Errorf("Character NPC routing = %q after a Stand-in joined, want npc-bart", got)
	}

	r.ApplyStandIns(nil)
	r.ApplyStandIns(nil)

	if got := routedFrom(r, "111", "Thorin, what do you think?"); got == thorinID {
		t.Error("a Stand-in that left the active set is still routable")
	}
	if _, ok := r.Voice(thorinID); ok {
		t.Error("a Stand-in that left the active set still has a voice in the roster")
	}
	if got := routedFrom(r, "111", "Bart, a drink"); got != "npc-bart" {
		t.Errorf("reconciling Stand-ins removed a Character NPC: routed to %q", got)
	}
	if _, ok := r.Voice("npc-bart"); !ok {
		t.Error("reconciling Stand-ins dropped a Character NPC from the roster")
	}
}

// TestRoster_ApplyStandIns_RoutesAsStandInRole: the routing target carries the
// Stand-in role and the Character's id, which is what the transcript marking and
// the floor cut key on.
func TestRoster_ApplyStandIns_RoutesAsStandInRole(t *testing.T) {
	r := silentRoster()
	r.ApplyStandIns([]StandIn{thorin()})

	routed := r.matcher.TargetMatchFrom("111", "Thorin, are you there?")
	if len(routed) != 1 {
		t.Fatalf("routed %d targets, want 1", len(routed))
	}
	if got := routed[0].Target; got.AgentID != thorinID || got.AgentRole != voiceevent.AgentRoleStandIn || got.Name != "Thorin" {
		t.Errorf("target = %+v, want the Character id, role standin, name Thorin", got)
	}
}

// TestRoster_Voice_ServesAStandIn: /say as an active Stand-in is rendered in the
// Stand-in's voice, looked up by Character id.
func TestRoster_Voice_ServesAStandIn(t *testing.T) {
	r := silentRoster()
	r.AddNPC(specFor("bart", "Bart", ""))
	r.ApplyStandIns([]StandIn{thorin()})

	v, ok := r.Voice(thorinID)
	if !ok {
		t.Fatal("Voice(character id) not found for an active Stand-in")
	}
	if v.VoiceID != "thorin-voice" {
		t.Errorf("Voice(character id) = %+v, want the Stand-in voice", v)
	}
}

// TestWireStandIns_ReSeedsAFreshRoster: a mid-session reconnect rebuilds the
// roster from the Agents alone; the Stand-ins that were active are put back from
// the view, and a later change converges the roster to the view again.
func TestWireStandIns_ReSeedsAFreshRoster(t *testing.T) {
	bus := voiceevent.NewBus()
	view := &fixedStandIns{}
	view.set(thorin())

	r := silentRoster()
	r.AddNPC(specFor("bart", "Bart", ""))
	unsub := wireStandIns(bus, r, view, uuid.New())

	if got := routedFrom(r, "111", "Thorin, hello"); got != thorinID {
		t.Fatalf("after the seed the Stand-in routed to %q, want %q", got, thorinID)
	}

	// The payload is not trusted: the view is the truth.
	view.set()
	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: thorinID, Name: "Thorin", Active: true})
	if got := routedFrom(r, "111", "Thorin, hello"); got == thorinID {
		t.Error("the Stand-in is still routable after it left the view")
	}

	view.set(thorin())
	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: thorinID, Name: "Thorin", Active: true})
	if got := routedFrom(r, "111", "Thorin, hello"); got != thorinID {
		t.Errorf("after reactivation the Stand-in routed to %q, want %q", got, thorinID)
	}

	unsub()
	view.set()
	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: thorinID, Active: false})
	if got := routedFrom(r, "111", "Thorin, hello"); got != thorinID {
		t.Error("the roster changed after unsubscribing")
	}
}

// TestWireStandIns_NilViewIsInert: the standalone paths wire no view.
func TestWireStandIns_NilViewIsInert(t *testing.T) {
	bus := voiceevent.NewBus()
	r := silentRoster()
	r.AddNPC(specFor("bart", "Bart", ""))
	defer wireStandIns(bus, r, nil, uuid.New())()

	bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: thorinID, Name: "Thorin", Active: true})
	if _, ok := r.Voice(thorinID); ok {
		t.Error("a Stand-in joined the roster with no view wired")
	}
}

// TestWireStandIns_ConcurrentSeedAndEvents_RaceClean: the seed runs on the
// cycle's goroutine while events arrive on the publisher's.
func TestWireStandIns_ConcurrentSeedAndEvents_RaceClean(t *testing.T) {
	bus := voiceevent.NewBus()
	view := &fixedStandIns{}
	r := silentRoster()
	r.AddNPC(specFor("bart", "Bart", ""))

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			if i%2 == 0 {
				view.set(thorin())
			} else {
				view.set()
			}
			bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: thorinID})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			wireStandIns(bus, r, view, uuid.Nil)()
		}
	}()
	wg.Wait()

	view.set()
	wireStandIns(bus, r, view, uuid.Nil)()
	if _, ok := r.Voice(thorinID); ok {
		t.Error("the roster did not converge to the empty view")
	}
}

// requestCapturingProvider records every request it is handed.
type requestCapturingProvider struct {
	mu   sync.Mutex
	reqs []llm.Request
}

func (p *requestCapturingProvider) Complete(_ context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	ch := make(chan llm.StreamEvent)
	go func() {
		defer close(ch)
		ch <- llm.StreamEvent{Type: llm.EventText, Text: "I would wait for the others."}
		ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "end_turn"}
	}()
	return ch, nil
}

func (p *requestCapturingProvider) requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.reqs...)
}

func routeToThorin(text string) voiceevent.AddressRouted {
	return voiceevent.AddressRouted{At: time.Now(), Text: text, SpeakerID: "111",
		Target: voiceevent.AddressTarget{AgentID: thorinID, AgentRole: voiceevent.AgentRoleStandIn, Name: "Thorin"}}
}

// TestStandInReplier_NoToolsAndThePrimaryNPCsModel: a Stand-in holds no Tool
// Grants, so its requests declare no Tools at all (no dice, no remembering, no
// proposals), and they run — and are metered — on the primary Character NPC's
// model rather than on an empty one, which the spend meter prices at its
// conservative fallback.
func TestStandInReplier_NoToolsAndThePrimaryNPCsModel(t *testing.T) {
	prov := &requestCapturingProvider{}
	reg := tool.BuiltinRegistry(tool.Deps{})
	engineFor := engineFactory(prov, reg, "en", observe.Discard{}, observe.ProviderGroq, retry.Policy{})

	bart := specFor("npc-bart", "Bart", "")
	bart.model = "openai/gpt-oss-120b"
	bart.grants = []tool.Grant{{ToolName: diceToolName}}
	deps := rosterDepsForLive(conversationDeps{
		log:  slog.New(slog.DiscardHandler),
		npcs: []npcSpec{bart, specFor("npc-mira", "Mira", "")},
	}, engineFor, &recordingSynth{}, 16)

	r := deps.replierFor(standInSpec(thorin()))
	if err := r.ReplyStream()(context.Background(), routeToThorin("Thorin, roll for initiative"), func(orchestrator.Reply) error { return nil }); err != nil {
		t.Fatalf("ReplyStream: %v", err)
	}

	reqs := prov.requests()
	if len(reqs) == 0 {
		t.Fatal("the provider was never called")
	}
	for i, req := range reqs {
		if len(req.Tools) != 0 {
			t.Errorf("request %d declares %d Tools, want none for a Stand-in", i, len(req.Tools))
		}
		if req.Model != "openai/gpt-oss-120b" {
			t.Errorf("request %d model = %q, want the primary Character NPC's model", i, req.Model)
		}
	}
}

// turnRecorder captures the messages of every turn, not just the last.
type turnRecorder struct {
	turns [][]llm.Message
}

func (e *turnRecorder) Generate(_ context.Context, msgs []llm.Message) (string, error) {
	e.turns = append(e.turns, append([]llm.Message(nil), msgs...))
	return "Hm.", nil
}

func (e *turnRecorder) GenerateStream(ctx context.Context, msgs []llm.Message, onText func(string) error) (string, error) {
	line, _ := e.Generate(ctx, msgs)
	if onText != nil {
		if err := onText(line); err != nil {
			return line, err
		}
	}
	return line, nil
}

// turnFacts returns a different fact on every call.
type turnFacts struct{ calls int }

func (f *turnFacts) Facts(context.Context, string) []string {
	f.calls++
	return []string{fmt.Sprintf("### Who you are: Thorin (character profile)\nGruff dwarf, turn-%d.", f.calls)}
}

type fixedFacts []string

func (f fixedFacts) Facts(context.Context, string) []string { return f }

type fixedMemory agent.Memory

func (m fixedMemory) Recall(context.Context, string, string) agent.Memory { return agent.Memory(m) }

// TestStandInReplier_Prompt: the Stand-in's prompt is the understudy persona —
// a session-constant prefix (ADR-0059) — with the Character's profile arriving
// as a fact in the volatile tail (ADR-0008). It is fed by the Stand-in's own
// recallers, never the Campaign's: no world facts, no campaign-wide memory. Its
// own Character is not listed among the humans at the table.
func TestStandInReplier_Prompt(t *testing.T) {
	eng := &turnRecorder{}
	facts := &turnFacts{}
	var askedFor []string
	deps := rosterDepsForLive(conversationDeps{
		log:              slog.New(slog.DiscardHandler),
		language:         "de",
		npcs:             []npcSpec{specFor("npc-bart", "Bart", ""), specFor("npc-mira", "Mira", "")},
		speakerName:      func(string) string { return "Artusas" },
		playerCharacters: []string{"Artusas", "Thorin", "Kira"},
		facts:            fixedFacts{"CAMPAIGN-WIDE NODE FACT"},
		memory:           fixedMemory{Personal: []string{"NPC MEMORY"}, World: []string{"WORLD MEMORY"}},
		standInFacts:     facts,
		standInMemory: func(discordUserID string) agent.MemoryRecaller {
			askedFor = append(askedFor, discordUserID)
			return fixedMemory{Personal: []string{"Thorin: I will not cross that bridge."}}
		},
	}, func(npcSpec) agent.Engine { return eng }, &recordingSynth{}, 16)

	r := deps.replierFor(standInSpec(thorin()))
	for _, text := range []string{"Thorin, what do you think?", "And the bridge?"} {
		if err := r.ReplyStream()(context.Background(), routeToThorin(text), func(orchestrator.Reply) error { return nil }); err != nil {
			t.Fatalf("ReplyStream: %v", err)
		}
	}
	if len(eng.turns) != 2 {
		t.Fatalf("engine saw %d turns, want 2", len(eng.turns))
	}
	if len(askedFor) != 1 || askedFor[0] != thorinSpeaker {
		t.Errorf("stand-in memory was resolved for %q, want once for the Character's player %q", askedFor, thorinSpeaker)
	}

	prefix := eng.turns[0][0].Text
	if eng.turns[1][0].Text != prefix {
		t.Errorf("the stable prefix changed between turns:\n%q\nvs\n%q", prefix, eng.turns[1][0].Text)
	}
	if !strings.Contains(prefix, "You are standing in for Thorin (also called Eichenschild)") {
		t.Errorf("prefix does not open with the understudy persona:\n%q", prefix)
	}
	if !strings.Contains(prefix, "the campaign language is de") {
		t.Errorf("prefix does not name the campaign language:\n%q", prefix)
	}
	if strings.Contains(prefix, "Who you are") || strings.Contains(prefix, "Gruff dwarf") {
		t.Errorf("the profile reached the stable prefix, want it in the tail only:\n%q", prefix)
	}
	if !strings.Contains(prefix, "Player characters at the table (each played by a human): Artusas, Kira.") {
		t.Errorf("players list should name the others and leave the Stand-in's own Character out:\n%q", prefix)
	}
	if !strings.Contains(prefix, "Fellow NPCs (AI-played like you; a user-line prefix never refers to them): Bart, Mira.") {
		t.Errorf("fellow NPCs not listed:\n%q", prefix)
	}

	for i, turn := range eng.turns {
		tail := turn[len(turn)-1]
		if tail.Role != llm.RoleSystem {
			t.Fatalf("turn %d: last message role = %q, want the volatile system tail", i, tail.Role)
		}
		want := fmt.Sprintf("### Who you are: Thorin (character profile)\nGruff dwarf, turn-%d.", i+1)
		if !strings.Contains(tail.Text, want) {
			t.Errorf("turn %d: tail lacks this turn's profile fact %q:\n%q", i, want, tail.Text)
		}
		if !strings.Contains(tail.Text, "You personally witnessed:\n- Thorin: I will not cross that bridge.") {
			t.Errorf("turn %d: tail lacks the Stand-in's own recalled exchanges:\n%q", i, tail.Text)
		}
		all := ""
		for _, m := range turn {
			all += m.Text + "\n"
		}
		for _, leak := range []string{"around the campaign", "WORLD MEMORY", "NPC MEMORY", "CAMPAIGN-WIDE NODE FACT"} {
			if strings.Contains(all, leak) {
				t.Errorf("turn %d: prompt carries %q, want none of the Campaign's recall in a Stand-in's prompt", i, leak)
			}
		}
	}
}

// TestStandInReplier_NoRecallersWired: with no Stand-in recallers (and for a
// Character bound to nobody) the Stand-in still answers, on the persona alone,
// and never falls back to the Campaign's recallers.
func TestStandInReplier_NoRecallersWired(t *testing.T) {
	eng := &turnRecorder{}
	deps := rosterDepsForLive(conversationDeps{
		log:           slog.New(slog.DiscardHandler),
		npcs:          []npcSpec{specFor("npc-bart", "Bart", "")},
		facts:         fixedFacts{"CAMPAIGN-WIDE NODE FACT"},
		memory:        fixedMemory{World: []string{"WORLD MEMORY"}},
		standInMemory: func(string) agent.MemoryRecaller { return nil },
	}, func(npcSpec) agent.Engine { return eng }, &recordingSynth{}, 16)

	r := deps.replierFor(standInSpec(thorin()))
	if err := r.ReplyStream()(context.Background(), routeToThorin("Thorin?"), func(orchestrator.Reply) error { return nil }); err != nil {
		t.Fatalf("ReplyStream: %v", err)
	}
	if len(eng.turns) != 1 {
		t.Fatalf("engine saw %d turns, want 1", len(eng.turns))
	}
	for _, m := range eng.turns[0] {
		if strings.Contains(m.Text, "WORLD MEMORY") || strings.Contains(m.Text, "CAMPAIGN-WIDE NODE FACT") {
			t.Errorf("prompt fell back to the Campaign's recallers:\n%q", m.Text)
		}
	}
}

// TestRosterDepsForLive_CharacterNPCKeepsTheCampaignRecallers: the Stand-in
// branch must not leak the other way.
func TestRosterDepsForLive_CharacterNPCKeepsTheCampaignRecallers(t *testing.T) {
	eng := &turnRecorder{}
	bart := specFor("npc-bart", "Bart", "")
	deps := rosterDepsForLive(conversationDeps{
		log:          slog.New(slog.DiscardHandler),
		npcs:         []npcSpec{bart},
		facts:        fixedFacts{"CAMPAIGN-WIDE NODE FACT"},
		standInFacts: fixedFacts{"STAND-IN PROFILE"},
	}, func(npcSpec) agent.Engine { return eng }, &recordingSynth{}, 16)

	r := deps.replierFor(bart)
	route := voiceevent.AddressRouted{At: time.Now(), Text: "Bart, a drink",
		Target: voiceevent.AddressTarget{AgentID: "npc-bart", AgentRole: voiceevent.AgentRoleCharacter, Name: "Bart"}}
	if err := r.ReplyStream()(context.Background(), route, func(orchestrator.Reply) error { return nil }); err != nil {
		t.Fatalf("ReplyStream: %v", err)
	}
	turn := eng.turns[0]
	tail := turn[len(turn)-1].Text
	if !strings.Contains(tail, "CAMPAIGN-WIDE NODE FACT") || strings.Contains(tail, "STAND-IN PROFILE") {
		t.Errorf("a Character NPC's tail = %q, want the Campaign's facts and no Stand-in profile", tail)
	}
}

// TestCycleConversationDeps_CarriesTheStandInRecallers: every reconnect cycle
// rebuilds the pipeline from the session Config; a Stand-in activated after a
// reconnect must still find its recallers there. Dropping the hand-off is
// invisible elsewhere — the Stand-in would simply answer knowing nothing.
func TestCycleConversationDeps_CarriesTheStandInRecallers(t *testing.T) {
	mem := fixedMemory{Personal: []string{"x"}}
	facts := fixedFacts{"profile"}
	view := &fixedStandIns{}
	cfg := Config{
		StandIns:      view,
		StandInFacts:  facts,
		StandInMemory: func(string) agent.MemoryRecaller { return mem },
	}

	deps := cycleConversationDeps(voiceevent.NewBus(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		cfg, nil, &fakeCyclePump{}, nil)

	if deps.standInMemory == nil || deps.standInMemory("222") == nil {
		t.Error("deps.standInMemory is not the Config's StandInMemory")
	}
	if got, _ := deps.standInFacts.(fixedFacts); len(got) != 1 || got[0] != "profile" {
		t.Errorf("deps.standInFacts = %#v, want the Config's StandInFacts", deps.standInFacts)
	}
	if cfg.StandIns != StandInView(view) {
		t.Error("Config.StandIns does not hold the view")
	}
}
