package theme_test

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/theme"
)

func validManifestJSON() string {
	return `{
		"schema_version": 1,
		"name": "Saltmarsh Fog",
		"description": "Muted sea-slate surfaces with lantern gold accents.",
		"mode": "DARK",
		"seeds": {
			"background": "#121a21",
			"foreground": "#e8eff4",
			"primary": "#26736a",
			"primaryForeground": "#fff",
			"accent": "#e3b341"
		},
		"overrides": {
			"sidebar": "#0e151b",
			"card": "#18232c",
			"overlay": "#1f2d38",
			"inset": "#0c1217",
			"border": "#26736a3d",
			"borderStrong": "#26736a6b",
			"link": "#7fe3d8",
			"success": "#3fe1b0",
			"warning": "#ffbd4f",
			"danger": "#ff5c6a",
			"speakerPalette": ["#ff5c6a", "#ffbd4f", "#3fe1b0", "#7fe3d8", "#9059ff", "#e3b341"],
			"nodePalette": ["#ff5c6a", "#ffbd4f", "#3fe1b0", "#7fe3d8", "#9059ff", "#e3b341", "#e8eff4"]
		},
		"wallpapers": {
			"app": {
				"src": "assets/fog.svg",
				"rendering": "AUTO",
				"opacity": 0.85,
				"veil": "MEDIUM"
			},
			"planning": {
				"src": "assets/desk.webp",
				"rendering": "pixelated",
				"veil": "strong"
			}
		}
	}`
}

func TestParseManifest_ValidAndNormalized(t *testing.T) {
	t.Parallel()
	m, err := theme.ParseManifest([]byte(validManifestJSON()))
	if err != nil {
		t.Fatalf("ParseManifest valid: %v", err)
	}
	if m.Mode != theme.ModeDark {
		t.Errorf("mode = %q, want %q", m.Mode, theme.ModeDark)
	}
	if m.Seeds.PrimaryForeground != "#ffffff" {
		t.Errorf("primaryForeground = %q, want #ffffff (expanded from #fff)", m.Seeds.PrimaryForeground)
	}
	if m.Overrides == nil || m.Overrides.Border != "#26736a3d" || m.Overrides.BorderStrong != "#26736a6b" {
		t.Errorf("border overrides = %+v", m.Overrides)
	}
	if len(m.Wallpapers) != 2 {
		t.Fatalf("wallpapers = %d, want 2", len(m.Wallpapers))
	}
	if got := m.Wallpapers["app"]; got.Rendering != theme.RenderingAuto || got.Veil != theme.VeilMedium || got.EffectiveOpacity() != 0.85 {
		t.Errorf("wallpapers.app = %+v", got)
	}
	if got := m.Wallpapers["planning"]; got.EffectiveOpacity() != 1.0 || got.Rendering != theme.RenderingPixelated || got.Veil != theme.VeilStrong {
		t.Errorf("wallpapers.planning = %+v", got)
	}

	// Canonical round-trip must parse cleanly again.
	canon, err := m.MarshalCanonical()
	if err != nil {
		t.Fatalf("MarshalCanonical: %v", err)
	}
	if _, err := theme.ParseManifest(canon); err != nil {
		t.Fatalf("re-parse canonical: %v", err)
	}
}

func TestParseManifest_ContrastMathReference(t *testing.T) {
	t.Parallel()
	if got := theme.ContrastRatio("#ffffff", "#000000"); math.Abs(got-21.0) > 1e-4 {
		t.Errorf("white/black = %f, want 21", got)
	}
	if got := theme.ContrastRatio("#777777", "#ffffff"); math.Abs(got-4.48) > 0.02 {
		t.Errorf("#777777/white = %f, want ~4.48", got)
	}
	if got := theme.ContrastRatio("#123456", "#123456"); got != 1.0 {
		t.Errorf("same color = %f, want 1", got)
	}
}

