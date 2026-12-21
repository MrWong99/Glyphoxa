package themegen

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/theme"
)

// generatedEnvelope is the structured JSON object the LLM emits.
type generatedEnvelope struct {
	Manifest         theme.Manifest    `json:"manifest"`
	SVGWallpapers    map[string]string `json:"svg_wallpapers,omitempty"`
	WallpaperPrompts map[string]string `json:"wallpaper_prompts,omitempty"`
}

func buildSystemPrompt(wallpaperMode string) string {
	var b strings.Builder
	b.WriteString(`You design declarative UI Themes for Glyphoxa, a TTRPG voice-and-knowledge platform.
Respond with ONLY a single valid JSON object — no markdown fences, no commentary outside the JSON.

Output schema:
{
  "manifest": {
    "schema_version": 1,
    "name": "Evocative Theme Name (<= 80 chars, NEVER 'Arcane Dark' or 'Arcane Light')",
    "description": "One-sentence mood summary (<= 500 chars)",
    "mode": "dark" or "light",
    "seeds": {
      "background": "#rrggbb",
      "foreground": "#rrggbb",
      "primary": "#rrggbb",
      "primaryForeground": "#rrggbb",
      "accent": "#rrggbb"
    },
    "overrides": {
      "sidebar": "#rrggbb",
      "card": "#rrggbb",
      "overlay": "#rrggbb",
      "inset": "#rrggbb",
      "border": "#rrggbbaa",
      "borderStrong": "#rrggbbaa",
      "link": "#rrggbb",
      "success": "#rrggbb",
      "warning": "#rrggbb",
      "danger": "#rrggbb"
    }
  }
}

Strict rules:
- schema_version MUST be 1.
- Every color in seeds and overrides (except border and borderStrong) MUST be an opaque 6-digit hex color (#rrggbb). Alpha (#rrggbbaa) is allowed ONLY on overrides.border and overrides.borderStrong.
- Hard WCAG 2.x AA contrast (>= 4.5:1) is required for:
  * seeds.foreground over seeds.background
  * seeds.foreground over overrides.card and overrides.overlay (if provided)
  * seeds.primaryForeground over seeds.primary
- Do NOT include unknown fields, CSS strings, fonts, or external URLs.
`)

	switch wallpaperMode {
	case WallpaperSVG:
		b.WriteString(`
SVG Wallpaper mode:
- For each requested surface ("app", "session", "planning"), include:
  1. manifest.wallpapers.<surface>: {"src": "assets/<surface>.svg", "rendering": "auto", "opacity": 0.45, "veil": "medium"} (opacity in (0, 1], veil: "subtle"|"medium"|"strong").
  2. Top-level "svg_wallpapers": { "<surface>": "<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 1600 900\">...</svg>" }.
- Each SVG MUST:
  * Be valid UTF-8 XML with root <svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1600 900">.
  * Be atmospheric, subtle, and suitable behind translucent UI cards (no text, no harsh busy contrast).
  * Include subtle CSS @keyframes animation inside <style> and a @media (prefers-reduced-motion: reduce) { ... } rule disabling animations.
  * NEVER include <!DOCTYPE, XML entities, <script>, <foreignObject>, <iframe>, <object>, <embed>, on* event attributes, javascript:/data: URIs, @import, @font-face, or external href/url(...) references (only local #id fragments like url(#grad1)).
`)
	case WallpaperRaster:
		b.WriteString(`
Raster Wallpaper mode:
- Do NOT include "svg_wallpapers".
- Include a top-level "wallpaper_prompts" object mapping each requested surface ("app", "session", "planning") to a concise, atmospheric, text-free background illustration prompt harmonized with the theme's colors and mood (designed to sit behind translucent UI panels).
- Also include manifest.wallpapers.<surface> hints with "src": "assets/<surface>.png", "rendering": "auto", "opacity" in (0.3, 0.75], and "veil": "subtle"|"medium"|"strong".
`)
	default:
		b.WriteString(`
Color-only mode:
- Omit manifest.wallpapers, svg_wallpapers, and wallpaper_prompts.
`)
	}
	return b.String()
}

