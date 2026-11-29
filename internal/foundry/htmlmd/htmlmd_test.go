package htmlmd

import (
	"html"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// zw is the zero-width space the converter puts in front of text that would
// otherwise open a block (the renderer has no backslash escapes).
const zw = "\u200b"

func TestFromHTML(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"plain text", "hello", "hello"},
		{"paragraphs", "<p>one</p><p>two</p>", "one\n\ntwo"},
		{"whitespace collapses", "<p>  a \n\t b&nbsp;&nbsp;c  </p>", "a b c"},
		{"empty paragraphs vanish", "<p>a</p><p>&nbsp;</p><p></p><p>b</p>", "a\n\nb"},
		{"headings", "<h1>A</h1><h2>B</h2><h3>C</h3><h4>D</h4><h5>E</h5><h6>F</h6>", "# A\n\n## B\n\n### C\n\n#### D\n\n##### E\n\n###### F"},
		{"heading with markup and break", "<h2>The <em>Old</em><br>Mill</h2>", "## The *Old* Mill"},
		{"empty heading dropped", "<h2> </h2><p>x</p>", "x"},
		{"bold", "<p>a <b>b</b> <strong>c</strong></p>", "a **b c**"},
		{"italic", "<p>a <i>b</i> <em>c</em></p>", "a *b c*"},
		{"strike", "<p><s>a</s> <del>b</del> <strike>c</strike></p>", "~~a b c~~"},
		{"bold italic uses an underscore inside", "<p><b><i>x</i></b>, <i><b>y</b></i></p>", "**_x_**, **_y_**"},
		{"styles change mid-run", "<p><b>a</b><i>b</i><b><i>c</i></b><i>d</i><s>e</s></p>", "**a***b***_c_***d*~~e~~"},
		{"all three", "<p><s><b><i>x</i></b></s></p>", "~~**_x_**~~"},
		{"emphasis whitespace moves outside", "<p>a<b> b </b>c</p>", "a **b** c"},
		{"adjacent same style merges", "<p><b>a</b><b>b</b> <b>c</b></p>", "**ab c**"},
		{"partial nesting", "<p><b>a <i>b</i> c</b></p>", "**a** **_b_** **c**"},
		{"empty emphasis dropped", "<p>a<b></b><i> </i>b</p>", "a b"},
		{"emphasis across a break", "<p><b>a<br>b</b></p>", "**a**\n**b**"},
		{"inline code", "<p>run <code>go  test</code> now</p>", "run `go test` now"},
		{"bold code", "<p><b><code>x</code></b></p>", "**`x`**"},
		{"pre", "<pre><code>a\n  b\n\nc</code></pre>", "```\na\n  b\n\nc\n```"},
		{"pre leading newline and padding", "<pre>\nline\n</pre>", "```\nline\n```"},
		{"empty pre dropped", "<pre>  \n </pre><p>x</p>", "x"},
		{"pre holding a fence line", "<pre>a\n```\nb</pre>", "```\na\n" + zw + "```\nb\n```"},
		{"blockquote", "<blockquote><p>a</p><p>b</p></blockquote>", "> a\n>\n> b"},
		{"nested blockquote", "<blockquote>a<blockquote>b</blockquote></blockquote>", "> a\n>\n> > b"},
		{"hr", "<p>a</p><hr><p>b</p>", "a\n\n---\n\nb"},
		{"br", "<p>a<br>b<br/>c</p>", "a\nb\nc"},
		{"double br splits the paragraph", "<p>a<br><br><br>b</p>", "a\n\nb"},
		{"bullets", "<ul><li>a</li><li>b</li></ul>", "- a\n- b"},
		{"ordered", "<ol><li>a</li><li>b</li></ol>", "1. a\n2. b"},
		{"ordered start", "<ol start=\"9\"><li>a</li><li>b</li></ol>", "9. a\n10. b"},
		{"nested list", "<ul><li>a<ul><li>b</li><li>c</li></ul></li><li>d</li></ul>", "- a\n  - b\n  - c\n- d"},
		{"nested under ordered", "<ol><li>a<ul><li>b</li></ul></li></ol>", "1. a\n   - b"},
		{"list item paragraphs", "<ul><li><p>a</p><p>b</p></li></ul>", "- a\n\n  b"},
		{"empty items dropped", "<ul><li></li><li> </li><li>a</li></ul>", "- a"},
		{"list in blockquote", "<blockquote><ul><li>a</li></ul></blockquote>", "> - a"},
		{
			"fifth list level flattens into the fourth",
			"<ul><li>1<ul><li>2<ul><li>3<ul><li>4<ul><li>5<ul><li>6</li></ul></li></ul></li></ul></li></ul></li></ul></li></ul>",
			"- 1\n  - 2\n    - 3\n      - 4\n      - 5\n      - 6",
		},
		{"list item leading rule dropped", "<ul><li><hr>a</li></ul>", "- a"},
		{
			"table",
			"<table><thead><tr><th>Name</th><th>HP</th></tr></thead><tbody><tr><td>Orc</td><td>15</td></tr><tr><td>Bat</td></tr></tbody></table>",
			"| Name | HP |\n| --- | --- |\n| Orc | 15 |\n| Bat |",
		},
		{"table pipe escaped", "<table><tr><td>a|b</td><td><b>c</b><br>d</td></tr></table>", "| a\\|b | **c** d |\n| --- | --- |"},
		{"table header padded to widest row", "<table><tr><td>a</td></tr><tr><td>b</td><td>c</td></tr></table>", "| a |  |\n| --- | --- |\n| b | c |"},
		{"table without cells dropped", "<table></table><p>x</p>", "x"},
		{"absolute link", `<p><a href="https://example.com/a">site</a></p>`, "[site](https://example.com/a)"},
		{"link scheme lowercased", `<p><a href="HTTPS://Example.com/">x</a></p>`, "[x](https://Example.com/)"},
		{"link parens and spaces encoded", `<p><a href="http://e.com/a (b)">x</a></p>`, "[x](http://e.com/a%20%28b%29)"},
		{"link with formatted label", `<p><a href="http://e.com"><b>x</b> y</a></p>`, "[**x** y](http://e.com)"},
		{"link without label shows the url", `<p><a href="http://e.com/x"></a></p>`, "[http://e.com/x](http://e.com/x)"},
		{"relative link keeps the label only", `<p><a href="/journal/x">here</a> <a href="worlds/a.pdf">there</a></p>`, "here there"},
		{"javascript link keeps the label only", `<p><a href="javascript:alert(1)">x</a></p>`, "x"},
		{"mailto link keeps the label only", `<p><a href="mailto:a@b.c">mail</a></p>`, "mail"},
		{"bare scheme is not a link", `<p><a href="https://">x</a></p>`, "x"},
		{"img dropped", `<p>a <img src="x.png"> b</p>`, "a b"},
		{"img alt kept as text", `<p><img src="x.png" alt="A map"></p>`, "A map"},
		{"script style comment dropped", "<p>a</p><script>alert(1)</script><style>p{}</style><!-- c --><p>b</p>", "a\n\nb"},
		{"unknown elements render children", "<foo-bar>a <blink>b</blink></foo-bar><section><p>c</p></section>", "a b\n\nc"},
		{"span and underline are transparent", "<p><span style=\"x\">a</span> <u>b</u></p>", "a b"},
		{"div text mixes with blocks", "<div>a<p>b</p>c</div>", "a\n\nb\n\nc"},
		{"definition list", "<dl><dt>T</dt><dd>D</dd></dl>", "T\n\nD"},
		{"full document", "<html><head><title>t</title></head><body><p>a</p></body></html>", "a"},
		{"entities decode", "<p>a &amp; b &lt;c&gt;</p>", "a & b <c>"},
		{"escaped script text is defused", "<p>&lt;script&gt;x&lt;/SCRIPT&gt; &lt;ScRiPt</p>", "<" + zw + "script>x</SCRIPT> <" + zw + "ScRiPt"},
		{"backslash in text is kept, never added", `<p>C:\dir *x</p>`, `C:\dir *x`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FromHTML(tc.in, Options{})
			if got.Markdown != tc.want {
				t.Errorf("Markdown mismatch\n in:  %q\n got:  %q\n want: %q", tc.in, got.Markdown, tc.want)
			}
			if len(got.Secrets) != 0 || len(got.Links) != 0 {
				t.Errorf("unexpected secrets %q / links %v", got.Secrets, got.Links)
			}
		})
	}
}

