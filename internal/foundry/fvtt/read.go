package fvtt

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// limits is the set of caps one Read runs under. Production uses
// [defaultLimits]; the tests shrink them so a "bomb" is a few kilobytes
// instead of half a gigabyte.
//
// They are sized together against one figure: the web pod's memory limit is
// 512 MiB, and one upload — 64 MiB, buffered by the handler — must not be
// able to push the heap past 384 MiB. What Read holds at one time, on top of
// the upload, is at most the sum of:
//
//   - one inflated document (document, 16 MiB), or one database directory
//     (database, 32 MiB) with its log replayed into a second copy
//     (databaseLog, 8 MiB), its tables' index blocks and one table block the
//     size of a document (the check that walks the tables before they are
//     opened decodes one such block at a time too, and is done by then);
//   - everything decoded so far (decoded, 24 MiB by the decoder's estimate);
//   - the archive index (some 400 bytes per entry plus twice directory,
//     about 12 MiB at the caps).
//
// Everything else is read, used and dropped, and what was dropped does not
// wait for the collector's own pace, which follows the live heap and would
// let the garbage grow as large as the upload: the reader asks for a
// collection every gcPace bytes allocated (see gcPacer). So the peak is what
// is live, plus gcPace, plus the piece in the works. Measured with the
// collector's own pacing switched off (TestReaderPacesTheCollector), the
// most a path through the reader rose above the upload was 73 MiB (a
// database of 21 MiB whose every key has a block of its own); with all of
// the above stacked into one 64 MiB upload (TestHeapWorstCaseFullScale) the
// heap peaks at 205 MiB during Read, upload included, and the World that
// remains holds 32 MiB.
type limits struct {
	// expanded caps the bytes inflated or parsed during Read, added up over
	// every document and database. Nothing holds that much at once; the cap
	// bounds the work.
	expanded int64
	// entries and directory cap the archive entries (and loose files) of one
	// Read and the bytes of their central directory records.
	entries   int
	directory int64
	// document caps one JSON document: a file, a NeDB line or a LevelDB value.
	document int64
	// database caps the files of one LevelDB directory, which are held in
	// memory together; databaseLog caps its write-ahead logs, which are
	// replayed into a second copy; manifest caps its manifests, every record
	// of which goleveldb turns into fifteen times its bytes of bookkeeping.
	// A real manifest is a few kilobytes: LevelDB starts a new one each time
	// the database is opened.
	//
	// databaseEntries caps the entries of one directory by count: those of
	// its logs plus those of its tables, every version and every tombstone.
	// goleveldb replays a log into a memtable at some 150 bytes of heap an
	// entry, and its iterators skip the hidden versions of a key inside one
	// call, at up to 1.5 µs an entry; neither can be interrupted or paced
	// from here, so 1.9 million minimal entries were 360 MiB or a second and
	// a half. At the cap they are 30 MiB and a fifth of a second. A database
	// at the 32 MiB cap of documents as small as a real world's shortest
	// (260 bytes) holds 120,000.
	database        int64
	databaseLog     int64
	manifest        int64
	databaseEntries int
	// decoded caps what the pruning decoder materializes over the whole Read,
	// in its own cost estimate: it is what bounds the World.
	decoded int64
	// subtree caps the values of one generically decoded part of an actor's
	// system data; a larger one is dropped.
	subtree int
	// asset caps one asset; assetWork caps the bytes [World.Asset] inflates
	// over the World's lifetime, repeats included.
	asset     int64
	assetWork int64
}

func defaultLimits() limits {
	return limits{
		expanded:        MaxExpandedBytes,
		entries:         MaxArchiveEntries,
		directory:       2 << 20,
		document:        MaxDocumentBytes,
		database:        32 << 20,
		databaseLog:     8 << 20,
		manifest:        1 << 20,
		databaseEntries: MaxDatabaseEntries,
		decoded:         24 << 20,
		subtree:         4096,
		asset:           MaxAssetBytes,
		assetWork:       256 << 20,
	}
}

// maxTreeDepth bounds every recursive walk over document data; deeper values
// are dropped. Foundry data nests a handful of levels.
const maxTreeDepth = 64

