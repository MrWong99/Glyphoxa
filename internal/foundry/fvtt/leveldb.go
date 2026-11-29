package fvtt

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/storage"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// levelCollection describes one world database: where its primary documents
// live and which of their arrays hold the ids of documents stored under a
// key of their own ("!journal.pages!<journal>.<page>").
type levelCollection struct {
	kind     kind
	primary  string
	embedded map[string]string
}

// levelCollections is keyed by the database's directory name. Only what the
// model carries is joined: an actor's items and a scene's walls, tokens and
// lights stay unread.
var levelCollections = map[string]levelCollection{
	"journal": {kind: kindJournal, primary: "!journal!", embedded: map[string]string{"pages": "!journal.pages!"}},
	"actors":  {kind: kindActor, primary: "!actors!"},
	"scenes": {kind: kindScene, primary: "!scenes!", embedded: map[string]string{
		"notes":  "!scenes.notes!",
		"levels": "!scenes.levels!",
	}},
	"folders": {kind: kindFolder, primary: "!folders!"},
}

var errReadOnly = errors.New("fvtt: leveldb storage is read-only")

// memStorage serves a LevelDB directory's files to goleveldb straight from
// memory. Production has no writable disk, and the database is only ever
// opened read-only, so every mutating call is refused.
type memStorage struct {
	files    map[storage.FileDesc][]byte
	manifest storage.FileDesc
}

var _ storage.Storage = (*memStorage)(nil)

type nopLocker struct{}

func (nopLocker) Unlock() {}

type memFile struct{ *bytes.Reader }

func (memFile) Close() error { return nil }

func (*memStorage) Lock() (storage.Locker, error) { return nopLocker{}, nil }
func (*memStorage) Log(string)                    {}
func (*memStorage) SetMeta(storage.FileDesc) error {
	return errReadOnly
}

func (s *memStorage) GetMeta() (storage.FileDesc, error) {
	if s.manifest.Zero() {
		return storage.FileDesc{}, os.ErrNotExist
	}
	return s.manifest, nil
}

func (s *memStorage) List(ft storage.FileType) ([]storage.FileDesc, error) {
	var fds []storage.FileDesc
	for fd := range s.files {
		if fd.Type&ft != 0 {
			fds = append(fds, fd)
		}
	}
	return fds, nil
}

func (s *memStorage) Open(fd storage.FileDesc) (storage.Reader, error) {
	data, ok := s.files[fd]
	if !ok {
		return nil, os.ErrNotExist
	}
	return memFile{bytes.NewReader(data)}, nil
}

func (*memStorage) Create(storage.FileDesc) (storage.Writer, error) { return nil, errReadOnly }
func (*memStorage) Remove(storage.FileDesc) error                   { return errReadOnly }
func (*memStorage) Rename(_, _ storage.FileDesc) error              { return errReadOnly }
func (*memStorage) Close() error                                    { return nil }

