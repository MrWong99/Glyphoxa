// Package theme implements Glyphoxa's declarative UI Theme domain model,
// manifest validation, WCAG 2.x AA contrast checks, strict SVG sanitization,
// raster image verification, portable Theme Package import/export, and the
// guarded wallpaper asset HTTP server (ADR-0076, #874).
package theme

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Built-in Theme identifiers and display names (ADR-0076 §2). Built-ins are
// shipped in the web bundle, never stored in Postgres, and may not be shadowed
// by Tenant Themes.
const (
	BuiltinDarkID    = "arcane-dark"
	BuiltinLightID   = "arcane-light"
	BuiltinDarkName  = "Arcane Dark"
	BuiltinLightName = "Arcane Light"
)

// Schema and size limits (ADR-0076 §3).
const (
	CurrentSchemaVersion = 1

	MaxManifestBytes        = 64 << 10 // 64 KiB
	MaxSVGBytes             = 512 << 10
	MaxRasterBytes          = 4 << 20
	MaxZipCompressedBytes   = 16 << 20
	MaxZipUncompressedBytes = 20 << 20
	MaxZipEntries           = 10

	MaxNameRunes        = 80
	MaxDescriptionRunes = 500

	// MinContrastAA is the WCAG 2.x Level AA normal-text contrast ratio (4.5:1).
	MinContrastAA = 4.5
)

// Color modes.
const (
	ModeDark  = "dark"
	ModeLight = "light"
)

// Authenticated wallpaper surface keys (ADR-0076 §3).
const (
	SurfaceApp      = "app"
	SurfaceSession  = "session"
	SurfacePlanning = "planning"
)

// Wallpaper rendering hints and readability veil strengths.
const (
	RenderingAuto      = "auto"
	RenderingPixelated = "pixelated"

	VeilSubtle = "subtle"
	VeilMedium = "medium"
	VeilStrong = "strong"
)

// Expected palette override lengths (ADR-0076 §3).
const (
	SpeakerPaletteLen = 6
	NodePaletteLen    = 7
)

// ErrValidation is wrapped by every caller-fixable Theme validation failure so
// RPC handlers can distinguish invalid input (CodeInvalidArgument) from
// internal faults.
var ErrValidation = errors.New("theme validation failed")

// ValidationError carries a human-readable message explaining why a Theme
// manifest, asset, or package was rejected.
type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string { return e.Msg }
func (e *ValidationError) Unwrap() error { return ErrValidation }

func invalidf(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

// IsBuiltinID reports whether id is one of the two reserved built-in Theme IDs.
func IsBuiltinID(id string) bool {
	switch id {
	case BuiltinDarkID, BuiltinLightID:
		return true
	}
	return false
}

// IsReservedName reports whether name collides (case-insensitively after
// trimming) with a built-in Theme display name or built-in Theme ID.
func IsReservedName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case strings.ToLower(BuiltinDarkName),
		strings.ToLower(BuiltinLightName),
		BuiltinDarkID,
		BuiltinLightID:
		return true
	}
	return false
}

// ValidSurface reports whether surface is one of the three allowed wallpaper
// surfaces: app, session, or planning.
func ValidSurface(surface string) bool {
	switch surface {
	case SurfaceApp, SurfaceSession, SurfacePlanning:
		return true
	}
	return false
}

// Surfaces returns the canonical ordered list of allowed wallpaper surfaces.
func Surfaces() []string {
	return []string{SurfaceApp, SurfaceSession, SurfacePlanning}
}

// Manifest is the declarative Theme manifest (theme.json, schema v1, ADR-0076 §3).
type Manifest struct {
	SchemaVersion int                      `json:"schema_version"`
	Name          string                   `json:"name"`
	Description   string                   `json:"description,omitempty"`
	Mode          string                   `json:"mode"`
	Seeds         Seeds                    `json:"seeds"`
	Overrides     *Overrides               `json:"overrides,omitempty"`
	Wallpapers    map[string]WallpaperSpec `json:"wallpapers,omitempty"`
}

