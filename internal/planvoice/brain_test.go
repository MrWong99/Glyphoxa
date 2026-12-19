package planvoice

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// --- fakes -------------------------------------------------------------------

// exchange is one VoiceExchange the fake engine was asked to run.
type exchange struct {
	ctx      context.Context
	tenantID uuid.UUID
	campaign storage.Campaign
	threadID uuid.UUID
	text     string
	ev       planchat.Events
	opts     planchat.VoiceOptions
	// greeted is what opts.Greeted reported when the exchange started.
	greeted bool
}

// fakeEngine is a planning chat engine that records what it is asked and
// answers as scripted.
type fakeEngine struct {
	mu        sync.Mutex
	exchanges []exchange
	// answer scripts the n-th exchange (from 0). nil answers "Done.".
	answer func(n int, x exchange) (planchat.Result, error)
	// entered receives n as the n-th exchange starts.
	entered chan int

	facts    planchat.GreetingFacts
	factsErr error
	// factsHang makes the facts read block until its ctx ends.
	factsHang bool
	factsCtx  []context.Context
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{entered: make(chan int, 64)}
}

func (f *fakeEngine) VoiceExchange(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev planchat.Events, opts planchat.VoiceOptions) (planchat.Result, error) {
	x := exchange{ctx: ctx, tenantID: tenantID, campaign: campaign, threadID: threadID, text: text, ev: ev, opts: opts,
		greeted: opts.Greeted == nil || opts.Greeted()}
	f.mu.Lock()
	n := len(f.exchanges)
	f.exchanges = append(f.exchanges, x)
	answer := f.answer
	f.mu.Unlock()
	f.entered <- n
	if answer == nil {
		return say(ev, "Done.")
	}
	return answer(n, x)
}

func (f *fakeEngine) VoiceGreetingFacts(ctx context.Context, _ uuid.UUID, _ storage.Campaign) (planchat.GreetingFacts, error) {
	f.mu.Lock()
	f.factsCtx = append(f.factsCtx, ctx)
	facts, err, hang := f.facts, f.factsErr, f.factsHang
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return planchat.GreetingFacts{}, ctx.Err()
	}
	return facts, err
}

// seen is a copy of the exchanges run so far.
func (f *fakeEngine) seen() []exchange {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]exchange(nil), f.exchanges...)
}

// texts is the text of each exchange run so far.
func (f *fakeEngine) texts() []string {
	var out []string
	for _, x := range f.seen() {
		out = append(out, x.text)
	}
	return out
}

// say streams text through ev as the answer and returns the result an engine
// reports for it: the persisted assistant row.
func say(ev planchat.Events, text string) (planchat.Result, error) {
	if err := ev.Text(text); err != nil {
		return planchat.Result{}, fmt.Errorf("%w: %w", planchat.ErrStopped, err)
	}
	return planchat.Result{AssistantMessage: storage.PlanningMessage{ID: uuid.New(), Role: storage.PlanningRoleAssistant, Content: text}}, nil
}

// spoken collects what a turn handed to the voice loop.
type spoken struct {
	mu     sync.Mutex
	deltas []string
}

func (s *spoken) onText(delta string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deltas = append(s.deltas, delta)
	return nil
}

func (s *spoken) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deltas...)
}

// awaitFirst waits until something was handed to the voice loop.
func (s *spoken) awaitFirst(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(s.all()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nothing was spoken")
		}
	}
}

// timers replaces the Brain's clock: every wait is a channel the test fires.
type timers struct {
	mu    sync.Mutex
	armed []armedTimer
	// news is signalled whenever a timer is armed.
	news chan struct{}
}

type armedTimer struct {
	d     time.Duration
	c     chan time.Time
	fired bool
}

func newTimers() *timers { return &timers{news: make(chan struct{}, 256)} }

func (tm *timers) after(d time.Duration) <-chan time.Time {
	c := make(chan time.Time, 1)
	tm.mu.Lock()
	tm.armed = append(tm.armed, armedTimer{d: d, c: c})
	tm.mu.Unlock()
	tm.news <- struct{}{}
	return c
}

// awaitArmed waits until n timers of duration d have been armed.
func (tm *timers) awaitArmed(t *testing.T, d time.Duration, n int) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for tm.count(d) < n {
		select {
		case <-tm.news:
		case <-deadline:
			t.Fatalf("timers of %s armed = %d, want %d", d, tm.count(d), n)
		}
	}
}

// fire fires the n-th timer of duration d (from 1), waiting for it to be
// armed first. A turn that was cut leaves its timer unfired, so a test names
// the one it means.
func (tm *timers) fire(t *testing.T, d time.Duration, n int) {
	t.Helper()
	tm.awaitArmed(t, d, n)
	tm.mu.Lock()
	defer tm.mu.Unlock()
	seen := 0
	for i := range tm.armed {
		if tm.armed[i].d != d {
			continue
		}
		if seen++; seen == n && !tm.armed[i].fired {
			tm.armed[i].fired = true
			tm.armed[i].c <- time.Time{}
		}
	}
}

