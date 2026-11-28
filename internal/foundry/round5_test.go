package foundry_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// Characters that do not show, written out so that no editor loses them.
var (
	zwsp = string(rune(0x200B)) // zero-width space
	bom  = string(rune(0xFEFF)) // byte order mark
	nbsp = string(rune(0x00A0)) // no-break space
)

// TestMarkdownPageWithBlankHTML: a Markdown page whose stored HTML is there
// but holds no text is read from its Markdown. Read from the HTML alone, as
// every page with HTML is, it came to nothing, and the Markdown was dropped
// whole without a word, GM notes included.
//
// Who it is read for depends on the visibility. Foundry shows a page's stored
// HTML, so of such a page the players saw nothing: with Foundry's visibility
// kept, the whole Markdown is GM-only text, like a hidden page's — not just
// its secret block — and no link in it makes an Edge. (It was the body once:
// text Foundry's own view showed nobody, published.) With the open option the
// rule of that option holds: the secret block stays the GM's, the rest is
// known. Either way the Markdown is read by this package's own rules, and the
// reading costs one conversion more than the page would have.
func TestMarkdownPageWithBlankHTML(t *testing.T) {
	t.Parallel()
	const (
		target, hidden = "tttttttttttttttt", "hhhhhhhhhhhhhhhh"
		markdown       = "Intro *here*, by @UUID[JournalEntry." + target + "]{the cellar}.\n\n" +
			"<section class=\"secret\">\nGM here. @UUID[JournalEntry." + target + "]{the hideout}\n</section>\n"
		second = "<p>Second page.</p>"
	)
	for name, html := range map[string]string{
		"an entity":                        "&nbsp;",
		"a no-break space":                 nbsp,
		"a no-break space in white space":  " \n" + nbsp + "\t",
		"a no-break space in tags":         "<p>" + nbsp + "</p>",
		"a comment":                        "<!-- rendered by a module -->",
		"an empty paragraph":               "<p></p>",
		"a paragraph of a break":           "<p><br></p>",
		"empty elements":                   "<div>\n <p> </p><br/>\n</DIV >",
		"a zero-width space":               zwsp,
		"a zero-width space, as an entity": "<p>&#8203;</p>",
		"a byte order mark":                bom,
		"a NUL":                            "\x00",
		"a NUL in a paragraph":             "<p>\x00</p>",
		"a soft hyphen":                    "<p>&shy;</p>",
		"all of them":                      bom + "<!-- a --><p>&nbsp;" + zwsp + "</p>\x00<br>",
	} {
		for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
			strict := vis == foundry.VisibilityFoundry
			world := func(pageOwnership fvtt.Ownership, md, other string) *fvtt.World {
				return &fvtt.World{Journals: []fvtt.Journal{
					{ID: "j", Name: "J", Ownership: observer, Pages: []fvtt.Page{
						{ID: "p", Name: "P", Type: "text", Markdown: md, HTML: html, Ownership: pageOwnership},
						{ID: "q", Name: "Q", Type: "text", HTML: other},
					}},
					textJournal(target, "Hideout", "<p>A cellar.</p>"),
					{ID: hidden, Name: "The Hidden Hand", Ownership: nobody, Pages: []fvtt.Page{{ID: "p", Name: "P", Type: "text", HTML: "<p>Theirs.</p>"}}},
				}}
			}
			convert := func(w *fvtt.World) (body, notes string, edges []string, conversions int) {
				t.Helper()
				b, notices, work, err := foundry.ConvertBudgeted(w, foundry.Options{Visibility: vis}, foundry.MaxTextBytes, foundry.MaxWork)
				if err != nil {
					t.Fatalf("%s (%s): %v", name, vis, err)
				}
				checkBundle(t, b, notices)
				n := findNode(t, b, "j:j")
				if n.GMPrivate {
					t.Fatalf("%s (%s): the entry is private; the test would prove nothing", name, vis)
				}
				var sb strings.Builder
				for _, a := range n.Aspects {
					if !a.GMPrivate {
						t.Errorf("%s (%s): aspect %q is not private", name, vis, a.Key)
					}
					sb.WriteString(a.Value + "\n")
				}
				return n.Body, sb.String(), edgeSet(b), work.Conversions
			}

			// The page's Markdown is read: the HTML and then the Markdown of
			// the one page, and the three other pages once each. Its secret
			// is in the GM notes, and the link only the secret holds makes
			// no Edge, in either mode.
			body, notes, edges, conversions := convert(world(fvtt.Ownership{}, markdown, second))
			if strings.Contains(body, "GM here") || strings.Contains(body, "hideout") || strings.Contains(body, "section") {
				t.Errorf("%s (%s): secret in the body: %q", name, vis, body)
			}
			if !strings.Contains(notes, "GM here. the hideout") {
				t.Errorf("%s (%s): the secret is not in the GM notes: %q", name, vis, notes)
			}
			if conversions != 5 {
				t.Errorf("%s (%s): %d conversions, want 5: one more than the pages", name, vis, conversions)
			}
			if strict {
				// Players saw a blank page: all of it is the GM's, under
				// the page's name, and what it links is linked by nobody.
				if body != "Second page." {
					t.Errorf("%s (%s): body = %q; the Markdown of a page that showed nothing is in it", name, vis, body)
				}
				if !strings.Contains(notes, "Intro *here*, by the cellar.") || !strings.Contains(notes, "## P") {
					t.Errorf("%s (%s): the Markdown is not in the GM notes: %q", name, vis, notes)
				}
				if len(edges) != 0 {
					t.Errorf("%s (%s): edges %v from links in GM-only text", name, vis, edges)
				}
			} else {
				if !strings.Contains(body, "Intro *here*, by the cellar.") || !strings.Contains(body, "Second page.") {
					t.Errorf("%s (%s): the Markdown is not in the body: %q", name, vis, body)
				}
				if strings.Contains(notes, "Intro") {
					t.Errorf("%s (%s): the public text is in the GM notes as well: %q", name, vis, notes)
				}
				if want := []string{"j:" + target + ">j:j"}; !slices.Equal(edges, want) {
					t.Errorf("%s (%s): edges %v, want %v: the link outside the secret", name, vis, edges, want)
				}
			}

			// A page players may not read goes to the GM notes whole, and
			// its links count for nothing.
			body, notes, edges, _ = convert(world(nobody, markdown, second))
			if strict {
				if strings.Contains(body, "Intro") || !strings.Contains(notes, "Intro *here*") || !strings.Contains(notes, "GM here") || len(edges) != 0 {
					t.Errorf("%s (%s): hidden page: body %q, notes %q, edges %v", name, vis, body, notes, edges)
				}
			} else if !strings.Contains(body, "Intro *here*") || strings.Contains(body, "GM here") || !strings.Contains(notes, "GM here") {
				t.Errorf("%s (%s): hidden page, open: body %q, notes %q", name, vis, body, notes)
			}

			// Markdown that names what players may not know. As GM-only text
			// it shows the name and the body is not touched by it; open,
			// nothing is unknown to anybody. No second conversion either way.
			body, notes, _, conversions = convert(world(fvtt.Ownership{}, "Sent by @UUID[JournalEntry."+hidden+"] at dawn.\n\n"+markdown, second))
			if strict {
				if body != "Second page." || !strings.Contains(notes, "Sent by The Hidden Hand at dawn.") {
					t.Errorf("%s (%s): body = %q, notes = %q", name, vis, body, notes)
				}
			} else if !strings.Contains(body, "Sent by The Hidden Hand at dawn.") || strings.Contains(body, "GM here") {
				t.Errorf("%s (%s): body = %q", name, vis, body)
			}
			if conversions != 5 {
				t.Errorf("%s (%s): %d conversions, want 5", name, vis, conversions)
			}

			// A body that is converted a second time, because the other page
			// names what players may not know: that time the page is read
			// from its Markdown at once when the Markdown is in the body
			// (open, where nothing is redone), and not at all when it is the
			// GM's. Five conversions in the survey, and one for the body.
			body, notes, _, conversions = convert(world(fvtt.Ownership{}, markdown, "<p>Second page, for @UUID[JournalEntry."+hidden+"].</p>"))
			if strings.Contains(body, "Hidden Hand") == strict || strings.Contains(body, "Intro") == strict || strings.Contains(body, "GM here") || !strings.Contains(body, "Second page, for") {
				t.Errorf("%s (%s): redone body = %q", name, vis, body)
			}
			if strings.Contains(notes, "Intro *here*") != strict || !strings.Contains(notes, "GM here") {
				t.Errorf("%s (%s): redone, notes = %q", name, vis, notes)
			}
			if want := map[bool]int{true: 6, false: 5}[strict]; conversions != want {
				t.Errorf("%s (%s): %d conversions with the body done twice, want %d", name, vis, conversions, want)
			}

			// The same page in a journal that is the GM's as a whole: the
			// entry's body, links and all, as any page of it.
			w := world(fvtt.Ownership{}, markdown, second)
			w.Journals[0].Ownership = nobody
			b, _ := mustConvert(t, w, foundry.Options{Visibility: vis})
			if n := findNode(t, b, "j:j"); n.GMPrivate != strict || !strings.Contains(n.Body, "Intro *here*, by the cellar.") || strings.Contains(n.Body, "GM here") {
				t.Errorf("%s (%s): private journal: private = %v, body = %q", name, vis, n.GMPrivate, n.Body)
			}
		}
	}
}

