package planvoice

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/planchat"
)

// awaitSpoken waits until n deltas were handed to the voice loop.
func awaitSpoken(t *testing.T, s *spoken, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(s.all()) < n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("deltas spoken = %d, want %d", len(s.all()), n)
		}
	}
}

// A turn is thinking from the moment it was heard — through the settle delay
// and the exchange — until the first text of its answer exists. A delta of
// only white space is not that text, and the rest of the answer and the end of
// the exchange change nothing any more.
func TestThinking_FromHeardUntilTheFirstAnswerText(t *testing.T) {
	eng := newFakeEngine()
	step := make(chan struct{})
	eng.answer = func(_ int, x exchange) (planchat.Result, error) {
		<-step
		if err := x.ev.Text(" \n"); err != nil {
			return planchat.Result{}, err
		}
		<-step
		if err := x.ev.Text("The night "); err != nil {
			return planchat.Result{}, err
		}
		<-step
		return say(x.ev, "watch.")
	}
	tm := newTimers()
	b := newTestBrain(testConfig(eng))
	b.settleDelay = settleDelay
	b.after = tm.after

	if b.Thinking() {
		t.Fatal("thinking before anything was heard")
	}
	var out spoken
	done := async(b, context.Background(), "Who guards the docks?", out.onText)
	tm.awaitArmed(t, settleDelay, 1)
	if !b.Thinking() {
		t.Error("not thinking while the turn settles")
	}
	tm.fire(t, settleDelay, 1)
	awaitEntered(t, eng)
	if !b.Thinking() {
		t.Error("not thinking while the exchange runs without an answer")
	}
	step <- struct{}{}
	out.awaitFirst(t)
	if !b.Thinking() {
		t.Error("a delta of white space ended the thinking")
	}
	step <- struct{}{}
	awaitSpoken(t, &out, 2)
	if b.Thinking() {
		t.Error("still thinking after the first text of the answer")
	}
	step <- struct{}{}
	if r := await(t, done); r.err != nil {
		t.Fatalf("GenerateStream: %v", r.err)
	}
	if b.Thinking() {
		t.Error("thinking after the turn returned")
	}
}

// A sentence spoken in two breaths: the first turn is superseded while it
// settles and its words ride the second one's exchange. The Butler is thinking
// the whole time, with no gap when the first turn leaves.
func TestThinking_AFollowUpMergedWhileSettlingKeepsIt(t *testing.T) {
	eng := newFakeEngine()
	answer := make(chan struct{})
	eng.answer = func(_ int, x exchange) (planchat.Result, error) {
		<-answer
		return say(x.ev, "Done.")
	}
	tm := newTimers()
	b := newTestBrain(testConfig(eng))
	b.settleDelay = settleDelay
	b.after = tm.after

	firstCtx, supersede := context.WithCancel(context.Background())
	first := async(b, firstCtx, "What happened", nil)
	tm.awaitArmed(t, settleDelay, 1)
	// The voice loop hands the next turn over as it cuts the first.
	second := async(b, context.Background(), "in the last session?", nil)
	tm.awaitArmed(t, settleDelay, 2)
	supersede()
	if r := await(t, first); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("superseded turn err = %v, want its context error", r.err)
	}
	if !b.Thinking() {
		t.Error("not thinking after the superseded turn left: the follow-up is still unanswered")
	}
	tm.fire(t, settleDelay, 2)
	awaitEntered(t, eng)
	if !b.Thinking() {
		t.Error("not thinking while the merged exchange runs")
	}
	close(answer)
	if r := await(t, second); r.err != nil {
		t.Fatalf("second turn: %v", r.err)
	}
	if b.Thinking() {
		t.Error("thinking after the merged exchange answered")
	}
}

// A turn whose exchange is cut by the next one before it said anything leaves
// the count, and the Butler stays thinking for the turn that cut it — until
// that one's answer starts.
func TestThinking_ASupersededExchangeHandsOver(t *testing.T) {
	eng := newFakeEngine()
	answer := make(chan struct{})
	eng.answer = func(n int, x exchange) (planchat.Result, error) {
		if n == 0 {
			<-x.ctx.Done()
			return planchat.Result{}, errors.Join(planchat.ErrStopped, x.ctx.Err())
		}
		<-answer
		return say(x.ev, "Done.")
	}
	b := newTestBrain(testConfig(eng))

	firstCtx, supersede := context.WithCancel(context.Background())
	first := async(b, firstCtx, "Who guards the docks?", nil)
	awaitEntered(t, eng)
	second := async(b, context.Background(), "At night, I mean.", nil)
	supersede()
	if r := await(t, first); !errors.Is(r.err, planchat.ErrStopped) {
		t.Fatalf("cut turn err = %v, want ErrStopped", r.err)
	}
	awaitEntered(t, eng)
	if !b.Thinking() {
		t.Error("not thinking while the turn that cut the first is unanswered")
	}
	close(answer)
	if r := await(t, second); r.err != nil {
		t.Fatalf("second turn: %v", r.err)
	}
	if b.Thinking() {
		t.Error("thinking after the second turn answered")
	}
}