// TestLiteralMarkupNeutralized pins what happens to characters that are plain
// text in the HTML but markup to the renderer: they stay as typed while they
// are harmless. Where the renderer would otherwise format them, an emphasis
// marker gets an invisible guard behind it that keeps it from opening, a block
// marker a zero-width space in front; a lookalike replaces the character only
// where neither helps (inside the converter's own emphasis, backticks,
// brackets).
func TestLiteralMarkupNeutralized(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"lone asterisk stays", "<p>2 * 3 = 6</p>", "2 * 3 = 6"},
		{"spaced asterisks stay", "<p>2 * 3 * 4</p>", "2 * 3 * 4"},
		{"footnote star stays", "<p>Price* applies</p>", "Price* applies"},
		{"asterisk pair would be emphasis", "<p>a *b* c</p>", "a *" + feff + "b* c"},
		{"double asterisk pair would be bold", "<p>**a**</p>", "**" + feff + "a**"},
		{"snake case stays", "<p>my_var_name and __init__x</p>", "my_var_name and __init__x"},
		{"underscore pair would be emphasis", "<p>_a_ b</p>", "_" + feff + "a_ b"},
		{"dunder would be bold", "<p>__init__</p>", "__init_" + feff + "_"},
		{"lone backtick stays", "<p>it`s</p>", "it`s"},
		{"backtick pair would be code", "<p>`a` b</p>", "`aˋ b"},
		{"tilde stays", "<p>~5 gp, ~~approx</p>", "~5 gp, ~~approx"},
		{"tilde pairs would strike", "<p>~~a~~</p>", "~~a~" + feff + "~"},
		{"brackets stay", "<p>[sic] and a[0]</p>", "[sic] and a[0]"},
		{"typed link syntax would link", "<p>[a](https://e.com)</p>", "[a］(https://e.com)"},
		{"bracket in a link label", `<p><a href="http://e.com">a]b</a></p>`, "[a］b](http://e.com)"},
		{"literal star inside emphasis", "<p><i>a * b</i></p>", "*a ∗ b*"},
		{"literal star before bold", "<p>*a <b>b</b></p>", zw + "*" + feff + "a **b**"},
		{"star in code next to a literal opener", "<p>*a <code>b*c</code></p>", zw + "*" + feff + "a `b*c`"},
		{"backtick inside code", "<p><code>a`b</code></p>", "`aˋb`"},
		{"backticks around the edge of code", "<p><code>```x```</code></p>", "`ˋˋˋxˋˋˋ`"},
		{"heading is one line to the renderer", "<h2>a *b<br>c* d</h2>", "## a *" + feff + "b c* d"},
		{"table cell is one line to the renderer", "<table><tr><td>*a<br>b*</td></tr></table>", "| *" + feff + "a b* |\n| --- |"},
		{"paragraph lines are separate to the renderer", "<p>a *b<br>c* d</p>", "a *b\nc* d"},
		{"heading marker", "<p># not a heading</p>", zw + "# not a heading"},
		{"hash without space stays", "<p>#hashtag</p>", "#hashtag"},
		{"heading keeps a trailing hash", "<h2>Learn C #</h2>", "## Learn C #" + zw},
		{"quote marker", "<p>&gt; not a quote</p>", zw + "> not a quote"},
		{"bullet marker", "<p>- not a list</p><p>+ nor this</p><p>* nor this</p>", zw + "- not a list\n\n" + zw + "+ nor this\n\n" + zw + "* nor this"},
		{"ordered marker", "<p>1. not a list</p><p>12) nor this</p>", zw + "1. not a list\n\n" + zw + "12) nor this"},
		{"year stays", "<p>1225 was a year. 3.5 too</p>", "1225 was a year. 3.5 too"},
		{"rule", "<p>---</p><p>* * *</p><p>___</p>", zw + "---\n\n" + zw + "* * *\n\n" + zw + "___"},
		{"fence", "<p>```</p>", zw + "```"},
		{"accidental table", "<p>a | b<br>--|--</p>", "a | b\n" + zw + "--|--"},
		{"marker after a break", "<p>a<br># b<br>- c</p>", "a\n" + zw + "# b\n" + zw + "- c"},
		{"marker in a list item", "<ul><li># x</li><li>-</li></ul>", "- " + zw + "# x\n- " + zw + "-"},
		{"marker in a quote", "<blockquote>&gt; x</blockquote>", "> " + zw + "> x"},
		{"sentinel runes in the input are dropped", "<p>a\ue000b\ue005c</p>", "abc"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FromHTML(tc.in, Options{}).Markdown
			if got != tc.want {
				t.Errorf("Markdown mismatch\n in:  %q\n got:  %q\n want: %q", tc.in, got, tc.want)
			}
			if strings.ContainsRune(got, '\\') && !strings.ContainsRune(tc.in, '\\') {
				t.Errorf("output %q gained a backslash", got)
			}
		})
	}
}