// TestMarkdownPageWithoutHTML: a Markdown page whose stored HTML is not there
// — absent, empty, or the white space of a file — never had its Markdown
// rendered, and the Markdown is the page: its text is the body in either
// mode, its secret block the GM's, and it is converted once.
func TestMarkdownPageWithoutHTML(t *testing.T) {
	t.Parallel()
	const markdown = "Intro *here*.\n\n<section class=\"secret\">\nGM here.\n</section>\n"
	for name, html := range map[string]string{
		"absent": "", "a space": " ", "white space": " \t\r\n\f\n",
	} {
		for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
			w := &fvtt.World{Journals: []fvtt.Journal{{ID: "j", Name: "J", Ownership: observer, Pages: []fvtt.Page{
				{ID: "p", Name: "P", Type: "text", Markdown: markdown, HTML: html},
			}}}}
			b, notices, work, err := foundry.ConvertBudgeted(w, foundry.Options{Visibility: vis}, foundry.MaxTextBytes, foundry.MaxWork)
			if err != nil {
				t.Fatalf("%s (%s): %v", name, vis, err)
			}
			checkBundle(t, b, notices)
			n := findNode(t, b, "j:j")
			if n.GMPrivate || n.Body != "Intro *here*." {
				t.Errorf("%s (%s): private = %v, body = %q", name, vis, n.GMPrivate, n.Body)
			}
			if len(n.Aspects) != 1 || !n.Aspects[0].GMPrivate || !strings.Contains(n.Aspects[0].Value, "GM here.") {
				t.Errorf("%s (%s): aspects = %+v", name, vis, n.Aspects)
			}
			if work.Conversions != 1 {
				t.Errorf("%s (%s): %d conversions for one page", name, vis, work.Conversions)
			}
		}
	}
}

