package browsercall

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/planvoice"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
	"github.com/MrWong99/Glyphoxa/pkg/voice/tts"
	"github.com/MrWong99/Glyphoxa/pkg/voice/vad"
)

type outMsg struct {
	msgType int
	data    []byte
}

// activeCall owns the full-duplex WebSocket voice pipeline of one live Browser
// Planning Call.
type activeCall struct {
	id         uuid.UUID
	tenantID   uuid.UUID
	campaignID uuid.UUID
	threadID   uuid.UUID
	startedAt  time.Time

	conn *websocket.Conn
	log  *slog.Logger

	vadSession  vad.SessionHandle
	recognizer  stt.Recognizer
	synthesizer tts.Synthesizer
	sttProvider string
	ttsProvider string
	voice       tts.Voice
	butlerName  string
	brain       *planvoice.Brain

	meter  *spend.Meter
	ledger *billing.Ledger
	usage  func(ctx context.Context, rows []storage.UsageRow) error

	bargeWindow        time.Duration
	idleTimeout        time.Duration
	keepaliveInterval  time.Duration
	pongWait           time.Duration
	writeTimeout       time.Duration
	usageFlushInterval time.Duration
	now                func() time.Time

	cancel     context.CancelFunc
	done       chan struct{}
	outbound   chan outMsg
	utterances chan []audio.Frame

	lastActivityUnixNano atomic.Int64
	muted                atomic.Bool

	// endMu guards endReason/endMessage/endedAt/finalSnapshot.
	endMu      sync.Mutex
	endReason  EndReason
	endCode    string
	endMessage string
	endedAt    time.Time

	// turnMu coordinates turn lifecycle, state emission, and barge-in so no
	// binary audio chunk from a barged turn can ever be enqueued after its
	// "barge_in" control message.
	//
	// playbackUntil tracks the estimated wall-clock time when the client will
	// finish playing all already-streamed PCM chunks for lastSpokenTurnID: TTS
	// providers stream 5–10x faster than real time, so Butler audio remains
	// audible in the browser long after TTS synthesis returns.
	turnMu           sync.Mutex
	state            CallState
	activeTurnID     string
	speakingTurnID   string
	lastSpokenTurnID string
	playbackUntil    time.Time
	activeTurnCancel context.CancelFunc
	userSpoke        bool

	// workerWG tracks background turn/greeting goroutines so run() drains them
	// cleanly before returning (zero goroutine leaks).
	workerWG sync.WaitGroup
}

func (c *activeCall) snapshot() session.PlanningCall {
	c.endMu.Lock()
	endedAt := c.endedAt
	endCode := c.endCode
	c.endMu.Unlock()

	c.turnMu.Lock()
	st := c.state
	audible := c.audibleTurnIDLocked(c.now()) != ""
	c.turnMu.Unlock()

	pState := session.PlanningStateLive
	activity := session.PlanningActivityIdle
	if !endedAt.IsZero() {
		pState = session.PlanningStateEnded
	} else {
		switch {
		case c.brain != nil && c.brain.Thinking():
			activity = session.PlanningActivityThinking
		case audible || st == StateAnswering:
			activity = session.PlanningActivityAnswering
		case st == StateThinking:
			activity = session.PlanningActivityThinking
		default:
			activity = session.PlanningActivityIdle
		}
	}

	return session.PlanningCall{
		ID:         c.id,
		TenantID:   c.tenantID,
		CampaignID: c.campaignID,
		ThreadID:   c.threadID,
		ChannelID:  BrowserChannelID,
		OpenToAll:  false,
		State:      pState,
		Activity:   activity,
		StartedAt:  c.startedAt,
		EndedAt:    endedAt,
		EndReason:  endCode,
	}
}

func (c *activeCall) markActivity() {
	c.lastActivityUnixNano.Store(c.now().UnixNano())
}

// requestEnd records the first termination reason and cancels the call context.
func (c *activeCall) requestEnd(reason EndReason, statusCode, message string) {
	c.endMu.Lock()
	if c.endReason == "" {
		c.endReason = reason
		c.endCode = cmp.Or(statusCode, string(reason))
		c.endMessage = message
	}
	c.endMu.Unlock()
	c.cancel()
}

