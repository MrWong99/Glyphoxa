package themegen

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/internal/theme"
)

// repairTargetContrast aims slightly above WCAG 2.x AA (4.5:1) so rounding to
// 8-bit hex channels always clears the hard 4.5:1 validation floor.
const repairTargetContrast = 4.6

// repairManifest applies deterministic, safe repairs to an LLM-generated
// manifest before running the authoritative [theme.ValidateManifest] check:
//   - forces schema_version to CurrentSchemaVersion
//   - renames reserved built-in names ("Arcane Dark" / "Arcane Light")
//   - trims/truncates overly long name or description on rune boundaries
//   - clamps invalid wallpaper opacity/rendering/veil defaults
//   - performs deterministic WCAG 2.x AA luminance repair on core pairs
//     (foreground over background/card/overlay, primaryForeground over primary)
//
// Any applied repair is appended to warnings so the caller can surface it to
// the GM.
func repairManifest(m theme.Manifest) (theme.Manifest, []string) {
	var warnings []string

	m.SchemaVersion = theme.CurrentSchemaVersion

	m.Name = strings.TrimSpace(stripControls(m.Name))
	if m.Name == "" {
		m.Name = "Custom Theme"
		warnings = append(warnings, "defaulted empty theme name")
	}
	if utf8.RuneCountInString(m.Name) > theme.MaxNameRunes {
		m.Name = truncateRunes(m.Name, theme.MaxNameRunes)
		warnings = append(warnings, "shortened theme name to fit 80-character limit")
	}
	if theme.IsReservedName(m.Name) {
		m.Name = m.Name + " Custom"
		warnings = append(warnings, "renamed theme to avoid reserved built-in theme name")
	}

	m.Description = strings.TrimSpace(m.Description)
	if utf8.RuneCountInString(m.Description) > theme.MaxDescriptionRunes {
		m.Description = truncateRunes(m.Description, theme.MaxDescriptionRunes)
		warnings = append(warnings, "shortened theme description to fit 500-character limit")
	}

	m.Mode = strings.ToLower(strings.TrimSpace(m.Mode))
	if m.Mode != theme.ModeDark && m.Mode != theme.ModeLight {
		m.Mode = theme.ModeDark
	}

	// Repair WCAG AA contrast on core seed pairs when all involved hex values parse.
	if bg, okBg := parseSolidHex(m.Seeds.Background); okBg {
		if fg, okFg := parseSolidHex(m.Seeds.Foreground); okFg {
			if ratio := theme.ContrastRatio(fg, bg); ratio < theme.MinContrastAA {
				fixed := adjustColorForContrast(fg, bg, repairTargetContrast)
				m.Seeds.Foreground = fixed
				warnings = append(warnings, fmt.Sprintf("auto-repaired foreground contrast over background (%.2f:1 -> %.2f:1)",
					ratio, theme.ContrastRatio(fixed, bg)))
				fg = fixed
			}
			if m.Overrides != nil {
				ov := *m.Overrides
				changed := false
				if card, ok := parseSolidHex(ov.Card); ok {
					if ratio := theme.ContrastRatio(fg, card); ratio < theme.MinContrastAA {
						fixed := adjustSurfaceForContrast(card, bg, fg, repairTargetContrast)
						ov.Card = fixed
						changed = true
						warnings = append(warnings, fmt.Sprintf("auto-repaired overrides.card contrast against foreground (%.2f:1 -> %.2f:1)",
							ratio, theme.ContrastRatio(fg, fixed)))
					}
				}
				if overlay, ok := parseSolidHex(ov.Overlay); ok {
					if ratio := theme.ContrastRatio(fg, overlay); ratio < theme.MinContrastAA {
						fixed := adjustSurfaceForContrast(overlay, bg, fg, repairTargetContrast)
						ov.Overlay = fixed
						changed = true
						warnings = append(warnings, fmt.Sprintf("auto-repaired overrides.overlay contrast against foreground (%.2f:1 -> %.2f:1)",
							ratio, theme.ContrastRatio(fg, fixed)))
					}
				}
				if changed {
					m.Overrides = &ov
				}
			}
		}
	}

	if prim, okP := parseSolidHex(m.Seeds.Primary); okP {
		if pfg, okPF := parseSolidHex(m.Seeds.PrimaryForeground); okPF {
			if ratio := theme.ContrastRatio(pfg, prim); ratio < theme.MinContrastAA {
				fixed := adjustColorForContrast(pfg, prim, repairTargetContrast)
				m.Seeds.PrimaryForeground = fixed
				warnings = append(warnings, fmt.Sprintf("auto-repaired primaryForeground contrast over primary (%.2f:1 -> %.2f:1)",
					ratio, theme.ContrastRatio(fixed, prim)))
			}
		}
	}

	// Sanitize wallpaper rendering hints if present.
	if len(m.Wallpapers) > 0 {
		for surf, spec := range m.Wallpapers {
			r := strings.ToLower(strings.TrimSpace(spec.Rendering))
			if r != theme.RenderingAuto && r != theme.RenderingPixelated {
				spec.Rendering = theme.RenderingAuto
			}
			v := strings.ToLower(strings.TrimSpace(spec.Veil))
			if v != theme.VeilSubtle && v != theme.VeilMedium && v != theme.VeilStrong {
				spec.Veil = theme.VeilMedium
			}
			if spec.Opacity != nil {
				op := *spec.Opacity
				if math.IsNaN(op) || math.IsInf(op, 0) || op <= 0 {
					d := 0.55
					spec.Opacity = &d
				} else if op > 1 {
					one := 1.0
					spec.Opacity = &one
				}
			}
			m.Wallpapers[surf] = spec
		}
	}

	return m, warnings
}

