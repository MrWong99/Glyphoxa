// Package recording implements GM-controlled Voice Session audio recording:
// pure-Go RFC 3533 / RFC 7845 Ogg/Opus muxing, Opus decode/encode bindings,
// bounded-memory chunked streaming, real-time segment mixing, retention purge,
// and HTTP Range playback.
package recording

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
)

const (
	// OpusSampleRate is the 48 kHz clock mandated by RFC 7845 for Ogg/Opus
	// granule positions and input sample rate metadata.
	OpusSampleRate = 48000

	// OpusFrameMs is the duration of one standard Opus audio packet (20 ms).
	OpusFrameMs = 20

	// OpusFrameSamples is the number of 48 kHz PCM samples in one 20 ms Opus
	// packet (960 samples).
	OpusFrameSamples = OpusSampleRate * OpusFrameMs / 1000

	// oggHeaderSize is the fixed Ogg page header size before the segment table
	// (RFC 3533 §6: 4+1+1+8+4+4+4+1 = 27 bytes).
	oggHeaderSize = 27

	// oggFlagContinued marks a page that begins with a packet continued from
	// the preceding page (RFC 3533 §6).
	oggFlagContinued byte = 0x01
	// oggFlagBOS marks the Beginning Of Stream page (OpusHead).
	oggFlagBOS byte = 0x02
	// oggFlagEOS marks the End Of Stream page.
	oggFlagEOS byte = 0x04

	// oggMaxSegments is the maximum number of lacing entries per Ogg page.
	oggMaxSegments = 255

	// oggMaxPacketsPerPage caps audio pages at 50 × 20 ms = 1 second for ~1 s
	// seek granularity.
	oggMaxPacketsPerPage = 50

	// opusVendor is the RFC 7845 §5.2 vendor string written into OpusTags.
	opusVendor = "Glyphoxa"
)

var (
	// ErrStreamClosed is returned when WritePacket is called after FlushEOS.
	ErrStreamClosed = errors.New("recording: ogg stream already finalized")

	// ErrEmptyPacket is returned when WritePacket receives a zero-length
	// packet; RFC 7845 §4.7 forbids zero-length Opus packets in Ogg streams.
	ErrEmptyPacket = errors.New("recording: empty opus packet")

	// silentOpusPacket is the canonical 3-byte RFC 6716 20 ms mono Opus silence
	// frame (config 31, mono, 1 frame). Used by FlushEOS when a recording stops
	// before any audio packet has been written so the resulting .ogg is valid.
	silentOpusPacket = []byte{0xF8, 0xFF, 0xFE}
)

// oggCRCTable is the precomputed lookup table for the RFC 3533 §6 Ogg CRC-32:
// polynomial 0x04C11DB7, MSB-first, unreflected, initial value 0, final XOR 0.
// This is NOT IEEE CRC-32 (crc32.IEEE uses reflected polynomial 0xEDB88320 and
// inverted init/final values).
var oggCRCTable = func() [256]uint32 {
	var tbl [256]uint32
	for i := range tbl {
		r := uint32(i) << 24
		for range 8 {
			if r&0x80000000 != 0 {
				r = (r << 1) ^ 0x04C11DB7
			} else {
				r <<= 1
			}
		}
		tbl[i] = r
	}
	return tbl
}()

// oggCRC32 computes the RFC 3533 §6 CRC-32 checksum over data.
func oggCRC32(data []byte) uint32 {
	var crc uint32
	for _, b := range data {
		crc = (crc << 8) ^ oggCRCTable[((crc>>24)^uint32(b))&0xFF]
	}
	return crc
}

// OggWriter muxes mono 48 kHz 20 ms Opus packets into a single continuous
// RFC 3533 / RFC 7845 logical Ogg/Opus bitstream.
//
// Completed Ogg pages accumulate in an internal buffer and can be drained on
// strict page boundaries via [OggWriter.DrainPages] (optionally preceded by
// [OggWriter.FlushPage]). Concatenating all drained chunks followed by the
// bytes returned by [OggWriter.FlushEOS] yields one valid, seekable .ogg file.
//
// OggWriter is not safe for concurrent use; callers serialize writes on a
// single owner goroutine.
type OggWriter struct {
	serial      uint32
	preSkip     uint16
	nextPageSeq uint32
	granulePos  int64

	hasAudio bool
	closed   bool

	// completedPages holds complete, checksummed Ogg pages ready for draining.
	completedPages bytes.Buffer

	// pending holds audio packets staged for the current page.
	pendingPackets [][]byte
	pendingSegs    int
	pendingGranule int64
}

