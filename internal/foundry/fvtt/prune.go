package fvtt

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// A Foundry document is mostly data this package never looks at: a scene's
// walls, an actor's items, every module's flags. Decoding a document into a
// generic tree materializes all of it, and a tree costs thirty times the
// bytes it came from, which turns a small upload into gigabytes of heap. So documents are never decoded whole. A
// shape names the members the model reads; the pruning decoder walks the raw
// text, materializes those and steps over everything else without
// allocating. What it does materialize is charged against one budget for the
// whole Read, so the decoded size is bounded, not just the bytes read.

// shape says which parts of a value are decoded.
type shape struct {
	// fields are the members kept of an object; any other member is skipped.
	fields map[string]member
	// each, when set, keeps every member of an object not named in fields
	// (an ownership map is keyed by user id).
	each *shape
	// elem is the shape of an array's elements.
	elem *shape
	// scalar keeps a string, number or boolean.
	scalar bool
	// whole decodes whatever is there generically, provided it is small: the
	// parts of an actor's system data whose layout each game system chooses.
	whole bool
	// cost is charged for each object decoded under this shape, on top of
	// what its members cost: the struct the model builds from it.
	cost int64
}

// member is one kept object member. key is the member's name as one shared
// string, so that decoding a million pages does not allocate a million
// copies of "name".
type member struct {
	key string
	*shape
}

func object(members map[string]*shape) *shape {
	s := &shape{fields: make(map[string]member, len(members))}
	for k, m := range members {
		s.fields[k] = member{key: k, shape: m}
	}
	return s
}

func (s *shape) with(cost int64) *shape {
	s.cost = cost
	return s
}

func (s *shape) withScalar() *shape {
	s.scalar = true
	return s
}

// Charges, in bytes, for what the decoder materializes. They are estimates
// of Go's real costs, rounded up: the budget must bound the heap, not
// describe it.
const (
	costObject  = 64 // an empty map
	costMember  = 48 // one map entry
	costElement = 32 // one slice slot, with append's slack
	costScalar  = 16
	// costWholeNode is one value of a generically decoded subtree. An empty
	// object in an array, the worst case per input byte, is a map header plus
	// an interface slot with append's slack.
	costWholeNode = 96
)

