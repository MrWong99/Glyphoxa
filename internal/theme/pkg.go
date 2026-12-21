package theme

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path"
	"sort"
	"strings"
)

// Package represents a validated imported or exportable Theme Package
// (ADR-0076 §3).
type Package struct {
	Manifest Manifest
	// Assets maps wallpaper surface ("app", "session", "planning") to its
	// validated asset bytes and metadata.
	Assets map[string]ValidatedAsset
}

// ExportedPackage is the wire-ready exported Theme Package file.
type ExportedPackage struct {
	Filename    string
	ContentType string
	Data        []byte
}

// nestedArchiveExts are file extensions rejected inside Theme Package .zip
// archives to prevent nested archive smuggling.
var nestedArchiveExts = map[string]bool{
	".zip": true,
	".tar": true,
	".gz":  true,
	".tgz": true,
	".7z":  true,
	".rar": true,
	".bz2": true,
	".xz":  true,
}

// ImportPackage parses and strictly validates either a standalone .json
// color-only Theme Package (<= 64 KiB) or a .zip asset-bearing Theme Package
// (<= 16 MiB compressed, <= 20 MiB uncompressed, max 10 entries).
//
// Format detection checks filename extension when provided (.json vs .zip) and
// also inspects ZIP magic bytes ("PK\x03\x04") so mismatches are rejected.
func ImportPackage(filename string, data []byte) (Package, error) {
	if len(data) == 0 {
		return Package{}, invalidf("theme package must not be empty")
	}

	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))
	isZipMagic := len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && (data[2] == 3 || data[2] == 5 || data[2] == 7)

	switch ext {
	case ".json":
		if isZipMagic {
			return Package{}, invalidf("package has .json extension but contains a ZIP archive")
		}
		return importJSONPackage(data)
	case ".zip":
		if !isZipMagic {
			return Package{}, invalidf("package has .zip extension but is not a valid ZIP archive")
		}
		return importZipPackage(data)
	case "":
		if isZipMagic {
			return importZipPackage(data)
		}
		return importJSONPackage(data)
	default:
		return Package{}, invalidf("unsupported theme package extension %q (allowed: .json, .zip)", ext)
	}
}

func importJSONPackage(data []byte) (Package, error) {
	m, err := ParseManifest(data)
	if err != nil {
		return Package{}, err
	}
	if len(m.Wallpapers) > 0 {
		return Package{}, invalidf("standalone .json theme packages must be color-only (wallpapers require a .zip package)")
	}
	return Package{Manifest: m}, nil
}

func importZipPackage(data []byte) (Package, error) {
	if len(data) > MaxZipCompressedBytes {
		return Package{}, invalidf("theme package zip exceeds %d MiB compressed limit", MaxZipCompressedBytes>>20)
	}

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return Package{}, invalidf("invalid theme package zip: %v", err)
	}
	if len(zr.File) == 0 {
		return Package{}, invalidf("theme package zip is empty")
	}
	if len(zr.File) > MaxZipEntries {
		return Package{}, invalidf("theme package zip exceeds maximum %d entries", MaxZipEntries)
	}

	files := make(map[string][]byte, len(zr.File))
	var totalUncompressed int64

	for _, f := range zr.File {
		name := f.Name
		if err := validateZipEntryPath(name); err != nil {
			return Package{}, err
		}

		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return Package{}, invalidf("theme package zip entry %q: symlinks are forbidden", name)
		}
		if f.FileInfo().IsDir() {
			// Permit only the benign "assets/" directory entry.
			if name != "assets/" {
				return Package{}, invalidf("theme package zip contains unexpected directory %q", name)
			}
			continue
		}
		if !mode.IsRegular() && mode != 0 {
			return Package{}, invalidf("theme package zip entry %q must be a regular file", name)
		}

		// Only theme.json at root or single-level files under assets/.
		if name != "theme.json" {
			if err := validateZipAssetEntry(name); err != nil {
				return Package{}, err
			}
		}
		if _, dup := files[name]; dup {
			return Package{}, invalidf("theme package zip contains duplicate entry %q", name)
		}

		// Per-entry byte cap before decompressing (defense against zip bombs).
		entryCap := int64(MaxRasterBytes)
		if name == "theme.json" {
			entryCap = MaxManifestBytes
		} else if strings.EqualFold(path.Ext(name), ".svg") {
			entryCap = MaxSVGBytes
		}

		rc, err := f.Open()
		if err != nil {
			return Package{}, invalidf("theme package zip: open %q: %v", name, err)
		}
		remaining := MaxZipUncompressedBytes - totalUncompressed
		readCap := min(entryCap, remaining)
		// Read up to readCap+1 to detect overflow without reading unboundedly.
		content, rerr := io.ReadAll(io.LimitReader(rc, readCap+1))
		_ = rc.Close()
		if rerr != nil {
			return Package{}, invalidf("theme package zip: read %q: %v", name, rerr)
		}
		if int64(len(content)) > entryCap {
			return Package{}, invalidf("theme package zip entry %q exceeds size cap (%d bytes)", name, entryCap)
		}
		totalUncompressed += int64(len(content))
		if totalUncompressed > MaxZipUncompressedBytes {
			return Package{}, invalidf("theme package zip exceeds %d MiB uncompressed limit", MaxZipUncompressedBytes>>20)
		}
		files[name] = content
	}

	manifestBytes, ok := files["theme.json"]
	if !ok {
		return Package{}, invalidf("theme package zip must contain theme.json at root")
	}
	manifest, err := ParseManifest(manifestBytes)
	if err != nil {
		return Package{}, err
	}

	// Track which asset files are referenced by manifest.Wallpapers so we
	// reject both missing and unreferenced files.
	referenced := make(map[string]bool, len(manifest.Wallpapers))
	assets := make(map[string]ValidatedAsset, len(manifest.Wallpapers))

	for _, surface := range Surfaces() {
		spec, exists := manifest.Wallpapers[surface]
		if !exists {
			continue
		}
		rawAsset, present := files[spec.Src]
		if !present {
			return Package{}, invalidf("theme.json references missing asset %q for surface %q", spec.Src, surface)
		}
		validated, err := ValidateAsset(surface, path.Base(spec.Src), rawAsset)
		if err != nil {
			return Package{}, err
		}
		referenced[spec.Src] = true
		assets[surface] = validated
	}

	for name := range files {
		if name == "theme.json" {
			continue
		}
		if !referenced[name] {
			return Package{}, invalidf("theme package zip contains unreferenced file %q", name)
		}
	}

	return Package{Manifest: manifest, Assets: assets}, nil
}