func resolveNames(l Link) string {
	if l.ID == "aaaaaaaaaaaaaaaa" {
		return "Resolved Name"
	}
	return ""
}

func TestEnrichers(t *testing.T) {
	t.Parallel()
	const (
		jid = "aaaaaaaaaaaaaaaa"
		pid = "bbbbbbbbbbbbbbbb"
		oid = "cccccccccccccccc"
	)
	tests := []struct {
		name  string
		in    string
		want  string
		links []Link
	}{
		{
			"uuid with label",
			"<p>See @UUID[JournalEntry." + oid + "]{the Inn}.</p>",
			"See the Inn.",
			[]Link{{Kind: "JournalEntry", ID: oid}},
		},
		{
			"uuid resolved",
			"<p>See @UUID[JournalEntry." + jid + "].</p>",
			"See Resolved Name.",
			[]Link{{Kind: "JournalEntry", ID: jid}},
		},
		{
			"uuid unresolved gets the placeholder",
			"<p>See @UUID[Actor." + oid + "].</p>",
			"See (link).",
			[]Link{{Kind: "Actor", ID: oid}},
		},
		{
			"uuid page and anchor",
			"<p>@UUID[JournalEntry." + oid + ".JournalEntryPage." + pid + "#some-heading]{Page}</p>",
			"Page",
			[]Link{{Kind: "JournalEntry", ID: oid, PageID: pid}},
		},
		{
			"relative uuid",
			"<p>@UUID[." + pid + "]{Sibling} @UUID[.JournalEntryPage." + pid + "]</p>",
			"Sibling (link)",
			[]Link{{Kind: "JournalEntryPage", PageID: pid}},
		},
		{
			"compendium uuid",
			"<p>@UUID[Compendium.dnd5e.monsters.Actor." + oid + "]{Goblin} @UUID[Compendium.dnd5e.rules." + pid + "]{Rule}</p>",
			"Goblin Rule",
			[]Link{{Kind: "Actor", ID: oid, Compendium: true}, {ID: pid, Compendium: true}},
		},
		{
			"legacy by id and by name",
			"<p>@JournalEntry[" + oid + "]{A} @Actor[Bob the Brave] @Scene[" + jid + "]</p>",
			"A Bob the Brave Resolved Name",
			[]Link{{Kind: "JournalEntry", ID: oid}, {Kind: "Actor", Name: "Bob the Brave"}, {Kind: "Scene", ID: jid}},
		},
		{
			"legacy kinds",
			"<p>@Item[" + oid + "]{i} @RollTable[" + oid + "]{r} @Macro[" + oid + "]{m} @Cards[" + oid + "]{c} @PlaylistSound[Playlist." + pid + ".PlaylistSound." + oid + "]{p}</p>",
			"i r m c p",
			[]Link{{Kind: "Item", ID: oid}, {Kind: "RollTable", ID: oid}, {Kind: "Macro", ID: oid}, {Kind: "Cards", ID: oid}, {Kind: "PlaylistSound", ID: oid}},
		},
		{
			"legacy compendium",
			"<p>@Compendium[dnd5e.spells." + oid + "]{Fireball} @Compendium[dnd5e.spells.Magic Missile]</p>",
			"Fireball Magic Missile",
			[]Link{{ID: oid, Compendium: true}, {Name: "Magic Missile", Compendium: true}},
		},
		{
			"links deduplicate in document order",
			"<p>@UUID[Actor." + oid + "]{a} @UUID[JournalEntry." + oid + "]{b} @UUID[Actor." + oid + "#x]{c}</p>",
			"a b c",
			[]Link{{Kind: "Actor", ID: oid}, {Kind: "JournalEntry", ID: oid}},
		},
		{
			"content-link anchor",
			`<p><a class="content-link" draggable="true" data-uuid="JournalEntry.` + oid + `" data-id="` + oid + `" data-type="JournalEntry"><i class="fas fa-book-open"></i> The Inn</a></p>`,
			"The Inn",
			[]Link{{Kind: "JournalEntry", ID: oid}},
		},
		{
			"content-link anchor without text resolves",
			`<p>x <a class="content-link" data-uuid="Actor.` + jid + `"></a> y</p>`,
			"x Resolved Name y",
			[]Link{{Kind: "Actor", ID: jid}},
		},
		{
			"content-link anchor with only type and id",
			`<p><a class="content-link broken" data-type="Actor" data-id="` + oid + `">Bob</a></p>`,
			"Bob",
			[]Link{{Kind: "Actor", ID: oid}},
		},
		{
			"embed with and without label",
			"<p>a @Embed[JournalEntry." + oid + ".JournalEntryPage." + pid + " inline]{Shown} b @Embed[Actor." + oid + " classes=x] c</p>",
			"a Shown b c",
			[]Link{{Kind: "JournalEntry", ID: oid, PageID: pid}, {Kind: "Actor", ID: oid}},
		},
		{"embed alone leaves nothing", "<p>@Embed[Actor." + oid + "]</p><p>x</p>", "x", []Link{{Kind: "Actor", ID: oid}}},
		{"deferred roll", "<p>Roll [[/r 1d20+5]] or [[/roll 2d6]]{Damage} or [[/gmr 1d4]]</p>", "Roll 1d20+5 or Damage or 1d4", nil},
		{"immediate roll", "<p>[[1d20]] and [[2d6 + 3]]{sum}</p>", "1d20 and sum", nil},
		{"roll with a typed formula", "<p>[[/r 1d6[fire]]]</p>", "1d6[fire]", nil},
		{"system rolls", "<p>[[/check dex]] [[/save ability=con dc=15]] [[/damage 2d6 fire]]{burn} [[/award 50xp]]</p>", "Dexterity DC 15 Constitution burn 50xp", nil},
		{"reference", "<p>&amp;Reference[condition=prone] &amp;Reference[blinded]{Blind}</p>", "prone Blind", nil},
		{"pf2e enrichers", "<p>@Check[type:athletics|dc:15] @Damage[2d6[fire]] @Template[type:cone|distance:30]{30-foot cone} @Localize[PF2E.Some.Key]</p>", "DC 15 Athletics 2d6[fire] 30-foot cone Key", nil},
		{"unknown enricher", "<p>@Foo[bar baz]{Label} @Quux[alpha beta]</p>", "Label alpha beta", nil},
		{"not an enricher", "<p>mail me @home [1] a@b.c [[unclosed @UUID[unclosed</p>", "mail me @home [1] a@b.c [[unclosed @UUID[unclosed", nil},
		{"label markup is neutralized like text", "<p>@UUID[Actor." + oid + "]{*Bob*}</p>", zw + "*" + feff + "Bob*", []Link{{Kind: "Actor", ID: oid}}},
		{"enricher inside emphasis", "<p><b>@UUID[Actor." + oid + "]{Bob}</b></p>", "**Bob**", []Link{{Kind: "Actor", ID: oid}}},
		{"enricher in a table cell", "<table><tr><td>@UUID[Actor." + oid + "]{Bob}</td></tr></table>", "| Bob |\n| --- |", []Link{{Kind: "Actor", ID: oid}}},
		{"enricher untouched in pre", "<pre>@UUID[Actor." + oid + "]{Bob}</pre>", "```\n@UUID[Actor." + oid + "]{Bob}\n```", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FromHTML(tc.in, Options{Resolve: resolveNames})
			if got.Markdown != tc.want {
				t.Errorf("Markdown mismatch\n in:  %q\n got:  %q\n want: %q", tc.in, got.Markdown, tc.want)
			}
			if !slices.Equal(got.Links, tc.links) {
				t.Errorf("Links mismatch\n got:  %+v\n want: %+v", got.Links, tc.links)
			}
		})
	}
}

