package htmlmd

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// zz stands in every case below where a browser showing the page to a player
// would not show it: inside an unrevealed secret block.
const zz = "ZZMARK"

// leakShapes are inputs that once put secret text into the player-visible
// Markdown, or would with a plausible slip in the scanner. In each, a browser
// (after Foundry's Markdown converter, for a Markdown page) still has zz
// inside an unrevealed secret. Most were found by comparing against a
// spec-compliant HTML parser over random tag soup; see TestSecretDifferential.
var leakShapes = []struct{ name, in string }{
	// A </section> an HTML parser ignores: the section is not "in scope" across
	// these elements.
	{"marquee", `<section class="secret">GM<marquee></section>` + zz + `</marquee></section>pub`},
	{"applet", `<section class="secret">GM<applet></section>` + zz + `</applet></section>pub`},
	{"object", `<section class="secret">GM<object></section>` + zz + `</object></section>pub`},
	{"table cell", `<section class="secret"><table><tr><td></section>` + zz + `</td></tr></table></section>pub`},
	{"caption", `<section class="secret"><table><caption></section>` + zz + `</caption></table></section>pub`},
	{"template", `<section class="secret">GM<template></section>` + zz + `</template></section>pub`},
	{"svg desc", `<section class="secret">GM<svg><desc></section>` + zz},
	{"math", `<section class="secret">GM<math><mi></section>` + zz},
	{"select", `<section class="secret">GM<select></section>` + zz},
	{"nested section behind a marquee", `<section class="secret"><section><marquee></section></section>` + zz},
	// An entity-encoded class in text this tokenizer reads raw and a browser
	// reads as markup.
	{"entity class in svg title", `pub <svg><title><section class="&#115;ecret">GM</title></svg>` + zz},
	{"entity class, hex", `pub <svg><title><section class="&#x73;ecret">GM</title></svg>` + zz},
	{"entity class, no semicolon", `pub <svg><title><section class="&#115ecret">GM</title></svg>` + zz},
	{"entity class in svg desc", `<svg><desc><section class="s&#101;cret">GM</desc></svg>` + zz},
	{"entity class in svg foreignObject", `<svg><foreignObject><section class=&#115;ecret>GM</foreignObject></svg>` + zz},
	{"entity class in math text", `<math><mi><section class="secre&#116;">GM</mi></math>` + zz},
	{"entity class in svg title in a table", `<table><tr><td><svg><title><section class="&#115;ecret">GM</title></svg>` + zz + `</td></tr></table>`},
	{"plain class in svg title", `<svg><title><section class="secret">GM</title></svg>` + zz},
	{"quoted bracket before the class", `<svg><title><section data-x="<" class="secret">GM</title></svg>` + zz},
	// "revealed" has to be the exact class a browser matches.
	{"revealed in another case", `<section class="secret Revealed">` + zz + `</section>`},
	{"revealed behind a no-break space", "<section class=\"secret x\u00a0revealed\">" + zz + `</section>`},
	{"revealed behind a vertical tab", "<section class=\"secret x\vrevealed\">" + zz + `</section>`},
	{"second class attribute is ignored", `<section class="secret" class="revealed">` + zz + `</section>`},
}

