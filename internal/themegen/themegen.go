// Package themegen implements Glyphoxa's shared AI-driven declarative UI Theme
// generator (ADR-0076 §8, #876), backing both the Theme Studio RPC
// (GenerateTheme) and the Butler Planning Chat tool (propose_theme).
//
// Provider wiring & metering:
//   - Palette seeds, overrides, and optional .svg wallpapers use the Tenant's
//     resolved Planning Chat Model ([llmbuild.DeploymentDefault.SelectChat],
//     ADR-0062 key resolution).
//   - Optional raster wallpapers use the Tenant's configured `image` Component
//     ([imagegen.Generator], ADR-0004 amendment / #311); when no image provider
//     is configured, Generate degrades gracefully to a valid color-only Theme
//     draft with a structured DegradationHint offering SVG or color-only mode.
//   - All off-session spend runs through [billing.OffSession] (allowance gate,
//     Platform Spend Ceiling, paid-call concurrency slots, Usage Ledger flush)
//     unless the caller already opened a metered exchange and attached its
//     recorder via [WithMetering].
//
// Strict draft-review lifecycle:
//   - Generate writes NOTHING to Postgres (`themes`, `theme_assets`,
//     `campaign`) or blob storage — its Store interface exposes only
//     ListProviderConfigs so zero persistence holds by construction.
//   - Every draft passes through [internal/theme] validation (manifest schema
//     v1, WCAG 2.x AA contrast >= 4.5:1, strict SVG XML/CSS sanitizer, raster
//     MIME validation) with deterministic contrast repair and at most ONE LLM
//     retry on validation failure.
package themegen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/imagegen"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/llmcall"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/theme"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
)

// Input bounds and mode vocabularies.
const (
	MaxPromptRunes       = 2000
	MaxBaseManifestBytes = theme.MaxManifestBytes

	ModeAuto  = "auto"
	ModeDark  = "dark"
	ModeLight = "light"

	WallpaperNone   = "none"
	WallpaperSVG    = "svg"
	WallpaperRaster = "raster"

	// rasterDegradationHint is returned when the caller asks for raster
	// wallpapers on a Tenant/deployment with no configured image provider.
	rasterDegradationHint = "No image generation provider is configured for raster wallpapers. You can apply this color palette now, switch to SVG wallpaper mode, or configure an image provider key in Settings."

	defaultMaxTokens   = 4096
	svgMaxTokens       = 8192
	thinkingMaxTokens  = 16000
	maxValidationRetry = 1
)

var (
	// ErrInvalidInput marks caller-fixable request validation errors (empty
	// prompt, unknown mode/surface, malformed base manifest).
	ErrInvalidInput = errors.New("themegen: invalid input")

	// ErrUnpricedOnPlatformKey is returned when the Tenant's Planning Chat Model
	// choice names an unpriced free-text model on the Platform Key (matching
	// planchat.ErrUnpricedOnPlatformKey).
	ErrUnpricedOnPlatformKey = errors.New("themegen: the chat model has no price on record and cannot run on the platform key")

	// ErrGenerationFailed is returned when the model output still fails
	// server-side manifest or SVG validation after the automated repair retry.
	ErrGenerationFailed = errors.New("themegen: generated theme failed validation")

	// ErrAllowanceExhausted aliases the shared off-session allowance sentinel.
	ErrAllowanceExhausted = billing.ErrAllowanceExhausted
)

// Store is the narrow read-only persistence surface [Engine] needs: strictly
// Provider Config reads so zero DB writes holds by construction.
// *storage.Store satisfies it.
type Store interface {
	ListProviderConfigs(ctx context.Context, tenantID uuid.UUID) ([]storage.ProviderConfig, error)
}

// ProviderFactory builds an LLM provider for a resolved (providerID, apiKey).
// Production defaults to [llmbuild.NewChat]; tests inject a stub.
type ProviderFactory func(providerID, apiKey string) (llm.Provider, error)

// ImageGeneratorFactory resolves the Tenant's optional `image` Component
// generator (structurally identical to mapgen.GeneratorFactory /
// boot.newImageFactory). Nil means no image provider is available.
type ImageGeneratorFactory func(ctx context.Context, tenantID uuid.UUID) (gen imagegen.Generator, model string, err error)

// Input is one Theme generation or iterative refinement request.
type Input struct {
	Prompt           string
	BaseManifestJSON []byte
	Mode             string   // "auto" (default), "dark", or "light"
	WallpaperMode    string   // "none" (default), "svg", or "raster"
	Surfaces         []string // optional; defaults to ["app"] when WallpaperMode != "none"
	CampaignName     string
	CampaignSystem   string
}

