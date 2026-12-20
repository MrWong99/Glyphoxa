package fvtt

import (
	"archive/zip"
	"bytes"
	"cmp"
	"math"
	"slices"
)

// meterSlack is what an archive may read on top of meterFactor times its
// size: the local headers, which are read once to place an entry and once
// more to open it.
const (
	meterFactor = 4
	meterSlack  = 1 << 20
)

// meteredSource is the io.ReaderAt archive/zip reads an archive through. It
// counts the compressed bytes read, which is the one measure of a deflate
// stream's cost the stream cannot understate: a megabyte of empty blocks
// inflates to nothing, so nothing that counts output ever sees it.
//
// Every pollEvery bytes read it calls check, and it fails every read once
// check has failed or once more than its budget was read. An honest archive
// is read about once (a NeDB file twice, an asset once per conversion that
// asks for it), so the budget is a small multiple of the archive's size.
//
// The source outlives the Read: the World's assets are inflated through it
// later, under the same budget and, by then, under the context alone.
// assetPollEvery is the compressed-byte interval between pacer/context polls
// on an asset meter after Read returns. Empty dynamic deflate blocks can make
// compress/flate allocate ~1,100× their compressed size in Huffman link tables
// while emitting zero bytes; polling every 4 KiB keeps the overshoot between
// two ticks near 4–5 MiB instead of ~60–75 MiB (#744).
const assetPollEvery = 4 << 10

type meteredSource struct {
	src      *bytes.Reader
	left     int64
	unpolled int64
	// pollEvery overrides the default pollEvery when > 0 (used by asset meters
	// after Read finishes).
	pollEvery int64
	check     func() error
	// err is what ended the source: ErrTooLarge, or check's error.
	err error
	// read counts the bytes read, for the tests.
	read int64
}

func newMeteredSource(data []byte, check func() error) *meteredSource {
	budget := int64(math.MaxInt64)
	if n := int64(len(data)); n < (math.MaxInt64-meterSlack)/meterFactor {
		budget = meterFactor*n + meterSlack
	}
	return &meteredSource{src: bytes.NewReader(data), left: budget, check: check}
}

func (m *meteredSource) ReadAt(p []byte, off int64) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	n, err := m.src.ReadAt(p, off)
	m.read += int64(n)
	if m.left -= int64(n); m.left < 0 {
		m.left, m.err = 0, ErrTooLarge
		return 0, m.err
	}
	limit := m.pollEvery
	if limit <= 0 {
		limit = pollEvery
	}
	if m.unpolled += int64(n) + stepCost; m.unpolled >= limit {
		m.unpolled = 0
		if stop := m.check(); stop != nil {
			m.err = stop
			return 0, stop
		}
	}
	return n, err
}

// overlapping reports an archive in which two entries share compressed
// bytes. No tool writes one, and it is how a small file holds any amount of
// work: twenty thousand directory records over one stream are twenty
// thousand streams to inflate. It is decided from the entries' offsets and
// compressed sizes, before anything is inflated.
//
// An entry whose local header cannot be read has no place; it cannot be
// opened either.
func overlapping(files []*zip.File) bool {
	type span struct{ from, to int64 }
	spans := make([]span, 0, len(files))
	for _, f := range files {
		if f.CompressedSize64 == 0 {
			continue
		}
		at, err := f.DataOffset()
		if err != nil || at < 0 {
			continue
		}
		size := int64(min(f.CompressedSize64, uint64(math.MaxInt64-at)))
		spans = append(spans, span{from: at, to: at + size})
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	end := int64(0)
	for _, s := range spans {
		if s.from < end {
			return true
		}
		end = max(end, s.to)
	}
	return false
}
