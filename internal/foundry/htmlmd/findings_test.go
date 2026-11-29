package htmlmd

import (
	"slices"
	"strings"
	"testing"
)

// feff is the guard the neutralizer puts behind a literal `*`, `_` or `~` that
// would otherwise open emphasis: JavaScript's \s matches it, so the renderer's
// opener patterns refuse the marker, and it has no width.
const feff = string(rune(0xFEFF))

// TestFromMarkdownSecrets: a Markdown-format page can only mark a secret with
// raw HTML, and that text must never reach the player-visible Markdown.
func TestFromMarkdownSecrets(t *testing.T) {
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
			"html inside the section",
			"The mayor is kind.\n\n<section class=\"secret\">\n<p>The mayor is the CULT LEADER.</p>\n</section>",
			"The mayor is kind.",
			[]string{"The mayor is the CULT LEADER."},
			nil,
		},
		{
			"markdown inside the section, text after it",
			"Public.\n\n<section class=\"secret\" id=\"secret-abc\">\n\nThe miller is the **murderer**.\n\n</section>\n\nAfter.",
			"Public.\n\nAfter.",
			[]string{"The miller is the **murderer**."},
			nil,
		},
		{
			"revealed section stays, without its tags",
			"A\n\n<section class=\"secret revealed\">\n\nKnown.\n\n</section>",
			"A\n\nKnown.",
			nil,
			nil,
		},
		{
			"unclosed section is secret to the end of the page",
			"A\n\n<section class='secret'>hidden\n\nmore",
			"A",
			[]string{"hidden\n\nmore"},
			nil,
		},
		{
			"attribute variants",
			"a\n\n<SECTION id=x CLASS=secret>one</SECTION>\n\nb\n\n<section data-x=\"1\" class=\"foo SECRET bar\">two</section>\n\nc",
			"a\n\nb\n\nc",
			[]string{"one", "two"},
			nil,
		},
		{
			"self-closed start tag still opens",
			"a\n\n<section class=\"secret\"/>hidden</section>\n\nb",
			"a\n\nb",
			[]string{"hidden"},
			nil,
		},
		{
			"nested section belongs to the outer secret",
			"<section class=\"secret\">a<section>b</section>c</section>d",
			"d",
			[]string{"a\n\nb\n\nc"},
			nil,
		},
		{
			"links and enrichers inside the secret",
			"x @Actor[Ann]\n\n<section class=\"secret\">see @UUID[Actor." + oid + "]{Bob}</section>",
			"x Ann",
			[]string{"see Bob"},
			[]Link{{Kind: "Actor", Name: "Ann"}, {Kind: "Actor", ID: oid}},
		},
		{
			"empty secret yields nothing",
			"a\n\n<section class=\"secret\"> \n </section>\n\nb",
			"a\n\nb",
			nil,
			nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FromMarkdown(tc.in, Options{})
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

// TestFromMarkdownSecretFailsClosed: where a secret's end cannot be matched the
// way a browser would match it, the rest of the page stays out of the Markdown.
func TestFromMarkdownSecretFailsClosed(t *testing.T) {
	t.Parallel()
	const needle = "STILLSECRET"
	for _, in := range []string{
		// A </section> inside a table cell is ignored by an HTML parser.
		"<section class=\"secret\"><table><tr><td></section>" + needle + "</td></tr></table></section>after",
		// A dropped element inside a secret: its end tag is not trustworthy.
		"<section class=\"secret\">a<svg><desc><p></svg></section>" + needle,
		"<section class=\"secret\"><canvas><section></canvas>A</section>" + needle + "</section>C",
		// A secret opening inside a skipped element.
		"<svg><p><section class=\"secret\">A</svg>" + needle + "</section>C",
		"<noscript><section class=\"secret\">A</noscript>" + needle + "</section>",
		"<section class=\"secret\">" + needle,
		"```\n<section class=\"secret\">" + needle + "\n```",
		"<section class=\"secret\"><section>" + needle + "</section>" + needle,
	} {
		got := FromMarkdown(in, Options{})
		if strings.Contains(got.Markdown, needle) {
			t.Errorf("secret text in Markdown for %q: %q", in, got.Markdown)
		}
	}
}

// TestFromMarkdownHTML: the renderer shows raw HTML as literal text, so the
// tags of a Markdown page are converted or dropped; Markdown passes through.
func TestFromMarkdownHTML(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, in, want string }{
		{"markdown passes through", "# T\n\n- a\n- **b** `c`\n\n> q\n\n| x | y |\n| --- | --- |", "# T\n\n- a\n- **b** `c`\n\n> q\n\n| x | y |\n| --- | --- |"},
		{"inline tags", "a <b>bold</b> and <em>it</em> <s>gone</s> <code>x</code><br>\nnext", "a **bold** and *it* ~~gone~~ `x`\nnext"},
		{"marker hugs the text", "a<b> bold </b>c <i></i>d", "a **bold** c d"},
		{"blocks", "<div class=\"x\">\n<p>one</p>\n<p>two</p>\n</div>\n\nthree", "one\n\ntwo\n\nthree"},
		{"heading", "<h2>Title</h2>text", "## Title\n\ntext"},
		{"empty heading", "<h2></h2>text", "text"},
		{"list", "<ul>\n<li>a</li>\n<li><p>b</p></li>\n</ul>\n<ol><li>x</li><li>y</li></ol>", "- a\n- b\n\n1. x\n2. y"},
		{"links", `<a href="https://e.com/x">site</a> <a href="/rel">rel</a> <a href="http://e.com"></a>`, "[site](https://e.com/x) rel [http://e.com](http://e.com)"},
		{"image keeps its alt", `<img src="x.png" alt="A map"> <img src="y.png">`, "A map"},
		{"comment and script dropped", "x<!-- c -->y<script>alert(1)</script>z<style>p{}</style>", "xyz"},
		{"rule and pre", "a<hr>b<pre>c\n  d</pre>e", "a\n\n---\n\nb\n\n```\nc\n  d\n```\n\ne"},
		{"table text survives", "<table><tr><td>a</td><td>b</td></tr><tr><td>c</td></tr></table>", "a b\nc"},
		{"autolinks", "<https://e.com/a> and <a@b.c>", "[https://e.com/a](https://e.com/a) and a@b.c"},
		{"prose angle brackets and entities", "a < b and 5 > 3 &amp; AT&T &lt;x&gt; &copy; &bogus; 1<2", "a < b and 5 > 3 & AT&T <x> © &bogus; 1<2"},
		{"unknown tags vanish", "<span style=\"x\">a</span> <u>b</u> <foo-bar>c</foo-bar>", "a b c"},
		{"content link", `<a class="content-link" data-uuid="Actor.cccccccccccccccc">Bob</a>`, "Bob"},
		{"enrichers still apply", "roll [[/r 1d20]] <b>@Actor[Bob]</b>", "roll 1d20 **Bob**"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FromMarkdown(tc.in, Options{})
			if got.Markdown != tc.want {
				t.Errorf("Markdown mismatch\n in:   %q\n got:  %q\n want: %q", tc.in, got.Markdown, tc.want)
			}
			if len(got.Secrets) != 0 {
				t.Errorf("unexpected secrets %q", got.Secrets)
			}
		})
	}
}

