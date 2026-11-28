package foundry_test

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// The attacks are uploads built to cost as much as the caps allow, kept from
// the review that broke the import's memory and time contract four ways. Each
// goes through ConvertUpload at the default limits and has to stay inside the
// contract of one import:
//
//   - memory: what the request adds to the heap, the upload included, stays
//     under memoryContract (the web pod has 512 MiB);
//   - text: the bundle that comes back carries at most foundry.MaxTextBytes;
//   - time: it is done within timeContract of CPU, because the request holds
//     the process-wide import slot.
//
// TestAttacks runs them all scaled down, each against a bound of its own that
// a regression of its kind breaks. TestAttacksFullScale runs them at the real
// sizes against the contract; it allocates hundreds of megabytes per attack
// and is run by hand, best one attack per process:
//
//	FOUNDRY_FULL_SCALE=1 go test -run 'TestAttacksFullScale/level-dup-mid$' -v ./internal/foundry/
const timeContract = 10 * time.Second

type attack struct {
	name string
	// build makes the upload; full says at the real size. file is the name
	// it is uploaded under, "world.zip" unless said.
	build func(t testing.TB, full bool) []byte
	file  string
	// loose are files uploaded beside it, each on its own.
	loose func(t testing.TB, full bool) []bundle.Upload
	// refused is the code of the refusal an attack ends in, at either size
	// ("" for one that converts) — or, when fullRefused is set, at the real
	// size only.
	refused     string
	fullRefused bool
	// tooLarge: it is refused as too large by the reader, at either size: an
	// error that is bundle.ErrTooLarge and has no code.
	tooLarge bool
	// dropsLinks: at the real size it makes more Edges than an import takes.
	dropsLinks bool
	// ignored is how many files of it the reader is to leave unread, at
	// either size: the import says so in a notice.
	ignored int
	// prompt: given 20 ms it is over within promptly, converted or refused as
	// too slow. For the uploads that once kept the reader busy in one step
	// that looked at no clock.
	prompt bool
	// quickMiB and quickTime bound the scaled-down run: what the request may
	// add to the heap, upload included, and how long it may take. They sit
	// at about twice what the run measures, far below what the defect cost.
	quickMiB  int
	quickTime time.Duration
}

// listedPage is a LevelDB world of journals that each list one embedded page
// many times: the reader charged the list and shared the text, so 24 MiB of
// budget bought eighty thousand copies of a page, which the converter then
// converted, joined and kept one by one.
func listedPage(html string, listings, journals int, compact bool, padTo int) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n, pad := journals, padTo
		if !full {
			n, pad = max(journals/10, 1), 0
		}
		refs := make([]string, listings)
		for i := range refs {
			refs[i] = "p"
		}
		files := levelDB(t, compact, func(put func(key string, doc obj)) {
			for j := range n {
				id := fmt.Sprintf("j%015d", j)
				put("!journal!"+id, obj{"_id": id, "name": "J", "pages": refs, "ownership": obj{"default": 2}})
				put("!journal.pages!"+id+".p", page("p", "P", html))
			}
		})
		z := newZip(t)
		for name, data := range files {
			z.add("world/data/journal/"+name, data, zip.Deflate)
		}
		z.pad(pad)
		return z.bytes()
	}
}

// levelDB writes a LevelDB directory with goleveldb and returns its files;
// compact says whether the log is compacted into a table, as in a world that
// has been open for a while, or left as the log of one freshly saved.
func levelDB(t testing.TB, compact bool, fill func(put func(key string, doc obj))) map[string][]byte {
	t.Helper()
	dir := t.TempDir()
	db, err := leveldb.OpenFile(dir, &opt.Options{WriteBuffer: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	fill(func(key string, doc obj) {
		if err := db.Put([]byte(key), marshal(t, doc), nil); err != nil {
			t.Fatal(err)
		}
	})
	if compact {
		if err := db.CompactRange(util.Range{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = data
	}
	return files
}

const (
	linkedActor = "aaaaaaaaaaaaaaaa"
	// denseBytes is the length of a page that is all markup: the converter
	// reads half a megabyte of one text.
	denseBytes = 500 << 10
	// padded is the size the padded attacks are filled up to.
	padded = int(foundry.MaxUploadBytes) - 1<<20
)

// linkNames is journals of unlabelled links to an actor with the longest name
// there is: thirty bytes that show eight hundred, so half a megabyte of
// source came out at thirteen, and the entry kept a slice of it.
func linkNames(journals, pagesEach, ownership, padTo int) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n, pad := journals, padTo
		if !full {
			n, pad = max(journals/8, 1), 0
		}
		z := newZip(t)
		z.add("d/actor.json", marshal(t, actor(linkedActor, longName, "npc", ownership,
			obj{"details": obj{"biography": obj{"value": "<p>bio</p>"}}})), zip.Deflate)
		for i := range n {
			var pages []obj
			for k := range pagesEach {
				if !full && k == 6 {
					break
				}
				pages = append(pages, page(fmt.Sprintf("p%d", k), "P",
					fmt.Sprintf("<p>%d.%d</p>", i, k)+strings.Repeat("@UUID[Actor."+linkedActor+"] ", denseBytes/30)))
			}
			z.add(fmt.Sprintf("d/j%03d.json", i), marshal(t, journal(fmt.Sprintf("j%015d", i), "J", ownership, pages...)), zip.Deflate)
		}
		z.pad(pad)
		return z.bytes()
	}
}

// densePages is journals of one page each, all markup: unit repeated to half
// a megabyte. linked starts each with an unlabelled link to the next journal;
// withheld makes that a link to a GM-private one, whose name the body may not
// show, so that every body is converted a second time.
func densePages(z *zipBuilder, t testing.TB, unit string, journals int, linked, withheld bool) {
	if withheld {
		z.add("d/private.json", marshal(t, journal("jprivate00000000", "The Hidden Hand", fvtt.OwnershipNone,
			page("p", "P", "<p>Theirs.</p>"))), zip.Deflate)
	}
	for i := range journals {
		head := fmt.Sprintf("<p>%d</p>", i)
		switch {
		case withheld:
			head = fmt.Sprintf("<p>%d @UUID[JournalEntry.jprivate00000000]</p>", i)
		case linked:
			head = fmt.Sprintf("<p>%d @UUID[JournalEntry.j%015d]</p>", i, (i+1)%journals)
		}
		z.add(fmt.Sprintf("d/j%03d.json", i), marshal(t, journal(fmt.Sprintf("j%015d", i), "J", fvtt.OwnershipObserver,
			page("p", "P", head+strings.Repeat(unit, denseBytes/len(unit))))), zip.Deflate)
	}
}

// combined is the worst shape there is for memory: eight scenes with pictures
// of the largest size (the first is in the upload byte for byte and takes the
// whole image budget, the others are zeros that inflate to 32 MiB each when
// asked for), forty-four journals of dense markup that are each converted
// twice, and padding up to the upload cap. With `a<br>` for markup it held;
// with emphasis it came to 510 MiB.
func combined(unit string) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		images, journals, size := 8, 44, padded
		if !full {
			images, journals, size = 3, 4, int(foundry.MaxUploadBytes)/2
		}
		z := newZip(t)
		for i := range images {
			src := fmt.Sprintf("maps/level%02d.png", i)
			z.add(fmt.Sprintf("d/s%03d.json", i), marshal(t, scene(fmt.Sprintf("s%015d", i), "S", src, fvtt.OwnershipObserver,
				note("n", "", "Spot", 2000, 2000))), zip.Deflate)
			img := bigPNG(int(fvtt.MaxAssetBytes))
			if i == 0 {
				copy(img[8:], noise(1, len(img)-8))
				z.add(src, img, zip.Store)
			} else {
				z.add(src, img, zip.Deflate)
			}
		}
		densePages(z, t, unit, journals, true, true)
		z.pad(size)
		return z.bytes()
	}
}

