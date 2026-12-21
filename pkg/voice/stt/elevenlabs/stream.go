package elevenlabs

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/safego"
	"github.com/MrWong99/Glyphoxa/pkg/voice/stt"
)

// Compile-time assertion: the ElevenLabs [Client] is a streaming recognizer in
// addition to the batch [stt.Recognizer] it already implements. The batch
// files (elevenlabs.go, transcribe.go) are untouched — same key, base URL, and
// ProviderID cover both surfaces (ADR-0004).
var _ stt.StreamingRecognizer = (*Client)(nil)

const (
	// StreamModel is the ElevenLabs Scribe v2 Realtime model — the websocket
	// sibling of the batch [Model] ("scribe_v2"). Only a live run can prove
	// this identifier against the provider.
	StreamModel = "scribe_v2_realtime"

	// AudioFormatPCM16000 is the realtime `audio_format` value for raw
	// little-endian signed-16-bit PCM at 16 kHz mono — the format [audio.Frame]
	// already carries, so no re-encoding is needed.
	AudioFormatPCM16000 = "pcm_16000"

	// streamPath is the realtime websocket endpoint path.
	streamPath = "/v1/speech-to-text/realtime"

	// supportedSampleRate is the only PCM rate the v1 realtime adapter accepts;
	// it matches audio_format=pcm_16000.
	supportedSampleRate = 16000

	// minChunkMs is the minimum audio duration aggregated into one
	// input_audio_chunk. ElevenLabs recommends 0.1–1s chunks; sending smaller
	// buffers adds websocket framing overhead for no benefit. Send flushes the
	// aggregation buffer the moment it crosses this threshold (no timers).
	minChunkMs = 100

	// writeQueueLen bounds the write pump's inbound queue. Send/Commit are
	// non-blocking: once the queue is full they surface a *stt.StreamError
	// instead of blocking the audio pump.
	writeQueueLen = 64

	// defaultPingInterval is how often the write pump sends a websocket ping. The
	// ping is DEAD-PEER DETECTION only (its pong refreshes the read deadline): the
	// provider does not count it as client activity, see defaultIdleKeepalive.
	defaultPingInterval = 20 * time.Second

	// defaultIdleKeepalive is how long the write pump lets the socket sit without a
	// client TEXT message before it sends an empty input_audio_chunk. The provider
	// closes a realtime session 15 s after the last client message (close 1000, no
	// frame; not configurable), and neither websocket pings nor
	// keepalive_interval_ms move that clock — measured live 2026-11-22, ADR-0042
	// amendment. An empty chunk (no audio, commit false) does, bills nothing, and
	// adds nothing to the next commit. 5 s leaves two retries inside the window.
	defaultIdleKeepalive = 5 * time.Second

	// writeWait bounds a single websocket write (frame or control).
	writeWait = 10 * time.Second

	// pongWait is the read deadline; it is refreshed on every message and pong.
	// Generously larger than defaultPingInterval so a healthy peer never trips it.
	pongWait = 60 * time.Second

	// msgInputAudioChunk is the sole client->server message type.
	msgInputAudioChunk = "input_audio_chunk"
)

// server->client message types.
const (
	msgSessionStarted    = "session_started"
	msgPartialTranscript = "partial_transcript"
	msgCommitted         = "committed_transcript"
	msgInsufficientAudio = "insufficient_audio_activity"
	// msgInvalidRequest answers a session configuration the provider refuses; it
	// arrives INSTEAD of session_started (see fatalErrorCodes, keytermsRefused).
	msgInvalidRequest = "invalid_request"
)

