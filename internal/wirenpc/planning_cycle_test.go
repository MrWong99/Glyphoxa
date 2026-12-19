package wirenpc

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// These tests run a Planning Call's REAL loop — runPlanning over Run, with the
// real Conversation, Address Detection, floor and Agent loop of every cycle —
// with only Discord replaced (ServeCyclesWithoutDiscord). They are in this
// package, not the external one, because they read the call through its engine
// and the loop's own events and need no session Manager.

const (
	callGM     = "900000000000000001"
	callPlayer = "900000000000000002"
)

// callBrain is the planning engine of a test call: it records what it was
// asked and streams a scripted answer.
type callBrain struct {
	// deltas is the answer, in the pieces the engine streams it in.
	deltas []string
	// hold, when set, keeps the engine generating after its last delta until
	// the channel is closed (or the turn is cancelled).
	hold chan struct{}
	// err is returned once the answer was streamed.
	err error

	mu       sync.Mutex
	asked    []string
	batch    int
	finished int
}

func (b *callBrain) Generate(_ context.Context, messages []llm.Message) (string, error) {
	b.mu.Lock()
	b.batch++
	b.mu.Unlock()
	return strings.Join(b.deltas, ""), b.err
}

func (b *callBrain) GenerateStream(ctx context.Context, messages []llm.Message, onText func(string) error) (string, error) {
	var question string
	for _, m := range messages {
		if m.Role == llm.RoleUser {
			question = m.Text
		}
	}
	b.mu.Lock()
	b.asked = append(b.asked, question)
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.finished++
		b.mu.Unlock()
	}()

	var full strings.Builder
	for _, d := range b.deltas {
		if err := onText(d); err != nil {
			return full.String(), err
		}
		full.WriteString(d)
	}
	if b.hold != nil {
		select {
		case <-b.hold:
		case <-ctx.Done():
			return full.String(), ctx.Err()
		}
	}
	return full.String(), b.err
}

// questions returns the newest user message of every exchange so far.
func (b *callBrain) questions() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.asked)
}

func (b *callBrain) counts() (batch, finished int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.batch, b.finished
}

// callSentence is one sentence the call's synthesizer was asked for.
type callSentence struct {
	voice    tts.Voice
	sentence string
}

// callSynth records every sentence it is asked to synthesize.
type callSynth struct {
	// block, when set, keeps every sentence's audio from ending until the
	// channel is closed (or the sentence is cancelled): the turn stays
	// mid-playback, with no first audio unless the test delivers one.
	block chan struct{}

	mu   sync.Mutex
	said []callSentence
}

func (s *callSynth) Synthesize(ctx context.Context, req tts.SynthesizeRequest) (<-chan tts.AudioChunk, error) {
	s.mu.Lock()
	s.said = append(s.said, callSentence{voice: req.Voice, sentence: req.Sentence})
	s.mu.Unlock()
	ch := make(chan tts.AudioChunk)
	if s.block == nil {
		close(ch)
		return ch, nil
	}
	go func() {
		defer close(ch)
		select {
		case <-s.block:
		case <-ctx.Done():
		}
	}()
	return ch, nil
}

func (*callSynth) AudioMarkupPrompt(tts.Voice) string { return "" }

func (s *callSynth) sentences() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.said))
	for i, sp := range s.said {
		out[i] = sp.sentence
	}
	return out
}

func (s *callSynth) all() []callSentence {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.said)
}

// noVoiceLLM is the voice LLM of a test call: there must not be one. A request
// reaching it means the loop built a voice engine beside the call's.
type noVoiceLLM struct{ requests atomic.Int32 }

func (p *noVoiceLLM) Complete(context.Context, llm.Request) (<-chan llm.StreamEvent, error) {
	p.requests.Add(1)
	return nil, errors.New("a Planning Call has no voice LLM")
}

// refuseTurns is a spend gate past its cap.
type refuseTurns struct{}

func (refuseTurns) AllowTurn() bool { return false }

// callSetup is what a test call is started with.
type callSetup struct {
	open      bool   // the call hears everyone; otherwise callGM alone
	voiceless bool   // the Butler has no voice of its own
	language  string // the Campaign Language; "" is English
	// greeting is what the Butler opens with; "" leaves the call without an
	// opening unless greet is set.
	greeting string
	// greet replaces the greeting source altogether.
	greet func(ctx context.Context) string
	brain *callBrain
	// engine replaces brain as the call's engine, for a test that needs an
	// engine callBrain cannot script.
	engine agent.StreamingEngine
	synth  *callSynth
	cfg    func(*Config)
}