// dense is forty-four journals of dense markup and nothing else: a few
// kilobytes of upload. With inline rolls for markup it held the import slot
// for forty-one seconds.
func dense(unit string, withheld bool) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		journals := 44
		if !full {
			journals = 6
			if raceEnabled {
				journals = 2
			}
		}
		z := newZip(t)
		densePages(z, t, unit, journals, true, withheld)
		return z.bytes()
	}
}

// folderChain is folders inside one another, with long names, and journals in
// the innermost. Thirty-two deep with twelve thousand journals, more than one
// import takes, walking the chain for every one of them cost twelve seconds
// before the upload was refused; twenty folders with names of a megabyte
// cost 2.8 GiB until the reader cut such names short.
func folderChain(folders, journals, nameBytes int) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n := journals
		if !full {
			n = journals / 4
		}
		var docs []obj
		parent := ""
		for i := range folders {
			id := fmt.Sprintf("f%015d", i)
			docs = append(docs, folder(id, fmt.Sprintf("%02d ", i)+strings.Repeat("n", nameBytes), parent))
			parent = id
		}
		for i := range n {
			j := journal(fmt.Sprintf("j%015d", i), "J", fvtt.OwnershipObserver, page("p", "P", "<p>x</p>"))
			j["folder"] = parent
			docs = append(docs, j)
		}
		// A file each: together the folders are past what one document may be.
		z := newZip(t)
		for i, d := range docs {
			z.add(fmt.Sprintf("d/%05d.json", i), marshal(t, d), zip.Deflate)
		}
		return z.bytes()
	}
}

// sceneLevels is one scene with an id of eight megabytes and three hundred
// levels that share one picture: every level's Map ref was built from the id.
func sceneLevels(t testing.TB, _ bool) []byte {
	srcs := make([]string, 300)
	for i := range srcs {
		srcs[i] = "maps/a.png"
	}
	s := levelScene("s", srcs...)
	s["_id"] = strings.Repeat("s", 8<<20)
	z := newZip(t)
	z.add("d/scene.json", marshal(t, s), zip.Deflate)
	z.add("maps/a.png", bigPNG(1<<10), zip.Deflate)
	return z.bytes()
}

const mixedUnit = "*a* _b_ **c** ~~d~~ `e` [f](g) # "

// deepRules and deepParagraphs are one page each of tags inside twenty-four
// open elements, two kilobytes long.
var (
	deepRules      = strings.Repeat("<blockquote>", 24) + strings.Repeat("a<hr>", 350)
	deepParagraphs = strings.Repeat("<div>", 24) + strings.Repeat("a</p>", 380)
)

// overWork is the refusal of an upload whose text is more work to convert
// than one import does (see foundry.MaxWork): at the real size, megabytes of
// marker characters converted twice. It shares its code with the text budget.
const overWork = "foundry_too_much_text"

// The attacks of the second review. What the first set had in common was
// size: megabytes of something. These are small — the first is 148 KB — and
// cost by count: thousands of short texts, each of which the converter did
// more work for than its length said, or millions of links, each kept.

const hiddenJournal = "hhhhhhhhhhhhhhhh"

// soup is journals of many short pages of marker characters: every page a
// conversion of its own, and each used to restore its markers in a time that
// grew with the square of the line. Two journals of 4000 pages of 2 KiB held
// the import slot for a minute and fifty-five seconds. withheld starts every
// journal with a link to a GM-private one, so each page is converted twice.
func soup(unit string, journals, pages, size int, withheld bool) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n := pages
		if !full {
			n = pages / 20
			if raceEnabled {
				n = pages / 100
			}
		}
		z := newZip(t)
		z.add("d/hidden.json", marshal(t, journal(hiddenJournal, "Hidden", fvtt.OwnershipNone, page("p", "P", "<p>x</p>"))), zip.Deflate)
		body := strings.Repeat(unit, size/len(unit))
		for j := range journals {
			z.add(fmt.Sprintf("d/j%05d.json", j), marshal(t, journal(fmt.Sprintf("j%015d", j), "J", fvtt.OwnershipObserver,
				soupPages(n, "P", body, withheld)...)), zip.Deflate)
		}
		return z.bytes()
	}
}

// soupPages is n pages of one text; withheld starts the first with a link
// whose name the body may not show.
func soupPages(n int, name, body string, withheld bool) []obj {
	pages := make([]obj, n)
	for p := range pages {
		html := body
		if p == 0 && withheld {
			html = "@UUID[JournalEntry." + hiddenJournal + "] " + html
		}
		pages[p] = page(fmt.Sprintf("p%d", p), name, html)
	}
	return pages
}

// yamlSoup is the same pages as YAML journals, each as long as the reader
// takes one YAML document. It was one journal of twelve kilobytes once, a page
// written once and listed two thousand times by alias; the reader takes no
// YAML with an alias in it any more (see yaml4), so the pages are written
// out: eighteen hundred of them are what it takes of YAML in one upload.
func yamlSoup(unit string, pages, size int) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n := pages
		if !full {
			n = pages / 20
			if raceEnabled {
				n = pages / 100
			}
		}
		pg := fmt.Sprintf("- {name: P, type: text, text: {format: 1, content: %q}}\n", strings.Repeat(unit, size/len(unit)))
		each := (yamlDocBytes - 100) / len(pg) // pages to a document
		z := newZip(t)
		for j := 0; n > 0; j++ {
			k := min(n, each)
			n -= k
			z.add(fmt.Sprintf("y/j%03d.yml", j), fmt.Appendf(nil, "_id: y%015d\nname: J\nownership: {default: 2}\npages:\n%s", j, strings.Repeat(pg, k)), zip.Deflate)
		}
		return z.bytes()
	}
}

