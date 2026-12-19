package wire

// White-box tests for the inbound speaker filter ([WithInboundSpeakerFilter]).
// They live in `package wire` to drive the unexported run loop with a test-owned
// inbound channel and a hand-fired silence clock — the rig of the #91 silence
// tests, for the same reason: no Discord Session and no wall-clock waits.

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/snowflake/v2"

	gxvoice "github.com/MrWong99/Glyphoxa/pkg/voice"
)

const (
	heardSpeaker   snowflake.ID = 111
	unheardSpeaker snowflake.ID = 222
)

// onlyHeardSpeaker is the filter of these tests: it hears [heardSpeaker] alone.
func onlyHeardSpeaker(id snowflake.ID) bool { return id == heardSpeaker }

// TestPipeline_SpeakerFilterDropsARejectedFrameWhereItArrives is the whole
// contract of the filter in one run. A frame from a speaker the filter rejects
// must be as if it never arrived:
//
//   - not decoded (it never reaches the VAD or the recognizer),
//   - not on the tape tap,
//   - not an Idle Close activity mark (a loop only non-allowed people talk into
//     is idle),
//   - and — the one with no other witness — not a reason to disarm the silence
//     clock. The clip leaves its last utterance open; the heard speaker's stop
//     arms the clock, a rejected frame arrives, and the ticks that follow must
//     still endpoint the utterance. Had the rejected frame counted as "real audio
//     arrived", the clock would be disarmed and the utterance would hang open.
func TestPipeline_SpeakerFilterDropsARejectedFrameWhereItArrives(t *testing.T) {
	conv, h, frames := newSilenceRig(t, "hello there")
	codec := &replayCodec{frames: frames}
	clk := &fakeSilenceClock{ch: make(chan time.Time)}

	var marks, taped atomic.Int64
	pipe := NewPipeline(conv, codec, nil, "guild", nil,
		withSilenceClock(testSampleRate, testFrameMs, func() silenceClock { return clk }),
		WithInboundActivityTap(func() { marks.Add(1) }),
		WithInboundTap(func(gxvoice.Frame) { taped.Add(1) }),
		WithInboundSpeakerFilter(onlyHeardSpeaker))

	inbound := make(chan gxvoice.Frame)
	done := make(chan error, 1)
	go func() { done <- pipe.run(t.Context(), inbound) }()

	for range frames {
		inbound <- gxvoice.Frame{UserID: heardSpeaker}
	}
	// The heard speaker stops: the silence frames arm the clock.
	for range discordStopSilenceFrames {
		inbound <- gxvoice.Frame{Silence: true}
	}
	// Somebody the loop does not hear talks into the gap.
	const rejected = 7
	for range rejected {
		inbound <- gxvoice.Frame{UserID: unheardSpeaker, Opus: []byte{0x01}}
	}
	for range testHangoverTicks {
		clk.tick()
	}
	close(inbound)
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}

	want := int64(len(frames))
	if got := int64(codec.decodeCount()); got != want {
		t.Errorf("decodes = %d, want %d: a rejected speaker's frame must not be decoded", got, want)
	}
	if got := taped.Load(); got != want {
		t.Errorf("tape tap saw %d frames, want %d: a rejected speaker's frame must not be taped", got, want)
	}
	if got := marks.Load(); got != want {
		t.Errorf("activity marks = %d, want %d: a rejected speaker's frame must not keep the loop alive", got, want)
	}
	if got := int64(clk.resetCount()); got != want {
		t.Errorf("clock resets = %d, want %d: a rejected speaker's frame must not reset the silence clock", got, want)
	}
	starts, ends, _ := eventCounts(h)
	if starts < 1 {
		t.Fatalf("no speech detected: starts=%d", starts)
	}
	if ends != starts {
		t.Errorf("speech_start=%d speech_end=%d, want equal: the rejected frames disarmed the silence clock, so the heard speaker's last utterance never endpointed", starts, ends)
	}
}