// Provider error-frame classification. A frame's message_type decides how it is
// routed (see routeErrorFrame):
//
//   - droppableErrorCodes are recoverable but NOT tied to a commit (a rejected
//     chunk or a transient throttle), so they are logged and dropped rather than
//     misattributed to whichever commit happens to be pending.
//   - fatalErrorCodes kill the session; every pending commit resolves with the
//     frame's code.
//
// There is no "commit failed, session lives" class. commit_throttled was modelled
// that way until it was measured (2026-11-22, ADR-0042 amendment): the frame reads
// "Session closed: only 0.00s of uncommitted audio. You need at least 0.3s…" and
// the provider closes the socket right after it.
//
// An unrecognized message_type carrying an error payload is treated as fatal
// (safe default); one with no error payload is an unknown benign frame (e.g. a
// future language_detection frame) and is ignored like a malformed frame.
var (
	droppableErrorCodes = map[string]bool{
		// rate_limited is treated as not-commit-scoped: the provider docs do not
		// tie it to a specific commit, so dropping it avoids misattribution.
		"rate_limited":        true,
		"chunk_size_exceeded": true,
		"input_error":         true,
	}
	fatalErrorCodes = map[string]bool{
		"error":                       true,
		"auth_error":                  true,
		"quota_exceeded":              true,
		"unaccepted_terms":            true,
		"queue_overflow":              true,
		"resource_exhausted":          true,
		"session_time_limit_exceeded": true,
		"transcriber_error":           true,
		"commit_throttled":            true,
		// invalid_request answers a configuration the provider refuses — measured
		// 2026-11-22 with a 51st keyterm: it arrives INSTEAD of session_started and
		// the session never starts (ADR-0042 amendment, #701). A session that
		// carried keyterms never gets here for it: see stream.keytermsRefused.
		msgInvalidRequest: true,
	}
)

// OpenStream implements [stt.StreamingRecognizer]. It dials a fresh Scribe v2
// Realtime session honoring ADR-0042: manual commit strategy, sample rate
// declared, key drawn from the same ElevenLabs Provider Config as the batch
// adapter.
func (c *Client) OpenStream(ctx context.Context, cfg stt.StreamConfig) (stt.Stream, error) {
	return c.openStream(ctx, cfg, streamTimings{ping: defaultPingInterval, idleKeepalive: defaultIdleKeepalive})
}

// streamTimings are the write pump's two clocks: the websocket ping interval and
// the idle window after which it sends an empty chunk to keep the session open.
type streamTimings struct {
	ping          time.Duration
	idleKeepalive time.Duration
}

// openStream is OpenStream with the pump timings injected, so internal tests can
// shorten them without exporting a knob.
func (c *Client) openStream(ctx context.Context, cfg stt.StreamConfig, timings streamTimings) (stt.Stream, error) {
	if cfg.SampleRate != supportedSampleRate {
		return nil, fmt.Errorf("elevenlabs.OpenStream: unsupported sample rate %d (only %d supported)", cfg.SampleRate, supportedSampleRate)
	}
	if c.apiKey == "" {
		// Durable, like a rejected key: auth_error makes the stream manager wait at
		// its backoff cap rather than retry a dial that cannot succeed.
		return nil, &stt.StreamError{Code: "auth_error", Fatal: true,
			Err: fmt.Errorf("elevenlabs.OpenStream: missing API key (set %s or pass it to New)", APIKeyEnv)}
	}

	keyterms := c.liveKeyterms(Keyterms(cfg.Terms))
	u, err := streamURL(c.baseURL, cfg.Language, keyterms)
	if err != nil {
		return nil, fmt.Errorf("elevenlabs.OpenStream: %w", err)
	}

	hdr := http.Header{}
	hdr.Set("xi-api-key", c.apiKey)

	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, u, hdr)
	if err != nil {
		return nil, dialStreamError(err, resp)
	}

	s := &stream{
		ctx:       ctx,
		conn:      conn,
		cfg:       cfg,
		client:    c,
		keyterms:  len(keyterms),
		writeCh:   make(chan wsWrite, writeQueueLen),
		stopCh:    make(chan struct{}),
		threshold: supportedSampleRate * minChunkMs / 1000 * 2, // bytes of s16le
	}
	s.wg.Add(3)
	go s.readPump()
	go s.writePump(timings)
	go s.ctxWatch(ctx)
	return s, nil
}

