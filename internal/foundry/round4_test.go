package foundry_test

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// slowToRead is an upload that takes long to read and no time to convert: a
// one-page journal beside a journal database of size bytes that names one id
// over and over, in lines as short as the reader charges for what they are
// (see sameIDLine). (It was YAML once, of the kind the parser was slowest
// at, which the reader passes over unopened now; and then lines of twelve
// bytes, of which it now takes a million and refuses the rest.)
func slowToRead(t testing.TB, size int) []bundle.Upload {
	t.Helper()
	z := newZip(t)
	z.add("d/j.json", marshal(t, journal("j000000000000000", "J", fvtt.OwnershipObserver, page("p", "P", "<p>x</p>"))), zip.Deflate)
	sameIDDatabase(size)(t, z, true)
	return []bundle.Upload{{Filename: "world.zip", Data: z.bytes()}}
}

// TestReadingDeadline: the time an upload is given covers reading it. The
// reader once took no context, so an upload that was slow to read held the
// import slot for the whole read — thirteen seconds for one that was given
// one — and only then was told it had been too slow.
//
// That a read was stopped, and did not just end, is told by the work it did:
// the CPU time of a read that is given 20 ms, against that of the whole read.
// The clock would say the same on an idle machine and something else on a
// busy one, so it is asked only when time is held tight (see timed).
//
// Not parallel: the CPU time is the whole process's.
func TestReadingDeadline(t *testing.T) {
	uploads := slowToRead(t, 120<<20)
	start, cpu := time.Now(), cpuTime()
	b, _, _, err := foundry.ConvertUploadWithin(context.Background(), uploads, nil, 0)
	whole, wholeCPU := time.Since(start), cpuTime()-cpu
	if err != nil || len(b.Campaign.Nodes) != 2 {
		t.Fatalf("unhurried: err = %v", err)
	}
	t.Logf("unhurried, the upload takes %v (%v of CPU)", whole, wholeCPU)
	const given = 20 * time.Millisecond
	if whole < 5*given {
		// Measured at 390 ms. A machine four times as fast has nothing to
		// tell a stopped read from a finished one by; it is no failure.
		t.Skipf("the upload reads in %v; it is not slow enough to tell a stopped read from a finished one", whole)
	}
	// stopped runs the conversion again, up to five times on a busy machine,
	// and holds the best of them to the bounds.
	stopped := func(t *testing.T, run func() error) {
		t.Helper()
		best, bestCPU := time.Hour, time.Hour
		for range 5 {
			start, cpu := time.Now(), cpuTime()
			err := run()
			best, bestCPU = min(best, time.Since(start)), min(bestCPU, cpuTime()-cpu)
			if err != nil {
				t.Fatal(err)
			}
			if bestCPU <= wholeCPU/4 && best <= given+promptly() {
				break
			}
		}
		t.Logf("given %v, the read stopped after %v (%v of CPU)", given, best, bestCPU)
		// Zero where the CPU time is not measured.
		if wholeCPU > 0 && bestCPU > wholeCPU/2 {
			t.Errorf("given %v, the read took %v of CPU; the whole read takes %v: it was not stopped", given, bestCPU, wholeCPU)
		}
		if most := given + promptly(); timed() && best > most {
			t.Errorf("given %v, the read went on for %v, over %v", given, best, most)
		}
	}
	t.Run("refused when the time is up", func(t *testing.T) {
		stopped(t, func() error {
			b, _, work, err := foundry.ConvertUploadWithin(context.Background(), uploads, nil, given)
			var upErr *bundle.UploadError
			switch {
			case !errors.As(err, &upErr) || upErr.Code != "foundry_too_slow" || b != nil:
				return fmt.Errorf("err = %v (bundle %v), want a refusal with the code foundry_too_slow", err, b != nil)
			case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, bundle.ErrTooLarge):
				return fmt.Errorf("err = %v; the refusal must read as the upload's fault and nothing else", err)
			case work.Conversions != 0:
				return fmt.Errorf("%d texts were converted; the time was up while the upload was read", work.Conversions)
			}
			return nil
		})
	})
	t.Run("a request that goes away stops the read", func(t *testing.T) {
		stopped(t, func() error {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(given, cancel)
			_, _, _, err := foundry.ConvertUploadWithin(ctx, uploads, nil, time.Minute)
			var upErr *bundle.UploadError
			if !errors.Is(err, context.Canceled) || errors.As(err, &upErr) {
				return fmt.Errorf("err = %v, want context.Canceled and no upload error", err)
			}
			return nil
		})
	})
}