// TestMarkdownStaysUnreadBesideHTMLWithText: the Markdown of a page is read
// in place of its HTML only when the HTML holds no text at all. HTML that
// comes out of the converter empty can hold plenty: a secret block of
// something the converter has no place for, text a browser shows and the
// converter does not, a block past the length one conversion reads. What
// Foundry did with such a page is not known here, so its Markdown, which may
// say in the open what the HTML keeps back, stays unread — as it does beside
// any HTML with text in it.
func TestMarkdownStaysUnreadBesideHTMLWithText(t *testing.T) {
	t.Parallel()
	const markdown = "MDONLY The baron is the killer."
	secret := func(inner string) string { return `<section class="secret">` + inner + `</section>` }
	far := strings.Repeat(" ", foundry.MaxSourceBytes+1)
	for name, html := range map[string]string{
		"text":                           "<p>x</p>",
		"bare text":                      "x",
		"a secret":                       secret("<p>The baron is the killer.</p>"),
		"an empty secret":                `<section class="secret"></section>`,
		"a secret of an input":           secret(`<input value="The baron is the killer.">`),
		"a secret of a title":            secret(`<p title="The baron is the killer."></p>`),
		"a secret of a select":           secret("<select><option>The baron</option></select>"),
		"a secret of a script":           secret("<script>The baron</script>"),
		"a secret behind a select":       `<select><svg><script></select>` + secret("<p>The baron is the killer.</p>"),
		"a secret past the length":       far + secret("The baron is the killer."),
		"a secret past a long comment":   "<!--" + far + "-->" + secret("The baron is the killer."),
		"an attribute":                   `<p title="The baron"></p>`,
		"a class":                        `<p class="x"></p>`,
		"a script":                       "<script>The baron</script>",
		"a style":                        "<style>The baron</style>",
		"a title":                        "<title>The baron</title>",
		"a textarea":                     "<textarea>The baron</textarea>",
		"a template":                     "<template><p>The baron</p></template>",
		"a select":                       "<select><option>The baron</option></select>",
		"an optgroup":                    "<optgroup label='The baron'></optgroup>",
		"svg text":                       "<svg><text>The baron</text></svg>",
		"math text":                      "<math><mtext>The baron</mtext></math>",
		"a noscript":                     "<noscript>The baron</noscript>",
		"an iframe":                      "<iframe>The baron</iframe>",
		"an object":                      "<object>The baron</object>",
		"a video":                        "<video>The baron</video>",
		"a canvas":                       "<canvas>The baron</canvas>",
		"an area":                        "<map><area alt='The baron'></map>",
		"a noembed":                      "<noembed>The baron</noembed>",
		"plaintext":                      "<plaintext>The baron",
		"an xmp":                         "<xmp>The baron</xmp>",
		"a picture":                      `<img src="map.png">`,
		"a rule":                         "<hr>",
		"an empty link":                  `<p><a href="x"></a></p>`,
		"a comment that is over at once": "<!-->The baron-->",
		"a comment ended with a bang":    "<!-- a --!>The baron-->",
		"a comment that holds a tag":     "<!-- <p>old</p> -->",
		"a tag that is not one":          "< p>",
		"an end tag that is not one":     "</ p>",
		"an open tag":                    "<p",
		"a processing instruction":       "<?xml The baron?>",
		"character data":                 "<![CDATA[The baron]]>",
		"a doctype":                      "<!DOCTYPE html>",
		"an entity that shows":           "&amp;",
		"a replacement character":        "&#0;",
		// Bare, but more of it than one conversion takes: a reading that
		// was cut short is not a blank one.
		"more empty paragraphs than are read": strings.Repeat("<p></p>", 70_000),
		"an unknown element":                  "<x-secret></x-secret>",
	} {
		for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
			w := &fvtt.World{Journals: []fvtt.Journal{{ID: "j", Name: "J", Ownership: observer, Pages: []fvtt.Page{
				{ID: "p", Name: "P", Type: "text", Markdown: markdown, HTML: html},
				{ID: "q", Name: "Q", Type: "text", HTML: "<p>Second page.</p>"},
			}}}}
			b, notices, work, err := foundry.ConvertBudgeted(w, foundry.Options{Visibility: vis}, foundry.MaxTextBytes, foundry.MaxWork)
			if err != nil {
				t.Fatalf("%s (%s): %v", name, vis, err)
			}
			checkBundle(t, b, notices)
			// Nowhere: not in the body, and not in the GM notes either, for
			// the page was read once and that was the HTML.
			if encoded, err := json.Marshal(b); err != nil || strings.Contains(string(encoded), "MDONLY") {
				t.Errorf("%s (%s): the Markdown was read (err %v): body %q", name, vis, err, findNode(t, b, "j:j").Body)
			}
			if work.Conversions != 2 {
				t.Errorf("%s (%s): %d conversions for two pages", name, vis, work.Conversions)
			}
		}
	}
}