// reader accumulates one World across every uploaded file.
type reader struct {
	lim    limits
	world  *World
	assets *assetStore
	prune  pruner
	valid  validator

	// ctx ends the Read early; halt is the error it ended with, once it
	// has. unpolled counts the work done since the context and the pacer
	// were last consulted. See poll and step.
	ctx      context.Context
	halt     error
	unpolled int64
	pacer    *gcPacer
	// meter is the source of the archive being read, meters those of every
	// archive of the Read. See meteredSource.
	meter  *meteredSource
	meters []*meteredSource

	// left is what remains of lim.expanded.
	left int64
	// inflated counts the bytes actually produced by decompressors. Nothing
	// reads it but the tests, which pin that a bomb is refused before it is
	// inflated, not after.
	inflated int64
	// entries and directory are the running totals held against the limits
	// of the same names.
	entries   int
	directory int64

	// seen maps the ids taken within each kind to where their document is
	// stored in the World's slice of that kind (0 for a folder, which lives
	// in a map). pending lists the documents still waiting for an id; anon
	// counts them.
	seen    map[kind]map[string]int
	pending []pendingID
	anon    int
	// pageAt and noteAt index the pages and notes of documents that met a
	// second copy of themselves, by the document's place in its slice;
	// splitNotes marks the notes such a copy put in doubt. See mergeJournal
	// and mergeScene.
	pageAt     map[int]map[string]int
	noteAt     map[int]map[string]int
	splitNotes map[int]map[int]struct{}

	// manifestDepth is the path depth of the world.json already taken, -1
	// when none was.
	manifestDepth int
	system        string
	coreVersion   string

	adventures    int
	adventureName string
	systemVotes   map[string]int
	bestCore      string

	// migrated records the collections some upload of this request shows in
	// LevelDB form (noteMigrated, before any upload is read): a NeDB file of
	// such a collection is the state before the migration and is never read.
	migrated map[kind]bool
	// nedbFiles counts NeDB collection files read with at least one document;
	// if no valid world.json was present in the request, finish reports them
	// in World.LegacyDBUnverified.
	nedbFiles int
}

func newReader(lim limits) *reader {
	r := &reader{
		lim:           lim,
		world:         &World{Folders: map[string]Folder{}},
		assets:        newAssetStore(lim.asset, lim.assetWork),
		prune:         pruner{left: lim.decoded, subtree: lim.subtree},
		ctx:           context.Background(),
		pacer:         newGCPacer(),
		left:          lim.expanded,
		seen:          map[kind]map[string]int{},
		manifestDepth: -1,
		systemVotes:   map[string]int{},
	}
	r.prune.work = func(n int) bool { return r.step(n) == nil }
	return r
}

// take charges n bytes against the expansion budget and reports whether it
// covered them. An overdraft empties the budget, so every later charge fails
// too.
func (r *reader) take(n int64) bool {
	if n > r.left {
		r.left = 0
		return false
	}
	r.left -= n
	return true
}

// itemFloor is the least an item of a database counts for against the
// expansion budget: a line of a NeDB file; a record of a LevelDB manifest; a
// record (a batch) of a LevelDB log and each entry in it; a data block of a
// LevelDB table and each entry in it, and each entry of its metaindex. An
// item costs the reader some hundreds
// of nanoseconds whatever its size (a line is found, trimmed and looked at
// twice; an entry is replayed or iterated by goleveldb, then visited here),
// so charged by its bytes alone an item of one byte was work for nothing:
// 127 MiB of two-byte lines, which compress to 130 KiB, took half a minute.
// With the floor an upload buys at most MaxExpandedBytes/itemFloor items,
// two million, and the dearest of them measured 0.6 µs.
//
// It is a floor, not a fee: an item of this size or more is charged its
// bytes as before. The lines and values of a real world are a few hundred
// bytes and up (the shortest line of the 55 in a real v10 world is 260
// bytes), so a real world is charged what it was.
const itemFloor = 128

// floor charges an item whose size bytes are charged elsewhere for what it
// lacks to itemFloor, and reports whether the budget covered it.
func (r *reader) floor(size int) bool {
	return size >= itemFloor || r.take(int64(itemFloor-size))
}

// drop counts a document that was inside a database the reader could read
// and was not read itself.
func (r *reader) drop() {
	r.world.DroppedDocuments++
	r.world.IgnoredFiles++
}

func readWith(files []File, lim limits) (*World, error) {
	return readWithContext(context.Background(), files, lim)
}