// TestPipeline_SpeakerFilterLeavesAnAllowedSpeakerUnchanged pins the other half:
// for a speaker the filter admits, the loop does exactly what it does with no
// filter — every frame resets the clock and is decoded, and the same utterances
// come out.
func TestPipeline_SpeakerFilterLeavesAnAllowedSpeakerUnchanged(t *testing.T) {
	run := func(t *testing.T, opts ...Option) (decodes, resets, starts, ends, finals int) {
		t.Helper()
		conv, h, frames := newSilenceRig(t, "hello there")
		codec := &replayCodec{frames: frames}
		clk := &fakeSilenceClock{ch: make(chan time.Time)}
		pipe := NewPipeline(conv, codec, nil, "guild", nil,
			append([]Option{withSilenceClock(testSampleRate, testFrameMs, func() silenceClock { return clk })}, opts...)...)

		inbound := make(chan gxvoice.Frame)
		done := make(chan error, 1)
		go func() { done <- pipe.run(t.Context(), inbound) }()
		for range frames {
			inbound <- gxvoice.Frame{UserID: heardSpeaker}
		}
		for range discordStopSilenceFrames {
			inbound <- gxvoice.Frame{Silence: true}
		}
		for range testHangoverTicks {
			clk.tick()
		}
		close(inbound)
		if err := <-done; err != nil {
			t.Fatalf("run: %v", err)
		}
		starts, ends, finals = eventCounts(h)
		return codec.decodeCount(), clk.resetCount(), starts, ends, finals
	}

	d0, r0, s0, e0, f0 := run(t)
	d1, r1, s1, e1, f1 := run(t, WithInboundSpeakerFilter(onlyHeardSpeaker))
	if d0 == 0 || s0 == 0 {
		t.Fatalf("the unfiltered run heard nothing (decodes=%d starts=%d); the comparison would be vacuous", d0, s0)
	}
	if d1 != d0 || r1 != r0 || s1 != s0 || e1 != e0 || f1 != f0 {
		t.Errorf("filtered run of an allowed speaker: decodes=%d resets=%d starts=%d ends=%d finals=%d, want the unfiltered %d/%d/%d/%d/%d",
			d1, r1, s1, e1, f1, d0, r0, s0, e0, f0)
	}
}

// TestPipeline_SpeakerFilterIsAskedAboutEveryRealFrameOnly pins what the
// predicate is consulted for: each non-silence frame, with its UserID — the zero
// id included, which is a frame of an SSRC Discord has not announced yet and the
// caller's to refuse — and never a silence frame.
func TestPipeline_SpeakerFilterIsAskedAboutEveryRealFrameOnly(t *testing.T) {
	conv, _, _ := newSilenceRig(t, "x")

	var asked []snowflake.ID
	var decoded []gxvoice.Frame
	pipe := NewPipeline(conv, speakerCodec{}, nil, "guild", nil,
		WithInboundTap(func(f gxvoice.Frame) { decoded = append(decoded, f) }),
		WithInboundSpeakerFilter(func(id snowflake.ID) bool {
			asked = append(asked, id)
			return id == heardSpeaker
		}))

	inbound := make(chan gxvoice.Frame, 5)
	inbound <- gxvoice.Frame{UserID: heardSpeaker, Opus: []byte{0x01}}
	inbound <- gxvoice.Frame{Silence: true, UserID: unheardSpeaker}
	inbound <- gxvoice.Frame{Opus: []byte{0x02}} // no UserID yet
	inbound <- gxvoice.Frame{UserID: unheardSpeaker, Opus: []byte{0x03}}
	inbound <- gxvoice.Frame{UserID: heardSpeaker, Opus: []byte{0x04}}
	close(inbound)

	if err := pipe.run(t.Context(), inbound); err != nil {
		t.Fatalf("run: %v", err)
	}
	wantAsked := []snowflake.ID{heardSpeaker, 0, unheardSpeaker, heardSpeaker}
	if len(asked) != len(wantAsked) {
		t.Fatalf("filter asked about %v, want %v (every real frame, no silence frame)", asked, wantAsked)
	}
	for i := range wantAsked {
		if asked[i] != wantAsked[i] {
			t.Fatalf("filter asked about %v, want %v", asked, wantAsked)
		}
	}
	if len(decoded) != 2 || decoded[0].Opus[0] != 0x01 || decoded[1].Opus[0] != 0x04 {
		t.Fatalf("frames past the filter = %v, want the heard speaker's two", decoded)
	}
}

// TestPipeline_NoSpeakerFilterHearsEveryone pins the feature-off path: with no
// option every speaker's frame is decoded, as before the filter existed.
func TestPipeline_NoSpeakerFilterHearsEveryone(t *testing.T) {
	conv, _, _ := newSilenceRig(t, "x")

	var decoded []snowflake.ID
	pipe := NewPipeline(conv, speakerCodec{}, nil, "guild", nil,
		WithInboundTap(func(f gxvoice.Frame) { decoded = append(decoded, f.UserID) }))

	inbound := make(chan gxvoice.Frame, 3)
	inbound <- gxvoice.Frame{UserID: heardSpeaker, Opus: []byte{0x01}}
	inbound <- gxvoice.Frame{UserID: unheardSpeaker, Opus: []byte{0x02}}
	inbound <- gxvoice.Frame{Opus: []byte{0x03}}
	close(inbound)

	if err := pipe.run(t.Context(), inbound); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(decoded) != 3 {
		t.Fatalf("an unfiltered loop decoded %d of 3 frames (%v)", len(decoded), decoded)
	}
}