// count is how many timers of duration d were armed so far.
func (tm *timers) count(d time.Duration) int {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	n := 0
	for _, a := range tm.armed {
		if a.d == d {
			n++
		}
	}
	return n
}

// testConfig is a GM-only call over eng.
func testConfig(eng *fakeEngine) Config {
	return Config{
		Engine:   eng,
		TenantID: uuid.New(),
		Campaign: storage.Campaign{ID: uuid.New(), Language: "en"},
		ThreadID: uuid.New(),
	}
}

// newTestBrain builds a Brain that neither settles nor cues, so a test of
// anything else runs straight through. Tests of the two set the delays back.
func newTestBrain(cfg Config) *Brain {
	b := New(cfg)
	b.settleDelay = 0
	b.thinkingCue = 0
	return b
}

// turn is the conversation the voice loop hands over for one utterance: its
// own system prompt, the utterance as the last user message, and a trailing
// system message.
func turn(text string) []llm.Message {
	return []llm.Message{
		{Role: llm.RoleSystem, Text: "You are the Butler."},
		{Role: llm.RoleUser, Text: text},
		{Role: llm.RoleSystem, Text: "Volatile tail of the voice prompt."},
	}
}

// result is what one GenerateStream call returned.
type result struct {
	full string
	err  error
}

// async runs one turn on its own goroutine.
func async(b *Brain, ctx context.Context, text string, onText func(string) error) <-chan result {
	done := make(chan result, 1)
	go func() {
		full, err := b.GenerateStream(ctx, turn(text), onText)
		done <- result{full, err}
	}()
	return done
}

// await is the outcome of an async turn, or a test failure if it never ends.
func await(t *testing.T, done <-chan result) result {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the turn did not return")
		return result{}
	}
}

// awaitEntered waits for the engine to start an exchange and returns its index.
func awaitEntered(t *testing.T, eng *fakeEngine) int {
	t.Helper()
	select {
	case n := <-eng.entered:
		return n
	case <-time.After(10 * time.Second):
		t.Fatal("no exchange was started")
		return -1
	}
}

// --- turns -------------------------------------------------------------------

// The utterance is the LAST user message of what the voice loop hands over —
// a system message may follow it and earlier turns precede it — trimmed. The
// answer's deltas reach the voice loop and the stored answer is returned.
func TestGenerateStream_ForwardsTheLastUserMessageAndStreamsTheAnswer(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(_ int, x exchange) (planchat.Result, error) {
		if err := x.ev.Text("The night "); err != nil {
			return planchat.Result{}, err
		}
		if err := x.ev.Text("watch."); err != nil {
			return planchat.Result{}, err
		}
		x.ev.Tool("find_node", false)
		return planchat.Result{AssistantMessage: storage.PlanningMessage{Content: "The night watch."}}, nil
	}
	cfg := testConfig(eng)
	b := newTestBrain(cfg)

	var out spoken
	full, err := b.GenerateStream(context.Background(), []llm.Message{
		{Role: llm.RoleSystem, Text: "You are the Butler."},
		{Role: llm.RoleUser, Text: "An earlier question"},
		{Role: llm.RoleAssistant, Text: "An earlier answer"},
		{Role: llm.RoleUser, Text: "  Who guards the docks?\n"},
		{Role: llm.RoleSystem, Text: "Volatile tail of the voice prompt."},
	}, out.onText)
	if err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if full != "The night watch." {
		t.Errorf("returned answer = %q, want the stored answer", full)
	}
	if got := out.all(); !slices.Equal(got, []string{"The night ", "watch."}) {
		t.Errorf("deltas handed to the voice loop = %q", got)
	}
	xs := eng.seen()
	if len(xs) != 1 {
		t.Fatalf("exchanges = %d, want 1", len(xs))
	}
	x := xs[0]
	if x.text != "Who guards the docks?" {
		t.Errorf("exchange text = %q, want the trimmed last user message", x.text)
	}
	if x.tenantID != cfg.TenantID || x.campaign.ID != cfg.Campaign.ID || x.threadID != cfg.ThreadID {
		t.Errorf("exchange addressed to %s/%s/%s, want the call's tenant, campaign and thread", x.tenantID, x.campaign.ID, x.threadID)
	}
}

// Generate is the same turn without a stream.
func TestGenerate_ReturnsTheWholeAnswer(t *testing.T) {
	eng := newFakeEngine()
	b := newTestBrain(testConfig(eng))

	full, err := b.Generate(context.Background(), turn("Who guards the docks?"))
	if err != nil || full != "Done." {
		t.Fatalf("Generate = (%q, %v), want the answer", full, err)
	}
	if got := eng.texts(); !slices.Equal(got, []string{"Who guards the docks?"}) {
		t.Errorf("exchange texts = %q", got)
	}
}

