package theme

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path"
	"strings"
)

// Supported wallpaper MIME types (ADR-0076 §3). GIF is deliberately excluded.
const (
	ContentTypeSVG  = "image/svg+xml"
	ContentTypeWebP = "image/webp"
	ContentTypePNG  = "image/png"
	ContentTypeJPEG = "image/jpeg"
)

// ValidatedAsset is a wallpaper asset that passed size, extension, magic-byte
// (or SVG XML sanitizer) validation.
type ValidatedAsset struct {
	Surface     string
	Ext         string // lowercase without leading dot: "svg", "webp", "png", "jpg"
	ContentType string
	Data        []byte
	SHA256      string
}

// ValidateAsset validates either an SVG or raster wallpaper asset according to
// filename's extension and returns the normalized asset metadata + bytes.
func ValidateAsset(surface, filename string, data []byte) (ValidatedAsset, error) {
	if !ValidSurface(surface) {
		return ValidatedAsset{}, invalidf("invalid wallpaper surface %q", surface)
	}
	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))
	if ext == ".gif" {
		return ValidatedAsset{}, invalidf("GIF wallpapers are not supported; use WebP, PNG, JPEG, or SVG")
	}
	if ext == ".svg" {
		clean, err := SanitizeSVG(data)
		if err != nil {
			return ValidatedAsset{}, err
		}
		return ValidatedAsset{
			Surface:     surface,
			Ext:         "svg",
			ContentType: ContentTypeSVG,
			Data:        clean,
			SHA256:      sha256Hex(clean),
		}, nil
	}

	ct, canonExt, err := ValidateRaster(filename, data)
	if err != nil {
		return ValidatedAsset{}, err
	}
	return ValidatedAsset{
		Surface:     surface,
		Ext:         canonExt,
		ContentType: ct,
		Data:        data,
		SHA256:      sha256Hex(data),
	}, nil
}

// ValidateRaster verifies that data is a non-empty <= 4 MiB raster image whose
// magic-byte signature matches filename's extension (.webp, .png, .jpg, .jpeg).
// GIF images and extension/content mismatches are rejected.
func ValidateRaster(filename string, data []byte) (contentType, canonExt string, err error) {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(filename)))
	if ext == ".gif" {
		return "", "", invalidf("GIF wallpapers are not supported; use WebP, PNG, JPEG, or SVG")
	}
	wantCT, wantExt, ok := expectedRasterType(ext)
	if !ok {
		return "", "", invalidf("unsupported wallpaper extension %q (allowed: .svg, .webp, .png, .jpg, .jpeg)", ext)
	}
	if len(data) == 0 {
		return "", "", invalidf("wallpaper asset must not be empty")
	}
	if len(data) > MaxRasterBytes {
		return "", "", invalidf("raster wallpaper exceeds %d MiB limit", MaxRasterBytes>>20)
	}

	sniffed := sniffRasterMIME(data)
	if sniffed == "image/gif" {
		return "", "", invalidf("GIF wallpapers are not supported; use WebP, PNG, JPEG, or SVG")
	}
	if sniffed != wantCT {
		return "", "", invalidf("wallpaper content type (%q) does not match extension %q (expected %q)", sniffed, ext, wantCT)
	}
	return wantCT, wantExt, nil
}

func expectedRasterType(ext string) (contentType, canonExt string, ok bool) {
	switch ext {
	case ".webp":
		return ContentTypeWebP, "webp", true
	case ".png":
		return ContentTypePNG, "png", true
	case ".jpg", ".jpeg":
		return ContentTypeJPEG, "jpg", true
	default:
		return "", "", false
	}
}

// sniffRasterMIME checks exact magic bytes for PNG, JPEG, WebP, and GIF, then
// falls back to http.DetectContentType for clear error diagnostics.
func sniffRasterMIME(data []byte) string {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return ContentTypePNG
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return ContentTypeJPEG
	}
	if len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return ContentTypeWebP
	}
	if len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))) {
		return "image/gif"
	}
	return http.DetectContentType(data)
}

// ExtForContentType returns the canonical file extension (without dot) for a
// stored wallpaper Content-Type.
func ExtForContentType(ct string) string {
	switch ct {
	case ContentTypeSVG:
		return "svg"
	case ContentTypeWebP:
		return "webp"
	case ContentTypePNG:
		return "png"
	case ContentTypeJPEG:
		return "jpg"
	default:
		return ""
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
