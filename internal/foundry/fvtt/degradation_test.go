package fvtt

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestLegacyDBUnverified(t *testing.T) {
	t.Parallel()
	jLine := append(mustJSON(t, journalWithID("j1", "Journal")), '\n')
	sLine := append(mustJSON(t, obj{"_id": "s1", "name": "Scene", "width": 1000, "height": 1000}), '\n')

	t.Run("loose nedb without manifest", func(t *testing.T) {
		t.Parallel()
		w, err := Read([]File{{Name: "journal.db", Data: jLine}})
		if err != nil {
			t.Fatal(err)
		}
		if w.LegacyDBUnverified != 1 {
			t.Errorf("LegacyDBUnverified = %d, want 1", w.LegacyDBUnverified)
		}
	})

	t.Run("zipped nedb without manifest counts each file read", func(t *testing.T) {
		t.Parallel()
		z := zipOf(t, entry{"w/data/journal.db", jLine}, entry{"w/data/scenes.db", sLine})
		w, err := Read([]File{{Name: "w.zip", Data: z}})
		if err != nil {
			t.Fatal(err)
		}
		if w.LegacyDBUnverified != 2 {
			t.Errorf("LegacyDBUnverified = %d, want 2", w.LegacyDBUnverified)
		}
	})

	t.Run("nedb with core 10 manifest is verified", func(t *testing.T) {
		t.Parallel()
		manifest := mustJSON(t, obj{"title": "Old", "coreVersion": "10.312"})
		z := zipOf(t, entry{"w/data/journal.db", jLine}, entry{"w/world.json", manifest})
		w, err := Read([]File{{Name: "w.zip", Data: z}})
		if err != nil {
			t.Fatal(err)
		}
		if w.LegacyDBUnverified != 0 {
			t.Errorf("LegacyDBUnverified = %d, want 0", w.LegacyDBUnverified)
		}
	})

	t.Run("nedb with core 11 manifest stays refused", func(t *testing.T) {
		t.Parallel()
		manifest := mustJSON(t, obj{"title": "New", "coreVersion": "11.315"})
		z := zipOf(t, entry{"w/data/journal.db", jLine}, entry{"w/world.json", manifest})
		if _, err := Read([]File{{Name: "w.zip", Data: z}}); !errors.Is(err, ErrNoDocuments) {
			t.Errorf("err = %v, want ErrNoDocuments", err)
		}
	})
}

func TestLookupAssetAllowanceExhausted(t *testing.T) {
	t.Parallel()

	t.Run("scan allowance exhausted vs missing", func(t *testing.T) {
		t.Parallel()
		doc := mustJSON(t, journalWithID("j", "J"))
		img := []byte("png")
		z := zipOf(t,
			entry{"w/j.json", doc},
			entry{"a/" + strings.Repeat("x", 60) + "/map.png", img},
			entry{"b/" + strings.Repeat("y", 60) + "/map.png", img},
		)
		w, err := Read([]File{{Name: "w.zip", Data: z}})
		if err != nil {
			t.Fatal(err)
		}
		// Missing filename (no candidate in byName) stays AssetMissing.
		if _, st := w.LookupAsset("nowhere/nope.png"); st != AssetMissing {
			t.Errorf("missing asset status = %v, want AssetMissing", st)
		}
		// Exhaust the scan allowance directly to keep the unit test instant.
		store := w.assets.(*assetStore)
		store.scan = 1
		if _, st := w.LookupAsset("other/map.png"); st != AssetAllowanceExhausted {
			t.Errorf("scan-exhausted status = %v, want AssetAllowanceExhausted", st)
		}
		// Cached miss remembers exhaustion.
		if _, st := w.LookupAsset("other/map.png"); st != AssetAllowanceExhausted {
			t.Errorf("cached scan-exhausted status = %v, want AssetAllowanceExhausted", st)
		}
	})

	t.Run("zip read allowance exhausted", func(t *testing.T) {
		t.Parallel()
		const padding = 1 << 20
		doc := mustJSON(t, journalWithID("j", "J"))
		img := []byte("png")
		z := zipOfRaw(t,
			rawEntry{"w/j.json", emptyBlocks(0, doc), doc},
			rawEntry{"w/a.png", emptyBlocks(padding, img), img},
			rawEntry{"w/b.png", emptyBlocks(padding, img), img},
		)
		w, err := Read([]File{{Name: "w.zip", Data: z}})
		if err != nil {
			t.Fatal(err)
		}
		var exhausted int
		for i := range 30 {
			_, st := w.LookupAsset(fmt.Sprintf("w/%c.png", 'a'+i%2))
			if st == AssetAllowanceExhausted {
				exhausted++
			}
		}
		if exhausted == 0 {
			t.Fatal("expected zip read allowance exhaustion to report AssetAllowanceExhausted")
		}
	})
}