// Nothing heard is nothing to answer: no exchange, no spend, no speech.
func TestGenerateStream_NoUtteranceStartsNoExchange(t *testing.T) {
	eng := newFakeEngine()
	b := newTestBrain(testConfig(eng))

	for name, messages := range map[string][]llm.Message{
		"no user message":        {{Role: llm.RoleSystem, Text: "You are the Butler."}},
		"whitespace-only speech": turn("  \n "),
		"nothing at all":         nil,
	} {
		full, err := b.GenerateStream(context.Background(), messages, func(string) error { return nil })
		if full != "" || err != nil {
			t.Errorf("%s: GenerateStream = (%q, %v), want silence", name, full, err)
		}
	}
	if n := len(eng.seen()); n != 0 {
		t.Errorf("exchanges = %d, want none", n)
	}
}

// An utterance longer than the engine accepts is cut to its cap instead of
// being refused as too long.
func TestGenerateStream_ClipsAnOverlongUtterance(t *testing.T) {
	eng := newFakeEngine()
	b := newTestBrain(testConfig(eng))

	if _, err := b.GenerateStream(context.Background(), turn(strings.Repeat("ä", planchat.MaxMessageRunes+500)), nil); err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if got := utf8.RuneCountInString(eng.texts()[0]); got != planchat.MaxMessageRunes {
		t.Errorf("exchange text = %d runes, want the cap %d", got, planchat.MaxMessageRunes)
	}
}

// Two turns never run their exchanges at once, so the thread's rows stay in
// order; a turn cut while it waits for the running one gives up without
// starting an exchange.
func TestGenerateStream_OneExchangeAtATimeAndAWaiterAbortsOnItsContext(t *testing.T) {
	eng := newFakeEngine()
	release := make(chan struct{})
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == 0 {
			<-release
		}
		return say(x.ev, "Done.")
	}
	b := newTestBrain(testConfig(eng))

	first := async(b, context.Background(), "First question", nil)
	awaitEntered(t, eng)

	// The second turn waits: the first exchange is still running.
	waitCtx, cut := context.WithCancel(context.Background())
	second := async(b, waitCtx, "Second question", nil)
	select {
	case n := <-eng.entered:
		t.Fatalf("exchange %d started while the first was still running", n)
	case <-time.After(50 * time.Millisecond):
	}
	cut()
	if r := await(t, second); !errors.Is(r.err, context.Canceled) || r.full != "" {
		t.Fatalf("cut waiter = (%q, %v), want its context error", r.full, r.err)
	}
	if n := len(eng.seen()); n != 1 {
		t.Fatalf("exchanges = %d, want only the first", n)
	}

	close(release)
	if r := await(t, first); r.err != nil || r.full != "Done." {
		t.Fatalf("first turn = (%q, %v)", r.full, r.err)
	}
}

// What was said in turns that were cut before their exchange started is not
// lost: with A's exchange running, B waits and is superseded by C — the
// exchange that follows A carries B and C, in the order they were heard.
func TestGenerateStream_SupersededWaitersAreMergedIntoTheNextExchange(t *testing.T) {
	eng := newFakeEngine()
	release := make(chan struct{})
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == 0 {
			<-release
		}
		return say(x.ev, "Done.")
	}
	b := newTestBrain(testConfig(eng))

	a := async(b, context.Background(), "What happened last session?", nil)
	awaitEntered(t, eng)

	bCtx, supersedeB := context.WithCancel(context.Background())
	waiterB := async(b, bCtx, "And who was there?", nil)
	// B is superseded by C while it waits for A.
	time.Sleep(20 * time.Millisecond)
	supersedeB()
	if r := await(t, waiterB); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("superseded waiter err = %v, want its context error", r.err)
	}
	c := async(b, context.Background(), "Especially the harbour master.", nil)

	close(release)
	if r := await(t, a); r.err != nil {
		t.Fatalf("turn A: %v", r.err)
	}
	if r := await(t, c); r.err != nil || r.full != "Done." {
		t.Fatalf("turn C = (%q, %v)", r.full, r.err)
	}
	want := []string{"What happened last session?", "And who was there? Especially the harbour master."}
	if got := eng.texts(); !slices.Equal(got, want) {
		t.Errorf("exchange texts = %q, want %q", got, want)
	}
}

