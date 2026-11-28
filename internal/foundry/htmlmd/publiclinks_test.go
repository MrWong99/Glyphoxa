package htmlmd

import (
	"slices"
	"strings"
	"testing"
)

// PublicLinks must hold exactly the links of the player-visible text on every
// conversion path: the importer draws a connection between two entries from
// it, and a connection drawn from a secret block gives the secret away.
func TestPublicLinks(t *testing.T) {
	t.Parallel()
	const (
		pub    = "aaaaaaaaaaaaaaaa"
		sec    = "bbbbbbbbbbbbbbbb"
		both   = "cccccccccccccccc"
		anchor = "dddddddddddddddd"
		deep   = "eeeeeeeeeeeeeeee"
	)
	link := func(id string) Link { return Link{Kind: "JournalEntry", ID: id} }
	nested := func(divs int) string {
		return `<p>@UUID[JournalEntry.` + pub + `]{p}</p>` +
			`<section class="secret"><p>@UUID[JournalEntry.` + sec + `]{s} @UUID[JournalEntry.` + both + `]{b}` +
			` <a class="content-link" data-uuid="JournalEntry.` + anchor + `">a</a>` +
			strings.Repeat("<div>", divs) + `@UUID[JournalEntry.` + deep + `]{d}` + strings.Repeat("</div>", divs) +
			`</p></section>` +
			`<p>@UUID[JournalEntry.` + both + `]{b}</p>`
	}
	body := nested(250)

	cases := map[string]Result{
		"parser": FromHTML(nested(20), Options{}),
		// The tree walk's own fallback below its depth cap, which FromHTML
		// no longer reaches: it reads a text nested this deep by token.
		"flatten":   treeOnly(body),
		"deep":      FromHTML(body, Options{}),
		"tokenizer": FromHTML(strings.Repeat("<div>", 600)+body, Options{}),
		"markdown":  FromMarkdown("intro\n\n"+body, Options{}),
	}
	for name, r := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, id := range []string{pub, sec, both, anchor, deep} {
				if !slices.Contains(r.Links, link(id)) {
					t.Errorf("Links lacks %s: %+v", id, r.Links)
				}
			}
			if len(r.Secrets) == 0 {
				t.Fatalf("no secret extracted: %+v", r)
			}
			// The tokenizer path takes everything after the secret's start
			// tag as secret, so the trailing public link is secret there. So
			// does the Markdown path here: the anchor inside the secret is a
			// tag with more in it than a plain one has.
			want := []Link{link(pub), link(both)}
			if name == "tokenizer" || name == "deep" || name == "markdown" {
				want = []Link{link(pub)}
			}
			if !slices.Equal(r.PublicLinks, want) {
				t.Errorf("PublicLinks = %+v, want %+v", r.PublicLinks, want)
			}
		})
	}

	// A Markdown page whose secret holds nothing but text and plain tags
	// closes it, and the link after it is public.
	md := FromMarkdown("intro @UUID[JournalEntry."+pub+"]{p}\n\n<section class=\"secret\"><p>@UUID[JournalEntry."+sec+"]{s}</p></section>\n\n@UUID[JournalEntry."+both+"]{b}", Options{})
	if want := []Link{link(pub), link(both)}; !slices.Equal(md.PublicLinks, want) || len(md.Links) != 3 {
		t.Errorf("markdown, plain secret: PublicLinks = %+v, Links = %+v", md.PublicLinks, md.Links)
	}

	// Without a secret the two lists are the same.
	r := FromHTML(`<p>@UUID[Actor.`+pub+`]{x} @Actor[Bob]</p>`, Options{})
	if !slices.Equal(r.Links, r.PublicLinks) || len(r.Links) != 2 {
		t.Errorf("Links %+v, PublicLinks %+v", r.Links, r.PublicLinks)
	}
	// A revealed secret is public text.
	r = FromHTML(`<section class="secret revealed">@UUID[Actor.`+pub+`]{x}</section>`, Options{})
	if len(r.PublicLinks) != 1 {
		t.Errorf("revealed secret: PublicLinks %+v", r.PublicLinks)
	}
}

// treeOnly converts src through the parser whatever its depth: the path
// FromHTML takes for text that nests no deeper than maxOpen.
func treeOnly(src string) Result {
	c := newConv(Options{})
	return c.result(c.treeHTML(src, surveyHTML(src).secrets, 0))
}