// adjustColorForContrast nudges fgHex's HSL lightness away from bgHex (preserving
// hue and saturation) until ContrastRatio(result, bgHex) >= target. Picks the
// brighter or darker direction that can achieve higher contrast, falling back
// to crisp white or deep slate if saturation prevents reaching target.
func adjustColorForContrast(fgHex, bgHex string, target float64) string {
	h, s, _ := hexToHSL(fgHex)
	goLighter := theme.ContrastRatio("#ffffff", bgHex) >= theme.ContrastRatio("#000000", bgHex)
	if candidate, ok := searchLightness(h, s, bgHex, target, goLighter); ok {
		return candidate
	}
	if candidate, ok := searchLightness(h, s, bgHex, target, !goLighter); ok {
		return candidate
	}
	if goLighter {
		return "#f8fafc"
	}
	return "#0f172a"
}

// adjustSurfaceForContrast nudges a card/overlay surface hex toward bgHex's
// luminance direction so foreground text fgHex clears WCAG AA contrast.
func adjustSurfaceForContrast(surfaceHex, bgHex, fgHex string, target float64) string {
	h, s, _ := hexToHSL(surfaceHex)
	goLighter := theme.ContrastRatio(fgHex, "#ffffff") >= theme.ContrastRatio(fgHex, "#000000")
	if candidate, ok := searchLightness(h, s, fgHex, target, goLighter); ok {
		return candidate
	}
	if theme.ContrastRatio(fgHex, bgHex) >= theme.MinContrastAA {
		return bgHex
	}
	if goLighter {
		return "#ffffff"
	}
	return "#0a0a0f"
}

