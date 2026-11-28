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
	body := `<p>@UUID[JournalEntry.` + pub + `]{p}</p>` +
		`<section class="secret"><p>@UUID[JournalEntry.` + sec + `]{s} @UUID[JournalEntry.` + both + `]{b}` +
		` <a class="content-link" data-uuid="JournalEntry.` + anchor + `">a</a>` +
		strings.Repeat("<div>", 250) + `@UUID[JournalEntry.` + deep + `]{d}` + strings.Repeat("</div>", 250) +
		`</p></section>` +
		`<p>@UUID[JournalEntry.` + both + `]{b}</p>`

	cases := map[string]Result{
		"parser":    FromHTML(body, Options{}),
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
			// tag as secret, so the trailing public link is secret there.
			want := []Link{link(pub), link(both)}
			if name == "tokenizer" {
				want = []Link{link(pub)}
			}
			if !slices.Equal(r.PublicLinks, want) {
				t.Errorf("PublicLinks = %+v, want %+v", r.PublicLinks, want)
			}
		})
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