// parseLevelName maps a LevelDB file name to goleveldb's descriptor. LOCK,
// LOG and anything else that is not a manifest, journal or table is not
// needed to read the database.
func parseLevelName(base string) (storage.FileDesc, bool) {
	if rest, ok := strings.CutPrefix(base, "manifest-"); ok {
		n, err := strconv.ParseInt(rest, 10, 64)
		return storage.FileDesc{Type: storage.TypeManifest, Num: n}, err == nil && n >= 0
	}
	num, ext, ok := strings.Cut(base, ".")
	if !ok {
		return storage.FileDesc{}, false
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 {
		return storage.FileDesc{}, false
	}
	switch ext {
	case "log":
		return storage.FileDesc{Type: storage.TypeJournal, Num: n}, true
	case "ldb", "sst":
		return storage.FileDesc{Type: storage.TypeTable, Num: n}, true
	default:
		return storage.FileDesc{}, false
	}
}

// readLevelDB reads one world database out of the archive. read is false
// when the directory does not open as a LevelDB database, in which case
// nothing of it was added; the only errors are the fatal ones.
//
// goleveldb needs random access to the files, so a directory is held in
// memory whole, and read-only recovery replays its write-ahead logs into a
// second copy. Both are therefore capped per directory, far below the
// expansion budget, and so are its manifests; a directory over any of the
// caps fails the Read rather than being skipped: a world silently missing
// its journal is worse than a clear refusal.
func (r *reader) readLevelDB(coll levelCollection, entries []archiveEntry) (bool, error) {
	type dbFile struct {
		fd      storage.FileDesc
		current bool
		file    archiveEntry
	}
	var (
		files                  []dbFile
		total, logs, manifests uint64
	)
	for _, e := range entries {
		base := e.base()
		fd, ok := parseLevelName(base)
		if !ok && base != "current" {
			continue
		}
		files = append(files, dbFile{fd: fd, current: base == "current", file: e})
		// Saturating: a declared size near 2^64 must not wrap the sum.
		size := min(e.file.UncompressedSize64, math.MaxInt64)
		total = min(total+size, math.MaxInt64)
		switch {
		case !ok:
		case fd.Type == storage.TypeJournal:
			logs = min(logs+size, math.MaxInt64)
		case fd.Type == storage.TypeManifest:
			manifests = min(manifests+size, math.MaxInt64)
		}
	}
	if total > uint64(r.lim.database) || logs > uint64(r.lim.databaseLog) || manifests > uint64(r.lim.manifest) {
		return false, ErrTooLarge
	}
	stor := &memStorage{files: map[storage.FileDesc][]byte{}}
	for _, f := range files {
		data, readable, err := r.inflate(f.file.file, r.lim.database)
		if err != nil {
			return false, err
		}
		if !readable {
			return false, nil
		}
		if f.current {
			// CURRENT names the live manifest, e.g. "MANIFEST-000051\n".
			name := strings.ToLower(strings.TrimSpace(string(data)))
			if m, ok := parseLevelName(name); ok && m.Type == storage.TypeManifest {
				stor.manifest = m
			}
			continue
		}
		if _, dup := stor.files[f.fd]; !dup {
			stor.files[f.fd] = data
		}
	}
	err := r.scanLevelDB(stor, coll, int(logs))
	if r.fatal(err) {
		return false, err
	}
	return err == nil, nil
}

// scanLevelDB opens the database read-only and adds the collection's primary
// documents with their embedded documents joined in. Read-only mode replays
// the write-ahead log in memory, which matters: a world that was never
// compacted has all of its data in the .log and no table at all.
//
// Documents are added as they are read, never collected, so no more than one
// primary document and its embedded documents are decoded at a time. To still
// add nothing of a database that turns out unreadable halfway, the whole key
// space is walked once before the first document is decoded.
func (r *reader) scanLevelDB(stor *memStorage, coll levelCollection, logBytes int) (err error) {
	// goleveldb guards its invariants with panics (a malformed internal key
	// is one). In read-only mode it runs no background work over the data, so
	// every such panic surfaces on this goroutine, where it becomes an error.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("fvtt: leveldb: %v", p)
		}
	}()
	// What the check decodes to look at is charged like anything else
	// inflated, and each piece of it is a step.
	spend := func(n int) error {
		if !r.take(int64(n)) {
			return ErrTooLarge
		}
		return r.step(n)
	}
	// Every block and every entry the database holds is an item: charged up
	// to itemFloor here, before goleveldb has replayed or iterated one.
	item := func(size int) error {
		if !r.floor(size) {
			return ErrTooLarge
		}
		return r.step(size)
	}
	if err := checkLevelDB(stor, int(r.lim.document)+levelBlockSlack, r.lim.databaseEntries, spend, item); err != nil {
		return err
	}
	if err := r.poll(); err != nil {
		return err
	}
	db, err := leveldb.Open(stor, &opt.Options{
		ReadOnly:       true,
		ErrorIfMissing: true,
		Strict:         opt.DefaultStrict | opt.StrictManifest,
		// The replayed log lands in a buffer of this capacity. Sized to the
		// log, it is allocated once; left at the default it would grow by
		// doubling and briefly hold the log three times over.
		WriteBuffer: max(logBytes, 4<<10),
		// No block cache. The database is read front to back by a few
		// iterators, each of which holds the block it stands on, so a cache
		// saves nothing; and it is sized by the bytes of its blocks, not by
		// their bookkeeping, so a table of tiny blocks filled it with fifty
		// thousand of them, sixty megabytes that then took Close a third of
		// a second to give back.
		BlockCacher:       opt.NoCacher,
		DisableBufferPool: true,
	})
	if err != nil {
		return fmt.Errorf("fvtt: leveldb: %w", err)
	}
	// A goroutine of goleveldb's keeps the closed database, and through it
	// this storage, reachable for a second longer. The files must not wait
	// that long to be collected: four world databases are read back to back,
	// and the conversion that follows needs the room.
	defer func() {
		_ = db.Close()
		stor.files = nil
	}()

	// Opening replayed the logs; the probe reads every block.
	stop := r.poll()
	probe := db.NewIterator(nil, nil)
	for stop == nil && probe.Next() {
		stop = r.step(len(probe.Key()) + len(probe.Value()))
	}
	probe.Release()
	if stop != nil {
		return stop
	}
	if err := probe.Error(); err != nil {
		return fmt.Errorf("fvtt: leveldb: %w", err)
	}

	// One cursor per embedded collection, moving forward only, in step with
	// the primary documents: both are sorted by the parent's id. Looking each
	// embedded document up by key instead would decompress a whole table
	// block per lookup, for as many lookups as a hostile document cares to
	// list ids.
	fields := slices.Sorted(maps.Keys(coll.embedded))
	cursors := make([]*childCursor, len(fields))
	for i, field := range fields {
		it := db.NewIterator(util.BytesPrefix([]byte(coll.embedded[field])), nil)
		defer it.Release()
		cursors[i] = &childCursor{it: it, prefix: coll.embedded[field], valid: it.Next()}
	}
	it := db.NewIterator(util.BytesPrefix([]byte(coll.primary)), nil)
	defer it.Release()
	for it.Next() {
		doc, err := r.levelValue(it.Value(), documentShape)
		if err != nil {
			return err
		}
		if doc == nil {
			// A document of the world, under its key, that is not read.
			r.drop()
			continue
		}
		id := strings.TrimPrefix(string(it.Key()), coll.primary)
		if getStr(doc, "_id") == "" {
			doc["_id"] = id
		}
		if len(fields) > 0 && !sortsWithEmbedded(id) {
			// Its embedded documents may have been passed already, or be
			// taken for another parent's (see children): the document is
			// read, but not for certain whole.
			r.drop()
		}
		for i, field := range fields {
			elem := documentShape.fields[field].elem
			children, err := r.children(cursors[i], id, elem)
			if err != nil {
				return err
			}
			// The primary document lists its embedded documents by id; an
			// unpacked or NeDB-era value may already hold them inline.
			var joined []any
			for _, ref := range getArr(doc, field) {
				switch t := ref.(type) {
				case string:
					child, ok := children[t]
					if !ok {
						continue
					}
					// An id listed again finds nothing: an embedded document
					// is decoded once, charged once and joined once, at its
					// first listing. Joining it per listing would hand on
					// thousands of documents sharing one text for the price
					// of the ids.
					delete(children, t)
					if getStr(child, "_id") == "" {
						// The key is where the id lives; t was charged when
						// the list was decoded.
						child["_id"] = t
					}
					joined = append(joined, child)
				case map[string]any:
					joined = append(joined, t)
				}
			}
			if joined == nil {
				joined = []any{}
			}
			doc[field] = joined
		}
		r.addDoc(doc, coll.kind, "")
	}
	// The probe above read every block these loops read, from memory, so an
	// error here is not expected; were it to happen, what was added stays.
	for _, c := range cursors {
		if err := c.it.Error(); err != nil {
			return fmt.Errorf("fvtt: leveldb: %w", err)
		}
	}
	if err := it.Error(); err != nil {
		return fmt.Errorf("fvtt: leveldb: %w", err)
	}
	return nil
}

