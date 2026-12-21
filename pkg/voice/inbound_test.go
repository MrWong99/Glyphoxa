package voice

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

// countingMetrics records dropped-frame and RTP sequence-gap counts for assertions.
type countingMetrics struct {
	dropped    atomic.Int64
	started    atomic.Int64
	finished   atomic.Int64
	seqGaps    atomic.Int64
	seqReorder atomic.Int64
}

func (m *countingMetrics) InboundFramesDropped(_ string, n int) { m.dropped.Add(int64(n)) }
func (m *countingMetrics) InboundUndecodableFrame(string)       {}
func (m *countingMetrics) SessionOpened(string)                 {}
func (m *countingMetrics) SessionClosed(string)                 {}
func (m *countingMetrics) PlaybackStarted(string)               { m.started.Add(1) }
func (m *countingMetrics) PlaybackFinished(string, bool)        { m.finished.Add(1) }
func (m *countingMetrics) BargeCancelled(string)                {}
func (m *countingMetrics) UDPKeepaliveSent()                    {}
func (m *countingMetrics) UDPKeepaliveSendError()               {}
func (m *countingMetrics) MediaStallRebuild(string)             {}
func (m *countingMetrics) InboundRTPSeqGap(_ string, reorder bool, n int) {
	if reorder {
		m.seqReorder.Add(int64(n))
	} else {
		m.seqGaps.Add(int64(n))
	}
}

func pkt(seq uint16, ts uint32, ssrc uint32, opus []byte) *voice.Packet {
	return &voice.Packet{Sequence: seq, Timestamp: ts, SSRC: ssrc, Opus: opus}
}

