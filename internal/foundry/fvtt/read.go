package fvtt

import (
	"bytes"
	"cmp"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// limits is the set of caps one Read runs under. Production uses
// [defaultLimits]; the tests shrink them so a "bomb" is a few kilobytes
// instead of half a gigabyte.
type limits struct {
	expanded int64
	entries  int
	document int64
	asset    int64
	// yaml caps one YAML document. It is far below document because a YAML
	// parse costs many times its input in memory and an unpacked compendium
	// document is kilobytes, never megabytes.
	yaml int64
	// systemNodes caps the JSON values kept across every Actor.System. The
	// decoded tree is the one thing the World retains that can cost an order
	// of magnitude more memory than the bytes it came from, so it has its own
	// budget rather than riding on expanded.
	systemNodes int
}

func defaultLimits() limits {
	return limits{
		expanded:    MaxExpandedBytes,
		entries:     MaxArchiveEntries,
		document:    MaxDocumentBytes,
		asset:       MaxAssetBytes,
		yaml:        4 << 20,
		systemNodes: 4 << 20,
	}
}

// maxTreeDepth bounds every recursive walk over decoded document data; deeper
// values are dropped. Foundry data nests a handful of levels.
const maxTreeDepth = 64

// budget is the running allowance of inflated bytes. It is shared between the
// reader and the asset index, which keeps inflating after Read returned, hence
// the lock.
type budget struct {
	mu   sync.Mutex
	left int64
}

func (b *budget) remaining() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.left
}

// take charges n bytes and reports whether the budget covered them. An
// overdraft empties the budget, so every later charge fails too.
func (b *budget) take(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.left {
		b.left = 0
		return false
	}
	b.left -= n
	return true
}

// reader accumulates one World across every uploaded file.
type reader struct {
	lim    limits
	budget *budget
	world  *World
	assets *assetStore

	seen map[kind]map[string]struct{}
	anon int

	// manifestDepth is the path depth of the world.json already taken, -1
	// when none was.
	manifestDepth int
	system        string
	coreVersion   string

	adventures    int
	adventureName string
	systemVotes   map[string]int
	bestCore      string
	systemNodes   int
}

func readWith(files []File, lim limits) (*World, error) {
	b := &budget{left: lim.expanded}
	r := &reader{
		lim:           lim,
		budget:        b,
		world:         &World{Folders: map[string]Folder{}},
		assets:        newAssetStore(b, lim.asset),
		seen:          map[kind]map[string]struct{}{},
		manifestDepth: -1,
		systemVotes:   map[string]int{},
	}
	for _, f := range files {
		var err error
		if isZip(f.Data) {
			err = r.readZip(f.Data)
		} else {
			err = r.readLoose(f)
		}
		if err != nil {
			return nil, err
		}
	}
	return r.finish()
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
		found, err := r.readNeDB(f.Data, k)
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
	v, parsed := r.parseLoose(f.Data, ext)
	if parsed {
		n, err := r.addValue(v, path.Base(name))
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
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
// content alone cannot tell a document from prose.
func (r *reader) parseLoose(data []byte, ext string) (any, bool) {
	if looksJSON(data) {
		if v, ok := parseJSON(data); ok {
			return v, true
		}
	}
	if ext == ".json" || ext == ".db" || int64(len(data)) > r.lim.yaml {
		return nil, false
	}
	if ext != ".yml" && ext != ".yaml" && !looksText(data) {
		return nil, false
	}
	return parseYAML(data)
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
	v, ok := parseJSON(data)
	if !ok {
		return
	}
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	r.manifestDepth = depth
	r.world.Title = getStr(m, "title")
	r.system = getStr(m, "system")
	r.coreVersion = getStr(m, "coreVersion")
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

// claim reserves a document id within its kind and reports whether it was
// free; a duplicate document is dropped, first one wins.
func (r *reader) claim(k kind, id string) bool {
	ids := r.seen[k]
	if ids == nil {
		ids = map[string]struct{}{}
		r.seen[k] = ids
	}
	if _, dup := ids[id]; dup {
		return false
	}
	ids[id] = struct{}{}
	return true
}

// synthID invents an id for a document that carries none (a right-click
// export under a renamed file). It is deterministic for a given upload.
func (r *reader) synthID(k kind) string {
	for {
		r.anon++
		id := k.String() + "-" + strconv.Itoa(r.anon)
		if _, taken := r.seen[k][id]; !taken {
			return id
		}
	}
}

// chargeSystem counts the values of an actor's system data against the
// retained-tree budget and drops whatever nests deeper than maxTreeDepth.
func (r *reader) chargeSystem(v any, depth int) (any, bool) {
	r.systemNodes++
	if r.systemNodes > r.lim.systemNodes {
		return nil, false
	}
	if depth > maxTreeDepth {
		return nil, true
	}
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			c, ok := r.chargeSystem(e, depth+1)
			if !ok {
				return nil, false
			}
			t[k] = c
		}
	case []any:
		for i, e := range t {
			c, ok := r.chargeSystem(e, depth+1)
			if !ok {
				return nil, false
			}
			t[i] = c
		}
	}
	return v, true
}

// toInt converts a decoded number to an int, rejecting what does not fit so a
// hostile 1e300 cannot turn into an implementation-defined value.
func toInt(f float64) (int, bool) {
	if math.IsNaN(f) || f > math.MaxInt32 || f < math.MinInt32 {
		return 0, false
	}
	return int(math.Round(f)), true
}
