package recording

import (
	"errors"
	"fmt"
)

const (
	// EncoderBitrate is the target libopus VBR bitrate for mono VoIP session
	// recordings (32 kbps ≈ 14.4 MB/hour).
	EncoderBitrate = 32000

	// EncoderComplexity balances speech quality against CPU usage for real-time
	// recording encoding (0..10 scale; 5 is libopus's sweet spot for VoIP).
	EncoderComplexity = 5

	// maxDecodedSamples bounds the decode scratch buffer: the largest Opus
	// packet is 120 ms, which at 48 kHz mono is 5760 samples.
	maxDecodedSamples = OpusSampleRate * 120 / 1000 // 5760

	// maxEncodedBytes bounds one encoded Opus packet; 4000 is libopus's
	// recommended maximum for a single frame.
	maxEncodedBytes = 4000
)

// ErrCodecUnavailable is returned by the default decoder/encoder factories in
// builds without `-tags opus`, or when recording is attempted without the Opus
// codec linked in.
var ErrCodecUnavailable = errors.New("recording: opus codec unavailable (build with -tags opus or inject codec factories)")

// Decoder decodes one Opus packet to 48 kHz mono int16 PCM. Opus decoding is
// stateful across consecutive packets, so each speaker lane owns a dedicated
// Decoder instance.
type Decoder interface {
	Decode(packet []byte) ([]int16, error)
}

// DecoderFactory creates a fresh per-lane [Decoder]. Callers may inject a
// custom factory in tests so mixer and recording logic run under plain
// `go test ./...` without `-tags opus`.
type DecoderFactory func() (Decoder, error)

// Encoder encodes one 20 ms (960-sample) 48 kHz mono int16 PCM frame to an
// Opus packet and reports its encoder lookahead (pre-skip) in 48 kHz samples.
type Encoder interface {
	Encode(pcm []int16) ([]byte, error)
	Lookahead() int
}

// EncoderFactory creates a fresh [Encoder] for one recording stream.
type EncoderFactory func() (Encoder, error)

// defaultDecoderFactory and defaultEncoderFactory are initialized by
// codec_opus.go (`//go:build opus`) or codec_stub.go (`//go:build !opus`).
var (
	defaultDecoderFactory DecoderFactory
	defaultEncoderFactory EncoderFactory
)

// NewDecoder constructs a [Decoder] using the build-selected default factory
// (pure-Go pion/opus under `-tags opus`, or [ErrCodecUnavailable] in stub
// builds). NewDecoder satisfies [DecoderFactory].
func NewDecoder() (Decoder, error) {
	if defaultDecoderFactory == nil {
		return nil, ErrCodecUnavailable
	}
	return defaultDecoderFactory()
}

// NewEncoder constructs an [Encoder] using the build-selected default factory
// (libopus VoIP at 32 kbps / complexity 5 under `-tags opus`, or
// [ErrCodecUnavailable] in stub builds). NewEncoder satisfies [EncoderFactory].
func NewEncoder() (Encoder, error) {
	if defaultEncoderFactory == nil {
		return nil, ErrCodecUnavailable
	}
	return defaultEncoderFactory()
}

// EncodeSilentPacket produces one valid 20 ms Opus packet by encoding 960
// zero-valued 48 kHz mono PCM samples. If enc is nil, a temporary encoder is
// constructed via [NewEncoder] (returning [ErrCodecUnavailable] in stub builds).
func EncodeSilentPacket(enc Encoder) ([]byte, error) {
	if enc == nil {
		var err error
		enc, err = NewEncoder()
		if err != nil {
			return nil, err
		}
	}
	zeros := make([]int16, OpusFrameSamples)
	pkt, err := enc.Encode(zeros)
	if err != nil {
		return nil, fmt.Errorf("recording: encode silent opus packet: %w", err)
	}
	return pkt, nil
}