// Seeds holds the five required opaque core colors.
type Seeds struct {
	Background        string `json:"background"`
	Foreground        string `json:"foreground"`
	Primary           string `json:"primary"`
	PrimaryForeground string `json:"primaryForeground"`
	Accent            string `json:"accent"`
}

// Overrides holds optional fine-grained token overrides. Solid hex (#rgb /
// #rrggbb) is required for every key except Border and BorderStrong, which
// additionally permit #rrggbbaa.
type Overrides struct {
	Sidebar        string   `json:"sidebar,omitempty"`
	Card           string   `json:"card,omitempty"`
	Overlay        string   `json:"overlay,omitempty"`
	Inset          string   `json:"inset,omitempty"`
	Border         string   `json:"border,omitempty"`
	BorderStrong   string   `json:"borderStrong,omitempty"`
	Link           string   `json:"link,omitempty"`
	Success        string   `json:"success,omitempty"`
	Warning        string   `json:"warning,omitempty"`
	Danger         string   `json:"danger,omitempty"`
	SpeakerPalette []string `json:"speakerPalette,omitempty"`
	NodePalette    []string `json:"nodePalette,omitempty"`
}

// WallpaperSpec configures one authenticated wallpaper surface.
type WallpaperSpec struct {
	Src       string   `json:"src"`
	Rendering string   `json:"rendering,omitempty"`
	Opacity   *float64 `json:"opacity,omitempty"`
	Veil      string   `json:"veil,omitempty"`
}

// EffectiveOpacity returns the wallpaper opacity, defaulting to 1.0 when unset.
func (w WallpaperSpec) EffectiveOpacity() float64 {
	if w.Opacity == nil {
		return 1.0
	}
	return *w.Opacity
}

// ParseManifest strictly decodes and validates a theme.json payload (<= 64 KiB).
// Unknown JSON fields, trailing tokens, unsupported schema versions, reserved
// built-in names, malformed colors, invalid wallpaper specs, and WCAG AA
// contrast failures are all rejected with a [*ValidationError].
func ParseManifest(raw []byte) (Manifest, error) {
	if len(raw) == 0 {
		return Manifest{}, invalidf("manifest must not be empty")
	}
	if len(raw) > MaxManifestBytes {
		return Manifest{}, invalidf("manifest exceeds %d KiB limit", MaxManifestBytes>>10)
	}
	if !utf8.Valid(raw) {
		return Manifest{}, invalidf("manifest must be valid UTF-8")
	}

	var m Manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, invalidf("invalid theme manifest JSON: %v", err)
	}
	// Reject trailing garbage after the first JSON value.
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Manifest{}, invalidf("invalid theme manifest JSON: unexpected trailing data")
	}

	normalized, err := ValidateManifest(m)
	if err != nil {
		return Manifest{}, err
	}
	return normalized, nil
}

