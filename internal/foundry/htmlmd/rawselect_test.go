package htmlmd

import (
	"strings"
	"testing"

	"golang.org/x/net/html"
)

// textElements returns those of the names whose content the tokenizer does
// not read as markup: a tag right behind the start tag comes out as text.
func textElements(names []string) []string {
	var out []string
	for _, name := range names {
		z := html.NewTokenizer(strings.NewReader("<" + name + "><b>"))
		if z.Next() == html.StartTagToken && z.Next() == html.TextToken {
			out = append(out, name)
		}
	}
	return out
}

// TestRawTextBehindSelect: a parser of before 2025 ignores the start tag of
// <style>, <title>, <xmp> and their like inside a <select>, so what follows
// is markup to it: the </select> (or <input>) ends the select and the section
// is a secret holding all the rest. The tokenizer reads the same content as
// text and never shows the secret's start tag. From such an element on the
// text is secret, links included.
func TestRawTextBehindSelect(t *testing.T) {
	t.Parallel()
	names := textElements([]string{
		"style", "title", "xmp", "iframe", "noembed", "noframes", "noscript", "textarea", "script", "plaintext",
		"listing", "pre", "template", "option", "svg", "math", "object", "noindex", "comment", "nobr", "STYLE", "Title",
	})
	if len(names) < 10 {
		t.Fatalf("the tokenizer reads the content of %v as text; expected ten or more elements", names)
	}
	for _, name := range names {
		for _, end := range []string{"</select>", "<input>", "<keygen>", "</select><select></select>"} {
			for _, pre := range []string{"", strings.Repeat("<div>", maxOpen+2)} {
				in := pre + `<p>Public intro.</p><select><` + name + `>` + end + `<section class="secret"><p>GM only.</p></` + name +
					`></select><p>The baron is the killer. @UUID[JournalEntry.tgt]{the hideout}</p>`
				r := FromHTML(in, Options{})
				if r.Markdown != "Public intro." {
					t.Errorf("<%s> with %s: Markdown %q, want only the intro", name, end, r.Markdown)
				}
				if len(r.PublicLinks) != 0 {
					t.Errorf("<%s> with %s: PublicLinks %+v", name, end, r.PublicLinks)
				}
				if name != "plaintext" && name != "script" && !strings.Contains(strings.Join(r.Secrets, "\n"), "baron") {
					t.Errorf("<%s> with %s: the text behind is not in Secrets %q", name, end, r.Secrets)
				}
			}
		}
	}
	for _, in := range []string{
		// Nested selects: the inner start tag ends the outer one for the
		// older parser.
		`<p>pub</p><select><select><style></select><section class="secret">GM</style>` + zz,
		`<p>pub</p><select></select><select><xmp><input><section class="secret">GM</xmp></select>` + zz,
		// The element far behind the select, which the older parser may
		// still be in.
		`<p>pub</p><select><svg><p>x</p><noembed></select><section class="secret">GM</noembed>` + zz,
		// No end tag: the tokenizer reads to the end.
		`<p>pub</p><select><title></select><section class="secret">GM</section>` + zz,
		`<p>pub</p><select><plaintext></select><section class="secret">GM</section>` + zz,
		// The class written with a character reference, which only a parser
		// decodes.
		`<p>pub</p><select><style></select><section class="&#115;ecret">GM</style>` + zz,
		// A select the tokenizer does not read as a tag either: the <title>
		// of an <svg> is an element with markup in it to every parser.
		`<p>pub</p><svg><title><select><style></select><section class="secret">GM</style>` + zz,
		`<p>pub</p><svg><title><select></title><style></select><section class="secret">GM</style>` + zz,
		`<p>pub</p><svg><desc><textarea><SELECT></textarea><xmp></select><section class="secret">GM</xmp>` + zz,
		// A source cut short behind a marked tag: its last two bytes are
		// text to the tokenizer.
		`<p>pub</p><select></`,
		`<p>pub</p><select></select><select></`,
		`<p>pub</p><section class="secret">GM</section><select></`,
		`<p>pub</p><select><section class="secret"></`,
		`<p>pub</p><svg><title><select></title></svg><section class="secret"></`,
	} {
		r := FromHTML(in, Options{})
		if r.Markdown != "pub" {
			t.Errorf("FromHTML(%q): Markdown %q, want \"pub\"", in, r.Markdown)
		}
	}
}

// TestRawTextAwayFromSelect: what the rule of TestRawTextBehindSelect must
// not cost. Content without anything a parser could read as a tag hides
// nothing, and without a select every parser reads these elements alike.
func TestRawTextAwayFromSelect(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`<p>a</p><select><option>x</option></select><style>.a > .b { color: red }</style><p>b</p>`:      "a\n\nb",
		`<p>a</p><select><option>x</option></select><textarea>1 < 2 & 3</textarea><p>b</p>`:             "a\n\nb",
		`<p>a</p><select><style></style><title></title></select><script>if (a<1) {}</script><p>b`:       "a\n\nb",
		`<p>a</p><style>p::before { content: "<b>" }</style><p>b</p>`:                                   "a\n\nb",
		`<p>a</p><textarea><section class="secret">not one</section></textarea><p>b</p>`:                "a\n\nb",
		`<p>a</p><script>document.write("<select>")</script><p>b</p>`:                                   "a",
		`<section class="secret">GM</section><p>a</p><xmp><b>bold</b></xmp><select></select><p>b`:       "a\n\nb",
		`<p>a</p><select><option>x</option></select><p>b</p><title>c</title><p>d</p><iframe></iframe>e`: "a\n\nb\n\nd\n\ne",
	} {
		if r := FromHTML(in, Options{}); r.Markdown != want {
			t.Errorf("FromHTML(%q): Markdown %q, Secrets %q; want %q", in, r.Markdown, r.Secrets, want)
		}
	}
}

func TestHidesMarkup(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]bool{
		"":             false,
		"plain":        false,
		"1 < 2":        false,
		"a <3 b <":     false,
		"<":            false,
		"a<b":          true,
		"</select>":    true,
		"x </":         true,
		"<!-- x":       true,
		"<?x":          true,
		"< <  <<a":     true,
		"<\x00section": false,
	} {
		if got := hidesMarkup([]byte(in)); got != want {
			t.Errorf("hidesMarkup(%q) = %v, want %v", in, got, want)
		}
	}
	// What the rule rests on: reading markup, the tokenizer never returns a
	// text with such a `<` in it, but for a tag cut short by the end.
	for _, in := range []string{"a<b>c</b>d<!--x-->e<?f>g</>h</ i>j< k<3 l<", "x<p", "1<2</p>3<<a><</a>"} {
		z := html.NewTokenizer(strings.NewReader(in))
		for tt := z.Next(); tt != html.ErrorToken; tt = z.Next() {
			if tt == html.TextToken && hidesMarkup(z.Raw()) {
				t.Errorf("the tokenizer returned the text %q of %q", z.Raw(), in)
			}
		}
	}
}

// rawTextUnits are texts that make the survey look into the content of
// elements the tokenizer reads as text; TestTimePerWorkUnit runs them under
// HTMLMD_FULL_SCALE.
var rawTextUnits = []string{
	"<style><b</style>", "<style><</style>", "<style><<<<<<<<", "<title>< < < <</title>", "<xmp><selec</xmp>", "<textarea></textarea>",
	"<select><style><b</style>", "<select></select><style>< </style>", "<title><select>", "<script><!--<script></script>", "<svg><title><select></title></svg>",
	"<select><option>a</select><xmp>a</xmp>", "<plaintext><", "<select><plaintext><b>", "<iframe></", "<select></",
}