func TestNilResolveFallsBack(t *testing.T) {
	t.Parallel()
	got := FromHTML("<p>@UUID[Actor.cccccccccccccccc] @Actor[Bob]</p>", Options{})
	if want := "(link) Bob"; got.Markdown != want {
		t.Errorf("Markdown = %q, want %q", got.Markdown, want)
	}
}

func TestSecrets(t *testing.T) {
	t.Parallel()
	const oid = "cccccccccccccccc"
	tests := []struct {
		name    string
		in      string
		want    string
		secrets []string
		links   []Link
	}{
		{
			"unrevealed secret is removed",
			`<p>public</p><section class="secret" id="secret-abc"><p>the <b>butler</b> did it</p><p>really</p></section><p>after</p>`,
			"public\n\nafter",
			[]string{"the **butler** did it\n\nreally"},
			nil,
		},
		{
			"revealed secret stays",
			`<p>public</p><section class="secret revealed"><p>known</p></section>`,
			"public\n\nknown",
			nil,
			nil,
		},
		{
			"one entry per block, links recorded",
			`<section class="secret">one @UUID[Actor.` + oid + `]{Bob}</section><p>mid</p><section class="foo SECRET bar"><ul><li>two</li></ul></section>`,
			"mid",
			[]string{"one Bob", "- two"},
			[]Link{{Kind: "Actor", ID: oid}},
		},
		{
			"nested secret stays inside the outer one",
			`<section class="secret">a<section class="secret">b</section></section>`,
			"",
			[]string{"a\n\nb"},
			nil,
		},
		{
			"empty secret yields nothing",
			`<section class="secret"> <p></p></section>x`,
			"x",
			nil,
			nil,
		},
		{
			"secret in a table cell",
			`<table><tr><td>a<section class="secret">hidden</section></td></tr></table>`,
			"| a |\n| --- |",
			[]string{"hidden"},
			nil,
		},
		{
			"secret in a list item",
			`<ul><li>a<section class="secret">hidden</section></li></ul>`,
			"- a",
			[]string{"hidden"},
			nil,
		},
		{
			"secret in a heading",
			`<h2>a<section class="secret">hidden</section></h2>`,
			"## a",
			[]string{"hidden"},
			nil,
		},
		{
			"other secret-classed elements are not secrets",
			`<div class="secret">visible</div>`,
			"visible",
			nil,
			nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FromHTML(tc.in, Options{})
			if got.Markdown != tc.want {
				t.Errorf("Markdown mismatch\n got:  %q\n want: %q", got.Markdown, tc.want)
			}
			if !slices.Equal(got.Secrets, tc.secrets) {
				t.Errorf("Secrets mismatch\n got:  %q\n want: %q", got.Secrets, tc.secrets)
			}
			if !slices.Equal(got.Links, tc.links) {
				t.Errorf("Links mismatch\n got:  %+v\n want: %+v", got.Links, tc.links)
			}
		})
	}
}

