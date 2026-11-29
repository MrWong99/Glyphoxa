package htmlmd

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

func TestShortenBlobs(t *testing.T) {
	t.Parallel()
	blob := strings.Repeat("A", 600)
	short := "AAAAAAAA…"
	for _, tc := range []struct{ name, in, want string }{
		{"nothing long", `<p class="a">text</p>`, `<p class="a">text</p>`},
		{"a pasted picture", `<p>a</p><img src="data:image/png;base64,` + blob + `" alt="x"><p>b</p>`, `<p>a</p><img src="data:image/png;base64,` + short + `" alt="x"><p>b</p>`},
		{"single quotes", `<img src='data:image/png;base64,` + blob + `'>`, `<img src='data:image/png;base64,` + short + `'>`},
		{"in text", `<p>see ` + blob + ` there</p>`, `<p>see ` + short + ` there</p>`},
		{"in Markdown text", "![x](data:image/png;base64," + blob + ")\n\ntext", "![x](data:image/png;base64," + short + ")\n\ntext"},
		{"two in one value", `<a href="` + blob + `.` + blob + `">x</a>`, `<a href="` + short + `.` + short + `">x</a>`},
		{"a value over lines", "<img\n SRC = \"" + blob + "\"\n>", "<img\n SRC = \"" + short + "\"\n>"},
		{"data of the page's own", `<a data-uuid="` + blob + `" data-="` + blob + `" DATA-x="` + blob + `" style="background:url(data:x;base64,` + blob + `)">x</a>`,
			`<a data-uuid="` + short + `" data-="` + blob + `" DATA-x="` + short + `" style="background:url(data:x;base64,` + short + `)">x</a>`},
		{"an attribute a parser reads", `<input type="` + blob + `"><annotation-xml encoding="` + blob + `">`, `<input type="` + blob + `"><annotation-xml encoding="` + blob + `">`},
		// What is tag syntax stays, whatever its length.
		{"slashes between attributes", `<section/` + blob + `/class="secret">GM</section>`, `<section/` + blob + `/class="secret">GM</section>`},
		{"an attribute name", `<section data-x/` + blob + `/class="secret">GM</section>`, `<section data-x/` + blob + `/class="secret">GM</section>`},
		{"a value without quotes", `<section data-x=` + blob + `/class=secret>GM</section>`, `<section data-x=` + blob + `/class=secret>GM</section>`},
		{"a tag name", `<x` + blob + ` class="secret">GM`, `<x` + blob + ` class="secret">GM`},
		{"an end tag", `<section class="secret">GM</section ` + blob + `>pub`, `<section class="secret">GM</section ` + blob + `>pub`},
		{"a quote inside a name is no value", `<a b"` + blob + `"=c>`, `<a b"` + blob + `"=c>`},
		{"a comment", `<!-- ` + blob + ` -->`, `<!-- ` + blob + ` -->`},
		{"raw text", `<textarea><section/` + blob + `/class="secret"></textarea>x`, `<textarea><section/` + blob + `/class="secret"></textarea>x`},
		{"after raw text", `<style>` + blob + `</style>` + blob, `<style>` + blob + `</style>` + short},
		{"raw text behind a self-closing tag", `<title/>` + blob + `<section class="secret">`, `<title/>` + blob + `<section class="secret">`},
		{"an unfinished tag", `<p>a</p><img src="` + blob, `<p>a</p><img src="` + blob},
		{"a class", `<section class="secret` + blob + `">x</section>`, `<section class="secret` + blob + `">x</section>`},
		{"a class behind a run", `<section CLASS = "` + blob + ` secret" data-id="` + blob + `">x</section>`, `<section CLASS = "` + blob + ` secret" data-id="` + short + `">x</section>`},
	} {
		if got := ShortenBlobs(tc.in, 512, 8); got != tc.want {
			t.Errorf("%s:\n got:  %.200q\n want: %.200q", tc.name, got, tc.want)
		}
	}
}

