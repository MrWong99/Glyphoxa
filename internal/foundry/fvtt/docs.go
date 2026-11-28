package fvtt

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// kind is the document type the reader sorts a decoded object into.
type kind int

const (
	kindNone kind = iota
	kindJournal
	kindActor
	kindScene
	kindFolder
	kindAdventure
)

func (k kind) String() string {
	switch k {
	case kindJournal:
		return "journal"
	case kindActor:
		return "actor"
	case kindScene:
		return "scene"
	case kindFolder:
		return "folder"
	case kindAdventure:
		return "adventure"
	default:
		return "unknown"
	}
}

// documentName is the Foundry document class name, as it appears in UUIDs and
// export file names.
func (k kind) documentName() string {
	switch k {
	case kindJournal:
		return "JournalEntry"
	case kindActor:
		return "Actor"
	case kindScene:
		return "Scene"
	case kindFolder:
		return "Folder"
	case kindAdventure:
		return "Adventure"
	default:
		return ""
	}
}

// collectionKinds maps the collection part of a _key ("!journal!<id>") to a
// kind. A collection missing here (items, tables, macros...) is a Foundry
// document this package deliberately does not read.
var collectionKinds = map[string]kind{
	"journal":    kindJournal,
	"actors":     kindActor,
	"scenes":     kindScene,
	"folders":    kindFolder,
	"adventures": kindAdventure,
}

var documentKinds = map[string]kind{
	"JournalEntry": kindJournal,
	"Actor":        kindActor,
	"Scene":        kindScene,
	"Folder":       kindFolder,
	"Adventure":    kindAdventure,
}

