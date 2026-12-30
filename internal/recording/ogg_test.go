package recording

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// parsedOggPage is a decoded RFC 3533 Ogg page used by tests to validate
// headers, checksums, lacing tables, and reconstructed packet boundaries.
type parsedOggPage struct {
	Version    byte
	Flags      byte
	GranulePos int64
	Serial     uint32
	PageSeq    uint32
	CRC        uint32
	Segments   []byte
	Body       []byte
}

// parseOggStream parses and validates every RFC 3533 page in data, verifying
// magic bytes, version, and Ogg CRC-32 on each page.
func parseOggStream(t *testing.T, data []byte) []parsedOggPage {
	t.Helper()
	var pages []parsedOggPage
	off := 0
	for off < len(data) {
		if len(data)-off < oggHeaderSize {
			t.Fatalf("truncated ogg header at offset %d: only %d bytes remain", off, len(data)-off)
		}
		if string(data[off:off+4]) != "OggS" {
			t.Fatalf("missing OggS capture pattern at offset %d: got %q", off, data[off:off+4])
		}
		ver := data[off+4]
		if ver != 0 {
			t.Fatalf("unexpected ogg version %d at offset %d", ver, off)
		}
		flags := data[off+5]
		granule := int64(binary.LittleEndian.Uint64(data[off+6 : off+14]))
		serial := binary.LittleEndian.Uint32(data[off+14 : off+18])
		seq := binary.LittleEndian.Uint32(data[off+18 : off+22])
		gotCRC := binary.LittleEndian.Uint32(data[off+22 : off+26])
		numSegs := int(data[off+26])

		segEnd := off + oggHeaderSize + numSegs
		if segEnd > len(data) {
			t.Fatalf("truncated segment table at offset %d", off)
		}
		segs := append([]byte(nil), data[off+oggHeaderSize:segEnd]...)
		bodyLen := 0
		for _, s := range segs {
			bodyLen += int(s)
		}
		pageEnd := segEnd + bodyLen
		if pageEnd > len(data) {
			t.Fatalf("truncated page body at offset %d: need %d bytes, have %d", off, bodyLen, len(data)-segEnd)
		}

		// Verify Ogg CRC-32 with bytes [22:26] zeroed.
		pageCopy := append([]byte(nil), data[off:pageEnd]...)
		pageCopy[22], pageCopy[23], pageCopy[24], pageCopy[25] = 0, 0, 0, 0
		wantCRC := oggCRC32(pageCopy)
		if gotCRC != wantCRC {
			t.Fatalf("page seq=%d CRC mismatch: got 0x%08x, want 0x%08x", seq, gotCRC, wantCRC)
		}

		pages = append(pages, parsedOggPage{
			Version:    ver,
			Flags:      flags,
			GranulePos: granule,
			Serial:     serial,
			PageSeq:    seq,
			CRC:        gotCRC,
			Segments:   segs,
			Body:       append([]byte(nil), data[segEnd:pageEnd]...),
		})
		off = pageEnd
	}
	return pages
}

// extractOggPackets reassembles logical packets from parsed Ogg pages per
// RFC 3533 lacing rules (handling >255-byte packets, exact-255 multiples, and
// multi-page continuations).
func extractOggPackets(t *testing.T, pages []parsedOggPage) [][]byte {
	t.Helper()
	var packets [][]byte
	var cur []byte
	inPacket := false

	for _, p := range pages {
		continued := p.Flags&oggFlagContinued != 0
		if continued && !inPacket {
			t.Fatalf("page seq=%d marked continued but no prior packet open", p.PageSeq)
		}
		if !continued && inPacket {
			t.Fatalf("page seq=%d not marked continued while prior packet still open", p.PageSeq)
		}

		off := 0
		for _, seg := range p.Segments {
			n := int(seg)
			cur = append(cur, p.Body[off:off+n]...)
			off += n
			if n < 255 {
				packets = append(packets, cur)
				cur = nil
				inPacket = false
			} else {
				inPacket = true
			}
		}
	}
	if inPacket {
		t.Fatalf("unterminated packet at end of ogg stream")
	}
	return packets
}