func TestFromMarkdown(t *testing.T) {
	t.Parallel()
	const oid = "cccccccccccccccc"
	in := "# Title\r\n\r\nSee @UUID[JournalEntry." + oid + "]{the Inn} and @Actor[Bob].\n\n- roll [[/r 1d20]]\n- **bold** stays, `code` stays\n\n@Embed[Actor." + oid + "]\n"
	got := FromMarkdown(in, Options{})
	want := "# Title\n\nSee the Inn and Bob.\n\n- roll 1d20\n- **bold** stays, `code` stays"
	if got.Markdown != want {
		t.Errorf("Markdown mismatch\n got:  %q\n want: %q", got.Markdown, want)
	}
	wantLinks := []Link{{Kind: "JournalEntry", ID: oid}, {Kind: "Actor", Name: "Bob"}, {Kind: "Actor", ID: oid}}
	if !slices.Equal(got.Links, wantLinks) {
		t.Errorf("Links = %+v, want %+v", got.Links, wantLinks)
	}
	if len(got.Secrets) != 0 {
		t.Errorf("Secrets = %q, want none", got.Secrets)
	}
	if got := FromMarkdown("a <script>x</script>", Options{}).Markdown; strings.Contains(strings.ToLower(got), "<script") {
		t.Errorf("FromMarkdown kept a script tag: %q", got)
	}
}

