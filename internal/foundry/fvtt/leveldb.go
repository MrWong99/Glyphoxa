package fvtt

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/syndtr/goleveldb/leveldb"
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
// nothing of it was added; the only error is ErrTooLarge.
func (r *reader) readLevelDB(coll levelCollection, entries []archiveEntry) (bool, error) {
	stor := &memStorage{files: map[storage.FileDesc][]byte{}}
	for _, e := range entries {
		base := e.base()
		fd, ok := parseLevelName(base)
		if !ok && base != "current" {
			continue
		}
		data, readable, err := r.inflate(e.file, math.MaxInt64)
		if err != nil {
			return false, err
		}
		if !readable {
			return false, nil
		}
		if base == "current" {
			// CURRENT names the live manifest, e.g. "MANIFEST-000051\n".
			name := strings.ToLower(strings.TrimSpace(string(data)))
			if m, ok := parseLevelName(name); ok && m.Type == storage.TypeManifest {
				stor.manifest = m
			}
			continue
		}
		if _, dup := stor.files[fd]; !dup {
			stor.files[fd] = data
		}
	}
	docs, err := r.scanLevelDB(stor, coll)
	if errors.Is(err, ErrTooLarge) {
		return false, err
	}
	if err != nil {
		return false, nil
	}
	for _, doc := range docs {
		if _, err := r.addDoc(doc, coll.kind, ""); err != nil {
			return false, err
		}
	}
	return true, nil
}

// scanLevelDB opens the database read-only and returns the collection's
// primary documents with their embedded documents joined in. Read-only mode
// replays the write-ahead log in memory, which matters: a world that was
// never compacted has all of its data in the .log and no table at all.
func (r *reader) scanLevelDB(stor *memStorage, coll levelCollection) (docs []map[string]any, err error) {
	// goleveldb guards its invariants with panics (a malformed internal key
	// is one). In read-only mode it runs no background work over the data, so
	// every such panic surfaces on this goroutine, where it becomes an error.
	defer func() {
		if p := recover(); p != nil {
			docs, err = nil, fmt.Errorf("fvtt: leveldb: %v", p)
		}
	}()
	if err := checkLevelDB(stor, int(r.lim.document)+levelBlockSlack); err != nil {
		return nil, err
	}
	db, err := leveldb.Open(stor, &opt.Options{
		ReadOnly:           true,
		ErrorIfMissing:     true,
		Strict:             opt.DefaultStrict | opt.StrictManifest,
		BlockCacheCapacity: 1 << 20,
		DisableBufferPool:  true,
	})
	if err != nil {
		return nil, fmt.Errorf("fvtt: leveldb: %w", err)
	}
	defer db.Close()

	embedded := map[string]map[string]map[string]any{}
	for field, prefix := range coll.embedded {
		found := map[string]map[string]any{}
		err := r.scanPrefix(db, prefix, func(id string, doc map[string]any) {
			found[id] = doc
		})
		if err != nil {
			return nil, err
		}
		embedded[field] = found
	}
	err = r.scanPrefix(db, coll.primary, func(id string, doc map[string]any) {
		if getStr(doc, "_id") == "" {
			doc["_id"] = id
		}
		for field, found := range embedded {
			// The primary document lists its embedded documents by id; an
			// unpacked or NeDB-era value may already hold them inline.
			refs := getArr(doc, field)
			joined := make([]any, 0, len(refs))
			for _, ref := range refs {
				switch t := ref.(type) {
				case string:
					if child, ok := found[id+"."+t]; ok {
						joined = append(joined, child)
					}
				case map[string]any:
					joined = append(joined, t)
				}
			}
			doc[field] = joined
		}
		docs = append(docs, doc)
	})
	if err != nil {
		return nil, err
	}
	// Iteration is already in key order; the sort only states the intent.
	slices.SortStableFunc(docs, func(a, b map[string]any) int {
		return strings.Compare(getStr(a, "_id"), getStr(b, "_id"))
	})
	return docs, nil
}

// scanPrefix decodes every value under a key prefix. Values are charged
// against the expansion budget as they are read: a table block is
// snappy-compressed, so the bytes of the files alone do not bound them.
func (r *reader) scanPrefix(db *leveldb.DB, prefix string, visit func(id string, doc map[string]any)) error {
	it := db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer it.Release()
	for it.Next() {
		value := it.Value()
		if !r.budget.take(int64(len(value))) {
			return ErrTooLarge
		}
		if int64(len(value)) > r.lim.document {
			continue
		}
		v, ok := parseJSON(value)
		if !ok {
			continue
		}
		doc, ok := v.(map[string]any)
		if !ok {
			continue
		}
		visit(strings.TrimPrefix(string(it.Key()), prefix), doc)
	}
	if err := it.Error(); err != nil {
		return fmt.Errorf("fvtt: leveldb: %w", err)
	}
	return nil
}