// refOggCRC32 is an independent bit-by-bit RFC 3533 CRC-32 reference
// implementation (polynomial 0x04C11DB7, MSB-first, init 0, xorout 0).
func refOggCRC32(data []byte) uint32 {
	var crc uint32
	for _, b := range data {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func TestOggCRC32Vectors(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want uint32
	}{
		{name: "empty", in: nil, want: 0x00000000},
		{name: "single_zero", in: []byte{0x00}, want: 0x00000000},
		{name: "single_one_is_poly", in: []byte{0x01}, want: 0x04C11DB7},
		{name: "check_123456789", in: []byte("123456789"), want: 0x89A1897F},
		{name: "OggS_magic", in: []byte("OggS"), want: refOggCRC32([]byte("OggS"))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := oggCRC32(tc.in)
			if got != tc.want {
				t.Fatalf("oggCRC32(%q) = 0x%08x, want 0x%08x", tc.in, got, tc.want)
			}
			if ref := refOggCRC32(tc.in); got != ref {
				t.Fatalf("oggCRC32 != bitwise reference: 0x%08x vs 0x%08x", got, ref)
			}
		})
	}

	// Confirm Ogg CRC-32 is distinct from standard IEEE CRC-32.
	sample := []byte("123456789")
	if oggCRC32(sample) == crc32.ChecksumIEEE(sample) {
		t.Fatalf("oggCRC32 unexpectedly matched crc32.IEEE")
	}

	// Fuzz table implementation against bitwise reference over varied inputs.
	buf := make([]byte, 513)
	for i := range buf {
		buf[i] = byte((i*37 + 13) & 0xFF)
	}
	for _, n := range []int{1, 2, 7, 27, 28, 64, 255, 256, 513} {
		if got, want := oggCRC32(buf[:n]), refOggCRC32(buf[:n]); got != want {
			t.Fatalf("len=%d: oggCRC32=0x%08x, ref=0x%08x", n, got, want)
		}
	}
}

func TestOggWriterHeaders(t *testing.T) {
	const (
		serial  uint32 = 0x12345678
		preSkip uint16 = 312
	)
	w := NewOggWriter(serial, preSkip)
	if w.Serial() != serial {
		t.Fatalf("Serial() = 0x%x, want 0x%x", w.Serial(), serial)
	}
	if w.PreSkip() != preSkip {
		t.Fatalf("PreSkip() = %d, want %d", w.PreSkip(), preSkip)
	}
	if w.NextPageSeq() != 2 {
		t.Fatalf("NextPageSeq() after init = %d, want 2", w.NextPageSeq())
	}
	if w.GranulePos() != 0 {
		t.Fatalf("GranulePos() after init = %d, want 0", w.GranulePos())
	}
	if w.DurationMs() != 0 {
		t.Fatalf("DurationMs() after init = %d, want 0", w.DurationMs())
	}

	hdrBytes := w.DrainPages()
	pages := parseOggStream(t, hdrBytes)
	if len(pages) != 2 {
		t.Fatalf("got %d header pages, want 2", len(pages))
	}

	// Page 0: OpusHead (BOS).
	p0 := pages[0]
	if p0.Flags != oggFlagBOS {
		t.Fatalf("page 0 flags = 0x%02x, want 0x%02x (BOS)", p0.Flags, oggFlagBOS)
	}
	if p0.GranulePos != 0 || p0.PageSeq != 0 || p0.Serial != serial {
		t.Fatalf("page 0 header mismatch: granule=%d seq=%d serial=0x%x", p0.GranulePos, p0.PageSeq, p0.Serial)
	}
	if len(p0.Body) != 19 {
		t.Fatalf("OpusHead length = %d, want 19", len(p0.Body))
	}
	if string(p0.Body[0:8]) != "OpusHead" {
		t.Fatalf("OpusHead magic = %q", p0.Body[0:8])
	}
	if p0.Body[8] != 1 || p0.Body[9] != 1 {
		t.Fatalf("OpusHead ver=%d ch=%d, want 1, 1", p0.Body[8], p0.Body[9])
	}
	if got := binary.LittleEndian.Uint16(p0.Body[10:12]); got != preSkip {
		t.Fatalf("OpusHead pre_skip = %d, want %d", got, preSkip)
	}
	if got := binary.LittleEndian.Uint32(p0.Body[12:16]); got != 48000 {
		t.Fatalf("OpusHead input_sample_rate = %d, want 48000", got)
	}
	if got := binary.LittleEndian.Uint16(p0.Body[16:18]); got != 0 {
		t.Fatalf("OpusHead gain = %d, want 0", got)
	}
	if p0.Body[18] != 0 {
		t.Fatalf("OpusHead mapping_family = %d, want 0", p0.Body[18])
	}

	// Page 1: OpusTags.
	p1 := pages[1]
	if p1.Flags != 0x00 || p1.GranulePos != 0 || p1.PageSeq != 1 || p1.Serial != serial {
		t.Fatalf("page 1 header mismatch: flags=0x%02x granule=%d seq=%d serial=0x%x", p1.Flags, p1.GranulePos, p1.PageSeq, p1.Serial)
	}
	if string(p1.Body[0:8]) != "OpusTags" {
		t.Fatalf("OpusTags magic = %q", p1.Body[0:8])
	}
	vlen := binary.LittleEndian.Uint32(p1.Body[8:12])
	if int(vlen) != len("Glyphoxa") || string(p1.Body[12:12+vlen]) != "Glyphoxa" {
		t.Fatalf("OpusTags vendor = %q (len=%d), want Glyphoxa", p1.Body[12:12+vlen], vlen)
	}
	if comments := binary.LittleEndian.Uint32(p1.Body[12+vlen:]); comments != 0 {
		t.Fatalf("OpusTags comments = %d, want 0", comments)
	}
}