// checkOutput asserts the properties every conversion must hold whatever the
// input: it is what the fuzz test and the garbage table both run.
func checkOutput(t *testing.T, in string, r Result) {
	t.Helper()
	for i, s := range append([]string{r.Markdown}, r.Secrets...) {
		if !utf8.ValidString(s) {
			t.Errorf("output %d is not valid UTF-8 for input %q", i, in)
		}
		if strings.Contains(strings.ToLower(s), "<script") {
			t.Errorf("output %d contains <script for input %q: %q", i, in, s)
		}
		if strings.Contains(s, "\n\n\n") {
			t.Errorf("output %d has two blank lines in a row for input %q: %q", i, in, s)
		}
		if s != strings.TrimSpace(s) {
			t.Errorf("output %d is not trimmed for input %q: %q", i, in, s)
		}
		if strings.ContainsAny(s, "\ue000\ue001\ue002\ue003\ue004\ue005") {
			t.Errorf("output %d leaks a sentinel rune for input %q: %q", i, in, s)
		}
		if i > 0 && s == "" {
			t.Errorf("empty secret entry for input %q", in)
		}
	}
	if n := outputBytes(r); n > MaxOutputBytes {
		t.Errorf("%d bytes of output for input %.80q, limit %d", n, in, MaxOutputBytes)
	}
	// Backslashes are never written as escapes — the renderer has none — except
	// `\|` in a table cell. One that was text in the source stays text.
	if got, had := strings.Count(strings.ReplaceAll(r.Markdown, `\|`, ""), `\`), strings.Count(html.UnescapeString(in), `\`); got > had {
		t.Errorf("output has %d backslashes beyond table escapes, input had %d: %q -> %q", got, had, in, r.Markdown)
	}
}

var garbage = []string{
	"<", ">", "<<<<", "</", "</p>", "<p", "<p <p <p", "<a href=", `<a href="http://x`, "<!--", "<!-- --", "<![CDATA[x]]>",
	"<table><td><table><td><table>", "<ul><ul><ul><li><ol>", "</li></ul></table></section>",
	"<pre><pre><pre>", "<b><i><s><code><a href='http://a'>", "<h1><h2><h3><p><li>",
	"\x00\x01\x02", "\xff\xfe\xfd", "<p>\x00</p>", "&#0;&#xD800;&#x110000;&bogus;&", "<svg><p>x</svg>", "<math><mi>x",
	"<select><option>a<table>", "<template><p>x</p></template>", "<textarea><script>x</script>", "<noscript><script>x</script></noscript>",
	"<plaintext><script>", "<xmp><script>a</xmp>", "<title><script>", "<iframe><script>", "<scr<script>ipt>", "&lt;scr<b></b>ipt&gt;",
	"<p>&lt;<span>script</span></p>", "<p>&lt;</p>script", "<pre>&lt;script</pre>", "<code>&lt;script</code>", `<img alt="<script">`,
	`<a href="http://e.com/<script">x</a>`, "<table><tr><td>&lt;script",
	"@UUID[", "@UUID[]", "@UUID[]{}", "@UUID[.]", "@UUID[....]", "@UUID[#a]", "@UUID[Compendium.]", "@[x]", "@Embed[]", "@Embed[ ]{x}",
	"[[", "[[]]", "[[/r]]", "[[/r ]]", "[[]]]{", "[[/]]{}", "&[x]", "&Reference[", "@A[[[[[[[[[[", "@A[" + strings.Repeat("[", 5000),
	strings.Repeat("[[", 5000), strings.Repeat("@UUID[", 5000), strings.Repeat("]]", 5000) + strings.Repeat("[[", 5000),
	strings.Repeat("*a ", 5000), strings.Repeat("_a ", 5000), strings.Repeat("`", 5000) + "a", strings.Repeat("[", 5000) + "x](http://a b",
	strings.Repeat("~~a ", 5000), strings.Repeat("<b>*</b>*", 2000), strings.Repeat("<br>", 5000),
	`<section class="secret">`, `<section class="secret"><section class="secret"><table><td><section class="secret">x`,
	"<ol start='99999999999999999999'><li>a", "<ol start='-5'><li>a", "<ol start='x'><li>a",
	"<table><caption>c</caption><tr><th>a|b\\|c\\</th></tr></table>", "<p>a\\</p>", "&#92", "<table><td>&#92;&#124;",
}

func TestGarbageInputs(t *testing.T) {
	t.Parallel()
	for _, in := range garbage {
		checkOutput(t, in, FromHTML(in, Options{}))
		md := FromMarkdown(in, Options{})
		if strings.Contains(strings.ToLower(md.Markdown), "<script") {
			t.Errorf("FromMarkdown kept <script for %q", in)
		}
	}
}

// TestDeepNesting covers both depth guards: the converter's own cap (the
// parser accepts up to 512 open elements, the walk flattens past 200) and the
// tokenizer fallback for input the parser refuses outright.
func TestDeepNesting(t *testing.T) {
	t.Parallel()
	for _, tag := range []string{"div", "blockquote", "ul><li", "b", "span", "table><tr><td", "section class=\"secret\"", "foo"} {
		for _, depth := range []int{150, 300, 600, 100_000} {
			in := strings.Repeat("<"+tag+">", depth) + "needle" + strings.Repeat("<p>tail</p>", 3)
			r := FromHTML(in, Options{})
			checkOutput(t, tag, r)
			all := r.Markdown + strings.Join(r.Secrets, "\n")
			if depth > maxTags {
				// More markup than one conversion reads: the text behind it
				// is cut off, and the result says so.
				if !r.Truncated || strings.Contains(all, "needle") {
					t.Errorf("%s x %d: Truncated %v, markdown %.80q", tag, depth, r.Truncated, r.Markdown)
				}
				continue
			}
			if r.Truncated {
				t.Errorf("%s x %d: reported as truncated", tag, depth)
			}
			if !strings.Contains(all, "needle") || !strings.Contains(all, "tail") {
				t.Errorf("%s x %d: text lost: markdown %.80q, %d secrets", tag, depth, r.Markdown, len(r.Secrets))
			}
			if strings.HasPrefix(tag, "section") && strings.Contains(r.Markdown, "needle") {
				t.Errorf("%s x %d: secret text leaked into Markdown", tag, depth)
			}
		}
	}
}

// TestSecretSurvivesParserRefusal: when the parser gives up on the document
// (over 512 open elements), the fallback must still keep an unrevealed secret
// out of the player-visible text. It cannot tell where the secret ends, so the
// rest of the document is secret with it.
func TestSecretSurvivesParserRefusal(t *testing.T) {
	t.Parallel()
	in := `<p>public</p><section class="secret"><p>hidden @UUID[Actor.cccccccccccccccc]{Bob}</p><script>x</script></section><p>after</p>` + strings.Repeat("<div>", 600) + "deep"
	r := FromHTML(in, Options{})
	checkOutput(t, "refused", r)
	if r.Markdown != "public" {
		t.Errorf("Markdown = %.200q", r.Markdown)
	}
	if !slices.Equal(r.Secrets, []string{"hidden Bob\nafter\ndeep"}) {
		t.Errorf("Secrets = %q", r.Secrets)
	}
	if !slices.Equal(r.Links, []Link{{Kind: "Actor", ID: "cccccccccccccccc"}}) {
		t.Errorf("Links = %+v", r.Links)
	}
}

// TestLargeInputIsLinear guards the "several MB" requirement against the
// quadratic traps in this package (the neutralizer re-scans lines, enrichers
// look ahead for closers). The inputs are a few hundred kilobytes: linear work
// on them takes milliseconds, and still only seconds under -race with
// coverage on a loaded CI runner, while a quadratic pass over the same input
// takes minutes — so the bound catches a blow-up, not a slow machine.
func TestLargeInputIsLinear(t *testing.T) {
	t.Parallel()
	inputs := map[string]string{
		"paragraphs":    strings.Repeat("<p>Some <b>bold</b> text with a_b and * stars * and [x] @UUID[Actor.cccccccccccccccc]{Bob}.</p>", 4_000),
		"one long line": "<p>" + strings.Repeat("*a _b `c ~~d [e](http://x ", 15_000) + "</p>",
		"open rolls":    strings.Repeat("[[/r 1d20 ", 30_000),
		"open links":    strings.Repeat("@UUID[x ", 40_000),
		"table":         "<table>" + strings.Repeat("<tr><td>a|b</td><td>*c*</td></tr>", 10_000) + "</table>",
		"list":          "<ul>" + strings.Repeat("<li>a <i>b</i></li>", 15_000) + "</ul>",
	}
	for name, in := range inputs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			r := FromHTML(in, Options{})
			if d := time.Since(start); d > 30*time.Second {
				t.Errorf("%d bytes took %v", len(in), d)
			}
			if r.Markdown == "" {
				t.Error("empty output")
			}
			checkOutput(t, name, r)
		})
	}
}

