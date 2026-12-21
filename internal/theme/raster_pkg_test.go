package theme_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/theme"
)

var (
	samplePNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	sampleJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 16, 'J', 'F', 'I', 'F', 0}
	sampleWebP = []byte{'R', 'I', 'F', 'F', 0x24, 0, 0, 0, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
	sampleGIF  = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	sampleSVG  = []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" fill="#121a21"/></svg>`)
)

func TestValidateRaster_AllowedAndRejected(t *testing.T) {
	t.Parallel()
	good := []struct {
		file   string
		data   []byte
		wantCT string
		wantEx string
	}{
		{"bg.png", samplePNG, theme.ContentTypePNG, "png"},
		{"bg.jpg", sampleJPEG, theme.ContentTypeJPEG, "jpg"},
		{"bg.JPEG", sampleJPEG, theme.ContentTypeJPEG, "jpg"},
		{"bg.webp", sampleWebP, theme.ContentTypeWebP, "webp"},
	}
	for _, tc := range good {
		ct, ext, err := theme.ValidateRaster(tc.file, tc.data)
		if err != nil {
			t.Fatalf("ValidateRaster(%s): %v", tc.file, err)
		}
		if ct != tc.wantCT || ext != tc.wantEx {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.file, ct, ext, tc.wantCT, tc.wantEx)
		}
	}

	bad := []struct {
		name string
		file string
		data []byte
	}{
		{"gif extension", "anim.gif", sampleGIF},
		{"gif disguised as png", "anim.png", sampleGIF},
		{"png disguised as jpg", "pic.jpg", samplePNG},
		{"jpg disguised as webp", "pic.webp", sampleJPEG},
		{"html disguised as png", "xss.png", []byte("<html><script>alert(1)</script></html>")},
		{"empty raster", "bg.png", nil},
		{"oversized >4MiB", "big.png", append(append([]byte(nil), samplePNG...), make([]byte, theme.MaxRasterBytes)...)},
		{"unknown extension", "bg.bmp", samplePNG},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, err := theme.ValidateRaster(tc.file, tc.data); err == nil {
				t.Fatalf("ValidateRaster accepted %s", tc.name)
			} else if !errors.Is(err, theme.ErrValidation) {
				t.Errorf("err %v does not wrap ErrValidation", err)
			}
		})
	}
}

type zipEntry struct {
	name string
	data []byte
	mode os.FileMode
}

func buildZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func colorOnlyManifest() []byte {
	return []byte(`{
		"schema_version": 1,
		"name": "Ember Hall",
		"description": "Warm hearthstone palette.",
		"mode": "dark",
		"seeds": {
			"background": "#1a1412",
			"foreground": "#f4ece6",
			"primary": "#9b3b1e",
			"primaryForeground": "#ffffff",
			"accent": "#e3b341"
		}
	}`)
}

func wallpaperManifest() []byte {
	return []byte(`{
		"schema_version": 1,
		"name": "Starlit Keep",
		"mode": "dark",
		"seeds": {
			"background": "#121a21",
			"foreground": "#e8eff4",
			"primary": "#26736a",
			"primaryForeground": "#ffffff",
			"accent": "#e3b341"
		},
		"wallpapers": {
			"app": {"src": "assets/sky.svg", "opacity": 0.9, "veil": "subtle"},
			"session": {"src": "assets/table.png", "rendering": "pixelated"}
		}
	}`)
}

func TestImportExportPackage_RoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("standalone color-only json", func(t *testing.T) {
		t.Parallel()
		pkg, err := theme.ImportPackage("ember.json", colorOnlyManifest())
		if err != nil {
			t.Fatalf("ImportPackage json: %v", err)
		}
		if pkg.Manifest.Name != "Ember Hall" || len(pkg.Assets) != 0 {
			t.Fatalf("unexpected pkg: %+v", pkg)
		}
		exp, err := theme.ExportPackage(pkg.Manifest, pkg.Assets)
		if err != nil {
			t.Fatalf("ExportPackage: %v", err)
		}
		if exp.ContentType != "application/json" || exp.Filename != "ember-hall.json" {
			t.Fatalf("exported meta = (%q, %q)", exp.Filename, exp.ContentType)
		}
		re, err := theme.ImportPackage(exp.Filename, exp.Data)
		if err != nil {
			t.Fatalf("re-import json: %v", err)
		}
		if re.Manifest.Name != pkg.Manifest.Name {
			t.Errorf("round-trip name = %q, want %q", re.Manifest.Name, pkg.Manifest.Name)
		}
	})

	t.Run("asset-bearing zip", func(t *testing.T) {
		t.Parallel()
		z := buildZip(t, []zipEntry{
			{name: "assets/", mode: os.ModeDir | 0o755},
			{name: "theme.json", data: wallpaperManifest()},
			{name: "assets/sky.svg", data: sampleSVG},
			{name: "assets/table.png", data: samplePNG},
		})
		pkg, err := theme.ImportPackage("starlit.zip", z)
		if err != nil {
			t.Fatalf("ImportPackage zip: %v", err)
		}
		if len(pkg.Assets) != 2 {
			t.Fatalf("assets = %d, want 2", len(pkg.Assets))
		}
		exp, err := theme.ExportPackage(pkg.Manifest, pkg.Assets)
		if err != nil {
			t.Fatalf("ExportPackage zip: %v", err)
		}
		if exp.ContentType != "application/zip" || exp.Filename != "starlit-keep.zip" {
			t.Fatalf("exported meta = (%q, %q)", exp.Filename, exp.ContentType)
		}
		re, err := theme.ImportPackage(exp.Filename, exp.Data)
		if err != nil {
			t.Fatalf("re-import zip: %v", err)
		}
		if len(re.Assets) != 2 || re.Assets["app"].SHA256 != pkg.Assets["app"].SHA256 || re.Assets["session"].SHA256 != pkg.Assets["session"].SHA256 {
			t.Fatalf("round-trip assets drifted: %+v", re.Assets)
		}
	})
}