func TestOggWriterPacketCadenceAndDuration(t *testing.T) {
	w := NewOggWriter(0xCAFEBABE, 312)
	for range 125 {
		if err := w.WritePacket(silentOpusPacket); err != nil {
			t.Fatalf("WritePacket: %v", err)
		}
	}
	if w.GranulePos() != 125*OpusFrameSamples {
		t.Fatalf("GranulePos = %d, want %d", w.GranulePos(), 125*OpusFrameSamples)
	}
	wantDur := (int64(125*OpusFrameSamples) - 312) / 48
	if w.DurationMs() != wantDur {
		t.Fatalf("DurationMs = %d, want %d", w.DurationMs(), wantDur)
	}

	raw := w.FlushEOS()
	pages := parseOggStream(t, raw)
	// Page 0: OpusHead, Page 1: OpusTags, Page 2: 50 pkts, Page 3: 50 pkts, Page 4: 25 pkts + EOS.
	if len(pages) != 5 {
		t.Fatalf("got %d pages, want 5", len(pages))
	}
	wantGranules := []int64{0, 0, 50 * 960, 100 * 960, 125 * 960}
	for i, p := range pages {
		if p.PageSeq != uint32(i) {
			t.Fatalf("page %d seq = %d", i, p.PageSeq)
		}
		if p.GranulePos != wantGranules[i] {
			t.Fatalf("page %d granule = %d, want %d", i, p.GranulePos, wantGranules[i])
		}
	}
	if pages[0].Flags != oggFlagBOS {
		t.Fatalf("page 0 missing BOS")
	}
	for i := 1; i < len(pages)-1; i++ {
		if pages[i].Flags != 0 {
			t.Fatalf("page %d unexpected flags 0x%02x", i, pages[i].Flags)
		}
	}
	if pages[len(pages)-1].Flags != oggFlagEOS {
		t.Fatalf("last page flags = 0x%02x, want EOS", pages[len(pages)-1].Flags)
	}

	// Second FlushEOS is a no-op; subsequent WritePacket fails with ErrStreamClosed.
	if extra := w.FlushEOS(); extra != nil {
		t.Fatalf("second FlushEOS returned %d bytes, want nil", len(extra))
	}
	if err := w.WritePacket(silentOpusPacket); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("WritePacket after FlushEOS = %v, want ErrStreamClosed", err)
	}
}

