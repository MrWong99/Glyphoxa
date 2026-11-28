package foundry

import (
	"math/rand/v2"
	"strings"
	"testing"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// TestBareMarkup: what bareMarkup lets pass, and that it is unsure about
// everything else.
func TestBareMarkup(t *testing.T) {
	t.Parallel()
	zwsp, bom, nbsp := string(rune(0x200B)), string(rune(0xFEFF)), string(rune(0x00A0))
	for _, src := range []string{
		"", " \n\t", "&nbsp;", nbsp, zwsp, bom, "\x00", "&#8203;&#xFEFF;&shy;&nbsp", "<p></p>", "<P ></p\n>", "<br/>", "<br />",
		"<!-- anything at all -->", "<!---->", "<!-->", "<!--->", "<!-- a --!>", "<div><p><span></span></p></div>",
		"<h1></h1><h6></h6><ul><li></li></ul><ol></ol><blockquote></blockquote><section></section><article></article>",
		"<b><i><u><s><em><strong>", strings.Repeat("<p>&nbsp;</p>\n", 1000),
	} {
		if !bareMarkup(src) {
			t.Errorf("%q is not bare", src)
		}
	}
	for _, src := range []string{
		"x", "<p>x</p>", "&amp;", "&#0;", "&#65;", "&nbspx", "<", "<p", "<>", "</>", "< p>", "</ p>", "<p/ >x", "<p x>", "<p class=secret>", `<p title="x">`,
		"<a></a>", "<hr>", "<img>", "<input>", "<script></script>", "<style></style>", "<title></title>", "<textarea></textarea>",
		"<select></select>", "<svg></svg>", "<math></math>", "<template></template>", "<plaintext>", "<table></table>", "<x></x>", "<p-x>",
		"<!doctype html>", "<?xml?>", "<![CDATA[]]>", "<!- x ->", "<!-- a > b -->", "<!-- <p>x</p> -->", "<!-->x-->", "<!-- a --!>x-->",
		"<section class=\"secret\"></section>", "<blockquotes>", "<h7>", "<bloc" + string(rune(0x212A)) + "quote>", /* a Kelvin sign, which lowers to k */
		strings.Repeat(" ", maxSourceBytes+1),
	} {
		if bareMarkup(src) {
			t.Errorf("%q is bare", src)
		}
	}
}

// TestBareMarkupHoldsNoText holds bareMarkup against a real parser on
// generated sources: in whatever it calls bare, the parser finds no visible
// text, no attribute and no element but the bareTags — read as a document's
// body and as the contents of a block, a select and a table, since where the
// page is put is no rule of this package's but of whoever shows it. (Not as
// the contents of a title or a script: there a tag is text, and no page is.)
func TestBareMarkupHoldsNoText(t *testing.T) {
	t.Parallel()
	pieces := []string{
		"<", ">", "/", "!", "-", "--", "<!--", "-->", "?", "=", "\"", "'", " ", "\n", "&", ";", "#", "&nbsp;", "&#8203;", "&lt;",
		string(rune(0x200B)), string(rune(0xFEFF)), "\x00", "x", "p", "br", "div", "span", "b", "li", "section", "a", "P",
		"script", "style", "title", "textarea", "select", "option", "svg", "math", "template", "plaintext", "input", "table",
		" class=\"secret\"", " title=", "]]>", "<![CDATA[",
	}
	passing := []string{"<p>", "</p>", "<br>", "<br/>", "<div>", "</div>", "<span>", "<section>", "<!-- c -->", " ", "&nbsp;"}
	contexts := []atom.Atom{atom.Body, atom.Div, atom.Select, atom.Table}
	rounds := 300_000
	if testing.Short() {
		rounds = 30_000
	}
	r := rand.New(rand.NewPCG(5, 289))
	bare := 0
	var sb strings.Builder
	for range rounds {
		sb.Reset()
		// Mostly what passes, so that many sources get far: a source of
		// random pieces is rarely bare past its third.
		for range 1 + r.IntN(12) {
			if r.IntN(4) > 0 {
				sb.WriteString(passing[r.IntN(len(passing))])
			} else {
				sb.WriteString(pieces[r.IntN(len(pieces))])
			}
		}
		src := sb.String()
		if !bareMarkup(src) {
			continue
		}
		bare++
		for _, ctx := range contexts {
			nodes, err := html.ParseFragment(strings.NewReader(src), &html.Node{Type: html.ElementNode, DataAtom: ctx, Data: ctx.String()})
			if err != nil {
				t.Fatalf("%q: %v", src, err)
			}
			var walk func(n *html.Node)
			walk = func(n *html.Node) {
				switch n.Type {
				case html.TextNode:
					if !invisible(n.Data) {
						t.Fatalf("%q is bare, and in a %s holds the text %q", src, ctx, n.Data)
					}
				case html.ElementNode:
					if !bareTags[n.Data] || len(n.Attr) > 0 {
						t.Fatalf("%q is bare, and in a %s holds <%s> with %d attributes", src, ctx, n.Data, len(n.Attr))
					}
				}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c)
				}
			}
			for _, n := range nodes {
				walk(n)
			}
		}
	}
	if bare < rounds/20 {
		t.Fatalf("%d of %d sources were bare; the test looked at too few", bare, rounds)
	}
	t.Logf("%d of %d sources were bare", bare, rounds)
}
