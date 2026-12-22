// Package browsercall implements the 1-to-1 live Browser Planning Call over
// WebSocket (ADR-0079): the Campaign's Butler answers one Planning Thread by
// voice directly in the GM's browser without requiring any Discord Guild,
// Voice Channel, or Bot token.
//
// The audio pipeline reuses Glyphoxa's embedded pure-Go Silero VAD v5
// (with ADR-0074's 600 ms barge-in confirm window), the pluggable
// [speech.Registry] for batch STT and sentence-streamed TTS, the shared
// [sttterms.Collect] Campaign Keyterms builder, and [planvoice.Brain] over
// [planchat.Engine] for Planning Thread persistence and Butler tool execution.
package browsercall

import (
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	// InputSampleRate is the required client-to-server PCM sample rate (16 kHz).
	InputSampleRate = 16000
	// InputFrameMs is the canonical Silero VAD v5 frame duration at 16 kHz (32 ms).
	InputFrameMs = 32
	// InputFrameSamples is the sample count per 32 ms frame at 16 kHz (512 samples).
	InputFrameSamples = InputSampleRate * InputFrameMs / 1000
	// InputFrameBytes is the byte length of one 16-bit LE mono frame (1024 bytes).
	InputFrameBytes = InputFrameSamples * 2

	// DefaultOutputSampleRate is the browser TTS PCM output rate (24 kHz mono).
	DefaultOutputSampleRate = 24000

	// MaxBinaryMessageBytes bounds a single inbound WebSocket binary frame (16 KiB).
	MaxBinaryMessageBytes = 16 << 10
	// MaxTextMessageBytes bounds a single inbound WebSocket JSON control frame (4 KiB).
	MaxTextMessageBytes = 4 << 10
	// MaxUtteranceBytes bounds a single buffered user utterance (~65 s at 16 kHz PCM16)
	// so a continuously noisy microphone cannot grow memory unboundedly.
	MaxUtteranceBytes = 2 << 20

	// DefaultBargeInConfirmWindow is ADR-0074's 600 ms continuous-voicing window
	// before an interruption cancels an audible Butler turn.
	DefaultBargeInConfirmWindow = 600 * time.Millisecond
	// DefaultIdleTimeout is ADR-0061/ADR-0074's 15-minute Idle Close Window.
	DefaultIdleTimeout = 15 * time.Minute
	// DefaultKeepaliveInterval keeps WebSocket connections alive across
	// cloudflared and reverse-proxy idle timeouts.
	DefaultKeepaliveInterval = 25 * time.Second
	// DefaultPongWait is the read deadline extended by incoming traffic and pongs.
	DefaultPongWait = 75 * time.Second
	// DefaultWriteTimeout bounds individual WebSocket frame writes.
	DefaultWriteTimeout = 10 * time.Second
	// DefaultUsageFlushInterval periodically persists STT/TTS usage ledger rows.
	DefaultUsageFlushInterval = 30 * time.Second

	// BrowserChannelID is reported in session.PlanningCall.ChannelID so
	// GetPlanningCall identifies an active browser-hosted Planning Call without
	// breaking the existing protobuf schema.
	BrowserChannelID = "browser"

	// planningTombstoneTTL matches session.planningTombstoneTTL (10 minutes).
	planningTombstoneTTL = 10 * time.Minute

	// preRollFrames retains ~128 ms of audio ahead of VADSpeechStart so leading
	// consonants are never clipped.
	preRollFrames = 4

	// outboundQueueSize bounds queued outbound WebSocket frames per call.
	outboundQueueSize = 256

	// maxSentenceRunes caps one TTS synthesis sentence when a model emits a
	// long run-on without terminal punctuation.
	maxSentenceRunes = 400
)

// CallState is the live conversational state reported over the WebSocket.
type CallState string

const (
	StateIdle      CallState = "idle"
	StateListening CallState = "listening"
	StateThinking  CallState = "thinking"
	StateAnswering CallState = "answering"
)

// EndReason is the machine-readable termination reason reported in the
// terminal "ended" WebSocket message.
type EndReason string

const (
	EndReasonStopped     EndReason = "stopped"
	EndReasonIdleNoAudio EndReason = "idle_no_audio"
	EndReasonSpendCap    EndReason = "spend_cap"
	EndReasonError       EndReason = "error"
)

// clientMessage is a JSON control frame sent by the browser client.
type clientMessage struct {
	Type  string `json:"type"`
	Muted bool   `json:"muted,omitempty"`
}

