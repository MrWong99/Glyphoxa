package htmlmd

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"hash/maphash"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Two things about a source are settled by one pass of the tokenizer before
// the parser sees it.
//
// How deep it nests. The parser looks through its stack of open elements for
// most tags it reads, so a text costs it the number of its tags times their
// depth, and it accepts a depth of 512: two kilobytes of `<ul><li>` took as
// long as a hundred kilobytes of prose. A text nested deeper than maxOpen is
// not parsed into a tree at all; it is read off the tokenizer (fromTokens),
// which costs the same for every tag.
//
// Where its secret blocks start. A parser drops or moves start tags it has no
// place for, and another parser may keep them. So every start tag of an
// unrevealed secret the tokenizer reads is marked, and when the tree does not
// hold a marked one, the text from that tag on is secret to its end; see
// tree.
//
// Where its <select> elements start. There are two ways to read what is
// inside one. Parsers before the customizable select of 2025 (parse5, and
// every browser until then) drop all elements in it but <option> and
// <optgroup>, read a <script> in it as raw text, and take an <input> for its
// end. The parser used here keeps the elements, so an <svg> in a select is
// foreign content to it, with other rules for all that follows. After a
// select the two may stand in different places, and no reading of the one
// tells where the other ends a secret. So a secret and a select are only ever
// read together where both parsers are known to agree, which is in front of
// the first select: a secret closed there is closed for both. Everything
// else is secret from the tag on that makes it uncertain — a select that
// starts inside a secret, any select after the first once there is a secret,
// and any secret that starts behind a select; see survey.cut and inspect.
//
// What the tokenizer hides behind a select. It reads the content of some
// elements as text (<style>, <title>, <xmp>, <plaintext> and the like), and
// the older parsers ignore the start tag of all but two of them inside a
// select: to them that content is markup, a secret's start tag in it is a
// real one, and a </select> in it ends the select. No tag in such content is
// seen by this pass. So once a select has started, an element whose content
// the tokenizer read as text although it holds something another reading
// would take for a tag is where the text is cut; and so is one whose content
// spells the start of a select itself, which a parser reads as a tag where
// the element is foreign content (<svg><title>). Which elements those are is
// not listed here: it is read off the tokenizer, see hidesMarkup.

// maxOpen is how deep a source may nest and still be parsed into a tree. Text
// a person wrote in an editor nests a dozen deep at the most (a list in a list
// in a table cell in a section). At this depth a tag costs the parser some
// four times what it costs at the top.
const maxOpen = 24

// workPerLevel is what an open element adds to Result.Work for every tag read
// while it is open: the parser's look through its stack.
const workPerLevel = 4

// survey is what the pass found.
type survey struct {
	// deep: more than maxOpen elements are open at some point.
	deep bool
	// secrets are the offsets of the start tags of unrevealed secret
	// sections, in order, and selects those of <select> start tags; both end
	// at cut.
	secrets, selects []int
	// cut, where hasCut, is the offset of the first start tag from which the
	// text is secret whatever the tree says: a secret's behind a select, a
	// select's behind a secret and an earlier select, or that of an element
	// behind a select whose content the tokenizer read as text and another
	// parser reads as markup.
	cut    int
	hasCut bool
	// walk is the number of elements open at each tag, summed over the tags:
	// what the parser's passes over its stack come to.
	walk int
	// attrs is the number of attributes of its tags.
	attrs int
}

// nameSeed makes the stand-ins of tag names without an atom differ from run
// to run, so no text can be written whose distinct names share one.
var nameSeed = maphash.MakeSeed()

// tagID is a tag name as the pass compares it: its atom, or a stand-in with
// the top bit set for a name that has none.
type tagID uint64

func idOf(name []byte) tagID {
	if a := atom.Lookup(name); a != 0 {
		return tagID(a)
	}
	return tagID(maphash.Bytes(nameSeed, name) | 1<<63)
}

func (id tagID) atom() atom.Atom {
	if id>>63 != 0 {
		return 0
	}
	return atom.Atom(id)
}

