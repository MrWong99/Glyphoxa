package fvtt

import (
	"bytes"
	"sync"
	"testing"
)

func assetWorld(t testing.TB, lim limits, names ...string) *World {
	t.Helper()
	entries := []entry{{"j.json", mustJSON(t, journalWithID("j", "J"))}}
	for _, n := range names {
		entries = append(entries, entry{n, []byte("data of " + n)})
	}
	w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, entries...)}}, lim)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return w
}

func TestAssetLookup(t *testing.T) {
	t.Parallel()
	w := assetWorld(t, defaultLimits(),
		"myworld/assets/a.webp",
		"myworld/assets/My Map #2.PNG",
		"myworld/scenes/a.webp",
		"myworld/tokens/unique.png",
		"myworld/x/dup.png",
		"myworld/y/dup.png",
		"top.jpg",
		"deep/top.jpg",
		"myworld/assets/100%.png",
	)
	cases := []struct {
		src  string
		want string // archive name, "" for no match
	}{
		// The archive starts at the world folder, the src at Data/.
		{"worlds/myworld/assets/a.webp", "myworld/assets/a.webp"},
		{"myworld/assets/a.webp", "myworld/assets/a.webp"},
		// The folder was renamed before zipping: the longest shared tail decides.
		{"worlds/renamed/assets/a.webp", "myworld/assets/a.webp"},
		{"worlds/renamed/scenes/a.webp", "myworld/scenes/a.webp"},
		{"assets/a.webp", "myworld/assets/a.webp"},
		// Only the file name is shared, and two entries carry it.
		{"a.webp", ""},
		{"modules/other/a.webp", ""},
		{"worlds/myworld/x/dup.png", "myworld/x/dup.png"},
		{"elsewhere/dup.png", ""},
		// A bare file name counts when it is unique.
		{"unique.png", "myworld/tokens/unique.png"},
		{"modules/some-module/art/unique.png", "myworld/tokens/unique.png"},
		// An exact path beats a longer path that merely ends the same way.
		{"top.jpg", "top.jpg"},
		{"deep/top.jpg", "deep/top.jpg"},
		// Query, fragment, percent-encoding, case, slashes.
		{"worlds/myworld/assets/a.webp?1699999999", "myworld/assets/a.webp"},
		{"worlds/myworld/assets/a.webp#frag", "myworld/assets/a.webp"},
		{"worlds/myworld/assets/My%20Map%20%232.PNG", "myworld/assets/My Map #2.PNG"},
		{"worlds/myworld/assets/my map #2.png", "myworld/assets/My Map #2.PNG"},
		{`worlds\myworld\assets\A.WEBP`, "myworld/assets/a.webp"},
		{"/worlds/myworld/assets/a.webp", "myworld/assets/a.webp"},
		{"./worlds/myworld/./assets/../assets/a.webp", "myworld/assets/a.webp"},
		{"  worlds/myworld/assets/a.webp  ", "myworld/assets/a.webp"},
		// A malformed escape is taken literally.
		{"worlds/myworld/assets/100%.png", "myworld/assets/100%.png"},
		// Never fetched.
		{"https://example.com/myworld/assets/a.webp", ""},
		{"HTTP://example.com/unique.png", ""},
		{"//cdn.example.com/unique.png", ""},
		{"s3://bucket/unique.png", ""},
		{"data:image/png;base64,AAAA", ""},
		{"blob:unique.png", ""},
		{"", ""},
		{"   ", ""},
		{"?x=1", ""},
		{"/", ""},
		{"missing.png", ""},
		{"worlds/myworld/assets", ""},
	}
	for _, c := range cases {
		data, ok := w.Asset(c.src)
		got := ""
		if ok {
			got = string(bytes.TrimPrefix(data, []byte("data of ")))
		}
		if got != c.want {
			t.Errorf("Asset(%q) = %q, want %q", c.src, got, c.want)
		}
	}
}

func TestAssetNilSafety(t *testing.T) {
	t.Parallel()
	var w *World
	if _, ok := w.Asset("a.png"); ok {
		t.Errorf("nil World served an asset")
	}
	if _, ok := (&World{}).Asset("a.png"); ok {
		t.Errorf("zero World served an asset")
	}
}

func TestAssetLimits(t *testing.T) {
	t.Parallel()
	lim := smallLimits() // asset 8 KiB, expanded 64 KiB
	entries := []entry{
		{"j.json", mustJSON(t, journalWithID("j", "J"))},
		{"big.png", make([]byte, 9<<10)},
	}
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "k"} {
		entries = append(entries, entry{n + ".png", make([]byte, 7<<10)})
	}
	w, err := readWith([]File{{Name: "w.zip", Data: zipOf(t, entries...)}}, lim)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := w.Asset("big.png"); ok {
		t.Errorf("an asset over the per-asset limit was served")
	}
	// Asking for the same image again is free...
	for range 20 {
		if data, ok := w.Asset("a.png"); !ok || len(data) != 7<<10 {
			t.Fatalf("repeat lookup of a.png failed")
		}
	}
	// ...but every distinct one draws on the inflation allowance until it is
	// gone: nine 7 KiB assets do not fit in what 64 KiB has left.
	served := 0
	for _, n := range []string{"b", "c", "d", "e", "f", "g", "h", "i", "k"} {
		if _, ok := w.Asset(n + ".png"); ok {
			served++
		}
	}
	if served != 8 {
		t.Errorf("served %d of 9 distinct assets, want 8: a.png and eight more are 63 KiB of the 64 KiB allowance", served)
	}
	// Going back to an earlier asset means inflating it again, and there is
	// nothing left to pay for that.
	if _, ok := w.Asset("a.png"); ok {
		t.Errorf("an asset was inflated again after the allowance ran out")
	}

	// A loose upload over the limit is refused too.
	loose, err := readWith([]File{
		{Name: "j.json", Data: mustJSON(t, journalWithID("j", "J"))},
		{Name: "huge.png", Data: append([]byte("\x89PNG\x00"), make([]byte, 9<<10)...)},
	}, lim)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loose.Asset("huge.png"); ok {
		t.Errorf("an oversized loose asset was served")
	}
}

func TestAssetConcurrentLookups(t *testing.T) {
	t.Parallel()
	w := assetWorld(t, defaultLimits(), "w/a.png", "w/b.png", "w/c.png")
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := []string{"a", "b", "c"}[i%3]
			if data, ok := w.Asset("worlds/w/" + name + ".png"); !ok || string(data) != "data of w/"+name+".png" {
				t.Errorf("Asset(%s) = %q, %v", name, data, ok)
			}
		}()
	}
	wg.Wait()
}