// NewOggWriter creates a single-stream Ogg/Opus writer with the given bitstream
// serial number and encoder pre-skip (samples at 48 kHz, typically 312 for
// libopus VoIP). Page 0 (OpusHead, BOS) and Page 1 (OpusTags) are immediately
// staged into the completed-pages buffer.
func NewOggWriter(serial uint32, preSkip uint16) *OggWriter {
	w := &OggWriter{
		serial:  serial,
		preSkip: preSkip,
	}
	w.emitPage(oggFlagBOS, 0, [][]byte{buildOpusHead(preSkip)})
	w.emitPage(0x00, 0, [][]byte{buildOpusTags(opusVendor)})
	return w
}

// Serial returns the Ogg logical bitstream serial number.
func (w *OggWriter) Serial() uint32 { return w.serial }

// PreSkip returns the RFC 7845 pre-skip sample count written in OpusHead.
func (w *OggWriter) PreSkip() uint16 { return w.preSkip }

// NextPageSeq returns the Ogg page_sequence_number that will be assigned to the
// next emitted page. After calling [OggWriter.FlushPage] and
// [OggWriter.DrainPages], this is the exact sequence number to persist for
// crash-recovery EOS synthesis.
func (w *OggWriter) NextPageSeq() uint32 { return w.nextPageSeq }

// GranulePos returns the cumulative 48 kHz granule position after all packets
// accepted by [OggWriter.WritePacket] (and [OggWriter.FlushEOS] if a fallback
// silent packet was synthesized).
func (w *OggWriter) GranulePos() int64 { return w.granulePos }

// DurationMs returns the playable audio duration in milliseconds per RFC 7845:
// max(0, (GranulePos - PreSkip) / 48).
func (w *OggWriter) DurationMs() int64 {
	if w.granulePos <= int64(w.preSkip) {
		return 0
	}
	return (w.granulePos - int64(w.preSkip)) / (OpusSampleRate / 1000)
}

// BufferedBytes returns the byte length of complete Ogg pages currently
// awaiting [OggWriter.DrainPages].
func (w *OggWriter) BufferedBytes() int { return w.completedPages.Len() }

// WritePacket appends one 20 ms Opus packet to the stream, advancing the
// granule position by 960 samples (20 ms at 48 kHz). Completed pages are
// flushed automatically at 50 packets (1 s) or whenever lacing segments would
// exceed 255.
func (w *OggWriter) WritePacket(packet []byte) error {
	if w.closed {
		return ErrStreamClosed
	}
	if len(packet) == 0 {
		return ErrEmptyPacket
	}

	w.granulePos += OpusFrameSamples
	w.hasAudio = true

	segs := packetSegmentCount(len(packet))

	// Pathological packet requiring more than 255 lacing entries (> 65024 bytes):
	// flush any staged packets first, then span this packet across continuation
	// pages per RFC 3533 §6.
	if segs > oggMaxSegments {
		w.FlushPage()
		w.emitSpanningPacket(packet, w.granulePos, 0x00)
		return nil
	}

	// Flush the staged page early if adding this packet would overflow either
	// the 255-segment Ogg limit or the 50-packet (1 s) page cadence.
	if len(w.pendingPackets) > 0 &&
		(len(w.pendingPackets) >= oggMaxPacketsPerPage || w.pendingSegs+segs > oggMaxSegments) {
		w.flushPendingPage(0x00)
	}

	// Copy packet bytes so caller buffer reuse cannot mutate staged audio.
	pktCopy := make([]byte, len(packet))
	copy(pktCopy, packet)

	w.pendingPackets = append(w.pendingPackets, pktCopy)
	w.pendingSegs += segs
	w.pendingGranule = w.granulePos

	if len(w.pendingPackets) >= oggMaxPacketsPerPage || w.pendingSegs >= oggMaxSegments {
		w.flushPendingPage(0x00)
	}
	return nil
}