// DraftAsset is one validated transient preview wallpaper produced by Generate.
type DraftAsset struct {
	Surface     string
	Filename    string
	ContentType string
	Data        []byte
	SHA256      string
}

// Draft is the transient result of Generate: validated canonical manifest JSON,
// optional validated preview wallpaper bytes, non-fatal warnings (such as WCAG
// contrast auto-repair), and an optional degradation hint. Nothing is written
// to Postgres or blob storage.
type Draft struct {
	ManifestJSON    json.RawMessage
	Manifest        theme.Manifest
	Assets          []DraftAsset
	Warnings        []string
	DegradationHint string
	Model           string
	ImageModel      string
}

// Option configures [New].
type Option func(*Engine)

// WithKeyEntitlement wires the ADR-0054 platform-key entitlement check.
func WithKeyEntitlement(ent llmbuild.PlatformKeyEntitlement) Option {
	return func(e *Engine) { e.keyEnt = ent }
}

// WithLLMDefault sets the deployment-default LLM when the Tenant has no LLM row.
func WithLLMDefault(d llmbuild.DeploymentDefault) Option {
	return func(e *Engine) { e.llmDefault = d }
}

// WithProviderFactory overrides LLM provider construction (tests).
func WithProviderFactory(f ProviderFactory) Option {
	return func(e *Engine) { e.newProvider = f }
}

// Engine generates validated transient Theme drafts. Safe for concurrent use.
type Engine struct {
	store        Store
	cipher       *crypto.Cipher
	imageFactory ImageGeneratorFactory
	metering     *billing.OffSession
	metrics      observe.StageRecorder
	log          *slog.Logger

	keyEnt      llmbuild.PlatformKeyEntitlement
	llmDefault  llmbuild.DeploymentDefault
	newProvider ProviderFactory
}

