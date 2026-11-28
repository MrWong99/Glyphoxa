package fvtt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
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
//   - one inflated document (document, 16 MiB), or one parsed YAML document
//     (some 20 MiB at the caps yaml and yamlNodes), or one database
//     directory (database, 32 MiB) with its log replayed into a second copy
//     (databaseLog, 8 MiB), its tables' index blocks and one table block the
//     size of a document;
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
	// yaml and yamlNodes cap one YAML document, by size and by what
	// [yamlNodeEstimate] makes of it; yamlTotal caps the YAML parsed over the
	// whole Read. They are far below document and expanded because yaml.v3
	// allocates up to 330 bytes for a byte of input and takes up to 300 ns
	// over it, whatever the text is made of (comments are the worst), so
	// what a parse costs is bounded by how much is parsed and by nothing
	// else. Measured over the corpus of TestYAMLWorstCases: a document that
	// passes both of its caps allocates at most 32 MiB, and yamlTotal bytes
	// take under two seconds. Only `fvtt package unpack --yaml` writes YAML,
	// one document of kilobytes to a file.
	//
	// "Whatever the text is made of" holds for what is parsed, and two parts
	// of the language are not, because they break it: a %TAG directive makes
	// yaml.v3 allocate without bound, and aliases make a walk over the
	// parsed tree one. See yamlRefused and yamlPlain.
	//
	// yamlSniffed is the same cap for the loose files that only might be
	// YAML: text under some other name. They have a budget of their own, a
	// small one, so that a GM's notes beside an export cannot use up what
	// the export's documents need.
	yaml        int64
	yamlNodes   int
	yamlTotal   int64
	yamlSniffed int64
	// database caps the files of one LevelDB directory, which are held in
	// memory together; databaseLog caps its write-ahead logs, which are
	// replayed into a second copy; manifest caps its manifests, every record
	// of which goleveldb turns into fifteen times its bytes of bookkeeping.
	// A real manifest is a few kilobytes: LevelDB starts a new one each time
	// the database is opened.
	database    int64
	databaseLog int64
	manifest    int64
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
		expanded:    MaxExpandedBytes,
		entries:     MaxArchiveEntries,
		directory:   2 << 20,
		document:    MaxDocumentBytes,
		yaml:        256 << 10,
		yamlNodes:   120_000,
		yamlTotal:   4 << 20,
		yamlSniffed: 1 << 20,
		database:    32 << 20,
		databaseLog: 8 << 20,
		manifest:    1 << 20,
		decoded:     24 << 20,
		subtree:     4096,
		asset:       MaxAssetBytes,
		assetWork:   256 << 20,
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

	// ctx ends the Read early; halt is the error it ended with, once it
	// has. unpolled counts the work done since the context and the pacer
	// were last consulted. See poll and step.
	ctx      context.Context
	halt     error
	unpolled int64
	pacer    *gcPacer

	// left is what remains of lim.expanded, yamlLeft of lim.yamlTotal and
	// sniffLeft of lim.yamlSniffed.
	left      int64
	yamlLeft  int64
	sniffLeft int64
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
		yamlLeft:      lim.yamlTotal,
		sniffLeft:     lim.yamlSniffed,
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

// isYAMLName reports a file that says by its name that it is YAML.
func isYAMLName(lower string) bool {
	ext := path.Ext(lower)
	return ext == ".yml" || ext == ".yaml"
}

func (r *reader) readAll(files []File) error {
	if err := r.poll(); err != nil {
		return err
	}
	// More YAML than one Read parses is refused on the sizes alone, before
	// anything is read: the loose files here, each archive's in readZip.
	var declared int64
	for _, f := range files {
		if n := int64(len(f.Data)); !isZip(f.Data) && n <= r.lim.yaml && isYAMLName(strings.ToLower(f.Name)) {
			declared += n
		}
	}
	if declared > r.yamlLeft {
		return ErrTooLarge
	}
	for _, f := range files {
		var err error
		if isZip(f.Data) {
			err = r.readZip(f.Data)
		} else {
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
// NeDB file, or (failing all of those) an asset a document may point at.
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
		}
		return nil
	}
	docLike := ext == ".json" || ext == ".yml" || ext == ".yaml" || ext == ".db"
	if int64(len(f.Data)) > r.lim.document {
		if docLike || looksJSON(f.Data) {
			r.world.IgnoredFiles++
		}
		return nil
	}
	v, parsed, err := r.parseLoose(f.Data, ext)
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

// parseLoose decodes an upload by its content: JSON when it opens like JSON,
// else YAML when it is text. The extension only breaks the tie for YAML, where
// content alone cannot tell a document from prose. The only errors are the
// fatal ones.
func (r *reader) parseLoose(data []byte, ext string) (any, bool, error) {
	asJSON := looksJSON(data)
	named := ext == ".yml" || ext == ".yaml"
	asYAML := ext != ".json" && ext != ".db" && int64(len(data)) <= r.lim.yaml &&
		(named || looksText(data))
	// A file that only might be YAML (a note, an SVG map) is tried while the
	// budget for such files lasts and is an asset after that; only a file
	// that says it is YAML can fail the Read for being too much of it.
	budget := &r.yamlLeft
	if !named {
		budget = &r.sniffLeft
		if asYAML && int64(len(data)) > *budget {
			asYAML = false
		}
	}
	if !asJSON && !asYAML {
		return nil, false, nil
	}
	// The bytes are in memory already, but parsing them is work like any
	// other, so they draw on the same budget an archived file would.
	if !r.take(int64(len(data))) {
		return nil, false, ErrTooLarge
	}
	if asJSON {
		if v, ok, err := r.decodeJSON(data, rootShape); ok || err != nil {
			return v, ok, err
		}
	}
	if !asYAML {
		return nil, false, nil
	}
	return r.decodeYAML(data, rootShape, budget)
}

func looksText(data []byte) bool {
	return len(data) > 0 && bytes.IndexByte(data, 0) < 0 && utf8.Valid(data)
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
	if !json.Valid(data) {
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