func TestImportPackage_AdversarialZipRejections(t *testing.T) {
	t.Parallel()

	// Build a zip with >10 entries.
	manyEntries := []zipEntry{{name: "theme.json", data: colorOnlyManifest()}}
	for i := range theme.MaxZipEntries {
		manyEntries = append(manyEntries, zipEntry{name: fmt.Sprintf("assets/f%d.png", i), data: samplePNG})
	}

	// Build a zip bomb (>20 MiB uncompressed across multiple 3.5 MiB entries that compress tiny).
	// Each entry stays under 4 MiB raster cap so the cumulative 20 MiB cap is triggered.
	chunk := append(append([]byte(nil), samplePNG...), bytes.Repeat([]byte{0}, 3_500_000)...)
	bombEntries := []zipEntry{{name: "theme.json", data: colorOnlyManifest()}}
	for i := range 7 { // 7 * 3.5 MB = 24.5 MB > 20 MiB
		bombEntries = append(bombEntries, zipEntry{name: fmt.Sprintf("assets/b%d.png", i), data: chunk})
	}

	cases := []struct {
		name     string
		filename string
		data     []byte
		want     string
	}{
		{
			name:     "standalone json with wallpapers",
			filename: "bad.json",
			data:     wallpaperManifest(),
			want:     "color-only",
		},
		{
			name:     "zip bytes with json extension",
			filename: "fake.json",
			data:     buildZip(t, []zipEntry{{name: "theme.json", data: colorOnlyManifest()}}),
			want:     "ZIP",
		},
		{
			name:     "json bytes with zip extension",
			filename: "fake.zip",
			data:     colorOnlyManifest(),
			want:     "ZIP",
		},
		{
			name:     "missing theme.json",
			filename: "no-manifest.zip",
			data:     buildZip(t, []zipEntry{{name: "assets/sky.svg", data: sampleSVG}}),
			want:     "theme.json",
		},
		{
			name:     "too many entries (>10)",
			filename: "many.zip",
			data:     buildZip(t, manyEntries),
			want:     "entries",
		},
		{
			name:     "zip-slip parent traversal",
			filename: "slip.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: colorOnlyManifest()},
				{name: "../evil.png", data: samplePNG},
			}),
			want: "traversal",
		},
		{
			name:     "zip-slip nested traversal",
			filename: "slip2.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: colorOnlyManifest()},
				{name: "assets/../../evil.png", data: samplePNG},
			}),
			want: "traversal",
		},
		{
			name:     "absolute path entry",
			filename: "abs.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: colorOnlyManifest()},
				{name: "/etc/passwd", data: []byte("root:x:0:0")},
			}),
			want: "relative",
		},
		{
			name:     "symlink entry",
			filename: "sym.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: colorOnlyManifest()},
				{name: "assets/link.png", data: []byte("/etc/passwd"), mode: os.ModeSymlink | 0o777},
			}),
			want: "symlink",
		},
		{
			name:     "nested archive",
			filename: "nested.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: colorOnlyManifest()},
				{name: "assets/inner.zip", data: []byte("PK\x03\x04")},
			}),
			want: "nested",
		},
		{
			name:     "unreferenced asset file",
			filename: "extra.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: colorOnlyManifest()},
				{name: "assets/stray.png", data: samplePNG},
			}),
			want: "unreferenced",
		},
		{
			name:     "missing referenced asset",
			filename: "missing.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: wallpaperManifest()},
				{name: "assets/sky.svg", data: sampleSVG},
			}),
			want: "missing asset",
		},
		{
			name:     "adversarial SVG inside zip",
			filename: "xss.zip",
			data: buildZip(t, []zipEntry{
				{name: "theme.json", data: wallpaperManifest()},
				{name: "assets/sky.svg", data: []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><script>alert(1)</script></svg>`)},
				{name: "assets/table.png", data: samplePNG},
			}),
			want: "forbidden",
		},
		{
			name:     "zip bomb exceeding 20 MiB uncompressed",
			filename: "bomb.zip",
			data:     buildZip(t, bombEntries),
			want:     "uncompressed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := theme.ImportPackage(tc.filename, tc.data)
			if err == nil {
				t.Fatalf("ImportPackage accepted adversarial package %s", tc.name)
			}
			if !errors.Is(err, theme.ErrValidation) {
				t.Errorf("err %v does not wrap ErrValidation", err)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}