// New builds a Theme generation [Engine]. store and metering are required;
// imageFactory may be nil (raster mode then degrades gracefully with a hint).
func New(
	store Store,
	cipher *crypto.Cipher,
	imageFactory ImageGeneratorFactory,
	metering *billing.OffSession,
	metrics observe.StageRecorder,
	log *slog.Logger,
	opts ...Option,
) *Engine {
	if store == nil || metering == nil {
		panic("themegen: New: nil store or metering")
	}
	if metrics == nil {
		metrics = observe.Discard{}
	}
	if log == nil {
		log = slog.Default()
	}
	e := &Engine{
		store:        store,
		cipher:       cipher,
		imageFactory: imageFactory,
		metering:     metering,
		metrics:      metrics,
		log:          log,
		newProvider:  llmbuild.NewChat,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

type normalizedInput struct {
	prompt           string
	baseManifestJSON []byte
	mode             string
	wallpaperMode    string
	surfaces         []string
	campaignName     string
	campaignSystem   string
}

func normalizeInput(in Input) (normalizedInput, error) {
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return normalizedInput{}, fmt.Errorf("%w: prompt must not be empty", ErrInvalidInput)
	}
	if utf8.RuneCountInString(prompt) > MaxPromptRunes {
		return normalizedInput{}, fmt.Errorf("%w: prompt must be at most %d characters", ErrInvalidInput, MaxPromptRunes)
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = ModeAuto
	}
	if mode != ModeAuto && mode != ModeDark && mode != ModeLight {
		return normalizedInput{}, fmt.Errorf("%w: mode must be %q, %q, or %q", ErrInvalidInput, ModeAuto, ModeDark, ModeLight)
	}

	wpMode := strings.ToLower(strings.TrimSpace(in.WallpaperMode))
	if wpMode == "" {
		wpMode = WallpaperNone
	}
	if wpMode != WallpaperNone && wpMode != WallpaperSVG && wpMode != WallpaperRaster {
		return normalizedInput{}, fmt.Errorf("%w: wallpaper_mode must be %q, %q, or %q", ErrInvalidInput, WallpaperNone, WallpaperSVG, WallpaperRaster)
	}

	var surfaces []string
	if wpMode != WallpaperNone {
		if len(in.Surfaces) == 0 {
			surfaces = []string{theme.SurfaceApp}
		} else {
			seen := make(map[string]bool, len(in.Surfaces))
			for _, raw := range in.Surfaces {
				s := strings.ToLower(strings.TrimSpace(raw))
				if !theme.ValidSurface(s) {
					return normalizedInput{}, fmt.Errorf("%w: invalid wallpaper surface %q (allowed: app, session, planning)", ErrInvalidInput, raw)
				}
				if !seen[s] {
					seen[s] = true
					surfaces = append(surfaces, s)
				}
			}
			sort.Strings(surfaces)
		}
	}

	var baseJSON []byte
	if len(in.BaseManifestJSON) > 0 {
		if len(in.BaseManifestJSON) > MaxBaseManifestBytes {
			return normalizedInput{}, fmt.Errorf("%w: base_manifest_json exceeds %d KiB limit", ErrInvalidInput, MaxBaseManifestBytes>>10)
		}
		parsedBase, err := theme.ParseManifest(in.BaseManifestJSON)
		if err != nil {
			return normalizedInput{}, fmt.Errorf("%w: base_manifest_json: %v", ErrInvalidInput, err)
		}
		baseJSON, err = parsedBase.MarshalCanonical()
		if err != nil {
			return normalizedInput{}, fmt.Errorf("%w: base_manifest_json: %v", ErrInvalidInput, err)
		}
	}

	return normalizedInput{
		prompt:           prompt,
		baseManifestJSON: baseJSON,
		mode:             mode,
		wallpaperMode:    wpMode,
		surfaces:         surfaces,
		campaignName:     strings.TrimSpace(in.CampaignName),
		campaignSystem:   strings.TrimSpace(in.CampaignSystem),
	}, nil
}

// Generate produces one validated transient Theme draft for tenantID.
// Writes nothing to Postgres or blob storage; meters all LLM and optional
// image spend to the Tenant's Usage Ledger (ADR-0054 / ADR-0076 §8).
func (e *Engine) Generate(ctx context.Context, tenantID uuid.UUID, in Input) (Draft, error) {
	norm, err := normalizeInput(in)
	if err != nil {
		return Draft{}, err
	}

	// Reuse caller metering if invoked inside an already-metered exchange
	// (e.g. Butler planning chat's propose_theme), else open an off-session call.
	rec, callerMetered := MeteringFrom(ctx)
	var call *billing.Call
	if !callerMetered {
		call, err = e.metering.Begin(ctx, tenantID, e.metrics)
		if err != nil {
			return Draft{}, err
		}
		defer call.Close(ctx)
		rec = call.Recorder()
	}

	// Resolve the Tenant's Planning Chat Model (ADR-0062 ladder).
	configs, err := e.store.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		return Draft{}, fmt.Errorf("themegen: load provider configs: %w", err)
	}
	sel := e.llmDefault.SelectChat(nil, configs)
	key, err := llmbuild.ResolveKeyGated(ctx, e.keyEnt, tenantID, e.cipher, sel.KeyConfig, sel.KeyComponent)
	if err != nil {
		return Draft{}, err
	}
	if sel.Source == llmbuild.ChatSourceChoice &&
		sel.KeySource == llmbuild.ChatKeyPlatform &&
		!spend.LLMPriced(observe.Provider(sel.Provider), sel.Model) {
		return Draft{}, fmt.Errorf("themegen: model %q on %s: %w", sel.Model, sel.Provider, ErrUnpricedOnPlatformKey)
	}
	provider, err := e.newProvider(sel.Provider, key)
	if err != nil {
		return Draft{}, fmt.Errorf("themegen: build llm provider: %w", err)
	}

	caller := &llmcall.Caller{
		Ctx:        ctx,
		Provider:   provider,
		Model:      sel.Model,
		PriceModel: sel.Model,
		Label:      llmcall.ProviderLabel(sel.Provider),
		Rec:        rec,
		ErrPrefix:  "themegen",
	}

	sysPrompt := buildSystemPrompt(norm.wallpaperMode)
	userPrompt := buildUserPrompt(norm)
	maxTokens := maxTokensFor(sel.Provider, norm.wallpaperMode)

	var (
		manifest     theme.Manifest
		assets       []DraftAsset
		warnings     []string
		wpPrompts    map[string]string
		lastRaw      string
		lastValidErr error
	)

	// Generate with at most ONE automated LLM retry when parsing, manifest
	// validation, or SVG sanitization fails.
	for attempt := 0; attempt <= maxValidationRetry; attempt++ {
		promptToSend := userPrompt
		if attempt > 0 {
			promptToSend = buildRetryUserPrompt(userPrompt, lastRaw, lastValidErr.Error())
		}
		raw, cerr := caller.Call(sysPrompt, promptToSend, maxTokens)
		if cerr != nil {
			return Draft{}, cerr
		}
		lastRaw = raw

		candManifest, candAssets, candWarnings, candPrompts, verr := validateGeneratedResponse(raw, norm)
		if verr == nil {
			manifest = candManifest
			assets = candAssets
			warnings = candWarnings
			wpPrompts = candPrompts
			lastValidErr = nil
			break
		}
		lastValidErr = verr
	}
	if lastValidErr != nil {
		return Draft{}, fmt.Errorf("%w: %v", ErrGenerationFailed, lastValidErr)
	}

	// Optional raster wallpaper generation via the Tenant's `image` Component.
	var (
		degradationHint string
		imageModel      string
	)
	if norm.wallpaperMode == WallpaperRaster {
		rasterAssets, imgModel, hint, rerr := e.generateRasterWallpapers(ctx, tenantID, norm, &manifest, wpPrompts, rec)
		if rerr != nil {
			return Draft{}, rerr
		}
		assets = rasterAssets
		imageModel = imgModel
		degradationHint = hint
	}

	// Authoritative final validation & canonical marshaling.
	finalManifest, err := theme.ValidateManifest(manifest)
	if err != nil {
		return Draft{}, fmt.Errorf("%w: %v", ErrGenerationFailed, err)
	}
	canonJSON, err := finalManifest.MarshalCanonical()
	if err != nil {
		return Draft{}, fmt.Errorf("%w: %v", ErrGenerationFailed, err)
	}

	if call != nil {
		_ = call.Close(ctx)
		e.log.Info("themegen: theme draft generated",
			"tenant_id", tenantID,
			"provider", sel.Provider,
			"model", sel.Model,
			"image_model", imageModel,
			"wallpaper_mode", norm.wallpaperMode,
			"assets", len(assets),
			"degraded", degradationHint != "",
			"input_tokens", caller.TotalIn,
			"output_tokens", caller.TotalOut,
			"estimated_usd", call.EstimatedUSD())
	} else {
		e.log.Info("themegen: theme draft generated",
			"tenant_id", tenantID,
			"provider", sel.Provider,
			"model", sel.Model,
			"image_model", imageModel,
			"wallpaper_mode", norm.wallpaperMode,
			"assets", len(assets),
			"degraded", degradationHint != "",
			"input_tokens", caller.TotalIn,
			"output_tokens", caller.TotalOut)
	}

	return Draft{
		ManifestJSON:    canonJSON,
		Manifest:        finalManifest,
		Assets:          assets,
		Warnings:        warnings,
		DegradationHint: degradationHint,
		Model:           sel.Model,
		ImageModel:      imageModel,
	}, nil
}