// audibleTurnIDLocked returns the turn ID currently audible in the browser
// (either still streaming TTS or within its estimated client playback window).
// Caller holds c.turnMu.
func (c *activeCall) audibleTurnIDLocked(now time.Time) string {
	if c.speakingTurnID != "" {
		return c.speakingTurnID
	}
	if c.lastSpokenTurnID != "" && now.Before(c.playbackUntil) {
		return c.lastSpokenTurnID
	}
	return ""
}

// enqueueMsg pushes an outbound frame onto the bounded writer queue without
// blocking indefinitely. Caller may hold turnMu; requestEnd only acquires endMu
// (lock order turnMu -> endMu) and never spawns an untracked goroutine.
func (c *activeCall) enqueueMsg(msgType int, data []byte) bool {
	select {
	case c.outbound <- outMsg{msgType: msgType, data: data}:
		return true
	default:
		// Slow/stalled consumer: terminate cleanly instead of deadlocking or OOMing.
		c.log.Warn("browsercall: outbound queue full, terminating call", "call_id", c.id)
		c.requestEnd(EndReasonError, "failed: slow client", "connection fell behind")
		return false
	}
}

func (c *activeCall) enqueueJSON(msg serverMessage) bool {
	raw, err := json.Marshal(msg)
	if err != nil {
		return false
	}
	return c.enqueueMsg(websocket.TextMessage, raw)
}

func (c *activeCall) setStateLocked(next CallState) {
	if c.state == next {
		return
	}
	c.state = next
	c.enqueueJSON(serverMessage{Type: "state", State: next})
}

// run drives the WebSocket reader, writer, idle monitor, usage flusher, and
// Butler greeting until the call terminates. Always closes the connection and
// waits for all child goroutines before returning.
func (c *activeCall) run(ctx context.Context) {
	defer close(c.done)
	defer func() {
		if c.vadSession != nil {
			_ = c.vadSession.Close()
		}
	}()

	c.markActivity()
	c.conn.SetReadLimit(MaxBinaryMessageBytes)
	_ = c.conn.SetReadDeadline(time.Now().Add(c.pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(c.pongWait))
	})

	// Start single outbound writer goroutine (includes 25s WS ping keepalive).
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		c.writeLoop(ctx)
	}()

	// Start idle close watchdog goroutine.
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		c.idleLoop(ctx)
	}()

	// Start periodic usage ledger flusher.
	flushDone := make(chan struct{})
	go func() {
		defer close(flushDone)
		c.usageFlushLoop(ctx)
	}()

	// Start FIFO utterance transcriber so back-to-back utterances always
	// transcribe in exact spoken order while still allowing a newer utterance
	// to supersede an in-flight Brain/TTS turn.
	uttDone := make(chan struct{})
	go func() {
		defer close(uttDone)
		c.utteranceLoop(ctx)
	}()

	// Emit initial ready + idle state.
	c.enqueueJSON(serverMessage{
		Type:             "ready",
		ThreadID:         c.threadID.String(),
		ButlerName:       c.butlerName,
		InputSampleRate:  InputSampleRate,
		OutputSampleRate: DefaultOutputSampleRate,
	})
	c.turnMu.Lock()
	c.state = StateIdle
	c.enqueueJSON(serverMessage{Type: "state", State: StateIdle})
	c.turnMu.Unlock()

	// Launch Butler's spoken greeting concurrently with the inbound reader.
	c.workerWG.Add(1)
	go func() {
		defer c.workerWG.Done()
		c.runGreeting(ctx)
	}()

	// Cancel-watcher closes the underlying connection immediately on ctx cancel
	// so ReadMessage unblocks promptly even when the peer is silent.
	closeOnCancelDone := make(chan struct{})
	go func() {
		defer close(closeOnCancelDone)
		<-ctx.Done()
		// Wait briefly for writerDone to emit the terminal "ended" frame before
		// forcing the read deadline to unblock ReadMessage.
		_ = c.conn.SetReadDeadline(time.Now())
	}()

	// Drive inbound WebSocket reads until disconnect or ctx cancel.
	c.readLoop(ctx)

	// Ensure cancellation is propagated to all workers.
	c.requestEnd(EndReasonStopped, session.PlanningEndStopped, "call ended")

	// Cancel any active turn immediately.
	c.turnMu.Lock()
	cancelTurn := c.activeTurnCancel
	c.activeTurnCancel = nil
	c.activeTurnID = ""
	c.speakingTurnID = ""
	c.lastSpokenTurnID = ""
	c.playbackUntil = time.Time{}
	c.turnMu.Unlock()
	if cancelTurn != nil {
		cancelTurn()
	}

	// Wait for all turn/greeting goroutines, transcriber, writer, idle, and flusher to exit.
	<-uttDone
	c.workerWG.Wait()
	<-idleDone
	<-flushDone
	<-writerDone
	<-closeOnCancelDone

	_ = c.conn.Close()

	// Final detached usage flush.
	c.flushUsage(context.Background())

	c.endMu.Lock()
	if c.endedAt.IsZero() {
		c.endedAt = c.now()
	}
	c.endMu.Unlock()
}