// A turn waits a moment before its exchange starts. Superseded within that
// moment, it has sent and stored nothing, and its words open the next
// exchange: a thought spoken in two breaths is asked as one question.
func TestGenerateStream_SettlesBeforeStartingAndMergesACutTurn(t *testing.T) {
	eng := newFakeEngine()
	tm := newTimers()
	b := newTestBrain(testConfig(eng))
	b.settleDelay = settleDelay
	b.after = tm.after

	firstCtx, supersede := context.WithCancel(context.Background())
	first := async(b, firstCtx, "What happened", nil)
	// The first turn is settling; the rest of the sentence supersedes it.
	tm.awaitArmed(t, settleDelay, 1)
	supersede()
	if r := await(t, first); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("superseded turn err = %v, want its context error", r.err)
	}
	if n := len(eng.seen()); n != 0 {
		t.Fatalf("exchanges = %d, want none: the turn was cut while settling", n)
	}

	second := async(b, context.Background(), "in the last session?", nil)
	select {
	case n := <-eng.entered:
		t.Fatalf("exchange %d started before the settle delay was over", n)
	case <-time.After(50 * time.Millisecond):
	}
	tm.fire(t, settleDelay, 2)
	if r := await(t, second); r.err != nil {
		t.Fatalf("second turn: %v", r.err)
	}
	if got := eng.texts(); !slices.Equal(got, []string{"What happened in the last session?"}) {
		t.Errorf("exchange texts = %q, want the two halves as one question", got)
	}
}

// The settle delay is the one the amendment asks for, and it is on by default.
func TestNew_DefaultDelays(t *testing.T) {
	b := New(testConfig(newFakeEngine()))
	if b.settleDelay != 600*time.Millisecond || b.thinkingCue != 2500*time.Millisecond {
		t.Errorf("delays = settle %s, cue %s; want 600ms and 2.5s", b.settleDelay, b.thinkingCue)
	}
	if maxStartsPerMinute != 12 || startWindow != time.Minute {
		t.Errorf("cap = %d per %s, want 12 per minute", maxStartsPerMinute, startWindow)
	}
}

// Once an exchange has started its text is the thread's (the engine stored the
// utterance before it asked the model), so a turn cut mid-exchange is not
// merged into the next one — it would be asked twice.
func TestGenerateStream_ACutExchangeIsNotMergedAgain(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == 0 {
			<-x.ctx.Done()
			return planchat.Result{UserMessage: storage.PlanningMessage{ID: uuid.New()}},
				fmt.Errorf("%w: %w", planchat.ErrStopped, x.ctx.Err())
		}
		return say(x.ev, "Done.")
	}
	b := newTestBrain(testConfig(eng))

	ctx, cut := context.WithCancel(context.Background())
	first := async(b, ctx, "What happened last session?", nil)
	awaitEntered(t, eng)
	cut()
	if r := await(t, first); !errors.Is(r.err, planchat.ErrStopped) {
		t.Fatalf("cut turn err = %v, want the engine's ErrStopped unchanged", r.err)
	}
	if _, err := b.GenerateStream(context.Background(), turn("And who was there?"), nil); err != nil {
		t.Fatalf("next turn: %v", err)
	}
	if got := eng.texts(); !slices.Equal(got, []string{"What happened last session?", "And who was there?"}) {
		t.Errorf("exchange texts = %q, want the second exchange to carry only its own utterance", got)
	}
}

// A turn cut after the hand-over but before the engine stored anything (the
// cancellation interrupted one of its reads) keeps its words: they open the
// next exchange.
func TestGenerateStream_ATurnCutBeforeTheEngineStoredAnythingIsMerged(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == 0 {
			<-x.ctx.Done()
			return planchat.Result{}, fmt.Errorf("planchat: load thread: %w", x.ctx.Err())
		}
		return say(x.ev, "Done.")
	}
	b := newTestBrain(testConfig(eng))

	ctx, cut := context.WithCancel(context.Background())
	first := async(b, ctx, "What happened last session?", nil)
	awaitEntered(t, eng)
	cut()
	if r := await(t, first); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("cut turn err = %v, want the engine's error unchanged", r.err)
	}
	if _, err := b.GenerateStream(context.Background(), turn("And who was there?"), nil); err != nil {
		t.Fatalf("next turn: %v", err)
	}
	if got := eng.texts(); got[1] != "What happened last session? And who was there?" {
		t.Errorf("second exchange text = %q, want the unstored utterance in front", got[1])
	}
}

// What has piled up is cut to what one exchange may carry, newest kept.
func TestGenerateStream_TheMergeBufferIsBoundedNewestKept(t *testing.T) {
	eng := newFakeEngine()
	tm := newTimers()
	b := newTestBrain(testConfig(eng))
	b.settleDelay = settleDelay
	b.after = tm.after

	long := strings.Repeat("x", planchat.MaxMessageRunes-10)
	for i, text := range []string{"the oldest words", long} {
		ctx, cut := context.WithCancel(context.Background())
		done := async(b, ctx, text, nil)
		tm.awaitArmed(t, settleDelay, i+1)
		cut()
		await(t, done)
	}
	last := async(b, context.Background(), "newest", nil)
	tm.fire(t, settleDelay, 3)
	if r := await(t, last); r.err != nil {
		t.Fatalf("last turn: %v", r.err)
	}
	got := eng.texts()[0]
	if got != long+" newest" {
		t.Errorf("exchange text = %d runes ending %q, want the long text and the newest one without the oldest",
			utf8.RuneCountInString(got), got[max(0, len(got)-12):])
	}
}