func TestOggWriterEmptyStreamEmitsSilentPacket(t *testing.T) {
	w := NewOggWriter(99, 312)
	if err := w.WritePacket(nil); !errors.Is(err, ErrEmptyPacket) {
		t.Fatalf("WritePacket(nil) = %v, want ErrEmptyPacket", err)
	}

	raw := w.FlushEOS()
	pages := parseOggStream(t, raw)
	if len(pages) != 3 {
		t.Fatalf("empty FlushEOS emitted %d pages, want 3 (Head, Tags, Silent+EOS)", len(pages))
	}
	if pages[2].Flags != oggFlagEOS {
		t.Fatalf("page 2 flags = 0x%02x, want EOS", pages[2].Flags)
	}
	if pages[2].GranulePos != OpusFrameSamples {
		t.Fatalf("page 2 granule = %d, want %d", pages[2].GranulePos, OpusFrameSamples)
	}
	pkts := extractOggPackets(t, pages)
	if len(pkts) != 3 || !bytes.Equal(pkts[2], silentOpusPacket) {
		t.Fatalf("silent fallback packet = %x, want %x", pkts[2], silentOpusPacket)
	}
	if w.DurationMs() != (OpusFrameSamples-312)/48 {
		t.Fatalf("DurationMs = %d, want %d", w.DurationMs(), (OpusFrameSamples-312)/48)
	}
}

func TestOggWriterLacingEdgeCases(t *testing.T) {
	makePkt := func(n int, seed byte) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = seed ^ byte(i)
		}
		return b
	}

	// Test exact multiples of 255, >255 packets, early 255-segment flush, and
	// spanning packets > 65024 bytes (both exact multiple 65025 and 70000).
	inputs := [][]byte{
		makePkt(1, 0x11),
		makePkt(254, 0x22),
		makePkt(255, 0x33),   // exact multiple of 255 -> [255, 0]
		makePkt(256, 0x44),   // [255, 1]
		makePkt(510, 0x55),   // exact 2*255 -> [255, 255, 0]
		makePkt(300, 0x66),   // [255, 45]
		makePkt(4000, 0x77),  // 16 segments
		makePkt(65025, 0x88), // exact 255*255 -> spans onto continuation page with [0]
		makePkt(70000, 0x99), // >255*255 -> spans across 2 pages with continuation
		makePkt(510, 0xAA),
	}

	w := NewOggWriter(0x55AA55AA, 0)
	for i, pkt := range inputs {
		if err := w.WritePacket(pkt); err != nil {
			t.Fatalf("WritePacket[%d] (len=%d): %v", i, len(pkt), err)
		}
	}
	raw := w.FlushEOS()
	pages := parseOggStream(t, raw)

	// Verify exact lacing values for the 255 and 510 packets on page 2.
	p2 := pages[2]
	// Packet 0 (1): [1]
	// Packet 1 (254): [254]
	// Packet 2 (255): [255, 0]
	// Packet 3 (256): [255, 1]
	// Packet 4 (510): [255, 255, 0]
	// Packet 5 (300): [255, 45]
	wantPrefix := []byte{1, 254, 255, 0, 255, 1, 255, 255, 0, 255, 45}
	if len(p2.Segments) < len(wantPrefix) || !bytes.Equal(p2.Segments[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("page 2 lacing prefix = %v, want %v", p2.Segments, wantPrefix)
	}

	// Verify intermediate spanning page carries granule_position == -1 and next
	// page carries oggFlagContinued.
	sawSpanning := false
	for i := 2; i < len(pages)-1; i++ {
		if pages[i].GranulePos == -1 {
			sawSpanning = true
			if pages[i+1].Flags&oggFlagContinued == 0 {
				t.Fatalf("page %d follows granule=-1 page %d without continued flag", i+1, i)
			}
		}
	}
	if !sawSpanning {
		t.Fatalf("expected at least one spanning page with granule=-1")
	}

	// Reassemble every packet and check byte-for-byte equality.
	pkts := extractOggPackets(t, pages)
	if len(pkts) != 2+len(inputs) {
		t.Fatalf("extracted %d packets (including headers), want %d", len(pkts), 2+len(inputs))
	}
	for i, want := range inputs {
		if !bytes.Equal(pkts[2+i], want) {
			t.Fatalf("packet %d mismatch: got len=%d, want len=%d", i, len(pkts[2+i]), len(want))
		}
	}
}