// TestShortenBlobsKeepsSecrets: shortening never moves text out of a secret.
// The first three shapes are the ones that did when every base64 run was cut
// wherever it stood: `/` and `=` are tag syntax and base64 characters both, so
// a run reached from the tag name over the class attribute and took it away.
func TestShortenBlobsKeepsSecrets(t *testing.T) {
	t.Parallel()
	blob := strings.Repeat("A", 600)
	for _, in := range []string{
		`<p>a</p><section/` + blob + `/class="secret"><p>` + zz + `</p></section>`,
		`<p>a</p><section data-x/` + blob + `/class="secret"><p>` + zz + `</p></section>`,
		`<p>a</p><section/` + blob + `/class=secret><p>` + zz + `</p></section>`,
		`<p>a</p><section class="secret"><img src="data:image/png;base64,` + blob + `"><p>` + zz + `</p></section>`,
		`<p>a</p><section class="secret" data-x="` + blob + `"><p>` + zz + `</p></section>`,
		`<p>a</p><section class="secret"><svg><title/></svg><img src="` + blob + `"><p>` + zz + `</p></section>`,
		`<p>a</p><math><annotation-xml encoding="application/xhtml+xml" data-x="` + blob + `"><section class="secret"><p>` + zz + `</p></section>`,
		`<p>a</p><section class="` + blob + ` secret"><p>` + zz + `</p></section>`,
		`<p>a</p><section class="secret reveale` + blob + `"><p>` + zz + `</p></section>`,
		`<p>a</p><section class="secret"><p>` + zz + `</p><!-- </section` + blob + `> -->`,
	} {
		for _, minRun := range []int{512, 64, 1} {
			cut := ShortenBlobs(in, minRun, 8)
			for name, r := range map[string]Result{"FromHTML": FromHTML(cut, Options{}), "FromMarkdown": FromMarkdown(cut, Options{})} {
				if strings.Contains(r.Markdown, zz) {
					t.Errorf("%s after ShortenBlobs(%d) shows secret text\n in:  %.120q\n cut: %.120q\n out: %q", name, minRun, in, cut, r.Markdown)
				}
			}
		}
	}
}

// TestShortenBlobsLinear: megabytes of source are one pass, and a source with
// nothing to shorten is returned as it is.
func TestShortenBlobsLinear(t *testing.T) {
	t.Parallel()
	plain := strings.Repeat(`<p class="x">word word</p>`, 1000)
	if got := ShortenBlobs(plain, 512, 8); got != plain {
		t.Error("a source without long runs changed")
	}
	big := `<img src="` + strings.Repeat("A", 8<<20) + `">` + strings.Repeat(`<i data-a="`+strings.Repeat("B", 600)+`">x</i>`, 2000)
	got := ShortenBlobs(big, 512, 8)
	if want := `<img src="AAAAAAAA…">` + strings.Repeat(`<i data-a="BBBBBBBB…">x</i>`, 2000); got != want {
		t.Errorf("got %d bytes, want %d", len(got), len(want))
	}
}

// markupOf lists what a parser acts on in src: every tag with its name and
// its attributes other than the ones ShortenBlobs may cut, every comment, and
// the text of raw-text elements, in order.
func markupOf(src string) []string {
	var out []string
	z := html.NewTokenizer(strings.NewReader(src))
	raw := ""
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return out
		case html.TextToken:
			if raw != "" {
				out = append(out, "raw:"+string(z.Raw()))
			}
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			name, more := z.TagName()
			line := tt.String() + ":" + string(name)
			if tt != html.EndTagToken && raw == "" && rawTextElement[string(name)] {
				raw = string(name)
			} else if tt == html.EndTagToken && string(name) == raw {
				raw = ""
			}
			for more {
				var key, val []byte
				key, val, more = z.TagAttr()
				if dataAttr(string(key)) {
					val = nil
				}
				line += " " + string(key) + "=" + string(val)
			}
			out = append(out, line)
		default:
			out = append(out, tt.String()+":"+string(z.Raw()))
		}
	}
}

// FuzzShortenBlobs holds ShortenBlobs to what it promises, at a run length
// short enough for random text to have runs: the markup of the result is the
// markup of the source, tag for tag, and shortening again changes nothing.
func FuzzShortenBlobs(f *testing.F) {
	blob := strings.Repeat("A", 40)
	for _, seed := range []string{
		`<section/` + blob + `/class="secret">GM</section>`, `<img src="data:image/png;base64,` + blob + `">` + blob,
		`<title/>` + blob + `<section class=secret>`, `<math><annotation-xml encoding="application/xhtml+xml">`,
		`<a b"` + blob + `"=c data-x='` + blob + `' class="secret` + blob + `">`, `<!-- ` + blob + ` --><textarea>` + blob + `</textarea>` + blob,
		`<img src=` + blob + ` alt="` + blob + `" SRC = "` + blob + `"`, "<p>" + blob + "</p\n" + blob + ">" + blob,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, src string) {
		cut := shortenBlobs(src, 12, 4)
		if len(cut) > len(src) {
			t.Errorf("longer than the source: %q -> %q", src, cut)
		}
		if again := shortenBlobs(cut, 12, 4); again != cut {
			t.Errorf("not stable: %q -> %q -> %q", src, cut, again)
		}
		if before, after := markupOf(src), markupOf(cut); !slices.Equal(before, after) {
			t.Errorf("markup changed\n src: %q\n cut: %q\n before: %q\n after:  %q", src, cut, before, after)
		}
	})
}
