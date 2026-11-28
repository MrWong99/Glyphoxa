package htmlmd

import (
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
// Where its secret blocks start. The parser drops or moves start tags it has
// no place for (anything inside <select>, for one), and another parser may
// keep them: a browser with customizable <select> does. So every start tag of
// an unrevealed secret the tokenizer reads is marked, and when the tree does
// not hold a marked one, the text from that tag on is secret to its end; see
// treeHTML.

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
	// sections, in order.
	secrets []int
	// walk is the number of elements open at each tag, summed over the tags:
	// what the parser's passes over its stack come to.
	walk int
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

// needsSurvey reports whether src could nest deeper than maxOpen or hold a
// section tag: only then the pass can find anything.
func needsSurvey(src string) bool {
	if strings.Count(src, "<") > maxOpen {
		return true
	}
	for i := 0; ; i++ {
		j := strings.IndexByte(src[i:], '<')
		if j < 0 {
			return false
		}
		i += j
		if len(src)-i > 7 && strings.EqualFold(src[i+1:i+8], "section") {
			return true
		}
	}
}

// surveyHTML reads src with the tokenizer alone.
func surveyHTML(src string) survey {
	var sv survey
	if !needsSurvey(src) {
		return sv
	}
	z := html.NewTokenizer(strings.NewReader(src))
	var open openSim
	pos := 0
	for {
		tt := z.Next()
		at := pos
		pos += len(z.Raw())
		switch tt {
		case html.ErrorToken:
			return sv
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			id := idOf(name)
			if id.atom() == atom.Section && hasAttr {
				// The first class attribute is the one a parser keeps.
				for more := true; more; {
					var key, val []byte
					if key, val, more = z.TagAttr(); string(key) == "class" {
						if secretClass("section", string(val)) {
							sv.secrets = append(sv.secrets, at)
						}
						break
					}
				}
			}
			if !sv.deep {
				sv.walk += len(open.stack)
				open.start(id)
				sv.deep = len(open.stack) > maxOpen
			}
		case html.EndTagToken:
			if !sv.deep {
				sv.walk += len(open.stack)
				name, _ := z.TagName()
				open.end(idOf(name))
			}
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

// markSecrets returns src with an attribute named name in each of the start
// tags at offs, first in the tag, its value the tag's number.
func markSecrets(src string, offs []int, name string) string {
	var b strings.Builder
	b.Grow(len(src) + len(offs)*(len(name)+16))
	last := 0
	for k, off := range offs {
		at := off + len("<section")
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

// firstUnmarked returns the number of the first of count marked start tags
// that the tree under nodes does not hold as an element, or -1 when it holds
// them all.
func firstUnmarked(nodes []*html.Node, name string, count int) int {
	found := make([]bool, count)
	for _, root := range nodes {
		n := root
		for {
			if n.Type == html.ElementNode && len(n.Attr) > 0 && n.Attr[0].Key == name {
				if k, err := strconv.Atoi(n.Attr[0].Val); err == nil && k >= 0 && k < count {
					found[k] = true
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
	for k, ok := range found {
		if !ok {
			return k
		}
	}
	return -1
}
