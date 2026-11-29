package foundry

import (
	"archive/zip"
	"bytes"
	"fmt"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
)

// TestYAMLNames: which names count as YAML, and that counting them in a zip
// reads its directory and nothing else.
//
// Not parallel: it counts allocations.
func TestYAMLNames(t *testing.T) {
	for name, want := range map[string]bool{
		"a.yml": true, "a.yaml": true, "A.YML": true, "a.YaMl": true, "packs/lore/a.yml": true, `C:\packs\a.yaml`: true,
		"a.b.yml": true, "__macosx.yml": true, "a/._x/b.yml": true,
		"": false, "yml": false, ".yml": false, ".yaml": false, "a.yml.json": false, "a.yml/b.json": false, "a.yam": false, "a.yamll": false,
		"a.json": false, "a": false, "._a.yml": false, "packs/._a.yml": false, "__MACOSX/a.yml": false, "x/__macosx/y/a.yaml": false,
	} {
		if got := isYAMLName([]byte(name)); got != want {
			t.Errorf("isYAMLName(%q) = %v, want %v", name, got, want)
		}
	}

	// As many entries as an archive may list, every second one YAML: counted
	// from the directory, without an allocation for any of them.
	const entries = 20_000
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i := range entries {
		ext := []string{"yml", "json"}[i%2]
		if _, err := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("packs/lore/%06d.%s", i, ext), Method: zip.Store}); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	uploads := []bundle.Upload{{Filename: "pack.zip", Data: buf.Bytes()}, {Filename: "loose.yaml", Data: []byte("a: 1")}, {Filename: "loose.json", Data: []byte("{}")}}
	if got := yamlNames(uploads); got != entries/2+1 {
		t.Errorf("yamlNames = %d, want %d", got, entries/2+1)
	}
	if allocs := testing.AllocsPerRun(5, func() { yamlNames(uploads) }); allocs != 0 {
		t.Errorf("counting the names allocates %v times", allocs)
	}

	// Whatever the bytes, it is a count and no panic: the directory cut
	// anywhere, and an end record that points nowhere.
	data := buf.Bytes()
	for cut := len(data) - 200; cut < len(data); cut++ {
		zipYAMLNames(data[:cut])
	}
	tail := bytes.Clone(data[len(data)-zipEndBytes:])
	for i := 4; i < zipEndBytes; i++ {
		broken := bytes.Clone(tail)
		broken[i] = 0xff
		zipYAMLNames(broken)
		zipYAMLNames(append(bytes.Clone(data[:len(data)-zipEndBytes]), broken...))
	}
}