// A turn that ends without an answer and with nothing following it — cut while
// it settles, cut while its exchange is silent, refused by the per-minute cap —
// is not thinking any more once it returned.
func TestThinking_ATurnThatEndsWithoutAnAnswerLeaves(t *testing.T) {
	t.Run("cut while settling", func(t *testing.T) {
		tm := newTimers()
		b := newTestBrain(testConfig(newFakeEngine()))
		b.settleDelay = settleDelay
		b.after = tm.after

		ctx, cut := context.WithCancel(context.Background())
		done := async(b, ctx, "Who guards", nil)
		tm.awaitArmed(t, settleDelay, 1)
		if !b.Thinking() {
			t.Fatal("not thinking while the turn settles")
		}
		cut()
		await(t, done)
		if b.Thinking() {
			t.Error("thinking after the turn was cut while settling")
		}
	})

	t.Run("cut before any text", func(t *testing.T) {
		eng := newFakeEngine()
		eng.answer = func(_ int, x exchange) (planchat.Result, error) {
			<-x.ctx.Done()
			return planchat.Result{}, errors.Join(planchat.ErrStopped, x.ctx.Err())
		}
		b := newTestBrain(testConfig(eng))

		ctx, cut := context.WithCancel(context.Background())
		done := async(b, ctx, "Who guards the docks?", nil)
		awaitEntered(t, eng)
		if !b.Thinking() {
			t.Fatal("not thinking while the exchange is silent")
		}
		cut()
		await(t, done)
		if b.Thinking() {
			t.Error("thinking after the exchange was cut before any text")
		}
	})

	t.Run("refused by the per-minute cap", func(t *testing.T) {
		b := newTestBrain(testConfig(newFakeEngine()))
		for i := range maxStartsPerMinute + 1 {
			_, err := b.GenerateStream(context.Background(), turn("Again?"), nil)
			if (i == maxStartsPerMinute) != errors.Is(err, ErrTooManyExchanges) {
				t.Fatalf("turn %d err = %v", i, err)
			}
		}
		if b.Thinking() {
			t.Error("thinking after a turn the cap refused")
		}
	})

	t.Run("nothing heard", func(t *testing.T) {
		b := newTestBrain(testConfig(newFakeEngine()))
		if _, err := b.GenerateStream(context.Background(), turn("   "), nil); err != nil {
			t.Fatalf("GenerateStream: %v", err)
		}
		if b.Thinking() {
			t.Error("thinking after a turn with no utterance")
		}
	})
}

// "One moment." is the Butler saying that it is still thinking: the cue does
// not end it. The answer that follows does.
func TestThinking_TheCueDoesNotEndIt(t *testing.T) {
	eng := newFakeEngine()
	step := make(chan struct{})
	eng.answer = func(_ int, x exchange) (planchat.Result, error) {
		<-step
		if err := x.ev.Text("The night watch. "); err != nil {
			return planchat.Result{}, err
		}
		<-step
		return planchat.Result{}, nil
	}
	tm := newTimers()
	b := cueBrain(testConfig(eng), tm)

	var out spoken
	done := async(b, context.Background(), "Who guards the docks?", out.onText)
	awaitEntered(t, eng)
	tm.fire(t, thinkingCueDelay, 1)
	out.awaitFirst(t)
	if !b.Thinking() {
		t.Error("the thinking cue ended the thinking")
	}
	step <- struct{}{}
	awaitSpoken(t, &out, 2)
	if b.Thinking() {
		t.Error("still thinking after the answer followed the cue")
	}
	step <- struct{}{}
	await(t, done)
}

// An exchange that fails after the cue has the Brain say so itself. That line
// is not an answer either: the Butler is thinking until the turn returns, and
// not afterwards.
func TestThinking_AFailureSpokenByTheBrainEndsItWithTheTurn(t *testing.T) {
	eng := newFakeEngine()
	fail := make(chan struct{})
	eng.answer = func(int, exchange) (planchat.Result, error) {
		<-fail
		return planchat.Result{}, errors.New("provider: 529 overloaded")
	}
	tm := newTimers()
	b := cueBrain(testConfig(eng), tm)

	var thinkingAtFailureLine []bool
	var out spoken
	onText := func(delta string) error {
		if delta == b.failureText() {
			thinkingAtFailureLine = append(thinkingAtFailureLine, b.Thinking())
		}
		return out.onText(delta)
	}
	done := async(b, context.Background(), "Who guards the docks?", onText)
	awaitEntered(t, eng)
	tm.fire(t, thinkingCueDelay, 1)
	out.awaitFirst(t)
	if !b.Thinking() {
		t.Error("the thinking cue ended the thinking")
	}
	close(fail)
	if r := await(t, done); r.err != nil {
		t.Fatalf("GenerateStream err = %v, want nil: the failure was spoken", r.err)
	}
	if len(thinkingAtFailureLine) != 1 || !thinkingAtFailureLine[0] {
		t.Errorf("thinking while the failure line went out = %v, want one line and still thinking", thinkingAtFailureLine)
	}
	if b.Thinking() {
		t.Error("thinking after the failed turn returned")
	}
}
