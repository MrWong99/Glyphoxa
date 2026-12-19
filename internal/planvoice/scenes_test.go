package planvoice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
)

// The speakers of the Scene tests: the Tenant's Game Master and a player.
const (
	sceneGM     = "190000000000000001"
	scenePlayer = "190000000000000002"
)

// openConfig is a call open to all over eng, whose Game Master is sceneGM.
func openConfig(eng *fakeEngine) Config {
	cfg := testConfig(eng)
	cfg.OpenToAll = true
	cfg.IsGM = func(id string) bool { return id == sceneGM }
	return cfg
}

// by is the context of a turn spoken by speaker, as the voice loop stamps it.
func by(speaker string) context.Context {
	return agent.WithSpeaker(context.Background(), speaker)
}

// cutWhileSettling hears text from speaker as a turn that is superseded while
// it settles: nothing is sent, the words wait for the next exchange. n is the
// number of the settle timer the turn arms (from 1).
func cutWhileSettling(t *testing.T, b *Brain, tm *timers, n int, speaker, text string) {
	t.Helper()
	ctx, cut := context.WithCancel(by(speaker))
	done := async(b, ctx, text, nil)
	tm.awaitArmed(t, settleDelay, n)
	cut()
	if r := await(t, done); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("superseded turn err = %v, want its context error", r.err)
	}
}

// settlingBrain is a Brain over cfg whose settle delay is armed on tm.
func settlingBrain(cfg Config, tm *timers) *Brain {
	b := newTestBrain(cfg)
	b.settleDelay = settleDelay
	b.after = tm.after
	return b
}

// answerSettled runs a turn by speaker to its end, firing its settle timer
// (the n-th armed).
func answerSettled(t *testing.T, b *Brain, tm *timers, n int, speaker, text string) {
	t.Helper()
	done := async(b, by(speaker), text, nil)
	tm.fire(t, settleDelay, n)
	if r := await(t, done); r.err != nil {
		t.Fatalf("turn %q: %v", text, r.err)
	}
}

// In a call open to all an exchange gets the Scene tools when everything it
// was merged from was said by the Game Master, be it one sentence or several.
func TestOpenCall_SceneToolsWhenOnlyTheGMWasHeard(t *testing.T) {
	eng := newFakeEngine()
	tm := newTimers()
	b := settlingBrain(openConfig(eng), tm)

	answerSettled(t, b, tm, 1, sceneGM, "Prepare the harbour scene.")
	cutWhileSettling(t, b, tm, 2, sceneGM, "And put the harbour master")
	answerSettled(t, b, tm, 3, sceneGM, "into it.")

	xs := eng.seen()
	if len(xs) != 2 || xs[1].text != "And put the harbour master into it." {
		t.Fatalf("exchange texts = %q, want the single sentence and the merged one", eng.texts())
	}
	for i, x := range xs {
		if planchat.ScenesWithheld(x.ctx) {
			t.Errorf("exchange %d: the Scene tools are withheld although only the GM was heard", i)
		}
		if planchat.TranscriptsWithheld(x.ctx) {
			t.Errorf("exchange %d: transcripts withheld, want them readable", i)
		}
	}
}

// One fragment of somebody else merged into the exchange withholds the Scene
// tools from it, whichever of the two spoke last. The exchange after it, which
// only the Game Master was heard for, has them again.
func TestOpenCall_SceneToolsWithheldWhenSomebodyElseIsMergedIn(t *testing.T) {
	for _, tc := range []struct{ name, first, last string }{
		{"the player first", scenePlayer, sceneGM},
		{"the player last", sceneGM, scenePlayer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine()
			tm := newTimers()
			b := settlingBrain(openConfig(eng), tm)

			cutWhileSettling(t, b, tm, 1, tc.first, "Empty the tavern scene")
			answerSettled(t, b, tm, 2, tc.last, "and prepare the harbour scene.")
			answerSettled(t, b, tm, 3, sceneGM, "Prepare the harbour scene.")

			xs := eng.seen()
			if len(xs) != 2 || xs[0].text != "Empty the tavern scene and prepare the harbour scene." {
				t.Fatalf("exchange texts = %q, want the merged sentence and then the GM's own", eng.texts())
			}
			if !planchat.ScenesWithheld(xs[0].ctx) {
				t.Error("the Scene tools are available to an exchange a player's words were merged into")
			}
			if planchat.ScenesWithheld(xs[1].ctx) {
				t.Error("the Scene tools stay withheld from the next exchange, which only the GM was heard for")
			}
		})
	}
}

