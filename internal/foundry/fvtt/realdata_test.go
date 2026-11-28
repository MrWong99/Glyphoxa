package fvtt

import (
	"archive/zip"
	"bytes"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// TestRealWorld reads a real Foundry world folder from disk. It is opt-in
// (FVTT_REALDATA=<world folder>) because no third-party world belongs in this
// repository; the fixtures built in Go cover the default suite.
func TestRealWorld(t *testing.T) {
	root := os.Getenv("FVTT_REALDATA")
	if root == "" {
		t.Skip("FVTT_REALDATA not set")
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(filepath.Dir(root), p)
		if err != nil {
			return err
		}
		if d.Name() == ".git" || bytes.Contains([]byte(filepath.ToSlash(rel)), []byte("/.git/")) {
			return nil
		}
		w, err := zw.CreateHeader(&zip.FileHeader{Name: filepath.ToSlash(rel), Method: zip.Store})
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	w, err := Read([]File{{Name: "world.zip", Data: buf.Bytes()}})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	pages, notes, levels, images, resolved := 0, 0, 0, 0, 0
	for _, j := range w.Journals {
		pages += len(j.Pages)
	}
	for _, s := range w.Scenes {
		notes += len(s.Notes)
		levels += len(s.Levels)
		for _, l := range s.Levels {
			images++
			if _, ok := w.Asset(l.Src); ok {
				resolved++
			}
		}
	}
	withSystem, nodes := 0, 0
	var count func(v any)
	count = func(v any) {
		nodes++
		switch t := v.(type) {
		case map[string]any:
			for _, e := range t {
				count(e)
			}
		case []any:
			for _, e := range t {
				count(e)
			}
		}
	}
	for _, a := range w.Actors {
		if len(a.System) > 0 {
			withSystem++
			count(a.System)
		}
	}
	t.Logf("system data values kept: %d of a budget of %d", nodes, defaultLimits().systemNodes)
	t.Logf("title=%q system=%q core=%q", w.Title, w.System, w.CoreVersion)
	t.Logf("journals=%d pages=%d actors=%d (with system data %d) scenes=%d levels=%d notes=%d folders=%d ignored=%d",
		len(w.Journals), pages, len(w.Actors), withSystem, len(w.Scenes), levels, notes, len(w.Folders), w.IgnoredFiles)
	t.Logf("scene backgrounds=%d resolved from the upload=%d", images, resolved)
	for _, s := range w.Scenes {
		src := ""
		if len(s.Levels) > 0 {
			src = s.Levels[0].Src
		}
		t.Logf("scene %q %dx%d grid=%d/%d pad=%v notes=%d src=%q", s.Name, s.Width, s.Height, s.GridType, s.GridSize, s.Padding, len(s.Notes), src)
	}
	for _, j := range w.Journals {
		t.Logf("journal %q pages=%d", j.Name, len(j.Pages))
	}
	types := map[string]int{}
	for _, a := range w.Actors {
		types[a.Type]++
	}
	t.Logf("actor types: %v", types)
}
