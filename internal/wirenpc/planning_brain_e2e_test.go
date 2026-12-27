package wirenpc_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/planvoice"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// This file runs a Planning Call end to end below Discord: the call's REAL
// loop (wirenpc.RunPlanningForTest: Conversation, Address Detection, floor,
// barge gate, Agent loop), answered by the REAL call brain (planvoice.Brain)
// over the REAL planning chat engine (planchat.Engine). Only Discord, the
// model, the synthesizer and the database are replaced.
//
// It is in the external test package because the brain cannot be imported by
// the in-package rig (planning_cycle_test.go): planvoice imports planchat,
// which reaches this package through knowledge and session. That rig therefore
// runs the loop over a scripted engine, and planvoice tests the brain without
// a loop. What neither can show is here: what the loop's supersede and its
// barge gate do to an exchange the brain is running, and what the speaker the
// loop names does to the model's tool belt.
//
// The brain's delays are its production ones (600 ms to settle, 2.5 s to the
// thinking cue): they are not injectable from outside its package, so these
// tests wait for them.

const (
	planGM     = "900000000000000001"
	planPlayer = "900000000000000002"

	planCue    = "One moment."
	planAnswer = "The cellar was flooded."

	// scenesWithheldLine is how the voice prompt tells the model that an
	// exchange has no Scene tools.
	scenesWithheldLine = "are not available for this request"
)

// planThread is an in-memory planchat.Store with one Campaign's Butler, its
// chat grants and one planning thread. It is also the Usage Ledger.
type planThread struct {
	butler storage.Agent
	grants []storage.ToolGrant

	mu       sync.Mutex
	thread   storage.PlanningThread
	messages []storage.PlanningMessage
	// journal is every write to the thread in order: "mark" for the open-call
	// mark, "<role>: <content>" for a stored row.
	journal []string
}

func newPlanThread(grantedTools ...string) *planThread {
	campaignID := uuid.New()
	st := &planThread{
		butler: storage.Agent{ID: uuid.New(), CampaignID: campaignID, Role: storage.AgentRoleButler, Name: "Glyphoxa"},
		thread: storage.PlanningThread{ID: uuid.New(), CampaignID: campaignID},
	}
	for _, name := range grantedTools {
		st.grants = append(st.grants, storage.ToolGrant{AgentID: st.butler.ID, ToolName: name, Surface: storage.GrantSurfaceChat})
	}
	return st
}

func (s *planThread) GetButler(context.Context, uuid.UUID) (storage.Agent, error) {
	return s.butler, nil
}
func (s *planThread) ListToolGrantsFor(context.Context, uuid.UUID, storage.GrantSurface) ([]storage.ToolGrant, error) {
	return s.grants, nil
}
func (s *planThread) GetProviderConfig(context.Context, uuid.UUID) (storage.ProviderConfig, error) {
	return storage.ProviderConfig{}, storage.ErrNotFound
}
func (s *planThread) ListProviderConfigs(context.Context, uuid.UUID) ([]storage.ProviderConfig, error) {
	return nil, nil
}
func (s *planThread) GetPlanningThread(context.Context, uuid.UUID, uuid.UUID) (storage.PlanningThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.thread, nil
}
func (s *planThread) ListPlanningMessages(context.Context, uuid.UUID, uuid.UUID) ([]storage.PlanningMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages), nil
}
func (s *planThread) AppendPlanningMessage(ctx context.Context, _, _ uuid.UUID, role, content string) (storage.PlanningMessage, error) {
	if err := ctx.Err(); err != nil {
		return storage.PlanningMessage{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := storage.PlanningMessage{ID: uuid.New(), Seq: int64(len(s.messages) + 1), Role: role, Content: content}
	s.messages = append(s.messages, m)
	s.journal = append(s.journal, role+": "+content)
	return m, nil
}
func (s *planThread) RenamePlanningThread(_ context.Context, _, _ uuid.UUID, title string) (storage.PlanningThread, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.thread.Title = title
	return s.thread, nil
}
func (s *planThread) MarkPlanningThreadOpenCall(context.Context, uuid.UUID, uuid.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.thread.OpenCallSpeech = true
	s.journal = append(s.journal, "mark")
	return nil
}
func (s *planThread) ListNodeAppearances(context.Context, uuid.UUID, uuid.UUID, int) ([]storage.AppearanceHit, error) {
	return nil, nil
}
func (s *planThread) ListAgents(context.Context, uuid.UUID) ([]storage.Agent, error) {
	return nil, nil
}
func (s *planThread) ListScenes(context.Context, uuid.UUID) ([]storage.Scene, error) {
	return nil, nil
}
func (s *planThread) SceneByName(context.Context, uuid.UUID, string) (storage.Scene, error) {
	return storage.Scene{}, storage.ErrNotFound
}
func (s *planThread) CreateScene(context.Context, uuid.UUID, storage.SceneInput) (storage.Scene, error) {
	return storage.Scene{}, nil
}
func (s *planThread) UpdateScene(context.Context, uuid.UUID, uuid.UUID, storage.SceneInput) (storage.Scene, error) {
	return storage.Scene{}, nil
}
func (s *planThread) AddUsage(context.Context, []storage.UsageRow) error { return nil }

// writes is every write to the thread so far, in order.
func (s *planThread) writes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.journal)
}