// --- rate cap ----------------------------------------------------------------

// A call starts at most twelve exchanges in any rolling minute. The turn
// beyond that is refused before the engine is asked (the voice loop speaks its
// fallback line), its words are dropped, and the cap lifts as the minute
// rolls on.
func TestGenerateStream_CapsExchangeStartsPerRollingMinute(t *testing.T) {
	eng := newFakeEngine()
	b := newTestBrain(testConfig(eng))
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }

	for i := range maxStartsPerMinute {
		if _, err := b.GenerateStream(context.Background(), turn(fmt.Sprintf("Question %d", i)), nil); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		now = now.Add(time.Second)
	}
	full, err := b.GenerateStream(context.Background(), turn("One too many"), nil)
	if !errors.Is(err, ErrTooManyExchanges) || full != "" {
		t.Fatalf("turn beyond the cap = (%q, %v), want ErrTooManyExchanges", full, err)
	}
	if n := len(eng.seen()); n != maxStartsPerMinute {
		t.Fatalf("exchanges = %d, want %d: the refused turn must not reach the engine", n, maxStartsPerMinute)
	}

	// At 59 s the first start is still inside the minute.
	now = now.Add(47 * time.Second)
	if _, err := b.GenerateStream(context.Background(), turn("Still too many"), nil); !errors.Is(err, ErrTooManyExchanges) {
		t.Fatalf("turn at 59s err = %v, want ErrTooManyExchanges", err)
	}
	// Once it has left the window there is room for one more.
	now = now.Add(2 * time.Second)
	if _, err := b.GenerateStream(context.Background(), turn("Now it fits"), nil); err != nil {
		t.Fatalf("turn after the window rolled: %v", err)
	}
	if got := eng.texts()[maxStartsPerMinute]; got != "Now it fits" {
		t.Errorf("exchange text after the cap = %q, want only the new utterance (the refused ones are dropped)", got)
	}
}

// --- thinking cue ------------------------------------------------------------

// cueBrain is a Brain whose thinking cue is armed on tm.
func cueBrain(cfg Config, tm *timers) *Brain {
	b := newTestBrain(cfg)
	b.thinkingCue = thinkingCueDelay
	b.after = tm.after
	return b
}

// A model that stays silent gets covered: after the cue delay the Butler says
// it needs a moment — once, to the voice loop only. The engine never sees the
// cue, so it is not part of the stored answer.
func TestGenerateStream_SaysOneMomentWhenTheModelIsSlow(t *testing.T) {
	for _, tc := range []struct{ language, cue string }{
		{"en", "One moment. "},
		{"de-DE", "Einen Moment. "},
	} {
		t.Run(tc.language, func(t *testing.T) {
			eng := newFakeEngine()
			thought := make(chan struct{})
			var stored []string
			eng.answer = func(_ int, x exchange) (planchat.Result, error) {
				<-thought
				stored = append(stored, "The night watch.")
				return say(x.ev, "The night watch.")
			}
			tm := newTimers()
			cfg := testConfig(eng)
			cfg.Campaign.Language = tc.language
			b := cueBrain(cfg, tm)

			var out spoken
			done := async(b, context.Background(), "Who guards the docks?", out.onText)
			awaitEntered(t, eng)
			tm.fire(t, thinkingCueDelay, 1)
			// The cue is out before the model says anything.
			out.awaitFirst(t)
			close(thought)
			r := await(t, done)
			if r.err != nil {
				t.Fatalf("GenerateStream: %v", r.err)
			}
			if got := out.all(); !slices.Equal(got, []string{tc.cue, "The night watch."}) {
				t.Errorf("voice loop heard %q, want the cue and then the answer", got)
			}
			if r.full != "The night watch." || !slices.Equal(stored, []string{"The night watch."}) {
				t.Errorf("stored answer = %q (returned %q), want it without the cue", stored, r.full)
			}
			if n := tm.count(thinkingCueDelay); n != 1 {
				t.Errorf("cue timers armed = %d, want one per exchange", n)
			}
		})
	}
}