// markdownLeakShapes only make sense for a Markdown page: Foundry's Markdown
// converter (showdown) rewrites the page before a browser parses it, and what
// it turns into code, an attribute or nothing is no longer the tag it was.
var markdownLeakShapes = []struct{ name, in string }{
	{"fenced code", "<section class=\"secret\">\nGM one\n\n```\n</section>\n```\n\n" + zz + " still secret\n</section>\n\nPublic."},
	{"tilde fence", "<section class=\"secret\">\nGM one\n\n~~~\n</section>\n~~~\n\n" + zz + " still secret\n</section>\n\nPublic."},
	{"pre code", "<section class=\"secret\">\nGM\n<pre><code>\n</section>\n</code></pre>\n" + zz + "\n</section>"},
	{"code span", "Intro <section class=\"secret\">GM `</section>` " + zz + "</section> public"},
	{"double backtick span", "Intro <section class=\"secret\">GM ``</section>`` " + zz + "</section> public"},
	{"code element", "Intro <section class=\"secret\">GM <code></section></code> " + zz + "</section> public"},
	{"indented code", "Intro <section class=\"secret\">GM\n\n    </section>\n\n" + zz + "</section> public"},
	{"tab-indented code", "Intro <section class=\"secret\">GM\n\n\t</section>\n\n" + zz + "</section> public"},
	{"indented code in a quote", "> Intro <section class=\"secret\">GM\n>\n>     </section>\n>\n> " + zz + "</section> public"},
	{"link title", "Intro <section class=\"secret\">GM [a](http://x \"</section>\") " + zz + "</section> public"},
	{"link title over lines", "Intro <section class=\"secret\">GM [a](http://x \"t\n</section>\nu\") " + zz + "</section> public"},
	{"link target", "Intro <section class=\"secret\">GM [a](</section>) " + zz + "</section> public"},
	{"image alt", "Intro <section class=\"secret\">GM ![</section>](http://x) " + zz + "</section> public"},
	{"link opened before the secret", "[a <section class=\"secret\">GM](http://x \"</section>\") " + zz + "</section> public"},
	{"reference definition", "Intro <section class=\"secret\">GM\n[x]: http://y \"</section>\"\n" + zz + "</section> public"},
	{"reference definition title on the next line", "Intro <section class=\"secret\">GM\n[x]: http://y\n\"</section>\"\n" + zz + "</section> public"},
	{"reference definition id", "Intro <section class=\"secret\">GM\n[a]{b} </section>]: http://y\n" + zz + "</section> public"},
	{"bare carriage return before indented code", "Intro <section class=\"secret\">GM\r\r    </section>\r\r" + zz + "</section> public"},
	{"start tag inside an attribute a link breaks open", "<b title=\"[x](http://y) <section class='secret'>GM\">" + zz},
	{"class attribute a definition uncovers", "<section\n[x]: class=\"x\"\nclass=\"secret\">" + zz},
	{"revealed a link breaks off", "<section class=\"secret [x](y)\nrevealed\">" + zz},
	{"revealed a heading breaks off", "a <section class=\"secret\nrevealed\"\n---\n>" + zz},
	{"escaped equals sign", "<section data-x=\">\" class\\=\"secret\">" + zz},
	{"secret in a comment a link title ends early", "<!-- [a](http://x \"-->\") <section class=\"secret\"> -->" + zz},
	{"nested close in code", "<section class=\"secret\"><section>a `</section>` b</section>" + zz + "</section>pub"},
	{"unknown element", "<section class=\"secret\">GM<foo-bar></section>" + zz},
	{"comment between", "<section class=\"secret\">GM<!-- x --></section>" + zz + "<!-- </section> -->"},
	{"close tag with attributes", "<section class=\"secret\">GM</section [a](b \"c\")>" + zz},
	{"end tag broken over lines", "Intro <section class=\"secret\">GM</section\n>" + zz},
	{"image label over a bracket", "Intro <section class=\"secret\">GM ![a]b </section>](http://x) " + zz + "</section> public"},
	{"reference id", "Intro <section class=\"secret\">GM [a][</section>] " + zz + "</section> public\n\n[</section>]: http://x"},
	{"reference id on the next line", "Intro <section class=\"secret\">GM [a]\n [</section>] " + zz + "</section> public"},
	{"definition title in parentheses", "Intro <section class=\"secret\">GM\n[x]: http://y (</section>)\n" + zz + "</section> public"},
	{"definition target on the next line", "Intro <section class=\"secret\">GM\n[x]:\n</section>\n" + zz + "</section> public"},
	{"definition in a quote", "> Intro <section class=\"secret\">GM\n> [a]{b} </section>]: http://y\n> " + zz + "</section> public"},
	{"link target in angle brackets", "Intro <section class=\"secret\">GM [a]( <x y </section>> \"t\") " + zz + "</section> public"},
	// Second recheck: what a table cell, an autolink and a definition line do
	// to the tags around them.
	{"end tag in a table cell", "Intro <section class=\"secret\">GM\n\n| a | b |\n|---|---|\n| </section> | x |\n\n" + zz + "</section> pub"},
	{"table without outer pipes", "Intro <section class=\"secret\">GM\n\na | b\n--|--\n</section> | x\n\n" + zz + "</section> pub"},
	{"autolink inside an attribute", "Intro <section class=\"secret\">GM <b title=\"<http://x> <section>\">q</b> </section> " + zz + " </section> pub"},
	{"www autolink inside an attribute", "Intro <section class=\"secret\">GM <b title=\"<www.x.y> <section>\">q</b> </section> " + zz + " </section> pub"},
	{"autolink inside an image's alt", "Intro <section class=\"secret\">GM <img alt=\"<http://x> <section>\"> </section> " + zz + " </section> pub"},
	{"link inside an attribute, then a blank line", "Intro <section class=\"secret\">GM <b title=\"[x](http://y) <section>\">q</b>\n\n</section> " + zz + " </section> pub"},
	{"link before a blank line", "Intro <section class=\"secret\">GM [x](http://y \"<section>\")\n\n</section> " + zz + " </section> pub"},
	{"definition line swallowing a tag end", "Intro <section class=\"secret\">GM <b title=\"abc\n[x]: http://y \">\"\n\n</section> " + zz + "\" ></b> </section> pub"},
	{"autolink in the secret's own start tag", "Intro <section class=\"secret\" title=\"<http://x> <section>\">GM</section> " + zz + " </section> pub"},
	{"secret started inside a link", "[a](http://x \"t <section class=\"secret\">GM\n\n</section>\") " + zz + "</section> pub"},
	{"link text over a bracket pair", "Intro <section class=\"secret\">GM [a [b] c](</section>) " + zz + "</section> public"},
}

