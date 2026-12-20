package wire

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// audibleLog records, in bus order, the two events that bracket a sentence on
// the wire: "first:<turn>" for a FirstOpus and "ended:<turn>" for a
// PlaybackEnded.
type audibleLog struct {
	mu  sync.Mutex
	got []string
}

func newAudibleLog(bus *voiceevent.Bus) *audibleLog {
	l := &audibleLog{}
	bus.Subscribe(func(e voiceevent.Event) {
		l.mu.Lock()
		defer l.mu.Unlock()
		switch ev := e.(type) {
		case voiceevent.FirstOpus:
			l.got = append(l.got, "first:"+ev.TurnID)
		case voiceevent.PlaybackEnded:
			l.got = append(l.got, "ended:"+ev.TurnID)
		}
	})
	return l
}

func (l *audibleLog) events() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.got)
}

// waitFor waits until the log reads want, failing with what it read instead.
func (l *audibleLog) waitFor(t *testing.T, want ...string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !slices.Equal(l.events(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("events = %v, want %v", l.events(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestPlaybackPump_PublishesPlaybackEndedPerSentence: every sentence the worker
// played is closed with one PlaybackEnded for its turn, published after the
// sentence's playback is done and before the next sentence's first frame. The
// order is what lets a subscriber read the pair as "audible now".
func TestPlaybackPump_PublishesPlaybackEndedPerSentence(t *testing.T) {
	bus := voiceevent.NewBus()
	log := newAudibleLog(bus)
	p := newGapPlayer(0)
	pump := newPump(p, fakeCodec{}, nil, bus)
	defer pump.Close()

	c1, ro1 := openChunks()
	defer close(c1)
	pump.HandleSentence(turnCtx("T1"), ro1)
	first := p.waitPlay(t)
	log.waitFor(t, "first:T1")
	time.Sleep(20 * time.Millisecond)
	if got := log.events(); len(got) != 1 {
		t.Fatalf("events while the sentence is still playing = %v, want no PlaybackEnded yet", got)
	}
	first.finish(nil)
	log.waitFor(t, "first:T1", "ended:T1")

	c2, ro2 := openChunks()
	defer close(c2)
	pump.HandleSentence(turnCtx("T1"), ro2)
	p.waitPlay(t).finish(nil)
	log.waitFor(t, "first:T1", "ended:T1", "first:T1", "ended:T1")
}

// TestPlaybackPump_PlaybackEndedOnInterruptAndOnSilence: the event is
// unconditional for a sentence the worker took. One that was interrupted and
// one that never put a frame on the wire both publish it — a subscriber that
// clears an "audible" mark on it clears nothing in the second case.
func TestPlaybackPump_PlaybackEndedOnInterruptAndOnSilence(t *testing.T) {
	bus := voiceevent.NewBus()
	log := newAudibleLog(bus)
	p := newGapPlayer(0)
	p.mute[2] = true
	pump := newPump(p, fakeCodec{}, nil, bus)
	defer pump.Close()

	c1, ro1 := openChunks()
	defer close(c1)
	pump.HandleSentence(turnCtx("T1"), ro1)
	p.waitPlay(t).finish(gxvoice.ErrInterrupted) // barged mid-sentence
	log.waitFor(t, "first:T1", "ended:T1")

	c2, ro2 := openChunks()
	defer close(c2)
	pump.HandleSentence(turnCtx("T2"), ro2)
	p.waitPlay(t).finish(nil) // played, but no frame ever reached the wire
	log.waitFor(t, "first:T1", "ended:T1", "ended:T2")
}

// TestPlaybackPump_PlaybackEndedOnCancelledSentence: a sentence whose ctx is
// cancelled while it plays (a barge-in, a supersede) ends its playback at once
// and still closes with the event.
func TestPlaybackPump_PlaybackEndedOnCancelledSentence(t *testing.T) {
	bus := voiceevent.NewBus()
	log := newAudibleLog(bus)
	p := newGapPlayer(0)
	pump := newPump(p, fakeCodec{}, nil, bus)
	defer pump.Close()

	ctx, cancel := context.WithCancel(turnCtx("T1"))
	c, ro := openChunks()
	defer close(c)
	pump.HandleSentence(ctx, ro)
	p.waitPlay(t)
	log.waitFor(t, "first:T1")
	cancel()
	log.waitFor(t, "first:T1", "ended:T1")
}

// TestPlaybackPump_NoPlaybackEndedWithoutATurn: playback that carries no turn id
// has nothing to attribute the event to, as it has no FirstOpus either.
func TestPlaybackPump_NoPlaybackEndedWithoutATurn(t *testing.T) {
	bus := voiceevent.NewBus()
	log := newAudibleLog(bus)
	p := newGapPlayer(0)
	pump := newPump(p, fakeCodec{}, nil, bus)

	c, ro := openChunks()
	defer close(c)
	pump.HandleSentence(context.Background(), ro)
	p.waitPlay(t).finish(nil)
	pump.Close() // the worker has left the sentence behind
	if got := log.events(); len(got) != 0 {
		t.Fatalf("events for a sentence with no turn id = %v, want none", got)
	}
}

// TestPlaybackPump_NoPlaybackEndedForADroppedSentence: a sentence the worker
// never played — the pump was closed first — was never audible and publishes
// nothing.
func TestPlaybackPump_NoPlaybackEndedForADroppedSentence(t *testing.T) {
	bus := voiceevent.NewBus()
	log := newAudibleLog(bus)
	p := newGapPlayer(0)
	pump := newPump(p, fakeCodec{}, nil, bus)
	pump.Close()

	w, ro := openChunks()
	pump.HandleSentence(turnCtx("T1"), ro)
	close(w)
	time.Sleep(20 * time.Millisecond)
	if got := log.events(); len(got) != 0 {
		t.Fatalf("events for a sentence handed to a closed pump = %v, want none", got)
	}
}
