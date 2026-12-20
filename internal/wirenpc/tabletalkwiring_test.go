package wirenpc

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TestCycleConversationDeps_CarriesTableTalk pins the hop from the session's
// ring to one cycle's pipeline (#696): the SAME ring, not a copy and not a new
// one, so a reconnect cycle's fresh Repliers read what the previous cycle heard.
func TestCycleConversationDeps_CarriesTableTalk(t *testing.T) {
	ring := orchestrator.NewTableTalk(orchestrator.TableTalkConfig{})
	deps := cycleConversationDeps(voiceevent.NewBus(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		Config{tableTalk: ring}, nil, &fakeCyclePump{}, nil)

	if deps.tableTalk != ring {
		t.Fatalf("deps.tableTalk = %p, want the session ring %p", deps.tableTalk, ring)
	}
}

// ringsPerCycle drives the REAL [Run] over cfg through two connect cycles (the
// first drops, the second ends the session) and returns the ring each cycle was
// handed.
func ringsPerCycle(t *testing.T, cfg Config) []*orchestrator.TableTalk {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	orig := serveCycle
	t.Cleanup(func() { serveCycle = orig })
	var rings []*orchestrator.TableTalk
	serveCycle = func(ctx context.Context, cfg Config, _, _ snowflake.ID, _ *slog.Logger, connected func(), _ *sessionOnce) error {
		rings = append(rings, cfg.tableTalk)
		connected()
		if len(rings) == 1 {
			return errors.New("voice connection dropped")
		}
		cancel()
		return ctx.Err()
	}
	cfg.Guild, cfg.Channel = "1", "2"
	if err := Run(ctx, cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(rings) != 2 {
		t.Fatalf("Run served %d cycles, want 2", len(rings))
	}
	return rings
}

// TestRun_TableTalkOn_OneRingAcrossCycles: a Voice Session builds ONE ring and
// every reconnect cycle gets that same ring, so what the room heard before a
// Discord drop is still there for the next cycle's fresh Repliers.
func TestRun_TableTalkOn_OneRingAcrossCycles(t *testing.T) {
	rings := ringsPerCycle(t, Config{TableTalk: true})
	if rings[0] == nil {
		t.Fatal("TableTalk on: the first cycle got no ring")
	}
	if rings[1] != rings[0] {
		t.Fatalf("the reconnect cycle got ring %p, want the session's ring %p", rings[1], rings[0])
	}
}

// TestRun_TableTalkOff_NoRing: the Config zero value (and GLYPHOXA_TABLE_TALK=0)
// builds no ring at all.
func TestRun_TableTalkOff_NoRing(t *testing.T) {
	for i, ring := range ringsPerCycle(t, Config{}) {
		if ring != nil {
			t.Fatalf("TableTalk off: cycle %d got a ring", i+1)
		}
	}
}

// heardRing is a session ring that already heard one human line.
func heardRing(t *testing.T) *orchestrator.TableTalk {
	t.Helper()
	ring := orchestrator.NewTableTalk(orchestrator.TableTalkConfig{})
	bus := voiceevent.NewBus()
	unbind := ring.Bind(t.Context(), bus)
	bus.Publish(voiceevent.STTFinal{At: time.Now(), TurnID: "T0", SpeakerID: "222", Text: "The cellar door is open."})
	unbind()
	return ring
}

// tailOfTurn builds spec's Replier through the live roster deps with ring as
// the session's Table Talk, answers one utterance routed to it, and returns
// the request's volatile tail ("" when the request has none).
func tailOfTurn(t *testing.T, ring *orchestrator.TableTalk, spec npcSpec) string {
	t.Helper()
	eng := &turnRecorder{}
	deps := rosterDepsForLive(conversationDeps{
		log:       slog.New(slog.DiscardHandler),
		npcs:      []npcSpec{specFor("npc-bart", "Bart", ""), specFor("npc-mira", "Mira", "")},
		tableTalk: ring,
	}, func(npcSpec) agent.Engine { return eng }, &recordingSynth{}, 16)

	r := deps.replierFor(spec)
	route := voiceevent.AddressRouted{At: time.Now(), TurnID: "T1", SpeakerID: "111", Text: spec.name + ", well?",
		Target: voiceevent.AddressTarget{AgentID: spec.agentID, AgentRole: spec.role, Name: spec.name}}
	if err := r.ReplyStream()(context.Background(), route, func(orchestrator.Reply) error { return nil }); err != nil {
		t.Fatalf("ReplyStream: %v", err)
	}
	if len(eng.turns) != 1 {
		t.Fatalf("engine saw %d turns, want 1", len(eng.turns))
	}
	msgs := eng.turns[0]
	if last := msgs[len(msgs)-1]; last.Role == llm.RoleSystem && len(msgs) > 2 {
		return last.Text
	}
	return ""
}

// replyTurnRecorder captures messages and replies with a fixed string.
type replyTurnRecorder struct {
	turns [][]llm.Message
	reply string
}

func (e *replyTurnRecorder) Generate(_ context.Context, msgs []llm.Message) (string, error) {
	e.turns = append(e.turns, append([]llm.Message(nil), msgs...))
	return e.reply, nil
}

func (e *replyTurnRecorder) GenerateStream(ctx context.Context, msgs []llm.Message, onText func(string) error) (string, error) {
	line, _ := e.Generate(ctx, msgs)
	if onText != nil {
		if err := onText(line); err != nil {
			return line, err
		}
	}
	return line, nil
}

// TestRosterDeps_NilRing_LeavesRecallerNil: with Table Talk off the session has
// no ring, and no Replier gets a recaller — not even a typed-nil one, which
// would switch the reply-side label guard on and dereference nil on the turn.
func TestRosterDeps_NilRing_LeavesRecallerNil(t *testing.T) {
	eng := &replyTurnRecorder{reply: "You: Aye."}
	spec := specFor("npc-bart", "Bart", "")
	deps := rosterDepsForLive(conversationDeps{
		log:  slog.New(slog.DiscardHandler),
		npcs: []npcSpec{spec},
	}, func(npcSpec) agent.Engine { return eng }, &recordingSynth{}, 16)
	r := deps.replierFor(spec)
	route := voiceevent.AddressRouted{At: time.Now(), TurnID: "T1", SpeakerID: "111", Text: "Bart, well?",
		Target: voiceevent.AddressTarget{AgentID: spec.agentID, AgentRole: spec.role, Name: spec.name}}
	var spoken []string
	if err := r.ReplyStream()(context.Background(), route, func(rep orchestrator.Reply) error {
		spoken = append(spoken, rep.Sentence)
		return nil
	}); err != nil {
		t.Fatalf("ReplyStream: %v", err)
	}
	msgs := eng.turns[0]
	if last := msgs[len(msgs)-1]; last.Role == llm.RoleSystem && len(msgs) > 2 {
		t.Fatalf("Table Talk off: request carries a tail:\n%s", last.Text)
	}
	// If a typed-nil recaller slipped through, the reply-side label guard would
	// strip "You: " (or panic).
	if got := strings.Join(spoken, ""); got != "You: Aye." {
		t.Fatalf("spoken = %q, want verbatim %q (label guard must stay off)", got, "You: Aye.")
	}
}

// TestRosterDeps_ButlerGetsNoTableTalk: a Character NPC reads the session's
// ring, the Butler never does (ADR-0024: non-GM speech must not reach it,
// not even through its context).
func TestRosterDeps_ButlerGetsNoTableTalk(t *testing.T) {
	ring := heardRing(t)

	bart := tailOfTurn(t, ring, specFor("npc-bart", "Bart", ""))
	if !strings.Contains(bart, agent.TableTalkHeading) || !strings.Contains(bart, "The cellar door is open.") {
		t.Fatalf("Character NPC tail lacks Table Talk:\n%s", bart)
	}

	butler := npcSpec{agentID: "glyphoxa", name: "Glyphoxa", role: voiceevent.AgentRoleButler, addressOnly: true,
		persona: "You are Glyphoxa.", voice: specFor("glyphoxa", "Glyphoxa", "").voice}
	if tail := tailOfTurn(t, ring, butler); strings.Contains(tail, agent.TableTalkHeading) || strings.Contains(tail, "cellar") {
		t.Fatalf("Butler tail carries Table Talk:\n%s", tail)
	}
}

// TestRosterDeps_StandInGetsTableTalk: a Stand-in follows the live scene like a
// Character NPC does (ADR-0066 amendment 2026-12-03).
func TestRosterDeps_StandInGetsTableTalk(t *testing.T) {
	tail := tailOfTurn(t, heardRing(t), standInSpec(thorin()))
	if !strings.Contains(tail, agent.TableTalkHeading) || !strings.Contains(tail, "The cellar door is open.") {
		t.Fatalf("Stand-in tail lacks Table Talk:\n%s", tail)
	}
}