// childCursor walks one embedded collection ("!journal.pages!") in key
// order.
type childCursor struct {
	it     iterator.Iterator
	prefix string
	valid  bool
}

// sortsWithEmbedded reports a parent id whose embedded keys ("<id>.<child>")
// sort among other parents' the way the id sorts among the parents. A byte
// up to '.' breaks that: next to a parent "a", the keys of "a-b" come before
// "a." and are passed before "a-b" is asked for, and those of "a.b" read as
// children of "a". Foundry's ids are sixteen letters and digits.
func sortsWithEmbedded(id string) bool {
	for i := 0; i < len(id); i++ {
		if id[i] <= '.' {
			return false
		}
	}
	return true
}

// children returns the embedded documents stored under parent id, by their
// own id, and leaves the cursor behind them. Parents must be asked for in key
// order: what the cursor has passed is gone, which is how the embedded
// documents of a deleted parent are skipped without being decoded. That
// needs the order of the parents to be the order of their embedded keys,
// which holds for the ids sortsWithEmbedded accepts; a parent with another
// id may lose its embedded documents, and is counted as dropped for it.
//
// An embedded document of this parent that is not a JSON object is counted
// as dropped.
func (r *reader) children(c *childCursor, id string, s *shape) (map[string]map[string]any, error) {
	want := []byte(c.prefix + id + ".")
	for c.valid && bytes.Compare(c.it.Key(), want) < 0 {
		// Skipped, but read: the iterator has decompressed its block.
		if err := r.step(len(c.it.Value())); err != nil {
			return nil, err
		}
		c.valid = c.it.Next()
	}
	var out map[string]map[string]any
	for c.valid && bytes.HasPrefix(c.it.Key(), want) {
		child, err := r.levelValue(c.it.Value(), s)
		if err != nil {
			return nil, err
		}
		if child == nil {
			r.drop()
		} else {
			if out == nil {
				out = map[string]map[string]any{}
			}
			out[string(c.it.Key()[len(want):])] = child
		}
		c.valid = c.it.Next()
	}
	return out, nil
}

// levelValue decodes one stored document under shape s. Values are charged
// against the expansion budget as they are read: a table block is
// snappy-compressed, so the bytes of the files alone do not bound them. A
// value that is too large or not a JSON object is skipped (nil, nil); the
// only errors are the fatal ones.
func (r *reader) levelValue(value []byte, s *shape) (map[string]any, error) {
	if !r.take(int64(len(value))) {
		return nil, ErrTooLarge
	}
	if err := r.step(len(value)); err != nil {
		return nil, err
	}
	if int64(len(value)) > r.lim.document {
		return nil, nil
	}
	// The first byte settles most of what is not a document before any of
	// it is parsed.
	if value = trimJSON(value); len(value) == 0 || value[0] != '{' {
		return nil, nil
	}
	v, _, err := r.decodeJSON(value, s)
	if err != nil {
		return nil, err
	}
	doc, _ := v.(map[string]any)
	return doc, nil
}
