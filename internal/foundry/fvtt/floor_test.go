package fvtt

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// The tests in this file hold the reader to what an item of a database may
// cost: a line of a NeDB file, an entry of a LevelDB table or log. None of
// them looks at a clock. An item's cost is pinned by what it allocates and
// by what it is charged, which is what bounds the time.

// levelDBRaw writes a LevelDB database from raw keys and values, in the
// order given, and returns its files as archive entries under dir.
func levelDBRaw(t testing.TB, dir string, compact bool, puts ...[2]string) []entry {
	t.Helper()
	tmp := t.TempDir()
	db, err := leveldb.OpenFile(tmp, nil)
	if err != nil {
		t.Fatalf("leveldb open: %v", err)
	}
	batch := new(leveldb.Batch)
	for _, put := range puts {
		batch.Put([]byte(put[0]), []byte(put[1]))
	}
	if err := db.Write(batch, nil); err != nil {
		t.Fatalf("leveldb write: %v", err)
	}
	if compact {
		if err := db.CompactRange(util.Range{}); err != nil {
			t.Fatalf("leveldb compact: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("leveldb close: %v", err)
	}
	return levelFiles(t, tmp, dir)
}

// mallocs runs fn and returns the allocations the process made meanwhile.
// Not for parallel tests.
func mallocs(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.Mallocs - before.Mallocs
}

var realJournal = entry{"w/real.json", []byte(`{"_id":"jReal00000000001","name":"Real","pages":[]}`)}

// TestJunkItemsAllocateNothing is the clock-free form of what made 127 MiB
// of two-byte lines cost half a minute: an item that is not a document must
// not allocate. json.Valid built an error for each, ten allocations a line.
// The upload is read with a few items and with many, and the difference is
// what the items cost.
func TestJunkItemsAllocateNothing(t *testing.T) {
	const few, many = 100, 20_100
	perItem := func(t *testing.T, upload func(n int) []File) float64 {
		t.Helper()
		var cost [2]uint64
		for i, n := range []int{few, many} {
			files := upload(n)
			cost[i] = mallocs(func() {
				if _, err := Read(files); err != nil {
					t.Fatalf("Read with %d items: %v", n, err)
				}
			})
		}
		return (float64(cost[1]) - float64(cost[0])) / (many - few)
	}
	for name, line := range map[string]string{
		"a byte that is no text": "\xff", "an open brace": "{", "a letter": "x", "an open string": `"a`,
		"a number": "1", "half an object": `{"_id":`, "an open array": "[", "nothing": "", "a closing brace": "}",
	} {
		t.Run("nedb line: "+name, func(t *testing.T) {
			got := perItem(t, func(n int) []File {
				db := strings.Repeat(line+"\n", n)
				return []File{{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", []byte(db)}, realJournal)}}
			})
			t.Logf("%.3f allocations a line", got)
			if got > 0.05 {
				t.Errorf("%.2f allocations for each line %q: a line that is not a document must cost its bytes and no more", got, line)
			}
		})
	}
	for name, value := range map[string]string{
		"a letter": "x", "an open brace": "{", "a number": "1", "nothing": "", "a byte that is no text": "\xff", "half an object": `{"name":`,
	} {
		for _, compact := range []bool{false, true} {
			t.Run(fmt.Sprintf("leveldb value: %s, compacted %v", name, compact), func(t *testing.T) {
				got := perItem(t, func(n int) []File {
					puts := make([][2]string, n)
					for i := range puts {
						puts[i] = [2]string{fmt.Sprintf("!journal!j%015x", i), value}
					}
					return []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", compact, puts...), realJournal)...)}}
				})
				t.Logf("%.3f allocations a value", got)
				// goleveldb allocates per block and per batch, a fraction of
				// an allocation per entry.
				if got > 0.5 {
					t.Errorf("%.2f allocations for each value %q: a value that is not a document must cost its bytes and no more", got, value)
				}
			})
		}
	}
}

// TestItemFloorBoundsItems: an upload cannot hold more database items than
// its budget pays the floor for, however small they are. Under the small
// limits the budget is 64 KiB, which is 512 items.
func TestItemFloorBoundsItems(t *testing.T) {
	t.Parallel()
	lim := smallLimits()
	keyed := func(n int, key func(i int) string, value string) [][2]string {
		puts := make([][2]string, n)
		for i := range puts {
			puts[i] = [2]string{key(i), value}
		}
		return puts
	}
	journalKey := func(i int) string { return fmt.Sprintf("!journal!j%015x", i) }
	uploads := map[string]func(n int) []File{
		"blank NeDB lines, zipped": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", []byte(strings.Repeat("\n", n))}, realJournal)}}
		},
		"junk NeDB lines, zipped": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", []byte(strings.Repeat("\xff\n", n))}, realJournal)}}
		},
		"junk NeDB lines, loose": func(n int) []File {
			return []File{{Name: "journal.db", Data: []byte(strings.Repeat("{\n", n))}, {Name: "real.json", Data: realJournal.data}}
		},
		"the history of one NeDB id": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", []byte(strings.Repeat(`{"_id":"a","name":"A","content":"x"}`+"\n", n))})}}
		},
		"deleted NeDB lines": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", []byte(strings.Repeat(`{"_id":"a","$$deleted":true}`+"\n", n))}, realJournal)}}
		},
		"LevelDB values in a table": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", true, keyed(n, journalKey, "x")...), realJournal)...)}}
		},
		"LevelDB values in a log": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", false, keyed(n, journalKey, "x")...), realJournal)...)}}
		},
		// goleveldb replays every one of them, and hands out one key.
		"one LevelDB key written again and again": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", false, keyed(n, func(int) string { return "k" }, "")...), realJournal)...)}}
		},
		"LevelDB keys of no collection": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/scenes", true, keyed(n, func(i int) string { return fmt.Sprintf("%05x", i) }, "")...), realJournal)...)}}
		},
		"embedded LevelDB documents without a parent": func(n int) []File {
			return []File{{Name: "w.zip", Data: zipOf(t, append(levelDBRaw(t, "w/data/journal", true,
				keyed(n, func(i int) string { return fmt.Sprintf("!journal.pages!jGone00000000001.p%015x", i) }, "{}")...), realJournal)...)}}
		},
	}
	// A database built by hand: a manifest of n more records than it needs,
	// or a log of n batches that hold nothing.
	opening := append(append(uv(tagComparer), lenBytes(comparer)...), uv(tagJournalNum, 3, tagNextFileNum, 9, tagSeqNum, 7)...)
	uploads["records of a LevelDB manifest"] = func(n int) []File {
		records := [][]byte{opening}
		for range n {
			records = append(records, uv(tagSeqNum, 7))
		}
		return []File{{Name: "w.zip", Data: zipOf(t, realJournal,
			entry{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")}, entry{"w/data/journal/MANIFEST-000001", manifestOf(t, records...)})}}
	}
	uploads["empty batches of a LevelDB log"] = func(n int) []File {
		batches := make([][]byte, n)
		for i := range batches {
			batches[i] = make([]byte, batchHeaderLen)
		}
		return []File{{Name: "w.zip", Data: zipOf(t, realJournal,
			entry{"w/data/journal/CURRENT", []byte("MANIFEST-000001\n")}, entry{"w/data/journal/MANIFEST-000001", manifestOf(t, opening)},
			entry{"w/data/journal/000003.log", manifestOf(t, batches...)})}}
	}
	for name, upload := range uploads {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// 100 items are 12.5 KiB of floor (25 KiB for a zipped NeDB
			// file, which is streamed twice).
			w, err := readWith(upload(100), lim)
			if err != nil || len(w.Journals) != 1 {
				t.Fatalf("100 items: err = %v, want the upload read", err)
			}
			// Read, and not merely passed over: a database that does not
			// open is counted, and then its items cost nothing.
			if strings.Contains(name, "LevelDB") && w.IgnoredFiles != w.DroppedDocuments {
				t.Fatalf("100 items: %d files ignored beside %d dropped documents; the fixture's database did not open", w.IgnoredFiles-w.DroppedDocuments, w.DroppedDocuments)
			}
			// 600 are 75 KiB, more than the budget.
			if _, err := readWith(upload(600), lim); !errors.Is(err, ErrTooLarge) {
				t.Errorf("600 items of a few bytes each: err = %v, want ErrTooLarge: each counts for %d bytes of the %d KiB budget", err, itemFloor, lim.expanded>>10)
			}
		})
	}
}

// TestItemFloorLeavesRealItemsAlone: the floor is a floor. A database whose
// lines and entries have the size real ones have is charged its bytes,
// exactly as before there was one.
func TestItemFloorLeavesRealItemsAlone(t *testing.T) {
	t.Parallel()
	charged := func(t *testing.T, files []File) int64 {
		t.Helper()
		r := newReader(defaultLimits())
		if err := r.readAll(files); err != nil {
			t.Fatal(err)
		}
		if len(r.world.Journals) != 50 {
			t.Fatalf("%d journals, want 50", len(r.world.Journals))
		}
		return r.lim.expanded - r.left
	}
	text := strings.Repeat("lorem ipsum ", 12) // 144 bytes: a short real page
	t.Run("nedb", func(t *testing.T) {
		t.Parallel()
		var db []byte
		for i := range 50 {
			db = append(db, mustJSON(t, obj{"_id": fmt.Sprintf("j%015x", i), "name": "J", "content": text})...)
			db = append(db, '\n')
		}
		// Streamed twice, charged twice, and nothing on top.
		if got, want := charged(t, []File{{Name: "w.zip", Data: zipOf(t, entry{"w/data/journal.db", db})}}), int64(2*len(db)); got != want {
			t.Errorf("charged %d bytes for a NeDB file of %d, want %d", got, len(db), want)
		}
	})
	t.Run("leveldb log", func(t *testing.T) {
		t.Parallel()
		var puts [][2]string
		values := 0
		for i := range 50 {
			id := fmt.Sprintf("j%015x", i)
			journal := mustJSON(t, obj{"_id": id, "name": "A journal of this world, number " + id, "pages": []any{"p000000000000001"}, "ownership": obj{"default": 0}})
			page := mustJSON(t, obj{"_id": "p000000000000001", "name": "P", "type": "text", "text": obj{"content": text}})
			puts = append(puts, [2]string{"!journal!" + id, string(journal)}, [2]string{"!journal.pages!" + id + ".p000000000000001", string(page)})
			values += len(journal) + len(page)
		}
		entries := levelDBRaw(t, "w/data/journal", false, puts...)
		files := 0
		for _, e := range entries {
			if isLevelFile(strings.ToLower(e.name[strings.LastIndexByte(e.name, '/')+1:])) {
				files += len(e.data)
			}
		}
		// The directory's files, inflated, and each value as it is decoded;
		// and the floor for the few short records every manifest opens with.
		got, want := charged(t, []File{{Name: "w.zip", Data: zipOf(t, entries...)}}), int64(files+values)
		if got < want || got > want+4*itemFloor {
			t.Errorf("charged %d bytes for a database of %d bytes with %d bytes of values, want %d and at most %d more", got, files, values, want, 4*itemFloor)
		}
	})
}
