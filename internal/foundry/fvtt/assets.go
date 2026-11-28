package fvtt

import (
	"archive/zip"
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
	path string
	file *zip.File
	data []byte
	// charged records that the entry's bytes were already counted against the
	// expansion budget: a caller that looks the same image up twice must not
	// pay for it twice, or a large world would run dry on repeat lookups.
	charged bool
}

// assetStore is the reader's assetIndex. Entries are bucketed by file name,
// the one segment every match must share.
type assetStore struct {
	mu       sync.Mutex
	byName   map[string][]*assetEntry
	budget   *budget
	maxBytes int64
}

var _ assetIndex = (*assetStore)(nil)

func newAssetStore(b *budget, maxBytes int64) *assetStore {
	return &assetStore{byName: map[string][]*assetEntry{}, budget: b, maxBytes: maxBytes}
}

func (s *assetStore) add(name string, e *assetEntry) {
	e.path = strings.ToLower(name)
	base := baseName(e.path)
	s.byName[base] = append(s.byName[base], e)
}

func (s *assetStore) addFile(name string, f *zip.File) {
	s.add(name, &assetEntry{file: f})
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

func (s *assetStore) lookup(src string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, want := range srcCandidates(src) {
		if e := s.match(want); e != nil {
			return s.read(e)
		}
	}
	return nil, false
}

// match finds the entry whose path shares the longest run of trailing
// segments with want. The upload's root rarely lines up with Foundry's Data
// directory (a zipped world folder starts at "<world>/", a src at
// "worlds/<world>/"), so the two are compared from the file name backwards.
// An exact path wins outright; otherwise a tie for the longest run is
// ambiguous and matches nothing, which also covers the bare file name shared
// by several entries.
func (s *assetStore) match(want string) *assetEntry {
	var (
		best *assetEntry
		run  int
		tied bool
	)
	for _, e := range s.byName[baseName(want)] {
		if e.path == want {
			return e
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
		return nil
	}
	return best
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

func (s *assetStore) read(e *assetEntry) ([]byte, bool) {
	if e.file == nil {
		if int64(len(e.data)) > s.maxBytes {
			return nil, false
		}
		return e.data, true
	}
	if e.file.UncompressedSize64 > uint64(s.maxBytes) {
		return nil, false
	}
	rc, err := e.file.Open()
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	// The declared size is only good for refusing early; the limit on what is
	// actually inflated is what holds against a lying header.
	limit := s.maxBytes
	if !e.charged {
		limit = min(limit, s.budget.remaining())
	}
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if !e.charged {
		if !s.budget.take(int64(len(data))) {
			return nil, false
		}
		e.charged = err == nil && int64(len(data)) <= s.maxBytes
	}
	if err != nil || int64(len(data)) > s.maxBytes {
		return nil, false
	}
	return data, true
}