// planNoSearch, planNoWrites and planNoRecap fill the engine's tool seams; the
// model of these tests calls no tool.
type planNoSearch struct{}

func (planNoSearch) SearchNodes(context.Context, uuid.UUID, search.Access, string, int) ([]storage.KGNode, error) {
	return nil, nil
}
func (planNoSearch) SearchTranscripts(context.Context, uuid.UUID, search.Access, string, int) (search.TranscriptResults, error) {
	return search.TranscriptResults{}, nil
}

type planNoWrites struct{}

func (planNoWrites) OwnNode(context.Context, string) (tool.KGNodeRef, bool, error) {
	return tool.KGNodeRef{}, false, nil
}
func (planNoWrites) CreateProposal(context.Context, string, tool.ProposedWrite) error { return nil }
func (planNoWrites) ExistingKnowledge(context.Context, string, tool.ProposedWrite) (tool.KnownForTarget, error) {
	return tool.KnownForTarget{}, nil
}

type planNoRecap struct{}

func (planNoRecap) RecapLastSessions(context.Context, int) (string, error) { return "", nil }

// planModel is the planning model of a test call. It thinks about every
// request until the test lets it answer ([planModel.answer]) or the request is
// cancelled, and records what it was sent.
type planModel struct {
	release chan struct{}

	mu   sync.Mutex
	reqs []llm.Request
	cut  int
}

func (m *planModel) Complete(ctx context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	m.mu.Lock()
	m.reqs = append(m.reqs, req)
	m.mu.Unlock()
	select {
	case <-m.release:
	case <-ctx.Done():
		m.mu.Lock()
		m.cut++
		m.mu.Unlock()
		return nil, ctx.Err()
	}
	ch := make(chan llm.StreamEvent, 3)
	ch <- llm.StreamEvent{Type: llm.EventText, Text: planAnswer}
	ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}
	ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "end_turn"}
	close(ch)
	return ch, nil
}

// answer lets the request the model is thinking about be answered.
func (m *planModel) answer(t *testing.T) {
	t.Helper()
	select {
	case m.release <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("no request was waiting for the model's answer")
	}
}

// asked is how many requests reached the model; cuts is how many of them were
// cancelled while it was thinking.
func (m *planModel) asked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.reqs)
}

func (m *planModel) cuts() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cut
}