func TestInboundDispatcher(t *testing.T) {
	t.Run("frame carries userID, payload, silence flag", func(t *testing.T) {
		d := newTestInboundDispatcher("g", 4, DiscardMetrics{})
		uid := snowflake.ID(42)
		_ = d.ReceiveOpusFrame(uid, pkt(7, 0, 1, []byte{0xDE, 0xAD}))
		_ = d.ReceiveOpusFrame(uid, pkt(8, 960, 1, voice.SilenceAudioFrame))

		got := <-d.inbound()
		if got.UserID != uid || string(got.Opus) != "\xDE\xAD" || got.Silence {
			t.Fatalf("voiced frame wrong: %+v", got)
		}
		silence := <-d.inbound()
		if !silence.Silence {
			t.Fatalf("expected silence flag set: %+v", silence)
		}
	})

	t.Run("Opus payload is cloned, not aliased", func(t *testing.T) {
		d := newTestInboundDispatcher("g", 4, DiscardMetrics{})
		buf := []byte{0x01, 0x02}
		_ = d.ReceiveOpusFrame(1, pkt(1, 0, 1, buf))
		buf[0] = 0xFF // disgo reuses its receive buffer; our frame must be unaffected
		got := <-d.inbound()
		if got.Opus[0] != 0x01 {
			t.Fatalf("frame aliased disgo's buffer: %x", got.Opus)
		}
	})

	t.Run("PTS is per-speaker relative", func(t *testing.T) {
		d := newTestInboundDispatcher("g", 8, DiscardMetrics{})
		// First packet from a speaker is the zero point regardless of its
		// (random) RTP base; the next, 48000 ticks later, is exactly 1s.
		_ = d.ReceiveOpusFrame(1, pkt(1, 1_000_000, 1, []byte{0x01}))
		_ = d.ReceiveOpusFrame(1, pkt(2, 1_000_000+rtpClockHz, 1, []byte{0x02}))
		first := <-d.inbound()
		second := <-d.inbound()
		if first.PTS != 0 {
			t.Fatalf("first PTS got %v want 0", first.PTS)
		}
		if second.PTS != time.Second {
			t.Fatalf("second PTS got %v want 1s", second.PTS)
		}
	})

	t.Run("resolved UserID is carried non-zero per speaker", func(t *testing.T) {
		// Speaker attribution is load-bearing: Transcripts attribute by Discord
		// User and Address Detection's last-speaker step needs it (CONTEXT.md).
		// disgo hands ReceiveOpusFrame the SSRC-resolved snowflake; assert each
		// distinct speaker's frame carries exactly that non-zero ID.
		d := newTestInboundDispatcher("g", 8, DiscardMetrics{})
		alice, bob := snowflake.ID(111), snowflake.ID(222)
		_ = d.ReceiveOpusFrame(alice, pkt(1, 0, 10, []byte{0x01}))
		_ = d.ReceiveOpusFrame(bob, pkt(1, 0, 20, []byte{0x02}))

		seen := map[snowflake.ID][]byte{}
		for range 2 {
			f := <-d.inbound()
			if f.UserID == 0 {
				t.Fatalf("frame %x carried zero UserID; speaker attribution lost", f.Opus)
			}
			seen[f.UserID] = f.Opus
		}
		if string(seen[alice]) != "\x01" || string(seen[bob]) != "\x02" {
			t.Fatalf("per-speaker attribution wrong: %v", seen)
		}
	})

	t.Run("unknown SSRC yields zero UserID", func(t *testing.T) {
		d := newTestInboundDispatcher("g", 4, DiscardMetrics{})
		_ = d.ReceiveOpusFrame(0, pkt(1, 0, 999, []byte{0x01})) // disgo passes 0 when SSRC unknown
		got := <-d.inbound()
		if got.UserID != 0 {
			t.Fatalf("got UserID %d want 0", got.UserID)
		}
	})

	t.Run("drop-oldest keeps newest under a full buffer", func(t *testing.T) {
		m := &countingMetrics{}
		d := newTestInboundDispatcher("g", 2, m) // buffer of 2
		// Push 4 without draining: seq 1,2 fill, 3 evicts 1, 4 evicts 2.
		for seq := uint16(1); seq <= 4; seq++ {
			_ = d.ReceiveOpusFrame(1, pkt(seq, uint32(seq), 1, []byte{byte(seq)}))
		}
		var got []byte
		for range 2 {
			got = append(got, (<-d.inbound()).Opus[0])
		}
		if got[0] != 3 || got[1] != 4 {
			t.Fatalf("drop-oldest kept %v want [3 4]", got)
		}
		if m.dropped.Load() != 2 {
			t.Fatalf("dropped count got %d want 2", m.dropped.Load())
		}
	})

	t.Run("Close closes inbound channel and is idempotent", func(t *testing.T) {
		d := newTestInboundDispatcher("g", 4, DiscardMetrics{})
		d.Close()
		d.Close() // must not panic
		if _, ok := <-d.inbound(); ok {
			t.Fatal("inbound channel should be closed")
		}
	})

	t.Run("receive after Close is a safe no-op", func(t *testing.T) {
		m := &countingMetrics{}
		d := newTestInboundDispatcher("g", 4, m)
		_ = d.ReceiveOpusFrame(1, pkt(1, 0, 1, []byte{0x01}))
		d.Close()
		if err := d.ReceiveOpusFrame(1, pkt(10, 0, 1, []byte{0x01})); err != nil {
			t.Fatalf("post-close receive err: %v", err)
		}
		if got := d.deliveredCount(); got != 1 {
			t.Fatalf("deliveredCount after post-close receive = %d, want 1", got)
		}
		if m.seqGaps.Load() != 0 {
			t.Fatalf("post-close receive recorded seqGaps = %d, want 0", m.seqGaps.Load())
		}
	})

	t.Run("deliveredCount counts non-nil non-silence decrypted frames separately from silence", func(t *testing.T) {
		d := newTestInboundDispatcher("g", 1, DiscardMetrics{})
		_ = d.ReceiveOpusFrame(1, nil)
		_ = d.ReceiveOpusFrame(1, pkt(1, 0, 1, []byte{0x01}))
		_ = d.ReceiveOpusFrame(1, pkt(2, 960, 1, []byte{0x02}))
		_ = d.ReceiveOpusFrame(1, pkt(3, 1920, 1, voice.SilenceAudioFrame))
		if got := d.deliveredCount(); got != 2 {
			t.Fatalf("deliveredCount = %d, want 2 (excluding plaintext silence)", got)
		}
		if got := d.silenceCount(); got != 1 {
			t.Fatalf("silenceCount = %d, want 1", got)
		}
	})

	t.Run("RTP sequence gap and reorder tracking per SSRC", func(t *testing.T) {
		m := &countingMetrics{}
		d := newTestInboundDispatcher("g", 32, m)
		alice, bob := snowflake.ID(101), snowflake.ID(202)

		// Consecutive across uint16 wraparound: 0 gaps, 0 reorders.
		for _, seq := range []uint16{65534, 65535, 0, 1} {
			_ = d.ReceiveOpusFrame(alice, pkt(seq, 0, 1001, []byte{0x01}))
		}
		if m.seqGaps.Load() != 0 || m.seqReorder.Load() != 0 {
			t.Fatalf("wraparound consecutive: gaps=%d reorders=%d, want 0/0", m.seqGaps.Load(), m.seqReorder.Load())
		}

		// Forward jump 1 -> 4 skips 2 and 3 (gap = 2).
		_ = d.ReceiveOpusFrame(alice, pkt(4, 0, 1001, []byte{0x01}))
		if m.seqGaps.Load() != 2 || m.seqReorder.Load() != 0 {
			t.Fatalf("after 1->4 jump: gaps=%d reorders=%d, want 2/0", m.seqGaps.Load(), m.seqReorder.Load())
		}

		// Out-of-order late arrival (seq 3) and duplicate (seq 4): 2 reorders,
		// and highest seq stays 4 so seq 5 does not emit a phantom gap.
		_ = d.ReceiveOpusFrame(alice, pkt(3, 0, 1001, []byte{0x01}))
		_ = d.ReceiveOpusFrame(alice, pkt(4, 0, 1001, []byte{0x01}))
		_ = d.ReceiveOpusFrame(alice, pkt(5, 0, 1001, []byte{0x01}))
		if m.seqGaps.Load() != 2 || m.seqReorder.Load() != 2 {
			t.Fatalf("after reorder+dup+next: gaps=%d reorders=%d, want 2/2", m.seqGaps.Load(), m.seqReorder.Load())
		}

		// Wraparound jump 65535 -> 2 on Bob's SSRC skips 0 and 1 (gap = 2).
		_ = d.ReceiveOpusFrame(bob, pkt(65535, 0, 2002, []byte{0x02}))
		_ = d.ReceiveOpusFrame(bob, pkt(2, 0, 2002, []byte{0x02}))
		if m.seqGaps.Load() != 4 || m.seqReorder.Load() != 2 {
			t.Fatalf("after bob wraparound jump: gaps=%d reorders=%d, want 4/2", m.seqGaps.Load(), m.seqReorder.Load())
		}

		// Alice reconnects with a brand-new SSRC and random sequence: 0 new gaps.
		_ = d.ReceiveOpusFrame(alice, pkt(41234, 0, 1999, []byte{0x01}))
		if m.seqGaps.Load() != 4 || m.seqReorder.Load() != 2 {
			t.Fatalf("new SSRC reported phantom gap: gaps=%d reorders=%d, want 4/2", m.seqGaps.Load(), m.seqReorder.Load())
		}

		// CleanupUser clears Alice's SSRCs so a returning stream starts fresh.
		d.CleanupUser(alice)
		_ = d.ReceiveOpusFrame(alice, pkt(500, 0, 1001, []byte{0x01}))
		if m.seqGaps.Load() != 4 || m.seqReorder.Load() != 2 {
			t.Fatalf("post-cleanup restart reported phantom gap: gaps=%d reorders=%d, want 4/2", m.seqGaps.Load(), m.seqReorder.Load())
		}
	})
}

// TestInboundDispatcherCloseRace interleaves a foreign sender goroutine (disgo's
// receiver) with Close, the exact send-on-closed-channel hazard the RWMutex
// guards. Run with -race; it must neither panic nor deadlock.
func TestInboundDispatcherCloseRace(t *testing.T) {
	for range 50 {
		d := newTestInboundDispatcher("g", 8, DiscardMetrics{})

		// Drain consumer so sends mostly succeed.
		drained := make(chan struct{})
		go func() {
			for range d.inbound() {
			}
			close(drained)
		}()

		var senders sync.WaitGroup
		for s := range 4 {
			senders.Add(1)
			go func(ssrc uint32) {
				defer senders.Done()
				for i := range 100 {
					_ = d.ReceiveOpusFrame(snowflake.ID(ssrc), pkt(uint16(i), uint32(i), ssrc, []byte{byte(i)}))
				}
			}(uint32(s))
		}

		time.Sleep(time.Millisecond)
		d.Close()
		senders.Wait()
		<-drained
	}
}