// FlushPage flushes any staged audio packets into a complete non-EOS Ogg page.
// Calling FlushPage before [OggWriter.DrainPages] ensures every packet written
// so far is included in the drained chunk and aligns [OggWriter.NextPageSeq]
// and [OggWriter.GranulePos] with the chunk boundary.
func (w *OggWriter) FlushPage() {
	if w.closed || len(w.pendingPackets) == 0 {
		return
	}
	w.flushPendingPage(0x00)
}

// DrainPages returns all complete Ogg pages accumulated since the previous
// drain and resets the internal buffer. Returns nil if no complete pages are
// buffered. The returned slice is detached from the writer's internal storage.
func (w *OggWriter) DrainPages() []byte {
	if w.completedPages.Len() == 0 {
		return nil
	}
	out := make([]byte, w.completedPages.Len())
	copy(out, w.completedPages.Bytes())
	w.completedPages.Reset()
	return out
}

// FlushEOS finalizes the logical Ogg/Opus bitstream by emitting the EOS page
// and returning all remaining complete pages (including any previously
// undrained pages). If no audio packet has been written yet, one valid 20 ms
// silent Opus packet is emitted on the EOS page so the resulting .ogg stream
// is always valid and decodable. Calling FlushEOS more than once returns nil.
func (w *OggWriter) FlushEOS() []byte {
	if w.closed {
		return nil
	}
	w.closed = true

	switch {
	case !w.hasAudio:
		w.granulePos += OpusFrameSamples
		w.hasAudio = true
		w.emitPage(oggFlagEOS, w.granulePos, [][]byte{silentOpusPacket})
	case len(w.pendingPackets) > 0:
		w.flushPendingPage(oggFlagEOS)
	default:
		page := BuildCrashRecoveryEOSPage(w.serial, w.nextPageSeq, w.granulePos)
		w.completedPages.Write(page)
		w.nextPageSeq++
	}

	return w.DrainPages()
}

// BuildCrashRecoveryEOSPage synthesizes a standalone 27-byte RFC 3533 / RFC
// 7845 valid End-Of-Stream Ogg page (header_type = 0x04, page_segments = 0,
// valid Ogg CRC-32). Appending this page to a truncated recording whose
// previous chunks ended on page boundaries produces a valid, seekable .ogg
// file without re-encoding.
//
// Note: page_segments MUST be 0 (27 bytes total) rather than a 1-segment
// zero-byte lacing entry (28 bytes), because RFC 7845 §4.7 forbids zero-length
// Opus packets and demuxers such as FFmpeg reject them.
func BuildCrashRecoveryEOSPage(serial, pageSeq uint32, granulePos int64) []byte {
	return encodeOggPage(oggFlagEOS, uint64(granulePos), serial, pageSeq, nil, nil)
}

// flushPendingPage emits w.pendingPackets as one Ogg page with the given flags
// and clears the staging slice.
func (w *OggWriter) flushPendingPage(flags byte) {
	if len(w.pendingPackets) == 0 {
		return
	}
	w.emitPage(flags, w.pendingGranule, w.pendingPackets)
	w.pendingPackets = w.pendingPackets[:0]
	w.pendingSegs = 0
}

// emitPage builds and appends one Ogg page containing packets (whose combined
// lacing count must be <= 255) and advances nextPageSeq.
func (w *OggWriter) emitPage(flags byte, granulePos int64, packets [][]byte) {
	var segTable [oggMaxSegments]byte
	segIdx := 0
	bodyLen := 0
	for _, pkt := range packets {
		bodyLen += len(pkt)
		rem := len(pkt)
		for rem >= 255 {
			segTable[segIdx] = 255
			segIdx++
			rem -= 255
		}
		segTable[segIdx] = byte(rem)
		segIdx++
	}

	body := make([]byte, 0, bodyLen)
	for _, pkt := range packets {
		body = append(body, pkt...)
	}

	page := encodeOggPage(flags, uint64(granulePos), w.serial, w.nextPageSeq, segTable[:segIdx], body)
	w.completedPages.Write(page)
	w.nextPageSeq++
}