// serverMessage is a JSON control or metadata frame sent by the server.
type serverMessage struct {
	Type             string    `json:"type"`
	ThreadID         string    `json:"thread_id,omitempty"`
	ButlerName       string    `json:"butler_name,omitempty"`
	InputSampleRate  int       `json:"input_sample_rate,omitempty"`
	OutputSampleRate int       `json:"output_sample_rate,omitempty"`
	State            CallState `json:"state,omitempty"`
	TurnID           string    `json:"turn_id,omitempty"`
	SampleRate       int       `json:"sample_rate,omitempty"`
	Channels         int       `json:"channels,omitempty"`
	Role             string    `json:"role,omitempty"`
	Text             string    `json:"text,omitempty"`
	Final            *bool     `json:"final,omitempty"`
	Reason           EndReason `json:"reason,omitempty"`
	Code             string    `json:"code,omitempty"`
	Message          string    `json:"message,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

// sentenceBuffer accumulates streamed LLM text deltas and emits speakable
// sentences as soon as terminal punctuation + whitespace arrives so TTS can
// stream sentence N while the LLM generates sentence N+1.
type sentenceBuffer struct {
	buf strings.Builder
}

func (s *sentenceBuffer) Push(delta string) []string {
	if delta == "" {
		return nil
	}
	s.buf.WriteString(delta)
	text := s.buf.String()
	runes := []rune(text)

	var out []string
	start := 0
	i := 0
	for i < len(runes) {
		r := runes[i]
		if r == '.' || r == '!' || r == '?' || r == '…' || r == '\n' {
			j := i
			for j < len(runes) && (runes[j] == '.' || runes[j] == '!' || runes[j] == '?' || runes[j] == '…') {
				j++
			}
			if r == '\n' {
				seg := strings.TrimSpace(string(runes[start:i]))
				if seg != "" {
					out = append(out, seg)
				}
				i++
				for i < len(runes) && unicode.IsSpace(runes[i]) {
					i++
				}
				start = i
				continue
			}
			// Wait for the rune after terminator run to avoid splitting decimals/ellipsis mid-token.
			if j == len(runes) {
				break
			}
			if !unicode.IsSpace(runes[j]) {
				i = j
				continue
			}
			seg := strings.TrimSpace(string(runes[start:j]))
			if seg != "" {
				out = append(out, seg)
			}
			for j < len(runes) && unicode.IsSpace(runes[j]) {
				j++
			}
			start = j
			i = j
			continue
		}
		if i-start >= maxSentenceRunes && unicode.IsSpace(r) {
			seg := strings.TrimSpace(string(runes[start:i]))
			if seg != "" {
				out = append(out, seg)
			}
			for i < len(runes) && unicode.IsSpace(runes[i]) {
				i++
			}
			start = i
			continue
		}
		i++
	}

	s.buf.Reset()
	if start < len(runes) {
		s.buf.WriteString(string(runes[start:]))
	}
	return out
}

func (s *sentenceBuffer) Flush() string {
	rem := strings.TrimSpace(s.buf.String())
	s.buf.Reset()
	return rem
}

var (
	reCodeFence  = regexp.MustCompile("(?s)```[^`]*```")
	reInlineCode = regexp.MustCompile("`([^`]+)`")
	reImage      = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	reLink       = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	reHeading    = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s+`)
	reBlockquote = regexp.MustCompile(`(?m)^\s*>\s?`)
	reBullet     = regexp.MustCompile(`(?m)^\s*[-*+]\s+`)
	reBoldStrike = regexp.MustCompile(`\*\*|__|~~`)
	reItalicStar = regexp.MustCompile(`\*([^*\n]+)\*`)
	reItalicUnd  = regexp.MustCompile(`(^|[^\p{L}\p{N}_])_([^_\n]+)_([^\p{L}\p{N}_]|$)`)
	reMultiSpace = regexp.MustCompile(`\s+`)
)

// cleanForSpeech strips Markdown syntax from a Butler sentence before sending
// it to TTS so spoken output stays natural.
func cleanForSpeech(text string) string {
	s := strings.ReplaceAll(text, "\r\n", "\n")
	s = reCodeFence.ReplaceAllString(s, " ")
	s = reImage.ReplaceAllString(s, "$1")
	s = reLink.ReplaceAllString(s, "$1")
	s = reInlineCode.ReplaceAllString(s, "$1")
	s = reHeading.ReplaceAllString(s, "")
	s = reBlockquote.ReplaceAllString(s, "")
	s = reBullet.ReplaceAllString(s, "")
	s = reBoldStrike.ReplaceAllString(s, "")
	s = reItalicStar.ReplaceAllString(s, "$1")
	s = reItalicUnd.ReplaceAllString(s, "$1$2$3")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}