func validateGeneratedResponse(raw string, norm normalizedInput) (theme.Manifest, []DraftAsset, []string, map[string]string, error) {
	env, err := parseGeneratedEnvelope(raw)
	if err != nil {
		return theme.Manifest{}, nil, nil, nil, err
	}

	m := env.Manifest
	if norm.mode == ModeDark || norm.mode == ModeLight {
		m.Mode = norm.mode
	}

	// Deterministic contrast & metadata repair BEFORE hard validation.
	m, warnings := repairManifest(m)

	var assets []DraftAsset
	switch norm.wallpaperMode {
	case WallpaperNone:
		m.Wallpapers = nil
	case WallpaperRaster:
		// Keep wallpaper spec hints for requested surfaces only; final src/specs
		// are populated after raster generation (or stripped if degraded).
		// Default omitted opacity to 0.55 here BEFORE ValidateManifest runs (which
		// would otherwise default nil opacity to 1.0).
		if len(m.Wallpapers) > 0 {
			filtered := make(map[string]theme.WallpaperSpec, len(norm.surfaces))
			for _, surf := range norm.surfaces {
				spec := m.Wallpapers[surf]
				spec.Src = "assets/" + surf + ".png"
				if spec.Opacity == nil {
					op := 0.55
					spec.Opacity = &op
				}
				filtered[surf] = spec
			}
			m.Wallpapers = filtered
		}
	case WallpaperSVG:
		cleanSpecs := make(map[string]theme.WallpaperSpec, len(norm.surfaces))
		for _, surf := range norm.surfaces {
			svgSrc := strings.TrimSpace(env.SVGWallpapers[surf])
			if svgSrc == "" {
				return theme.Manifest{}, nil, nil, nil, fmt.Errorf("missing svg_wallpapers.%s SVG content", surf)
			}
			va, err := theme.ValidateAsset(surf, surf+".svg", []byte(svgSrc))
			if err != nil {
				return theme.Manifest{}, nil, nil, nil, fmt.Errorf("svg_wallpapers.%s failed sanitizer: %w", surf, err)
			}
			spec := m.Wallpapers[surf]
			spec.Src = "assets/" + surf + ".svg"
			if spec.Opacity == nil {
				op := 0.5
				spec.Opacity = &op
			}
			if spec.Rendering == "" {
				spec.Rendering = theme.RenderingAuto
			}
			if spec.Veil == "" {
				spec.Veil = theme.VeilMedium
			}
			cleanSpecs[surf] = spec
			assets = append(assets, DraftAsset{
				Surface:     surf,
				Filename:    surf + ".svg",
				ContentType: va.ContentType,
				Data:        va.Data,
				SHA256:      va.SHA256,
			})
		}
		m.Wallpapers = cleanSpecs
	}

	validated, err := theme.ValidateManifest(m)
	if err != nil {
		return theme.Manifest{}, nil, nil, nil, err
	}
	return validated, assets, warnings, env.WallpaperPrompts, nil
}