// secretMarker stands inside the secret block the fuzz test appends to every
// input. secretReset ends whatever the input left open that would turn the
// appended tags into something else — an attribute value, a tag, a comment —
// so that the block is markup wherever markup is read at all.
const (
	secretMarker = "XSECRETMARKERX"
	secretReset  = `'">-->`
)

// checkSecretHidden asserts the property that outranks all others: text inside
// an unrevealed secret block is never in Result.Markdown.
func checkSecretHidden(t *testing.T, in string) {
	t.Helper()
	if strings.Contains(in, secretMarker) {
		return
	}
	doc := in + secretReset + `<section class="secret">` + secretMarker + `</section>`
	opts := Options{Resolve: func(l Link) string { return l.Kind }}
	if md := FromHTML(doc, opts).Markdown; strings.Contains(md, secretMarker) {
		t.Errorf("FromHTML put secret text into Markdown for %q: %q", doc, md)
	}
	r := FromMarkdown(doc, opts)
	if strings.Contains(r.Markdown, secretMarker) {
		t.Errorf("FromMarkdown put secret text into Markdown for %q: %q", doc, r.Markdown)
	}
	for i, s := range append([]string{r.Markdown}, r.Secrets...) {
		if !utf8.ValidString(s) && utf8.ValidString(in) {
			t.Errorf("FromMarkdown output %d is not valid UTF-8 for input %q", i, doc)
		}
		if strings.Contains(strings.ToLower(s), "<script") {
			t.Errorf("FromMarkdown output %d contains <script for input %q: %q", i, doc, s)
		}
		if i > 0 && s == "" {
			t.Errorf("FromMarkdown: empty secret entry for input %q", doc)
		}
	}
}