func TestOggWriterEarlySegmentFlush(t *testing.T) {
	// Each 3500-byte packet needs 3500/255 + 1 = 14 lacing segments.
	// 18 * 14 = 252 segments fits on one page; the 19th would need 266 > 255,
	// forcing an early page flush well before the 50-packet cap.
	w := NewOggWriter(7, 312)
	pkt := bytes.Repeat([]byte{0xAB}, 3500)
	for range 20 {
		if err := w.WritePacket(pkt); err != nil {
			t.Fatalf("WritePacket: %v", err)
		}
	}
	raw := w.FlushEOS()
	pages := parseOggStream(t, raw)
	// Page 0: Head, Page 1: Tags, Page 2: 18 packets (252 segs), Page 3: 2 packets (28 segs, EOS).
	if len(pages) != 4 {
		t.Fatalf("got %d pages, want 4", len(pages))
	}
	if len(pages[2].Segments) != 18*14 {
		t.Fatalf("page 2 segments = %d, want %d", len(pages[2].Segments), 18*14)
	}
	if len(pages[3].Segments) != 2*14 {
		t.Fatalf("page 3 segments = %d, want %d", len(pages[3].Segments), 2*14)
	}
	if pages[3].Flags != oggFlagEOS {
		t.Fatalf("page 3 flags = 0x%02x, want EOS", pages[3].Flags)
	}
}

func TestOggWriterMultiChunkConcatenation(t *testing.T) {
	w := NewOggWriter(0x01020304, 312)
	var chunks [][]byte

	// Write 265 packets across 3 drained chunks plus final EOS chunk.
	for i := range 265 {
		if err := w.WritePacket(silentOpusPacket); err != nil {
			t.Fatalf("WritePacket(%d): %v", i, err)
		}
		if i == 74 || i == 179 {
			w.FlushPage()
			chunk := w.DrainPages()
			if len(chunk) == 0 {
				t.Fatalf("DrainPages at i=%d returned empty", i)
			}
			// Every drained chunk must consist solely of complete Ogg pages.
			_ = parseOggStream(t, chunk)
			chunks = append(chunks, chunk)
		}
	}
	finalChunk := w.FlushEOS()
	if len(finalChunk) == 0 {
		t.Fatalf("FlushEOS returned empty")
	}
	_ = parseOggStream(t, finalChunk)
	chunks = append(chunks, finalChunk)

	if len(chunks) != 3 {
		t.Fatalf("got %d chunks, want 3", len(chunks))
	}

	var combined bytes.Buffer
	for _, c := range chunks {
		combined.Write(c)
	}

	pages := parseOggStream(t, combined.Bytes())
	if pages[0].Flags != oggFlagBOS {
		t.Fatalf("combined stream missing BOS on page 0")
	}
	if pages[len(pages)-1].Flags != oggFlagEOS {
		t.Fatalf("combined stream missing EOS on last page")
	}
	for i, p := range pages {
		if p.PageSeq != uint32(i) {
			t.Fatalf("combined page %d has seq %d", i, p.PageSeq)
		}
		if p.Serial != 0x01020304 {
			t.Fatalf("combined page %d has serial 0x%x", i, p.Serial)
		}
	}
	pkts := extractOggPackets(t, pages)
	if len(pkts) != 2+265 {
		t.Fatalf("combined packet count = %d, want %d", len(pkts), 2+265)
	}
}