// TestFractionalOwnershipIsPrivate: a level Foundry never writes — a
// fraction, a number out of range — says nothing, and what says nothing is
// the GM's. The reader used to round: 1.5 was OBSERVER, and a page marked so
// was the players' to read.
func TestFractionalOwnershipIsPrivate(t *testing.T) {
	t.Parallel()
	upload := func(journalLevel, pageLevel any) []fvtt.File {
		pg := page("p", "Vault", "<p>The vault code is 4711.</p>")
		if pageLevel != nil {
			pg["ownership"] = obj{"default": pageLevel}
		}
		j := journal("j000000000000000", "J", fvtt.OwnershipObserver, page("o", "Open", "<p>Welcome.</p>"), pg)
		j["ownership"] = obj{"default": journalLevel}
		return []fvtt.File{{Name: "j.json", Data: marshal(t, j)}}
	}
	for name, tc := range map[string]struct {
		journal, page any
		// journalPrivate and pageHidden are what Foundry mode makes of it.
		journalPrivate, pageHidden bool
	}{
		"a page at 1.5":        {2, 1.5, false, true},
		"a page at 2.5":        {2, 2.5, false, true},
		"a page at 99":         {2, 99, false, true},
		"a page at -0.5":       {2, -0.5, false, true},
		"a page at 2":          {2, 2, false, false},
		"a page that inherits": {2, -1, false, false},
		"a page without":       {2, nil, false, false},
		"a journal at 1.5":     {1.5, nil, true, false},
		"a journal at 2.5":     {2.5, nil, true, false},
		"a journal at 99":      {99, nil, true, false},
	} {
		w, err := fvtt.Read(upload(tc.journal, tc.page))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
			b, _ := mustConvert(t, w, foundry.Options{Visibility: vis})
			n := findNode(t, b, "j:j000000000000000")
			strict := vis == foundry.VisibilityFoundry
			if n.GMPrivate != (strict && tc.journalPrivate) {
				t.Errorf("%s (%s): gm_private = %v", name, vis, n.GMPrivate)
			}
			if inBody := strings.Contains(n.Body, "4711"); inBody == (strict && tc.pageHidden) {
				t.Errorf("%s (%s): the page's text in the body: %v; body %q", name, vis, inBody, n.Body)
			}
			var notes []string
			for _, a := range n.Aspects {
				if !a.GMPrivate {
					t.Errorf("%s (%s): aspect %q is not private", name, vis, a.Key)
				}
				notes = append(notes, a.Value)
			}
			if inNotes := strings.Contains(strings.Join(notes, "\n"), "4711"); inNotes != (strict && tc.pageHidden) {
				t.Errorf("%s (%s): the page's text in the GM notes: %v; notes %q", name, vis, inNotes, notes)
			}
		}
	}
}