var (
	scalarShape = &shape{scalar: true}
	// presentShape keeps nothing but the fact that the member exists and
	// what JSON type it has, which is all sniffing asks of walls or items.
	presentShape = &shape{}
	wholeShape   = &shape{whole: true}

	ownershipShape = &shape{each: scalarShape}
	statsShape     = object(map[string]*shape{
		"systemId": scalarShape, "coreVersion": scalarShape, "compendiumSource": scalarShape,
		"exportSource": object(map[string]*shape{"uuid": scalarShape, "systemId": scalarShape, "coreVersion": scalarShape}),
	})
	flagsShape = object(map[string]*shape{
		"core":         object(map[string]*shape{"sourceId": scalarShape}),
		"exportSource": object(map[string]*shape{"system": scalarShape, "coreVersion": scalarShape}),
	})
	textureFields = map[string]*shape{
		"src": scalarShape, "offsetX": scalarShape, "offsetY": scalarShape,
		"scaleX": scalarShape, "scaleY": scalarShape, "rotation": scalarShape, "fit": scalarShape,
	}
	// An embedded document may also be the id of one stored under a key of
	// its own (a LevelDB world), hence the scalar.
	pageShape = object(map[string]*shape{
		"_id": scalarShape, "name": scalarShape, "type": scalarShape, "src": scalarShape, "sort": scalarShape,
		"ownership": ownershipShape, "permission": ownershipShape,
		"image": object(map[string]*shape{"caption": scalarShape}),
		"title": object(map[string]*shape{"show": scalarShape}),
		"text":  object(map[string]*shape{"content": scalarShape, "format": scalarShape, "markdown": scalarShape}),
	}).with(256).withScalar()
	noteShape = object(map[string]*shape{
		"_id": scalarShape, "x": scalarShape, "y": scalarShape,
		"entryId": scalarShape, "pageId": scalarShape, "text": scalarShape,
	}).with(128).withScalar()
	levelShape = object(map[string]*shape{
		"_id": scalarShape, "name": scalarShape, "sort": scalarShape,
		"background": object(map[string]*shape{"src": scalarShape}),
		"textures":   object(textureFields),
	}).with(128).withScalar()
	// systemShape keeps the parts of an actor's system data that a biography
	// or a short fact can live in; attributes, resources, spell slots and the
	// rest stay undecoded.
	systemShape = object(map[string]*shape{
		"details": wholeShape, "biography": wholeShape, "description": wholeShape, "notes": wholeShape, "bio": wholeShape,
	})

	// documentShape is the union of what the model reads of a journal entry,
	// an actor, a scene and a folder; which of them a document is shows only
	// after it is decoded.
	documentShape = object(documentFields()).with(384)
	// rootShape is a file's top level: a document, an Adventure (whose arrays
	// hold documents) or an array of documents.
	rootShape = func() *shape {
		fields := documentFields()
		docs := &shape{elem: documentShape}
		fields["actors"], fields["scenes"], fields["folders"] = docs, docs, docs
		// A scene's journal is an id, an Adventure's the array of its entries.
		fields["journal"] = &shape{scalar: true, elem: documentShape}
		doc := object(fields).with(384)
		root := object(fields).with(384)
		root.elem = doc
		return root
	}()

	manifestShape = object(map[string]*shape{"title": scalarShape, "system": scalarShape, "coreVersion": scalarShape})
	// nedbHeadShape is what deciding a NeDB line's fate needs.
	nedbHeadShape = object(map[string]*shape{
		"_id": scalarShape, "$$deleted": scalarShape, "$$indexCreated": presentShape, "$$indexRemoved": presentShape,
	})
)

func documentFields() map[string]*shape {
	grid := object(map[string]*shape{"type": scalarShape, "size": scalarShape}).withScalar()
	token := object(map[string]*shape{"name": scalarShape})
	fields := map[string]*shape{
		"ownership": ownershipShape, "permission": ownershipShape,
		"_stats": statsShape, "flags": flagsShape,
		"pages": {elem: pageShape}, "notes": {elem: noteShape}, "levels": {elem: levelShape},
		"grid": grid, "background": object(textureFields),
		"prototypeToken": token, "token": token,
		"system": systemShape, "data": systemShape,
	}
	for _, k := range []string{
		"_id", "_key", "name", "folder", "parent", "type", "sorting", "content", "img",
		"journal", "journalEntryPage", "initialLevel",
		"width", "height", "padding", "gridType", "shiftX", "shiftY",
	} {
		fields[k] = scalarShape
	}
	// Read only to tell document types apart.
	for _, k := range []string{"walls", "tokens", "items", "speaker"} {
		fields[k] = presentShape
	}
	return fields
}

// What a member that is present but not decoded stands for: sniffing and
// "is this the right type" checks see the JSON type, nothing else.
var (
	emptyObject = map[string]any{}
	emptyArray  = []any{}
)

// pruner decodes values under shapes and keeps the running budget of what
// it materialized.
type pruner struct {
	// left is the remaining budget, in the cost constants' bytes.
	left int64
	// subtree caps the values of one whole-decoded subtree.
	subtree int
	// spent is set once a charge did not fit; the decode in progress is then
	// worthless and its caller reports ErrTooLarge.
	spent bool
	// work, when set, is told of the bytes the decoder has passed over and
	// answers whether to go on: it is how the Read's context reaches into a
	// decode. stopped is set once it said no; the decode in progress is then
	// worthless too, and its caller reports why the Read ended.
	work    func(n int) bool
	stopped bool
}

// skipPoll is how many bytes of one value the decoder steps over between
// two reports of its work; a value shorter than that is not reported by
// itself, the caller accounts for the text as a whole.
const skipPoll = 16 << 10