func TestSecretHiddenAfterGarbage(t *testing.T) {
	t.Parallel()
	for _, in := range garbage {
		checkSecretHidden(t, in)
	}
	for _, in := range secretPrefixes {
		checkSecretHidden(t, in)
	}
}

// secretPrefixes are contexts in which a parser reads what follows differently:
// raw text, foreign content, tables, forms, an open Markdown fence.
var secretPrefixes = []string{
	"<select>", "<select><option>", "<textarea>", "<xmp>", "<plaintext>", "<title>", "<noscript>", "<iframe>", "<style>", "<script>",
	"<sCript/>", "<style/>", "<textarea/>", "<video/>", "<select/>", "<svg/>", "<math/>", "<embed>", "<embed/>",
	"<svg>", "<svg><desc>", "<svg><foreignObject><p>", "<math><mi>", "<math><annotation-xml encoding='text/html'>", "<template>",
	"<table>", "<table><tr>", "<table><tr><td>", "<table><caption>", "<table><colgroup>", "<ul><li>", "<pre>", "<code>", "<h1>", "<a href='http://x'>",
	"<object>", "<audio>", "<video>", "<canvas>", "<button>", "<form>", "<frameset>", "</body></html>", "<!--", "<![CDATA[", "<?php",
	"<img alt=\"", "<a title='", "<div ", "<x@y ", "<", "</", "&", "```\n", "`", "    ", "> ", "- ", "@UUID[", "[[", "@Check[x]{",
	`<section class="secret">`, `<section class="secret"><table><td>`, `<section class="secret revealed">`, "<section>",
	strings.Repeat("<div>", 300), strings.Repeat("<div>", 600), strings.Repeat("<b>", 300), strings.Repeat("<table><tr><td>", 100),
}

func FuzzFromHTML(f *testing.F) {
	for _, s := range secretPrefixes {
		if len(s) < 4096 {
			f.Add(s)
		}
	}
	f.Add("# T\n\na <b>b</b> `c`\n\n<section class=\"secret\">\n\ns\n\n</section>\n\n- <i>x</i>\n\n```\n<p>\n```")
	for _, tc := range leakShapes {
		f.Add(tc.in)
	}
	for _, tc := range markdownLeakShapes {
		f.Add(tc.in)
	}
	for _, s := range garbage {
		if len(s) < 4096 {
			f.Add(s)
		}
	}
	f.Add(`<h1>T</h1><p>a <b>b</b> <i>c</i> <a href="https://e.com">d</a></p><ul><li>x<ol><li>y</li></ol></li></ul><table><tr><td>1|2</td></tr></table>`)
	f.Add(`<p>@UUID[JournalEntry.aaaaaaaaaaaaaaaa]{x} [[/r 1d20]] &Reference[prone]</p><section class="secret">s</section><pre>c</pre><blockquote>q</blockquote>`)
	f.Add("<p>*a* _b_ `c` ~~d~~ [e](http://f) # g\n- h\n1. i\n> j\n---\n|k|</p>")
	f.Fuzz(func(t *testing.T, in string) {
		r := FromHTML(in, Options{Resolve: func(l Link) string { return l.Kind + "*_`~[]" }})
		checkOutput(t, in, r)
		if md := FromMarkdown(in, Options{}).Markdown; strings.Contains(strings.ToLower(md), "<script") {
			t.Errorf("FromMarkdown kept <script for %q", in)
		}
		checkSecretHidden(t, in)
	})
}