// adventureSoup is the same pages inside an Adventure document.
func adventureSoup(unit string, pages, size int) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n := pages
		if !full {
			n = pages / 20
			if raceEnabled {
				n = pages / 100
			}
		}
		adv := obj{
			"_id": "adv0000000000001", "_key": "!adventures!adv0000000000001", "name": "Adv",
			"journal": []obj{journal("j000000000000000", "J", fvtt.OwnershipObserver,
				soupPages(n, "P", strings.Repeat(unit, size/len(unit)), false)...)},
			"actors": []obj{}, "scenes": []obj{}, "folders": []obj{},
		}
		z := newZip(t)
		z.add("d/adv.json", marshal(t, adv), zip.Deflate)
		return z.bytes()
	}
}

// headingSoup is pages of one character under names of marker characters:
// every name is a heading, and a heading is a conversion too.
func headingSoup(unit string, pages, nameBytes int) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n := pages
		if !full {
			n = pages / 20
		}
		z := newZip(t)
		z.add("d/hidden.json", marshal(t, journal(hiddenJournal, "Hidden", fvtt.OwnershipNone, page("p", "P", "<p>x</p>"))), zip.Deflate)
		z.add("d/j.json", marshal(t, journal("j000000000000000", "J", fvtt.OwnershipObserver,
			soupPages(n, strings.Repeat(unit, nameBytes/len(unit)), "x", true)...)), zip.Deflate)
		return z.bytes()
	}
}

// pictures adds scenes scenes that each show a picture of the largest size:
// the first in the upload byte for byte, taking the whole image budget, the
// others zeros that inflate to 32 MiB each when asked for.
func pictures(z *zipBuilder, t testing.TB, scenes int) {
	for i := range scenes {
		src := fmt.Sprintf("maps/level%02d.png", i)
		z.add(fmt.Sprintf("d/s%03d.json", i), marshal(t, scene(fmt.Sprintf("s%015d", i), "S", src, fvtt.OwnershipObserver,
			note("n", "", "Spot", 2000, 2000))), zip.Deflate)
		img := bigPNG(int(fvtt.MaxAssetBytes))
		if i == 0 {
			copy(img[8:], noise(1, len(img)-8))
			z.add(src, img, zip.Store)
		} else {
			z.add(src, img, zip.Deflate)
		}
	}
}

// manyLinks is journals whose every page is four thousand different links of
// ten bytes each, with the largest pictures and padding on top. Each page's
// links were kept, seventy bytes and an id apiece, in a list nothing bounded:
// 2.2 million of them, and 438 MiB. They point at nothing, and nothing of
// them is kept now. Scaled down it comes without the pictures, so that the
// bound is on the links alone.
func manyLinks(journals, pages, ownership int, withPictures bool) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n, scenes, pad := pages, 8, padded
		if !full {
			n = pages / 2
			if raceEnabled {
				n = pages / 10
			}
		}
		if !withPictures || !full {
			scenes, pad = 0, 0
		}
		var sb strings.Builder
		for i := range 4096 {
			fmt.Fprintf(&sb, "@UUID[.%x]", i)
		}
		z := newZip(t)
		pictures(z, t, scenes)
		for j := range journals {
			z.add(fmt.Sprintf("d/j%04d.json", j), marshal(t, journal(fmt.Sprintf("j%015d", j), "J", ownership,
				soupPages(n, "P", sb.String(), false)...)), zip.Deflate)
		}
		z.pad(pad)
		return z.bytes()
	}
}

// linkMesh is a thousand journals that each link all the others: a million
// links that do point at something, twenty megabytes of text. An entry keeps
// a number for each, and the import the first twenty thousand Edges.
func linkMesh(journals, ownership int) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		n := journals
		if !full {
			n = journals / 8 // few enough to stay under the Edge cap
		}
		var sb strings.Builder
		for i := range n {
			fmt.Fprintf(&sb, "@UUID[JournalEntry.%x]", i)
		}
		z := newZip(t)
		for i := range n {
			z.add(fmt.Sprintf("d/j%04d.json", i), marshal(t, journal(fmt.Sprintf("%x", i), "J", ownership,
				page("p", "P", sb.String()))), zip.Deflate)
		}
		return z.bytes()
	}
}

// combined2 is the pictures, padding and forty-four journals of dense markup
// again, in the shapes the first set left out: pages players may not read
// (their text goes to the GM notes, which are packed paragraph by paragraph),
// and Markdown pages — with nothing beside the Markdown, or (rendered) with
// HTML of the same length, which is then read as well.
func combined2(unit string, hidden, markdown, rendered bool) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		scenes, journals, size := 8, 44, padded
		if !full {
			scenes, journals, size = 2, 3, int(foundry.MaxUploadBytes)/2
		}
		if rendered {
			journals = (journals + 1) / 2 // each page is there twice
		}
		z := newZip(t)
		pictures(z, t, scenes)
		body := strings.Repeat(unit, denseBytes/len(unit))
		for j := range journals {
			text := fmt.Sprintf("%d @UUID[JournalEntry.j%015d]\n\n", j, (j+1)%journals) + body
			pg := page("p0", "P", text)
			if markdown {
				content := ""
				if rendered {
					content = "<section class=\"secret\">x</section>" + text
				}
				pg["text"] = obj{"content": content, "markdown": text, "format": 2}
			}
			if hidden {
				pg["ownership"] = obj{"default": fvtt.OwnershipNone}
			}
			z.add(fmt.Sprintf("d/j%04d.json", j), marshal(t, journal(fmt.Sprintf("j%015d", j), "J", fvtt.OwnershipObserver, pg)), zip.Deflate)
		}
		z.pad(size)
		return z.bytes()
	}
}

// longFields is actors whose one-line fields are one word of megabytes: the
// Aspect kept two thousand characters of it, as a slice that held the whole.
func longFields(t testing.TB, full bool) []byte {
	size := 5 << 20
	if !full {
		size = 1 << 20
	}
	z := newZip(t)
	for i := range 4 {
		big := fmt.Sprintf("%d", i) + strings.Repeat("x", size)
		z.add(fmt.Sprintf("d/a%03d.json", i), marshal(t, actor(fmt.Sprintf("a%015d", i), "A", "npc", fvtt.OwnershipObserver,
			obj{"details": obj{"biography": obj{"value": "<p>bio</p>"}, "alignment": big}})), zip.Deflate)
	}
	return z.bytes()
}