// worked reports n bytes passed over and whether the decode may go on.
func (p *pruner) worked(n int) bool {
	if p.stopped {
		return false
	}
	if p.work != nil && !p.work(n) {
		p.stopped = true
		return false
	}
	return true
}

func (p *pruner) charge(n int64) bool {
	if p.spent || n > p.left {
		p.spent = true
		return false
	}
	p.left -= n
	return true
}

func skipSpace(d []byte, i int) int {
	for i < len(d) && (d[i] == ' ' || d[i] == '\n' || d[i] == '\t' || d[i] == '\r') {
		i++
	}
	return i
}

// scanString returns the index just past the string that opens at d[i], or
// -1 when it never closes.
func scanString(d []byte, i int) int {
	for j := i + 1; ; {
		k := bytes.IndexByte(d[j:], '"')
		if k < 0 {
			return -1
		}
		k += j
		// A quote closes the string unless an odd run of backslashes
		// escapes it.
		slashes := 0
		for q := k - 1; q > i && d[q] == '\\'; q-- {
			slashes++
		}
		if slashes%2 == 0 {
			return k + 1
		}
		j = k + 1
	}
}

// skipValue returns the index just past the JSON value that starts at d[i],
// or -1 when the text ends first or the decode was stopped. It keeps no
// stack: the text was validated before, so counting brackets is enough to
// find where a value ends.
//
// Stepping over a value is the one stretch of a decode that can be as long
// as the document, so it is where the work is reported from.
func (p *pruner) skipValue(d []byte, i int) int {
	if i >= len(d) {
		return -1
	}
	switch d[i] {
	case '"':
		end := scanString(d, i)
		if end-i >= skipPoll && !p.worked(end-i) {
			return -1
		}
		return end
	case '{', '[':
		depth, mark := 0, i
		for j := i; j < len(d); j++ {
			switch d[j] {
			case '"':
				if j = scanString(d, j); j < 0 {
					return -1
				}
				j--
			case '{', '[':
				depth++
			case '}', ']':
				if depth--; depth == 0 {
					if j-mark >= skipPoll && !p.worked(j-mark) {
						return -1
					}
					return j + 1
				}
			}
			if j-mark >= skipPoll {
				if !p.worked(j - mark) {
					return -1
				}
				mark = j
			}
		}
		return -1
	default:
		j := i
		for j < len(d) && d[j] != ',' && d[j] != '}' && d[j] != ']' && d[j] != ' ' && d[j] != '\n' && d[j] != '\t' && d[j] != '\r' {
			j++
		}
		if j == i {
			return -1
		}
		return j
	}
}

// walkObject calls visit with the raw key (quotes included) and raw value of
// each member of the object that opens at d[0], until visit returns false.
func (p *pruner) walkObject(d []byte, visit func(key, value []byte) bool) {
	i := skipSpace(d, 1)
	for i < len(d) && d[i] == '"' {
		end := scanString(d, i)
		if end < 0 {
			return
		}
		key := d[i:end]
		i = skipSpace(d, end)
		if i >= len(d) || d[i] != ':' {
			return
		}
		i = skipSpace(d, i+1)
		end = p.skipValue(d, i)
		if end < 0 {
			return
		}
		if !visit(key, d[i:end]) {
			return
		}
		i = skipSpace(d, end)
		if i >= len(d) || d[i] != ',' {
			return
		}
		i = skipSpace(d, i+1)
	}
}

// walkArray calls visit with each raw element of the array that opens at
// d[0], until visit returns false.
func (p *pruner) walkArray(d []byte, visit func(value []byte) bool) {
	i := skipSpace(d, 1)
	for i < len(d) && d[i] != ']' {
		end := p.skipValue(d, i)
		if end < 0 {
			return
		}
		if !visit(d[i:end]) {
			return
		}
		i = skipSpace(d, end)
		if i >= len(d) || d[i] != ',' {
			return
		}
		i = skipSpace(d, i+1)
	}
}