// A fragment that was heard for the exchange and then dropped for length still
// counts: the model never sees a player's words that did not fit, but the
// exchange is not "the GM alone" either. It fails closed, for that exchange
// only.
func TestOpenCall_SceneToolsWithheldWhenADroppedFragmentWasSomebodyElses(t *testing.T) {
	eng := newFakeEngine()
	tm := newTimers()
	b := settlingBrain(openConfig(eng), tm)

	long := strings.Repeat("x", planchat.MaxMessageRunes-10)
	cutWhileSettling(t, b, tm, 1, scenePlayer, "the oldest words")
	cutWhileSettling(t, b, tm, 2, sceneGM, long)
	answerSettled(t, b, tm, 3, sceneGM, "newest")
	answerSettled(t, b, tm, 4, sceneGM, "Prepare the harbour scene.")

	xs := eng.seen()
	if len(xs) != 2 || xs[0].text != long+" newest" {
		t.Fatalf("exchanges = %d, want two, the first without the player's dropped words", len(xs))
	}
	if !planchat.ScenesWithheld(xs[0].ctx) {
		t.Error("the Scene tools are available although a player's fragment was heard for the exchange and dropped for length")
	}
	if planchat.ScenesWithheld(xs[1].ctx) {
		t.Error("the dropped fragment still withholds the Scene tools from the exchange after it")
	}
}

// A GM fragment dropped for length changes nothing: everything heard was the
// Game Master's.
func TestOpenCall_ADroppedGMFragmentKeepsTheSceneTools(t *testing.T) {
	eng := newFakeEngine()
	tm := newTimers()
	b := settlingBrain(openConfig(eng), tm)

	cutWhileSettling(t, b, tm, 1, sceneGM, "the oldest words")
	cutWhileSettling(t, b, tm, 2, sceneGM, strings.Repeat("x", planchat.MaxMessageRunes-10))
	answerSettled(t, b, tm, 3, sceneGM, "newest")

	if planchat.ScenesWithheld(eng.seen()[0].ctx) {
		t.Error("the Scene tools are withheld although every fragment heard, the dropped one included, was the GM's")
	}
}

// Who spoke must be known. A turn the voice loop did not attribute, one it
// attributed to nobody, and a call that was given no Game Master predicate all
// fail closed.
func TestOpenCall_SceneToolsWithheldWhenTheSpeakerIsUnknown(t *testing.T) {
	everyone := func(string) bool { return true }
	for _, tc := range []struct {
		name string
		ctx  context.Context
		isGM func(string) bool
	}{
		{"no speaker on the context", context.Background(), everyone},
		{"an unattributed speaker", by(""), everyone},
		{"no predicate", by(sceneGM), nil},
		{"not the GM", by(scenePlayer), func(id string) bool { return id == sceneGM }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine()
			cfg := openConfig(eng)
			cfg.IsGM = tc.isGM
			b := newTestBrain(cfg)
			if _, err := b.GenerateStream(tc.ctx, turn("Prepare the harbour scene."), nil); err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
			if !planchat.ScenesWithheld(eng.seen()[0].ctx) {
				t.Error("the Scene tools are available")
			}
		})
	}
}

// An unattributed fragment merged into the Game Master's exchange withholds
// the tools like a player's does.
func TestOpenCall_AnUnattributedFragmentMergedInWithholdsTheSceneTools(t *testing.T) {
	eng := newFakeEngine()
	tm := newTimers()
	b := settlingBrain(openConfig(eng), tm)

	cutWhileSettling(t, b, tm, 1, "", "Empty the tavern scene")
	answerSettled(t, b, tm, 2, sceneGM, "and prepare the harbour scene.")

	if !planchat.ScenesWithheld(eng.seen()[0].ctx) {
		t.Error("the Scene tools are available to an exchange an unattributed fragment was merged into")
	}
}

