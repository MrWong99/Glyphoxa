package recording

import (
	"bytes"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type fakeEncoder struct {
	gotPCM    []int16
	lookahead int
	out       []byte
	err       error
}

func (f *fakeEncoder) Encode(pcm []int16) ([]byte, error) {
	f.gotPCM = append([]int16(nil), pcm...)
	if f.err != nil {
		return nil, f.err
	}
	return f.out, nil
}

func (f *fakeEncoder) Lookahead() int { return f.lookahead }

func TestEncodeSilentPacketWithInjectedEncoder(t *testing.T) {
	want := []byte{0x01, 0x02, 0x03}
	fe := &fakeEncoder{out: want, lookahead: 312}

	got, err := EncodeSilentPacket(fe)
	if err != nil {
		t.Fatalf("EncodeSilentPacket: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("EncodeSilentPacket = %x, want %x", got, want)
	}
	if len(fe.gotPCM) != OpusFrameSamples {
		t.Fatalf("Encode received %d samples, want %d", len(fe.gotPCM), OpusFrameSamples)
	}
	for i, s := range fe.gotPCM {
		if s != 0 {
			t.Fatalf("sample[%d] = %d, want 0", i, s)
		}
	}
}

func TestCodecAvailabilityAndRoundTrip(t *testing.T) {
	// Ensure factory function types match DecoderFactory / EncoderFactory.
	var _ DecoderFactory = NewDecoder
	var _ EncoderFactory = NewEncoder

	if !Available {
		if _, err := NewDecoder(); !errors.Is(err, ErrCodecUnavailable) {
			t.Fatalf("stub NewDecoder() err = %v, want ErrCodecUnavailable", err)
		}
		if _, err := NewEncoder(); !errors.Is(err, ErrCodecUnavailable) {
			t.Fatalf("stub NewEncoder() err = %v, want ErrCodecUnavailable", err)
		}
		if _, err := EncodeSilentPacket(nil); !errors.Is(err, ErrCodecUnavailable) {
			t.Fatalf("stub EncodeSilentPacket(nil) err = %v, want ErrCodecUnavailable", err)
		}
		return
	}

	// Real Opus build (-tags opus).
	enc, err := NewEncoder()
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if la := enc.Lookahead(); la != 312 {
		t.Fatalf("Lookahead() = %d, want 312", la)
	}
	if _, err := enc.Encode(make([]int16, 100)); err == nil {
		t.Fatalf("Encode with wrong sample count succeeded, want error")
	}

	dec, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}

	// Silent packet helper round-trip.
	silentPkt, err := EncodeSilentPacket(nil)
	if err != nil {
		t.Fatalf("EncodeSilentPacket(nil): %v", err)
	}
	if len(silentPkt) == 0 {
		t.Fatalf("EncodeSilentPacket(nil) returned empty packet")
	}
	silentPCM, err := dec.Decode(silentPkt)
	if err != nil {
		t.Fatalf("Decode silent packet: %v", err)
	}
	if len(silentPCM) != OpusFrameSamples {
		t.Fatalf("decoded silent samples = %d, want %d", len(silentPCM), OpusFrameSamples)
	}

	// Encode 2 seconds (100 frames) of 440 Hz tone, verify decode energy, and
	// mux into OggWriter to validate with ffmpeg/ffprobe.
	w := NewOggWriter(0x20260001, uint16(enc.Lookahead()))
	var oggBuf bytes.Buffer
	var maxAbs int16

	pcm := make([]int16, OpusFrameSamples)
	for frameIdx := range 100 {
		for i := range pcm {
			sampleIdx := frameIdx*OpusFrameSamples + i
			pcm[i] = int16(12000 * math.Sin(2*math.Pi*440*float64(sampleIdx)/OpusSampleRate))
		}
		pkt, err := enc.Encode(pcm)
		if err != nil {
			t.Fatalf("Encode frame %d: %v", frameIdx, err)
		}
		if len(pkt) == 0 {
			t.Fatalf("Encode frame %d produced empty packet", frameIdx)
		}

		decoded, err := dec.Decode(pkt)
		if err != nil {
			t.Fatalf("Decode frame %d: %v", frameIdx, err)
		}
		if len(decoded) != OpusFrameSamples {
			t.Fatalf("Decode frame %d len = %d, want %d", frameIdx, len(decoded), OpusFrameSamples)
		}
		for _, s := range decoded {
			if s < 0 {
				s = -s
			}
			if s > maxAbs {
				maxAbs = s
			}
		}

		if err := w.WritePacket(pkt); err != nil {
			t.Fatalf("OggWriter.WritePacket(%d): %v", frameIdx, err)
		}
		if frameIdx == 49 {
			oggBuf.Write(w.DrainPages())
		}
	}
	oggBuf.Write(w.FlushEOS())

	if maxAbs < 2000 {
		t.Fatalf("decoded sine peak = %d, expected audible signal (>2000)", maxAbs)
	}

	// Validate real libopus Ogg stream with ffmpeg + ffprobe when installed.
	ffmpegPath, err1 := exec.LookPath("ffmpeg")
	ffprobePath, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		return
	}
	path := filepath.Join(t.TempDir(), "real_opus.ogg")
	if err := os.WriteFile(path, oggBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write real_opus.ogg: %v", err)
	}
	if out, err := exec.Command(ffmpegPath, "-v", "error", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil || len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("ffmpeg failed on real libopus ogg: err=%v out=%q", err, string(out))
	}
	out, err := exec.Command(ffprobePath,
		"-v", "error",
		"-show_entries", "format=duration:stream=codec_name,channels,sample_rate",
		"-of", "default=noprint_wrappers=1",
		path,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe failed on real libopus ogg: err=%v out=%q", err, string(out))
	}
	text := string(out)
	for _, want := range []string{"codec_name=opus", "channels=1", "sample_rate=48000"} {
		if !strings.Contains(text, want) {
			t.Fatalf("ffprobe output missing %q:\n%s", want, text)
		}
	}
}
