package fvtt

import (
	"archive/zip"
	"bytes"
	"cmp"
	"io"
	"math"
	"path"
	"slices"
	"strings"
)

// isZip sniffs a zip by its local-file-header magic; an upload's extension is
// whatever the browser or the GM made of it.
func isZip(data []byte) bool {
	return bytes.HasPrefix(data, []byte("PK\x03\x04"))
}

// archiveEntry is one file of a zip under its cleaned path.
type archiveEntry struct {
	path  string
	lower string
	depth int
	file  *zip.File
}

func (e archiveEntry) dir() string  { return parentDir(e.lower) }
func (e archiveEntry) base() string { return path.Base(e.lower) }

func parentDir(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// inflate reads one zip entry, charging every byte against the running
// budget. ok is false when the entry is unreadable or larger than maxBytes;
// the error is ErrTooLarge once the budget is spent. The entry's declared
// size is only trusted to skip early, never to allocate.
func (r *reader) inflate(f *zip.File, maxBytes int64) ([]byte, bool, error) {
	if f.UncompressedSize64 > uint64(maxBytes) {
		return nil, false, nil
	}
	rc, err := f.Open()
	if err != nil {
		return nil, false, nil
	}
	defer rc.Close()
	left := r.budget.remaining()
	data, err := io.ReadAll(io.LimitReader(rc, min(maxBytes, left)+1))
	if !r.budget.take(int64(len(data))) {
		return nil, false, ErrTooLarge
	}
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false, nil
	}
	return data, true, nil
}

// readZip walks one archive: the world manifest, then the world's databases,
// then loose document files, in that order so that the world's own copy of a
// document wins over a stray export of it. Everything else becomes an asset.
func (r *reader) readZip(data []byte) error {
	// With GODEBUG=zipinsecurepath=0 NewReader reports traversal names as an
	// error but still returns the reader; the names are cleaned below either
	// way.
	zr, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if zr == nil {
		return nil
	}
	if len(zr.File) > r.lim.entries {
		return ErrTooLarge
	}
	var entries []archiveEntry
	names := map[string]struct{}{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			continue
		}
		p := cleanPath(f.Name)
		lower := strings.ToLower(p)
		if p == "" || isArchiveJunk(lower) {
			continue
		}
		if _, dup := names[lower]; dup {
			continue
		}
		names[lower] = struct{}{}
		entries = append(entries, archiveEntry{path: p, lower: lower, depth: strings.Count(lower, "/"), file: f})
	}
	// Archive order is whatever the zip tool chose; sorting makes the result
	// independent of it.
	slices.SortFunc(entries, func(a, b archiveEntry) int {
		return cmp.Or(cmp.Compare(a.depth, b.depth), cmp.Compare(a.lower, b.lower))
	})

	// A directory holding CURRENT is a LevelDB database. Its files are
	// neither documents nor assets, whichever collection it is.
	databases := map[string][]archiveEntry{}
	for _, e := range entries {
		// A CURRENT at the archive root names no collection, and treating
		// the root as a database would swallow the whole upload.
		if e.base() == "current" && e.depth > 0 {
			databases[e.dir()] = nil
		}
	}
	inDatabase := databaseMatcher(databases)
	var loose []archiveEntry
	for _, e := range entries {
		if _, ok := databases[e.dir()]; ok {
			databases[e.dir()] = append(databases[e.dir()], e)
			continue
		}
		if !inDatabase(e.lower) {
			loose = append(loose, e)
		}
	}

	for _, e := range loose {
		if e.base() != "world.json" || underPacks(e.lower) {
			continue
		}
		if r.manifestDepth >= 0 && e.depth >= r.manifestDepth {
			continue
		}
		raw, ok, err := r.inflate(e.file, r.lim.document)
		if err != nil {
			return err
		}
		if ok {
			r.readManifest(raw, e.depth)
		}
	}

	// converted records the collections a LevelDB directory supplied, by the
	// path its NeDB predecessor would have ("<world>/data/journal.db"): v11's
	// migration leaves the old file behind, stale.
	converted := map[string]bool{}
	dirs := make([]string, 0, len(databases))
	for d := range databases {
		dirs = append(dirs, d)
	}
	slices.SortFunc(dirs, func(a, b string) int {
		return cmp.Or(cmp.Compare(strings.Count(a, "/"), strings.Count(b, "/")), cmp.Compare(a, b))
	})
	for _, d := range dirs {
		coll, ok := levelCollections[path.Base(d)]
		if !ok || underPacks(d+"/") {
			continue
		}
		read, err := r.readLevelDB(coll, databases[d])
		if err != nil {
			return err
		}
		if read {
			converted[d+".db"] = true
		} else {
			r.world.IgnoredFiles++
		}
	}

	for _, e := range loose {
		ext := path.Ext(e.lower)
		document := ext == ".json" || ext == ".yml" || ext == ".yaml"
		switch {
		case underPacks(e.lower) && (document || ext == ".db"):
			// A world's packs are module content the GM did not put on the
			// table; unpacked sources under packs/ are skipped with them.
		case ext == ".db":
			k, ok := nedbCollections[e.base()]
			if !ok || converted[e.lower] {
				continue
			}
			raw, ok, err := r.inflate(e.file, math.MaxInt64)
			if err != nil {
				return err
			}
			found := false
			if ok {
				if found, err = r.readNeDB(raw, k); err != nil {
					return err
				}
			}
			// An empty collection file is a world without that kind of
			// document, not a file that failed to parse.
			if !found && len(bytes.TrimSpace(raw)) > 0 {
				r.world.IgnoredFiles++
			}
		case document:
			if skippedManifests[e.base()] {
				continue
			}
			if err := r.readArchivedDocument(e, ext); err != nil {
				return err
			}
		default:
			r.assets.addFile(e.path, e.file)
		}
	}
	return nil
}