// testCall is a running Planning Call.
type testCall struct {
	t      *testing.T
	bus    *voiceevent.Bus
	cycles *TestCycles
	cycle  *TestCycle
	brain  *callBrain
	synth  *callSynth
	llm    *noVoiceLLM

	llmBuilt     atomic.Int32
	greetingAsks atomic.Int32
	greeted      atomic.Int32

	mu     sync.Mutex
	routed []voiceevent.AddressRouted
	speaks []voiceevent.SpeakRequested
	ended  []voiceevent.TurnEnded
}

// startCall runs a Planning Call and waits for its first cycle. The call ends
// with the test, before any seam the test swapped is put back.
func startCall(t *testing.T, s callSetup) *testCall {
	t.Helper()
	c := &testCall{t: t, bus: voiceevent.NewBus(), brain: s.brain, synth: s.synth, llm: &noVoiceLLM{}}
	if c.brain == nil {
		c.brain = &callBrain{deltas: []string{"As you wish."}}
	}
	if c.synth == nil {
		c.synth = &callSynth{}
	}
	if s.language == "" {
		s.language = "en"
	}
	c.cycles = ServeCyclesWithoutDiscord(t, c.llm, c.synth)
	// Over the harness's own swap: count every voice LLM the loop constructs.
	newLLM = func(string, string) (llm.Provider, error) {
		c.llmBuilt.Add(1)
		return c.llm, nil
	}

	voiceevent.On(c.bus, func(e voiceevent.AddressRouted) { c.record(func() { c.routed = append(c.routed, e) }) })
	voiceevent.On(c.bus, func(e voiceevent.SpeakRequested) { c.record(func() { c.speaks = append(c.speaks, e) }) })
	voiceevent.On(c.bus, func(e voiceevent.TurnEnded) { c.record(func() { c.ended = append(c.ended, e) }) })

	call := PlanningCall{Engine: c.brain, OpenToAll: s.open, OnGreeted: func() { c.greeted.Add(1) }}
	if s.engine != nil {
		call.Engine = s.engine
	}
	switch {
	case s.greet != nil:
		call.Greeting = func(ctx context.Context) string {
			c.greetingAsks.Add(1)
			return s.greet(ctx)
		}
	case s.greeting != "":
		call.Greeting = func(context.Context) string {
			c.greetingAsks.Add(1)
			return s.greeting
		}
	}
	cfg := Config{Guild: "1", Channel: "2", Bus: c.bus, GMSpeaker: gmOnly(callGM)}
	if s.open {
		cfg.GMSpeaker = anyone
	}
	if s.cfg != nil {
		s.cfg(&cfg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunPlanningForTest(ctx, cfg, call, "Glyphoxa", !s.voiceless, s.language, []string{"Bart"}, []string{"Artusas"})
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
	c.cycle = c.cycles.Next(t)
	return c
}

func (c *testCall) record(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

func (c *testCall) routes() []voiceevent.AddressRouted {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.routed)
}

func (c *testCall) greetings() []voiceevent.SpeakRequested {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.speaks)
}

// turnEnd returns how turnID ended, or "" while it has not.
func (c *testCall) turnEnd(turnID string) voiceevent.TurnEndReason {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, e := range c.ended {
		if e.TurnID == turnID {
			return e.Reason
		}
	}
	return ""
}

// until waits for cond, failing the test when it never holds.
func (c *testCall) until(what string, cond func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			c.t.Fatalf("never happened: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// openingSettle is the settle time the opening tests run with, and quiet is
// how long they watch for something that must NOT happen: many settle times.
const (
	openingSettle = 30 * time.Millisecond
	quiet         = 12 * openingSettle
)

// TestPlanningCall_WhateverTheGMSaysGoesToTheEngine is the call's reason to
// exist: the GM says something with no name in it and the Butler answers — the
// utterance is routed to the Butler, reaches the call's engine as the exchange's
// question, and the answer is spoken in the Butler's voice. No voice LLM is
// built or asked. Filler opens no turn; a one-word answer does.
func TestPlanningCall_WhateverTheGMSaysGoesToTheEngine(t *testing.T) {
	c := startCall(t, callSetup{brain: &callBrain{deltas: []string{"The cellar was flooded."}}})

	c.cycle.Hear(callGM, "t1", "What happened in the cellar last time?")
	routed := c.routes()
	if len(routed) != 1 {
		t.Fatalf("an unnamed utterance of the GM was routed %d times, want once", len(routed))
	}
	if routed[0].Target.Name != "Glyphoxa" || routed[0].Target.AgentRole != voiceevent.AgentRoleButler {
		t.Errorf("routed to %+v, want the Butler", routed[0].Target)
	}
	c.until("the answer's turn to end", func() bool { return c.turnEnd("t1") != "" })
	if got := c.brain.questions(); len(got) != 1 || got[0] != "What happened in the cellar last time?" {
		t.Errorf("the engine was asked %q, want the GM's utterance once", got)
	}
	said := c.synth.all()
	if len(said) != 1 || said[0].sentence != "The cellar was flooded." {
		t.Fatalf("spoken = %+v, want the engine's answer", said)
	}
	if said[0].voice.VoiceID != "butler" {
		t.Errorf("the answer was spoken with voice %q, want the Butler's own", said[0].voice.VoiceID)
	}

	// Filler is not a question.
	c.cycle.Hear(callGM, "t2", "mhm")
	if got := len(c.routes()); got != 1 {
		t.Fatalf("\"mhm\" opened a turn (%d routes)", got)
	}
	// A one-word answer is.
	c.cycle.Hear(callGM, "t3", "ja")
	if got := len(c.routes()); got != 2 {
		t.Fatalf("\"ja\" opened no turn (%d routes, want 2)", got)
	}
	c.until("the second answer's turn to end", func() bool { return c.turnEnd("t3") != "" })

	if n := c.llmBuilt.Load(); n != 0 {
		t.Errorf("the loop built a voice LLM %d times; a Planning Call has none", n)
	}
	if n := c.llm.requests.Load(); n != 0 {
		t.Errorf("%d requests reached a voice LLM", n)
	}
	if batch, _ := c.brain.counts(); batch != 0 {
		t.Errorf("the engine was asked for %d whole answers; the call must stream", batch)
	}
}

// TestPlanningCall_GMOnlyHearsTheGMAlone: in a call that was not opened, what
// a player says in the channel opens no turn. Neither does an utterance nobody
// is attributed to.
func TestPlanningCall_GMOnlyHearsTheGMAlone(t *testing.T) {
	c := startCall(t, callSetup{})

	c.cycle.Hear(callPlayer, "t1", "Glyphoxa, what is the plan for the next session?")
	c.cycle.Hear("", "t2", "Glyphoxa, what is the plan for the next session?")
	if got := c.routes(); len(got) != 0 {
		t.Fatalf("somebody who is not the GM was routed to the Butler: %+v", got)
	}
	if id, _ := c.cycle.Routes(callPlayer, "Glyphoxa, are you there?"); id != "" {
		t.Errorf("the matcher routes a player to %q, want nobody", id)
	}

	c.cycle.Hear(callGM, "t3", "And what do you think?")
	if got := c.routes(); len(got) != 1 || got[0].TurnID != "t3" {
		t.Fatalf("routes = %+v, want the GM's utterance alone", got)
	}
	c.until("the GM's turn to end", func() bool { return c.turnEnd("t3") != "" })
	if got := c.brain.questions(); len(got) != 1 {
		t.Errorf("the engine was asked %d times, want once (the GM)", len(got))
	}
}

// TestPlanningCall_OpenToAllHearsAnyoneWithAnID: an opened call routes whoever
// speaks — but still not an utterance with no speaker.
func TestPlanningCall_OpenToAllHearsAnyoneWithAnID(t *testing.T) {
	c := startCall(t, callSetup{open: true})

	c.cycle.Hear("", "t1", "Is anybody listening?")
	if got := c.routes(); len(got) != 0 {
		t.Fatalf("an utterance with no speaker was routed: %+v", got)
	}
	c.cycle.Hear(callPlayer, "t2", "Is anybody listening?")
	if got := c.routes(); len(got) != 1 || got[0].TurnID != "t2" {
		t.Fatalf("routes = %+v, want the player's utterance", got)
	}
	c.until("the player's turn to end", func() bool { return c.turnEnd("t2") != "" })
}

// TestPlanningCall_VoicelessButlerAnswersSentenceBySentence: a Butler nobody
// gave a voice still answers — with the default voice in the Campaign Language —
// and its first sentence is spoken while the engine is still generating the
// rest. A reply that waited for the whole answer would leave the GM in silence
// for as long as a tool-using exchange takes.
func TestPlanningCall_VoicelessButlerAnswersSentenceBySentence(t *testing.T) {
	brain := &callBrain{deltas: []string{"Der Keller ", "war überflutet. ", "Bart hat es ", "gemeldet."}, hold: make(chan struct{})}
	c := startCall(t, callSetup{voiceless: true, language: "de", brain: brain})

	c.cycle.Hear(callGM, "t1", "Was ist im Keller passiert?")
	c.until("the first sentence to be spoken", func() bool {
		return slices.Contains(c.synth.sentences(), "Der Keller war überflutet.")
	})
	if _, finished := brain.counts(); finished != 0 {
		t.Fatal("the first sentence was only spoken after the engine had finished: the reply is not streamed")
	}
	close(brain.hold)
	c.until("the turn to end", func() bool { return c.turnEnd("t1") != "" })

	said := c.synth.all()
	if got := c.synth.sentences(); !slices.Equal(got, []string{"Der Keller war überflutet.", "Bart hat es gemeldet."}) {
		t.Fatalf("spoken = %q, want the answer as two sentences", got)
	}
	for _, sp := range said {
		if sp.voice.VoiceID != elevenGeorgeVoiceID || sp.voice.Language != "de" {
			t.Errorf("%q was spoken with voice %q (%q), want the default voice in German", sp.sentence, sp.voice.VoiceID, sp.voice.Language)
		}
	}
	if batch, _ := brain.counts(); batch != 0 {
		t.Errorf("the engine was asked for %d whole answers; the call must stream", batch)
	}
}

// TestPlanningCall_AFailedExchangeIsSaidOutLoud: when the engine fails before
// anything was spoken the Butler says so, in the Campaign Language, instead of
// leaving the GM waiting on a dead line.
func TestPlanningCall_AFailedExchangeIsSaidOutLoud(t *testing.T) {
	c := startCall(t, callSetup{language: "de", brain: &callBrain{err: errors.New("the model is down")}})

	c.cycle.Hear(callGM, "t1", "Was ist im Keller passiert?")
	c.until("the turn to end", func() bool { return c.turnEnd("t1") != "" })
	if got := c.synth.sentences(); !slices.Equal(got, []string{planningFallbackLine("de")}) {
		t.Errorf("spoken after a failed exchange = %q, want the German fallback line", got)
	}
}

// TestPlanningCall_OpensOnceSomebodyCanHearIt walks the opening through the
// states it must wait in. Nobody the call hears in the channel: silence. Somebody
// there but the encrypted media path not up: silence — playing into it would
// hold the floor until the turn is cancelled. Both: the Butler greets, once, in
// its own voice, after the room held still for the settle time; and the call is
// told it greeted. A reconnect does not make it greet again.
func TestPlanningCall_OpensOnceSomebodyCanHearIt(t *testing.T) {
	FastOpening(t, openingSettle)
	const greeting = "Hello, I am Glyphoxa. What are we preparing?"
	c := startCall(t, callSetup{greeting: greeting})

	c.cycles.SetRoom(false, true)
	time.Sleep(quiet)
	if got := c.greetings(); len(got) != 0 {
		t.Fatalf("the Butler greeted an empty channel: %+v", got)
	}
	c.cycles.SetRoom(true, false)
	time.Sleep(quiet)
	if got := c.greetings(); len(got) != 0 {
		t.Fatalf("the Butler greeted before the media path was ready: %+v", got)
	}
	if n := c.greetingAsks.Load(); n != 0 {
		t.Errorf("the greeting was fetched %d times before the room was ready", n)
	}

	readyAt := time.Now()
	c.cycles.SetRoom(true, true)
	c.until("the greeting", func() bool { return len(c.greetings()) == 1 })
	speak := c.greetings()[0]
	if held := speak.At.Sub(readyAt); held < openingSettle {
		t.Errorf("the greeting came %v after the room became ready, want it held for the settle time %v", held, openingSettle)
	}
	if speak.Text != greeting || speak.TurnID == "" {
		t.Errorf("greeting request = %+v, want the greeting under a turn id", speak)
	}
	if speak.Target.Name != "Glyphoxa" || speak.Target.AgentRole != voiceevent.AgentRoleButler || speak.Target.AgentID != "butler" {
		t.Errorf("the greeting's speaker = %+v, want the Butler", speak.Target)
	}
	c.until("the greeting's turn to end", func() bool { return c.turnEnd(speak.TurnID) != "" })
	if got := c.synth.all(); len(got) != 1 || got[0].sentence != greeting || got[0].voice.VoiceID != "butler" {
		t.Errorf("spoken = %+v, want the greeting in the Butler's voice", got)
	}
	c.until("the call to be told it greeted", func() bool { return c.greeted.Load() == 1 })

	// Discord drops; the next cycle is the same call, and it has greeted.
	c.cycle.Drop()
	c.cycles.Next(t)
	time.Sleep(quiet)
	if got := c.greetings(); len(got) != 1 {
		t.Errorf("the Butler greeted %d times across a reconnect, want once", len(got))
	}
	if n := c.greeted.Load(); n != 1 {
		t.Errorf("the call was told it greeted %d times, want once", n)
	}
	if n := c.greetingAsks.Load(); n != 1 {
		t.Errorf("the greeting was fetched %d times, want once", n)
	}
	if n := len(c.routes()); n != 0 {
		t.Errorf("the greeting woke Address Detection (%d routes); it must bypass it", n)
	}
}

// TestPlanningCall_OpeningWaitsAcrossAReconnect: a call whose GM has not
// arrived when Discord drops still greets them on the cycle they arrive in.
func TestPlanningCall_OpeningWaitsAcrossAReconnect(t *testing.T) {
	FastOpening(t, openingSettle)
	c := startCall(t, callSetup{greeting: "Hello."})

	c.cycle.Drop()
	c.cycles.Next(t)
	if got := c.greetings(); len(got) != 0 {
		t.Fatalf("greeted an empty channel: %+v", got)
	}
	c.cycles.SetRoom(true, true)
	c.until("the greeting on the second cycle", func() bool { return len(c.greetings()) == 1 })
}

// TestPlanningCall_NoOpeningOnceTheGMHasSpoken: the GM was faster than the
// greeting. Greeting now would cut the Butler's answer off, so the call never
// opens — and is not told it did.
func TestPlanningCall_NoOpeningOnceTheGMHasSpoken(t *testing.T) {
	FastOpening(t, openingSettle)
	c := startCall(t, callSetup{greeting: "Hello."})

	c.cycle.Hear(callGM, "t1", "Let us start with the harbour.")
	c.until("the answer's turn to end", func() bool { return c.turnEnd("t1") != "" })
	c.cycles.SetRoom(true, true)
	time.Sleep(quiet)

	if got := c.greetings(); len(got) != 0 {
		t.Errorf("the Butler greeted after the conversation had started: %+v", got)
	}
	if n := c.greetingAsks.Load(); n != 0 {
		t.Errorf("the greeting was fetched %d times for a call that never opens", n)
	}
	if n := c.greeted.Load(); n != 0 {
		t.Errorf("the call was told it greeted %d times", n)
	}
}

// TestPlanningCall_SomebodyUnheardDoesNotCancelTheOpening: only an utterance
// that was ROUTED ends the opening. A player talking in a GM-only call is not
// heard, and the GM is still greeted.
func TestPlanningCall_SomebodyUnheardDoesNotCancelTheOpening(t *testing.T) {
	FastOpening(t, openingSettle)
	c := startCall(t, callSetup{greeting: "Hello."})

	c.cycle.Hear(callPlayer, "t1", "Is the bot on?")
	c.cycles.SetRoom(true, true)
	c.until("the greeting", func() bool { return len(c.greetings()) == 1 })
}

// TestPlanningCall_NeverGreetsOverSomebody: while a speech segment is open the
// opening waits — the Butler does not talk over the first words somebody says —
// and takes the wait up again once they have finished.
func TestPlanningCall_NeverGreetsOverSomebody(t *testing.T) {
	FastOpening(t, openingSettle)
	c := startCall(t, callSetup{greeting: "Hello."})

	c.bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: callGM})
	c.cycles.SetRoom(true, true)
	time.Sleep(quiet)
	if got := c.greetings(); len(got) != 0 {
		t.Fatalf("the Butler greeted while the GM was speaking: %+v", got)
	}

	doneAt := time.Now()
	c.bus.Publish(voiceevent.VADSpeechEnd{At: doneAt, SpeakerID: callGM})
	c.until("the greeting once the GM stopped", func() bool { return len(c.greetings()) == 1 })
	if held := c.greetings()[0].At.Sub(doneAt); held < openingSettle {
		t.Errorf("the greeting came %v after the speech ended, want the settle time %v to pass first", held, openingSettle)
	}
}

// TestPlanningCall_AShortWordBetweenTwoLooksHoldsTheGreeting: a short "hallo?"
// can open and close between two looks at the room. Its transcript is still on
// its way, so the greeting must wait the settle time from the END of that
// segment, not from when the room became ready; otherwise the Butler starts
// its greeting and is cut a syllable in by the answer to the "hallo?".
func TestPlanningCall_AShortWordBetweenTwoLooksHoldsTheGreeting(t *testing.T) {
	const settle = 200 * time.Millisecond
	FastOpening(t, settle)
	c := startCall(t, callSetup{greeting: "Hello."})

	c.cycles.SetRoom(true, true)
	time.Sleep(settle * 6 / 10) // the room has been ready for most of the settle time
	// A whole segment, start to end, inside one poll interval.
	c.bus.Publish(voiceevent.VADSpeechStart{At: time.Now(), SpeakerID: callGM})
	doneAt := time.Now()
	c.bus.Publish(voiceevent.VADSpeechEnd{At: doneAt, SpeakerID: callGM})

	c.until("the greeting", func() bool { return len(c.greetings()) == 1 })
	if held := c.greetings()[0].At.Sub(doneAt); held < settle {
		t.Errorf("the greeting came %v after a short utterance ended, want the settle time %v to pass first", held, settle)
	}
}

// TestPlanningCall_LooksAgainRightBeforeGreeting: fetching the greeting takes
// time. If the room emptied meanwhile the greeting is not spoken into it; the
// call greets when somebody is back.
func TestPlanningCall_LooksAgainRightBeforeGreeting(t *testing.T) {
	FastOpening(t, openingSettle)
	fetch := make(chan struct{})
	c := startCall(t, callSetup{greet: func(ctx context.Context) string {
		select {
		case <-fetch:
		case <-ctx.Done():
		}
		return "Hello."
	}})

	c.cycles.SetRoom(true, true)
	c.until("the greeting to be fetched", func() bool { return c.greetingAsks.Load() == 1 })
	c.cycles.SetRoom(false, true) // the GM left while it was being fetched
	fetch <- struct{}{}
	time.Sleep(quiet)
	if got := c.greetings(); len(got) != 0 {
		t.Fatalf("the Butler greeted a channel that had emptied: %+v", got)
	}

	c.cycles.SetRoom(true, true)
	c.until("the greeting to be fetched again", func() bool { return c.greetingAsks.Load() == 2 })
	fetch <- struct{}{}
	c.until("the greeting", func() bool { return len(c.greetings()) == 1 })
}

// TestPlanningCall_AnEmptyGreetingIsNoOpening: a call whose greeting source
// has nothing to say opens with nothing, and is not asked again.
func TestPlanningCall_AnEmptyGreetingIsNoOpening(t *testing.T) {
	FastOpening(t, openingSettle)
	c := startCall(t, callSetup{greet: func(context.Context) string { return "  " }})

	c.cycles.SetRoom(true, true)
	c.until("the greeting to be fetched", func() bool { return c.greetingAsks.Load() == 1 })
	time.Sleep(quiet)
	if got := c.greetings(); len(got) != 0 {
		t.Errorf("an empty greeting was published: %+v", got)
	}
	if n := c.greetingAsks.Load(); n != 1 {
		t.Errorf("the greeting was fetched %d times, want once", n)
	}
	if n := c.greeted.Load(); n != 0 {
		t.Errorf("the call was told it greeted %d times with nothing said", n)
	}
}

// TestPlanningCall_GreetedMeansHeard: the call is told it greeted when the
// greeting's first audio went out — not when it was requested, and not when the
// synthesizer was asked for it.
func TestPlanningCall_GreetedMeansHeard(t *testing.T) {
	FastOpening(t, openingSettle)
	synth := &callSynth{block: make(chan struct{})}
	c := startCall(t, callSetup{greeting: "Hello.", synth: synth})

	c.cycles.SetRoom(true, true)
	c.until("the greeting to be synthesized", func() bool { return slices.Contains(synth.sentences(), "Hello.") })
	time.Sleep(quiet)
	if n := c.greeted.Load(); n != 0 {
		t.Fatalf("the call was told it greeted before any audio went out (%d)", n)
	}

	turn := c.greetings()[0].TurnID
	c.cycle.Delivered(t, turn)
	c.until("the call to be told it greeted", func() bool { return c.greeted.Load() == 1 })

	// The turn running to its end afterwards is not a second greeting.
	close(synth.block)
	c.until("the greeting's turn to end", func() bool { return c.turnEnd(turn) != "" })
	if n := c.greeted.Load(); n != 1 {
		t.Errorf("the call was told it greeted %d times, want once", n)
	}
}

// TestPlanningCall_AGreetingNobodyHeardIsNotReported: the GM starts talking
// after the greeting was requested but before its first audio. The greeting is
// cut for their turn, nobody heard it, and the call is not told otherwise — nor
// does it try again.
func TestPlanningCall_AGreetingNobodyHeardIsNotReported(t *testing.T) {
	FastOpening(t, openingSettle)
	synth := &callSynth{block: make(chan struct{})}
	c := startCall(t, callSetup{greeting: "Hello.", synth: synth})

	c.cycles.SetRoom(true, true)
	c.until("the greeting to be synthesized", func() bool { return slices.Contains(synth.sentences(), "Hello.") })
	turn := c.greetings()[0].TurnID

	c.cycle.Hear(callGM, "t1", "Wait, one thing first.")
	c.until("the greeting's turn to be cut", func() bool { return c.turnEnd(turn) != "" })
	if got := c.turnEnd(turn); got == voiceevent.TurnEndCompleted {
		t.Fatalf("the greeting's turn ended %q although the GM's turn took the floor before any audio", got)
	}
	close(synth.block)
	c.until("the GM's turn to end", func() bool { return c.turnEnd("t1") != "" })
	time.Sleep(quiet)

	if n := c.greeted.Load(); n != 0 {
		t.Errorf("the call was told it greeted %d times although the greeting was cut before any audio", n)
	}
	if got := c.greetings(); len(got) != 1 {
		t.Errorf("the Butler greeted %d times, want the one attempt", len(got))
	}
}

// TestPlanningCall_AGreetingTheSpendGateRefusesIsNotReported: a Tenant past its
// cap gets no greeting — the request is refused where every turn is — and the
// call is not told it greeted.
func TestPlanningCall_AGreetingTheSpendGateRefusesIsNotReported(t *testing.T) {
	FastOpening(t, openingSettle)
	c := startCall(t, callSetup{greeting: "Hello.", cfg: func(cfg *Config) { cfg.Gate = refuseTurns{} }})

	c.cycles.SetRoom(true, true)
	c.until("the greeting request", func() bool { return len(c.greetings()) == 1 })
	turn := c.greetings()[0].TurnID
	c.until("the refusal", func() bool { return c.turnEnd(turn) != "" })
	if got := c.turnEnd(turn); got != voiceevent.TurnEndSpendCap {
		t.Errorf("the greeting's turn ended %q, want %q", got, voiceevent.TurnEndSpendCap)
	}
	if got := c.synth.sentences(); len(got) != 0 {
		t.Errorf("spoken past the spend cap: %q", got)
	}
	if n := c.greeted.Load(); n != 0 {
		t.Errorf("the call was told it greeted %d times although nothing was spoken", n)
	}
}

// TestPlanningCall_WithoutAGreetingThereIsNoOpening: a call that was given no
// greeting source just listens.
func TestPlanningCall_WithoutAGreetingThereIsNoOpening(t *testing.T) {
	FastOpening(t, openingSettle)
	c := startCall(t, callSetup{})

	c.cycles.SetRoom(true, true)
	time.Sleep(quiet)
	if got := c.greetings(); len(got) != 0 {
		t.Errorf("a call with no greeting published one: %+v", got)
	}
}