// TestTokenizerFallbackFailsClosed: on the path for input the parser refuses,
// everything after an unrevealed secret start tag is secret — the tokenizer
// cannot tell which </section> a parser would honor.
func TestTokenizerFallbackFailsClosed(t *testing.T) {
	t.Parallel()
	deep := "<p>x</p>" + strings.Repeat("<div>", 600)
	for name, tail := range map[string]string{
		"stray end tag in a table cell": `<section class="secret"><table><tr><td></section>STILL SECRET</td></tr></table></section>`,
		"self-closed start tag":         `<section class="secret"/>STILL SECRET</section>`,
		"upper case":                    `<SECTION CLASS="secret">STILL SECRET`,
		"inside a skipped element":      `<svg><p><section class="secret">a</svg>STILL SECRET</section>`,
		"inside raw text":               `<noscript><section class="secret">a</noscript>STILL SECRET</section>`,
	} {
		r := FromHTML(deep+tail, Options{})
		checkOutput(t, name, r)
		if strings.Contains(r.Markdown, "STILL SECRET") {
			t.Errorf("%s: secret text in Markdown %q", name, r.Markdown)
		}
		if !strings.Contains(r.Markdown, "x") {
			t.Errorf("%s: public text lost: %q", name, r.Markdown)
		}
		if name != "inside raw text" && !strings.Contains(strings.Join(r.Secrets, "\n"), "STILL SECRET") {
			t.Errorf("%s: secret text not in Secrets %q", name, r.Secrets)
		}
	}
	// A revealed secret stays public on this path too.
	r := FromHTML(deep+`<section class="secret revealed">known</section>`, Options{})
	if !strings.Contains(r.Markdown, "known") || len(r.Secrets) != 0 {
		t.Errorf("revealed: Markdown %q Secrets %q", r.Markdown, r.Secrets)
	}
}

