package htmlmd

import (
	"strings"
	"testing"
)

// selectLeakShapes are texts with a <select> near a secret block that two
// parsers read differently. One that keeps elements inside a <select> (the
// customizable select of 2025, which is how this package's parser reads it)
// ends the select and the secret where their end tags stand. One that drops
// them (every browser before, and parse5) does not see the <svg> or the <a>,
// reads <script> as raw text and <input> as the select's end, and so has ZZ
// inside the secret, or the secret open where the other has none.
var selectLeakShapes = []struct{ name, in string }{
	// The three of the third recheck.
	{"svg script in a select in a secret", `<p>pub</p><section class="secret"><p>GM</p><select><svg><script></select></section><p>` + zz + `</p>`},
	{"math script in a select in a secret", `<p>pub</p><section class="secret"><p>GM</p><select><math><script></select></section><p>` + zz + `</p>`},
	{"svg template in a select in a secret", `<p>pub</p><section class="secret"><p>GM</p><select><svg><template></select></section><p>` + zz + `</p>`},
	// The select first: <input> ends it for the older parser, which then has
	// the secret open to the end; this one has the section inside the <svg>.
	{"secret behind svg input in a select", `<p>pub</p><select><svg><input><section class="secret">GM</select>` + zz},
	{"secret behind svg keygen in a select", `<p>pub</p><select><svg><keygen><section class="secret">GM<p></select>` + zz},
	{"closed secret behind svg input in a select", `<p>pub</p><select><svg><input><section class="secret">GM</select></section>` + zz + `<section class="secret">x<p>` + zz},
	// A second select behind a secret that the first one may have left open.
	{"second select", `<p>pub</p><select><svg><input></select><section class="secret">GM<select><svg><script></select></section>` + zz},
	// A select the tokenizer on its own does not read as a tag: <title> is
	// raw text to it, and an element of the <svg> to a parser.
	{"select in an svg title", `<p>pub</p><section class="secret">GM<svg><title><select><svg><script></select></title></svg></section>` + zz},
	{"secret in an svg title behind a select", `<p>pub</p><select><svg><input></select><svg><title><section class="secret">GM</title></svg>` + zz},
}

// TestSelectNearSecret: where a <select> start tag follows the start of a
// secret that is not known to be closed for both kinds of parser, and where a
// secret starts behind a <select>, the text from that tag on is secret to its
// end, links included.
func TestSelectNearSecret(t *testing.T) {
	t.Parallel()
	for _, tc := range selectLeakShapes {
		r := FromHTML(tc.in, Options{})
		if strings.Contains(r.Markdown, zz) || strings.Contains(r.Markdown, "GM") {
			t.Errorf("%s: secret text in Markdown %q", tc.name, r.Markdown)
		}
		// Behind a <script> the text is raw text to the tokenizer, as it
		// is to the older parser: no one's text, and in no secret.
		if !strings.Contains(tc.in, "<script>") && !strings.Contains(strings.Join(r.Secrets, "\n"), zz) {
			t.Errorf("%s: the text behind the select is not in Secrets %q", tc.name, r.Secrets)
		}
		if tc.name != "select in an svg title" && tc.name != "secret in an svg title behind a select" && !strings.HasPrefix(r.Markdown, "pub") {
			t.Errorf("%s: public text lost from Markdown %q", tc.name, r.Markdown)
		}
	}
	// A link the older parser has inside the secret (it drops the <a> and
	// keeps nothing of it; this one has it in the select) is not a public
	// one, and its address is not written around public text.
	for _, in := range []string{
		`<section class="secret"><select><a class="content-link" data-uuid="JournalEntry.abcdefghij099999"></select></section>` + zz,
		`<section class="secret"><select><a href="http://gm.example/abcdefghij099999"></select></section>` + zz,
		`@UUID[Actor.aaaaaaaaaaaaaaaa]{a}<select><svg><input><section class="secret">GM</select>@UUID[JournalEntry.abcdefghij099999]{b}`,
	} {
		r := FromHTML(in, Options{})
		if strings.Contains(r.Markdown, zz) || strings.Contains(r.Markdown, "099999") {
			t.Errorf("secret text or address in Markdown %q of %q", r.Markdown, in)
		}
		for _, l := range r.PublicLinks {
			if l.ID == "abcdefghij099999" {
				t.Errorf("PublicLinks %+v of %q hold the secret's link", r.PublicLinks, in)
			}
		}
	}
}

// TestSelectAwayFromSecret: what the rule of TestSelectNearSecret must not
// cost. A select in front of which every secret is closed, for this parser
// and so for any (they read a text without a select alike), changes nothing,
// and neither does a select in a text without secrets.
func TestSelectAwayFromSecret(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]struct {
		markdown string
		secrets  int
	}{
		`<p>a</p><select><option>x</option></select><p>b</p>`:                                                         {"a\n\nb", 0},
		`<p>a</p><select><svg><p>x</p></select><p>b</p><section>c</section><select><option>x</select><p>d</p>`:        {"a\n\nb\n\nc\n\nd", 0},
		`<section class="secret">GM</section><p>mid</p><select><option>x</option></select><p>after</p>`:               {"mid\n\nafter", 1},
		`<section class="secret">one</section><section class="secret">two</section><p>mid</p><select></select>after`:  {"mid\n\nafter", 2},
		`<section class="secret revealed">shown</section><select><svg><template></select><p>after</p>`:                {"shown\n\nafter", 0},
		`<section class="secret">GM<table><tr><td>x</td></tr></table></section><p>mid</p><select><p>in</select>after`: {"mid\n\nafter", 1},
	} {
		r := FromHTML(in, Options{})
		if r.Markdown != want.markdown || len(r.Secrets) != want.secrets {
			t.Errorf("FromHTML(%q): Markdown %q, Secrets %q; want %q and %d secrets", in, r.Markdown, r.Secrets, want.markdown, want.secrets)
		}
	}
	// A <script> behind a select with a tag in it is where the text is cut
	// (see TestRawTextBehindSelect): the older parser reads all of this as
	// the script's text, so no reader of either kind is shown more than "a".
	for _, in := range []string{
		`<p>a</p><select><svg><script></select><p>b</p><section>c</section>`,
		`<section class="secret revealed">a</section><select><svg><script></select><p>after</p>`,
	} {
		if r := FromHTML(in, Options{}); r.Markdown != "a" || len(r.Secrets) != 0 {
			t.Errorf("FromHTML(%q): Markdown %q, Secrets %q; want \"a\" and no secrets", in, r.Markdown, r.Secrets)
		}
	}
	// Behind a select, a secret is secret to the end of the text: the older
	// parser may still be inside the select, or long out of it.
	r := FromHTML(`<p>pub</p><select><option>x</option></select><p>mid</p><section class="secret">GM</section><p>after</p>`, Options{})
	if r.Markdown != "pub\n\nmid" || len(r.Secrets) != 1 || !strings.Contains(r.Secrets[0], "GM") || !strings.Contains(r.Secrets[0], "after") {
		t.Errorf("secret behind a select: Markdown %q, Secrets %q", r.Markdown, r.Secrets)
	}
}