func TestBuildCrashRecoveryEOSPage(t *testing.T) {
	w := NewOggWriter(0xDEADBEEF, 312)
	for range 100 {
		if err := w.WritePacket(silentOpusPacket); err != nil {
			t.Fatalf("WritePacket: %v", err)
		}
	}
	// Simulate crash after flushing chunks (no FlushEOS called).
	chunk := w.DrainPages()
	savedSerial := w.Serial()
	savedNextSeq := w.NextPageSeq()
	savedGranule := w.GranulePos()

	eos := BuildCrashRecoveryEOSPage(savedSerial, savedNextSeq, savedGranule)
	if len(eos) != oggHeaderSize {
		t.Fatalf("crash-recovery EOS page length = %d, want %d", len(eos), oggHeaderSize)
	}

	recovered := append(append([]byte(nil), chunk...), eos...)
	pages := parseOggStream(t, recovered)
	if len(pages) != 5 { // Head, Tags, 50 pkts, 50 pkts, EOS
		t.Fatalf("recovered stream has %d pages, want 5", len(pages))
	}
	last := pages[len(pages)-1]
	if last.Flags != oggFlagEOS {
		t.Fatalf("last page flags = 0x%02x, want EOS", last.Flags)
	}
	if last.Serial != savedSerial || last.PageSeq != savedNextSeq || last.GranulePos != savedGranule {
		t.Fatalf("EOS page header mismatch: serial=0x%x seq=%d granule=%d", last.Serial, last.PageSeq, last.GranulePos)
	}
	if len(last.Segments) != 0 || len(last.Body) != 0 {
		t.Fatalf("EOS page must have 0 segments and empty body")
	}
}

func TestOggWriterFFprobeValidation(t *testing.T) {
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	verifyWithFFmpeg := func(t *testing.T, name string, data []byte, wantMinDurSec float64) {
		t.Helper()
		path := filepath.Join(t.TempDir(), name+".ogg")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("write temp ogg: %v", err)
		}

		// Decode full stream with ffmpeg -v error to catch any CRC, lacing, or packet error.
		dec := exec.Command(ffmpegPath, "-v", "error", "-i", path, "-f", "null", "-")
		if out, err := dec.CombinedOutput(); err != nil || len(bytes.TrimSpace(out)) != 0 {
			t.Fatalf("ffmpeg decode failed for %s: err=%v output=%q", name, err, string(out))
		}

		probe := exec.Command(ffprobePath,
			"-v", "error",
			"-show_entries", "format=duration:stream=codec_name,channels,sample_rate",
			"-of", "default=noprint_wrappers=1",
			path,
		)
		out, err := probe.CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe failed for %s: err=%v output=%q", name, err, string(out))
		}
		kv := make(map[string]string)
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if k, v, ok := strings.Cut(line, "="); ok {
				kv[k] = v
			}
		}
		if kv["codec_name"] != "opus" || kv["channels"] != "1" || kv["sample_rate"] != "48000" {
			t.Fatalf("ffprobe metadata mismatch for %s: %v", name, kv)
		}
		dur, err := strconv.ParseFloat(kv["duration"], 64)
		if err != nil || math.IsNaN(dur) || dur < wantMinDurSec {
			t.Fatalf("ffprobe duration for %s = %q (want >= %.2fs)", name, kv["duration"], wantMinDurSec)
		}
	}

	t.Run("multi_chunk_normal", func(t *testing.T) {
		w := NewOggWriter(1001, 312)
		var buf bytes.Buffer
		for i := range 150 { // 3 seconds
			if err := w.WritePacket(silentOpusPacket); err != nil {
				t.Fatalf("WritePacket: %v", err)
			}
			if i == 74 {
				w.FlushPage()
				buf.Write(w.DrainPages())
			}
		}
		buf.Write(w.FlushEOS())
		verifyWithFFmpeg(t, "multi_chunk", buf.Bytes(), 2.9)
	})

	t.Run("empty_stream_fallback_silence", func(t *testing.T) {
		w := NewOggWriter(1002, 312)
		verifyWithFFmpeg(t, "empty_fallback", w.FlushEOS(), 0.01)
	})

	t.Run("crash_recovery_eos", func(t *testing.T) {
		w := NewOggWriter(1003, 312)
		for range 100 { // 2 seconds
			if err := w.WritePacket(silentOpusPacket); err != nil {
				t.Fatalf("WritePacket: %v", err)
			}
		}
		chunk := w.DrainPages()
		eos := BuildCrashRecoveryEOSPage(w.Serial(), w.NextPageSeq(), w.GranulePos())
		verifyWithFFmpeg(t, "crash_recovery", append(chunk, eos...), 1.9)
	})
}
