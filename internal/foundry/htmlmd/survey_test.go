package htmlmd

import (
	"reflect"
	"strings"
	"testing"
)

// TestDroppedSecretStart: where the tokenizer reads the start tag of a secret
// and the parser makes no element of it, another parser may have made one,
// and nothing says where the secret would end for it: the text from that tag
// on is secret. With this parser that is a tag in a CDATA section of foreign
// content, which is text to it and markup to the tokenizer read on its own;
// the rule is there for whatever else a parser drops (older ones dropped
// every tag inside <select>).
func TestDroppedSecretStart(t *testing.T) {
	t.Parallel()
	const dropped = `<svg><![CDATA[ > <section class="secret">GM ]]></svg>`
	for _, tc := range []struct{ name, in string }{
		{"in CDATA of svg", `<p>pub</p>` + dropped + zz},
		{"in CDATA of math", `<p>pub</p><math><![CDATA[x><section class="secret">GM]]></math><p>` + zz + `</p>`},
		{"closed after it", `<p>pub</p>` + dropped + `</section><p>` + zz + `</p>`},
		{"behind an earlier secret", `<p>pub</p><section class="secret">one</section><p>mid</p>` + dropped + zz},
		{"in front of a later secret", `<p>pub</p>` + dropped + zz + `<section class="secret">two</section>` + zz},
		// The mark cannot be forged: its name is drawn for each conversion.
		{"with a forged mark", `<p>pub</p><section data-htmlmd-0="0" data-htmlmd="0" class="x"></section>` + dropped + zz},
	} {
		r := FromHTML(tc.in, Options{})
		if strings.Contains(r.Markdown, zz) || strings.Contains(r.Markdown, "GM") {
			t.Errorf("%s: secret text in Markdown %q", tc.name, r.Markdown)
		}
		if !strings.Contains(r.Markdown, "pub") {
			t.Errorf("%s: public text lost from Markdown %q", tc.name, r.Markdown)
		}
		if tc.name == "behind an earlier secret" && (!strings.Contains(r.Markdown, "mid") || len(r.Secrets) != 2 || r.Secrets[0] != "one") {
			t.Errorf("%s: Markdown %q, Secrets %q", tc.name, r.Markdown, r.Secrets)
		}
		if !strings.Contains(strings.Join(r.Secrets, "\n"), zz) {
			t.Errorf("%s: text after the dropped start tag is not in Secrets %q", tc.name, r.Secrets)
		}
	}
	// A link in the text taken as secret is not a public one.
	r := FromHTML(`@UUID[Actor.aaaaaaaaaaaaaaaa]{a}`+dropped+`@UUID[Actor.bbbbbbbbbbbbbbbb]{b}`, Options{})
	if len(r.Links) != 2 || len(r.PublicLinks) != 1 || r.PublicLinks[0].ID != "aaaaaaaaaaaaaaaa" {
		t.Errorf("Links %+v, PublicLinks %+v", r.Links, r.PublicLinks)
	}
	// The rule itself, on a start tag this parser reads as the text of a
	// <textarea>: told that the tokenizer read it as a tag, the conversion
	// takes everything from there as secret.
	in := `<p>pub</p><textarea><section class="secret"></textarea>` + zz
	c := newConv(Options{})
	r = c.result(c.treeHTML(in, []int{strings.Index(in, "<section")}, 0))
	if r.Markdown != "pub" || len(r.Secrets) != 1 || r.Secrets[0] != zz {
		t.Errorf("start tag missing from the tree: Markdown %q, Secrets %q", r.Markdown, r.Secrets)
	}
	// A section inside <select> is an element to this parser, as it is to a
	// browser with customizable <select>, and none to a parser before that.
	// Behind a select the two are not known to stand in the same place, so a
	// secret that starts there is secret to the end of the text; see
	// TestSelectNearSecret.
	r = FromHTML(`<p>pub</p><select><section class="secret">GM<input>after`, Options{})
	if r.Markdown != "pub" || len(r.Secrets) != 1 || r.Secrets[0] != "GMafter" {
		t.Errorf("section in a select: Markdown %q, Secrets %q", r.Markdown, r.Secrets)
	}
}