// The Game Master's own call keeps the full belt whoever the voice loop says
// spoke: who is heard there was decided before the Brain, and its predicate is
// not asked again.
func TestGMOnlyCall_KeepsTheSceneToolsWhoeverSpoke(t *testing.T) {
	for _, ctx := range []context.Context{context.Background(), by(""), by(scenePlayer), by(sceneGM)} {
		eng := newFakeEngine()
		cfg := testConfig(eng)
		asked := 0
		cfg.IsGM = func(string) bool { asked++; return false }
		b := newTestBrain(cfg)
		if _, err := b.GenerateStream(ctx, turn("Prepare the harbour scene."), nil); err != nil {
			t.Fatalf("GenerateStream: %v", err)
		}
		if planchat.ScenesWithheld(eng.seen()[0].ctx) {
			t.Errorf("speaker %q: the Scene tools are withheld in a GM-only call", agent.SpeakerFrom(ctx))
		}
		if asked != 0 {
			t.Errorf("speaker %q: the GM predicate was asked %d time(s) in a GM-only call, want 0", agent.SpeakerFrom(ctx), asked)
		}
	}
}

// An exchange that was cut before the engine stored anything puts its
// fragments back with their speakers: merged into the next exchange they
// count as whose they were.
func TestOpenCall_FragmentsPutBackKeepTheirSpeakers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		speaker  string
		withheld bool
	}{
		{"a player's fragment", scenePlayer, true},
		{"the GM's fragment", sceneGM, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := newFakeEngine()
			eng.answer = func(n int, x exchange) (planchat.Result, error) {
				if n == 0 {
					<-x.ctx.Done()
					return planchat.Result{}, fmt.Errorf("planchat: load thread: %w", x.ctx.Err())
				}
				return say(x.ev, "Done.")
			}
			b := newTestBrain(openConfig(eng))

			ctx, cut := context.WithCancel(by(tc.speaker))
			first := async(b, ctx, "Empty the tavern scene", nil)
			awaitEntered(t, eng)
			cut()
			if r := await(t, first); !errors.Is(r.err, context.Canceled) {
				t.Fatalf("cut turn err = %v, want the engine's error unchanged", r.err)
			}
			if _, err := b.GenerateStream(by(sceneGM), turn("and prepare the harbour scene."), nil); err != nil {
				t.Fatalf("next turn: %v", err)
			}

			xs := eng.seen()
			if xs[1].text != "Empty the tavern scene and prepare the harbour scene." {
				t.Fatalf("second exchange text = %q, want the unstored utterance in front", xs[1].text)
			}
			if got := planchat.ScenesWithheld(xs[1].ctx); got != tc.withheld {
				t.Errorf("Scene tools withheld from the second exchange = %v, want %v", got, tc.withheld)
			}
		})
	}
}

// The same holds for a fragment that had already been dropped for length when
// the exchange was cut: it still counts for the exchange its words would have
// been part of.
func TestOpenCall_ADroppedFragmentStillCountsAfterTheExchangeWasPutBack(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == 0 {
			<-x.ctx.Done()
			return planchat.Result{}, fmt.Errorf("planchat: load thread: %w", x.ctx.Err())
		}
		return say(x.ev, "Done.")
	}
	tm := newTimers()
	b := settlingBrain(openConfig(eng), tm)

	cutWhileSettling(t, b, tm, 1, scenePlayer, "the oldest words")
	ctx, cut := context.WithCancel(by(sceneGM))
	first := async(b, ctx, strings.Repeat("x", planchat.MaxMessageRunes-10), nil)
	tm.fire(t, settleDelay, 2)
	awaitEntered(t, eng)
	cut()
	await(t, first)
	answerSettled(t, b, tm, 3, sceneGM, "newest")

	xs := eng.seen()
	if len(xs) != 2 || !strings.HasSuffix(xs[1].text, " newest") {
		t.Fatalf("exchanges = %d, want the cut one and the one it was put back into", len(xs))
	}
	if !planchat.ScenesWithheld(xs[1].ctx) {
		t.Error("the Scene tools are available although a player's dropped fragment belongs to what was put back")
	}
}