// folderDocumentTypes is CONST.FOLDER_DOCUMENT_TYPES.
var folderDocumentTypes = map[string]bool{
	"ActiveEffect": true, "Actor": true, "Adventure": true, "Item": true,
	"Scene": true, "JournalEntry": true, "Playlist": true, "RollTable": true,
	"Cards": true, "Macro": true, "Compendium": true,
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// looksJSON reports whether data opens like a JSON object or array.
func looksJSON(data []byte) bool {
	d := bytes.TrimLeft(bytes.TrimPrefix(data, utf8BOM), " \t\r\n")
	return len(d) > 0 && (d[0] == '{' || d[0] == '[')
}

// trimJSON drops what may surround a JSON value: a byte order mark before it
// and white space on either side.
func trimJSON(data []byte) []byte {
	return bytes.Trim(bytes.TrimPrefix(data, utf8BOM), " \t\r\n")
}

// decodeJSON decodes the parts of a JSON text that shape s keeps. ok is false
// for text that is not valid JSON; the only errors are the fatal ones:
// ErrTooLarge, once the Read has decoded more than its budget, and the
// context's. encoding/json caps nesting itself, so a deeply nested hostile
// document is invalid, not a stack overflow.
func (r *reader) decodeJSON(data []byte, s *shape) (any, bool, error) {
	data = trimJSON(data)
	valid := json.Valid(data)
	// Validating and decoding are each a pass over the text, the two longest
	// stretches of a Read that nothing can interrupt; the context is
	// consulted between them and after.
	if err := r.step(len(data)); err != nil {
		return nil, false, err
	}
	if !valid {
		return nil, false, nil
	}
	v := r.prune.json(data, s, 0)
	if r.prune.spent {
		return nil, false, ErrTooLarge
	}
	if err := r.step(len(data)); err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// decodeYAML decodes the parts of the first YAML document in data that shape
// s keeps. ok is false for a text that is too large to parse safely, that
// uses what Foundry's tools never write (see yamlRefused and yamlPlain) or
// that does not parse; the only errors are the fatal ones, ErrTooLarge among
// them once the Read has parsed all the YAML it may. budget is what it still
// may: r.yamlLeft, or r.sniffLeft for a file that does not claim to be YAML.
//
// The budget is charged before the parse and whatever comes of it, which is
// what makes the cost of an upload's YAML a matter of arithmetic: no more
// than the two budgets' bytes ever reach yaml.v3.
func (r *reader) decodeYAML(data []byte, s *shape, budget *int64) (any, bool, error) {
	data = bytes.TrimPrefix(data, utf8BOM)
	if int64(len(data)) > r.lim.yaml || yamlNodeEstimate(data) > r.lim.yamlNodes || yamlRefused(data) {
		return nil, false, nil
	}
	n := int64(len(data))
	if n > *budget {
		*budget = 0
		return nil, false, ErrTooLarge
	}
	*budget -= n
	v, ok := r.pruneYAML(data, s)
	// A parse leaves up to a hundred times the text behind: the collector
	// is asked after every one, however small. The context comes first: a
	// decode it cut short may look like anything.
	if err := r.poll(); err != nil {
		return nil, false, err
	}
	if r.prune.spent {
		return nil, false, ErrTooLarge
	}
	return v, ok, nil
}

// yamlRefused reports a YAML text that is not handed to yaml.v3 at all,
// because it uses a part of the language whose cost the size of the text
// does not bound and that no Foundry tool writes:
//
//   - A directive. yaml.v3 copies the prefix a %TAG directive declares onto
//     every node tagged with its handle, so a prefix of a hundred kilobytes
//     and fifty thousand tags make gigabytes out of one document, and it
//     compares every directive with all the ones before it. The scanner
//     reads a directive wherever a "%" stands in the first column between
//     two tokens, so any line that opens with one is refused: in the first
//     document or a later one, and inside a scalar as well, where it would
//     have been text. A line is whatever yaml.v3 ends one with (LF, CR, NEL,
//     LS, PS); byte order marks at its start are passed over, because the
//     scanner drops one there.
//   - Anything but UTF-8. yaml.v3 also reads UTF-16, told by its byte order
//     mark, and in that the test above would see nothing.
//
// Foundry's CLI writes a document as one mapping whose multi-line strings
// are block scalars indented under their key: no line of it opens with "%".
func yamlRefused(data []byte) bool {
	if !utf8.Valid(data) {
		return true
	}
	start := true // at the start of a line, byte order marks aside
	for i := 0; i < len(data); i++ {
		switch c := data[i]; {
		case c == '\n' || c == '\r':
			start = true
		case c == '%' && start:
			return true
		case c == 0xC2 && i+1 < len(data) && data[i+1] == 0x85: // NEL
			start, i = true, i+1
		case c == 0xE2 && i+2 < len(data) && data[i+1] == 0x80 && (data[i+2] == 0xA8 || data[i+2] == 0xA9): // LS, PS
			start, i = true, i+2
		case start && bytes.HasPrefix(data[i:], utf8BOM):
			i += len(utf8BOM) - 1
		default:
			start = false
		}
	}
	return false
}

// yamlInput hands a YAML text to yaml.v3 piece by piece, so that a parse is
// work the Read counts and its context can end: the parser fails with the
// error Read returns.
type yamlInput struct {
	r    *reader
	data []byte
}

func (in *yamlInput) Read(p []byte) (int, error) {
	if len(in.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, in.data)
	in.data = in.data[n:]
	if err := in.r.step(n); err != nil {
		return 0, err
	}
	return n, nil
}

func (r *reader) pruneYAML(data []byte, s *shape) (v any, ok bool) {
	// yaml.v3 turns its own parse failures into errors, but a decoder bug on
	// hostile input must not take the process down with it.
	defer func() {
		if recover() != nil {
			v, ok = nil, false
		}
	}()
	// Only the first document of a stream is parsed, and into a Node:
	// decoding into Go values would resolve merges and tags yaml.v3's way.
	var doc yaml.Node
	switch err := yaml.NewDecoder(&yamlInput{r: r, data: data}).Decode(&doc); {
	case errors.Is(err, io.EOF):
		return nil, true // an empty stream
	case err != nil:
		return nil, false
	}
	if !r.yamlPlain(&doc) {
		return nil, false
	}
	return r.prune.yaml(&doc, s, 0), true
}

// yamlPlain reports a parsed document without a single alias in it. One
// with an alias is ignored as a whole, like one that does not parse.
//
// An alias makes a tree into a graph: the walk over it visits a value once
// for every path that leads there, and a few hundred bytes of aliases to
// aliases make that billions of visits, whatever each one is charged. The
// Foundry CLI dumps data it parsed from JSON, which shares nothing, so it
// writes neither anchors nor aliases; and a merge key ("<<") is only ever of
// use with one, so merges are not resolved either: "<<" is a key like any
// other. Without aliases the document is a tree of at most as many nodes as
// yamlNodeEstimate counted, and every walk over it is linear.
func (r *reader) yamlPlain(doc *yaml.Node) bool {
	// Not recursive: a document may nest ten thousand deep.
	stack := []*yaml.Node{doc}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n.Kind == yaml.AliasNode || n.Alias != nil || r.step(0) != nil {
			return false
		}
		stack = append(stack, n.Content...)
	}
	return true
}

func getObj(m map[string]any, key string) map[string]any {
	o, _ := m[key].(map[string]any)
	return o
}

func getArr(m map[string]any, key string) []any {
	a, _ := m[key].([]any)
	return a
}

func getStr(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func getNum(m map[string]any, key string) (float64, bool) {
	f, ok := m[key].(float64)
	if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func getInt(m map[string]any, key string) (int, bool) {
	f, ok := getNum(m, key)
	if !ok {
		return 0, false
	}
	return toInt(f)
}

func isObj(m map[string]any, key string) bool {
	_, ok := m[key].(map[string]any)
	return ok
}

func isArr(m map[string]any, key string) bool {
	_, ok := m[key].([]any)
	return ok
}

func isStr(m map[string]any, key string) bool {
	_, ok := m[key].(string)
	return ok
}

// sniff decides what a decoded object is. The most explicit evidence wins: the
// _key an unpack wrote, then the UUID an export stamped, then the shape of
// the data. An explicit marker naming a type this package does not read
// settles it as unrecognized; shape is not consulted to overrule it.
func sniff(m map[string]any) kind {
	if key := getStr(m, "_key"); strings.HasPrefix(key, "!") {
		if coll, _, ok := strings.Cut(key[1:], "!"); ok {
			return collectionKinds[coll]
		}
	}
	if uuid := exportUUID(m); uuid != "" {
		if name, _, ok := strings.Cut(uuid, "."); ok {
			return documentKinds[name]
		}
	}
	switch {
	case isArr(m, "actors") && isArr(m, "journal") && isArr(m, "scenes"):
		return kindAdventure
	case (isObj(m, "grid") || hasKey(m, "gridType")) &&
		(isArr(m, "walls") || isArr(m, "notes") || isArr(m, "levels") || isArr(m, "tokens")):
		return kindScene
	case isArr(m, "pages"):
		return kindJournal
	case isObj(m, "prototypeToken"),
		isStr(m, "type") && isArr(m, "items") && (isObj(m, "system") || isObj(m, "data")),
		isStr(m, "type") && isObj(m, "token") && isObj(m, "data"):
		return kindActor
	case isStr(m, "sorting") && folderDocumentTypes[getStr(m, "type")]:
		return kindFolder
	case isStr(m, "content") && isStr(m, "name") && !hasKey(m, "type") && !hasKey(m, "speaker"):
		// A pre-v10 journal entry: its text sat on the entry itself.
		return kindJournal
	default:
		return kindNone
	}
}

func hasKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

func exportUUID(m map[string]any) string {
	return getStr(getObj(getObj(m, "_stats"), "exportSource"), "uuid")
}

// addValue adds the document or array of documents v decoded to, and returns
// how many of them were recognized. file is the name they arrived under, for
// the id an export keeps only in its file name.
func (r *reader) addValue(v any, file string) int {
	switch t := v.(type) {
	case map[string]any:
		if r.addDoc(t, kindNone, file) {
			return 1
		}
		return 0
	case []any:
		n := 0
		for _, e := range t {
			if m, isDoc := e.(map[string]any); isDoc && r.addDoc(m, kindNone, "") {
				n++
			}
		}
		return n
	default:
		return 0
	}
}

// addDoc adds one document, sniffing its kind unless the source already knows
// it (a database collection, an Adventure's array). It reports whether the
// object was a recognized Foundry document.
func (r *reader) addDoc(m map[string]any, k kind, file string) bool {
	if k == kindNone {
		k = sniff(m)
	}
	switch k {
	case kindJournal:
		r.addJournal(m, file)
	case kindActor:
		r.addActor(m, file)
	case kindScene:
		r.addScene(m, file)
	case kindFolder:
		r.addFolder(m)
	case kindAdventure:
		r.addAdventure(m)
		return true
	default:
		return false
	}
	r.noteStats(m)
	return true
}

// addAdventure expands an Adventure into the documents it embeds. An entry
// that is a string is a path left behind by `fvtt package unpack
// --expandAdventures`; the file it names arrives as a document of its own.
func (r *reader) addAdventure(m map[string]any) {
	r.adventures++
	r.adventureName = cutLine(strings.TrimSpace(getStr(m, "name")))
	for _, part := range []struct {
		key string
		k   kind
	}{
		{"folders", kindFolder},
		{"journal", kindJournal},
		{"actors", kindActor},
		{"scenes", kindScene},
	} {
		for _, e := range getArr(m, part.key) {
			if doc, ok := e.(map[string]any); ok {
				r.addDoc(doc, part.k, "")
			}
		}
	}
}

// nedbSource opens a NeDB file's bytes from the start; done releases what
// open acquired. The file is read twice and never held whole.
type nedbSource func() (r io.Reader, done func(), err error)

// lineReader yields the lines of a stream one at a time, in one reused
// buffer. A line longer than limit is reported as such and not kept.
type lineReader struct {
	br    *bufio.Reader
	buf   []byte
	limit int
}

// next returns the next line without its newline. long reports a line over
// the limit, whose bytes are gone. The error is io.EOF after the last line.
func (l *lineReader) next() (line []byte, long bool, err error) {
	l.buf = l.buf[:0]
	some := false
	for {
		chunk, readErr := l.br.ReadSlice('\n')
		some = some || len(chunk) > 0
		switch need := len(l.buf) + len(chunk); {
		case long:
		case need > l.limit+1:
			long, l.buf = true, l.buf[:0]
		default:
			if need > cap(l.buf) {
				// Doubling, not append's quarter steps: a line of megabytes
				// would otherwise leave five times its size in garbage.
				grown := make([]byte, len(l.buf), min(max(2*cap(l.buf), need), l.limit+1))
				copy(grown, l.buf)
				l.buf = grown
			}
			l.buf = append(l.buf, chunk...)
		}
		switch {
		case readErr == nil, errors.Is(readErr, io.EOF) && some:
			return bytes.TrimSpace(l.buf), long, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
		default:
			return nil, false, readErr
		}
	}
}

// nedbLines runs visit over every line of a NeDB file that fits the document
// limit, numbered from zero. ok is false for a stream that cannot be read to
// its end; the only errors are the fatal ones.
func (r *reader) nedbLines(open nedbSource, visit func(n int, line []byte) error) (bool, error) {
	src, done, err := open()
	if err != nil {
		return false, nil
	}
	defer done()
	lr := lineReader{br: bufio.NewReaderSize(src, streamChunk), limit: int(min(r.lim.document, math.MaxInt32))}
	for n := 0; ; n++ {
		line, long, err := lr.next()
		switch {
		case errors.Is(err, io.EOF):
			return true, nil
		case r.fatal(err):
			return false, err
		case err != nil:
			return false, nil
		}
		if err := r.step(len(line)); err != nil {
			return false, err
		}
		if long || len(line) == 0 {
			continue
		}
		if err := visit(n, line); err != nil {
			return false, err
		}
	}
}

// readNeDB reads a pre-v11 collection file: JSON lines, append-only, where the
// last line for an _id wins and a $$deleted line retracts it. found reports
// whether any line was a document, blank whether the file held nothing at all.
//
// The lines for one _id are that document's history, not copies of it: the
// last is what the world holds, exactly as Foundry reads the file, and the
// ownership of an earlier line does not tighten it (a journal the GM has
// since shown to the players stays shown). Copies are what two files of one
// upload hold under one id; those meet in identify.
//
// A world's file can be far larger than any one document in it, and decoding
// every line only to throw most away would hold them all. So the file is
// streamed twice: the first pass notes which line is the last word on each
// _id, the second decodes exactly those lines, one at a time.
func (r *reader) readNeDB(open nedbSource, k kind) (found, blank bool, err error) {
	// last maps an _id to the line that decides it, -1 once deleted.
	last := map[string]int{}
	blank = true
	ok, err := r.nedbLines(open, func(n int, line []byte) error {
		blank = false
		if line = trimJSON(line); !json.Valid(line) || line[0] != '{' {
			return nil
		}
		// The head of every line is decoded and dropped at once; only a new
		// _id stays, and is charged.
		head := pruner{left: math.MaxInt64}
		m, _ := head.json(line, nedbHeadShape, 0).(map[string]any)
		id := getStr(m, "_id")
		if id == "" || hasKey(m, "$$indexCreated") || hasKey(m, "$$indexRemoved") {
			return nil
		}
		if !exactText(id) {
			// An id that did not decode to what the file holds (see shortID)
			// cannot be matched with the lines that update or delete it: two
			// such ids look alike here. Reading the line anyway could bring
			// back a document the world deleted, so it is not read.
			return nil
		}
		if _, known := last[id]; !known && !r.prune.charge(costMember+int64(len(id))) {
			return ErrTooLarge
		}
		if deleted, _ := m["$$deleted"].(bool); deleted {
			n = -1
		}
		last[id] = n
		return nil
	})
	if err != nil || !ok {
		return false, blank, err
	}
	winners := make(map[int]struct{}, len(last))
	for _, n := range last {
		if n >= 0 {
			winners[n] = struct{}{}
		}
	}
	last = nil
	_, err = r.nedbLines(open, func(n int, line []byte) error {
		if _, wins := winners[n]; !wins {
			return nil
		}
		v := r.prune.json(trimJSON(line), documentShape, 0)
		if r.prune.spent {
			return ErrTooLarge
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		found = r.addDoc(m, k, "") || found
		return nil
	})
	return found, blank, err
}