// request returns the n-th request (from 0) as the test reads it: the system
// prompt, the user messages oldest first, and the names of the declared tools.
func (m *planModel) request(t *testing.T, n int) (prompt string, users, tools []string) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.reqs) <= n {
		t.Fatalf("the model was asked %d time(s), want request %d", len(m.reqs), n)
	}
	for _, msg := range m.reqs[n].Messages {
		switch msg.Role {
		case llm.RoleSystem:
			prompt += msg.Text
		case llm.RoleUser:
			users = append(users, msg.Text)
		}
	}
	for _, d := range m.reqs[n].Tools {
		tools = append(tools, d.Name)
	}
	slices.Sort(tools)
	return prompt, users, tools
}

// brainCall is a running Planning Call over the real brain and engine.
type brainCall struct {
	t      *testing.T
	bus    *voiceevent.Bus
	cycle  *wirenpc.TestCycle
	brain  *planvoice.Brain
	thread *planThread
	model  *planModel
	voice  *voiceLog

	mu     sync.Mutex
	ended  []voiceevent.TurnEnded
	barges int
}

// startBrainCall runs a Planning Call on a fresh thread and waits for its
// first cycle. open makes it a call that hears everyone; otherwise it hears
// planGM alone. Either way planGM is the Tenant's Game Master. grantedTools are
// the Butler's chat grants.
func startBrainCall(t *testing.T, open bool, grantedTools ...string) *brainCall {
	t.Helper()
	quietLog := slog.New(slog.DiscardHandler)
	isGM := func(id string) bool { return id == planGM }

	c := &brainCall{
		t:      t,
		bus:    voiceevent.NewBus(),
		thread: newPlanThread(grantedTools...),
		model:  &planModel{release: make(chan struct{})},
		voice:  &voiceLog{},
	}
	engine := planchat.NewEngine(c.thread, nil, planNoSearch{}, planNoWrites{}, planNoRecap{},
		billing.NewOffSession(c.thread, nil, quietLog), nil, quietLog,
		planchat.WithProviderFactory(func(string, string) (llm.Provider, error) { return c.model, nil }))
	c.brain = planvoice.New(planvoice.Config{
		Engine:    engine,
		TenantID:  uuid.New(),
		Campaign:  storage.Campaign{ID: c.thread.butler.CampaignID, Language: "en"},
		ThreadID:  c.thread.thread.ID,
		OpenToAll: open,
		IsGM:      isGM,
		Log:       quietLog,
	})

	// A Planning Call builds no voice LLM. The harness needs one all the same;
	// this one's line would turn up among the sentences every test compares.
	cycles := wirenpc.ServeCyclesWithoutDiscord(t, &oneLineLLM{line: "A voice LLM answered a Planning Call."}, c.voice)
	voiceevent.On(c.bus, func(e voiceevent.TurnEnded) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.ended = append(c.ended, e)
	})
	voiceevent.On(c.bus, func(voiceevent.BargeDetected) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.barges++
	})

	cfg := wirenpc.Config{Guild: "1", Channel: "2", Bus: c.bus, GMSpeaker: isGM}
	if open {
		cfg.GMSpeaker = func(string) bool { return true }
	}
	call := wirenpc.PlanningCall{Engine: c.brain, OpenToAll: open, OnGreeted: c.brain.MarkGreeted}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- wirenpc.RunPlanningForTest(ctx, cfg, call, "Glyphoxa", true, "en", nil, nil)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the call's loop ended with %v, want a clean stop", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the call's loop did not stop")
		}
	})
	c.cycle = cycles.Next(t)
	return c
}

// turnEnd returns how turnID ended, or "" while it has not.
func (c *brainCall) turnEnd(turnID string) voiceevent.TurnEndReason {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.ended {
		if e.TurnID == turnID {
			return e.Reason
		}
	}
	return ""
}

// ends waits for turnID to end and checks how.
func (c *brainCall) ends(turnID string, want voiceevent.TurnEndReason) {
	c.t.Helper()
	eventually(c.t, "turn "+turnID+" to end", func() bool { return c.turnEnd(turnID) != "" })
	if got := c.turnEnd(turnID); got != want {
		c.t.Fatalf("turn %s ended as %q, want %q", turnID, got, want)
	}
}