// An exchange that fails after the cue went out is not left hanging: the
// voice loop counts the cue as speech and would add nothing, so the Brain says
// that it did not work, and the turn ends as an answered one.
func TestGenerateStream_FailureAfterTheCueIsSpoken(t *testing.T) {
	for _, tc := range []struct{ language, cue, failure string }{
		{"en", "One moment. ", "Sorry, that did not work. Please ask me again."},
		{"de-DE", "Einen Moment. ", "Entschuldige, das hat gerade nicht geklappt. Frag mich bitte noch einmal."},
	} {
		t.Run(tc.language, func(t *testing.T) {
			eng := newFakeEngine()
			fail := make(chan struct{})
			eng.answer = func(int, exchange) (planchat.Result, error) {
				<-fail
				return planchat.Result{}, errors.New("provider: 529 overloaded")
			}
			tm := newTimers()
			cfg := testConfig(eng)
			cfg.Campaign.Language = tc.language
			b := cueBrain(cfg, tm)

			var out spoken
			done := async(b, context.Background(), "Who guards the docks?", out.onText)
			awaitEntered(t, eng)
			tm.fire(t, thinkingCueDelay, 1)
			out.awaitFirst(t)
			close(fail)
			r := await(t, done)
			if r.err != nil {
				t.Fatalf("GenerateStream err = %v, want nil: the failure was spoken", r.err)
			}
			if got := out.all(); !slices.Equal(got, []string{tc.cue, tc.failure}) {
				t.Errorf("voice loop heard %q, want the cue and then the failure line", got)
			}
		})
	}
}

// Without the cue the failure goes back to the voice loop unchanged, which
// speaks its own fallback line; and after part of an answer nothing is added.
func TestGenerateStream_FailureWithoutTheCueIsReturned(t *testing.T) {
	boom := errors.New("provider: 529 overloaded")
	for name, answer := range map[string]func(int, exchange) (planchat.Result, error){
		"nothing said": func(int, exchange) (planchat.Result, error) { return planchat.Result{}, boom },
		"part of an answer": func(_ int, x exchange) (planchat.Result, error) {
			if err := x.ev.Text("The night "); err != nil {
				return planchat.Result{}, err
			}
			return planchat.Result{}, boom
		},
	} {
		t.Run(name, func(t *testing.T) {
			eng := newFakeEngine()
			eng.answer = answer
			b := cueBrain(testConfig(eng), newTimers())

			var out spoken
			_, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), out.onText)
			if !errors.Is(err, boom) {
				t.Fatalf("GenerateStream err = %v, want the exchange's own error", err)
			}
			for _, said := range out.all() {
				if strings.Contains(said, "did not work") {
					t.Errorf("voice loop heard %q, want no failure line from the Brain", out.all())
				}
			}
		})
	}
}

// A model that has started to answer is not interrupted by the cue, however
// long the rest takes.
func TestGenerateStream_NoCueOnceTheAnswerHasStarted(t *testing.T) {
	eng := newFakeEngine()
	started, finish := make(chan struct{}), make(chan struct{})
	eng.answer = func(_ int, x exchange) (planchat.Result, error) {
		if err := x.ev.Text("Let me look that up. "); err != nil {
			return planchat.Result{}, err
		}
		close(started)
		<-finish
		return say(x.ev, "The night watch.")
	}
	tm := newTimers()
	b := cueBrain(testConfig(eng), tm)

	var out spoken
	done := async(b, context.Background(), "Who guards the docks?", out.onText)
	<-started
	tm.fire(t, thinkingCueDelay, 1)
	// Give a wrongly armed cue the chance to speak before the answer goes on.
	time.Sleep(20 * time.Millisecond)
	close(finish)
	if r := await(t, done); r.err != nil {
		t.Fatalf("GenerateStream: %v", r.err)
	}
	if got := out.all(); !slices.Equal(got, []string{"Let me look that up. ", "The night watch."}) {
		t.Errorf("voice loop heard %q, want the answer without a cue", got)
	}
}

// A quick answer needs no cue, and nothing is said after the turn returned.
func TestGenerateStream_NoCueForAQuickAnswer(t *testing.T) {
	eng := newFakeEngine()
	tm := newTimers()
	b := cueBrain(testConfig(eng), tm)

	var out spoken
	if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), out.onText); err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	// The timer fires late: the turn is over and its stream is closed.
	tm.fire(t, thinkingCueDelay, 1)
	time.Sleep(20 * time.Millisecond)
	if got := out.all(); !slices.Equal(got, []string{"Done."}) {
		t.Errorf("voice loop heard %q, want only the answer", got)
	}
}

// The cue and the answer share one stream with one rule: the cue goes out at
// most once, only before the first delta, and never once the exchange is over.
func TestSpeech_CueOnlyBeforeTheAnswerAndNeverAfterTheEnd(t *testing.T) {
	var out spoken
	s := &speech{onText: out.onText}
	s.cue("One moment. ")
	s.cue("One moment. ")
	if got := out.all(); !slices.Equal(got, []string{"One moment. "}) {
		t.Errorf("two cues said %q, want one", got)
	}

	out = spoken{}
	s = &speech{onText: out.onText}
	if err := s.Text("The night watch."); err != nil {
		t.Fatalf("Text: %v", err)
	}
	s.cue("One moment. ")
	if got := out.all(); !slices.Equal(got, []string{"The night watch."}) {
		t.Errorf("a cue after the answer started said %q", got)
	}

	out = spoken{}
	s = &speech{onText: out.onText}
	s.close()
	s.cue("One moment. ")
	if got := out.all(); len(got) != 0 {
		t.Errorf("a cue after the exchange ended said %q", got)
	}
}