var attacks = []attack{
	// One embedded page listed many times (LevelDB).
	{name: "level-dup-one-small", build: listedPage("<p>"+strings.Repeat("x", 2<<10)+"</p>", 80_000, 1, true, 0), quickMiB: 16, quickTime: time.Second},
	{name: "level-dup-log-only", build: listedPage("<p>"+strings.Repeat("x", 4<<10)+"</p>", 80_000, 1, false, 0), quickMiB: 16, quickTime: time.Second},
	{name: "level-dup-mid", build: listedPage(strings.Repeat("a<br>", 4000), 80_000, 1, true, 0), quickMiB: 20, quickTime: time.Second},
	{name: "level-dup-one-big", build: listedPage("<p>"+strings.Repeat("x", denseBytes)+"</p>", 60_000, 1, true, 0), quickMiB: 24, quickTime: time.Second},
	{name: "level-dup-dense", build: listedPage(strings.Repeat("a<br>", denseBytes/5), 200, 1, true, 0), quickMiB: 32, quickTime: 2 * time.Second},
	{name: "level-dup-bodies", build: listedPage("<p>"+strings.Repeat("\U00020000", 3000)+"</p>", 33, 880, true, padded-3<<20), quickMiB: 16, quickTime: time.Second},

	// Unlabelled links that show a long name.
	{name: "link-name-small-upload", build: linkNames(44, 1, fvtt.OwnershipNone, 0), refused: "foundry_too_much_text", fullRefused: true, quickMiB: 32, quickTime: 2 * time.Second},
	{name: "link-name-public", build: linkNames(44, 1, fvtt.OwnershipObserver, 0), refused: "foundry_too_much_text", fullRefused: true, quickMiB: 32, quickTime: 2 * time.Second},
	{name: "link-name-one-journal", build: linkNames(1, 28, fvtt.OwnershipNone, padded-3<<20), quickMiB: 32, quickTime: 2 * time.Second},

	// The largest pictures and dense text together, by markup.
	{name: "combined/br", build: combined("a<br>")},
	{name: "combined/list", build: combined("- "), quickMiB: 224, quickTime: 4 * time.Second},
	{name: "combined/quote", build: combined("> ")},
	{name: "combined/heading", build: combined("# ")},
	{name: "combined/code", build: combined("`a` "), refused: overWork, fullRefused: true},
	{name: "combined/underscore", build: combined("_a_ "), refused: overWork, fullRefused: true},
	{name: "combined/star", build: combined("*a* "), refused: overWork, fullRefused: true},
	{name: "combined/mixed", build: combined(mixedUnit), refused: overWork, fullRefused: true, quickMiB: 224, quickTime: 4 * time.Second},
	{name: "combined/strike", build: combined("~~a~~ "), refused: overWork, fullRefused: true},

	// Dense text alone: time.
	{name: "dense/roll-empty", build: dense("[[]]", false), quickMiB: 32, quickTime: 3 * time.Second},
	{name: "dense/roll-empty-withheld", build: dense("[[]]", true)},
	{name: "dense/roll-a", build: dense("[[a]]", true)},
	{name: "dense/roll-formula", build: dense("[[/r 1]]", true)},
	{name: "dense/roll-labelled", build: dense("[[a]]{b}", true)},
	{name: "dense/br-withheld", build: dense("a<br>", true)},
	{name: "dense/mixed-withheld", build: dense(mixedUnit, true), refused: overWork, fullRefused: true, quickMiB: 64, quickTime: 3 * time.Second},
	{name: "dense/strike-withheld", build: dense("~~a~~ ", true), refused: overWork, fullRefused: true},

	// Folders and ids (found when the reader was fixed).
	{name: "folder-names", build: folderChain(20, 100, 1<<20), quickMiB: 32, quickTime: 2 * time.Second},
	{name: "folder-chain-9000", build: folderChain(32, 9000, 1000), refused: "foundry_too_many_entries", quickMiB: 32, quickTime: 2 * time.Second},
	{name: "folder-chain-12000", build: folderChain(32, 12000, 1000), refused: "foundry_too_many_entries"},
	{name: "scene-id-levels", build: sceneLevels, quickMiB: 40, quickTime: 2 * time.Second},

	// Many short texts of marker characters: time.
	{name: "soup/strike-2000", build: soup("~~a~~", 1, 2000, 1500, false), quickMiB: 16, quickTime: 250 * time.Millisecond},
	{name: "soup/strike-8000", build: soup("~~a~~", 1, 8000, 1500, false)},
	{name: "soup/strike-withheld", build: soup("~~a~~", 2, 4000, 2048, true), refused: overWork, fullRefused: true, quickMiB: 16, quickTime: time.Second},
	{name: "soup/star-withheld", build: soup("*a* ", 2, 4000, 2048, true), refused: overWork, fullRefused: true},
	{name: "soup/mixed-withheld", build: soup("~~a~~ *b* _c_ `d` [e] ", 2, 4000, 2048, true), refused: overWork, fullRefused: true},
	{name: "soup/tags-withheld", build: soup("<i>a_</i>_b* ", 8, 1000, 2048, true), refused: overWork, fullRefused: true, quickMiB: 16, quickTime: time.Second},
	// Tags inside two dozen open elements: the dearest markup there is by
	// the byte, as deep as the HTML converter still builds a tree for.
	{name: "soup/deep-rules", build: soup(deepRules, 10, 800, len(deepRules), false), quickMiB: 24, quickTime: 2 * time.Second},
	{name: "soup/deep-paragraphs", build: soup(deepParagraphs, 10, 800, len(deepParagraphs), false)},
	{name: "soup/yaml", build: yamlSoup("~~a~~", 1800, 2048), quickMiB: 16, quickTime: 250 * time.Millisecond},
	{name: "soup/adventure", build: adventureSoup("~~a~~", 2000, 2048), quickMiB: 16, quickTime: 250 * time.Millisecond},
	{name: "soup/headings", build: headingSoup("~~a~~", 24_000, 200), quickMiB: 16, quickTime: time.Second},

	// Millions of links: memory.
	{name: "links/public", build: manyLinks(2, 270, fvtt.OwnershipObserver, true), quickMiB: 64, quickTime: 2 * time.Second},
	{name: "links/private", build: manyLinks(2, 270, fvtt.OwnershipNone, true), quickMiB: 64, quickTime: 2 * time.Second},
	{name: "links/one-journal", build: manyLinks(1, 360, fvtt.OwnershipObserver, true)},
	{name: "links/no-pictures", build: manyLinks(2, 270, fvtt.OwnershipObserver, false)},
	{name: "links/mesh", build: linkMesh(1000, fvtt.OwnershipObserver), dropsLinks: true, quickMiB: 32, quickTime: 2 * time.Second},
	{name: "links/mesh-private", build: linkMesh(1000, fvtt.OwnershipNone), dropsLinks: true},

	// Pictures and dense text, hidden pages and Markdown.
	{name: "combined2/hidden-paragraphs", build: combined2("a\n\n", true, false, false)},
	{name: "combined2/hidden-list", build: combined2("<li>a</li>", true, false, false), quickMiB: 224, quickTime: 4 * time.Second},
	{name: "combined2/hidden-strike", build: combined2("~~a~~ ", true, false, false)},
	{name: "combined2/markdown-link-items", build: combined2("<li>@UUID[Actor.x]", false, true, false), quickMiB: 224, quickTime: 4 * time.Second},
	{name: "combined2/markdown-paragraphs", build: combined2("a\n\n", true, true, false)},
	{name: "combined2/markdown-mixed", build: combined2(mixedUnit, false, true, false)},
	{name: "combined2/markdown-and-html", build: combined2("<li>@UUID[Actor.x]", false, true, true), quickMiB: 224, quickTime: 4 * time.Second},
	{name: "combined2/markdown-and-html-br", build: combined2("a<br>", false, true, true)},

	// One-line fields of megabytes: what the bundle holds on to.
	{name: "long-fields", build: longFields, quickMiB: 24, quickTime: time.Second},

	// YAML that is dear to parse (the third review): comments, mostly. The
	// first is the review's own upload, whose documents the reader no longer
	// parses; the others are its shapes at the sizes the reader still does,
	// as many as it takes.
	{name: "yaml/comments-2MiB", build: yamlDocs(yamlShape{pre: "zz:\n", unit: commentUnit, size: 2<<20 - 200, docs: 120}, padded, nil)},
	{name: "yaml/comments", build: yamlDocs(yamlShape{pre: "zz:\n", unit: commentUnit}, padded, nil), quickMiB: 40, quickTime: 2 * time.Second},
	{name: "yaml/comment-keys", build: yamlDocs(yamlShape{unit: "#\n? "}, padded, nil)},
	{name: "yaml/flow", build: yamlDocs(yamlShape{pre: "zz: {", unit: "-,", post: "}"}, padded, nil), quickMiB: 40, quickTime: 2 * time.Second},
	{name: "yaml/keys", build: yamlDocs(yamlShape{unit: "a:\n"}, padded, nil)},
	{name: "yaml/tags", build: yamlDocs(yamlShape{pre: "zz:\n", unit: " !!str a: !!str b    \n"}, 0, nil)},
	{name: "yaml/anchors", build: yamlDocs(yamlShape{pre: "zz:\n", unit: " &aaaaaa a: &bbbbb b\n"}, 0, nil)},
	{name: "yaml/over-total", build: yamlDocs(yamlShape{pre: "zz:\n", unit: commentUnit, size: 250 << 10, docs: 120}, padded, nil), tooLarge: true, quickMiB: 16, quickTime: time.Second},
	{name: "yaml/flow-then-too-large", build: yamlDocs(yamlShape{pre: "zz: {", unit: "-,", post: "}"}, 0, tooMuchJSON), tooLarge: true},

	// Folders, each journal in one of its own under a chain they share, and
	// the slowest of everything in one upload: the reader's slowest YAML,
	// then its slowest database, then the converter's dearest markup.
	{name: "folders/leaves", build: yamlDocs(yamlShape{}, 0, leafJournals("<p>x</p>", false)), quickMiB: 16, quickTime: time.Second},
	{name: "combined3/yaml-folders-soup", build: yamlDocs(yamlShape{pre: "zz:\n", unit: commentUnit}, 0, leafJournals(strings.Repeat("<i>*</i>", 3000/8), true))},
	{name: "combined3/flow-deep-rules", build: yamlDocs(yamlShape{pre: "zz: {", unit: "-,", post: "}"}, 0, deepRulesSoup(false)), quickMiB: 48, quickTime: 4 * time.Second},
	{name: "combined3/flow-nedb-deep-rules", build: yamlDocs(yamlShape{pre: "zz: {", unit: "-,", post: "}"}, 0, deepRulesSoup(true))},

	// YAML the reader no longer parses at all (the fourth review): a tag
	// directive, or an alias. Each of these is a few hundred bytes zipped,
	// the same at either size, and is over in milliseconds now.
	{name: "yaml4/tag-prefix-1", build: yamlFiles(1, tagPrefixDoc), ignored: 1, prompt: true, quickMiB: 8, quickTime: 250 * time.Millisecond},
	{name: "yaml4/tag-prefix-16", build: yamlFiles(16, tagPrefixDoc), ignored: 16, prompt: true, quickMiB: 16, quickTime: 250 * time.Millisecond},
	{name: "yaml4/alias-keys-185", build: yamlFiles(1, aliasKeysDoc(38_000, 185, 185)), ignored: 1, prompt: true, quickMiB: 32, quickTime: 500 * time.Millisecond},
	{name: "yaml4/alias-keys-400", build: yamlFiles(1, aliasKeysDoc(38_000, 400, 400)), ignored: 1, prompt: true, quickMiB: 32, quickTime: 500 * time.Millisecond},
	{name: "yaml4/alias-scalar-1", build: yamlFiles(1, aliasScalarDoc(200_000, 10_000, 1)), ignored: 1, prompt: true, quickMiB: 16, quickTime: 250 * time.Millisecond},
	{name: "yaml4/alias-scalar-70", build: yamlFiles(1, aliasScalarDoc(200_000, 10_000, 70)), ignored: 1, prompt: true, quickMiB: 16, quickTime: 250 * time.Millisecond},
	{name: "yaml4/directives", build: yamlFiles(16, directivesDoc), loose: looseNotes(4, directivesDoc), ignored: 16, prompt: true, quickMiB: 24, quickTime: 250 * time.Millisecond},

	// Tag directives by the thousand, which the parser checked each against
	// all before it, together with the reader's slowest database and the
	// converter's dearest text: what came nearest the ten seconds once the
	// two above were out of the way.
	{name: "combined4/directives-nedb-markdown", build: yamlFiles(16, directivesDoc, sameIDDatabase(86<<20), markdownJournals(40)), loose: looseNotes(4, directivesDoc), ignored: 16, quickMiB: 48, quickTime: 4 * time.Second},
	{name: "combined4/directives-nedb-markdown-pictures", build: yamlFiles(16, directivesDoc, sameIDDatabase(86<<20), markdownJournals(40), picturesAndPadding(8, padded-(4*yamlDocBytes))), loose: looseNotes(4, directivesDoc), ignored: 16},
	{name: "combined4/directives-nedb-soup", build: yamlFiles(16, directivesDoc, sameIDDatabase(115<<20), markerSoup(2, 4000)), loose: looseNotes(4, directivesDoc), refused: overWork, fullRefused: true, ignored: 16},
}