// streamURL derives the realtime websocket URL from a batch base URL, mapping
// https->wss and http->ws so WithBaseURL(httptest.URL) works verbatim.
//
// keyterms must already be sanitised by [Keyterms]: the endpoint refuses the
// session (invalid_request) past its list limits. The configuration is fixed for
// the connection — a different list needs a redial.
func streamURL(baseURL, language string, keyterms []string) (string, error) {
	pu, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil {
		return "", fmt.Errorf("parse base URL %q: %w", baseURL, err)
	}
	switch pu.Scheme {
	case "https", "wss":
		pu.Scheme = "wss"
	case "http", "ws":
		pu.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported base URL scheme %q", pu.Scheme)
	}
	pu.Path = streamPath
	q := url.Values{}
	q.Set("model_id", StreamModel)
	q.Set("audio_format", AudioFormatPCM16000)
	q.Set("commit_strategy", "manual")
	if language != "" {
		q.Set("language_code", language)
	}
	for _, term := range keyterms {
		q.Add("keyterms", term)
	}
	pu.RawQuery = q.Encode()
	return pu.String(), nil
}

func dialError(err error, resp *http.Response) error {
	if resp != nil {
		return fmt.Errorf("websocket dial: HTTP %d: %w", resp.StatusCode, err)
	}
	return fmt.Errorf("websocket dial: %w", err)
}

// dialStreamError classifies a websocket-handshake failure. An HTTP 401/403 on the
// upgrade response is a durable credential/permission rejection, so it carries the
// auth_error code — the stream manager backs a durable rejection off straight to
// the cap (ADR-0042) instead of the ~6 fast redials (1,2,4,8,16,30s) a revoked key
// would otherwise get. Every other handshake failure is a transport blip. Always
// Fatal: the session never opened.
func dialStreamError(err error, resp *http.Response) *stt.StreamError {
	code := stt.CodeTransport
	if resp != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		code = "auth_error"
	}
	return &stt.StreamError{Code: code, Fatal: true, Err: dialError(err, resp)}
}

// wsWrite is one queued client->server write: either an audio chunk (commit
// false) or a manual commit sentinel (commit true, empty audio).
type wsWrite struct {
	audioB64 string
	commit   bool
}

func (w wsWrite) marshal(sampleRate int) ([]byte, error) {
	return json.Marshal(struct {
		MessageType string `json:"message_type"`
		AudioBase64 string `json:"audio_base_64"`
		Commit      bool   `json:"commit"`
		SampleRate  int    `json:"sample_rate"`
	}{
		MessageType: msgInputAudioChunk,
		AudioBase64: w.audioB64,
		Commit:      w.commit,
		SampleRate:  sampleRate,
	})
}

// stream is a live realtime session. One write pump owns every websocket write
// (gorilla's single-writer rule); one read pump routes server frames.
type stream struct {
	ctx  context.Context
	conn *websocket.Conn
	cfg  stt.StreamConfig
	// client is the adapter that dialled this session and keyterms how many
	// keyterms the dial carried: a session refused over them tells the client to
	// stop sending any ([stream.keytermsRefused]).
	client    *Client
	keyterms  int
	writeCh   chan wsWrite
	stopCh    chan struct{}
	threshold int // aggregation flush threshold in bytes
	wg        sync.WaitGroup

	closeOnce sync.Once
	deadErr   atomic.Pointer[stt.StreamError]

	// aggMu guards the Send/Commit audio aggregation buffer.
	aggMu sync.Mutex
	agg   []byte

	// mu guards the FIFO pending-commit queue, the auto-commit carryover text,
	// and the pendingClosed latch.
	mu            sync.Mutex
	pending       []chan stt.CommitResult
	autoText      string
	pendingClosed bool
}

// Send implements [stt.Stream].
func (s *stream) Send(frame audio.Frame) error {
	if de := s.deadErr.Load(); de != nil {
		return de
	}
	if frame.SampleRate() != s.cfg.SampleRate {
		return &stt.StreamError{
			Code:  stt.CodeSampleRateMismatch,
			Fatal: false,
			Err:   fmt.Errorf("frame sample rate %d != stream sample rate %d", frame.SampleRate(), s.cfg.SampleRate),
		}
	}

	s.aggMu.Lock()
	appendPCM16LE(&s.agg, frame.Samples())
	var chunk []byte
	if len(s.agg) >= s.threshold {
		chunk = s.agg
		s.agg = nil
	}
	s.aggMu.Unlock()

	if chunk == nil {
		return nil
	}
	if err := s.enqueue(wsWrite{audioB64: base64.StdEncoding.EncodeToString(chunk)}); err != nil {
		// The flush could not be queued, so the session is dead (a full queue
		// kills it, see enqueue). Put the bytes back at the front of the
		// aggregation buffer anyway so the buffer stays a faithful record of the
		// unsent audio. Send is single-goroutine, so no concurrent Send appended
		// behind us.
		s.aggMu.Lock()
		s.agg = append(chunk, s.agg...)
		s.aggMu.Unlock()
		return err
	}
	return nil
}

