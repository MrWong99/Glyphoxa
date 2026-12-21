package themegen_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/billing/billingtest"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

type fakeProviderStore struct {
	configs []storage.ProviderConfig
}

func (f *fakeProviderStore) ListProviderConfigs(_ context.Context, _ uuid.UUID) ([]storage.ProviderConfig, error) {
	return f.configs, nil
}

type stubLLM struct {
	mu        sync.Mutex
	responses []string
	usage     llm.Usage
	reqs      []llm.Request
}

func (s *stubLLM) Name() string { return "stub" }

func (s *stubLLM) Complete(_ context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	s.mu.Lock()
	idx := len(s.reqs)
	s.reqs = append(s.reqs, req)
	var text string
	if idx < len(s.responses) {
		text = s.responses[idx]
	} else if len(s.responses) > 0 {
		text = s.responses[len(s.responses)-1]
	}
	u := s.usage
	s.mu.Unlock()

	ch := make(chan llm.StreamEvent, 3)
	ch <- llm.StreamEvent{Type: llm.EventText, Text: text}
	if u.InputTokens > 0 || u.OutputTokens > 0 {
		ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: u}
	}
	ch <- llm.StreamEvent{Type: llm.EventDone}
	close(ch)
	return ch, nil
}

type fakeImageGen struct {
	mu      sync.Mutex
	res     imagegen.Result
	err     error
	prompts []string
}

func (f *fakeImageGen) Generate(_ context.Context, prompt string) (imagegen.Result, error) {
	f.mu.Lock()
	f.prompts = append(f.prompts, prompt)
	f.mu.Unlock()
	if f.err != nil {
		return imagegen.Result{}, f.err
	}
	return f.res, nil
}

type recordingStage struct {
	observe.Discard
	mu       sync.Mutex
	llmCalls int
	inTok    int
	outTok   int
}

func (r *recordingStage) LLMTokens(_ observe.Provider, _ string, in, out int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.llmCalls++
	r.inTok += in
	r.outTok += out
}

func testPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := range 4 {
		for x := range 4 {
			img.Set(x, y, color.RGBA{R: 0x18, G: 0x24, B: 0x36, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func newTestEngine(
	st themegen.Store,
	llmStub llm.Provider,
	imgFactory themegen.ImageGeneratorFactory,
	off *billing.OffSession,
	opts ...themegen.Option,
) *themegen.Engine {
	allOpts := append([]themegen.Option{
		themegen.WithProviderFactory(func(_, _ string) (llm.Provider, error) { return llmStub, nil }),
	}, opts...)
	return themegen.New(st, nil, imgFactory, off, nil, nil, allOpts...)
}

func TestGenerate_ColorOnlyAndUsageLedger(t *testing.T) {
	t.Parallel()
	usage := &billingtest.Usage{}
	off := billingtest.Recording(usage)
	stub := &stubLLM{
		responses: []string{"```json\n" + `{
			"manifest": {
				"schema_version": 1,
				"name": "Candlelit Crypt",
				"description": "Warm tallow gold over deep catacomb slate.",
				"mode": "dark",
				"seeds": {
					"background": "#121016",
					"foreground": "#f4efe6",
					"primary": "#b45309",
					"primaryForeground": "#ffffff",
					"accent": "#eab308"
				},
				"overrides": {
					"card": "#1b1721",
					"border": "#ffffff22"
				}
			}
		}` + "\n```"},
		usage: llm.Usage{InputTokens: 300, OutputTokens: 150},
	}

	eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)
	draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
		Prompt:         "Gothic candlelit crypt",
		Mode:           themegen.ModeDark,
		WallpaperMode:  themegen.WallpaperNone,
		CampaignName:   "Curse of Strahd",
		CampaignSystem: "D&D 5e",
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if draft.Manifest.Name != "Candlelit Crypt" || draft.Manifest.Mode != theme.ModeDark {
		t.Fatalf("unexpected manifest: %+v", draft.Manifest)
	}
	if len(draft.Assets) != 0 {
		t.Errorf("expected 0 assets for color-only mode, got %d", len(draft.Assets))
	}
	if _, err := theme.ParseManifest(draft.ManifestJSON); err != nil {
		t.Fatalf("returned ManifestJSON failed theme.ParseManifest: %v", err)
	}
	if !strings.Contains(stub.reqs[0].Messages[1].Text, "Curse of Strahd") {
		t.Error("user prompt missing campaign context")
	}
	if len(usage.Rows()) == 0 {
		t.Fatal("expected Usage Ledger flush after off-session generation")
	}
}

func TestGenerate_SVGWallpaperAndSanitization(t *testing.T) {
	t.Parallel()
	off := billingtest.Recording(&billingtest.Usage{})
	safeSVG := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1600 900"><style>@keyframes drift{0%{opacity:.2}100%{opacity:.4}}.glow{animation:drift 12s infinite alternate}@media (prefers-reduced-motion: reduce){.glow{animation:none}}</style><rect width="1600" height="900" fill="#0d1520"/><circle class="glow" cx="800" cy="450" r="300" fill="#1e3a5f"/></svg>`
	respJSON, err := json.Marshal(map[string]any{
		"manifest": map[string]any{
			"schema_version": 1,
			"name":           "Abyssal Tide",
			"mode":           "dark",
			"seeds": map[string]string{
				"background":        "#0d1520",
				"foreground":        "#eef4fb",
				"primary":           "#2563eb",
				"primaryForeground": "#ffffff",
				"accent":            "#38bdf8",
			},
			"wallpapers": map[string]any{
				"app": map[string]any{"src": "assets/app.svg", "rendering": "auto", "opacity": 0.45, "veil": "medium"},
			},
		},
		"svg_wallpapers": map[string]string{"app": safeSVG},
	})
	if err != nil {
		t.Fatal(err)
	}

	stub := &stubLLM{responses: []string{string(respJSON)}, usage: llm.Usage{InputTokens: 400, OutputTokens: 600}}
	eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)

	draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
		Prompt:        "Deep sea bioluminescent abyss",
		WallpaperMode: themegen.WallpaperSVG,
	})
	if err != nil {
		t.Fatalf("Generate SVG: %v", err)
	}
	if len(draft.Assets) != 1 || draft.Assets[0].Surface != theme.SurfaceApp || draft.Assets[0].ContentType != theme.ContentTypeSVG {
		t.Fatalf("unexpected SVG assets: %+v", draft.Assets)
	}
	if draft.Manifest.Wallpapers[theme.SurfaceApp].Src != "assets/app.svg" {
		t.Errorf("wallpaper src = %q, want assets/app.svg", draft.Manifest.Wallpapers[theme.SurfaceApp].Src)
	}
}

func TestGenerate_IterativeRefinementPassesBaseManifest(t *testing.T) {
	t.Parallel()
	off := billingtest.Recording(&billingtest.Usage{})
	base := `{"schema_version":1,"name":"Old Parchment","mode":"light","seeds":{"background":"#f5efe0","foreground":"#1f1a14","primary":"#7c2d12","primaryForeground":"#ffffff","accent":"#b45309"}}`
	refined := `{"manifest":{"schema_version":1,"name":"Sunlit Parchment","mode":"light","seeds":{"background":"#faf5e8","foreground":"#1a1612","primary":"#9a3412","primaryForeground":"#ffffff","accent":"#d97706"}}}`

	stub := &stubLLM{responses: []string{refined}}
	eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)
	draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
		Prompt:           "Make the background warmer and brighter",
		BaseManifestJSON: []byte(base),
		Mode:             themegen.ModeLight,
	})
	if err != nil {
		t.Fatalf("Generate refine: %v", err)
	}
	if !strings.Contains(stub.reqs[0].Messages[1].Text, "Old Parchment") {
		t.Error("base manifest was not included in user prompt for refinement")
	}
	if draft.Manifest.Name != "Sunlit Parchment" {
		t.Errorf("Manifest.Name = %q, want Sunlit Parchment", draft.Manifest.Name)
	}
}