// yamlFiles is an upload of one small journal, docs YAML files that are all
// doc, and whatever more adds.
func yamlFiles(docs int, doc func() []byte, more ...func(t testing.TB, z *zipBuilder, full bool)) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		z := newZip(t)
		z.add("d/base.json", marshal(t, journal("bbbbbbbbbbbbbbbb", "Base", fvtt.OwnershipObserver, page("p", "P", "<p>x</p>"))), zip.Deflate)
		data := doc()
		for i := range docs {
			z.add(fmt.Sprintf("y/y%04d.yml", i), data, zip.Deflate)
		}
		for _, add := range more {
			add(t, z, full)
		}
		return z.bytes()
	}
}

// looseNotes is n loose text files that are all doc: the reader looks into
// those for a document too, a megabyte of them.
func looseNotes(n int, doc func() []byte) func(testing.TB, bool) []bundle.Upload {
	return func(testing.TB, bool) []bundle.Upload {
		out := make([]bundle.Upload, n)
		for i := range out {
			out[i] = bundle.Upload{Filename: fmt.Sprintf("note%d.txt", i), Data: doc()}
		}
		return out
	}
}

// tagPrefixDoc is a YAML document as long as the reader takes one, with a tag
// directive whose prefix is half of it and a list of items that each carry
// the tag: the parser wrote the prefix out for every item, 131 000 bytes
// 18 700 times. One such document of 722 bytes zipped cost 3 GiB of heap, and
// the import took it.
func tagPrefixDoc() []byte {
	head := "%TAG !a! !" + strings.Repeat("x", 131_000) + "\n---\nname: x\npages: []\nzz:\n"
	const item = "- !a!b\n"
	return []byte(head + strings.Repeat(item, (yamlDocBytes-len(head))/len(item)))
}