// Commit implements [stt.Stream].
func (s *stream) Commit() (<-chan stt.CommitResult, error) {
	if de := s.deadErr.Load(); de != nil {
		return nil, de
	}

	s.aggMu.Lock()
	rem := s.agg
	s.agg = nil
	s.aggMu.Unlock()

	ch := make(chan stt.CommitResult, 1)
	s.mu.Lock()
	if s.pendingClosed {
		de := s.deadErr.Load()
		s.mu.Unlock()
		return nil, de
	}
	s.pending = append(s.pending, ch)
	s.mu.Unlock()

	if len(rem) > 0 {
		if err := s.enqueue(wsWrite{audioB64: base64.StdEncoding.EncodeToString(rem)}); err != nil {
			// The remainder could not be queued (queue full or session dead). Restore
			// it to the front of the aggregation buffer — mirroring the Send-path
			// restore — so a retried Commit does not lose the utterance's tail. Commit
			// swapped agg to nil; prepend rem ahead of anything a racing Send appended.
			s.aggMu.Lock()
			s.agg = append(rem, s.agg...)
			s.aggMu.Unlock()
			s.failCommit(ch, err)
			return ch, nil
		}
	}
	if err := s.enqueue(wsWrite{commit: true}); err != nil {
		s.failCommit(ch, err)
		return ch, nil
	}
	return ch, nil
}

// Close implements [stt.Stream].
func (s *stream) Close() error {
	s.shutdown(&stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: errStreamClosed})
	s.wg.Wait()
	return nil
}

var errStreamClosed = fmt.Errorf("stt stream closed")

// enqueue offers a write to the write pump without blocking. It returns the
// session's death error once dead.
//
// A full queue is FATAL (#639 B): the writes already accepted ahead of the
// rejected one still reach the provider once the pump unblocks, so the
// provider's buffered audio no longer lines up with the utterance the caller is
// about to commit — the next commit would transcribe this utterance's tail
// again. The session is shut down (never blocking: shutdown only closes the
// connection) and the caller falls back to batch and redials.
func (s *stream) enqueue(w wsWrite) error {
	select {
	case s.writeCh <- w:
		return nil
	default:
		if de := s.deadErr.Load(); de != nil {
			return de
		}
		s.shutdown(&stt.StreamError{Code: stt.CodeQueueFull, Fatal: true, Err: fmt.Errorf("write queue full")})
		return s.deadErr.Load()
	}
}

// shutdown tears the session down exactly once: it records the death cause,
// signals the pumps, and closes the connection to unblock the read pump.
func (s *stream) shutdown(cause *stt.StreamError) {
	s.closeOnce.Do(func() {
		s.deadErr.Store(cause)
		close(s.stopCh)
		if s.conn != nil { // nil only in pump-less unit tests
			_ = s.conn.Close()
		}
	})
}

// ctxWatch mirrors context cancellation onto session teardown (cancel == Close),
// then reports the session's end to the owner. It is the one goroutine that
// outlives every death path (shutdown closes stopCh exactly once), so calling
// [stt.StreamConfig.OnClosed] from here gives the exactly-once guarantee and keeps
// the callback off the caller's own goroutine (Send can trigger a shutdown).
func (s *stream) ctxWatch(ctx context.Context) {
	defer s.wg.Done()
	defer safego.Recover(ctx, safego.ComponentProvider)
	select {
	case <-ctx.Done():
		s.shutdown(&stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: ctx.Err()})
	case <-s.stopCh:
	}
	if s.cfg.OnClosed != nil {
		s.cfg.OnClosed(s.deadErr.Load())
	}
}