func validateZipEntryPath(name string) error {
	if name == "" {
		return invalidf("theme package zip contains empty entry path")
	}
	if strings.Contains(name, "\x00") {
		return invalidf("theme package zip entry contains NUL byte")
	}
	if strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return invalidf("theme package zip entry %q must be a relative POSIX path", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return invalidf("theme package zip entry %q contains path traversal (..)", name)
		}
	}
	return nil
}

func validateZipAssetEntry(name string) error {
	ext := strings.ToLower(path.Ext(name))
	if nestedArchiveExts[ext] {
		return invalidf("theme package zip entry %q: nested archives are forbidden", name)
	}
	if err := ValidateAssetPath(name); err != nil {
		return invalidf("theme package zip entry %q: %v", name, err)
	}
	return nil
}

// ExportPackage serializes a Theme into a portable Theme Package: standalone
// .json when color-only, or .zip containing theme.json + assets/<surface>.<ext>
// when wallpaper assets are attached.
func ExportPackage(manifest Manifest, assets map[string]ValidatedAsset) (ExportedPackage, error) {
	slug := slugifyThemeName(manifest.Name)

	if len(assets) == 0 {
		// Ensure exported color-only manifest carries no dangling wallpaper specs.
		clean := manifest
		clean.Wallpapers = nil
		raw, err := clean.MarshalCanonical()
		if err != nil {
			return ExportedPackage{}, err
		}
		return ExportedPackage{
			Filename:    slug + ".json",
			ContentType: "application/json",
			Data:        raw,
		}, nil
	}

	// Normalize manifest wallpaper src paths to match the exported assets/ entries.
	exportManifest := manifest
	exportManifest.Wallpapers = make(map[string]WallpaperSpec, len(assets))

	surfaces := make([]string, 0, len(assets))
	for s := range assets {
		surfaces = append(surfaces, s)
	}
	sort.Strings(surfaces)

	for _, surface := range surfaces {
		a := assets[surface]
		spec := manifest.Wallpapers[surface]
		spec.Src = "assets/" + surface + "." + a.Ext
		if spec.Rendering == "" {
			spec.Rendering = RenderingAuto
		}
		if spec.Opacity == nil {
			one := 1.0
			spec.Opacity = &one
		}
		if spec.Veil == "" {
			spec.Veil = VeilMedium
		}
		exportManifest.Wallpapers[surface] = spec
	}

	manifestBytes, err := exportManifest.MarshalCanonical()
	if err != nil {
		return ExportedPackage{}, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	mw, err := zw.Create("theme.json")
	if err != nil {
		return ExportedPackage{}, err
	}
	if _, err := mw.Write(manifestBytes); err != nil {
		return ExportedPackage{}, err
	}

	for _, surface := range surfaces {
		a := assets[surface]
		assetPath := "assets/" + surface + "." + a.Ext
		aw, err := zw.Create(assetPath)
		if err != nil {
			return ExportedPackage{}, err
		}
		if _, err := aw.Write(a.Data); err != nil {
			return ExportedPackage{}, err
		}
	}

	if err := zw.Close(); err != nil {
		return ExportedPackage{}, err
	}

	return ExportedPackage{
		Filename:    slug + ".zip",
		ContentType: "application/zip",
		Data:        buf.Bytes(),
	}, nil
}

func slugifyThemeName(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "theme"
	}
	return slug
}
