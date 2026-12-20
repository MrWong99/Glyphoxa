package fvtt

import (
	"archive/zip"
	"errors"
	"io"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
)

// assetEntry is one file of the upload that a document's src may point at.
// A zip entry stays compressed until somebody asks for it.
type assetEntry struct {
	// path is the lowercased, cleaned archive path. It is kept whole: split
	// into segments, an archive of deep paths would cost several times its
	// own size here.
	path  string
	file  *zip.File
	meter *meteredSource
	data  []byte
	// bad records an entry that turned out unreadable or too large, so that
	// asking again costs nothing.
	bad bool
}

type resolvedEntry struct {
	entry     *assetEntry
	exhausted bool
}

// assetStore is the reader's assetIndex. Entries are bucketed by file name,
// the one segment every match must share.
type assetStore struct {
	mu     sync.Mutex
	byName map[string][]*assetEntry
	// byPath finds an exact path without scanning its bucket; the first
	// entry added under a path keeps it.
	byPath   map[string]*assetEntry
	maxBytes int64

	// work is what remains of the bytes the store may still inflate. Every
	// inflation draws on it, a repeated one too: the bytes are not kept, so
	// a caller that alternates between two large images inflates them again
	// each time, and without this the cost of a World would be lookups times
	// size rather than something the upload bounds.
	work int64
	// last and lastData hold the most recently inflated entry, so that the
	// usual "is it there?" followed by "give it to me" inflates once. One
	// entry, not all of them: a cache of everything asked for would pin the
	// whole archive, inflated, for as long as the World lives.
	last     *assetEntry
	lastData []byte
	// resolved remembers which entry a src path matched (nil for none):
	// matching scans every entry sharing the file name.
	resolved map[string]resolvedEntry
	// scan is what remains of the bytes of entry paths the store may still
	// compare while matching, the bound on that scan for srcs not seen
	// before.
	scan int64
	// inflations counts the entries actually inflated, for the tests.
	inflations int
}

var _ assetIndex = (*assetStore)(nil)

// Bounds on matching. A real import asks for a few hundred distinct srcs,
// each scanning the handful of entries that share its file name.
const (
	maxResolvedSrcs = 4096
	assetScanBytes  = 256 << 20
)

func newAssetStore(maxBytes, work int64) *assetStore {
	return &assetStore{
		byName:   map[string][]*assetEntry{},
		byPath:   map[string]*assetEntry{},
		maxBytes: maxBytes,
		work:     work,
		resolved: map[string]resolvedEntry{},
		scan:     assetScanBytes,
	}
}

func (s *assetStore) add(name string, e *assetEntry) {
	e.path = strings.ToLower(name)
	base := baseName(e.path)
	s.byName[base] = append(s.byName[base], e)
	if _, taken := s.byPath[e.path]; !taken {
		s.byPath[e.path] = e
	}
}

func (s *assetStore) addFile(name string, f *zip.File, meter *meteredSource) {
	// archive/zip leaves each record's extra field as a slice of the buffer
	// it read the name, extra field and comment into, which keeps that buffer
	// alive for as long as the entry is indexed. Nothing reads it after the
	// archive is opened.
	f.Extra = nil
	s.add(name, &assetEntry{file: f, meter: meter})
}

func (s *assetStore) addBytes(name string, data []byte) {
	s.add(name, &assetEntry{data: data})
}