// writePump owns every websocket write: audio chunks, commit sentinels, the idle
// keepalive chunk, and pings.
//
// The idle timer restarts on every text write, so it only fires after
// timings.idleKeepalive of client silence; it then writes one empty chunk
// (wsWrite{}: no audio, commit false), which the provider counts as activity.
func (s *stream) writePump(timings streamTimings) {
	defer s.wg.Done()
	defer func() {
		if val := recover(); val != nil {
			safego.HandlePanic(s.ctx, safego.ComponentProvider, val)
			s.shutdown(transportErr(fmt.Errorf("stt writePump panicked: %v", val)))
		}
	}()
	ping := time.NewTicker(timings.ping)
	defer ping.Stop()
	idle := time.NewTimer(timings.idleKeepalive)
	defer idle.Stop()

	writeText := func(w wsWrite) bool {
		data, err := w.marshal(s.cfg.SampleRate)
		if err != nil {
			s.shutdown(transportErr(err))
			return false
		}
		_ = s.conn.SetWriteDeadline(time.Now().Add(writeWait))
		if err := s.conn.WriteMessage(websocket.TextMessage, data); err != nil {
			s.shutdown(transportErr(err))
			return false
		}
		idle.Reset(timings.idleKeepalive)
		return true
	}

	for {
		select {
		case <-s.stopCh:
			return
		case w := <-s.writeCh:
			if !writeText(w) {
				return
			}
		case <-idle.C:
			if !writeText(wsWrite{}) {
				return
			}
		case <-ping.C:
			if err := s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				s.shutdown(transportErr(err))
				return
			}
		}
	}
}