// searchLightness binary-searches HSL lightness in the requested direction to
// find the color closest to mid-tone that satisfies ContrastRatio >= target.
func searchLightness(h, s float64, againstHex string, target float64, towardLight bool) (string, bool) {
	// Evaluate extreme endpoint first.
	extremeL := 0.0
	if towardLight {
		extremeL = 1.0
	}
	extremeHex := hslToHex(h, s, extremeL)
	if theme.ContrastRatio(extremeHex, againstHex) < target {
		return "", false
	}

	// Binary search between current/mid lightness and the passing extreme to
	// preserve as much color character as possible.
	lo, hi := 0.0, 1.0
	if towardLight {
		lo = 0.5
		// If 0.5 already fails, search [0.5, 1.0]; if 0.5 passes, search [0.0, 0.5].
		if theme.ContrastRatio(hslToHex(h, s, lo), againstHex) >= target {
			hi = 0.5
			lo = 0.0
		}
		best := extremeHex
		for range 16 {
			mid := (lo + hi) / 2
			c := hslToHex(h, s, mid)
			if theme.ContrastRatio(c, againstHex) >= target {
				best = c
				hi = mid
			} else {
				lo = mid
			}
		}
		return best, true
	}

	hi = 0.5
	if theme.ContrastRatio(hslToHex(h, s, hi), againstHex) >= target {
		lo = 0.5
		hi = 1.0
	}
	best := extremeHex
	for range 16 {
		mid := (lo + hi) / 2
		c := hslToHex(h, s, mid)
		if theme.ContrastRatio(c, againstHex) >= target {
			best = c
			lo = mid
		} else {
			hi = mid
		}
	}
	return best, true
}

func parseSolidHex(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(s, "#") {
		return "", false
	}
	h := s[1:]
	for i := range len(h) {
		c := h[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	switch len(h) {
	case 3:
		return fmt.Sprintf("#%c%c%c%c%c%c", h[0], h[0], h[1], h[1], h[2], h[2]), true
	case 6:
		return "#" + h, true
	default:
		return "", false
	}
}

func hexToHSL(hexColor string) (h, s, l float64) {
	rv, _ := strconv.ParseUint(hexColor[1:3], 16, 8)
	gv, _ := strconv.ParseUint(hexColor[3:5], 16, 8)
	bv, _ := strconv.ParseUint(hexColor[5:7], 16, 8)
	r, g, b := float64(rv)/255, float64(gv)/255, float64(bv)/255

	maxC := math.Max(r, math.Max(g, b))
	minC := math.Min(r, math.Min(g, b))
	l = (maxC + minC) / 2
	d := maxC - minC
	if d == 0 {
		return 0, 0, l
	}
	if l < 0.5 {
		s = d / (maxC + minC)
	} else {
		s = d / (2 - maxC - minC)
	}
	switch maxC {
	case r:
		h = (g - b) / d
		if g < b {
			h += 6
		}
	case g:
		h = (b-r)/d + 2
	default:
		h = (r-g)/d + 4
	}
	h /= 6
	return h, s, l
}

func hslToHex(h, s, l float64) string {
	var r, g, b float64
	if s == 0 {
		r, g, b = l, l, l
	} else {
		var q float64
		if l < 0.5 {
			q = l * (1 + s)
		} else {
			q = l + s - l*s
		}
		p := 2*l - q
		r = hueToRGB(p, q, h+1.0/3.0)
		g = hueToRGB(p, q, h)
		b = hueToRGB(p, q, h-1.0/3.0)
	}
	clampByte := func(v float64) uint8 {
		n := math.Round(v * 255)
		if n < 0 {
			return 0
		}
		if n > 255 {
			return 255
		}
		return uint8(n)
	}
	return fmt.Sprintf("#%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
}

func hueToRGB(p, q, t float64) float64 {
	if t < 0 {
		t += 1
	}
	if t > 1 {
		t -= 1
	}
	switch {
	case t < 1.0/6.0:
		return p + (q-p)*6*t
	case t < 0.5:
		return q
	case t < 2.0/3.0:
		return p + (q-p)*(2.0/3.0-t)*6
	default:
		return p
	}
}

func stripControls(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	i := 0
	for idx := range s {
		if i == maxRunes {
			return s[:idx]
		}
		i++
	}
	return s
}