// unquote decodes a raw JSON string token.
func unquote(tok []byte) (string, bool) {
	if len(tok) < 2 {
		return "", false
	}
	inner := tok[1 : len(tok)-1]
	plain := utf8.Valid(inner)
	for _, c := range inner {
		if c == '\\' || c < 0x20 {
			plain = false
			break
		}
	}
	if plain {
		return string(inner), true
	}
	var s string
	if err := json.Unmarshal(tok, &s); err != nil {
		return "", false
	}
	return s, true
}

// json decodes the JSON value d under shape s. d must be valid JSON without
// leading space. A value the shape does not keep, or of another type than the
// shape expects, comes back as the empty value of its JSON type.
//
// What it returns is worthless once spent or stopped is set: the caller
// must look at both before it uses the value.
func (p *pruner) json(d []byte, s *shape, depth int) any {
	if len(d) == 0 || p.spent || p.stopped {
		return nil
	}
	switch d[0] {
	case '{':
		switch {
		case depth >= maxTreeDepth:
			return emptyObject
		case s.fields != nil || s.each != nil:
			return p.jsonObject(d, s, depth)
		case s.whole:
			return p.jsonWhole(d)
		default:
			return emptyObject
		}
	case '[':
		switch {
		case depth >= maxTreeDepth:
			return emptyArray
		case s.elem != nil:
			if !p.charge(costElement) {
				return nil
			}
			out := []any{}
			p.walkArray(d, func(value []byte) bool {
				if !p.charge(costElement) {
					return false
				}
				out = append(out, p.json(value, s.elem, depth+1))
				return !p.spent && !p.stopped
			})
			return out
		case s.whole:
			return p.jsonWhole(d)
		default:
			return emptyArray
		}
	case '"':
		if !s.scalar && !s.whole {
			return ""
		}
		str, ok := unquote(d)
		if !ok || !p.charge(costScalar+int64(len(str))) {
			return nil
		}
		return str
	case 't', 'f':
		return (s.scalar || s.whole) && d[0] == 't'
	case 'n':
		return nil
	default:
		if !s.scalar && !s.whole {
			return float64(0)
		}
		// A number too large for a float64 is treated as absent, like any
		// other value of the wrong type.
		f, err := strconv.ParseFloat(string(d), 64)
		if err != nil || !p.charge(costScalar) {
			return nil
		}
		return f
	}
}

func (p *pruner) jsonObject(d []byte, s *shape, depth int) any {
	if !p.charge(costObject + s.cost) {
		return nil
	}
	out := map[string]any{}
	p.walkObject(d, func(key, value []byte) bool {
		var (
			m     member
			known bool
			name  string
		)
		if bytes.IndexByte(key, '\\') < 0 {
			m, known = s.fields[string(key[1:len(key)-1])]
		} else if name, known = unquote(key); known {
			m, known = s.fields[name]
		}
		switch {
		case known:
			if !p.charge(costMember) {
				return false
			}
			out[m.key] = p.json(value, m.shape, depth+1)
		case s.each != nil:
			var ok bool
			if name, ok = unquote(key); !ok || !p.charge(costMember+int64(len(name))) {
				return !p.spent
			}
			out[name] = p.json(value, s.each, depth+1)
		}
		return !p.spent && !p.stopped
	})
	return out
}

// jsonWhole decodes a subtree generically when it is small enough. Counting
// the structural characters outside strings bounds its values from above
// before anything is allocated.
func (p *pruner) jsonWhole(d []byte) any {
	values, depth, deepest := 1, 0, 0
	for i := 0; i < len(d); i++ {
		switch d[i] {
		case '"':
			if i = scanString(d, i); i < 0 {
				return nil
			}
			i--
		case '{', '[':
			values++
			depth++
			deepest = max(deepest, depth)
		case '}', ']':
			depth--
		case ',', ':':
			values++
		}
		// Too large already: the rest of it need not be counted.
		if values > p.subtree {
			return nil
		}
	}
	if deepest > maxTreeDepth {
		return nil
	}
	if !p.charge(int64(values)*costWholeNode + int64(len(d))) {
		return nil
	}
	var v any
	if err := json.Unmarshal(d, &v); err != nil {
		return nil
	}
	return v
}