// readPump routes server frames until the connection fails or is closed, then
// resolves any still-pending commits.
func (s *stream) readPump() {
	defer s.wg.Done()
	defer s.drainPending()
	defer func() {
		if val := recover(); val != nil {
			safego.HandlePanic(s.ctx, safego.ComponentProvider, val)
			s.shutdown(transportErr(fmt.Errorf("stt readPump panicked: %v", val)))
		}
	}()

	_ = s.conn.SetReadDeadline(time.Now().Add(pongWait))
	s.conn.SetPongHandler(func(string) error {
		return s.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	started := false // session_started seen: the provider accepted the configuration
	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			s.shutdown(transportErr(err))
			return
		}
		_ = s.conn.SetReadDeadline(time.Now().Add(pongWait))

		var msg struct {
			MessageType string `json:"message_type"`
			Text        string `json:"text"`
			Error       string `json:"error"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue // ignore malformed frames
		}

		switch msg.MessageType {
		case msgSessionStarted:
			// The session is live once the read pump runs; this only records that
			// the provider accepted its configuration.
			started = true
		case msgPartialTranscript:
			if s.cfg.OnPartial != nil {
				s.cfg.OnPartial(msg.Text)
			}
		case msgCommitted:
			s.resolveCommitted(msg.Text)
		case msgInsufficientAudio:
			// The provider documents this frame as "not enough audio activity to
			// maintain the connection", not as a commit's answer — live, a
			// silence-only commit came back as an empty committed_transcript, and
			// the idle close sent no frame at all. Resolving the front commit as
			// an empty utterance is a harmless guess should one ever arrive with
			// a commit pending (with none, it is a no-op).
			s.resolveEmpty()
		default:
			if msg.MessageType == msgInvalidRequest && !started && s.keyterms > 0 {
				s.keytermsRefused(msg.Error)
				return
			}
			if s.routeErrorFrame(msg.MessageType, msg.Error) {
				return // fatal: session dead, stop reading
			}
		}
	}
}

// keytermsRefused ends a session the provider refused to start while it carried
// keyterms (invalid_request where session_started should be — measured
// 2026-11-22 with a 51st keyterm and with a 1001st character). The keyterms are
// the only tenant-supplied part of the configuration, so the adapter fails open:
// the client sends no keyterms from now on, on either transport, and this session
// dies with [stt.CodeTermsRefused], which the stream manager redials on its
// ordinary schedule instead of parking at the backoff cap. The provider's detail
// may quote a term, so it stays out of the error (it is logged at debug).
func (s *stream) keytermsRefused(detail string) {
	s.client.refuseKeyterms("realtime", s.keyterms, detail)
	s.shutdown(&stt.StreamError{
		Code:  stt.CodeTermsRefused,
		Fatal: true,
		Err:   errors.New("provider refused the session's keyterm list; sessions are opened without keyterms from now on"),
	})
}

// routeErrorFrame classifies a non-normal server frame and acts on it. It
// returns true when the frame killed the session, so the read pump stops.
//
// Chunk-scoped and other recoverable errors are logged and dropped so they cannot
// be misattributed to whichever commit happens to be in flight. Fatal errors tear
// the session down, which resolves the pending commits with the frame's code.
func (s *stream) routeErrorFrame(code, detail string) (fatal bool) {
	switch {
	case droppableErrorCodes[code]:
		slog.Default().Debug("stt stream: dropping recoverable provider error frame",
			"code", code, "detail", detail)
		return false
	case fatalErrorCodes[code], detail != "":
		// Known fatal code, or an unrecognized frame that still carries an error
		// payload (safe default: treat unknown errors as fatal).
		s.shutdown(&stt.StreamError{
			Code:  code,
			Fatal: true,
			Err:   fmt.Errorf("provider error %q: %s", code, detail),
		})
		return true
	default:
		// Unknown message_type with no error payload — a benign frame the adapter
		// does not model (e.g. a future language_detection frame). Ignore it, the
		// same posture as a malformed frame.
		slog.Default().Debug("stt stream: ignoring unrecognized non-error frame",
			"message_type", code)
		return false
	}
}

// resolveCommitted resolves the front pending commit with text, prepending any
// carried-over auto-commit text. With no pending commit the text is an
// unsolicited provider auto-commit (after about 36 s of accumulated audio, per
// the provider's docs) and is carried onto the next commit.
func (s *stream) resolveCommitted(text string) {
	s.mu.Lock()
	if len(s.pending) == 0 {
		s.autoText = spaceJoin(s.autoText, text)
		s.mu.Unlock()
		return
	}
	ch := s.pending[0]
	s.pending = s.pending[1:]
	full := spaceJoin(s.autoText, text)
	s.autoText = ""
	s.mu.Unlock()
	ch <- stt.CommitResult{Transcript: stt.Transcript{Text: full}}
}

// resolveEmpty resolves the front pending commit with empty (or carried-over)
// text and no error.
func (s *stream) resolveEmpty() {
	s.mu.Lock()
	if len(s.pending) == 0 {
		s.mu.Unlock()
		return
	}
	ch := s.pending[0]
	s.pending = s.pending[1:]
	full := s.autoText
	s.autoText = ""
	s.mu.Unlock()
	ch <- stt.CommitResult{Transcript: stt.Transcript{Text: full}}
}

// drainPending resolves every still-pending commit with the death cause and
// latches the queue closed so no later Commit can register an orphan.
func (s *stream) drainPending() {
	de := s.deadErr.Load()
	if de == nil {
		de = transportErr(errStreamClosed)
	}
	s.mu.Lock()
	s.pendingClosed = true
	pend := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, ch := range pend {
		ch <- stt.CommitResult{Err: de}
	}
}

// failCommit resolves ch with err, but only if it is still pending — the read
// pump's drainPending may already have resolved it, and a channel resolves
// exactly once.
func (s *stream) failCommit(ch chan stt.CommitResult, err error) {
	s.mu.Lock()
	removed := false
	for i, c := range s.pending {
		if c == ch {
			s.pending = append(s.pending[:i], s.pending[i+1:]...)
			removed = true
			break
		}
	}
	s.mu.Unlock()
	if removed {
		ch <- stt.CommitResult{Err: err}
	}
}

func transportErr(err error) *stt.StreamError {
	return &stt.StreamError{Code: stt.CodeTransport, Fatal: true, Err: err}
}

// appendPCM16LE appends the little-endian int16 byte encoding of samples to *b.
func appendPCM16LE(b *[]byte, samples []int16) {
	var buf [2]byte
	for _, s := range samples {
		binary.LittleEndian.PutUint16(buf[:], uint16(s))
		*b = append(*b, buf[:]...)
	}
}

func spaceJoin(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + " " + b
	}
}