func (c *activeCall) writeLoop(ctx context.Context) {
	ticker := time.NewTicker(c.keepaliveInterval)
	defer ticker.Stop()

	writeFrame := func(m outMsg) bool {
		_ = c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout))
		if err := c.conn.WriteMessage(m.msgType, m.data); err != nil {
			c.requestEnd(EndReasonStopped, session.PlanningEndStopped, "connection closed")
			return false
		}
		return true
	}

	for {
		select {
		case <-ctx.Done():
			c.sendTerminalEnded()
			return
		case m := <-c.outbound:
			if !writeFrame(m) {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				c.requestEnd(EndReasonStopped, session.PlanningEndStopped, "keepalive failed")
				return
			}
		}
	}
}

func (c *activeCall) sendTerminalEnded() {
	c.endMu.Lock()
	reason := cmp.Or(c.endReason, EndReasonStopped)
	msg := c.endMessage
	c.endMu.Unlock()

	raw, err := json.Marshal(serverMessage{
		Type:    "ended",
		Reason:  reason,
		Message: msg,
	})
	if err == nil {
		_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = c.conn.WriteMessage(websocket.TextMessage, raw)
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = c.conn.WriteMessage(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, string(reason)))
}

func (c *activeCall) idleLoop(ctx context.Context) {
	if c.idleTimeout <= 0 {
		return
	}
	checkEvery := min(max(c.idleTimeout/4, 20*time.Millisecond), 15*time.Second)
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			last := time.Unix(0, c.lastActivityUnixNano.Load())
			if c.now().Sub(last) >= c.idleTimeout {
				c.requestEnd(EndReasonIdleNoAudio, "idle_no_audio: planning call ended after inactivity", "Planning call ended after inactivity")
				return
			}
		}
	}
}

func (c *activeCall) usageFlushLoop(ctx context.Context) {
	if c.ledger == nil || c.usage == nil || c.usageFlushInterval <= 0 {
		return
	}
	t := time.NewTicker(c.usageFlushInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.flushUsage(context.WithoutCancel(ctx))
		}
	}
}

func (c *activeCall) flushUsage(base context.Context) {
	if c.ledger == nil || c.usage == nil {
		return
	}
	ctx, cancel := context.WithTimeout(base, 10*time.Second)
	defer cancel()
	if err := c.ledger.Flush(ctx, c.usage); err != nil {
		c.log.Warn("browsercall: flush usage ledger failed", "call_id", c.id, "err", err)
	}
}