// TestSecretBehindRawTextInSelect: an element whose contents are text, not
// markup, opened inside a select, hid a secret block's start tag from the
// converter — to one generation of browsers the select ends the element, and
// the block is a secret that holds the rest of the page. Through the whole
// import: the rest is no body text, and its link no Edge.
func TestSecretBehindRawTextInSelect(t *testing.T) {
	t.Parallel()
	const source, target = "ssssssssssssssss", "tttttttttttttttt"
	for _, el := range []string{"style", "title", "xmp", "iframe", "noembed", "noframes", "noscript", "textarea", "script"} {
		for _, vis := range []string{"foundry", "open"} {
			html := `<p>Public intro.</p><select><` + el + `></select><section class="secret"><p>GM only.</p></` + el + `></select>` +
				`<p>The baron is the killer. @UUID[JournalEntry.` + target + `]{the hideout}</p>`
			docs := []obj{
				journal(source, "Source", fvtt.OwnershipObserver, page("p", "P", html)),
				journal(target, "Target", fvtt.OwnershipObserver, page("p", "P", "<p>A cellar.</p>")),
			}
			b, notices, err := foundry.ConvertUpload(context.Background(),
				[]bundle.Upload{{Filename: "journals.json", Data: marshal(t, docs)}}, map[string]string{"visibility": vis})
			if err != nil {
				t.Fatalf("%s (%s): %v", el, vis, err)
			}
			checkBundle(t, b, notices)
			n := findNode(t, b, "j:"+source)
			if n.GMPrivate || n.Body != "Public intro." {
				t.Errorf("%s (%s): private = %v, body = %q", el, vis, n.GMPrivate, n.Body)
			}
			for _, a := range n.Aspects {
				if !a.GMPrivate {
					t.Errorf("%s (%s): aspect %q is not private", el, vis, a.Key)
				}
			}
			if edges := edgeSet(b); len(edges) != 0 {
				t.Errorf("%s (%s): edges %v from a link that is secret", el, vis, edges)
			}
		}
	}
}