func buildUserPrompt(in normalizedInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Theme request: %s\n", in.prompt)
	if in.campaignName != "" || in.campaignSystem != "" {
		b.WriteString("Campaign context:")
		if in.campaignName != "" {
			fmt.Fprintf(&b, " Name=%q", in.campaignName)
		}
		if in.campaignSystem != "" {
			fmt.Fprintf(&b, " System=%q", in.campaignSystem)
		}
		b.WriteByte('\n')
	}
	if in.mode == ModeDark || in.mode == ModeLight {
		fmt.Fprintf(&b, "Required color mode: %s\n", in.mode)
	} else {
		b.WriteString("Color mode: choose dark or light to best fit the prompt.\n")
	}
	if in.wallpaperMode != WallpaperNone {
		fmt.Fprintf(&b, "Wallpaper mode: %s\nTarget surfaces: %s\n", in.wallpaperMode, strings.Join(in.surfaces, ", "))
	} else {
		b.WriteString("Wallpaper mode: none (color palette only).\n")
	}
	if len(in.baseManifestJSON) > 0 {
		b.WriteString("\nRefine and evolve this existing theme manifest according to the request above:\n")
		b.Write(in.baseManifestJSON)
		b.WriteByte('\n')
	}
	return b.String()
}

func buildRetryUserPrompt(originalUserPrompt, previousOutput, validationErr string) string {
	// Bound echoed previous output so a retry never blows past context limits.
	prev := truncateRunes(strings.TrimSpace(previousOutput), 6000)
	return fmt.Sprintf(`%s

Your previous response failed server-side validation with this error:
%s

Previous response excerpt:
%s

Fix every validation issue and return ONLY the corrected valid JSON object.`, originalUserPrompt, validationErr, prev)
}

func buildRasterPrompt(surface, llmPrompt string, m theme.Manifest, in normalizedInput) string {
	llmPrompt = strings.TrimSpace(llmPrompt)
	var b strings.Builder
	if llmPrompt != "" {
		b.WriteString(llmPrompt)
	} else {
		fmt.Fprintf(&b, "Atmospheric tabletop RPG backdrop for theme %q: %s", m.Name, in.prompt)
	}
	fmt.Fprintf(&b, ". Surface: %s backdrop. Color mode: %s (dominant background %s, accent %s). Soft low-clutter atmospheric background composition suitable behind translucent UI cards. No text, no letters, no logos, no UI chrome, no watermarks.",
		surface, m.Mode, m.Seeds.Background, m.Seeds.Accent)
	return b.String()
}

// parseGeneratedEnvelope extracts and decodes the JSON object from raw LLM
// output, tolerating optional markdown code fences.
func parseGeneratedEnvelope(raw string) (generatedEnvelope, error) {
	cleaned := extractJSONObject(raw)
	if cleaned == "" {
		return generatedEnvelope{}, errors.New("model response did not contain a JSON object")
	}

	var env generatedEnvelope
	if err := json.Unmarshal([]byte(cleaned), &env); err != nil {
		return generatedEnvelope{}, fmt.Errorf("invalid JSON response: %w", err)
	}
	// Tolerate a model that returns the bare Manifest directly without the
	// {"manifest": ...} wrapper when wallpaperMode == "none".
	if env.Manifest.SchemaVersion == 0 && env.Manifest.Name == "" && env.Manifest.Seeds.Background == "" {
		var bare theme.Manifest
		if err := json.Unmarshal([]byte(cleaned), &bare); err == nil && (bare.Name != "" || bare.Seeds.Background != "") {
			env.Manifest = bare
		}
	}
	return env, nil
}

// extractJSONObject strips optional markdown ```json ... ``` fences and slices
// from the first '{' to the matching last '}'.
func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end <= start {
		return ""
	}
	return s[start : end+1]
}