// A delta the voice loop refuses (the turn was cut) is the exchange's error,
// unchanged, so the engine stops and the loop recognises its own error.
func TestSpeech_ASinkErrorGoesBackUnchanged(t *testing.T) {
	cut := errors.New("agent: turn cancelled")
	s := &speech{onText: func(string) error { return cut }}
	if err := s.Text("The night"); err != cut { //nolint:errorlint // identity: returned unchanged
		t.Errorf("Text error = %v, want the sink's error itself", err)
	}
}

// --- refusals ----------------------------------------------------------------

// endSpy records the reasons a call was ended with.
type endSpy struct {
	mu      sync.Mutex
	reasons []string
}

func (e *endSpy) end(reason string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reasons = append(e.reasons, reason)
}

func (e *endSpy) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.reasons...)
}

// A refusal no later turn can get past ends the call, once, with the reason
// code the web shows; the turn itself returns silently instead of having the
// voice loop apologise and ask to be asked again.
func TestGenerateStream_TerminalRefusalsEndTheCallOnce(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code string
		want string
	}{
		{"allowance spent", billing.ErrAllowanceExhausted, "allowance_exhausted", ReasonAllowanceExhausted},
		{"platform ceiling reached", fmt.Errorf("%w: %w", billing.ErrAllowanceExhausted, spend.ErrPlatformCeiling),
			"platform_budget_exhausted", ReasonPlatformBudgetExhausted},
		{"no key entitlement", fmt.Errorf("llmbuild: resolve chat_llm key: %w", llmbuild.ErrNoPlatformKeyEntitlement),
			"planning_model_unavailable", ReasonModelNoKey},
		{"unpriced model on the platform key", fmt.Errorf("planchat: model %q on anthropic: %w", "x", planchat.ErrUnpricedOnPlatformKey),
			"planning_model_unavailable", ReasonModelUnpriced},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine()
			eng.answer = func(int, exchange) (planchat.Result, error) { return planchat.Result{}, tc.err }
			var ended endSpy
			cfg := testConfig(eng)
			cfg.End = ended.end
			b := newTestBrain(cfg)

			for i := range 2 { // the call is still being torn down when the next turn lands
				full, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil)
				if full != "" || err != nil {
					t.Fatalf("turn %d = (%q, %v), want a silent end", i, full, err)
				}
			}
			got := ended.all()
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("End calls = %q, want exactly one with %q", got, tc.want)
			}
			if code, _, _ := strings.Cut(got[0], ":"); code != tc.code {
				t.Errorf("reason code = %q, want %q", code, tc.code)
			}
		})
	}
}

// Every other failure is a failed turn: the error goes back to the voice loop
// as the engine returned it (so it can tell a cut from a fault and speak its
// fallback line), and the call goes on.
func TestGenerateStream_OtherErrorsAreReturnedUnchanged(t *testing.T) {
	providerDown := errors.New("planchat: exchange: provider unavailable")
	stopped := fmt.Errorf("%w: %w", planchat.ErrStopped, errors.New("agent: reply reached the per-turn spoken-text cap"))
	for name, want := range map[string]error{
		"provider failure":   providerDown,
		"paid calls busy":    billing.ErrPaidCallsBusy,
		"stopped mid-answer": stopped,
	} {
		t.Run(name, func(t *testing.T) {
			eng := newFakeEngine()
			eng.answer = func(int, exchange) (planchat.Result, error) { return planchat.Result{}, want }
			var ended endSpy
			cfg := testConfig(eng)
			cfg.End = ended.end
			b := newTestBrain(cfg)

			full, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil)
			if err != want || full != "" { //nolint:errorlint // identity: returned unchanged
				t.Fatalf("GenerateStream = (%q, %v), want the engine's error itself", full, err)
			}
			if got := ended.all(); len(got) != 0 {
				t.Errorf("End called with %q for an ordinary failure", got)
			}
		})
	}
}

// Without an End hook a terminal refusal is an ordinary failed turn.
func TestGenerateStream_TerminalRefusalWithoutEndIsReturned(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(int, exchange) (planchat.Result, error) { return planchat.Result{}, billing.ErrAllowanceExhausted }
	b := newTestBrain(testConfig(eng))

	if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil); !errors.Is(err, billing.ErrAllowanceExhausted) {
		t.Fatalf("err = %v, want the refusal", err)
	}
}