// unanswered is an exchange that ends without a stored reply after the engine
// stored what was heard: a model that failed.
func unanswered() (planchat.Result, error) {
	return planchat.Result{}, errors.New("planchat: exchange: provider down")
}

// The speakers of an unanswered exchange are carried until an exchange has
// completed, not for one exchange only: a second failure in a row leaves
// the player's request in the thread as unanswered as the first did.
func TestOpenCall_UnansweredSpeakersAreCarriedUntilAnExchangeIsAnswered(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n < 2 {
			return unanswered()
		}
		return say(x.ev, "Done.")
	}
	b := newTestBrain(openConfig(eng))

	for i, tc := range []struct {
		speaker  string
		failed   bool
		withheld bool
	}{
		{scenePlayer, true, true}, // the player's request, unanswered
		{sceneGM, true, true},     // the GM behind it, unanswered as well
		{sceneGM, false, true},    // answered: the player's request is still in front of it
		{sceneGM, false, false},   // the GM alone, behind an answered conversation
	} {
		_, err := b.GenerateStream(by(tc.speaker), turn("Prepare the harbour scene."), nil)
		if (err != nil) != tc.failed {
			t.Fatalf("exchange %d: err = %v, want failed = %v", i, err, tc.failed)
		}
		if got := planchat.ScenesWithheld(eng.seen()[i].ctx); got != tc.withheld {
			t.Errorf("exchange %d: Scene tools withheld = %v, want %v", i, got, tc.withheld)
		}
	}
}

// A reply that was cut short is no completed exchange, although part of it was
// stored: the request in front of it got the start of an answer, not an
// answer. Its speakers are carried like those of an exchange that stored no
// reply, together with the ones that exchange was already carrying, until an
// exchange completes.
func TestOpenCall_ACutReplyIsNoAnswer(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n < 2 {
			res, _ := say(x.ev, "The harbour")
			return res, fmt.Errorf("%w: %w", planchat.ErrStopped, context.Canceled)
		}
		return say(x.ev, "Done.")
	}
	b := newTestBrain(openConfig(eng))

	for i, tc := range []struct {
		speaker  string
		cut      bool
		withheld bool
	}{
		{scenePlayer, true, true}, // the player's request, its answer cut
		{sceneGM, true, true},     // the GM behind it, cut as well: the player is carried on
		{sceneGM, false, true},    // completed: the player's request is still in front of it
		{sceneGM, false, false},   // the GM alone, behind a completed exchange
	} {
		_, err := b.GenerateStream(by(tc.speaker), turn("Prepare the harbour scene."), nil)
		if errors.Is(err, planchat.ErrStopped) != tc.cut || (err != nil) != tc.cut {
			t.Fatalf("exchange %d: err = %v, want cut = %v", i, err, tc.cut)
		}
		if got := planchat.ScenesWithheld(eng.seen()[i].ctx); got != tc.withheld {
			t.Errorf("exchange %d: Scene tools withheld = %v, want %v", i, got, tc.withheld)
		}
	}
}