func (c *activeCall) readLoop(ctx context.Context) {
	var (
		pcmRemainder []byte
		preRoll      = make([]audio.Frame, 0, preRollFrames)
		uttFrames    []audio.Frame
		inSpeech     bool
		voicingOnset time.Time
	)

	resetSpeech := func(flush bool) {
		if flush && inSpeech && len(uttFrames) > 0 {
			frames := uttFrames
			uttFrames = nil
			inSpeech = false
			voicingOnset = time.Time{}
			c.dispatchUtterance(ctx, frames)
		} else {
			uttFrames = nil
			inSpeech = false
			voicingOnset = time.Time{}
		}
		preRoll = preRoll[:0]
		pcmRemainder = pcmRemainder[:0]
		if c.vadSession != nil {
			c.vadSession.Reset()
		}
	}

	processFrame := func(frame audio.Frame) {
		evt, err := c.vadSession.ProcessFrame(frame)
		if err != nil {
			c.log.Warn("browsercall: vad process error", "call_id", c.id, "err", err)
			return
		}
		now := c.now()

		switch evt.Type {
		case vad.VADSpeechStart:
			c.markActivity()
			inSpeech = true
			voicingOnset = now
			uttFrames = make([]audio.Frame, 0, len(preRoll)+32)
			uttFrames = append(uttFrames, preRoll...)
			uttFrames = append(uttFrames, frame)
			preRoll = preRoll[:0]

			c.turnMu.Lock()
			if c.audibleTurnIDLocked(now) == "" && c.state != StateThinking && c.state != StateAnswering {
				c.setStateLocked(StateListening)
			}
			c.turnMu.Unlock()

		case vad.VADSpeechContinue, vad.VADVoicingResumed:
			c.markActivity()
			if inSpeech {
				uttFrames = append(uttFrames, frame)
			}
			if evt.Type == vad.VADVoicingResumed && voicingOnset.IsZero() {
				voicingOnset = now
			}
			// ADR-0074 600 ms barge-in confirm window: only cancels when Butler
			// is audibly answering (speakingTurnID != "").
			if !voicingOnset.IsZero() && now.Sub(voicingOnset) >= c.bargeWindow {
				c.triggerBargeIn(StateListening)
			}
			if len(uttFrames)*InputFrameBytes >= MaxUtteranceBytes {
				frames := uttFrames
				uttFrames = nil
				inSpeech = false
				voicingOnset = time.Time{}
				c.dispatchUtterance(ctx, frames)
			}

		case vad.VADVoicingStopped:
			// Disarm barge-in immediately on provisional voicing pause (#431) so
			// soft-overlaps shorter than 600 ms never cancel Butler.
			voicingOnset = time.Time{}
			if inSpeech {
				uttFrames = append(uttFrames, frame)
			}

		case vad.VADSpeechEnd:
			voicingOnset = time.Time{}
			if inSpeech {
				uttFrames = append(uttFrames, frame)
				frames := uttFrames
				uttFrames = nil
				inSpeech = false
				c.dispatchUtterance(ctx, frames)
			}

		case vad.VADSilence:
			voicingOnset = time.Time{}
			if len(preRoll) == preRollFrames {
				copy(preRoll, preRoll[1:])
				preRoll[preRollFrames-1] = frame
			} else {
				preRoll = append(preRoll, frame)
			}
		}
	}

	for {
		if ctx.Err() != nil {
			return
		}
		msgType, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(c.pongWait))

		switch msgType {
		case websocket.TextMessage:
			if len(data) > MaxTextMessageBytes {
				c.enqueueJSON(serverMessage{Type: "error", Code: "invalid_message", Message: "control message too large"})
				continue
			}
			var msg clientMessage
			if err := json.Unmarshal(data, &msg); err != nil {
				c.enqueueJSON(serverMessage{Type: "error", Code: "invalid_json", Message: "invalid control message"})
				continue
			}
			switch msg.Type {
			case "ping":
				c.enqueueJSON(serverMessage{Type: "pong"})
			case "mute":
				c.muted.Store(msg.Muted)
				if msg.Muted {
					hadSpeech := inSpeech
					resetSpeech(true)
					if hadSpeech {
						c.turnMu.Lock()
						if c.state == StateListening {
							c.setStateLocked(StateIdle)
						}
						c.turnMu.Unlock()
					}
				}
			case "barge_in":
				c.markActivity()
				c.triggerBargeIn(StateIdle)
			case "stop":
				c.requestEnd(EndReasonStopped, session.PlanningEndStopped, "stopped by user")
				return
			default:
				c.enqueueJSON(serverMessage{Type: "error", Code: "unknown_type", Message: fmt.Sprintf("unknown message type %q", msg.Type)})
			}

		case websocket.BinaryMessage:
			if c.muted.Load() || len(data) == 0 {
				continue
			}
			pcmRemainder = append(pcmRemainder, data...)
			for len(pcmRemainder) >= InputFrameBytes {
				samples := make([]int16, InputFrameSamples)
				for i := range InputFrameSamples {
					samples[i] = int16(binary.LittleEndian.Uint16(pcmRemainder[i*2 : i*2+2]))
				}
				frame, err := audio.NewFrame(samples, InputSampleRate, InputFrameMs)
				if err == nil {
					processFrame(frame)
				}
				pcmRemainder = pcmRemainder[InputFrameBytes:]
			}
			// Compact backing array periodically so remainder does not retain old slabs.
			if len(pcmRemainder) == 0 {
				pcmRemainder = pcmRemainder[:0]
			}
		}
	}
}

