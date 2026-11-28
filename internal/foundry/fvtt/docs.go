package fvtt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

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

// parseJSON decodes one JSON value. encoding/json caps nesting itself, so a
// deeply nested hostile document is an error, not a stack overflow.
func parseJSON(data []byte) (any, bool) {
	var v any
	if err := json.Unmarshal(bytes.TrimPrefix(data, utf8BOM), &v); err != nil {
		return nil, false
	}
	return v, true
}

// parseYAML decodes the first YAML document and reshapes it to what
// encoding/json would have produced, so the rest of the package (and
// Actor.System's consumers) see one set of Go types whatever the source.
func parseYAML(data []byte) (v any, ok bool) {
	// yaml.v3 turns its own parse failures into errors, but a decoder bug on
	// hostile input must not take the process down with it.
	defer func() {
		if recover() != nil {
			v, ok = nil, false
		}
	}()
	var raw any
	if err := yaml.Unmarshal(bytes.TrimPrefix(data, utf8BOM), &raw); err != nil {
		return nil, false
	}
	return canonical(raw, 0), true
}

// canonical converts a yaml.v3 value tree to JSON's Go types: every number a
// float64, every mapping a map[string]any. Values JSON cannot express
// (infinities, binary scalars) become nil, i.e. absent.
func canonical(v any, depth int) any {
	if depth > maxTreeDepth*2 {
		return nil
	}
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = canonical(e, depth+1)
		}
		return t
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[fmt.Sprint(k)] = canonical(e, depth+1)
		}
		return out
	case []any:
		for i, e := range t {
			t[i] = canonical(e, depth+1)
		}
		return t
	case string, bool:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case uint64:
		return float64(t)
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil
		}
		return t
	case time.Time:
		return t.Format(time.RFC3339)
	default:
		return nil
	}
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
func (r *reader) addValue(v any, file string) (int, error) {
	switch t := v.(type) {
	case map[string]any:
		ok, err := r.addDoc(t, kindNone, file)
		if err != nil || !ok {
			return 0, err
		}
		return 1, nil
	case []any:
		n := 0
		for _, e := range t {
			m, isDoc := e.(map[string]any)
			if !isDoc {
				continue
			}
			ok, err := r.addDoc(m, kindNone, "")
			if err != nil {
				return n, err
			}
			if ok {
				n++
			}
		}
		return n, nil
	default:
		return 0, nil
	}
}

// addDoc adds one document, sniffing its kind unless the source already knows
// it (a database collection, an Adventure's array). It reports whether the
// object was a recognized Foundry document; the only error is ErrTooLarge.
func (r *reader) addDoc(m map[string]any, k kind, file string) (bool, error) {
	if k == kindNone {
		k = sniff(m)
	}
	switch k {
	case kindJournal:
		r.addJournal(m, file)
	case kindActor:
		if err := r.addActor(m, file); err != nil {
			return false, err
		}
	case kindScene:
		r.addScene(m, file)
	case kindFolder:
		r.addFolder(m)
	case kindAdventure:
		return true, r.addAdventure(m)
	default:
		return false, nil
	}
	r.noteStats(m)
	return true, nil
}

// addAdventure expands an Adventure into the documents it embeds. An entry
// that is a string is a path left behind by `fvtt package unpack
// --expandAdventures`; the file it names arrives as a document of its own.
func (r *reader) addAdventure(m map[string]any) error {
	r.adventures++
	r.adventureName = strings.TrimSpace(getStr(m, "name"))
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
			doc, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if _, err := r.addDoc(doc, part.k, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// readNeDB reads a pre-v11 collection file: JSON lines, append-only, where the
// last line for an _id wins and a $$deleted line retracts it. It reports
// whether any line was a document.
func (r *reader) readNeDB(data []byte, k kind) (bool, error) {
	docs := map[string]map[string]any{}
	var order []string
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 || int64(len(line)) > r.lim.document {
			continue
		}
		v, ok := parseJSON(line)
		if !ok {
			continue
		}
		m, ok := v.(map[string]any)
		if !ok || hasKey(m, "$$indexCreated") || hasKey(m, "$$indexRemoved") {
			continue
		}
		id := getStr(m, "_id")
		if id == "" {
			continue
		}
		if deleted, _ := m["$$deleted"].(bool); deleted {
			delete(docs, id)
			continue
		}
		if _, known := docs[id]; !known {
			order = append(order, id)
		}
		docs[id] = m
	}
	found := false
	for _, id := range order {
		m, ok := docs[id]
		if !ok {
			continue
		}
		// An id deleted and written again appears twice in order; emit it once.
		delete(docs, id)
		ok, err := r.addDoc(m, k, "")
		if err != nil {
			return found, err
		}
		found = found || ok
	}
	return found, nil
}