// journalPages are pages as Foundry's editors write them, secrets included.
var journalPages = []string{
	`<h2>The Old Mill</h2><p>The mill stands <em>abandoned</em> at the river's bend.</p>` +
		`<section class="secret" id="secret-9aBcDeFgHiJkLmNo"><p>The miller is a <strong>wererat</strong>. See @UUID[Actor.aaaaaaaaaaaaaaaa]{Garrick}.</p></section>` +
		`<p>Villagers avoid it after dark.</p>`,
	`<p>Intro</p><section class="secret revealed" id="secret-1"><p>Known to all.</p></section>` +
		`<section class="secret"><ul><li><p>One</p></li><li><p>Two</p><ol><li>a</li><li>b</li></ol></li></ul></section><p>End</p>`,
	`<table><thead><tr><th>d6</th><th>Encounter</th></tr></thead><tbody><tr><td>1</td><td>Wolves</td></tr>` +
		`<tr><td>2</td><td><section class="secret"><p>Ambush!</p></section>Bandits</td></tr></tbody></table><p>After</p>`,
	`<div class="box"><blockquote><p>Read aloud text.</p></blockquote><section class="secret"><h3>GM</h3>` +
		`<p>DC 15 <a class="content-link" data-uuid="Item.bbbbbbbbbbbbbbbb">Key</a></p><hr><pre><code>x = 1</code></pre></section></div>`,
	`<section class="secret"><p>First</p></section><section class="secret"><p>Second</p></section>` +
		`<section class="secret"><section class="secret"><p>Nested</p></section><p>Outer</p></section><p>Public</p>`,
	`<ol><li><p>Step</p><section class="secret"><p>Trap here</p></section></li><li><p>Next</p></li></ol>` +
		`<p><img src="maps/a.webp" alt="Map"><br>Caption</p><SECTION CLASS="secret"><P>Upper case</P></SECTION><p>Tail</p>`,
	`<article><header><h1>Title</h1></header><section><p>A plain section.</p><section class="gm secret notes"><p>Hidden</p></section></section>` +
		`<footer><p>Foot</p></footer></article>`,
	`<p>Unclosed paragraphs<p>and items<ul><li>one<li>two<section class=secret>hidden<p>more</section><li>three</ul><p>done`,
	`<details><summary>More</summary><section class="secret"><dl><dt>Term</dt><dd>Def</dd></dl></section></details><p>x</p>`,
}

// TestOrdinarySecretsUnchanged: on pages as editors write them the check of
// TestDroppedSecretStart finds nothing, so it costs no public text: every
// secret start tag the tokenizer reads is an element of the tree, no page
// counts as too deep, and the result is the one the tree alone gives.
func TestOrdinarySecretsUnchanged(t *testing.T) {
	t.Parallel()
	pages := append([]string{}, journalPages...)
	for _, tc := range leakShapes[:4] {
		pages = append(pages, tc.in)
	}
	for _, page := range pages {
		sv := surveyHTML(page)
		if sv.deep {
			t.Errorf("counted as nested too deep: %.80q", page)
		}
		if strings.Contains(strings.ToLower(page), `secret"`) && !strings.Contains(page, "revealed") && len(sv.secrets) == 0 {
			t.Errorf("no secret start tag found in %.80q", page)
		}
		c := newConv(Options{})
		want := c.result(c.treeHTML(page, nil, 0))
		got := FromHTML(page, Options{})
		got.Work, want.Work = 0, 0
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the check changed the result of %.80q\n got:  %+v\n want: %+v", page, got, want)
		}
	}
}

// TestOpenDepth: the depth the survey counts is the parser's for markup as
// editors write it, is not run up by end tags that are implied, and counts a
// text as deep that nests past maxOpen however its tags are spelled.
func TestOpenDepth(t *testing.T) {
	t.Parallel()
	deep := func(src string) bool { return surveyHTML(src).deep }
	for _, src := range []string{
		strings.Repeat("<p>a", 5000),
		strings.Repeat("<p>a</p>", 5000),
		"<ul>" + strings.Repeat("<li>a", 5000) + "</ul>",
		"<ul>" + strings.Repeat("<li><p>a", 5000) + "</ul>",
		"<dl>" + strings.Repeat("<dt>a<dd>b", 5000) + "</dl>",
		"<table>" + strings.Repeat("<tr><td>a<td>b", 5000) + "</table>",
		strings.Repeat("<h2>a<h3>b", 5000),
		strings.Repeat("<div><ul><li><b>a</b><br><img src=x><hr></li></ul></div>", 5000),
		strings.Repeat("<ul><li>", 12) + "x" + strings.Repeat("</li></ul>", 12) + strings.Repeat("<p>a</p>", 100),
		strings.Repeat("<div><ul><li>a<li>b</ul><table><tr><td>c</table></div>", 5000),
		strings.Repeat("a<br>b<wbr>c<input><meta><link>", 5000),
		strings.Repeat("<select><option>a<option>b</select>", 5000),
	} {
		if deep(src) {
			t.Errorf("counted as nested too deep: %.60q…", src)
		}
	}
	for _, unit := range []string{
		"<div>", "<ul><li>", "<b>", "<span>", "<x-y>", "<blockquote>", "<section>", "<pre>", "<svg><g>", "<table><tr><td>",
		"<div></x>", "<i></b>", "<li><dd>", "<h1><li>", "<a></p>", "<DIV>", "<div/>", "<button><p>", "<p><object>",
	} {
		if src := strings.Repeat(unit, 3*maxOpen); !deep(src) {
			t.Errorf("%q repeated is not counted as deep", unit)
		}
	}
}

// TestDeepTextReadByToken: a text nested deeper than maxOpen keeps its words
// and its secrets, without the tree.
func TestDeepTextReadByToken(t *testing.T) {
	t.Parallel()
	in := "<p>before</p>" + strings.Repeat("<div>", maxOpen+1) + "inside<br>line" + strings.Repeat("</div>", maxOpen+1) +
		`<p>after</p><section class="secret"><p>` + zz + `</p></section>`
	r := FromHTML(in, Options{})
	for _, want := range []string{"before", "inside\nline", "after"} {
		if !strings.Contains(r.Markdown, want) {
			t.Errorf("%q lost from Markdown %q", want, r.Markdown)
		}
	}
	if strings.Contains(r.Markdown, zz) || len(r.Secrets) != 1 || r.Secrets[0] != zz {
		t.Errorf("Markdown %q, Secrets %q", r.Markdown, r.Secrets)
	}
}