// triggerBargeIn cancels an audibly answering Butler turn (including audio
// still playing out in the client's playback buffer after faster-than-realtime
// TTS streaming) and notifies the client immediately so it flushes playback.
func (c *activeCall) triggerBargeIn(nextState CallState) {
	c.turnMu.Lock()
	tid := c.audibleTurnIDLocked(c.now())
	if tid == "" {
		c.turnMu.Unlock()
		return
	}
	cancel := c.activeTurnCancel
	c.speakingTurnID = ""
	c.lastSpokenTurnID = ""
	c.playbackUntil = time.Time{}
	c.activeTurnID = ""
	c.activeTurnCancel = nil
	c.enqueueJSON(serverMessage{Type: "barge_in", TurnID: tid})
	c.setStateLocked(nextState)
	c.turnMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (c *activeCall) runGreeting(ctx context.Context) {
	if c.brain == nil || ctx.Err() != nil {
		return
	}
	greeting := strings.TrimSpace(c.brain.Greeting(ctx))
	if greeting == "" || ctx.Err() != nil {
		return
	}

	turnID := uuid.NewString()
	turnCtx, turnCancel := context.WithCancel(ctx)
	c.turnMu.Lock()
	if c.userSpoke || c.activeTurnID != "" {
		c.turnMu.Unlock()
		turnCancel()
		return
	}
	c.activeTurnID = turnID
	c.activeTurnCancel = turnCancel
	c.turnMu.Unlock()

	defer func() {
		turnCancel()
		c.turnMu.Lock()
		if c.activeTurnID == turnID {
			c.activeTurnID = ""
			c.speakingTurnID = ""
			c.activeTurnCancel = nil
			if c.state == StateAnswering {
				c.setStateLocked(StateIdle)
			}
		}
		c.turnMu.Unlock()
	}()

	var sb sentenceBuffer
	sentences := sb.Push(greeting)
	if tail := sb.Flush(); tail != "" {
		sentences = append(sentences, tail)
	}
	if len(sentences) == 0 {
		return
	}

	audioStarted := false
	greetedMarked := false
	for _, sent := range sentences {
		if turnCtx.Err() != nil {
			return
		}
		started, err := c.synthesizeAndStreamSentence(turnCtx, turnID, sent, audioStarted)
		if started {
			audioStarted = true
			if !greetedMarked {
				greetedMarked = true
				c.brain.MarkGreeted()
			}
		}
		if err != nil {
			if turnCtx.Err() == nil {
				c.log.Warn("browsercall: greeting TTS failed", "call_id", c.id, "err", err)
			}
			return
		}
	}

	c.turnMu.Lock()
	stillActive := c.activeTurnID == turnID && turnCtx.Err() == nil
	if stillActive {
		if audioStarted {
			c.enqueueJSON(serverMessage{Type: "audio_end", TurnID: turnID})
		}
		c.enqueueJSON(serverMessage{
			Type:  "transcript",
			Role:  "assistant",
			Text:  greeting,
			Final: boolPtr(true),
		})
		c.speakingTurnID = ""
		c.activeTurnID = ""
		c.activeTurnCancel = nil
		c.setStateLocked(StateIdle)
	}
	c.turnMu.Unlock()
}

func (c *activeCall) dispatchUtterance(ctx context.Context, frames []audio.Frame) {
	if len(frames) == 0 || ctx.Err() != nil {
		return
	}
	select {
	case c.utterances <- frames:
	case <-ctx.Done():
	default:
		c.log.Warn("browsercall: utterance queue full, dropping stale utterance", "call_id", c.id)
	}
}

func (c *activeCall) utteranceLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case frames := <-c.utterances:
			c.transcribeAndStartTurn(ctx, frames)
		}
	}
}