// ValidateManifest validates and normalizes a decoded Manifest in place and
// returns the canonical value.
func ValidateManifest(m Manifest) (Manifest, error) {
	if m.SchemaVersion != CurrentSchemaVersion {
		if m.SchemaVersion > CurrentSchemaVersion {
			return Manifest{}, invalidf("unsupported future schema_version %d (supported: %d)", m.SchemaVersion, CurrentSchemaVersion)
		}
		return Manifest{}, invalidf("schema_version must be %d", CurrentSchemaVersion)
	}

	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		return Manifest{}, invalidf("theme name must not be empty")
	}
	if utf8.RuneCountInString(m.Name) > MaxNameRunes {
		return Manifest{}, invalidf("theme name must be at most %d characters", MaxNameRunes)
	}
	if containsControl(m.Name) {
		return Manifest{}, invalidf("theme name must not contain control characters")
	}
	if IsReservedName(m.Name) {
		return Manifest{}, invalidf("theme name %q is reserved for a built-in theme", m.Name)
	}

	m.Description = strings.TrimSpace(m.Description)
	if utf8.RuneCountInString(m.Description) > MaxDescriptionRunes {
		return Manifest{}, invalidf("theme description must be at most %d characters", MaxDescriptionRunes)
	}

	m.Mode = strings.ToLower(strings.TrimSpace(m.Mode))
	if m.Mode != ModeDark && m.Mode != ModeLight {
		return Manifest{}, invalidf("mode must be %q or %q", ModeDark, ModeLight)
	}

	// Validate core seeds (5 required opaque hex colors).
	var err error
	if m.Seeds.Background, err = normalizeOpaqueHex(m.Seeds.Background, "seeds.background"); err != nil {
		return Manifest{}, err
	}
	if m.Seeds.Foreground, err = normalizeOpaqueHex(m.Seeds.Foreground, "seeds.foreground"); err != nil {
		return Manifest{}, err
	}
	if m.Seeds.Primary, err = normalizeOpaqueHex(m.Seeds.Primary, "seeds.primary"); err != nil {
		return Manifest{}, err
	}
	if m.Seeds.PrimaryForeground, err = normalizeOpaqueHex(m.Seeds.PrimaryForeground, "seeds.primaryForeground"); err != nil {
		return Manifest{}, err
	}
	if m.Seeds.Accent, err = normalizeOpaqueHex(m.Seeds.Accent, "seeds.accent"); err != nil {
		return Manifest{}, err
	}

	// Validate optional overrides.
	if m.Overrides != nil {
		ov := *m.Overrides
		solidFields := []struct {
			ptr  *string
			name string
		}{
			{&ov.Sidebar, "overrides.sidebar"},
			{&ov.Card, "overrides.card"},
			{&ov.Overlay, "overrides.overlay"},
			{&ov.Inset, "overrides.inset"},
			{&ov.Link, "overrides.link"},
			{&ov.Success, "overrides.success"},
			{&ov.Warning, "overrides.warning"},
			{&ov.Danger, "overrides.danger"},
		}
		for _, f := range solidFields {
			if strings.TrimSpace(*f.ptr) == "" {
				*f.ptr = ""
				continue
			}
			norm, err := normalizeOpaqueHex(*f.ptr, f.name)
			if err != nil {
				return Manifest{}, err
			}
			*f.ptr = norm
		}
		if strings.TrimSpace(ov.Border) != "" {
			if ov.Border, err = normalizeAlphaHex(ov.Border, "overrides.border"); err != nil {
				return Manifest{}, err
			}
		} else {
			ov.Border = ""
		}
		if strings.TrimSpace(ov.BorderStrong) != "" {
			if ov.BorderStrong, err = normalizeAlphaHex(ov.BorderStrong, "overrides.borderStrong"); err != nil {
				return Manifest{}, err
			}
		} else {
			ov.BorderStrong = ""
		}
		if len(ov.SpeakerPalette) > 0 {
			if len(ov.SpeakerPalette) != SpeakerPaletteLen {
				return Manifest{}, invalidf("overrides.speakerPalette must have exactly %d colors", SpeakerPaletteLen)
			}
			pal := make([]string, SpeakerPaletteLen)
			for i, c := range ov.SpeakerPalette {
				pal[i], err = normalizeOpaqueHex(c, fmt.Sprintf("overrides.speakerPalette[%d]", i))
				if err != nil {
					return Manifest{}, err
				}
			}
			ov.SpeakerPalette = pal
		}
		if len(ov.NodePalette) > 0 {
			if len(ov.NodePalette) != NodePaletteLen {
				return Manifest{}, invalidf("overrides.nodePalette must have exactly %d colors", NodePaletteLen)
			}
			pal := make([]string, NodePaletteLen)
			for i, c := range ov.NodePalette {
				pal[i], err = normalizeOpaqueHex(c, fmt.Sprintf("overrides.nodePalette[%d]", i))
				if err != nil {
					return Manifest{}, err
				}
			}
			ov.NodePalette = pal
		}
		m.Overrides = &ov
	}

	// Hard WCAG 2.x AA contrast validation (>= 4.5:1) on core pairs.
	if err := validateContrast(m); err != nil {
		return Manifest{}, err
	}

	// Validate optional wallpapers.
	if len(m.Wallpapers) > 0 {
		clean := make(map[string]WallpaperSpec, len(m.Wallpapers))
		for surface, spec := range m.Wallpapers {
			if !ValidSurface(surface) {
				return Manifest{}, invalidf("invalid wallpaper surface %q (allowed: app, session, planning)", surface)
			}
			normSpec, err := validateWallpaperSpec(surface, spec)
			if err != nil {
				return Manifest{}, err
			}
			clean[surface] = normSpec
		}
		m.Wallpapers = clean
	} else {
		m.Wallpapers = nil
	}

	return m, nil
}