// TestSecretBelowDepthCap: a secret nested deeper than the walk recurses is
// reached by the flattening loop, which must keep it apart all the same.
// FromHTML reads text nested that deep by token, where a secret runs to the
// end of the text.
func TestSecretBelowDepthCap(t *testing.T) {
	t.Parallel()
	for _, tag := range []string{"div", "b", "span", "blockquote"} {
		in := "<p>public</p>" + strings.Repeat("<"+tag+">", 300) + `shallow<section class="secret"><p>needle</p></section>tail`
		byToken := FromHTML(in, Options{})
		checkOutput(t, tag, byToken)
		if got := strings.Join(byToken.Secrets, "|"); strings.Contains(byToken.Markdown, "needle") || !strings.Contains(got, "needle") {
			t.Errorf("%s by token: Markdown %.120q, Secrets %q", tag, byToken.Markdown, got)
		}
		for _, want := range []string{"public", "shallow"} {
			if !strings.Contains(byToken.Markdown, want) {
				t.Errorf("%s by token: %q lost from Markdown %.120q", tag, want, byToken.Markdown)
			}
		}
		r := treeOnly(in)
		checkOutput(t, tag, r)
		if strings.Contains(r.Markdown, "needle") {
			t.Errorf("%s: secret text leaked into Markdown %.120q", tag, r.Markdown)
		}
		if !slices.Equal(r.Secrets, []string{"needle"}) {
			t.Errorf("%s: Secrets = %q", tag, r.Secrets)
		}
		for _, want := range []string{"public", "shallow", "tail"} {
			if !strings.Contains(r.Markdown, want) {
				t.Errorf("%s: %q lost from Markdown %.120q", tag, want, r.Markdown)
			}
		}
	}
}