func deepPrefix(n int) string { return strings.Repeat("<div>", n) }

// TestSecretNeverLeaks runs the regression shapes through every path a text
// can take: the parser, the tokenizer for text nested deeper than maxOpen,
// the flattening below the tree walk's own depth cap, the tokenizer fallback
// for input the parser refuses, and the Markdown path.
func TestSecretNeverLeaks(t *testing.T) {
	t.Parallel()
	for _, tc := range leakShapes {
		for name, got := range map[string]Result{
			"FromHTML":             FromHTML(tc.in, Options{}),
			"FromHTML, deep":       FromHTML("pub"+deepPrefix(maxOpen+1)+tc.in, Options{}),
			"FromHTML, at depth":   FromHTML("pub"+deepPrefix(maxOpen-4)+tc.in, Options{}),
			"tree walk, flattened": treeOnly("pub" + deepPrefix(205) + tc.in),
			"FromHTML, tokens":     FromHTML("pub"+deepPrefix(600)+tc.in, Options{}),
			"FromMarkdown":         FromMarkdown(tc.in, Options{}),
			"FromMarkdown, deep":   FromMarkdown("pub"+deepPrefix(600)+tc.in, Options{}),
		} {
			if strings.Contains(got.Markdown, zz) {
				t.Errorf("%s: %s put secret text into Markdown\n in:  %q\n out: %q", tc.name, name, tc.in, got.Markdown)
			}
		}
	}
	for _, tc := range markdownLeakShapes {
		if got := FromMarkdown(tc.in, Options{}); strings.Contains(got.Markdown, zz) {
			t.Errorf("%s: FromMarkdown put secret text into Markdown\n in:  %q\n out: %q", tc.name, tc.in, got.Markdown)
		}
	}
}