// MarshalCanonical serializes a validated Manifest into deterministic compact JSON.
func (m Manifest) MarshalCanonical() ([]byte, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("theme: marshal manifest: %w", err)
	}
	if len(b) > MaxManifestBytes {
		return nil, invalidf("manifest exceeds %d KiB limit", MaxManifestBytes>>10)
	}
	return b, nil
}

func validateWallpaperSpec(surface string, spec WallpaperSpec) (WallpaperSpec, error) {
	src := strings.TrimSpace(spec.Src)
	if err := ValidateAssetPath(src); err != nil {
		return WallpaperSpec{}, invalidf("wallpapers.%s.src: %v", surface, err)
	}
	spec.Src = src

	rendering := strings.ToLower(strings.TrimSpace(spec.Rendering))
	if rendering == "" {
		rendering = RenderingAuto
	}
	if rendering != RenderingAuto && rendering != RenderingPixelated {
		return WallpaperSpec{}, invalidf("wallpapers.%s.rendering must be %q or %q", surface, RenderingAuto, RenderingPixelated)
	}
	spec.Rendering = rendering

	if spec.Opacity != nil {
		op := *spec.Opacity
		if math.IsNaN(op) || math.IsInf(op, 0) || op <= 0 || op > 1 {
			return WallpaperSpec{}, invalidf("wallpapers.%s.opacity must be in (0, 1]", surface)
		}
	} else {
		one := 1.0
		spec.Opacity = &one
	}

	veil := strings.ToLower(strings.TrimSpace(spec.Veil))
	if veil == "" {
		veil = VeilMedium
	}
	if veil != VeilSubtle && veil != VeilMedium && veil != VeilStrong {
		return WallpaperSpec{}, invalidf("wallpapers.%s.veil must be %q, %q, or %q", surface, VeilSubtle, VeilMedium, VeilStrong)
	}
	spec.Veil = veil

	return spec, nil
}

// ValidateAssetPath verifies that p is a strict relative package asset path of
// the form "assets/<filename>" with an allowed wallpaper extension, no path
// traversal, no leading slash, no backslashes, and no URL scheme.
func ValidateAssetPath(p string) error {
	if p == "" {
		return errors.New("path must not be empty")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, ":") || strings.Contains(p, "\x00") {
		return errors.New("must be a relative assets/<filename> path")
	}
	if !strings.HasPrefix(p, "assets/") {
		return errors.New("must start with assets/")
	}
	rest := strings.TrimPrefix(p, "assets/")
	if rest == "" || strings.Contains(rest, "/") || rest == "." || rest == ".." || strings.Contains(rest, "..") {
		return errors.New("must be a single filename directly under assets/")
	}
	if containsControl(rest) {
		return errors.New("filename contains control characters")
	}
	ext := strings.ToLower(path.Ext(rest))
	if !IsAllowedAssetExt(ext) {
		return fmt.Errorf("unsupported asset extension %q (allowed: .svg, .webp, .png, .jpg, .jpeg)", ext)
	}
	return nil
}

// IsAllowedAssetExt reports whether ext (lowercase with leading dot) is an
// allowed Theme wallpaper extension.
func IsAllowedAssetExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".svg", ".webp", ".png", ".jpg", ".jpeg":
		return true
	}
	return false
}