func (c *activeCall) transcribeAndStartTurn(ctx context.Context, frames []audio.Frame) {
	if ctx.Err() != nil {
		return
	}

	sttCtx, cancelSTT := context.WithTimeout(ctx, 30*time.Second)
	tr, err := c.recognizer.Transcribe(sttCtx, frames)
	cancelSTT()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		c.log.Warn("browsercall: STT transcribe failed", "call_id", c.id, "provider", c.sttProvider, "err", err)
		c.enqueueJSON(serverMessage{Type: "error", Code: "stt_failed", Message: "speech transcription failed"})
		c.turnMu.Lock()
		if c.state == StateListening {
			c.setStateLocked(StateIdle)
		}
		c.turnMu.Unlock()
		return
	}

	dur := time.Duration(len(frames)*InputFrameMs) * time.Millisecond
	c.recordSTTUsage(dur)

	text := strings.TrimSpace(tr.Text)
	if text == "" {
		c.turnMu.Lock()
		if c.state == StateListening {
			c.setStateLocked(StateIdle)
		}
		c.turnMu.Unlock()
		return
	}

	c.markActivity()
	c.enqueueJSON(serverMessage{
		Type:  "transcript",
		Role:  "user",
		Text:  text,
		Final: boolPtr(true),
	})

	// Supersede any prior pending/greeting/active turn cleanly so Brain merges
	// multi-breath utterances and only one Butler turn ever speaks at a time.
	turnID := uuid.NewString()
	turnCtx, turnCancel := context.WithCancel(ctx)
	c.turnMu.Lock()
	c.userSpoke = true
	prevCancel := c.activeTurnCancel
	prevAudible := c.audibleTurnIDLocked(c.now())
	c.activeTurnID = turnID
	c.speakingTurnID = ""
	c.lastSpokenTurnID = ""
	c.playbackUntil = time.Time{}
	c.activeTurnCancel = turnCancel
	if prevAudible != "" {
		c.enqueueJSON(serverMessage{Type: "barge_in", TurnID: prevAudible})
	}
	c.setStateLocked(StateThinking)
	c.turnMu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}

	c.workerWG.Add(1)
	go func() {
		defer c.workerWG.Done()
		c.runTurn(turnCtx, turnCancel, turnID, text)
	}()
}

func (c *activeCall) runTurn(turnCtx context.Context, turnCancel context.CancelFunc, turnID, text string) {
	defer func() {
		turnCancel()
		c.turnMu.Lock()
		if c.activeTurnID == turnID {
			c.activeTurnID = ""
			c.speakingTurnID = ""
			c.activeTurnCancel = nil
			if c.state == StateThinking || c.state == StateAnswering {
				c.setStateLocked(StateIdle)
			}
		}
		c.turnMu.Unlock()
	}()

	// Pipeline Brain.GenerateStream -> sentence splitter -> sentence TTS streamer.
	sentences := make(chan string, 16)
	type genResult struct {
		full string
		err  error
	}
	genDone := make(chan genResult, 1)

	go func() {
		defer close(sentences)
		var (
			sb     sentenceBuffer
			accum  strings.Builder
			stream = func(delta string) error {
				if turnCtx.Err() != nil {
					return turnCtx.Err()
				}
				accum.WriteString(delta)
				for _, sent := range sb.Push(delta) {
					select {
					case sentences <- sent:
					case <-turnCtx.Done():
						return turnCtx.Err()
					}
				}
				return nil
			}
		)
		full, gErr := c.brain.GenerateStream(turnCtx, []llm.Message{{Role: llm.RoleUser, Text: text}}, stream)
		if gErr == nil && turnCtx.Err() == nil {
			if tail := sb.Flush(); tail != "" {
				select {
				case sentences <- tail:
				case <-turnCtx.Done():
				}
			}
		}
		if full == "" {
			full = strings.TrimSpace(accum.String())
		}
		genDone <- genResult{full: strings.TrimSpace(full), err: gErr}
	}()

	audioStarted := false
	var deliveredParts []string
	for sent := range sentences {
		if turnCtx.Err() != nil {
			break
		}
		cleaned := cleanForSpeech(sent)
		if cleaned == "" {
			continue
		}
		started, sErr := c.synthesizeAndStreamSentence(turnCtx, turnID, cleaned, audioStarted)
		if started {
			audioStarted = true
		}
		if sErr != nil {
			if turnCtx.Err() == nil {
				c.log.Warn("browsercall: sentence TTS failed", "call_id", c.id, "provider", c.ttsProvider, "err", sErr)
				c.enqueueJSON(serverMessage{Type: "error", Code: "tts_failed", Message: "speech synthesis failed"})
			}
			turnCancel()
			break
		}
		deliveredParts = append(deliveredParts, sent)
	}

	res := <-genDone
	if res.err != nil && turnCtx.Err() == nil {
		c.log.Warn("browsercall: butler turn failed", "call_id", c.id, "err", res.err)
		c.enqueueJSON(serverMessage{Type: "error", Code: "llm_failed", Message: "butler reply failed"})
		return
	}

	finalText := res.full
	if finalText == "" && len(deliveredParts) > 0 {
		finalText = strings.TrimSpace(strings.Join(deliveredParts, " "))
	}

	c.turnMu.Lock()
	stillActive := c.activeTurnID == turnID && turnCtx.Err() == nil
	if stillActive {
		if audioStarted {
			c.enqueueJSON(serverMessage{Type: "audio_end", TurnID: turnID})
		}
		if finalText != "" {
			c.enqueueJSON(serverMessage{
				Type:  "transcript",
				Role:  "assistant",
				Text:  finalText,
				Final: boolPtr(true),
			})
		}
		c.speakingTurnID = ""
		c.activeTurnID = ""
		c.activeTurnCancel = nil
		c.setStateLocked(StateIdle)
	}
	c.turnMu.Unlock()
}