// pollLimit is a context that ends the moment it has been asked limit times:
// a deadline that falls exactly there.
type pollLimit struct {
	context.Context
	calls *atomic.Int64
	limit int64
}

func (c pollLimit) Err() error {
	if c.calls.Add(1) > c.limit {
		return context.DeadlineExceeded
	}
	return nil
}

// flicker is a context that says it is over the limit-th time it is asked and
// never again. No real context does that; a step that was told to stop has
// stopped all the same.
type flicker struct {
	context.Context
	calls *atomic.Int64
	limit int64
}

func (c flicker) Err() error {
	if c.calls.Add(1) == c.limit {
		return context.DeadlineExceeded
	}
	return nil
}

// everyLoopWorld has every kind of thing a conversion loops over: journals with
// several pages, links between them, secrets, actors, a scene with Pins.
func everyLoopWorld() *fvtt.World {
	w := &fvtt.World{Title: "T", Folders: map[string]fvtt.Folder{
		"f1": {ID: "f1", Name: "Places"}, "f2": {ID: "f2", Name: "North", Parent: "f1"},
	}}
	for i := range 8 {
		var sb strings.Builder
		for k := range 8 {
			fmt.Fprintf(&sb, `<p>text %d links @UUID[JournalEntry.j%d] and @UUID[Actor.a%d]</p>`, i, k, k%3)
		}
		sb.WriteString(`<section class="secret"><p>secret @UUID[JournalEntry.jsec]</p></section>`)
		own := observer
		if i%4 == 3 {
			own = nobody
		}
		w.Journals = append(w.Journals, fvtt.Journal{ID: fmt.Sprintf("j%d", i), Name: fmt.Sprintf("J%d", i), Ownership: own, Folder: "f2", Pages: []fvtt.Page{
			{ID: "p", Name: "P", Type: "text", HTML: sb.String()},
			{ID: "m", Name: "md", Type: "text", Markdown: "md text **x** @UUID[JournalEntry.j0]"},
		}})
	}
	w.Journals = append(w.Journals, textJournal("jsec", "Jsec", "<p>target</p>"))
	for i := range 3 {
		w.Actors = append(w.Actors, fvtt.Actor{ID: fmt.Sprintf("a%d", i), Name: fmt.Sprintf("A%d", i), Type: "npc", Ownership: observer, Folder: "f1",
			System: map[string]any{"details": map[string]any{"biography": map[string]any{"value": "<p>bio @UUID[JournalEntry.j1] @UUID[JournalEntry.j3]</p>"}}}})
	}
	w.Scenes = append(w.Scenes, sceneOf("s1",
		fvtt.Note{ID: "n1", EntryID: "j0", Text: "L", X: 2000, Y: 2000},
		fvtt.Note{ID: "n2", Text: "free", X: 2100, Y: 2100},
		fvtt.Note{ID: "n3", EntryID: "j3", Text: "pin", X: 2200, Y: 2200}))
	return w
}