// --- greeted, scenes, usage --------------------------------------------------

// The engine is told whether the caller has heard the Butler introduce itself:
// not before the opening line played or a first answer was given, and from
// then on always.
func TestGenerateStream_TellsTheEngineWhetherTheCallWasGreeted(t *testing.T) {
	t.Run("the first answer greets", func(t *testing.T) {
		eng := newFakeEngine()
		b := newTestBrain(testConfig(eng))
		for range 2 {
			if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil); err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
		}
		xs := eng.seen()
		if xs[0].greeted || !xs[1].greeted {
			t.Errorf("greeted = %v then %v, want false for the first exchange and true after its answer", xs[0].greeted, xs[1].greeted)
		}
	})
	t.Run("the opening line greets", func(t *testing.T) {
		eng := newFakeEngine()
		b := newTestBrain(testConfig(eng))
		b.MarkGreeted()
		if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil); err != nil {
			t.Fatalf("GenerateStream: %v", err)
		}
		if !eng.seen()[0].greeted {
			t.Error("greeted = false after MarkGreeted")
		}
	})
	t.Run("a failed turn does not", func(t *testing.T) {
		eng := newFakeEngine()
		eng.answer = func(n int, x exchange) (planchat.Result, error) {
			if n == 0 {
				return planchat.Result{}, errors.New("provider unavailable")
			}
			return say(x.ev, "Done.")
		}
		b := newTestBrain(testConfig(eng))
		_, _ = b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil)
		if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil); err != nil {
			t.Fatalf("GenerateStream: %v", err)
		}
		if eng.seen()[1].greeted {
			t.Error("greeted = true after a turn that produced no answer")
		}
	})
	t.Run("an answer cut short does", func(t *testing.T) {
		eng := newFakeEngine()
		eng.answer = func(n int, x exchange) (planchat.Result, error) {
			if n == 0 {
				return planchat.Result{AssistantMessage: storage.PlanningMessage{Content: "I am Glyphoxa, I can"}},
					fmt.Errorf("%w: %w", planchat.ErrStopped, context.Canceled)
			}
			return say(x.ev, "Done.")
		}
		b := newTestBrain(testConfig(eng))
		_, _ = b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil)
		if _, err := b.GenerateStream(context.Background(), turn("And at night?"), nil); err != nil {
			t.Fatalf("GenerateStream: %v", err)
		}
		if !eng.seen()[1].greeted {
			t.Error("greeted = false after a partial answer was stored")
		}
	})
}

// A call open to all runs every exchange without the Scene tools: they write
// directly, and such a call hears voices nobody authenticated. The GM's own
// call keeps the full belt.
func TestGenerateStream_OpenToAllWithholdsTheSceneTools(t *testing.T) {
	for _, open := range []bool{false, true} {
		eng := newFakeEngine()
		cfg := testConfig(eng)
		cfg.OpenToAll = open
		b := newTestBrain(cfg)

		if _, err := b.GenerateStream(context.Background(), turn("Prepare the harbour scene."), nil); err != nil {
			t.Fatalf("GenerateStream: %v", err)
		}
		x := eng.seen()[0]
		if got := planchat.ScenesWithheld(x.ctx); got != open {
			t.Errorf("open to all = %v: scenes withheld = %v", open, got)
		}
		if planchat.TranscriptsWithheld(x.ctx) {
			t.Errorf("open to all = %v: transcripts withheld, want them readable", open)
		}
	}
}

// meter is a call's spend meter.
type meter struct{ tokens int }

func (m *meter) LLMTokens(_ observe.Provider, _ string, in, out int) { m.tokens += in + out }
func (m *meter) TTSCharacters(observe.Provider, string, int)         {}
func (m *meter) STTAudioSeconds(observe.Provider, time.Duration)     {}

// The call's spend meter rides every exchange; a call without one hands the
// engine a true nil, also when it was given a nil pointer.
func TestGenerateStream_HandsTheCallMeterToEveryExchange(t *testing.T) {
	eng := newFakeEngine()
	cfg := testConfig(eng)
	m := &meter{}
	cfg.Usage = m
	b := newTestBrain(cfg)
	if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil); err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if got := eng.seen()[0].opts.Usage; got != observe.UsageSink(m) {
		t.Errorf("exchange usage sink = %v, want the call's meter", got)
	}

	eng = newFakeEngine()
	cfg = testConfig(eng)
	var none *meter
	cfg.Usage = none
	b = newTestBrain(cfg)
	if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil); err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if got := eng.seen()[0].opts.Usage; got != nil {
		t.Errorf("exchange usage sink = %#v, want a true nil for a call without a meter", got)
	}
}

func TestNew_NilEnginePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New accepted a nil Engine")
		}
	}()
	New(Config{})
}