// emitSpanningPacket splits a single packet requiring >255 lacing entries
// across multiple Ogg pages using continuation flags (0x01) and granulePos = -1
// on intermediate pages per RFC 3533 §6.
func (w *OggWriter) emitSpanningPacket(packet []byte, granulePos int64, finalFlags byte) {
	const fullPagePayload = oggMaxSegments * 255 // 65025 bytes

	var fullSegs [oggMaxSegments]byte
	for i := range fullSegs {
		fullSegs[i] = 255
	}

	off := 0
	continued := false
	for len(packet)-off >= fullPagePayload {
		flags := byte(0x00)
		if continued {
			flags |= oggFlagContinued
		}
		page := encodeOggPage(flags, math.MaxUint64, w.serial, w.nextPageSeq, fullSegs[:], packet[off:off+fullPagePayload])
		w.completedPages.Write(page)
		w.nextPageSeq++
		off += fullPagePayload
		continued = true
	}

	// Emit the final page carrying the remaining bytes (including the
	// terminating <255 lacing entry, which is 0 when len(packet) is an exact
	// multiple of 65025).
	rem := packet[off:]
	var tailSegs [oggMaxSegments]byte
	segIdx := 0
	n := len(rem)
	for n >= 255 {
		tailSegs[segIdx] = 255
		segIdx++
		n -= 255
	}
	tailSegs[segIdx] = byte(n)
	segIdx++

	flags := finalFlags
	if continued {
		flags |= oggFlagContinued
	}
	page := encodeOggPage(flags, uint64(granulePos), w.serial, w.nextPageSeq, tailSegs[:segIdx], rem)
	w.completedPages.Write(page)
	w.nextPageSeq++
}

// encodeOggPage serializes one RFC 3533 Ogg page with its CRC-32 checksum.
func encodeOggPage(flags byte, granulePos uint64, serial, pageSeq uint32, segTable, body []byte) []byte {
	page := make([]byte, oggHeaderSize+len(segTable)+len(body))
	copy(page[0:4], "OggS")
	page[4] = 0x00 // stream_structure_version
	page[5] = flags
	binary.LittleEndian.PutUint64(page[6:14], granulePos)
	binary.LittleEndian.PutUint32(page[14:18], serial)
	binary.LittleEndian.PutUint32(page[18:22], pageSeq)
	// Bytes [22:26] remain zero during CRC computation.
	page[26] = byte(len(segTable))
	copy(page[oggHeaderSize:], segTable)
	copy(page[oggHeaderSize+len(segTable):], body)

	crc := oggCRC32(page)
	binary.LittleEndian.PutUint32(page[22:26], crc)
	return page
}

// packetSegmentCount returns the number of RFC 3533 lacing values required for
// a packet of length n bytes (exact multiples of 255 require a trailing 0 byte).
func packetSegmentCount(n int) int {
	return n/255 + 1
}

// buildOpusHead builds the 19-byte RFC 7845 §5.1 OpusHead identification header
// for 1-channel (mono) 48 kHz audio with zero output gain and mapping family 0.
func buildOpusHead(preSkip uint16) []byte {
	buf := make([]byte, 19)
	copy(buf[0:8], "OpusHead")
	buf[8] = 1 // version
	buf[9] = 1 // output channel count (mono)
	binary.LittleEndian.PutUint16(buf[10:12], preSkip)
	binary.LittleEndian.PutUint32(buf[12:16], OpusSampleRate)
	binary.LittleEndian.PutUint16(buf[16:18], 0) // output gain (0 dB)
	buf[18] = 0                                  // channel mapping family 0
	return buf
}

// buildOpusTags builds the RFC 7845 §5.2 OpusTags comment header with the given
// vendor string and zero user comments.
func buildOpusTags(vendor string) []byte {
	buf := make([]byte, 8+4+len(vendor)+4)
	copy(buf[0:8], "OpusTags")
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(vendor)))
	copy(buf[12:12+len(vendor)], vendor)
	binary.LittleEndian.PutUint32(buf[12+len(vendor):], 0) // user comment list length
	return buf
}