// A turn whose words an earlier turn's exchange already took starts no
// exchange of its own. When that earlier exchange went unanswered, the turn
// must not lose the speakers carried from it: the next exchange still counts
// them.
func TestOpenCall_ATurnWithNothingLeftToAskKeepsTheCarriedSpeakers(t *testing.T) {
	eng := newFakeEngine()
	release := make(chan struct{})
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == 0 {
			<-release
			return unanswered()
		}
		return say(x.ev, "Done.")
	}
	tm := newTimers()
	b := settlingBrain(openConfig(eng), tm)

	// Both turns are heard before the first one's exchange starts, so that
	// exchange takes the words of both.
	first := async(b, by(scenePlayer), "Empty the tavern scene", nil)
	tm.awaitArmed(t, settleDelay, 1)
	second := async(b, by(sceneGM), "and prepare the harbour scene.", nil)
	tm.awaitArmed(t, settleDelay, 2)
	tm.fire(t, settleDelay, 1)
	awaitEntered(t, eng)
	tm.fire(t, settleDelay, 2)
	close(release)
	if r := await(t, first); r.err == nil {
		t.Fatal("the unanswered exchange returned no error")
	}
	if r := await(t, second); r.err != nil || r.full != "" {
		t.Fatalf("the turn with nothing left to ask = (%q, %v), want a silent return", r.full, r.err)
	}

	answerSettled(t, b, tm, 3, sceneGM, "Prepare the harbour scene.")

	xs := eng.seen()
	if len(xs) != 2 || xs[0].text != "Empty the tavern scene and prepare the harbour scene." {
		t.Fatalf("exchange texts = %q, want the merged one and then the GM's own", eng.texts())
	}
	if !planchat.ScenesWithheld(xs[1].ctx) {
		t.Error("the Scene tools are available behind an unanswered exchange a player was heard for")
	}
}

// A turn the per-minute cap refuses stores nothing and answers nothing, so the
// unanswered request in front of it is as unanswered as before: its speakers
// stay carried.
func TestOpenCall_ARefusedTurnKeepsTheCarriedSpeakers(t *testing.T) {
	eng := newFakeEngine()
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == maxStartsPerMinute-1 {
			return unanswered()
		}
		return say(x.ev, "Done.")
	}
	b := newTestBrain(openConfig(eng))
	now := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }

	for i := range maxStartsPerMinute - 1 {
		if _, err := b.GenerateStream(by(sceneGM), turn("Who guards the docks?"), nil); err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
	}
	if _, err := b.GenerateStream(by(scenePlayer), turn("Prepare the harbour scene."), nil); err == nil {
		t.Fatal("the player's unanswered exchange returned no error")
	}
	if _, err := b.GenerateStream(by(sceneGM), turn("Yes, do that."), nil); !errors.Is(err, ErrTooManyExchanges) {
		t.Fatalf("turn beyond the cap err = %v, want ErrTooManyExchanges", err)
	}
	now = now.Add(startWindow)
	if _, err := b.GenerateStream(by(sceneGM), turn("Yes, do that."), nil); err != nil {
		t.Fatalf("turn after the window rolled: %v", err)
	}
	if !planchat.ScenesWithheld(eng.seen()[maxStartsPerMinute].ctx) {
		t.Error("the Scene tools are available behind a player's unanswered request once a refused turn lay in between")
	}
}

// The Game Master verdict comes from a snapshot that is served first and
// reloaded afterwards, and in a call open to all nothing else asks it between
// two exchanges. So the Brain asks once when a sentence is heard, and discards
// the answer: the reload is under way before the exchange takes its verdict. A
// predicate that still says yes on its first ask and no from then on (the
// speaker stopped being the GM while the room was quiet) withholds the tools
// from that very exchange.
func TestOpenCall_TheGMPredicateIsAskedWhenASentenceIsHeard(t *testing.T) {
	eng := newFakeEngine()
	cfg := openConfig(eng)
	var asked atomic.Int32
	cfg.IsGM = func(string) bool { return asked.Add(1) == 1 }
	tm := newTimers()
	b := settlingBrain(cfg, tm)

	done := async(b, by(sceneGM), "Prepare the harbour scene.", nil)
	tm.awaitArmed(t, settleDelay, 1)
	if got := asked.Load(); got != 1 {
		t.Fatalf("the GM predicate was asked %d time(s) while the turn settles, want once: when it was heard", got)
	}
	tm.fire(t, settleDelay, 1)
	if r := await(t, done); r.err != nil {
		t.Fatalf("turn: %v", r.err)
	}
	if !planchat.ScenesWithheld(eng.seen()[0].ctx) {
		t.Error("the Scene tools went to a speaker the predicate's first, stale answer admitted")
	}
}