func TestParseManifest_Rejections(t *testing.T) {
	t.Parallel()

	base := func(mutate func(m map[string]any)) []byte {
		var obj map[string]any
		if err := json.Unmarshal([]byte(validManifestJSON()), &obj); err != nil {
			t.Fatal(err)
		}
		delete(obj, "wallpapers")
		mutate(obj)
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	cases := []struct {
		name string
		raw  []byte
		want string
	}{
		{"empty", nil, "empty"},
		{"oversized >64KiB", []byte(`{"description":"` + strings.Repeat("a", theme.MaxManifestBytes) + `"}`), "64 KiB"},
		{"invalid UTF-8", []byte{0xff, 0xfe}, "UTF-8"},
		{"unknown top-level field", base(func(m map[string]any) { m["css"] = "body{color:red}" }), "unknown field"},
		{"unknown seed field", base(func(m map[string]any) { m["seeds"].(map[string]any)["extra"] = "#000000" }), "unknown field"},
		{"trailing JSON data", append(base(func(map[string]any) {}), []byte(` {"extra":1}`)...), "trailing"},
		{"future schema version", base(func(m map[string]any) { m["schema_version"] = 2 }), "future schema_version"},
		{"zero schema version", base(func(m map[string]any) { m["schema_version"] = 0 }), "schema_version"},
		{"empty name", base(func(m map[string]any) { m["name"] = "   " }), "name"},
		{"control char in name", base(func(m map[string]any) { m["name"] = "Bad\nName" }), "control"},
		{"reserved name Arcane Dark", base(func(m map[string]any) { m["name"] = "Arcane Dark" }), "reserved"},
		{"reserved name case-insensitive", base(func(m map[string]any) { m["name"] = "  arcane light  " }), "reserved"},
		{"reserved id arcane-dark", base(func(m map[string]any) { m["name"] = "arcane-dark" }), "reserved"},
		{"reserved id arcane-light", base(func(m map[string]any) { m["name"] = "arcane-light" }), "reserved"},
		{"invalid mode", base(func(m map[string]any) { m["mode"] = "sepia" }), "mode"},
		{"alpha hex on seed", base(func(m map[string]any) { m["seeds"].(map[string]any)["background"] = "#121a21cc" }), "alpha"},
		{"css color name on seed", base(func(m map[string]any) { m["seeds"].(map[string]any)["accent"] = "gold" }), "hex"},
		{"alpha hex on non-border override", base(func(m map[string]any) { m["overrides"].(map[string]any)["card"] = "#18232ccc" }), "alpha"},
		{"bad speakerPalette length", base(func(m map[string]any) { m["overrides"].(map[string]any)["speakerPalette"] = []string{"#ffffff"} }), "exactly 6"},
		{"bad nodePalette length", base(func(m map[string]any) {
			m["overrides"].(map[string]any)["nodePalette"] = []string{"#ffffff", "#000000"}
		}), "exactly 7"},
		{"contrast fail foreground/background", base(func(m map[string]any) {
			s := m["seeds"].(map[string]any)
			s["background"] = "#ffffff"
			s["foreground"] = "#777777" // 4.48:1 < 4.5
		}), "foreground"},
		{"contrast fail foreground/card", base(func(m map[string]any) {
			m["overrides"].(map[string]any)["card"] = "#dce4ea" // low contrast with #e8eff4
		}), "overrides.card"},
		{"contrast fail foreground/overlay", base(func(m map[string]any) {
			m["overrides"].(map[string]any)["overlay"] = "#dce4ea"
		}), "overrides.overlay"},
		{"contrast fail primaryForeground/primary", base(func(m map[string]any) {
			s := m["seeds"].(map[string]any)
			s["primary"] = "#e3b341"
			s["primaryForeground"] = "#ffffff"
		}), "primaryForeground"},
		{"invalid wallpaper surface", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"login": map[string]any{"src": "assets/bg.png"}}
		}), "wallpaper surface"},
		{"wallpaper src traversal", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"app": map[string]any{"src": "assets/../secret.png"}}
		}), "src"},
		{"wallpaper src absolute URL", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"app": map[string]any{"src": "https://evil.com/a.png"}}
		}), "src"},
		{"wallpaper src gif", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"app": map[string]any{"src": "assets/anim.gif"}}
		}), "extension"},
		{"wallpaper opacity zero", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"app": map[string]any{"src": "assets/a.svg", "opacity": 0}}
		}), "opacity"},
		{"wallpaper opacity > 1", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"app": map[string]any{"src": "assets/a.svg", "opacity": 1.2}}
		}), "opacity"},
		{"wallpaper invalid rendering", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"app": map[string]any{"src": "assets/a.svg", "rendering": "crisp"}}
		}), "rendering"},
		{"wallpaper invalid veil", base(func(m map[string]any) {
			m["wallpapers"] = map[string]any{"app": map[string]any{"src": "assets/a.svg", "veil": "none"}}
		}), "veil"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := theme.ParseManifest(tc.raw)
			if err == nil {
				t.Fatalf("ParseManifest accepted %s", tc.name)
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