func (r *reader) readArchivedDocument(e archiveEntry, ext string) error {
	limit := r.lim.document
	if ext != ".json" {
		limit = min(limit, r.lim.yaml)
	}
	raw, ok, err := r.inflate(e.file, limit)
	if err != nil {
		return err
	}
	n := 0
	if ok {
		var v any
		if ext == ".json" {
			v, ok = parseJSON(raw)
		} else {
			v, ok = parseYAML(raw)
		}
		if ok {
			if n, err = r.addValue(v, path.Base(e.path)); err != nil {
				return err
			}
		}
	}
	if n == 0 {
		r.world.IgnoredFiles++
	}
	return nil
}

// databaseMatcher returns a test for "this path lies inside one of the
// database directories", at any depth. Walking each entry's parents would be
// quadratic in the path length, and both the paths and their number are the
// uploader's to choose; instead the outermost directories are sorted once and
// each path is matched by binary search.
func databaseMatcher[V any](databases map[string]V) func(lower string) bool {
	prefixes := make([]string, 0, len(databases))
	for d := range databases {
		prefixes = append(prefixes, d+"/")
	}
	slices.Sort(prefixes)
	// Dropping nested directories leaves a prefix-free list, in which the
	// only candidate for a path is the greatest prefix not after it.
	outer := prefixes[:0]
	for _, p := range prefixes {
		if len(outer) == 0 || !strings.HasPrefix(p, outer[len(outer)-1]) {
			outer = append(outer, p)
		}
	}
	return func(lower string) bool {
		i, found := slices.BinarySearch(outer, lower)
		if found {
			return true
		}
		return i > 0 && strings.HasPrefix(lower, outer[i-1])
	}
}

// underPacks reports a path inside a packs/ directory.
func underPacks(lower string) bool {
	return strings.HasPrefix(lower, "packs/") || strings.Contains(lower, "/packs/")
}

// isArchiveJunk reports the bookkeeping files macOS adds to a zip: resource
// forks would otherwise double every asset's file name and make each bare
// name ambiguous.
func isArchiveJunk(lower string) bool {
	base := path.Base(lower)
	return strings.HasPrefix(lower, "__macosx/") || strings.Contains(lower, "/__macosx/") ||
		strings.HasPrefix(base, "._") || base == ".ds_store"
}