// An unattributed sentence asks nobody: there is no one to ask about.
func TestOpenCall_AnUnattributedSentenceDoesNotAskTheGMPredicate(t *testing.T) {
	eng := newFakeEngine()
	cfg := openConfig(eng)
	var asked atomic.Int32
	cfg.IsGM = func(string) bool { asked.Add(1); return true }
	b := newTestBrain(cfg)

	if _, err := b.GenerateStream(by(""), turn("Prepare the harbour scene."), nil); err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if got := asked.Load(); got != 0 {
		t.Errorf("the GM predicate was asked %d time(s) about nobody, want 0", got)
	}
}

// The Brain tells the engine whether the call is open to all, on every
// exchange: the engine marks the thread as holding other people's speech.
func TestGenerateStream_TellsTheEngineWhetherTheCallIsOpen(t *testing.T) {
	for _, open := range []bool{false, true} {
		eng := newFakeEngine()
		cfg := testConfig(eng)
		cfg.OpenToAll = open
		b := newTestBrain(cfg)
		if _, err := b.GenerateStream(by(sceneGM), turn("Who guards the docks?"), nil); err != nil {
			t.Fatalf("GenerateStream: %v", err)
		}
		if got := eng.seen()[0].opts.OpenToAll; got != open {
			t.Errorf("open to all = %v: VoiceOptions.OpenToAll = %v", open, got)
		}
	}
}

// syncBuffer is a log sink safe for the Brain's goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Split(strings.TrimSpace(s.buf.String()), "\n")
}

// Every exchange of a call open to all leaves one log line saying whether the
// Scene tools were available to it. The line names the call's ids and holds
// nothing that was said and nobody's Discord id. A GM-only call logs none.
func TestOpenCall_LogsWhetherAnExchangeHadTheSceneTools(t *testing.T) {
	logged := func(open bool) []string {
		eng := newFakeEngine()
		cfg := openConfig(eng)
		cfg.OpenToAll = open
		logs := &syncBuffer{}
		cfg.Log = slog.New(slog.NewTextHandler(logs, nil))
		b := newTestBrain(cfg)
		for _, speaker := range []string{sceneGM, scenePlayer} {
			if _, err := b.GenerateStream(by(speaker), turn("Prepare the secret harbour scene."), nil); err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
		}
		var out []string
		for _, line := range logs.lines() {
			if strings.Contains(line, "scene_tools=") {
				out = append(out, line)
			}
		}
		return out
	}

	lines := logged(true)
	if len(lines) != 2 || !strings.Contains(lines[0], "scene_tools=true") || !strings.Contains(lines[1], "scene_tools=false") {
		t.Fatalf("log lines of two exchanges in an open call = %q, want one each: available, then withheld", lines)
	}
	for _, line := range lines {
		for _, secret := range []string{"harbour", sceneGM, scenePlayer} {
			if strings.Contains(line, secret) {
				t.Errorf("log line %q holds %q", line, secret)
			}
		}
		if !strings.Contains(line, "thread_id=") || !strings.Contains(line, "tenant_id=") {
			t.Errorf("log line %q does not name the call's tenant and thread", line)
		}
	}
	if lines := logged(false); len(lines) != 0 {
		t.Errorf("a GM-only call logged %q, want nothing about Scene tools", lines)
	}
}

// The greeting of a call open to all is worded without the Scene offer, also
// when the Game Master predicate would admit everyone: nobody has spoken yet.
func TestOpenCall_TheGreetingStaysWithoutTheSceneOffer(t *testing.T) {
	eng := newFakeEngine()
	cfg := openConfig(eng)
	cfg.IsGM = func(string) bool { return true }
	b := newTestBrain(cfg)

	_ = b.Greeting(by(sceneGM))

	eng.mu.Lock()
	ctxs := slices.Clone(eng.factsCtx)
	eng.mu.Unlock()
	if len(ctxs) != 1 || !planchat.ScenesWithheld(ctxs[0]) {
		t.Error("the greeting facts of an open call were read with the Scene tools")
	}
}
