package fvtt

import (
	"archive/zip"
	"bytes"
	"cmp"
	"encoding/binary"
	"io"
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

// streamChunk is the buffer a streamed entry is read through, and so the
// most a stream can overshoot the expansion budget before it is stopped.
const streamChunk = 32 << 10

// inflate reads one zip entry whole. ok is false when the entry is larger
// than maxBytes or does not inflate to exactly its declared size; the error is
// ErrTooLarge once the expansion budget is spent, or the context's.
//
// The declared size is charged before a byte is inflated and is all that is
// allocated, so a bomb is refused without being read. It cannot understate
// the entry either: archive/zip fails a stream that runs past its declared
// size, and the read below stops at it regardless.
func (r *reader) inflate(f *zip.File, maxBytes int64) ([]byte, bool, error) {
	if f.UncompressedSize64 > uint64(maxBytes) {
		return nil, false, nil
	}
	size := int64(f.UncompressedSize64)
	if !r.take(size) {
		return nil, false, ErrTooLarge
	}
	data, n, ok, err := inflateExact(f, r.step)
	r.inflated += n
	if err == nil && !ok {
		// The source ended the read, not the entry: see meteredSource.
		err = r.sourceErr()
	}
	if err != nil {
		return nil, false, err
	}
	return data, ok, nil
}

// chargedReader charges a stream to the expansion budget as it is read and
// ends it with ErrTooLarge once the budget is spent.
type chargedReader struct {
	src io.Reader
	r   *reader
}

func (c *chargedReader) Read(p []byte) (int, error) {
	n, err := c.src.Read(p)
	c.r.inflated += int64(n)
	if !c.r.take(int64(n)) {
		return 0, ErrTooLarge
	}
	if stop := c.r.step(n); stop != nil {
		return 0, stop
	}
	return n, err
}

// steppedReader is a chargedReader for bytes that were charged already: it
// only lets the reader's context end the stream.
type steppedReader struct {
	src io.Reader
	r   *reader
}

func (s *steppedReader) Read(p []byte) (int, error) {
	n, err := s.src.Read(p)
	if stop := s.r.step(n); stop != nil {
		return 0, stop
	}
	return n, err
}

// stream returns a source that inflates a zip entry from its start each time
// it is opened, for a file read line by line instead of held whole.
func (r *reader) stream(f *zip.File) nedbSource {
	return func() (io.Reader, func(), error) {
		rc, err := f.Open()
		if err != nil {
			if stop := r.sourceErr(); stop != nil {
				err = stop
			}
			return nil, nil, err
		}
		return &chargedReader{src: rc, r: r}, func() { _ = rc.Close() }, nil
	}
}

var centralHeaderSignature = []byte("PK\x01\x02")

// centralHeaderLen is the fixed part of a central directory record; the
// lengths of its name, extra field and comment sit at these offsets.
const (
	centralHeaderLen     = 46
	centralHeaderNameLen = 28
)

// admitArchive counts what opening a zip would cost before it is opened.
// archive/zip materializes every central directory record it can find, with
// copies of its name, extra field and comment, and it finds them by walking
// from the directory's start to the first bytes that are not a record:
// neither the count nor the size in the end-of-directory record limits it. So
// those are not consulted here. Every record starts with the same signature,
// which makes the signatures in the file an upper bound on the records, and
// the lengths behind each signature an upper bound on their bytes, whatever
// the walk makes of them. The price is that a stored (uncompressed) zip
// inside the archive counts with its parent.
func (r *reader) admitArchive(data []byte) bool {
	for i := 0; ; i += len(centralHeaderSignature) {
		k := bytes.Index(data[i:], centralHeaderSignature)
		if k < 0 {
			return true
		}
		i += k
		r.entries++
		r.directory += centralHeaderLen
		if i+centralHeaderLen <= len(data) {
			for _, at := range []int{centralHeaderNameLen, centralHeaderNameLen + 2, centralHeaderNameLen + 4} {
				r.directory += int64(binary.LittleEndian.Uint16(data[i+at:]))
			}
		}
		if r.entries > r.lim.entries || r.directory > r.lim.directory {
			return false
		}
	}
}

// readZip walks one archive: the world manifest, then the world's databases,
// then loose document files, in that order so that the world's own copy of a
// document wins over a stray export of it. Everything else becomes an asset.
// openedZip is an upload opened as a zip and not yet read.
type openedZip struct {
	data  []byte
	meter *meteredSource
	zr    *zip.Reader
}

// openZip opens one upload as a zip: nil and no error when it opens like one
// and is none that can be read (counted as ignored).
func (r *reader) openZip(data []byte) (*openedZip, error) {
	if !r.admitArchive(data) {
		return nil, ErrTooLarge
	}
	// With GODEBUG=zipinsecurepath=0 NewReader reports traversal names as an
	// error but still returns the reader; the names are cleaned below either
	// way.
	//
	// The archive is read through a meter, which is what bounds the work of
	// inflating it by the compressed bytes consumed and lets the context end
	// an entry that inflates to nothing for seconds.
	meter := newMeteredSource(data, r.poll)
	r.meter = meter
	r.meters = append(r.meters, meter)
	zr, _ := zip.NewReader(meter, int64(len(data)))
	if err := r.sourceErr(); err != nil {
		return nil, err
	}
	if zr == nil {
		// It opens like a zip and is none that can be read: whatever it
		// holds is left out.
		r.world.IgnoredFiles++
		return nil, nil
	}
	return &openedZip{data: data, meter: meter, zr: zr}, nil
}

// readOpenedZip reads a zip openZip opened.
func (r *reader) readOpenedZip(oz *openedZip) error {
	data, zr := oz.data, oz.zr
	r.meter = oz.meter
	// Entries that share bytes are refused before one is inflated.
	bomb := overlapping(zr.File)
	if err := r.sourceErr(); err != nil {
		return err
	}
	if bomb {
		return ErrTooLarge
	}
	var entries []archiveEntry
	names := map[string]struct{}{}
	for _, f := range zr.File {
		if err := r.poll(); err != nil {
			return err
		}
		if f.FileInfo().IsDir() || strings.HasSuffix(f.Name, "/") {
			continue
		}
		p := cleanPath(f.Name)
		lower := strings.ToLower(p)
		if p == "" || isArchiveJunk(lower) {
			continue
		}
		// Assets are matched without regard to case, so of two paths that
		// differ only in case one asset is kept. A document file is not an
		// asset: an export carries its id in its name, where case tells two
		// documents apart, so those are deduplicated by their exact path.
		key, document := lower, false
		switch path.Ext(lower) {
		case ".json", ".yml", ".yaml", ".db":
			key, document = p, true
		}
		if _, dup := names[key]; dup {
			// The first entry of a name is the one read. A tool that unpacks
			// the archive keeps the last, so for a document or a database
			// file the copy passed over may be the one the GM sees.
			switch {
			case isYAMLName(lower):
				r.skipYAML()
			case document, isLevelFile(path.Base(lower)):
				r.world.IgnoredFiles++
			}
			continue
		}
		names[key] = struct{}{}
		entries = append(entries, archiveEntry{path: p, lower: lower, depth: strings.Count(lower, "/"), file: f})
	}
	// Archive order is whatever the zip tool chose; sorting makes the result
	// independent of it.
	slices.SortFunc(entries, func(a, b archiveEntry) int {
		return cmp.Or(cmp.Compare(a.depth, b.depth), cmp.Compare(a.lower, b.lower), cmp.Compare(a.path, b.path))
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
		_, ok := databases[e.dir()]
		switch {
		case ok:
			databases[e.dir()] = append(databases[e.dir()], e)
		case !inDatabase(e.lower):
			loose = append(loose, e)
			continue
		}
		// A YAML name is counted wherever it lies, in a database directory
		// too, so that the count is the same whatever else the upload holds.
		if isYAMLName(e.lower) {
			r.skipYAML()
		}
	}
	if err := r.poll(); err != nil {
		return err
	}

	for _, e := range loose {
		if e.base() != "world.json" || underPacks(e.lower) {
			continue
		}
		if r.manifestDepth >= 0 && e.depth >= r.manifestDepth {
			continue
		}
		raw, ok, err := r.inflate(e.file, min(r.lim.document, maxManifestBytes))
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
	// A collection's folder that holds any LevelDB file is that collection's
	// database, even when CURRENT was lost on the way and it cannot be
	// opened: the file beside it is still the pre-migration state, and
	// Foundry would never go back to it.
	for _, e := range entries {
		if _, ok := levelCollections[path.Base(e.dir())]; !ok || underPacks(e.dir()+"/") {
			continue
		}
		if b := e.base(); isLevelFile(b) || b == "lock" || b == "log" || b == "log.old" {
			converted[e.dir()+".db"] = true
		}
	}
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
		// Whether or not the directory opens: the file beside it is the
		// collection as it was before the migration, with what the GM has
		// hidden or deleted since. A database that cannot be read leaves the
		// collection out; it does not bring the old one back.
		converted[d+".db"] = true
		read, err := r.readLevelDB(coll, databases[d])
		if err != nil {
			return err
		}
		if !read {
			r.world.IgnoredFiles++
		}
		// The directory's files went with the database: up to lim.database
		// of garbage at once.
		if err := r.poll(); err != nil {
			return err
		}
	}

	for _, e := range loose {
		ext := path.Ext(e.lower)
		switch {
		case isYAMLName(e.lower):
			// Not read, and so not inflated either: see isYAMLName.
			r.skipYAML()
		case isLevelFile(e.base()):
			// A file of a LevelDB database outside any database directory:
			// the archive was made inside the database's folder (CURRENT at
			// its root names no collection), or CURRENT is missing. It is
			// not read, and it is no asset.
			r.world.IgnoredFiles++
		case isArchiveName(e.base()) || storedZip(data, e.file):
			// An archive inside the archive is not opened.
			r.world.IgnoredFiles++
		case ext == ".db":
			// A NeDB file under packs/ is a compendium: module content the GM
			// did not put on the table, like the LevelDB packs skipped above.
			k, ok := nedbCollections[e.base()]
			if !ok || converted[e.lower] || underPacks(e.lower) {
				continue
			}
			if r.staleNeDB(k) {
				r.world.IgnoredFiles++
				continue
			}
			found, blank, err := r.readNeDB(r.stream(e.file), k)
			if err != nil {
				return err
			}
			// An empty collection file is a world without that kind of
			// document, not a file that failed to parse.
			if found {
				r.nedbFiles++
			} else if !blank {
				r.world.IgnoredFiles++
			}
		case ext == ".json":
			// Loose documents are read wherever they lie, under packs/ too:
			// that is where `fvtt package unpack` writes a compendium the GM
			// chose to unpack and upload.
			if skippedManifests[e.base()] {
				continue
			}
			if err := r.readArchivedDocument(e); err != nil {
				return err
			}
		default:
			r.assets.addFile(e.lower, e.file, r.meter)
		}
		if err := r.poll(); err != nil {
			return err
		}
	}
	// A read the meter refused may have looked like a damaged entry to
	// whoever asked for it.
	return r.sourceErr()
}

// sourceErr is the error that ended the archive being read, if one did: the
// context's, or ErrTooLarge once more compressed bytes were read than an
// honest archive needs.
func (r *reader) sourceErr() error {
	if r.meter == nil {
		return nil
	}
	return r.meter.err
}

// isLevelFile reports a name LevelDB gives the files of a database that hold
// its data: CURRENT, a manifest, a table or a log. base is in lower case.
func isLevelFile(base string) bool {
	_, ok := parseLevelName(base)
	return ok || base == "current"
}

// archiveExts are the extensions of the archives a world is passed around
// in. Only a zip is read, and only as an upload of its own.
var archiveExts = map[string]bool{
	".zip": true, ".7z": true, ".rar": true, ".tar": true, ".gz": true, ".tgz": true, ".bz2": true, ".xz": true, ".zst": true,
}

// isArchiveName reports a file that says by its name that it is an archive.
// base is in lower case.
func isArchiveName(base string) bool {
	return archiveExts[path.Ext(base)]
}

// storedZip reports an entry stored uncompressed whose bytes open like a
// zip, whatever its name. A compressed entry is not inflated to find out.
func storedZip(data []byte, f *zip.File) bool {
	if f.Method != zip.Store || f.UncompressedSize64 < 4 {
		return false
	}
	at, err := f.DataOffset()
	return err == nil && at >= 0 && at < int64(len(data)) && isZip(data[at:])
}

// maxManifestBytes caps a world.json, which is a page of metadata.
const maxManifestBytes = 1 << 20

func (r *reader) readArchivedDocument(e archiveEntry) error {
	raw, ok, err := r.inflate(e.file, r.lim.document)
	if err != nil {
		return err
	}
	n := 0
	if ok {
		var v any
		if v, ok, err = r.decodeJSON(raw, rootShape); err != nil {
			return err
		}
		if ok {
			n = r.addValue(v, path.Base(e.path))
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
