package voice

import (
	"bytes"
	"sync"
	"sync/atomic"
	"time"

	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

// rtpClockHz is the 48kHz clock the Discord voice RTP timestamp is sampled at;
// dividing a per-stream timestamp delta by it yields wall-clock duration.
const rtpClockHz = 48000

// maxTrackedSSRCs bounds the per-SSRC sequence tracker so long-lived sessions
// with unmapped SSRCs (userID == 0, which CleanupUser never prunes) cannot
// accumulate unbounded map entries.
const maxTrackedSSRCs = 256

// Frame is one inbound Opus packet tagged with its speaker, the unit a Session
// hands STT. disgo resolves the RTP SSRC to a Discord User ID for us. Audio on
// an SSRC not yet mapped (it arrived before the speaking event) never reaches
// here as speech under DAVE: the transport decrypts it as User 0, which has no
// MLS sender, so [keepaliveUDPConn.ReadPacket] fails and the packet is dropped.
// Only what DAVE lets through in plaintext — the Opus silence frame, or any
// frame once the call is downgraded to transport-only — arrives with a zero
// UserID, and it is passed through rather than buffered (latency budget).
type Frame struct {
	// UserID is the speaking Discord User, or zero if the SSRC is not yet known
	// (see the type doc for when that can happen).
	UserID snowflake.ID
	// Opus is the raw Opus payload for one ~20ms window.
	Opus []byte
	// PTS is the presentation timestamp relative to the first frame seen from
	// this UserID, derived from the RTP timestamp. It is per-speaker, not
	// session-global, and resets if a speaker's SSRC changes.
	PTS time.Duration
	// Silence is true when the packet is Discord's Opus silence frame.
	Silence bool
}

// inboundDispatcher implements disgo's voice.OpusFrameReceiver. disgo runs a
// receiver goroutine — which we do not own — that calls ReceiveOpusFrame; on
// [Session.Close], disgo cancels and then calls our Close. Because a receive
// can be in flight when Close runs, we guard the channel with an RWMutex:
// senders hold the read lock and check closed, Close takes the write lock so it
// waits out in-flight sends before closing the channel. This is the only safe
// way to close a channel a foreign goroutine still sends to.
type inboundDispatcher struct {
	guild   string
	metrics MetricsRecorder

	frames chan Frame

	mu     sync.RWMutex
	closed bool

	// basePTS tracks the first RTP timestamp seen per speaker so PTS is
	// per-stream relative; seqBySSRC tracks the highest RTP sequence seen per
	// SSRC for loss/reorder measurement (#688). Both are guarded by ptsMu,
	// independent of the channel lock.
	ptsMu     sync.Mutex
	basePTS   map[snowflake.ID]uint32
	seqBySSRC map[uint32]rtpSeqState

	// delivered counts non-silence decrypted Opus frames handed to
	// ReceiveOpusFrame while open; silence counts plaintext Opus silence frames
	// (0xF8FFFE), which DAVE passes through unencrypted. Separating them lets
	// the media watchdog detect persistent DAVE desync even when Discord's SFU
	// injects plaintext silence frames between undecryptable utterances (#688).
	delivered atomic.Uint64
	silence   atomic.Uint64
}

type rtpSeqState struct {
	lastSeq uint16
	userID  snowflake.ID
}

func newInboundDispatcher(guild string, bufferSize int, metrics MetricsRecorder) *inboundDispatcher {
	return &inboundDispatcher{
		guild:     guild,
		metrics:   metrics,
		frames:    make(chan Frame, bufferSize),
		basePTS:   make(map[snowflake.ID]uint32),
		seqBySSRC: make(map[uint32]rtpSeqState),
	}
}

// deliveredCount returns the total non-silence decrypted frames delivered to
// this dispatcher so far.
func (d *inboundDispatcher) deliveredCount() uint64 { return d.delivered.Load() }

// silenceCount returns the total Opus silence frames (0xF8FFFE) delivered to
// this dispatcher so far.
func (d *inboundDispatcher) silenceCount() uint64 { return d.silence.Load() }

// inbound exposes the receive end as the package's read-only channel.
func (d *inboundDispatcher) inbound() <-chan Frame { return d.frames }

// ReceiveOpusFrame is called by disgo's receiver goroutine for every inbound
// packet. It applies a drop-oldest policy: when the buffer is full it discards
// the oldest queued frame to make room, favouring recency for VAD/STT.
func (d *inboundDispatcher) ReceiveOpusFrame(userID snowflake.ID, packet *voice.Packet) error {
	if packet == nil {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return nil
	}

	isSilence := bytes.Equal(packet.Opus, voice.SilenceAudioFrame)
	if isSilence {
		d.silence.Add(1)
	} else {
		d.delivered.Add(1)
	}
	d.trackSeq(userID, packet.SSRC, packet.Sequence)

	frame := Frame{
		UserID:  userID,
		Opus:    bytes.Clone(packet.Opus), // disgo reuses its receive buffer
		PTS:     d.pts(userID, packet.Timestamp),
		Silence: isSilence,
	}
	d.send(frame)
	return nil
}

// trackSeq compares seq against the highest RTP sequence seen on ssrc
// (RFC 3550: sequence numbers are per-SSRC, so a speaker reconnecting with a
// new SSRC starts cleanly) and records missing-packet gaps or out-of-order /
// duplicate packets via [MetricsRecorder.InboundRTPSeqGap] (#688).
func (d *inboundDispatcher) trackSeq(userID snowflake.ID, ssrc uint32, seq uint16) {
	var (
		gap     int
		reorder bool
	)
	d.ptsMu.Lock()
	prev, ok := d.seqBySSRC[ssrc]
	if !ok {
		if len(d.seqBySSRC) >= maxTrackedSSRCs {
			clear(d.seqBySSRC)
		}
		d.seqBySSRC[ssrc] = rtpSeqState{lastSeq: seq, userID: userID}
	} else {
		if userID != 0 && prev.userID == 0 {
			prev.userID = userID
		}
		diff := int16(seq - prev.lastSeq)
		switch {
		case diff == 1:
			prev.lastSeq = seq
		case diff > 1:
			gap = int(diff) - 1
			prev.lastSeq = seq
		default: // diff <= 0: duplicate (0) or out-of-order (< 0)
			reorder = true
			// Keep prev.lastSeq at the highest seen sequence so the next
			// in-order packet does not report a second phantom gap.
		}
		d.seqBySSRC[ssrc] = prev
	}
	d.ptsMu.Unlock()

	if gap > 0 {
		d.metrics.InboundRTPSeqGap(d.guild, false, gap)
	} else if reorder {
		d.metrics.InboundRTPSeqGap(d.guild, true, 1)
	}
}

// send enqueues frame, dropping the oldest queued frame if the buffer is full.
// The caller holds the read lock, so the channel cannot be closed underneath us
// and the drain-then-resend dance is safe.
func (d *inboundDispatcher) send(frame Frame) {
	select {
	case d.frames <- frame:
		return
	default:
	}
	// Buffer full: drop the oldest, then enqueue. Both ops may still lose a race
	// with a fast consumer, so re-try the send and only count a real drop.
	select {
	case <-d.frames:
		d.metrics.InboundFramesDropped(d.guild, 1)
	default:
	}
	select {
	case d.frames <- frame:
	default:
		// Consumer refilled the buffer between our drop and resend; drop the new
		// frame rather than block disgo's receiver goroutine.
		d.metrics.InboundFramesDropped(d.guild, 1)
	}
}

// pts returns the presentation timestamp for a packet relative to the first one
// seen from userID. The RTP timestamp starts at a random offset and wraps
// uint32, so absolute values are meaningless; per-stream relative deltas are
// not. Unsigned subtraction makes wrap-around handle itself.
func (d *inboundDispatcher) pts(userID snowflake.ID, ts uint32) time.Duration {
	d.ptsMu.Lock()
	defer d.ptsMu.Unlock()
	base, ok := d.basePTS[userID]
	if !ok {
		d.basePTS[userID] = ts
		return 0
	}
	delta := ts - base
	return time.Duration(delta) * time.Second / rtpClockHz
}

// CleanupUser drops per-speaker state when disgo reports a user left, so a
// returning user's PTS and RTP sequence tracking restart cleanly.
func (d *inboundDispatcher) CleanupUser(userID snowflake.ID) {
	d.ptsMu.Lock()
	delete(d.basePTS, userID)
	if userID != 0 {
		for ssrc, st := range d.seqBySSRC {
			if st.userID == userID {
				delete(d.seqBySSRC, ssrc)
			}
		}
	}
	d.ptsMu.Unlock()
}

// Close is called by disgo when the receiver tears down. It takes the write
// lock to wait out any in-flight ReceiveOpusFrame, then closes the channel
// exactly once so a [Session]'s Inbound consumer observes a clean end.
func (d *inboundDispatcher) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.closed = true
	close(d.frames)
}