// TestDeadlineAtEveryPoll: wherever in a conversion the time runs out, the
// conversion ends in an error and no bundle, or in the whole bundle. Every
// loop stops early when the context is done, and what it had built by then
// must not be handed on: a deadline that fell in the last loop, the one that
// makes the Edges, once returned the bundle without its Edges and no error —
// and the import would have stored a world with no links.
func TestDeadlineAtEveryPoll(t *testing.T) {
	t.Parallel()
	convert := func(ctx context.Context) (*bundle.Bundle, []bundle.Notice, error) {
		b, notices, _, err := foundry.ConvertCounting(ctx, everyLoopWorld(), foundry.Options{}, foundry.MaxNodes, foundry.MaxMaps, foundry.MaxImageBytes)
		return b, notices, err
	}
	encode := func(b *bundle.Bundle, notices []bundle.Notice) string {
		data, err := json.Marshal(struct {
			B *bundle.Bundle
			N []bundle.Notice
		}{b, notices})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	ref, refNotices, err := convert(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ref.Campaign.Edges) < 20 || len(ref.Campaign.Maps) != 1 || len(ref.Campaign.Nodes) < 12 {
		t.Fatalf("the world has %d entries, %d edges and %d maps; the test needs all three", len(ref.Campaign.Nodes), len(ref.Campaign.Edges), len(ref.Campaign.Maps))
	}
	want := encode(ref, refNotices)

	var polls atomic.Int64
	if _, _, err := convert(pollLimit{context.Background(), &polls, 1 << 60}); err != nil {
		t.Fatal(err)
	}
	total := polls.Load()
	if total < 50 {
		t.Fatalf("a whole conversion asked the context %d times; the loops no longer ask", total)
	}
	refused, whole := 0, 0
	for _, kind := range []string{"deadline", "flicker"} {
		for limit := int64(0); limit <= total+2; limit++ {
			var calls atomic.Int64
			var ctx context.Context = pollLimit{context.Background(), &calls, limit}
			if kind == "flicker" {
				ctx = flicker{context.Background(), &calls, limit}
			}
			b, notices, err := convert(ctx)
			switch {
			case err != nil && (b != nil || notices != nil):
				t.Fatalf("%s at poll %d of %d: error %v with a bundle", kind, limit, total, err)
			case err != nil:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s at poll %d of %d: err = %v", kind, limit, total, err)
				}
				refused++
			case encode(b, notices) != want:
				t.Fatalf("%s at poll %d of %d: no error, and a bundle of %d entries, %d edges, %d maps; the whole one has %d, %d, %d",
					kind, limit, total, len(b.Campaign.Nodes), len(b.Campaign.Edges), len(b.Campaign.Maps),
					len(ref.Campaign.Nodes), len(ref.Campaign.Edges), len(ref.Campaign.Maps))
			default:
				whole++
			}
		}
	}
	t.Logf("%d polls in a whole conversion; %d runs refused, %d whole", total, refused, whole)
	if refused < int(total) || whole < 2 {
		t.Errorf("%d refused and %d whole of %d polls", refused, whole, total)
	}
}

// TestOwnershipMissingNotice: documents exported one by one carry no
// ownership, and every one of them comes in GM-private, player characters
// included. The GM is told how many, so the dialog can say why and offer the
// open import; with that option nothing is private for the reason, and
// nothing is reported.
func TestOwnershipMissingNotice(t *testing.T) {
	t.Parallel()
	bio := map[string]any{"bio": "<p>Someone.</p>"}
	world := func() *fvtt.World {
		unknown := textJournal("j1", "Unknown", "<p>x</p>")
		unknown.Ownership = fvtt.Ownership{}
		empty := textJournal("j3", "Empty", "")
		empty.Ownership = fvtt.Ownership{}
		unknownScene := sceneOf("s1", fvtt.Note{ID: "n", Text: "free", X: 2000, Y: 2000})
		unknownScene.Ownership = fvtt.Ownership{}
		return &fvtt.World{
			Journals: []fvtt.Journal{unknown, textJournal("j2", "Known", "<p>x</p>"), empty},
			Actors: []fvtt.Actor{
				{ID: "pc", Name: "Villain", Type: "character", System: bio},
				{ID: "npc", Name: "Npc", Type: "npc", System: bio},
				{ID: "own", Name: "Owned", Type: "character", System: bio, Ownership: nobody},
				{ID: "skip", Name: "Cart", Type: "vehicle", System: bio},
				{ID: "nobio", Name: "Blank", Type: "npc"},
			},
			Scenes: []fvtt.Scene{unknownScene, sceneOf("s2", fvtt.Note{ID: "n", Text: "free", X: 2000, Y: 2000})},
		}
	}
	b, notices := mustConvert(t, world(), foundry.Options{})
	// The journal, the two actors and the scene that were imported; not the
	// ones that were not, and not the ones that say who may see them.
	if got := noticeCount(notices, "foundry_ownership_missing"); got != 4 {
		t.Errorf("foundry_ownership_missing = %d, want 4 (notices %+v)", got, notices)
	}
	for _, ref := range []string{"j:j1", "a:pc", "a:npc", "a:own"} {
		if !findNode(t, b, ref).GMPrivate {
			t.Errorf("%s is not GM-private", ref)
		}
	}
	if findNode(t, b, "j:j2").GMPrivate || !findMap(t, b, "s:s1").GMPrivate || findMap(t, b, "s:s2").GMPrivate {
		t.Error("the documents that say who may see them were not imported by what they say")
	}
	checkBundle(t, b, notices)

	b, notices = mustConvert(t, world(), foundry.Options{Visibility: foundry.VisibilityOpen})
	if got := noticeCount(notices, "foundry_ownership_missing"); got != 0 {
		t.Errorf("open: foundry_ownership_missing = %d, want none", got)
	}
	if findNode(t, b, "a:pc").GMPrivate || findNode(t, b, "j:j1").GMPrivate {
		t.Error("open: an entry is GM-private")
	}
}