func readWithContext(ctx context.Context, files []File, lim limits) (*World, error) {
	r := newReader(lim)
	r.ctx = ctx
	if err := r.readAll(files); err != nil {
		return nil, err
	}
	w, err := r.finish()
	if err != nil {
		return nil, err
	}
	// A Read that outlived its context has no result, even when it was the
	// last step that did.
	if err := r.poll(); err != nil {
		return nil, err
	}
	return w, nil
}

// isYAMLName reports a file that says by its name that it is YAML: what
// `fvtt package unpack --yaml` writes instead of the JSON that is the tool's
// default. lower is the name or path in lower case.
//
// YAML is not read. Three rounds of caps did not make yaml.v3's cost
// a function of the text's size (comments, tag directives, aliases and at
// last a run of flow openers each broke it), and a format one optional flag
// of one tool writes is not worth a fourth. A file with this name is never
// opened, inflated or sniffed: it is counted, in [World.YAMLFiles] and in
// [World.IgnoredFiles], so that the GM can be told to unpack without --yaml.
func isYAMLName(lower string) bool {
	ext := path.Ext(lower)
	return ext == ".yml" || ext == ".yaml"
}

// skipYAML counts a file passed over for its YAML name.
func (r *reader) skipYAML() {
	r.world.YAMLFiles++
	r.world.IgnoredFiles++
}

func (r *reader) readAll(files []File) error {
	if err := r.poll(); err != nil {
		return err
	}
	// Which collections are migrated is known before the first document is
	// read, so a stale NeDB file is refused whichever upload carries it:
	// every zip is opened (once) and its names are looked at first.
	opened := make([]*openedZip, len(files))
	for i, f := range files {
		if !isZip(f.Data) {
			continue
		}
		oz, err := r.openZip(f.Data)
		if err != nil {
			return err
		}
		if oz == nil {
			continue
		}
		opened[i] = oz
		for n, zf := range oz.zr.File {
			if n%1024 == 0 {
				if err := r.poll(); err != nil {
					return err
				}
			}
			lower := strings.ToLower(cleanPath(zf.Name))
			if zf.FileInfo().IsDir() || strings.HasSuffix(zf.Name, "/") {
				lower += "/"
			}
			r.noteMigrated(lower)
		}
	}
	// Read loose world.json manifests before any loose NeDB files so coreVersion
	// is known regardless of file-picker ordering (e.g. actors.db before world.json).
	looseManifest := make([]bool, len(files))
	for i, f := range files {
		if opened[i] != nil || isZip(f.Data) {
			continue
		}
		if strings.ToLower(path.Base(cleanPath(f.Name))) == "world.json" {
			looseManifest[i] = true
			if err := r.readLoose(f); err != nil {
				return err
			}
			if err := r.poll(); err != nil {
				return err
			}
		}
	}
	for i, f := range files {
		var err error
		switch {
		case opened[i] != nil:
			err = r.readOpenedZip(opened[i])
			opened[i] = nil
		case isZip(f.Data), looseManifest[i]:
			// Opened above and found unreadable, or already read in the loose manifest pre-pass.
		default:
			err = r.readLoose(f)
		}
		if err != nil {
			return err
		}
		if err := r.poll(); err != nil {
			return err
		}
	}
	return nil
}

// staleNeDB reports a NeDB collection file that must not be read: its
// collection is migrated somewhere in the request, or the world.json read so
// far names core 11 or later, which keeps every collection in LevelDB.
func (r *reader) staleNeDB(k kind) bool {
	return r.migrated[k] || coreMajor(r.coreVersion) >= 11
}

// coreMajor is the major version of a Foundry core version ("13.351" → 13),
// 0 when it has none.
func coreMajor(v string) int {
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		if n > 1000 {
			return 0
		}
	}
	return n
}

// noteMigrated records that an archive path lies inside a world's LevelDB
// collection folder ("<world>/data/journal/…", at any depth, a folder entry
// alone included): the collection was migrated, whatever the folder holds.
func (r *reader) noteMigrated(lower string) {
	if underPacks(lower) {
		return
	}
	parts := strings.Split(strings.TrimSuffix(lower, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] != "data" {
			continue
		}
		if c, ok := levelCollections[parts[i+1]]; ok && (i+2 < len(parts) || strings.HasSuffix(lower, "/")) {
			if r.migrated == nil {
				r.migrated = map[kind]bool{}
			}
			r.migrated[c.kind] = true
		}
	}
}