// TestSystemEnrichers: the unlabelled dnd5e and pf2e enrichers keep what a
// reader needs (DC, skill, distance, damage, the whole reference) and never
// the syntax.
func TestSystemEnrichers(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{
			"The trap deals @Damage[4d6[piercing]] damage (@Check[type:reflex|dc:24|basic:true] save) in a @Template[type:line|distance:60]. Disable @Check[type:thievery|dc:26] (expert).",
			"The trap deals 4d6[piercing] damage (DC 24 basic Reflex save) in a 60-foot line. Disable DC 26 Thievery (expert).",
		},
		{"@Check[fortitude|dc:22|basic]", "DC 22 basic Fortitude"},
		{"@Check[type:athletics|dc:15|traits:action:long-jump|name:Leap]", "DC 15 Athletics"},
		{"@Check[type:perception|dc:resolve(@actor.level+10)]", "Perception"},
		{"@Check[type:flat|dc:5]", "DC 5 Flat"},
		{"@Check[type:arcana,occultism|dc:20]", "DC 20 Arcana or Occultism"},
		{"@Check[will]", "Will"},
		{"@Check[ability=dex dc=12]", "DC 12 Dexterity"},
		{"@Template[type:cone|distance:30]", "30-foot cone"},
		{"@Template[emanation|distance:10|traits:aura]", "10-foot emanation"},
		{"@Template[type:burst]", "burst"},
		{"@Damage[(2d6+4)[fire],1d6[bleed]|options:area-damage]", "(2d6+4)[fire],1d6[bleed]"},
		{"@Damage[(2d6 + 4)[fire]]", "(2d6 + 4)[fire]"},
		{"&amp;Reference[Difficult Terrain]", "Difficult Terrain"},
		{"&amp;Reference[rule=\"Difficult Terrain\"]", "Difficult Terrain"},
		{"&amp;Reference[condition=prone apply=false]", "prone"},
		{"&amp;Reference[blinded]", "blinded"},
		{"@Localize[PF2E.NPC.Abilities.Glossary.AttackOfOpportunity]", "Attack Of Opportunity"},
		{"The [[lookup @name lowercase]] makes two attacks", "The creature makes two attacks"},
		{"[[lookup @name]] bites", "Creature bites"},
		{"x [[lookup @abilities.str.mod]] y", "x y"},
		{"[[/damage formula=2d6 type=fire average=true]]", "2d6 fire"},
		{"[[/damage 2d6 fire]]", "2d6 fire"},
		{"[[/damage 1d8+3 slashing average]]", "1d8+3 slashing"},
		{"[[/heal 2d4+2 format=long]]", "2d4+2"},
		{"[[/save ability=str dc=15 format=long]]", "DC 15 Strength saving throw"},
		{"must make a [[/save dex 13]]", "must make a DC 13 Dexterity"},
		{"[[/save dexterity]]", "Dexterity"},
		{"[[/check ability=dex skill=acr dc=15]]", "DC 15 Dexterity (Acrobatics)"},
		{"[[/check dex acr 15 format=long]]", "DC 15 Dexterity (Acrobatics) check"},
		{"[[/check dex]]", "Dexterity"},
		{"[[/skill ste]]", "Stealth"},
		{"[[/check skill=prc passive=true]]", "passive Perception"},
		{"[[/tool tool=thief ability=dex dc=20]]", "DC 20 Dexterity (Thief)"},
		{"[[/award 50xp 10gp]]", "50xp 10gp"},
		{"[[/concentration dc=15]]", "DC 15"},
		{"@Quux[alpha beta]", "alpha beta"},
		{"@Foo[a=1|flag:true|b:two words]", "1 two words"},
		{"@Foo[\"quoted value\" other]", "quoted value other"},
	}
	for _, tc := range tests {
		got := FromHTML("<p>"+tc.in+"</p>", Options{}).Markdown
		if got != tc.want {
			t.Errorf("FromHTML(%q)\n got:  %q\n want: %q", tc.in, got, tc.want)
		}
		for _, raw := range []string{"[[", "]]", "@Check", "@Template", "@Damage", "Reference[", "lookup", "=", "|", "true", "format", "type:", "dc:"} {
			if strings.Contains(got, raw) {
				t.Errorf("FromHTML(%q) = %q leaks %q", tc.in, got, raw)
			}
		}
	}
}

// TestProseKeepsItsCharacters: literal markup characters in ordinary prose are
// never swapped for lookalikes — a German gender star stays an asterisk — and
// the renderer still formats nothing in the line.
func TestProseKeepsItsCharacters(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"Die Bürger*innen und Abenteurer*innen treffen die Spielleiter*innen. Alle Spieler*innen würfeln.",
		"Use *asterisks* for emphasis, 2 * 3 * 4 = 24 and 5*3 = 15.",
		"Spieler*innen",
		"my_var and _private_ and __init__ here",
		"about ~~5 gp~~ or ~3",
		"* * *x* *",
	} {
		got := FromHTML("<p>"+text+"</p>", Options{}).Markdown
		if strings.ContainsAny(got, string(phSafe[:])) {
			t.Errorf("lookalike in %q", got)
		}
		if plain := strings.TrimPrefix(strings.ReplaceAll(got, feff, ""), zw); plain != text {
			t.Errorf("text changed\n got:  %q\n want: %q", plain, text)
		}
		if spans := inlineSpans([]rune(got)); len(spans) != 0 {
			t.Errorf("renderer would format %q: %+v", got, spans)
		}
	}
	// One star alone needs nothing at all.
	if got := FromHTML("<p>Alle Spieler*innen würfeln.</p>", Options{}).Markdown; got != "Alle Spieler*innen würfeln." {
		t.Errorf("single star: %q", got)
	}
	// The guard is only spent where an opener has something to pair with.
	if got, want := FromHTML("<p>Bürger*innen und Spieler*innen</p>", Options{}).Markdown, "Bürger*"+feff+"innen und Spieler*innen"; got != want {
		t.Errorf("guards: got %q want %q", got, want)
	}
}