// aliasKeysDoc is a mapping of keys unknown keys that is, by alias, three
// fields of a page, the page pages times a journal's, and the journal one of
// an Adventure's journals times: the reader walked all the keys on every
// visit and charged the walk to nothing. 185 by 185 held the import slot for
// half a minute and was imported; 400 by 400 as long, and was refused.
func aliasKeysDoc(keys, pages, journals int) func() []byte {
	return func() []byte {
		return []byte("name: x\nzz: &b\n" + strings.Repeat(" a:\n", keys) +
			"yy: &g {text: *b, image: *b, title: *b}\npp: &p\n" + strings.Repeat("- *g\n", pages) +
			"jj: &j {name: j, pages: *p}\njournal:\n" + strings.Repeat("- *j\n", journals) +
			"actors: []\nscenes: []\n")
	}
}

// aliasScalarDoc is one number of digits digits that is, by alias, every one
// of a journal's pages pages, in journals journals: the reader parsed the
// number again for every listing, eighteen seconds a journal, in one step
// that looked at no clock. Seventy journals held the import slot for
// twenty-one minutes of the one it is given.
func aliasScalarDoc(digits, pages, journals int) func() []byte {
	return func() []byte {
		return []byte("name: x\nzz: &s 0." + strings.Repeat("0", digits) + "1\npp: &p\n" + strings.Repeat("- *s\n", pages) +
			"jj: &j {name: j, pages: *p}\njournal:\n" + strings.Repeat("- *j\n", journals) +
			"actors: []\nscenes: []\n")
	}
}

// directivesDoc is a YAML document as long as the reader takes one, of
// nothing but tag directives: the parser held each against all before it,
// 210 ms a document.
func directivesDoc() []byte {
	var sb strings.Builder
	for i := 0; sb.Len() < yamlDocBytes-60; i++ {
		fmt.Fprintf(&sb, "%%TAG !%x! !b\n", i)
	}
	sb.WriteString("---\nname: x\npages: []\nzz:\n- !0!b\n")
	return []byte(sb.String())
}

// sameIDDatabase adds a journal database of size bytes that names one id over
// and over: the reader's slowest read.
func sameIDDatabase(size int) func(t testing.TB, z *zipBuilder, full bool) {
	return func(_ testing.TB, z *zipBuilder, full bool) {
		if !full {
			size = 4 << 20
		}
		var db bytes.Buffer
		db.WriteString(`{"_id":"keep000000000001","name":"K","content":"<p>x</p>"}` + "\n")
		for db.Len() < size {
			db.WriteString(`{"_id":"a"}` + "\n")
		}
		z.add("w/data/journal.db", db.Bytes(), zip.Deflate)
	}
}

// markdownJournals adds journals of one Markdown page each, half a megabyte
// of emphasis markers inside tags, behind a link whose name the body may not
// show: every page is converted twice.
func markdownJournals(journals int) func(t testing.TB, z *zipBuilder, full bool) {
	return func(t testing.TB, z *zipBuilder, full bool) {
		n := journals
		if !full {
			n = journals / 10
		}
		z.add("d/hidden.json", marshal(t, journal(hiddenJournal, "Hidden", fvtt.OwnershipNone, page("p", "P", "<p>x</p>"))), zip.Deflate)
		body := strings.Repeat("<i>*</i>", (512<<10)/8)
		for j := range n {
			pg := page("p", "P", "")
			pg["text"] = obj{"content": "", "markdown": fmt.Sprintf("%d @UUID[JournalEntry.%s] ", j, hiddenJournal) + body, "format": 2}
			z.add(fmt.Sprintf("d/j%05d.json", j), marshal(t, journal(fmt.Sprintf("j%015d", j), "J", fvtt.OwnershipObserver, pg)), zip.Deflate)
		}
	}
}

// markerSoup adds journals of pages pages each of two kilobytes of marker
// characters, behind such a link (see soup).
func markerSoup(journals, pages int) func(t testing.TB, z *zipBuilder, full bool) {
	return func(t testing.TB, z *zipBuilder, full bool) {
		n := pages
		if !full {
			n = pages / 20
			if raceEnabled {
				n = pages / 100
			}
		}
		z.add("d/hidden.json", marshal(t, journal(hiddenJournal, "Hidden", fvtt.OwnershipNone, page("p", "P", "<p>x</p>"))), zip.Deflate)
		body := strings.Repeat("~~a~~ *b* _c_ `d` [e] ", 2048/22)
		for j := range journals {
			z.add(fmt.Sprintf("d/j%05d.json", j), marshal(t, journal(fmt.Sprintf("j%015d", j), "J", fvtt.OwnershipObserver,
				soupPages(n, "P", body, true)...)), zip.Deflate)
		}
	}
}

// picturesAndPadding adds scenes pictures of the largest size (see pictures)
// and, at the real size, noise up to padTo bytes.
func picturesAndPadding(scenes, padTo int) func(t testing.TB, z *zipBuilder, full bool) {
	return func(t testing.TB, z *zipBuilder, full bool) {
		if !full {
			scenes = 2
		}
		pictures(z, t, scenes)
		if full {
			z.pad(padTo)
		}
	}
}

// commentUnit is the YAML the parser was found dearest at by the byte: 437
// MiB allocated for 2 MiB of it.
const commentUnit = " #\n a: #\n  b #\n #\n\n\n\n\n"

// yamlShape is YAML documents of one unit repeated between a prefix and a
// suffix: docs of them of size bytes each, or, when size is zero, each as
// large as the reader still parses and as many as it takes of them in one
// upload.
type yamlShape struct {
	pre, unit, post string
	size            int
	docs            int
}

// yamlTotal is what the reader takes of YAML in one upload, yamlDocBytes of
// one YAML document.
const (
	yamlTotal    = 4 << 20
	yamlDocBytes = 256 << 10
)

func (y yamlShape) doc(size int) []byte {
	const head = "name: x\npages: []\n"
	return []byte(head + y.pre + strings.Repeat(y.unit, max(size-len(head)-len(y.pre)-len(y.post), 0)/len(y.unit)) + y.post)
}