// leafFolders is a world of journals that each sit in a folder of their own,
// all under one chain of shared folders, every name a kilobyte long.
func leafFolders(shared, journals int, folders bool) *fvtt.World {
	w := &fvtt.World{Folders: map[string]fvtt.Folder{}}
	parent := ""
	name := strings.Repeat("Ortsnamen ", 100)
	for i := range shared {
		id := fmt.Sprintf("f%05d", i)
		w.Folders[id] = fvtt.Folder{ID: id, Name: fmt.Sprintf("%02d ", i) + name, Parent: parent}
		parent = id
	}
	for i := range journals {
		j := textJournal(fmt.Sprintf("j%05d", i), fmt.Sprintf("J%d", i), "<p>x</p>")
		if folders {
			id := fmt.Sprintf("l%05d", i)
			w.Folders[id] = fvtt.Folder{ID: id, Name: fmt.Sprintf("%d ", i) + name, Parent: parent}
			j.Folder = id
		}
		w.Journals = append(w.Journals, j)
	}
	return w
}

// TestFoldersAreWorkedOutOnce: a folder is worked out once, whichever
// documents sit below it. What a folder came to was remembered for the folder
// a document sits in, so two thousand journals in a folder each, under thirty
// folders they share, read those thirty names two thousand times: a second
// and a half for an upload under a megabyte, none of it charged to anything.
//
// Not parallel: it counts allocations.
func TestFoldersAreWorkedOutOnce(t *testing.T) {
	const shared, journals = 31, 1990
	var without, with foundry.Work
	plain := allocated(func() {
		var err error
		if _, _, without, err = foundry.ConvertBudgeted(leafFolders(shared, journals, false), foundry.Options{}, foundry.MaxTextBytes, foundry.MaxWork); err != nil {
			t.Fatal(err)
		}
	})
	var b *bundle.Bundle
	inFolders := allocated(func() {
		var err error
		if b, _, with, err = foundry.ConvertBudgeted(leafFolders(shared, journals, true), foundry.Options{}, foundry.MaxTextBytes, foundry.MaxWork); err != nil {
			t.Fatal(err)
		}
	})
	// The fixture's own folders are in the count: a kilobyte of name each.
	extra := inFolders - plain - journals*1100
	t.Logf("the folders cost %d KiB of allocation and %d units of work", extra>>10, with.Units-without.Units)
	// Reading a kilobyte name allocates some eight; all thirty-one shared
	// ones for every journal came to a quarter of a megabyte each.
	if most := int64(shared+journals) * (24 << 10); extra > most {
		t.Errorf("the folders cost %d KiB of allocation, over %d KiB: each is read once", extra>>10, most>>10)
	}
	// Charged: no less than a unit for every byte of every name, once.
	if charged, names := with.Units-without.Units, int64(shared+journals)*1000; charged < names || charged > 16*names {
		t.Errorf("the folders were charged %d units of work for %d bytes of names", charged, names)
	}
	tags := b.Campaign.Nodes[journals-1].Tags
	if len(tags) != 20 || !strings.HasPrefix(tags[0], "00 Ortsnamen") || !strings.HasPrefix(tags[19], "19 Ortsnamen") {
		t.Errorf("tags = %q", tags)
	}
	b.Campaign.Nodes[0].Tags[0] = "changed"
	if b.Campaign.Nodes[1].Tags[0] == "changed" {
		t.Error("two entries share one tag list")
	}

	t.Run("refused when the folders are the budget", func(t *testing.T) {
		_, _, work, err := foundry.ConvertBudgeted(leafFolders(shared, journals, true), foundry.Options{}, foundry.MaxTextBytes, without.Units+100_000)
		if uploadCode(err) != "foundry_too_much_text" {
			t.Fatalf("err = %v, want foundry_too_much_text", err)
		}
		if work.Units > without.Units+200_000 {
			t.Errorf("%d units of work were done on a budget of %d", work.Units, without.Units+100_000)
		}
	})
}