func (r *reader) finish() (*World, error) {
	w := r.world
	if len(w.Journals)+len(w.Actors)+len(w.Scenes) == 0 {
		return nil, ErrNoDocuments
	}
	if w.Title == "" && r.adventures == 1 {
		w.Title = r.adventureName
	}
	w.System = r.system
	if w.System == "" {
		// Ties go to the smaller id so the result does not depend on map order.
		best := 0
		for id, n := range r.systemVotes {
			if n > best || (n == best && id < w.System) {
				w.System, best = id, n
			}
		}
	}
	w.CoreVersion = r.coreVersion
	if w.CoreVersion == "" {
		w.CoreVersion = r.bestCore
	}
	// Both go by the documents' places in their slices, so before any sort.
	r.dropSplitNotes()
	r.nameAnonymous()
	slices.SortStableFunc(w.Journals, func(a, b Journal) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	slices.SortStableFunc(w.Actors, func(a, b Actor) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	slices.SortStableFunc(w.Scenes, func(a, b Scene) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	w.assets = r.assets
	if r.manifestDepth < 0 || coreMajor(r.coreVersion) == 0 {
		w.LegacyDBUnverified = r.nedbFiles
	}
	// The assets are inflated after the Read, through the same meters. The
	// reader's poll is not theirs to call then (its pacer and its counters
	// belong to the Read, and a lookup may come from another goroutine); the
	// context still is, so an asset asked for after it ended is not there.
	//
	// A pacer of their own goes with it: a deflate stream can make the
	// inflater allocate far more than it produces, and with nothing asking
	// for a collection that garbage piles up beside whatever else the
	// process holds.
	ctx := r.ctx
	var mu sync.Mutex
	pacer := newGCPacer()
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		mu.Lock()
		pacer.tick()
		mu.Unlock()
		return nil
	}
	for _, m := range r.meters {
		m.check = check
		m.pollEvery = assetPollEvery
	}
	return w, nil
}

// skippedManifests are JSON files every Foundry package carries that are
// never documents; they are passed over without counting as ignored.
var skippedManifests = map[string]bool{
	"world.json":   true,
	"module.json":  true,
	"system.json":  true,
	"package.json": true,
}

// nedbCollections maps a NeDB file name to the collection it holds.
var nedbCollections = map[string]kind{
	"journal.db": kindJournal,
	"actors.db":  kindActor,
	"scenes.db":  kindScene,
	"folders.db": kindFolder,
}

// readLoose handles one upload that is not a zip: a document, a world.json, a
// NeDB file, a YAML file (which is counted and not read), or (failing all of
// those) an asset a document may point at.
func (r *reader) readLoose(f File) error {
	if r.entries++; r.entries > r.lim.entries {
		return ErrTooLarge
	}
	name := cleanPath(f.Name)
	base := strings.ToLower(path.Base(name))
	ext := path.Ext(base)
	switch {
	case base == "world.json":
		r.readManifest(f.Data, 0)
		return nil
	case skippedManifests[base]:
		return nil
	}
	if k, ok := nedbCollections[base]; ok {
		if r.staleNeDB(k) {
			r.world.IgnoredFiles++
			return nil
		}
		if !r.take(int64(len(f.Data))) {
			return ErrTooLarge
		}
		found, _, err := r.readNeDB(func() (io.Reader, func(), error) {
			return &steppedReader{src: bytes.NewReader(f.Data), r: r}, func() {}, nil
		}, k)
		if err != nil {
			return err
		}
		if !found {
			r.world.IgnoredFiles++
		} else {
			r.nedbFiles++
		}
		return nil
	}
	if isYAMLName(base) {
		r.skipYAML()
		return nil
	}
	// What is no document is an asset, unless its name says that it held
	// documents this cannot get at. A file of a world database arrives
	// without the directory that says which collection it is and which files
	// belong together, and an archive that is not a zip cannot be opened:
	// neither is read, and neither is something a document could show.
	docLike := ext == ".json" || ext == ".db" || isLevelFile(base) || isArchiveName(base)
	if int64(len(f.Data)) > r.lim.document {
		if docLike || looksJSON(f.Data) {
			r.world.IgnoredFiles++
		}
		return nil
	}
	v, parsed, err := r.parseLoose(f.Data)
	if err != nil {
		return err
	}
	if parsed && r.addValue(v, path.Base(name)) > 0 {
		return nil
	}
	if docLike || looksJSON(f.Data) {
		r.world.IgnoredFiles++
		return nil
	}
	if name != "" && name != "." {
		r.assets.addBytes(name, f.Data)
	}
	return nil
}

// parseLoose decodes an upload that opens like JSON, whatever its name. The
// only errors are the fatal ones.
func (r *reader) parseLoose(data []byte) (any, bool, error) {
	if !looksJSON(data) {
		return nil, false, nil
	}
	// The bytes are in memory already, but parsing them is work like any
	// other, so they draw on the same budget an archived file would.
	if !r.take(int64(len(data))) {
		return nil, false, ErrTooLarge
	}
	return r.decodeJSON(data, rootShape)
}

// readManifest takes Title, System and CoreVersion from a world.json. The
// shallowest manifest wins: a world folder may carry backups or nested
// packages with manifests of their own further down.
func (r *reader) readManifest(data []byte, depth int) {
	if r.manifestDepth >= 0 && depth >= r.manifestDepth {
		return
	}
	// A manifest's few strings are not worth an ErrTooLarge: it is decoded
	// under a throwaway budget of its own.
	p := pruner{left: 1 << 20}
	data = trimJSON(data)
	if !r.valid.valid(data, nil) {
		return
	}
	m, ok := p.json(data, manifestShape, 0).(map[string]any)
	if !ok {
		return
	}
	r.manifestDepth = depth
	r.world.Title = cutLine(getStr(m, "title"))
	r.system = cutLine(getStr(m, "system"))
	r.coreVersion = cutLine(getStr(m, "coreVersion"))
}

// noteStats feeds the System and CoreVersion fallbacks from one document.
func (r *reader) noteStats(m map[string]any) {
	stats := getObj(m, "_stats")
	export := getObj(stats, "exportSource")
	legacy := getObj(getObj(m, "flags"), "exportSource")
	system := cmp.Or(getStr(stats, "systemId"), getStr(export, "systemId"), getStr(legacy, "system"))
	if system != "" && len(system) <= 64 {
		r.systemVotes[system]++
	}
	core := cmp.Or(getStr(stats, "coreVersion"), getStr(export, "coreVersion"), getStr(legacy, "coreVersion"))
	if isVersion(core) && compareVersions(core, r.bestCore) > 0 {
		r.bestCore = core
	}
}

// isVersion reports a string that starts like a Foundry version ("13.351"),
// so that junk in _stats cannot outrank a real one.
func isVersion(s string) bool {
	major, _, _ := strings.Cut(s, ".")
	_, err := strconv.Atoi(major)
	return err == nil && len(s) <= 32
}

// compareVersions orders dotted version strings numerically ("13.351" after
// "9.280"); a segment that is not a number compares as text.
func compareVersions(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y string
		if i < len(as) {
			x = as[i]
		}
		if i < len(bs) {
			y = bs[i]
		}
		xn, xerr := strconv.Atoi(x)
		yn, yerr := strconv.Atoi(y)
		var c int
		switch {
		case xerr == nil && yerr == nil:
			c = cmp.Compare(xn, yn)
		case x == "":
			c = -1
		case y == "":
			c = 1
		default:
			c = cmp.Compare(x, y)
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

// pendingID is a document read without an id: its kind, its place in the
// World's slice of that kind, and its number among the upload's anonymous
// documents.
type pendingID struct {
	kind  kind
	at, n int
}

// claim reserves a document id within its kind for the document stored at
// index at. A second document with a claimed id is a copy of the first: the
// first one wins and answers for both (see ownership.go).
func (r *reader) claim(k kind, id string, at int) {
	ids := r.seen[k]
	if ids == nil {
		ids = map[string]int{}
		r.seen[k] = ids
	}
	ids[id] = at
}

// toInt converts a decoded number to an int, rejecting what does not fit so a
// hostile 1e300 cannot turn into an implementation-defined value.
func toInt(f float64) (int, bool) {
	if math.IsNaN(f) || f > math.MaxInt32 || f < math.MinInt32 {
		return 0, false
	}
	return int(math.Round(f)), true
}