func TestGenerate_DeterministicContrastAndReservedNameRepair(t *testing.T) {
	t.Parallel()
	off := billingtest.Recording(&billingtest.Usage{})
	// Deliberately low contrast on foreground/background, card, overlay, and
	// primaryForeground/primary, PLUS control-char-padded blank name.
	bad := `{
		"manifest": {
			"schema_version": 1,
			"name": "\u0001   \u0002",
			"mode": "dark",
			"seeds": {
				"background": "#1a1a22",
				"foreground": "#30303a",
				"primary": "#facc15",
				"primaryForeground": "#fef08a",
				"accent": "#38bdf8"
			},
			"overrides": {
				"card": "#c0c0c8",
				"overlay": "#b8b8c0"
			}
		}
	}`
	stub := &stubLLM{responses: []string{bad}}
	eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)

	draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
		Prompt: "Fix my contrast",
	})
	if err != nil {
		t.Fatalf("Generate should deterministically repair contrast without error: %v", err)
	}
	if len(stub.reqs) != 1 {
		t.Errorf("expected 1 LLM call (repaired deterministically without retry), got %d", len(stub.reqs))
	}
	if draft.Manifest.Name != "Custom Theme" {
		t.Errorf("control-char-only name repaired to %q, want %q", draft.Manifest.Name, "Custom Theme")
	}
	// Reserved built-in name "Arcane Dark" must also be renamed cleanly.
	reservedStub := &stubLLM{responses: []string{`{"manifest":{"schema_version":1,"name":"Arcane Dark","mode":"dark","seeds":{"background":"#0f1419","foreground":"#f0f4f8","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d69e2e"}}}`}}
	reservedDraft, err := newTestEngine(&fakeProviderStore{}, reservedStub, nil, off).Generate(context.Background(), uuid.New(), themegen.Input{Prompt: "Dark"})
	if err != nil {
		t.Fatalf("reserved name repair: %v", err)
	}
	if theme.IsReservedName(reservedDraft.Manifest.Name) {
		t.Errorf("reserved name survived repair: %q", reservedDraft.Manifest.Name)
	}
	if _, err := theme.ParseManifest(draft.ManifestJSON); err != nil {
		t.Fatalf("repaired manifest must pass strict ParseManifest: %v", err)
	}
	if len(draft.Warnings) < 3 {
		t.Errorf("expected contrast + rename warnings, got %v", draft.Warnings)
	}
}

func TestGenerate_SVGSanitizerRetryCapAndRecovery(t *testing.T) {
	t.Parallel()
	off := billingtest.Recording(&billingtest.Usage{})

	malicious, _ := json.Marshal(map[string]any{
		"manifest": map[string]any{
			"schema_version": 1,
			"name":           "Cursed Tome",
			"mode":           "dark",
			"seeds": map[string]string{
				"background": "#101014", "foreground": "#f0f0f4",
				"primary": "#6d28d9", "primaryForeground": "#ffffff", "accent": "#f59e0b",
			},
		},
		"svg_wallpapers": map[string]string{
			"app": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><script>alert(1)</script></svg>`,
		},
	})
	clean, _ := json.Marshal(map[string]any{
		"manifest": map[string]any{
			"schema_version": 1,
			"name":           "Cursed Tome",
			"mode":           "dark",
			"seeds": map[string]string{
				"background": "#101014", "foreground": "#f0f0f4",
				"primary": "#6d28d9", "primaryForeground": "#ffffff", "accent": "#f59e0b",
			},
		},
		"svg_wallpapers": map[string]string{
			"app": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" fill="#101014"/></svg>`,
		},
	})

	t.Run("recovers on single automated retry", func(t *testing.T) {
		t.Parallel()
		stub := &stubLLM{responses: []string{string(malicious), string(clean)}}
		eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)
		draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
			Prompt:        "Cursed tome",
			WallpaperMode: themegen.WallpaperSVG,
		})
		if err != nil {
			t.Fatalf("expected recovery on retry, got %v", err)
		}
		if len(stub.reqs) != 2 {
			t.Fatalf("expected 2 LLM calls (initial + 1 retry), got %d", len(stub.reqs))
		}
		if !strings.Contains(stub.reqs[1].Messages[1].Text, "script") {
			t.Errorf("retry prompt did not carry sanitizer feedback: %s", stub.reqs[1].Messages[1].Text)
		}
		if len(draft.Assets) != 1 {
			t.Fatalf("expected 1 sanitized SVG asset, got %d", len(draft.Assets))
		}
	})

	t.Run("refuses after 1 retry when still unsafe", func(t *testing.T) {
		t.Parallel()
		stub := &stubLLM{responses: []string{string(malicious), string(malicious), string(clean)}}
		eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)
		_, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
			Prompt:        "Cursed tome",
			WallpaperMode: themegen.WallpaperSVG,
		})
		if !errors.Is(err, themegen.ErrGenerationFailed) {
			t.Fatalf("err = %v, want ErrGenerationFailed", err)
		}
		if len(stub.reqs) != 2 {
			t.Fatalf("must cap at 1 retry (2 total calls), got %d", len(stub.reqs))
		}
	})
}