// TestFolderChains: what a folder comes to does not depend on which document
// asks first, in a chain of any depth and among parents that point at each
// other.
func TestFolderChains(t *testing.T) {
	t.Parallel()
	folders := map[string]fvtt.Folder{
		// A ring of three, a folder that leads into it and one below that.
		"r1":   {ID: "r1", Name: "Ring one", Parent: "r2"},
		"r2":   {ID: "r2", Name: "Quests", Parent: "r3"},
		"r3":   {ID: "r3", Name: "Ring three", Parent: "r1"},
		"in":   {ID: "in", Name: "Inside", Parent: "r2"},
		"deep": {ID: "deep", Name: "Deeper", Parent: "in"},
		"self": {ID: "self", Name: "Selfish NPCs", Parent: "self"},
	}
	// A chain deeper than a ring is walked: followed to its end.
	parent := ""
	for i := range 40 {
		id := fmt.Sprintf("c%02d", i)
		name := fmt.Sprintf("Chain %02d", i)
		if i == 2 {
			name = "Factions"
		}
		folders[id] = fvtt.Folder{ID: id, Name: name, Parent: parent}
		parent = id
	}
	want := map[string]struct {
		typ  string
		tags []string
	}{
		"r1":   {"plot_thread", []string{"Ring three", "Quests", "Ring one"}},
		"r2":   {"plot_thread", []string{"Ring one", "Ring three", "Quests"}},
		"r3":   {"plot_thread", []string{"Quests", "Ring one", "Ring three"}},
		"in":   {"plot_thread", []string{"Ring one", "Ring three", "Quests", "Inside"}},
		"deep": {"plot_thread", []string{"Ring one", "Ring three", "Quests", "Inside", "Deeper"}},
		"self": {"npc", []string{"Selfish NPCs"}},
		"c01":  {"note", []string{"Chain 00", "Chain 01"}},
		"c39":  {"faction", nil},
	}
	ids := []string{"r1", "r2", "r3", "in", "deep", "self", "c01", "c39"}
	for rotate := range ids {
		w := &fvtt.World{Folders: folders}
		for k := range ids {
			id := ids[(k+rotate)%len(ids)]
			j := textJournal(id, id, "<p>x</p>")
			j.Folder = id
			w.Journals = append(w.Journals, j)
		}
		b, _ := mustConvert(t, w, foundry.Options{})
		for id, tc := range want {
			n := findNode(t, b, "j:"+id)
			if id == "c39" {
				if n.Type != tc.typ || len(n.Tags) != 20 || n.Tags[0] != "Chain 00" || n.Tags[2] != "Factions" || n.Tags[19] != "Chain 19" {
					t.Errorf("asked from %s: %s: type %q tags %q", ids[rotate], id, n.Type, n.Tags)
				}
				continue
			}
			if n.Type != tc.typ || strings.Join(n.Tags, "|") != strings.Join(tc.tags, "|") {
				t.Errorf("asked from %s: %s: type %q tags %q, want %q %q", ids[rotate], id, n.Type, n.Tags, tc.typ, tc.tags)
			}
		}
	}
}
