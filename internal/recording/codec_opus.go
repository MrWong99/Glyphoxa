//go:build opus

package recording

import (
	"fmt"

	hraban "github.com/hraban/opus"
	"github.com/pion/opus"
)

// Available reports whether this build links the real Opus codec (`-tags opus`).
// It is false in the default stub build, where [NewDecoder] and [NewEncoder]
// return [ErrCodecUnavailable].
const Available = true

// opusVoIPLookahead48k is the exact algorithmic lookahead of libopus at 48 kHz
// in OPUS_APPLICATION_VOIP mode: frame lookahead (Fs/400 = 120 samples) plus
// delay compensation (Fs/250 = 192 samples) = 312 samples (6.5 ms).
// github.com/hraban/opus does not expose OPUS_GET_LOOKAHEAD directly, and for
// 48 kHz VoIP this value is an invariant of libopus.
const opusVoIPLookahead48k = 312

func init() {
	defaultDecoderFactory = newOpusDecoder
	defaultEncoderFactory = newOpusEncoder
}

type opusLaneDecoder struct {
	dec opus.Decoder
	buf []int16
}

func newOpusDecoder() (Decoder, error) {
	dec, err := opus.NewDecoderWithOutput(OpusSampleRate, 1)
	if err != nil {
		return nil, fmt.Errorf("recording: new opus decoder: %w", err)
	}
	return &opusLaneDecoder{
		dec: dec,
		buf: make([]int16, maxDecodedSamples),
	}, nil
}

func (d *opusLaneDecoder) Decode(packet []byte) ([]int16, error) {
	n, err := d.dec.DecodeToInt16(packet, d.buf)
	if err != nil {
		return nil, fmt.Errorf("recording: decode opus packet: %w", err)
	}
	out := make([]int16, n)
	copy(out, d.buf[:n])
	return out, nil
}

type opusStreamEncoder struct {
	enc *hraban.Encoder
	buf []byte
}

func newOpusEncoder() (Encoder, error) {
	enc, err := hraban.NewEncoder(OpusSampleRate, 1, hraban.AppVoIP)
	if err != nil {
		return nil, fmt.Errorf("recording: new opus encoder: %w", err)
	}
	if err := enc.SetBitrate(EncoderBitrate); err != nil {
		return nil, fmt.Errorf("recording: set opus bitrate %d: %w", EncoderBitrate, err)
	}
	if err := enc.SetComplexity(EncoderComplexity); err != nil {
		return nil, fmt.Errorf("recording: set opus complexity %d: %w", EncoderComplexity, err)
	}
	return &opusStreamEncoder{
		enc: enc,
		buf: make([]byte, maxEncodedBytes),
	}, nil
}

func (e *opusStreamEncoder) Encode(pcm []int16) ([]byte, error) {
	if len(pcm) != OpusFrameSamples {
		return nil, fmt.Errorf("recording: encode expects %d PCM samples (20 ms at 48 kHz), got %d", OpusFrameSamples, len(pcm))
	}
	n, err := e.enc.Encode(pcm, e.buf)
	if err != nil {
		return nil, fmt.Errorf("recording: encode opus frame: %w", err)
	}
	out := make([]byte, n)
	copy(out, e.buf[:n])
	return out, nil
}

func (*opusStreamEncoder) Lookahead() int {
	return opusVoIPLookahead48k
}