// surveyHTML reads src with the tokenizer alone. A text without a tag has
// nothing to find.
func surveyHTML(src string) survey {
	var sv survey
	if !strings.Contains(src, "<") {
		return sv
	}
	z := html.NewTokenizer(strings.NewReader(src))
	var open openSim
	pos := 0
	// lastStart is the offset of the start tag the token before was, or -1.
	lastStart := -1
	for {
		tt := z.Next()
		at := pos
		pos += len(z.Raw())
		opener := lastStart
		lastStart = -1
		switch tt {
		case html.ErrorToken:
			return sv
		case html.TextToken:
			if sv.hasCut {
				continue
			}
			if raw := z.Raw(); hidesMarkup(raw) && (len(sv.selects) > 0 || indexFold(raw, "<select") >= 0) {
				// The text of an element stands right behind its start
				// tag, and it is the element that another parser may not
				// have at all.
				if opener < 0 {
					opener = at
				}
				sv.cut, sv.hasCut = opener, true
				// A source that ends in `</` has that as text behind
				// whatever tag stands before it, a marked one too; the
				// marks end at the cut.
				if n := len(sv.selects); n > 0 && sv.selects[n-1] >= opener {
					sv.selects = sv.selects[:n-1]
				}
				if n := len(sv.secrets); n > 0 && sv.secrets[n-1] >= opener {
					sv.secrets = sv.secrets[:n-1]
				}
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			lastStart = at
			name, hasAttr := z.TagName()
			id := idOf(name)
			secret := false
			if hasAttr {
				sv.attrs += countAttrs(z.Raw())
			}
			if id.atom() == atom.Section && hasAttr {
				// The first class attribute is the one a parser keeps.
				for more := true; more; {
					var key, val []byte
					if key, val, more = z.TagAttr(); string(key) == "class" {
						secret = secretClass("section", string(val))
						break
					}
				}
			}
			switch {
			case sv.hasCut:
			case secret && len(sv.selects) > 0:
				sv.cut, sv.hasCut = at, true
			case secret:
				sv.secrets = append(sv.secrets, at)
			case id.atom() != atom.Select:
			case len(sv.selects) > 0 && len(sv.secrets) > 0:
				sv.cut, sv.hasCut = at, true
			default:
				sv.selects = append(sv.selects, at)
			}
			if !sv.deep {
				sv.walk += len(open.stack)
				open.start(id)
				sv.deep = len(open.stack) > maxOpen
			}
		case html.EndTagToken:
			name, hasAttr := z.TagName()
			if hasAttr {
				sv.attrs += countAttrs(z.Raw())
			}
			if !sv.deep {
				sv.walk += len(open.stack)
				open.end(idOf(name))
			}
		}
	}
}

// hidesMarkup reports whether a text token, as written, holds what the
// tokenizer reads as the start of a tag, an end tag, a comment or a
// declaration when it reads markup: a `<` in front of a letter, `/`, `!` or
// `?`. Reading markup it ends the text there, so a text token that holds one
// is the content of an element it does not read as markup — raw text,
// escapable raw text, script data or plain text, whichever elements those
// are to it — and another parser, to which that element is none (it ignores
// its start tag inside a <select>), finds tags in it. Only the last text of
// a source can hold one otherwise, a `</` the text ends with.
func hidesMarkup(raw []byte) bool {
	for {
		i := bytes.IndexByte(raw, '<')
		if i < 0 || i+1 >= len(raw) {
			return false
		}
		if c := raw[i+1]; c == '/' || c == '!' || c == '?' || isLetter(c) {
			return true
		}
		raw = raw[i+1:]
	}
}

// countAttrs returns the number of attributes written in a tag, as the
// tokenizer splits them: names apart at white space and slashes, a value up
// to its closing quote or, unquoted, to white space. Every one costs the
// tokenizer its reading, the same one written twice too. The tag's name is
// found in raw itself: as the tokenizer returns it, it may be longer than it
// is written (a NUL in it becomes three bytes).
func countAttrs(raw []byte) int {
	space := func(b byte) bool { return b == ' ' || b == '\n' || b == '\t' || b == '\f' || b == '\r' }
	i := 0
	for i < len(raw) && !space(raw[i]) && (raw[i] != '/' || i == 1) && raw[i] != '>' {
		i++
	}
	rest := raw[i:]
	n, i := 0, 0
	for {
		for i < len(rest) && (space(rest[i]) || rest[i] == '/') {
			i++
		}
		if i >= len(rest) || rest[i] == '>' {
			return n
		}
		n++
		// The name; a `=` at its start is part of it.
		for i++; i < len(rest) && !space(rest[i]) && rest[i] != '/' && rest[i] != '=' && rest[i] != '>'; i++ {
		}
		for i < len(rest) && space(rest[i]) {
			i++
		}
		if i >= len(rest) || rest[i] != '=' {
			continue
		}
		for i++; i < len(rest) && space(rest[i]); i++ {
		}
		if i >= len(rest) {
			return n
		}
		if q := rest[i]; q == '"' || q == '\'' {
			j := bytes.IndexByte(rest[i+1:], q)
			if j < 0 {
				return n
			}
			i += j + 2
			continue
		}
		for i < len(rest) && !space(rest[i]) && rest[i] != '>' {
			i++
		}
	}
}

// openSim follows the parser's stack of open elements from the tags alone, to
// tell how deep it gets. It is built to err towards deeper: every start tag
// that can open an element pushes one, and an element is taken off only where
// the parser is sure to take it off as well — its own end tag while it is the
// innermost, a start tag that closes its kind (a paragraph at a paragraph, an
// item at an item), or the end tag of a container with nothing above it but
// elements whose end is implied. Markup that leaves formatting or containers
// unclosed therefore counts as deeper than it is, and at worst is read without
// its structure.
type openSim struct {
	stack []tagID
}

func (s *openSim) top(back int) atom.Atom {
	if n := len(s.stack); n > back {
		return s.stack[n-1-back].atom()
	}
	return 0
}

func (s *openSim) pop(n int) { s.stack = s.stack[:len(s.stack)-n] }

func isHeading(a atom.Atom) bool {
	switch a {
	case atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6:
		return true
	}
	return false
}

func isCell(a atom.Atom) bool { return a == atom.Td || a == atom.Th }

func isTerm(a atom.Atom) bool { return a == atom.Dd || a == atom.Dt }

func (s *openSim) start(id tagID) {
	a := id.atom()
	switch a {
	case atom.Area, atom.Base, atom.Basefont, atom.Bgsound, atom.Br, atom.Col, atom.Embed, atom.Frame, atom.Hr, atom.Img,
		atom.Input, atom.Keygen, atom.Link, atom.Meta, atom.Param, atom.Source, atom.Track, atom.Wbr:
		return // void: never open
	case atom.Html, atom.Head, atom.Body:
		return // never opened inside a body
	case atom.P:
		if s.top(0) == atom.P {
			s.pop(1)
		}
	case atom.Li:
		if s.top(0) == atom.Li {
			s.pop(1)
		} else if s.top(0) == atom.P && s.top(1) == atom.Li {
			s.pop(2)
		}
	case atom.Dd, atom.Dt:
		if isTerm(s.top(0)) {
			s.pop(1)
		} else if s.top(0) == atom.P && isTerm(s.top(1)) {
			s.pop(2)
		}
	case atom.Option:
		if s.top(0) == atom.Option {
			s.pop(1)
		}
	case atom.Td, atom.Th:
		if isCell(s.top(0)) {
			s.pop(1)
		}
	case atom.Tr:
		if s.top(0) == atom.Tr {
			s.pop(1)
		} else if isCell(s.top(0)) && s.top(1) == atom.Tr {
			s.pop(2)
		}
	default:
		if isHeading(a) && isHeading(s.top(0)) {
			s.pop(1)
		}
	}
	s.stack = append(s.stack, id)
}

// impliedEnd reports an element whose end tag a parser supplies when the end
// tag of a container around it comes first.
func impliedEnd(a atom.Atom) bool {
	switch a {
	case atom.P, atom.Li, atom.Dd, atom.Dt, atom.Option, atom.Optgroup, atom.Rb, atom.Rp, atom.Rt, atom.Rtc:
		return true
	}
	return false
}

// closesThrough reports whether the end tag of a takes an open element `over`
// with it when that stands between the tag and its own element.
func closesThrough(a, over atom.Atom) bool {
	if a == atom.Template {
		return true
	}
	if impliedEnd(over) {
		return true
	}
	switch a {
	case atom.Table:
		switch over {
		case atom.Tbody, atom.Thead, atom.Tfoot, atom.Tr, atom.Td, atom.Th, atom.Caption, atom.Colgroup:
			return true
		}
	case atom.Tbody, atom.Thead, atom.Tfoot:
		return over == atom.Tr || isCell(over)
	case atom.Tr:
		return isCell(over)
	}
	return false
}

// container reports an element whose end tag closes it from under elements
// with an implied end.
func container(a atom.Atom) bool {
	switch a {
	case atom.Address, atom.Applet, atom.Article, atom.Aside, atom.Blockquote, atom.Button, atom.Center, atom.Details,
		atom.Dialog, atom.Dir, atom.Div, atom.Dl, atom.Fieldset, atom.Figcaption, atom.Figure, atom.Footer, atom.Form,
		atom.Header, atom.Hgroup, atom.Listing, atom.Main, atom.Marquee, atom.Menu, atom.Nav, atom.Object, atom.Ol,
		atom.Pre, atom.Section, atom.Select, atom.Summary, atom.Ul, atom.Li, atom.Dd, atom.Dt,
		atom.Table, atom.Tbody, atom.Thead, atom.Tfoot, atom.Tr, atom.Td, atom.Th, atom.Template:
		return true
	}
	return isHeading(a)
}

func (s *openSim) end(id tagID) {
	n := len(s.stack)
	if n == 0 {
		return
	}
	a := id.atom()
	same := func(e tagID) bool { return e == id || (isHeading(a) && isHeading(e.atom())) }
	if same(s.stack[n-1]) {
		s.pop(1)
		return
	}
	if !container(a) {
		return
	}
	i := n - 1
	for i >= 0 && !same(s.stack[i]) && closesThrough(a, s.stack[i].atom()) {
		i--
	}
	if i >= 0 && same(s.stack[i]) {
		s.stack = s.stack[:i]
	}
}

// mark is a start tag the tokenizer read that the tree is checked for: that
// of an unrevealed secret, or of a <select>.
type mark struct {
	off int
	sel bool
}

// mergeMarks returns the two kinds of marks as one list in the order of the
// text.
func mergeMarks(secrets, selects []int) []mark {
	if len(secrets)+len(selects) == 0 {
		return nil
	}
	marks := make([]mark, 0, len(secrets)+len(selects))
	for len(secrets) > 0 || len(selects) > 0 {
		if len(selects) == 0 || (len(secrets) > 0 && secrets[0] < selects[0]) {
			marks, secrets = append(marks, mark{off: secrets[0]}), secrets[1:]
		} else {
			marks, selects = append(marks, mark{off: selects[0], sel: true}), selects[1:]
		}
	}
	return marks
}

// markTags returns src with an attribute named name in each of the start
// tags of marks, first in the tag, its value the tag's number.
func markTags(src string, marks []mark, name string) string {
	var b strings.Builder
	b.Grow(len(src) + len(marks)*(len(name)+16))
	last := 0
	for k, m := range marks {
		at := m.off + len("<section")
		if m.sel {
			at = m.off + len("<select")
		}
		b.WriteString(src[last:at])
		b.WriteByte(' ')
		b.WriteString(name)
		b.WriteString(`="`)
		b.WriteString(strconv.Itoa(k))
		b.WriteString(`" `)
		last = at
	}
	b.WriteString(src[last:])
	return b.String()
}

// markName returns an attribute name no source can hold on purpose: it is
// drawn afresh for every conversion.
func markName() string {
	var buf [12]byte
	_, _ = rand.Read(buf[:]) // never fails
	return "data-htmlmd-" + hex.EncodeToString(buf[:])
}

// inspect checks the tree under nodes against the marked start tags of the
// text it was parsed from, and returns the offset from which that text is
// secret as a whole, or -1 when the tree can be trusted with all of it.
// beyond says that the text goes on behind what was parsed, with a secret in
// it.
//
// The text is cut at the first marked tag that is
//   - a secret's start the tree holds no element of;
//   - a select's start behind a secret's that the tree holds no element of,
//     or holds inside an unrevealed secret: the secret is open where the two
//     kinds of parser part ways.
//
// And none of it can be trusted, which is a cut at its start, when the tree
// holds a select the tokenizer did not read as a tag, or a secret it did not
// read next to any select: such a tag has no place in the text to cut at.
// (A parser reads the raw text of the tokenizer as markup inside foreign
// content, <svg><title> for one.)
func (c *conv) inspect(nodes []*html.Node, name string, marks []mark, beyond bool) int {
	var found []*html.Node
	if len(marks) > 0 {
		found = make([]*html.Node, len(marks))
	}
	anySecret, anySelect, straySecret, straySelect := beyond, false, false, false
	for _, root := range nodes {
		n := root
		for {
			if n.Type == html.ElementNode {
				marked := false
				if name != "" && len(n.Attr) > 0 && n.Attr[0].Key == name {
					if k, err := strconv.Atoi(n.Attr[0].Val); err == nil && k >= 0 && k < len(marks) {
						found[k], marked = n, true
					}
				}
				switch {
				case n.Data == "select":
					anySelect = true
					straySelect = straySelect || !marked
				case secretClass(n.Data, attr(n, "class")):
					anySecret = true
					straySecret = straySecret || !marked
				}
			}
			if n.FirstChild != nil {
				n = n.FirstChild
				continue
			}
			for n != root && n.NextSibling == nil {
				n = n.Parent
			}
			if n == root {
				break
			}
			n = n.NextSibling
		}
	}
	secrets := 0
	for _, m := range marks {
		if m.sel {
			anySelect = true
		} else {
			anySecret = true
		}
	}
	if anySecret && (straySelect || (straySecret && anySelect)) {
		return 0
	}
	for k, m := range marks {
		switch {
		case !m.sel:
			if found[k] == nil {
				return m.off
			}
			secrets++
		case secrets == 0:
			// No secret starts in front of it: whatever the parser made
			// of this select, nothing is open that it could keep open.
		case found[k] == nil:
			return m.off
		default:
			for p := found[k].Parent; p != nil; p = p.Parent {
				if p.Type == html.ElementNode && secretClass(p.Data, attr(p, "class")) {
					return m.off
				}
			}
		}
	}
	return -1
}