// TestMarkdownSecretStillCloses keeps the fail-closed rule from swallowing the
// pages people actually write: a secret whose end is plain is closed, and the
// text after it stays public.
func TestMarkdownSecretStillCloses(t *testing.T) {
	t.Parallel()
	const oid = "cccccccccccccccc"
	for _, tc := range []struct {
		name, in, want string
		secrets        []string
	}{
		{"block", "A\n\n<section class=\"secret\">\nGM\n</section>\n\nB", "A\n\nB", []string{"GM"}},
		{"simple tags inside", "A\n\n<section class=\"secret\"><p>GM <b>x</b><br><em>y</em></p><ul><li>z</li></ul></section>\n\nB", "A\n\nB", []string{"GM **x**\n*y*\n\n- z"}},
		{"mid-line", "A <section class=\"secret\">GM</section> B", "A\n\n B", []string{"GM"}},
		{"indented text, flush end tag", "A\n\n<section class=\"secret\">\n    GM\n</section>\n\nB", "A\n\nB", []string{"    GM"}},
		{"enrichers beside the end tag", "A\n\n<section class=\"secret\">\nsee @UUID[Actor." + oid + "]{Bob} and [[/r 1d20]]\n</section>\n\nB", "A\n\nB", []string{"see Bob and 1d20"}},
		{"enrichers on the line of the end tag", "A <section class=\"secret\"><p>see @UUID[Actor." + oid + "]{Bob} [sic]</p></section> B", "A\n\n B", []string{"see Bob [sic]"}},
		{"brackets that are no link", "A\n\n<section class=\"secret\">\n\nsee [the map], page 3\n\n</section>\n\nB", "A\n\nB", []string{"see [the map], page 3"}},
		{"revealed, with an id", "A\n\n<section class=\"secret revealed\" id=\"secret-AbC123\">\n\nKnown.\n\n</section>\n\nB", "A\n\nKnown.\n\nB", nil},
		{"nested plain section", "<section class=\"secret\">a<section>b</section>c</section>d", "d", []string{"a\n\nb\n\nc"}},
		{"two secrets", "<section class=\"secret\">one</section>mid<section class=\"secret\">two</section>end", "mid\n\nend", []string{"one", "two"}},
		{"a section that only mentions the word", "A <section id=\"secret-notes\">B</section> C", "A\n\nB\n\n C", nil},
	} {
		got := FromMarkdown(tc.in, Options{})
		if got.Markdown != tc.want || !slices.Equal(got.Secrets, tc.secrets) {
			t.Errorf("%s:\n got:  %q %q\n want: %q %q", tc.name, got.Markdown, got.Secrets, tc.want, tc.secrets)
		}
	}
	// What cannot be told takes the rest of the page, and says nothing else:
	// a link, also one in an earlier paragraph of the secret.
	for _, in := range []string{
		"A\n\n<section class=\"secret\">\nsee [the map](https://e.com/a.png)\n</section>\n\nB",
		"A\n\n<section class=\"secret\">\n\nsee [the map](https://e.com/a.png)\n\n</section>\n\nB",
	} {
		got := FromMarkdown(in, Options{})
		if got.Markdown != "A" || !slices.Equal(got.Secrets, []string{"see [the map](https://e.com/a.png)\n\nB"}) {
			t.Errorf("link in the secret: %q gives %q %q", in, got.Markdown, got.Secrets)
		}
	}
}

// TestSecretDifferential replays cases from the generator kept with the import
// work (a node script that builds random tag soup around secret sections and
// asks a spec-compliant HTML parser, jsdom, which text markers end up inside
// an unrevealed secret). It reads the JSON files named in
// HTMLMD_SECRET_CASES, separated by the path list separator, and is skipped
// without it: the case files run to tens of megabytes and are not checked in.
// The shapes they found are in leakShapes.
func TestSecretDifferential(t *testing.T) {
	files := os.Getenv("HTMLMD_SECRET_CASES")
	if files == "" {
		t.Skip("HTMLMD_SECRET_CASES not set")
	}
	for _, path := range strings.Split(files, string(os.PathListSeparator)) {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(f)
		if _, err := dec.Token(); err != nil {
			t.Fatal(err)
		}
		cases, withSecret, leaksHTML, leaksMarkdown, noscript := 0, 0, 0, 0, 0
		for dec.More() {
			var c struct {
				Src    string   `json:"src"`
				Secret []string `json:"secret"`
			}
			if err := dec.Decode(&c); err != nil {
				t.Fatal(err)
			}
			cases++
			if len(c.Secret) == 0 {
				continue
			}
			withSecret++
			html, markdown := FromHTML(c.Src, Options{}).Markdown, FromMarkdown(c.Src, Options{}).Markdown
			for _, marker := range c.Secret {
				if strings.Contains(html, marker) {
					// jsdom parses with scripting off and reads the content of
					// <noscript> as markup; a browser, and this package, read
					// it as text. Those disagreements are not leaks.
					if strings.Contains(strings.ToLower(c.Src), "<noscript") {
						noscript++
					} else if leaksHTML++; leaksHTML <= 5 {
						t.Errorf("FromHTML leaks %s\n in:  %q\n out: %q", marker, c.Src, html)
					}
				}
				if strings.Contains(markdown, marker) {
					if leaksMarkdown++; leaksMarkdown <= 5 {
						t.Errorf("FromMarkdown leaks %s\n in:  %q\n out: %q", marker, c.Src, markdown)
					}
				}
			}
		}
		_ = f.Close()
		t.Logf("%s: %d cases, %d with secret markers, leaks: FromHTML %d (plus %d noscript disagreements), FromMarkdown %d",
			path, cases, withSecret, leaksHTML, noscript, leaksMarkdown)
	}
}
