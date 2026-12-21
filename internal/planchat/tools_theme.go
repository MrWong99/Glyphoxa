package planchat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
)

// proposeThemeToolName is the GM-only Butler planning tool that generates
// transient Theme Draft Cards inside typed Planning Threads (ADR-0076 §8, #876).
const proposeThemeToolName = "propose_theme"

// maxProposeThemePerExchange caps how many times propose_theme may invoke the
// paid theme generator inside a single planning exchange so a looping model
// cannot amplify LLM/image spend or flood the stream with repeated multi-MB
// ThemeDraft frames.
const maxProposeThemePerExchange = 2

// themeToolInstructions is appended to the typed planning chat system prompt
// ONLY when propose_theme is active on the exchange (GM typed Planning Thread
// with a ThemeGenerator wired). Keeping it out of stablePrefix preserves
// byte-identical prompts for Planning Calls and Guest exchanges.
const themeToolInstructions = "\n\nWhen the GM asks you to design, suggest, or refine a visual theme for the app or campaign, use propose_theme to generate a transient Theme Draft Card. Never claim a draft has been saved or applied — invite the GM to preview it, open it in Theme Studio, or save and apply it."

// ThemeGenerator generates validated transient Theme drafts (ADR-0076 §8).
// *themegen.Engine satisfies it.
type ThemeGenerator interface {
	Generate(ctx context.Context, tenantID uuid.UUID, in themegen.Input) (themegen.Draft, error)
}

// ThemeDraftSink is an optional extension of [Events] implemented by callers
// that surface transient Theme Draft Cards on the live stream (such as the
// typed web planning chat, ADR-0076 §8). Drafts are transient in the live chat
// session and are NEVER persisted to planning_messages.
type ThemeDraftSink interface {
	ThemeDraft(draft themegen.Draft)
}

type noThemeDraftsKey struct{}

// WithoutThemeDrafts marks ctx so the exchange runs without propose_theme.
// The RPC layer sets it for every Campaign Guest (propose_theme is GM-only).
func WithoutThemeDrafts(ctx context.Context) context.Context {
	return context.WithValue(ctx, noThemeDraftsKey{}, true)
}

// ThemeDraftsWithheld reports whether ctx carries the [WithoutThemeDrafts] mark.
func ThemeDraftsWithheld(ctx context.Context) bool {
	withheld, _ := ctx.Value(noThemeDraftsKey{}).(bool)
	return withheld
}

type proposeThemeTool struct {
	gen      ThemeGenerator
	tenantID uuid.UUID
	campaign storage.Campaign
	sink     Events

	mu    sync.Mutex
	calls int
}

func (*proposeThemeTool) Name() string { return proposeThemeToolName }

func (*proposeThemeTool) Description() string {
	return "Generate a transient visual UI Theme draft (palette seeds, optional surface overrides, and optional SVG or raster wallpaper) for the GM to preview in a Theme Draft Card. " +
		"Writes NOTHING to the database or blob storage and never applies the theme automatically — the GM chooses whether to preview, open in Theme Studio, or save and apply it."
}

func (*proposeThemeTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "prompt": {"type": "string", "description": "Visual theme description: mood, color palette, lighting, setting, or refinement instructions."},
    "mode": {"type": "string", "enum": ["auto", "dark", "light"], "description": "Color mode preference (default \"auto\")."},
    "wallpaper_mode": {"type": "string", "enum": ["none", "svg", "raster"], "description": "Wallpaper style: \"none\" (color-only), \"svg\" (animated vector backdrop), or \"raster\" (generated image). Defaults to \"svg\"."},
    "surfaces": {"type": "array", "items": {"type": "string", "enum": ["app", "session", "planning"]}, "description": "Target surfaces for wallpapers (defaults to [\"app\"] when wallpaper_mode is not \"none\")."},
    "base_manifest_json": {"type": "string", "description": "Optional prior schema-v1 theme manifest JSON to refine iteratively."}
  },
  "required": ["prompt"]
}`)
}

// ReadOnly returns true because propose_theme generates a transient draft and
// writes nothing to Postgres or blob storage (ADR-0076 §8).
func (*proposeThemeTool) ReadOnly() bool      { return true }
func (*proposeThemeTool) SupportsScope() bool { return false }

func (t *proposeThemeTool) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	var a struct {
		Prompt           string   `json:"prompt"`
		Mode             string   `json:"mode"`
		WallpaperMode    string   `json:"wallpaper_mode"`
		Surfaces         []string `json:"surfaces"`
		BaseManifestJSON string   `json:"base_manifest_json"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("propose_theme: invalid arguments: %w", err)
	}
	prompt := strings.TrimSpace(a.Prompt)
	if prompt == "" {
		return "", errors.New("propose_theme: prompt must not be empty")
	}

	t.mu.Lock()
	if t.calls >= maxProposeThemePerExchange {
		t.mu.Unlock()
		return "", fmt.Errorf("propose_theme: at most %d theme drafts may be generated per turn — present the draft(s) already created to the GM", maxProposeThemePerExchange)
	}
	t.calls++
	t.mu.Unlock()

	wpMode := strings.TrimSpace(a.WallpaperMode)
	if wpMode == "" {
		wpMode = themegen.WallpaperSVG
	}

	draft, err := t.gen.Generate(ctx, t.tenantID, themegen.Input{
		Prompt:           prompt,
		BaseManifestJSON: []byte(strings.TrimSpace(a.BaseManifestJSON)),
		Mode:             a.Mode,
		WallpaperMode:    wpMode,
		Surfaces:         a.Surfaces,
		CampaignName:     t.campaign.Name,
		CampaignSystem:   t.campaign.System,
	})
	if err != nil {
		return "", fmt.Errorf("propose_theme: %w", err)
	}

	if sink, ok := t.sink.(ThemeDraftSink); ok {
		sink.ThemeDraft(draft)
	}

	// Return a compact prose-only summary to the LLM (never raw SVG or full
	// manifest JSON) so the persisted assistant message stays prose-only per
	// ADR-0062 while accurately describing the transient Theme Draft Card.
	var b strings.Builder
	fmt.Fprintf(&b, "Generated transient Theme draft %q (%s mode).", draft.Manifest.Name, draft.Manifest.Mode)
	if draft.Manifest.Description != "" {
		fmt.Fprintf(&b, " %s", draft.Manifest.Description)
	}
	fmt.Fprintf(&b, " Palette: background %s, foreground %s, primary %s, accent %s.",
		draft.Manifest.Seeds.Background, draft.Manifest.Seeds.Foreground,
		draft.Manifest.Seeds.Primary, draft.Manifest.Seeds.Accent)
	if len(draft.Assets) > 0 {
		surfs := make([]string, 0, len(draft.Assets))
		for _, a := range draft.Assets {
			surfs = append(surfs, fmt.Sprintf("%s (%s)", a.Surface, a.ContentType))
		}
		fmt.Fprintf(&b, " Wallpapers: %s.", strings.Join(surfs, ", "))
	} else {
		b.WriteString(" Color-only palette (no wallpapers).")
	}
	if draft.DegradationHint != "" {
		fmt.Fprintf(&b, " Note: %s", draft.DegradationHint)
	}
	if len(draft.Warnings) > 0 {
		fmt.Fprintf(&b, " Adjustments: %s.", strings.Join(draft.Warnings, "; "))
	}
	b.WriteString(" A transient Theme Draft Card has been sent to the GM in this chat session. It has NOT been saved or applied yet — invite the GM to Preview, open in Theme Studio, or Save & Apply.")
	return b.String(), nil
}