// largest is the largest document of the shape that the reader parses: it
// caps a document by its size and by an estimate of what parsing it costs,
// and the attack is the document just inside both.
func (y yamlShape) largest(t testing.TB) []byte {
	t.Helper()
	parsed := func(size int) bool {
		w, err := fvtt.Read([]fvtt.File{{Name: "j.yml", Data: y.doc(size)}})
		return err == nil && len(w.Journals) == 1
	}
	lo, hi := 0, 512<<10 // parsed at lo, not at hi
	if !parsed(1 << 10) {
		t.Fatalf("the reader does not take a kilobyte of %q", y.unit)
	}
	for lo = 1 << 10; hi-lo > 512; {
		if mid := (lo + hi) / 2; parsed(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return y.doc(lo)
}

// yamlDocs is an upload of one small journal, the YAML documents of a shape
// (none for the zero shape), whatever more adds and noise up to padTo bytes.
func yamlDocs(y yamlShape, padTo int, more func(t testing.TB, z *zipBuilder, full bool)) func(testing.TB, bool) []byte {
	return func(t testing.TB, full bool) []byte {
		z := newZip(t)
		z.add("d/first.json", marshal(t, journal("first00000000000", "First", fvtt.OwnershipObserver, page("p", "P", "<p>x</p>"))), zip.Deflate)
		if y.unit != "" {
			doc, docs := y.doc(y.size), y.docs
			if y.size == 0 {
				doc = y.largest(t)
				docs = yamlTotal / len(doc)
			}
			if !full && y.size == 0 {
				docs = max(docs/8, 1)
			}
			for i := range docs {
				z.add(fmt.Sprintf("y/y%03d.yml", i), doc, zip.Deflate)
			}
		}
		if more != nil {
			more(t, z, full)
		}
		if full {
			z.pad(padTo)
		}
		return z.bytes()
	}
}

// tooMuchJSON is journals of more text than the reader hands on: what makes
// it refuse the upload, after everything before them was read.
func tooMuchJSON(t testing.TB, z *zipBuilder, _ bool) {
	for i := range 3 {
		z.add(fmt.Sprintf("z/j%d.json", i), marshal(t, journal(fmt.Sprintf("z%015d", i), "Z", fvtt.OwnershipObserver,
			page("p", "P", "<p>"+strings.Repeat("x", 15<<20)+"</p>"))), zip.Deflate)
	}
}

// leafJournals is 1990 journals that each sit in a folder of their own, under
// a chain of thirty-one folders they share, every name a kilobyte: what a
// folder came to was remembered for the folder a document sits in, so the
// shared ones were read again for every journal, a second and a half that
// was charged to nothing. markdown makes the pages Markdown ones and starts
// each journal with a link whose name the body may not show.
func leafJournals(body string, markdown bool) func(t testing.TB, z *zipBuilder, full bool) {
	return func(t testing.TB, z *zipBuilder, full bool) {
		journals := 1990
		if !full {
			journals /= 8
		}
		name := strings.Repeat("n", 1000)
		var docs []obj
		parent := ""
		for i := range 31 {
			id := fmt.Sprintf("f%015d", i)
			docs = append(docs, folder(id, fmt.Sprintf("%02d", i)+name, parent))
			parent = id
		}
		if markdown {
			docs = append(docs, journal(hiddenJournal, "Hidden", fvtt.OwnershipNone, page("p", "P", "<p>x</p>")))
		}
		for i := range journals {
			leaf := fmt.Sprintf("l%015d", i)
			docs = append(docs, folder(leaf, fmt.Sprintf("%d ", i)+name, parent))
			pg := page("p", "P", body)
			if markdown {
				pg["text"] = obj{"content": "", "markdown": "@UUID[JournalEntry." + hiddenJournal + "] " + body, "format": 2}
			}
			j := journal(fmt.Sprintf("j%015d", i), "J", fvtt.OwnershipObserver, pg)
			j["folder"] = leaf
			docs = append(docs, j)
		}
		// Several documents to a file: the reader takes a file of them.
		for i := 0; i < len(docs); i += 100 {
			z.add(fmt.Sprintf("d/%05d.json", i), marshal(t, docs[i:min(i+100, len(docs))]), zip.Deflate)
		}
	}
}

// deepRulesSoup is the dearest markup the work budget lets through (see
// soup/deep-rules), for an upload that is slow to read as well. nedb adds a
// database of 100 MiB that names one id over and over: the reader's slowest
// read. More of any of the three and the reader refuses the upload within a
// quarter of a second: its budget for what it decodes is one, for YAML,
// pages and database lines together.
func deepRulesSoup(nedb bool) func(t testing.TB, z *zipBuilder, full bool) {
	return func(t testing.TB, z *zipBuilder, full bool) {
		pages := 800
		if !full {
			pages = 40
			if raceEnabled {
				pages = 8
			}
		}
		for j := range 10 {
			z.add(fmt.Sprintf("d/j%05d.json", j), marshal(t, journal(fmt.Sprintf("j%015d", j), "J", fvtt.OwnershipObserver,
				soupPages(pages, "P", deepRules, false)...)), zip.Deflate)
		}
		if !nedb {
			return
		}
		size := 100 << 20
		if !full {
			size = 4 << 20
		}
		var db bytes.Buffer
		db.WriteString(`{"_id":"keep000000000001","name":"K","content":"<p>x</p>"}` + "\n")
		for db.Len() < size {
			db.WriteString(`{"_id":"a"}` + "\n")
		}
		z.add("w/data/journal.db", db.Bytes(), zip.Deflate)
	}
}

// measurement is one attack's cost.
type measurement struct {
	upload   int
	attrib   int64 // peak HeapInuse over what was in use before, plus the upload
	retained int64 // HeapInuse over the same once the call is over, bundle alive
	text     int64
	wall     time.Duration
	cpu      time.Duration
	nodes    int
	maps     int
	edges    int
	err      error
	notices  []bundle.Notice
	work     foundry.Work
	uploads  []bundle.Upload
}

// heapInuse is the heap in use after collecting twice: what a sync.Pool held
// goes with the second collection.
func heapInuse() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapInuse)
}

// runAttack converts one upload and measures it. Not for parallel tests: the
// heap is the whole process's.
func runAttack(t *testing.T, a attack, data []byte, loose ...bundle.Upload) measurement {
	t.Helper()
	size := len(data)
	for _, u := range loose {
		size += len(u.Data)
	}
	if int64(size) > foundry.MaxUploadBytes {
		t.Fatalf("the fixture is %d bytes, over the upload cap", size)
	}
	// A copy of its own size: the builder's buffer has room to spare.
	file := a.file
	if file == "" {
		file = "world.zip"
	}
	uploads := append([]bundle.Upload{{Filename: file, Data: bytes.Clone(data)}}, loose...)
	data = nil //nolint:ineffassign,wastedassign // lets go of the builder's buffer before the heap is read
	m := measurement{upload: size, uploads: uploads}
	base := heapInuse()
	var b *bundle.Bundle
	start, cpu := time.Now(), cpuTime()
	peak := heapPeak(func() {
		// ConvertUpload, with its count of the work.
		b, m.notices, m.work, m.err = foundry.ConvertUploadWithin(context.Background(), uploads, nil, 0)
	})
	m.wall, m.cpu = time.Since(start), cpuTime()-cpu
	m.attrib = int64(peak) - base + int64(m.upload)
	m.retained = heapInuse() - base + int64(m.upload)
	if b != nil {
		m.text, m.nodes, m.maps = bundleText(b), len(b.Campaign.Nodes), len(b.Campaign.Maps)
		m.edges = len(b.Campaign.Edges)
		checkBundle(t, b, m.notices)
	}
	runtime.KeepAlive(uploads)
	runtime.KeepAlive(b)
	return m
}