func (e *Engine) generateRasterWallpapers(
	ctx context.Context,
	tenantID uuid.UUID,
	norm normalizedInput,
	manifest *theme.Manifest,
	prompts map[string]string,
	rec observe.StageRecorder,
) ([]DraftAsset, string, string, error) {
	if e.imageFactory == nil {
		manifest.Wallpapers = nil
		return nil, "", rasterDegradationHint, nil
	}
	imgGen, imgModel, err := e.imageFactory(ctx, tenantID)
	if errors.Is(err, imagegen.ErrNotConfigured) || errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
		manifest.Wallpapers = nil
		return nil, "", rasterDegradationHint, nil
	}
	if err != nil {
		return nil, "", "", err
	}

	cleanSpecs := make(map[string]theme.WallpaperSpec, len(norm.surfaces))
	assets := make([]DraftAsset, 0, len(norm.surfaces))

	for _, surf := range norm.surfaces {
		imgPrompt := buildRasterPrompt(surf, prompts[surf], *manifest, norm)
		res, err := imgGen.Generate(ctx, imgPrompt)
		if err != nil {
			return nil, "", "", err
		}
		rec.LLMTokens(observe.ProviderGemini, imgModel, res.PromptTokens, res.OutputTokens)
		// Enforce the 4 MiB Theme raster cap BEFORE ValidateAsset so oversized
		// (4–32 MiB) provider outputs return the permanent non-retryable
		// imagegen.ErrImageTooLarge (CodeInvalidArgument) instead of
		// ErrGenerationFailed (CodeUnavailable).
		if len(res.Data) > theme.MaxRasterBytes {
			return nil, "", "", imagegen.ErrImageTooLarge
		}

		ext := theme.ExtForContentType(res.ContentType)
		if ext == "" || ext == "svg" {
			ext = sniffRasterExt(res.Data)
		}
		va, verr := theme.ValidateAsset(surf, surf+"."+ext, res.Data)
		if verr != nil {
			return nil, "", "", fmt.Errorf("%w: generated raster wallpaper for %s: %v", ErrGenerationFailed, surf, verr)
		}
		spec := manifest.Wallpapers[surf]
		spec.Src = "assets/" + surf + "." + va.Ext
		if spec.Opacity == nil {
			op := 0.55
			spec.Opacity = &op
		}
		if spec.Rendering == "" {
			spec.Rendering = theme.RenderingAuto
		}
		if spec.Veil == "" {
			spec.Veil = theme.VeilMedium
		}
		cleanSpecs[surf] = spec
		assets = append(assets, DraftAsset{
			Surface:     surf,
			Filename:    surf + "." + va.Ext,
			ContentType: va.ContentType,
			Data:        va.Data,
			SHA256:      va.SHA256,
		})
	}
	manifest.Wallpapers = cleanSpecs
	return assets, imgModel, "", nil
}

func maxTokensFor(providerID, wallpaperMode string) int {
	// Anthropic and Gemini thinking models share max_tokens between thinking
	// and output under llmbuild.NewChat (matching planchat.chatMaxTokensFor), so
	// they need 16000 tokens to avoid truncating manifest + SVG JSON mid-stream.
	if providerID == anthropic.ProviderID || providerID == gemini.ProviderID {
		return thinkingMaxTokens
	}
	if wallpaperMode == WallpaperSVG {
		return svgMaxTokens
	}
	return defaultMaxTokens
}

func sniffRasterExt(data []byte) string {
	switch {
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "jpg"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "webp"
	default:
		return "png"
	}
}

// Compile-time proof *storage.Store satisfies the read-only Store seam.
var _ Store = (*storage.Store)(nil)
