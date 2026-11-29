package foundry_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
)

// TestDroppedDocumentsNotice: a document inside a database that could not be
// read is counted for the GM, in a count of its own: it is no file, and one
// damaged database can hold a million of them. The files that were ignored
// are counted without them, as they are without the YAML files.
func TestDroppedDocumentsNotice(t *testing.T) {
	t.Parallel()
	w := &fvtt.World{Journals: []fvtt.Journal{textJournal("j", "J", "<p>x</p>")}, IgnoredFiles: 10, YAMLFiles: 3, DroppedDocuments: 5}
	for _, vis := range []foundry.Visibility{foundry.VisibilityFoundry, foundry.VisibilityOpen} {
		_, notices := mustConvert(t, w, foundry.Options{Visibility: vis})
		if dropped, yaml, ignored := noticeCount(notices, "foundry_documents_dropped"), noticeCount(notices, "foundry_yaml_skipped"), noticeCount(notices, "foundry_files_ignored"); dropped != 5 || yaml != 3 || ignored != 2 {
			t.Errorf("%s, from a World: %d documents dropped, %d YAML files skipped and %d files ignored, want 5, 3 and 2", vis, dropped, yaml, ignored)
		}
	}

	// Through the whole import: a database with two lines that are no
	// documents between two that are, beside a file that is ignored.
	mill := jsonOf(t, journal(idMill, "Mill", fvtt.OwnershipObserver, page("p", "Mill", "<p>Grinds flour.</p>")))
	db := string(mill) + "\n" + "\xff\n" + `{"_id":"torn000000000001","name":"To` + "\n" +
		string(jsonOf(t, journal("jjjjjjjjjjjjjjjj", "Well", fvtt.OwnershipObserver, page("p", "Well", "<p>Deep.</p>")))) + "\n"
	for name, tc := range map[string]struct {
		uploads          []bundle.Upload
		dropped, ignored int
	}{
		"in a zip":      {[]bundle.Upload{{Filename: "w.zip", Data: zipOf(t, file{name: "w/data/journal.db", data: []byte(db)}, file{name: "w/notes.json", data: []byte(`{"hello":"world"}`)})}}, 2, 1},
		"loose":         {[]bundle.Upload{{Filename: "journal.db", Data: []byte(db)}}, 2, 0},
		"nothing wrong": {[]bundle.Upload{{Filename: "journal.db", Data: []byte(strings.ReplaceAll(db, "\xff\n", ""))}, {Filename: "mill.json", Data: mill}}, 1, 0},
		"no database":   {[]bundle.Upload{{Filename: "mill.json", Data: mill}, {Filename: "notes.json", Data: []byte(`{"hello":"world"}`)}}, 0, 1},
	} {
		b, notices, err := foundry.ConvertUpload(context.Background(), tc.uploads, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		checkBundle(t, b, notices)
		if got := noticeCount(notices, "foundry_documents_dropped"); got != tc.dropped {
			t.Errorf("%s: foundry_documents_dropped = %d, want %d (notices %+v)", name, got, tc.dropped, notices)
		}
		if got := noticeCount(notices, "foundry_files_ignored"); got != tc.ignored {
			t.Errorf("%s: foundry_files_ignored = %d, want %d: a dropped document has a count of its own", name, got, tc.ignored)
		}
	}
}

// TestNoteToJournalNobodyCounted is the sixth review's finding through the
// whole import: a scene players may see, with a Note to a journal they may
// not, and the journal where the import does not read it. The reader counts
// some of these places and cannot count others (a database under another
// name is, for all it knows, no database of Foundry's); the label is the
// GM's in all of them, because that no longer rests on the count.
func TestNoteToJournalNobodyCounted(t *testing.T) {
	t.Parallel()
	const label = "GMF_note_label"
	sc := file{name: "docs/s.json", data: jsonOf(t, scene("ssssssssssssssss", "Keep", "", fvtt.OwnershipObserver,
		note("n1", "jGone00000000001", label, 2000, 2000), note("n2", "", "Gate", 2100, 2100)))}
	public := string(jsonOf(t, journal(idMill, "Mill", fvtt.OwnershipObserver, page("p", "Mill", "<p>Grinds flour.</p>")))) + "\n"
	gone := func(pad int) string {
		return string(jsonOf(t, journal("jGone00000000001", "Vault", fvtt.OwnershipNone, page("p", "P", "<p>the vault code"+strings.Repeat(" ", pad)+"</p>")))) + "\n"
	}
	world := func(files ...file) []bundle.Upload {
		return []bundle.Upload{{Filename: "world.zip", Data: zipOf(t, append([]file{sc}, files...)...)}}
	}
	damaged := zipOf(t, file{name: "w/data/journal.db", data: []byte(gone(0))})
	damaged = damaged[:len(damaged)-8]
	for name, tc := range map[string]struct {
		uploads []bundle.Upload
		// read: the journal was read, and the Pin points at its entry.
		read    bool
		dropped int
		// refused: the reader refuses the upload whole (a database line over
		// the size cap, since the seventh review: the line may be the newest
		// state of a document whose older line would be read in its place).
		refused bool
	}{
		"the journal read":               {world(file{name: "w/data/journal.db", data: []byte(public + gone(0))}), true, 0, false},
		"a line over the size cap":       {world(file{name: "w/data/journal.db", data: []byte(public + gone(17<<20))}), false, 0, true},
		"a database under another name":  {world(file{name: "w/data/journal.db", data: []byte(public)}, file{name: "w/data/journal-old.db", data: []byte(gone(0))}), false, 0, false},
		"a compendium database":          {world(file{name: "w/data/journal.db", data: []byte(public)}, file{name: "w/packs/journal.db", data: []byte(gone(0))}), false, 0, false},
		"a text file":                    {world(file{name: "w/data/journal.db", data: []byte(public)}, file{name: "w/vault.txt", data: []byte(gone(0))}), false, 0, false},
		"a damaged zip beside the world": {append(world(file{name: "w/data/journal.db", data: []byte(public)}), bundle.Upload{Filename: "journal.zip", Data: damaged}), false, 0, false},
		"not uploaded at all":            {world(file{name: "w/data/journal.db", data: []byte(public)}), false, 0, false},
	} {
		for _, vis := range []string{"foundry", "open"} {
			b, notices, err := foundry.ConvertUpload(context.Background(), tc.uploads, map[string]string{"visibility": vis})
			if tc.refused {
				if !errors.Is(err, bundle.ErrTooLarge) || b != nil {
					t.Errorf("%s (%s): err = %v, bundle = %v; want the upload refused as too large", name, vis, err, b != nil)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s (%s): %v", name, vis, err)
			}
			encoded := checkBundle(t, b, notices)
			if got := noticeCount(notices, "foundry_documents_dropped"); got != tc.dropped {
				t.Errorf("%s (%s): foundry_documents_dropped = %d, want %d", name, vis, got, tc.dropped)
			}
			m := findMap(t, b, "s:ssssssssssssssss")
			if m.GMPrivate || len(m.Pins) != 2 {
				t.Fatalf("%s (%s): map private = %v with %d pins", name, vis, m.GMPrivate, len(m.Pins))
			}
			entry, private := "p:ssssssssssssssss:n1", vis == "foundry"
			if tc.read {
				// The journal is private in Foundry's visibility, and its Pin.
				entry = "j:jGone00000000001"
			}
			for _, pin := range m.Pins {
				n := findNode(t, b, pin.NodeID)
				want := private && pin.NodeID == entry
				if pin.NodeID != entry && pin.NodeID != "p:ssssssssssssssss:n2" {
					t.Errorf("%s (%s): a Pin to %s", name, vis, pin.NodeID)
				}
				if pin.GMPrivate != want || n.GMPrivate != want {
					t.Errorf("%s (%s): the Pin to %s: pin private = %v, entry private = %v, want %v", name, vis, pin.NodeID, pin.GMPrivate, n.GMPrivate, want)
				}
			}
			if !strings.Contains(string(encoded), label) {
				t.Errorf("%s (%s): the label is gone; it is the GM's, not nobody's", name, vis)
			}
			for _, n := range b.Campaign.Nodes {
				if private && !n.GMPrivate && strings.Contains(fmt.Sprint(n.Name, n.Body, n.Tags, n.Aspects), label) {
					t.Errorf("%s (%s): the label is in the public entry %s", name, vis, n.ID)
				}
			}
		}
	}
}

// backstopNames are the attacks TestDeadlineBackstop runs scaled down: the
// junk the reader charges a floor for, its slowest database of documents and
// the converter's dearest text, one of each kind.
var backstopNames = []string{
	"junk/nedb-127", "junk/nedb-127-braces", "junk/level-10-folders", "junk/level-10-folders-braces",
	"junk/nedb-budget", "junk/nedb-budget-braces", "junk/level-budget",
	"combined5/flow-run-nedb-deep-rules", "soup/deep-rules", "level-dup-dense", "json/deep-arrays",
}

// backstopLate is how long after its time is up a conversion may return:
// half a second, the contract of one import, when time is held tight (see
// timed), and twenty times that otherwise.
func backstopLate() time.Duration {
	if timed() {
		return 500 * time.Millisecond
	}
	return 10 * time.Second
}

// TestDeadlineBackstop: the time an upload is given is the bound on what it
// costs, for every path the budgets do not charge. Six reviews each found
// one more of those (the last: thirty-three seconds of database lines that
// are no documents, in an upload of 130 KB), so the contract no longer rests
// on there being none: whatever the upload holds, the call is back within
// half a second of its time, with the refusal "foundry_too_slow" and no
// bundle, or with what it comes to unhurried.
//
// Each upload is converted unhurried and then with less and less time, down
// to a millisecond. Scaled down, as it runs with the other tests, that is
// one upload of each kind and a bound twenty times as wide; at the real
// sizes it is every attack there is, held to the half second:
//
//	FOUNDRY_FULL_SCALE=1 go test -run 'TestDeadlineBackstop' -v ./internal/foundry/
//
// Not parallel: the other tests would be what it measures.
func TestDeadlineBackstop(t *testing.T) {
	if testing.Short() {
		t.Skip("converts a dozen uploads several times over")
	}
	full := os.Getenv(fullScale) != ""
	for _, a := range attacks {
		if !full && (!slices.Contains(backstopNames, a.name) || raceEnabled && slowUnderRace(a)) {
			continue
		}
		t.Run(a.name, func(t *testing.T) {
			file := cmp.Or(a.file, "world.zip")
			uploads := append([]bundle.Upload{{Filename: file, Data: a.build(t, full)}}, looseOf(t, a, full)...)
			start := time.Now()
			b, _, _, unhurried := foundry.ConvertUploadWithin(context.Background(), uploads, nil, 0)
			whole := time.Since(start)
			if (b == nil) == (unhurried == nil) || uploadCode(unhurried) == "foundry_too_slow" {
				t.Fatalf("unhurried: err = %v (bundle %v)", unhurried, b != nil)
			}
			cut, latest := 0, time.Duration(0)
			// From most of what it takes down to a millisecond: the time is
			// up in a different step at each.
			givens := []time.Duration{whole * 3 / 4, whole / 2, whole / 4, whole / 10, whole / 40, 20 * time.Millisecond, 5 * time.Millisecond, time.Millisecond}
			if raceEnabled {
				// Everything is ten times slower there, and the race
				// detector is not after the clock: two points do.
				givens = []time.Duration{whole / 2, time.Millisecond}
			}
			givens = slices.DeleteFunc(givens, func(d time.Duration) bool { return d < time.Millisecond })
			for _, given := range givens {
				start := time.Now()
				b, notices, _, err := foundry.ConvertUploadWithin(context.Background(), uploads, nil, given)
				late := time.Since(start) - given
				latest = max(latest, late)
				switch code := uploadCode(err); {
				case code == "foundry_too_slow" && b == nil && notices == nil:
					cut++
					if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, bundle.ErrTooLarge) {
						t.Errorf("given %v: err = %v; the refusal must read as the upload's fault and nothing else", given, err)
					}
				case err == nil && b != nil && unhurried == nil:
				case err != nil && b == nil && unhurried != nil && code == uploadCode(unhurried) && errors.Is(err, bundle.ErrTooLarge) == errors.Is(unhurried, bundle.ErrTooLarge):
				default:
					t.Errorf("given %v: err = %v (bundle %v); unhurried it was %v", given, err, b != nil, unhurried)
				}
				if late > backstopLate() {
					t.Errorf("given %v, it was back %v after that, over %v", given, late, backstopLate())
				}
			}
			t.Logf("%-30s unhurried %v; stopped in %d of %d, at most %v late", a.name, whole.Round(time.Millisecond), cut, len(givens), latest.Round(time.Millisecond))
			// An upload that takes a while and is never stopped was not
			// asked: a millisecond is over long before it is read. (The
			// ones that are nothing but YAML are done in less.)
			if timed() && whole >= 50*time.Millisecond && cut == 0 {
				t.Errorf("never stopped, given as little as %v of the %v it takes", givens[len(givens)-1], whole)
			}
		})
	}
}