func (c *brainCall) bargeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.barges
}

// said is every sentence the Butler's voice was asked for, in order.
func (c *brainCall) said() []string { return c.voice.by("butler") }

// says waits until the Butler's voice was asked for sentence.
func (c *brainCall) says(sentence string) {
	c.t.Helper()
	eventually(c.t, "the Butler to say "+sentence, func() bool { return slices.Contains(c.said(), sentence) })
}

// heard waits until the brain has taken in the turn that was just routed: from
// then on a cut leaves its words for the next exchange.
func (c *brainCall) heard() {
	c.t.Helper()
	eventually(c.t, "the brain to hear the utterance", c.brain.Thinking)
}

// modelAsked waits until n requests have reached the model.
func (c *brainCall) modelAsked(n int) {
	c.t.Helper()
	eventually(c.t, "the model to be asked", func() bool { return c.model.asked() >= n })
}

// plays puts one sentence of turnID on the wire and takes it off again, as the
// playback pump reports it: the first frame, then the end of the playback.
func (c *brainCall) plays(turnID string) {
	c.bus.Publish(voiceevent.FirstOpus{At: time.Now(), TurnID: turnID})
	c.bus.Publish(voiceevent.PlaybackEnded{At: time.Now(), TurnID: turnID})
}

// TestPlanningCall_OverTheRealBrain pins what the call's loop and the call's
// brain only do together.
func TestPlanningCall_OverTheRealBrain(t *testing.T) {
	const (
		question = "What happened in the cellar last time?"
		followUp = "And who was down there?"
	)

	// The GM asks in two breaths: the second sentence arrives while the first
	// is still settling. The loop supersedes the first turn, the brain keeps its
	// words, and the model is asked once, for both.
	t.Run("a follow-up before the question was sent is the same question", func(t *testing.T) {
		c := startBrainCall(t, false)

		c.cycle.Hear(planGM, "t1", question)
		c.heard()
		c.cycle.Hear(planGM, "t2", followUp)
		c.ends("t1", voiceevent.TurnEndSuperseded)

		c.modelAsked(1)
		if _, users, _ := c.model.request(t, 0); !slices.Equal(users, []string{question + " " + followUp}) {
			t.Errorf("the model was asked %q, want both sentences as one question", users)
		}
		c.model.answer(t)
		c.says(planAnswer)
		c.ends("t2", voiceevent.TurnEndCompleted)

		if got, want := c.thread.writes(), []string{"user: " + question + " " + followUp, "assistant: " + planAnswer}; !slices.Equal(got, want) {
			t.Errorf("thread writes = %q, want %q", got, want)
		}
		if got := c.said(); !slices.Equal(got, []string{planAnswer}) {
			t.Errorf("spoken = %q, want the one answer", got)
		}
		if asked, cut := c.model.asked(), c.model.cuts(); asked != 1 || cut != 0 {
			t.Errorf("the model was asked %d time(s) and cut %d time(s), want one request that ran to its end", asked, cut)
		}
	})

	// The thinking pause: the question went to the model, the Butler said "One
	// moment." and the model is still silent. A follow-up sentence now supersedes
	// the pending answer: the request is cancelled, nothing is answered twice,
	// and the exchange that does answer carries both utterances, the first from
	// the thread (the engine had stored it) and the second as what was heard.
	t.Run("a follow-up in the thinking pause is answered together with the question", func(t *testing.T) {
		c := startBrainCall(t, false)

		c.cycle.Hear(planGM, "t1", question)
		c.says(planCue)
		c.plays("t1")
		if !c.brain.Thinking() {
			t.Error("the cue ended the thinking: the call's status would read answering while the model is silent")
		}
		if _, users, _ := c.model.request(t, 0); !slices.Equal(users, []string{question}) {
			t.Fatalf("the first request asked %q, want the question", users)
		}

		c.bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: planGM})
		c.bus.Publish(voiceevent.VADVoicingStopped{At: time.Now(), SpeakerID: planGM})
		c.cycle.Hear(planGM, "t2", followUp)
		c.ends("t1", voiceevent.TurnEndSuperseded)

		c.modelAsked(2)
		if cut := c.model.cuts(); cut != 1 {
			t.Errorf("%d request(s) were cancelled, want the pending one", cut)
		}
		if _, users, _ := c.model.request(t, 1); !slices.Equal(users, []string{question, followUp}) {
			t.Errorf("the answering request asked %q, want the question and the follow-up", users)
		}
		c.model.answer(t)
		c.says(planAnswer)
		c.ends("t2", voiceevent.TurnEndCompleted)

		if got, want := c.thread.writes(), []string{"user: " + question, "user: " + followUp, "assistant: " + planAnswer}; !slices.Equal(got, want) {
			t.Errorf("thread writes = %q, want %q", got, want)
		}
		if got := c.said(); !slices.Equal(got, []string{planCue, planAnswer}) {
			t.Errorf("spoken = %q, want the cue and one answer", got)
		}
		if asked := c.model.asked(); asked != 2 {
			t.Errorf("the model was asked %d times, want twice (the cut request and the one that answered)", asked)
		}
		if n := c.bargeCount(); n != 0 {
			t.Errorf("%d barge(s) announced; a follow-up in the silence is a supersede", n)
		}
	})

	// The same pause, and a sound that is no sentence: a cough, longer than the
	// confirm window, after the cue has played. Nothing is on the wire, so the
	// barge gate of a call does not fire; the recognizer makes no words of it,
	// so nothing supersedes. The model's request is left alone and its answer is
	// spoken when it comes.
	t.Run("a noise in the thinking pause leaves the pending answer alone", func(t *testing.T) {
		c := startBrainCall(t, false)

		c.cycle.Hear(planGM, "t1", question)
		c.says(planCue)
		c.plays("t1")

		c.bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: planGM})
		time.Sleep(wirenpc.PlanningBargeConfirmWindow + 200*time.Millisecond)
		c.bus.Publish(voiceevent.VADVoicingStopped{At: time.Now(), SpeakerID: planGM})
		c.cycle.Hear(planGM, "t2", "") // no words

		if reason := c.turnEnd("t1"); reason != "" {
			t.Fatalf("the noise ended the pending answer's turn (%s)", reason)
		}
		if cut := c.model.cuts(); cut != 0 {
			t.Fatalf("the noise cancelled the model's request")
		}
		if !c.brain.Thinking() {
			t.Error("the brain stopped thinking although its exchange is still running")
		}

		c.model.answer(t)
		c.says(planAnswer)
		c.plays("t1")
		c.ends("t1", voiceevent.TurnEndCompleted)

		if got, want := c.thread.writes(), []string{"user: " + question, "assistant: " + planAnswer}; !slices.Equal(got, want) {
			t.Errorf("thread writes = %q, want %q", got, want)
		}
		if got := c.said(); !slices.Equal(got, []string{planCue, planAnswer}) {
			t.Errorf("spoken = %q, want the cue and the answer", got)
		}
		if asked := c.model.asked(); asked != 1 {
			t.Errorf("the model was asked %d times, want once", asked)
		}
		if n := c.bargeCount(); n != 0 {
			t.Errorf("%d barge(s) announced for a sound that interrupted nothing", n)
		}
		eventually(t, "the thinking to end with the answer", func() bool { return !c.brain.Thinking() })
	})

	// A call that is open to everyone. The loop names the speaker of every
	// turn; the brain decides from it, per exchange, whether the model gets the
	// Scene tools, and the engine marks the thread before it stores the first
	// thing heard. A turn that was superseded still counts for the exchange its
	// words end up in.
	t.Run("an open call offers the Scene tools to the Game Master alone and marks the thread", func(t *testing.T) {
		belt := []string{"find_node", "list_scenes", "prepare_scene", "propose_knowledge"}
		wantBelt := []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene", "propose_knowledge"}
		withheld := []string{"find_node", "glyphoxa_help", "propose_knowledge"}
		c := startBrainCall(t, true, belt...)

		answered := func(turnID string, n int, wantTools []string) {
			t.Helper()
			c.modelAsked(n + 1)
			prompt, _, tools := c.model.request(t, n)
			if !slices.Equal(tools, wantTools) {
				t.Errorf("turn %s: tools declared = %v, want %v", turnID, tools, wantTools)
			}
			if got, want := strings.Contains(prompt, scenesWithheldLine), len(wantTools) < len(wantBelt); got != want {
				t.Errorf("turn %s: the prompt says the Scene tools are missing = %v, want %v", turnID, got, want)
			}
			c.model.answer(t)
			c.ends(turnID, voiceevent.TurnEndCompleted)
			eventually(t, "the thinking to end with the answer", func() bool { return !c.brain.Thinking() })
		}

		c.cycle.Hear(planGM, "t1", "Prepare the harbour scene.")
		answered("t1", 0, wantBelt)

		c.cycle.Hear(planPlayer, "t2", "Prepare a scene with a dragon.")
		answered("t2", 1, withheld)

		// The GM starts, a player finishes the sentence: one exchange, and not the
		// GM's alone.
		c.cycle.Hear(planGM, "t3", "Prepare the market scene.")
		c.heard()
		c.cycle.Hear(planPlayer, "t4", "And put a dragon in it.")
		c.ends("t3", voiceevent.TurnEndSuperseded)
		c.modelAsked(3)
		if _, users, _ := c.model.request(t, 2); len(users) == 0 || users[len(users)-1] != "Prepare the market scene. And put a dragon in it." {
			t.Errorf("the merged exchange asked %q, want both speakers' words as one question", users)
		}
		answered("t4", 2, withheld)

		c.cycle.Hear(planGM, "t5", "Prepare the harbour scene.")
		answered("t5", 3, wantBelt)

		writes := c.thread.writes()
		if len(writes) == 0 || writes[0] != "mark" {
			t.Errorf("thread writes = %q, want the open-call mark before anything heard was stored", writes)
		}
		marks := 0
		for _, w := range writes {
			if w == "mark" {
				marks++
			}
		}
		if marks != 1 {
			t.Errorf("the thread was marked %d times, want once: %q", marks, writes)
		}
	})

	// The counterpart: a call that hears the GM alone marks nothing and keeps
	// the whole belt.
	t.Run("a call that hears the GM alone keeps the Scene tools and leaves the thread unmarked", func(t *testing.T) {
		belt := []string{"find_node", "list_scenes", "prepare_scene", "propose_knowledge"}
		wantBelt := []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene", "propose_knowledge"}
		c := startBrainCall(t, false, belt...)

		c.cycle.Hear(planPlayer, "t1", "Prepare a scene with a dragon.") // not heard
		c.cycle.Hear(planGM, "t2", "Prepare the harbour scene.")
		c.modelAsked(1)
		prompt, users, tools := c.model.request(t, 0)
		if !slices.Equal(users, []string{"Prepare the harbour scene."}) {
			t.Errorf("the model was asked %q, want the GM's sentence alone", users)
		}
		if !slices.Equal(tools, wantBelt) {
			t.Errorf("tools declared = %v, want the granted belt %v", tools, wantBelt)
		}
		if strings.Contains(prompt, scenesWithheldLine) {
			t.Error("the prompt of the GM's own call says the Scene tools are missing")
		}
		c.model.answer(t)
		c.ends("t2", voiceevent.TurnEndCompleted)

		if writes := c.thread.writes(); slices.Contains(writes, "mark") {
			t.Errorf("the GM's own call marked its thread: writes = %q", writes)
		}
	})
}