func (m measurement) log(t *testing.T, name string) {
	t.Helper()
	outcome := fmt.Sprintf("%d entries, %d edges, %d maps, %.1f MiB of text", m.nodes, m.edges, m.maps, mib(m.text))
	if m.err != nil {
		outcome = "refused: " + cmp.Or(uploadCode(m.err), m.err.Error())
		if len(outcome) > 60 {
			outcome = outcome[:60]
		}
	}
	t.Logf("%-30s upload %6.3f MiB  heap +%6.1f MiB  kept %6.1f MiB  wall %v  cpu %v  work %.1f M in %d texts  %s",
		name, mib(int64(m.upload)), mib(m.attrib), mib(m.retained),
		m.wall.Round(time.Millisecond), m.cpu.Round(time.Millisecond),
		float64(m.work.Units)/1e6, m.work.Conversions, outcome)
}

func mib(n int64) float64 { return float64(n) / (1 << 20) }

// check asserts what holds at either size: the outcome and the text bound.
func (m measurement) check(t *testing.T, a attack, full bool) {
	t.Helper()
	want := a.refused
	if a.fullRefused && !full {
		want = ""
	}
	switch {
	case a.tooLarge:
		if !errors.Is(m.err, bundle.ErrTooLarge) {
			t.Fatalf("err = %v, want bundle.ErrTooLarge", m.err)
		}
		return
	case want == "" && m.err != nil:
		t.Fatalf("refused: %v", m.err)
	case uploadCode(m.err) != want:
		t.Fatalf("err = %v, want a refusal with the code %s", m.err, want)
	}
	if dropped := noticeCount(m.notices, "foundry_links_dropped"); (dropped > 0) != (a.dropsLinks && full) {
		t.Errorf("%d links reported dropped", dropped)
	}
	if ignored := noticeCount(m.notices, "foundry_files_ignored"); m.err == nil && a.ignored != 0 && ignored != a.ignored {
		t.Errorf("%d files reported ignored, want %d", ignored, a.ignored)
	}
	if m.edges > foundry.MaxEdges {
		t.Errorf("%d edges, over the %d an import makes", m.edges, foundry.MaxEdges)
	}
	if m.text > foundry.MaxTextBytes {
		t.Errorf("the bundle carries %.1f MiB of text, over the %d MiB an import takes", mib(m.text), foundry.MaxTextBytes>>20)
	}
}

// promptly is how long after its time is up a conversion may still be at it:
// the bound TestReadingDeadline holds the reader to.
func promptly() time.Duration {
	if raceEnabled {
		return 2 * time.Second
	}
	return 150 * time.Millisecond
}

// checkPrompt converts the attack's upload again with 20 ms to do it in.
// Whatever comes of it — the bundle, the refusal it ends in anyway, or the
// refusal as too slow — comes within promptly of those 20 ms.
func (m measurement) checkPrompt(t *testing.T, a attack) {
	t.Helper()
	if !a.prompt {
		return
	}
	const given = 20 * time.Millisecond
	best := time.Hour
	for range 5 { // a busy machine: the best of a few
		start := time.Now()
		b, _, _, err := foundry.ConvertUploadWithin(context.Background(), m.uploads, nil, given)
		took := time.Since(start)
		switch code := uploadCode(err); {
		case err == nil && b != nil, code == "foundry_too_slow" && b == nil:
		case m.err != nil && b == nil && code == uploadCode(m.err) && errors.Is(err, bundle.ErrTooLarge) == errors.Is(m.err, bundle.ErrTooLarge):
		default:
			t.Fatalf("given %v: err = %v (bundle %v); unhurried it was %v", given, err, b != nil, m.err)
		}
		if best = min(best, took); best <= given+promptly() {
			break
		}
	}
	t.Logf("%-30s given %v, it was over after %v", a.name, given, best.Round(time.Millisecond))
	if best > given+promptly() {
		t.Errorf("given %v, it went on for %v, over %v more", given, best, promptly())
	}
}

// looseOf is the attack's loose files.
func looseOf(t *testing.T, a attack, full bool) []bundle.Upload {
	if a.loose == nil {
		return nil
	}
	return a.loose(t, full)
}

// TestAttacks runs the attacks scaled down. Not parallel: they measure the
// heap.
func TestAttacks(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates a few hundred megabytes")
	}
	for _, a := range attacks {
		if a.quickMiB == 0 {
			continue // a variant; its kind is covered by another and it runs at full scale
		}
		if raceEnabled && strings.HasPrefix(a.name, "combined") {
			// Building and checking a hundred megabytes of pictures takes
			// twenty seconds under the race detector. TestMemoryContract is
			// the same shape and runs there.
			continue
		}
		t.Run(a.name, func(t *testing.T) {
			m := runAttack(t, a, a.build(t, false), looseOf(t, a, false)...)
			m.log(t, a.name)
			m.check(t, a, false)
			m.checkPrompt(t, a)
			if m.attrib > int64(a.quickMiB)<<20 {
				t.Errorf("the request added %.1f MiB to the heap, over %d MiB", mib(m.attrib), a.quickMiB)
			}
			// The race detector makes converting twenty times slower.
			if !raceEnabled && m.wall > a.quickTime {
				t.Errorf("took %v, over %v", m.wall, a.quickTime)
			}
		})
	}
}

// TestAttacksFullScale runs the attacks at the real sizes against the
// contract of one import.
func TestAttacksFullScale(t *testing.T) {
	if os.Getenv("FOUNDRY_FULL_SCALE") == "" {
		t.Skip("set FOUNDRY_FULL_SCALE=1 to run the attacks at the 64 MiB cap")
	}
	for _, a := range attacks {
		t.Run(a.name, func(t *testing.T) {
			m := runAttack(t, a, a.build(t, true), looseOf(t, a, true)...)
			m.log(t, a.name)
			m.check(t, a, true)
			m.checkPrompt(t, a)
			if m.attrib > memoryContract {
				t.Errorf("the request added %.1f MiB to the heap, over the %d MiB contract", mib(m.attrib), memoryContract>>20)
			}
			if spent := max(m.cpu, m.wall); !raceEnabled && spent > timeContract {
				t.Errorf("took %v (%v of CPU), over %v", m.wall, m.cpu, timeContract)
			}
		})
	}
}