// cleanPath normalizes an archive or upload path: forward slashes, no
// leading slash, and no "." or ".." segments. Nothing is ever written to
// disk, so a traversal name is harmless; cleaning it just makes it an
// ordinary key.
func cleanPath(name string) string {
	name = strings.ReplaceAll(name, `\`, "/")
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

// baseName is the last segment of a cleaned path.
func baseName(p string) string {
	return p[strings.LastIndexByte(p, '/')+1:]
}

// srcCandidates turns a document's src into the lowercased, cleaned paths to
// match, most likely reading first. It returns nothing for a src that is not
// a path inside Foundry's Data directory: this package never fetches.
func srcCandidates(src string) []string {
	src = strings.TrimSpace(src)
	lower := strings.ToLower(src)
	if src == "" || strings.Contains(src, "://") || strings.HasPrefix(src, "//") ||
		strings.HasPrefix(src, `\\`) || strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "blob:") {
		return nil
	}
	var out []string
	add := func(raw string) {
		if decoded, err := url.PathUnescape(raw); err == nil {
			raw = decoded
		}
		p := strings.ToLower(cleanPath(raw))
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	// A src is a URL, so "?" and "#" open a query and a fragment. Foundry
	// does not reliably percent-encode them in file names though, so the
	// unstripped reading is tried second.
	stripped := src
	if i := strings.IndexAny(stripped, "?#"); i >= 0 {
		stripped = stripped[:i]
	}
	add(stripped)
	add(src)
	return out
}

func (s *assetStore) lookupStatus(src string) ([]byte, AssetStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exhausted := false
	for _, want := range srcCandidates(src) {
		res := s.resolve(want)
		if res.entry != nil {
			return s.read(res.entry)
		}
		if res.exhausted {
			exhausted = true
		}
	}
	if exhausted {
		return nil, AssetAllowanceExhausted
	}
	return nil, AssetMissing
}

// resolve is match, remembered per path.
func (s *assetStore) resolve(want string) resolvedEntry {
	if res, known := s.resolved[want]; known {
		return res
	}
	e, exhausted := s.match(want)
	res := resolvedEntry{entry: e, exhausted: exhausted}
	if len(s.resolved) < maxResolvedSrcs {
		s.resolved[want] = res
	}
	return res
}

// match finds the entry whose path shares the longest run of trailing
// segments with want. The upload's root rarely lines up with Foundry's Data
// directory (a zipped world folder starts at "<world>/", a src at
// "worlds/<world>/"), so the two are compared from the file name backwards.
// An exact path wins outright; otherwise a tie for the longest run is
// ambiguous and matches nothing, which also covers the bare file name shared
// by several entries. Once the scan allowance is used up only exact paths
// match, and the second return value reports that exhaustion.
func (s *assetStore) match(want string) (*assetEntry, bool) {
	var (
		best *assetEntry
		run  int
		tied bool
	)
	if e, exact := s.byPath[want]; exact {
		return e, false
	}
	for _, e := range s.byName[baseName(want)] {
		if s.scan -= int64(len(e.path)) + 1; s.scan < 0 {
			s.scan = 0
			return nil, true
		}
		n := commonSuffix(e.path, want)
		switch {
		case n > run:
			best, run, tied = e, n, false
		case n == run:
			tied = true
		}
	}
	if tied {
		return nil, false
	}
	return best, false
}

// commonSuffix counts the trailing path segments two cleaned paths share.
func commonSuffix(a, b string) int {
	n := 0
	for {
		i, j := strings.LastIndexByte(a, '/'), strings.LastIndexByte(b, '/')
		if a[i+1:] != b[j+1:] {
			return n
		}
		n++
		if i < 0 || j < 0 {
			return n
		}
		a, b = a[:i], b[:j]
	}
}

func (s *assetStore) read(e *assetEntry) ([]byte, AssetStatus) {
	if e.file == nil {
		if int64(len(e.data)) > s.maxBytes {
			return nil, AssetMissing
		}
		return e.data, AssetFound
	}
	if e == s.last {
		return s.lastData, AssetFound
	}
	// Check zip read allowance before consulting e.bad so repeated lookups on
	// an exhausted archive continue to report the allowance cause.
	if e.meter != nil && errors.Is(e.meter.err, ErrTooLarge) {
		return nil, AssetAllowanceExhausted
	}
	// The declared size decides everything before a byte is inflated: over
	// the limit or over what work is left, the entry is not opened. It cannot
	// understate the entry, because archive/zip fails a stream that runs
	// past it and the read below stops at it regardless.
	size := e.file.UncompressedSize64
	if e.bad || size > uint64(s.maxBytes) {
		e.bad = true
		return nil, AssetMissing
	}
	if int64(size) > s.work {
		return nil, AssetAllowanceExhausted
	}
	s.work -= int64(size)
	s.inflations++
	// Dropped before the next one is allocated, so two never coexist here.
	s.last, s.lastData = nil, nil
	data, _, ok, _ := inflateExact(e.file, nil)
	if !ok {
		e.bad = true
		if e.meter != nil && errors.Is(e.meter.err, ErrTooLarge) {
			return nil, AssetAllowanceExhausted
		}
		return nil, AssetMissing
	}
	s.last, s.lastData = e, data
	return data, AssetFound
}

// inflateChunk is how much of an entry is inflated between two calls of
// inflateExact's step: a few milliseconds of work.
const inflateChunk = 256 << 10

// inflateExact reads a zip entry into a buffer of exactly its declared size
// and reports whether the stream held exactly that and passed its checksum.
// n is the number of bytes that came out of the decompressor either way.
// step, when not nil, is told of every piece inflated and ends the read by
// returning an error, which is the only error there is.
func inflateExact(f *zip.File, step func(n int) error) (data []byte, n int64, ok bool, err error) {
	rc, openErr := f.Open()
	if openErr != nil {
		return nil, 0, false, nil
	}
	defer rc.Close()
	data = make([]byte, f.UncompressedSize64)
	got := 0
	for got < len(data) {
		m, readErr := io.ReadFull(rc, data[got:min(got+inflateChunk, len(data))])
		got += m
		if readErr != nil {
			return nil, int64(got), false, nil
		}
		if step != nil {
			if err := step(m); err != nil {
				return nil, int64(got), false, err
			}
		}
	}
	// One more read reaches the end of the stream, where archive/zip checks
	// the size and the checksum.
	var one [1]byte
	extra, readErr := io.ReadFull(rc, one[:])
	if !errors.Is(readErr, io.EOF) {
		return nil, int64(got + extra), false, nil
	}
	return data, int64(got), true, nil
}
