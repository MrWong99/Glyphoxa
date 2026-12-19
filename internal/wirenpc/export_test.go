package wirenpc

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// This file opens the voice loop to the external test package (wirenpc_test),
// which may import the session Manager — something the in-package tests cannot
// do, because the Manager imports this package. It lets a test run a REAL
// Manager over the REAL [Run] with only Discord replaced.

// TestCycles is the voice loop with Discord taken out: every connect cycle that
// [Run] starts gets its Conversation from the real [serveJoined], the call site
// production serves from, and registers its reactors on the session's bus, but joins no voice channel.
type TestCycles struct {
	synth tts.Synthesizer
	up    chan *TestCycle

	// occupied and mediaReady are what a Planning Call's opening is told about
	// the room in place of the Discord voice-state cache and the DAVE session:
	// see [TestCycles.SetRoom]. Both start false — an empty channel.
	occupied, mediaReady atomic.Bool
}

// SetRoom sets what a Planning Call's opening sees of the room: whether somebody
// the call hears is in the channel, and whether audio played now would go out.
func (tc *TestCycles) SetRoom(occupied, mediaReady bool) {
	tc.occupied.Store(occupied)
	tc.mediaReady.Store(mediaReady)
}

// TestCycle is one connect cycle that is up and serving.
type TestCycle struct {
	bus    *voiceevent.Bus
	roster *Roster
	drop   chan struct{}
	once   sync.Once

	// invoked counts the TTSInvoked seen per turn while the cycle is up;
	// delivered counts the FirstAudio [TestCycle.Delivered] published.
	mu        sync.Mutex
	invoked   map[string]int
	delivered map[string]int
}

// ServeCyclesWithoutDiscord swaps the connect-and-serve seam and the LLM
// constructor for the test's lifetime. provider answers every Agent's and
// Stand-in's turn; synth is the cycle's synthesizer.
func ServeCyclesWithoutDiscord(t *testing.T, provider llm.Provider, synth tts.Synthesizer) *TestCycles {
	t.Helper()
	tc := &TestCycles{synth: synth, up: make(chan *TestCycle, 8)}
	origServe, origLLM := serveCycle, newLLM
	t.Cleanup(func() { serveCycle, newLLM = origServe, origLLM })
	newLLM = func(string, string) (llm.Provider, error) { return provider, nil }
	serveCycle = tc.serve
	return tc
}

func (tc *TestCycles) serve(ctx context.Context, cfg Config, _, _ snowflake.ID, log *slog.Logger, connected func(), _ *sessionOnce) error {
	return serveJoined(cfg.Bus, log, cfg, tc.synth, &fakeCyclePump{}, nil, func(conv *orchestrator.Conversation, roster *Roster) error {
		// A Planning Call's opening, wired where [servePipeline] wires it: before
		// the Conversation registers, and stopped after it unregistered.
		if run := cfg.planning; run != nil {
			defer run.startOpening(ctx, cfg.Bus, log, cfg.butlerTarget(),
				openingProbe{occupied: tc.occupied.Load, mediaReady: tc.mediaReady.Load})()
		}
		defer conv.Register(ctx)()
		connected()

		cycle := &TestCycle{bus: cfg.Bus, roster: roster, drop: make(chan struct{}),
			invoked: map[string]int{}, delivered: map[string]int{}}
		defer voiceevent.On(cfg.Bus, func(e voiceevent.TTSInvoked) {
			cycle.mu.Lock()
			cycle.invoked[e.TurnID]++
			cycle.mu.Unlock()
		})()
		tc.up <- cycle
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-cycle.drop:
			return errors.New("wirenpc test: voice connection dropped")
		}
	})
}

// Next waits for the next connect cycle to be up.
func (tc *TestCycles) Next(t *testing.T) *TestCycle {
	t.Helper()
	select {
	case c := <-tc.up:
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("no connect cycle came up")
		return nil
	}
}

// Drop ends the cycle as a lost Discord connection would; Run reconnects.
func (c *TestCycle) Drop() { c.once.Do(func() { close(c.drop) }) }

// Delivered marks the next sentence of turnID heard, as the playback pump's
// first audio would: it waits until that sentence was announced on the bus
// (TTSInvoked), then publishes its FirstAudio. The harness synthesizer is raw
// (no wire tee), so nothing else publishes FirstAudio.
func (c *TestCycle) Delivered(t *testing.T, turnID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		ready := c.invoked[turnID] > c.delivered[turnID]
		if ready {
			c.delivered[turnID]++
		}
		c.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("turn %q never announced a sentence to deliver", turnID)
		}
		time.Sleep(2 * time.Millisecond)
	}
	c.bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: turnID})
}

// Hear publishes a finished utterance of speakerID, as the STT stage would.
func (c *TestCycle) Hear(speakerID, turnID, text string) {
	now := time.Now()
	c.bus.Publish(voiceevent.STTFinal{At: now, SpeechEndAt: now, SpeakerID: speakerID, TurnID: turnID, Text: text})
}

// Routes reports whom Address Detection would route text from speakerID to in
// this cycle's roster: the target's id and role, or "" when nobody.
func (c *TestCycle) Routes(speakerID, text string) (agentID, role string) {
	routed := c.roster.matcher.TargetMatchFrom(speakerID, text)
	if len(routed) == 0 {
		return "", ""
	}
	return routed[0].Target.AgentID, routed[0].Target.AgentRole
}

// RunWithNPCsForTest is [Run] over a roster of plain Character NPCs with the
// given names — what RunFromDB would have loaded.
func RunWithNPCsForTest(ctx context.Context, cfg Config, names ...string) error {
	for _, name := range names {
		cfg.npcs = append(cfg.npcs, specFor("npc-"+name, name, ""))
	}
	return Run(ctx, cfg)
}

// RunPlanningForTest is a Planning Call's loop below the database — what
// [RunPlanningFromDB] runs once it loaded the Campaign: a Butler named
// butlerName, with a voice of its own when voiced, in a Campaign whose language
// is language, with the named Character NPCs and player characters around it.
func RunPlanningForTest(ctx context.Context, cfg Config, call PlanningCall, butlerName string, voiced bool, language string, npcNames, playerNames []string) error {
	butler := specFor("butler", butlerName, "")
	butler.role, butler.addressOnly = "butler", true
	if !voiced {
		butler.voice = tts.Voice{}
	}
	roster := planningRoster{butler: butler, language: language}
	for _, name := range npcNames {
		roster.cast = append(roster.cast, npcSpec{agentID: "npc-" + name, name: name})
	}
	for _, name := range playerNames {
		roster.players = append(roster.players, storage.Character{Name: name})
	}
	return runPlanning(ctx, cfg, call, roster)
}

// PlanningBargeConfirmWindow is how long somebody must talk over a playing
// sentence of a Planning Call before the Butler is cut.
const PlanningBargeConfirmWindow = planningBargeConfirmWindow

// FastOpening runs a Planning Call's opening at test pace for the test's
// lifetime: it looks at the room every few milliseconds and speaks once the
// room has been ready for settle.
func FastOpening(t *testing.T, settle time.Duration) {
	t.Helper()
	orig := openingPace
	t.Cleanup(func() { openingPace = orig })
	openingPace = openingTiming{poll: 2 * time.Millisecond, settle: settle}
}