func (c *activeCall) synthesizeAndStreamSentence(
	turnCtx context.Context,
	turnID string,
	sentence string,
	alreadyStarted bool,
) (audioStarted bool, err error) {
	audioStarted = alreadyStarted
	if turnCtx.Err() != nil {
		return audioStarted, turnCtx.Err()
	}

	ch, err := c.synthesizer.Synthesize(turnCtx, tts.SynthesizeRequest{
		Sentence: sentence,
		Voice:    c.voice,
	})
	if err != nil {
		return audioStarted, err
	}

	c.recordTTSUsage(utf8.RuneCountInString(sentence))

	for chunk := range ch {
		if turnCtx.Err() != nil {
			return audioStarted, turnCtx.Err()
		}
		if chunk.Err != nil {
			return audioStarted, chunk.Err
		}
		if len(chunk.PCM) == 0 {
			continue
		}
		sr := cmp.Or(chunk.SampleRate, DefaultOutputSampleRate)
		channels := cmp.Or(chunk.Channels, 1)

		c.turnMu.Lock()
		if c.activeTurnID != turnID || turnCtx.Err() != nil {
			c.turnMu.Unlock()
			return audioStarted, context.Canceled
		}
		if !audioStarted {
			c.speakingTurnID = turnID
			c.setStateLocked(StateAnswering)
			c.enqueueJSON(serverMessage{
				Type:       "audio_start",
				TurnID:     turnID,
				SampleRate: sr,
				Channels:   channels,
			})
			audioStarted = true
		}
		pcmCopy := append([]byte(nil), chunk.PCM...)
		ok := c.enqueueMsg(websocket.BinaryMessage, pcmCopy)
		if ok {
			bytesPerSample := 2 * channels
			if bytesPerSample > 0 && sr > 0 {
				samples := len(pcmCopy) / bytesPerSample
				chunkDur := time.Duration(samples) * time.Second / time.Duration(sr)
				now := c.now()
				if c.playbackUntil.Before(now) {
					c.playbackUntil = now
				}
				c.playbackUntil = c.playbackUntil.Add(chunkDur)
				c.lastSpokenTurnID = turnID
			}
		}
		c.turnMu.Unlock()
		if !ok {
			return audioStarted, errors.New("outbound queue overflow")
		}
	}

	if err := turnCtx.Err(); err != nil {
		return audioStarted, err
	}
	return audioStarted, nil
}

func (c *activeCall) recordSTTUsage(d time.Duration) {
	if d <= 0 {
		return
	}
	prov := observe.Provider(c.sttProvider)
	if c.meter != nil {
		c.meter.STTAudioSeconds(prov, d)
	}
	if c.ledger != nil {
		c.ledger.STTAudioSeconds(prov, d)
	}
}

func (c *activeCall) recordTTSUsage(chars int) {
	if chars <= 0 {
		return
	}
	prov := observe.Provider(c.ttsProvider)
	model := ttsModelLabel(c.ttsProvider, c.voice)
	if c.meter != nil {
		c.meter.TTSCharacters(prov, model, chars)
	}
	if c.ledger != nil {
		c.ledger.TTSCharacters(prov, model, chars)
	}
}

// mapBrainEndReason maps planvoice.Brain's terminal end reason onto the
// browser WebSocket EndReason taxonomy.
func mapBrainEndReason(reason string) (EndReason, string) {
	switch {
	case strings.HasPrefix(reason, "allowance_exhausted"),
		strings.HasPrefix(reason, "platform_budget_exhausted"),
		strings.HasPrefix(reason, "spend_cap"):
		return EndReasonSpendCap, reason
	default:
		return EndReasonError, reason
	}
}