func TestLayoutTableUnwrapped(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, in, want string }{
		{
			"one-row layout table",
			`<table><tbody><tr><td><h3>Left</h3><p>Para one.</p><ul><li>item a</li><li>item b</li></ul></td><td><img src="x.webp" alt=""></td></tr></tbody></table>`,
			"### Left\n\nPara one.\n\n- item a\n- item b",
		},
		{
			"one row, several paragraphs in a cell",
			`<table><tr><td><p>a</p><p>b</p></td><td><p>c</p></td></tr></table>`,
			"a\n\nb\n\nc",
		},
		{
			"block content in a later row",
			`<table><caption>Cap</caption><tr><td>a</td></tr><tr><td><ul><li>x</li></ul></td></tr></table>`,
			"Cap\n\na\n\n- x",
		},
		{
			"data table with paragraph-wrapped cells stays a table",
			`<table><tr><th><p>Name</p></th><th><p>HP</p></th></tr><tr><td><p>Orc</p><p>big</p></td><td><p>15</p></td></tr></table>`,
			"| Name | HP |\n| --- | --- |\n| Orc big | 15 |",
		},
		{
			"secret in a layout cell",
			`<table><tr><td><h3>T</h3><section class="secret">hidden</section></td></tr></table>`,
			"### T",
		},
	}
	for _, tc := range tests {
		got := FromHTML(tc.in, Options{})
		if got.Markdown != tc.want {
			t.Errorf("%s\n got:  %q\n want: %q", tc.name, got.Markdown, tc.want)
		}
	}
	if s := FromHTML(tests[4].in, Options{}).Secrets; !slices.Equal(s, []string{"hidden"}) {
		t.Errorf("Secrets = %q", s)
	}
}

// TestTaskLookalikeGuarded: the renderer reads "[ ] " / "[x] " at the start of
// a list item as a checkbox and drops the characters.
func TestTaskLookalikeGuarded(t *testing.T) {
	t.Parallel()
	tests := []struct{ in, want string }{
		{"<ul><li>[X] marks the spot</li><li>[ ] [ ] [ ] Death saves</li><li>[x]</li><li>[y] no</li><li>a [x] b</li></ul>", "- " + zw + "[X] marks the spot\n- " + zw + "[ ] [ ] [ ] Death saves\n- [x]\n- [y] no\n- a [x] b"},
		{"<ol><li>[x] done</li></ol>", "1. " + zw + "[x] done"},
		{"<ul><li><p>[ ] open</p><p>[x] not first</p></li></ul>", "- " + zw + "[ ] open\n\n  [x] not first"},
		{"<ul><li>1<ul><li>2<ul><li>3<ul><li>4<ul><li>[x] deep</li></ul></li></ul></li></ul></li></ul></li></ul>", "- 1\n  - 2\n    - 3\n      - 4\n      - " + zw + "[x] deep"},
	}
	for _, tc := range tests {
		if got := FromHTML(tc.in, Options{}).Markdown; got != tc.want {
			t.Errorf("FromHTML(%q)\n got:  %q\n want: %q", tc.in, got, tc.want)
		}
	}
}

// TestCompendiumLinkByName: a compendium UUID that ends in a name rather than
// an id reads as that name.
func TestCompendiumLinkByName(t *testing.T) {
	t.Parallel()
	const oid = "cccccccccccccccc"
	got := FromHTML("<p>it casts @UUID[Compendium.pf2e.spells-srd.Item.Fireball] and @UUID[Compendium.pf2e.spells-srd.Item."+oid+"] and @UUID[Compendium.dnd5e.rules.Mr. X]</p>", Options{})
	if want := "it casts Fireball and (link) and Mr. X"; got.Markdown != want {
		t.Errorf("Markdown = %q, want %q", got.Markdown, want)
	}
	want := []Link{{Kind: "Item", Name: "Fireball", Compendium: true}, {Kind: "Item", ID: oid, Compendium: true}, {Name: "Mr. X", Compendium: true}}
	if !slices.Equal(got.Links, want) {
		t.Errorf("Links = %+v, want %+v", got.Links, want)
	}
}