func TestGenerate_RasterModeAndDegradationHint(t *testing.T) {
	t.Parallel()
	llmResp := `{
		"manifest": {
			"schema_version": 1,
			"name": "Misty Forest",
			"mode": "dark",
			"seeds": {
				"background": "#0f1a14",
				"foreground": "#edf7f0",
				"primary": "#15803d",
				"primaryForeground": "#ffffff",
				"accent": "#84cc16"
			},
			"wallpapers": {
				"app": {"src": "assets/app.png", "opacity": 0.5, "veil": "medium"}
			}
		},
		"wallpaper_prompts": {
			"app": "Misty moonlit pine forest clearing"
		}
	}`

	t.Run("with configured image provider generates and meters raster", func(t *testing.T) {
		t.Parallel()
		usage := &billingtest.Usage{}
		off := billingtest.Recording(usage)
		stub := &stubLLM{responses: []string{llmResp}, usage: llm.Usage{InputTokens: 200, OutputTokens: 100}}
		imgFake := &fakeImageGen{res: imagegen.Result{
			Data:         testPNGBytes(t),
			ContentType:  "image/png",
			PromptTokens: 120,
			OutputTokens: 1120,
		}}
		imgFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
			return imgFake, imagegen.DefaultModel, nil
		}
		eng := newTestEngine(&fakeProviderStore{}, stub, imgFactory, off)
		draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
			Prompt:        "Misty forest",
			WallpaperMode: themegen.WallpaperRaster,
		})
		if err != nil {
			t.Fatalf("Generate raster: %v", err)
		}
		if draft.DegradationHint != "" {
			t.Errorf("unexpected DegradationHint: %q", draft.DegradationHint)
		}
		if draft.ImageModel != imagegen.DefaultModel {
			t.Errorf("ImageModel = %q, want %q", draft.ImageModel, imagegen.DefaultModel)
		}
		if len(draft.Assets) != 1 || draft.Assets[0].ContentType != theme.ContentTypePNG {
			t.Fatalf("unexpected raster assets: %+v", draft.Assets)
		}
		if len(imgFake.prompts) != 1 || !strings.Contains(imgFake.prompts[0], "Misty moonlit pine forest") {
			t.Errorf("unexpected image prompt: %v", imgFake.prompts)
		}
		if len(usage.Rows()) < 2 {
			t.Errorf("expected both LLM and image usage rows in ledger, got %d (%+v)", len(usage.Rows()), usage.Rows())
		}
	})

	for name, imgFactory := range map[string]themegen.ImageGeneratorFactory{
		"nil factory": nil,
		"ErrNotConfigured": func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
			return nil, "", imagegen.ErrNotConfigured
		},
		"ErrNoPlatformKeyEntitlement": func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
			return nil, "", llmbuild.ErrNoPlatformKeyEntitlement
		},
	} {
		t.Run("no image provider degrades cleanly: "+name, func(t *testing.T) {
			t.Parallel()
			off := billingtest.Recording(&billingtest.Usage{})
			stub := &stubLLM{responses: []string{llmResp}}
			eng := newTestEngine(&fakeProviderStore{}, stub, imgFactory, off)

			draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
				Prompt:        "Misty forest",
				WallpaperMode: themegen.WallpaperRaster,
			})
			if err != nil {
				t.Fatalf("expected graceful degradation, got %v", err)
			}
			if draft.DegradationHint == "" || !strings.Contains(draft.DegradationHint, "SVG") {
				t.Errorf("expected actionable DegradationHint mentioning SVG, got %q", draft.DegradationHint)
			}
			if len(draft.Assets) != 0 || len(draft.Manifest.Wallpapers) != 0 {
				t.Errorf("degraded draft must strip wallpapers and assets, got assets=%d wallpapers=%+v",
					len(draft.Assets), draft.Manifest.Wallpapers)
			}
			if _, err := theme.ParseManifest(draft.ManifestJSON); err != nil {
				t.Fatalf("degraded manifest must remain valid: %v", err)
			}
		})
	}

	t.Run("GIF from raster provider is rejected", func(t *testing.T) {
		t.Parallel()
		off := billingtest.Recording(&billingtest.Usage{})
		stub := &stubLLM{responses: []string{llmResp}}
		imgFake := &fakeImageGen{res: imagegen.Result{
			Data:        []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"),
			ContentType: "image/gif",
		}}
		imgFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
			return imgFake, imagegen.DefaultModel, nil
		}
		eng := newTestEngine(&fakeProviderStore{}, stub, imgFactory, off)
		_, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
			Prompt:        "Misty forest",
			WallpaperMode: themegen.WallpaperRaster,
		})
		if !errors.Is(err, themegen.ErrGenerationFailed) {
			t.Fatalf("err = %v, want ErrGenerationFailed for GIF", err)
		}
	})

	t.Run("oversized raster (4-32 MiB) returns ErrImageTooLarge after metering", func(t *testing.T) {
		t.Parallel()
		usage := &billingtest.Usage{}
		off := billingtest.Recording(usage)
		stub := &stubLLM{responses: []string{llmResp}, usage: llm.Usage{InputTokens: 100, OutputTokens: 80}}
		oversized := append(testPNGBytes(t), make([]byte, theme.MaxRasterBytes)...)
		imgFake := &fakeImageGen{res: imagegen.Result{
			Data:         oversized,
			ContentType:  "image/png",
			PromptTokens: 90,
			OutputTokens: 1120,
		}}
		imgFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
			return imgFake, imagegen.DefaultModel, nil
		}
		eng := newTestEngine(&fakeProviderStore{}, stub, imgFactory, off)
		_, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
			Prompt:        "Huge wallpaper",
			WallpaperMode: themegen.WallpaperRaster,
		})
		if !errors.Is(err, imagegen.ErrImageTooLarge) {
			t.Fatalf("err = %v, want imagegen.ErrImageTooLarge", err)
		}
		if len(usage.Rows()) < 2 {
			t.Errorf("expected spent LLM + image tokens metered despite oversize refusal, got %d row(s)", len(usage.Rows()))
		}
	})

	t.Run("omitted raster opacity defaults to 0.55 and Anthropic uses 16000 max_tokens", func(t *testing.T) {
		t.Parallel()
		off := billingtest.Recording(&billingtest.Usage{})
		noOpacityResp := `{"manifest":{"schema_version":1,"name":"Foggy Glen","mode":"dark","seeds":{"background":"#0f1a14","foreground":"#edf7f0","primary":"#15803d","primaryForeground":"#ffffff","accent":"#84cc16"},"wallpapers":{"app":{"src":"assets/app.png","veil":"medium"}}}}`
		stub := &stubLLM{responses: []string{noOpacityResp}}
		imgFake := &fakeImageGen{res: imagegen.Result{Data: testPNGBytes(t), ContentType: "image/png"}}
		imgFactory := func(context.Context, uuid.UUID) (imagegen.Generator, string, error) {
			return imgFake, imagegen.DefaultModel, nil
		}
		anthropicDef, err := llmbuild.DeploymentDefaultFromEnv(func(k string) string {
			switch k {
			case llmbuild.EnvDefaultProvider:
				return "anthropic"
			case "ANTHROPIC_API_KEY":
				return "k"
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("DeploymentDefaultFromEnv: %v", err)
		}
		eng := newTestEngine(&fakeProviderStore{}, stub, imgFactory, off,
			themegen.WithLLMDefault(anthropicDef))
		draft, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{
			Prompt:        "Foggy glen",
			WallpaperMode: themegen.WallpaperRaster,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if got := stub.reqs[0].MaxTokens; got != 16000 {
			t.Errorf("Anthropic MaxTokens = %d, want 16000", got)
		}
		spec := draft.Manifest.Wallpapers[theme.SurfaceApp]
		if spec.Opacity == nil || *spec.Opacity != 0.55 {
			t.Errorf("default raster opacity = %v, want 0.55", spec.Opacity)
		}
	})
}

func TestGenerate_AllowanceGateAndCallerMetering(t *testing.T) {
	t.Parallel()

	t.Run("exhausted allowance refuses before LLM call", func(t *testing.T) {
		t.Parallel()
		usage := &billingtest.Usage{}
		off := billingtest.Exhausted(usage)
		stub := &stubLLM{responses: []string{`{}`}}
		eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)
		_, err := eng.Generate(context.Background(), uuid.New(), themegen.Input{Prompt: "Obsidian vault"})
		if !errors.Is(err, themegen.ErrAllowanceExhausted) {
			t.Fatalf("err = %v, want ErrAllowanceExhausted", err)
		}
		if len(stub.reqs) != 0 {
			t.Errorf("LLM called despite exhausted allowance: %d calls", len(stub.reqs))
		}
		if len(usage.Rows()) != 0 {
			t.Errorf("refused generation wrote %d ledger rows", len(usage.Rows()))
		}
	})

	t.Run("WithMetering charges caller recorder without nested OffSession.Begin", func(t *testing.T) {
		t.Parallel()
		// Even with an exhausted off-session allowance gate, WithMetering uses
		// the caller's already-admitted recorder instead of calling Begin again.
		usage := &billingtest.Usage{}
		off := billingtest.Exhausted(usage)
		stub := &stubLLM{
			responses: []string{`{"manifest":{"schema_version":1,"name":"Starlight","mode":"dark","seeds":{"background":"#0b1020","foreground":"#f1f5f9","primary":"#4f46e5","primaryForeground":"#ffffff","accent":"#38bdf8"}}}`},
			usage:     llm.Usage{InputTokens: 111, OutputTokens: 222},
		}
		rec := &recordingStage{}
		eng := newTestEngine(&fakeProviderStore{}, stub, nil, off)

		ctx := themegen.WithMetering(context.Background(), rec)
		if _, err := eng.Generate(ctx, uuid.New(), themegen.Input{Prompt: "Starlight"}); err != nil {
			t.Fatalf("Generate with caller metering: %v", err)
		}
		if rec.llmCalls != 1 || rec.inTok != 111 || rec.outTok != 222 {
			t.Errorf("caller recorder = (%d calls, %d in, %d out), want (1, 111, 222)",
				rec.llmCalls, rec.inTok, rec.outTok)
		}
	})
}

func TestGenerate_InvalidInputs(t *testing.T) {
	t.Parallel()
	off := billingtest.Recording(&billingtest.Usage{})
	eng := newTestEngine(&fakeProviderStore{}, &stubLLM{}, nil, off)

	cases := map[string]themegen.Input{
		"empty prompt":    {Prompt: "   "},
		"overlong prompt": {Prompt: strings.Repeat("a", themegen.MaxPromptRunes+1)},
		"invalid mode":    {Prompt: "ok", Mode: "sepia"},
		"invalid wp mode": {Prompt: "ok", WallpaperMode: "gif"},
		"invalid surface": {Prompt: "ok", WallpaperMode: themegen.WallpaperSVG, Surfaces: []string{"login"}},
		"bad base json":   {Prompt: "ok", BaseManifestJSON: []byte(`{"schema_version":99}`)},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := eng.Generate(context.Background(), uuid.New(), in); !errors.Is(err, themegen.ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
		})
	}
}