// normalizeOpaqueHex validates a #rgb or #rrggbb color and returns its
// canonical lowercase #rrggbb form. Alpha hex (#rgba / #rrggbbaa) is rejected.
func normalizeOpaqueHex(raw, field string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(s, "#") {
		return "", invalidf("%s must be a solid hex color (#rgb or #rrggbb)", field)
	}
	h := s[1:]
	if !isHex(h) {
		return "", invalidf("%s must be a solid hex color (#rgb or #rrggbb)", field)
	}
	switch len(h) {
	case 3:
		return fmt.Sprintf("#%c%c%c%c%c%c", h[0], h[0], h[1], h[1], h[2], h[2]), nil
	case 6:
		return "#" + h, nil
	default:
		return "", invalidf("%s must be an opaque #rgb or #rrggbb hex color (alpha not allowed)", field)
	}
}

// normalizeAlphaHex validates #rgb, #rrggbb, or #rrggbbaa for translucent
// border overrides (overrides.border, overrides.borderStrong).
func normalizeAlphaHex(raw, field string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(s, "#") {
		return "", invalidf("%s must be a hex color (#rgb, #rrggbb, or #rrggbbaa)", field)
	}
	h := s[1:]
	if !isHex(h) {
		return "", invalidf("%s must be a hex color (#rgb, #rrggbb, or #rrggbbaa)", field)
	}
	switch len(h) {
	case 3:
		return fmt.Sprintf("#%c%c%c%c%c%c", h[0], h[0], h[1], h[1], h[2], h[2]), nil
	case 6, 8:
		return "#" + h, nil
	default:
		return "", invalidf("%s must be #rgb, #rrggbb, or #rrggbbaa", field)
	}
}

func isHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func containsControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// ContrastRatio computes the WCAG 2.x contrast ratio between two normalized
// #rrggbb hex colors, matching web/src/styles/tokens.test.ts exactly.
func ContrastRatio(hexA, hexB string) float64 {
	la := relativeLuminance(hexA)
	lb := relativeLuminance(hexB)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func relativeLuminance(hexColor string) float64 {
	r := parseHexChannel(hexColor[1:3])
	g := parseHexChannel(hexColor[3:5])
	b := parseHexChannel(hexColor[5:7])
	return 0.2126*r + 0.7152*g + 0.0722*b
}

func parseHexChannel(pair string) float64 {
	v, _ := strconv.ParseUint(pair, 16, 8)
	c := float64(v) / 255.0
	if c <= 0.03928 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

func validateContrast(m Manifest) error {
	if ratio := ContrastRatio(m.Seeds.Foreground, m.Seeds.Background); ratio < MinContrastAA {
		return invalidf("contrast ratio for foreground (%s) over background (%s) is %.2f:1; WCAG AA requires at least %.1f:1",
			m.Seeds.Foreground, m.Seeds.Background, ratio, MinContrastAA)
	}
	if m.Overrides != nil && m.Overrides.Card != "" {
		if ratio := ContrastRatio(m.Seeds.Foreground, m.Overrides.Card); ratio < MinContrastAA {
			return invalidf("contrast ratio for foreground (%s) over overrides.card (%s) is %.2f:1; WCAG AA requires at least %.1f:1",
				m.Seeds.Foreground, m.Overrides.Card, ratio, MinContrastAA)
		}
	}
	if m.Overrides != nil && m.Overrides.Overlay != "" {
		if ratio := ContrastRatio(m.Seeds.Foreground, m.Overrides.Overlay); ratio < MinContrastAA {
			return invalidf("contrast ratio for foreground (%s) over overrides.overlay (%s) is %.2f:1; WCAG AA requires at least %.1f:1",
				m.Seeds.Foreground, m.Overrides.Overlay, ratio, MinContrastAA)
		}
	}
	if ratio := ContrastRatio(m.Seeds.PrimaryForeground, m.Seeds.Primary); ratio < MinContrastAA {
		return invalidf("contrast ratio for primaryForeground (%s) over primary (%s) is %.2f:1; WCAG AA requires at least %.1f:1",
			m.Seeds.PrimaryForeground, m.Seeds.Primary, ratio, MinContrastAA)
	}
	return nil
}
