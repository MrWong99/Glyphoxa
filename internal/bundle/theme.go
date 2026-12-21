package bundle

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
)

// hasCustomManifest reports whether t carries a non-null JSON manifest payload
// (as opposed to a built-in reference or an empty Theme struct).
func hasCustomManifest(t *Theme) bool {
	if t == nil {
		return false
	}
	trimmed := bytes.TrimSpace(t.Manifest)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// compactManifestJSON removes pretty-printing whitespace so Encode indentation
// never causes a manifest near theme.MaxManifestBytes to fail validation.
func compactManifestJSON(raw json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, fmt.Errorf("%w: theme manifest is not valid JSON: %v", ErrInvalidBundle, err)
	}
	return buf.Bytes(), nil
}

// exportTheme serializes the Campaign's bound Theme for a v8 Campaign Bundle
// (ADR-0076 §7). When campaign.ThemeID is NULL, nil is returned so the section
// is omitted. When withImages is false, the validated manifest travels without
// wallpaper asset bytes (matching Maps).
func exportTheme(ctx context.Context, st ExportStore, campaign storage.Campaign, withImages bool) (*Theme, error) {
	if !campaign.ThemeID.Valid {
		return nil, nil
	}

	th, err := st.GetTheme(ctx, campaign.TenantID, campaign.ThemeID.UUID)
	if errors.Is(err, storage.ErrNotFound) {
		// Theme deleted concurrently between GetCampaign and GetTheme; ON DELETE
		// SET NULL would clear campaign.theme_id, so omit cleanly.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("bundle: export: get theme %s: %w", campaign.ThemeID.UUID, err)
	}

	// Re-parse and normalize through the strict schema-v1 validator so the
	// exported manifest never leaks extra or malformed fields.
	manifest, err := theme.ParseManifest(th.ManifestJSON)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: theme %s manifest: %w", th.ID, err)
	}

	var bAssets []ThemeAsset
	if withImages && len(th.Assets) > 0 {
		sortedAssets := append([]storage.ThemeAsset(nil), th.Assets...)
		sort.Slice(sortedAssets, func(i, j int) bool {
			return sortedAssets[i].Surface < sortedAssets[j].Surface
		})
		for _, a := range sortedAssets {
			if _, declared := manifest.Wallpapers[a.Surface]; !declared {
				continue
			}
			data, ct, err := st.ReadMapImage(ctx, a.BlobKey)
			switch {
			case errors.Is(err, storage.ErrNotFound):
				// A wallpaper row whose blob is gone still allows the Campaign
				// backup to succeed (matching exportMaps); import will cleanly
				// strip the unbacked wallpaper entry while keeping the palette.
				continue
			case err != nil:
				return nil, fmt.Errorf("bundle: export: theme %s asset %s: %w", th.ID, a.Surface, err)
			}
			if ct == "" {
				ct = a.ContentType
			}
			ext := theme.ExtForContentType(ct)
			if ext == "" {
				ext = strings.TrimPrefix(strings.ToLower(path.Ext(a.BlobKey)), ".")
			}
			filename := a.Surface + "." + ext
			if spec, ok := manifest.Wallpapers[a.Surface]; ok && ext != "" {
				spec.Src = "assets/" + filename
				manifest.Wallpapers[a.Surface] = spec
			}
			bAssets = append(bAssets, ThemeAsset{
				Surface:     a.Surface,
				Filename:    filename,
				ContentType: ct,
				DataBase64:  base64.StdEncoding.EncodeToString(data),
			})
		}
	}

	canon, err := manifest.MarshalCanonical()
	if err != nil {
		return nil, fmt.Errorf("bundle: export: marshal theme %s manifest: %w", th.ID, err)
	}

	return &Theme{
		Manifest: canon,
		Assets:   bAssets,
	}, nil
}

// preparedTheme holds the fully validated Theme payload ready to persist inside
// an import transaction. Validation runs before the transaction opens so bad
// manifests, contrast failures, or adversarial SVG/raster assets fail cleanly
// without touching Postgres or blob storage.
type preparedTheme struct {
	builtinID         string
	manifest          theme.Manifest
	assets            map[string]theme.ValidatedAsset
	omittedWallpapers int
}

// prepareTheme validates a bundle's optional Theme section before any DB or
// blob writes occur.
func prepareTheme(bt *Theme, hasBlobs bool) (*preparedTheme, error) {
	if bt == nil {
		return nil, nil
	}

	builtinID := strings.TrimSpace(bt.BuiltinID)
	hasManifest := hasCustomManifest(bt)

	if builtinID != "" && hasManifest {
		return nil, fmt.Errorf("%w: theme cannot specify both builtin_id and manifest", ErrInvalidBundle)
	}
	if builtinID == "" && !hasManifest {
		return nil, fmt.Errorf("%w: theme must specify either builtin_id or manifest", ErrInvalidBundle)
	}

	if builtinID != "" {
		if !theme.IsBuiltinID(builtinID) {
			return nil, fmt.Errorf("%w: unknown built-in theme id %q (allowed: %q, %q)",
				ErrInvalidBundle, builtinID, theme.BuiltinDarkID, theme.BuiltinLightID)
		}
		if len(bt.Assets) > 0 {
			return nil, fmt.Errorf("%w: built-in theme %q must not carry wallpaper assets", ErrInvalidBundle, builtinID)
		}
		return &preparedTheme{builtinID: builtinID}, nil
	}

	compacted, err := compactManifestJSON(bt.Manifest)
	if err != nil {
		return nil, err
	}
	manifest, err := theme.ParseManifest(compacted)
	if err != nil {
		return nil, fmt.Errorf("%w: theme manifest: %v", ErrInvalidBundle, err)
	}

	if len(bt.Assets) > len(theme.Surfaces()) {
		return nil, fmt.Errorf("%w: theme carries %d assets (max %d)", ErrInvalidBundle, len(bt.Assets), len(theme.Surfaces()))
	}

	validated := make(map[string]theme.ValidatedAsset, len(bt.Assets))
	for i := range bt.Assets {
		a := &bt.Assets[i]
		surface := strings.ToLower(strings.TrimSpace(a.Surface))
		if !theme.ValidSurface(surface) {
			return nil, fmt.Errorf("%w: theme asset %d has invalid surface %q (allowed: app, session, planning)",
				ErrInvalidBundle, i, a.Surface)
		}
		if _, dup := validated[surface]; dup {
			return nil, fmt.Errorf("%w: duplicate theme asset for surface %q", ErrInvalidBundle, surface)
		}
		spec, declared := manifest.Wallpapers[surface]
		if !declared {
			return nil, fmt.Errorf("%w: theme asset for surface %q is not referenced in manifest.wallpapers",
				ErrInvalidBundle, surface)
		}
		if a.DataBase64 == "" {
			return nil, fmt.Errorf("%w: theme asset for surface %q has empty data_base64", ErrInvalidBundle, surface)
		}
		raw, err := base64.StdEncoding.DecodeString(a.DataBase64)
		if err != nil {
			return nil, fmt.Errorf("%w: theme asset for surface %q is not valid base64: %v", ErrInvalidBundle, surface, err)
		}

		filename := strings.TrimSpace(a.Filename)
		if filename == "" {
			filename = path.Base(spec.Src)
		} else if err := validateThemeAssetFilename(filename); err != nil {
			return nil, fmt.Errorf("%w: theme asset for surface %q filename: %v", ErrInvalidBundle, surface, err)
		}

		va, err := theme.ValidateAsset(surface, filename, raw)
		if err != nil {
			return nil, fmt.Errorf("%w: theme asset for surface %q: %v", ErrInvalidBundle, surface, err)
		}
		if ct := strings.ToLower(strings.TrimSpace(a.ContentType)); ct != "" && ct != va.ContentType {
			return nil, fmt.Errorf("%w: theme asset for surface %q content_type %q does not match detected %q",
				ErrInvalidBundle, surface, a.ContentType, va.ContentType)
		}
		if err := verifyThemeExtMatches(surface, spec.Src, va.Ext); err != nil {
			return nil, err
		}

		spec.Src = "assets/" + surface + "." + va.Ext
		manifest.Wallpapers[surface] = spec
		validated[surface] = va
	}

	// Strip wallpaper entries whose asset bytes were omitted from the export
	// (e.g. an include_images=false export) so the imported Theme stays valid
	// with its color palette intact (ADR-0076 §7).
	omitted := 0
	for _, surface := range theme.Surfaces() {
		if _, declared := manifest.Wallpapers[surface]; !declared {
			continue
		}
		if _, present := validated[surface]; !present {
			delete(manifest.Wallpapers, surface)
			omitted++
		}
	}
	if len(manifest.Wallpapers) == 0 {
		manifest.Wallpapers = nil
	}

	if len(validated) > 0 && !hasBlobs {
		return nil, fmt.Errorf("%w: theme %q carries wallpaper assets but this deployment has no blob store",
			ErrInvalidBundle, manifest.Name)
	}

	return &preparedTheme{
		manifest:          manifest,
		assets:            validated,
		omittedWallpapers: omitted,
	}, nil
}

// importTheme persists a validated bundled Theme into tenantID and binds it to
// campaignID inside the ambient import transaction (ADR-0076 §7).
//
// Fresh Theme UUIDs and destination-Tenant blob keys are always minted. Every
// wallpaper blob written to imgs is appended to written immediately so the
// caller's detached post-failure orphan sweep deletes them if the transaction
// rolls back.
func importTheme(
	ctx context.Context,
	tx ImportStore,
	campaignID, tenantID uuid.UUID,
	pt *preparedTheme,
	imgs MapImageWriter,
	written *[]string,
	res *ImportResult,
) error {
	if pt == nil {
		return nil
	}

	if pt.builtinID != "" {
		// Built-in Themes are shipped in the web bundle and never stored in
		// Postgres; campaigns.theme_id is a nullable UUID FK to themes(id), so
		// it stays NULL and the result reports the built-in reference.
		res.ThemeBuiltinID = pt.builtinID
		res.ThemeName = builtinDisplayName(pt.builtinID)
		return nil
	}

	existing, err := tx.ListThemes(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("bundle: import: list existing themes: %w", err)
	}
	resolvedName, err := disambiguateThemeName(pt.manifest.Name, existing)
	if err != nil {
		return fmt.Errorf("%w: theme name %q: %v", ErrInvalidBundle, pt.manifest.Name, err)
	}

	manifest := pt.manifest
	manifest.Name = resolvedName
	canonManifest, err := manifest.MarshalCanonical()
	if err != nil {
		return fmt.Errorf("%w: marshal theme manifest: %v", ErrInvalidBundle, err)
	}

	themeID := uuid.New()
	assetInputs := make([]storage.ThemeAssetInput, 0, len(pt.assets))
	for _, surface := range theme.Surfaces() {
		a, ok := pt.assets[surface]
		if !ok {
			continue
		}
		key, err := blob.Key(tenantID, "theme", themeID, surface+"."+a.Ext)
		if err != nil {
			return fmt.Errorf("bundle: import: theme %q asset %s blob key: %w", resolvedName, surface, err)
		}
		if err := imgs.WriteMapImage(ctx, key, a.ContentType, a.Data); err != nil {
			return fmt.Errorf("bundle: import: theme %q asset %s: %w", resolvedName, surface, err)
		}
		*written = append(*written, key)
		assetInputs = append(assetInputs, storage.ThemeAssetInput{
			Surface:     surface,
			BlobKey:     key,
			ContentType: a.ContentType,
			ByteSize:    int64(len(a.Data)),
			SHA256:      a.SHA256,
		})
	}

	created, err := tx.CreateTheme(ctx, storage.NewTheme{
		ID:           themeID,
		TenantID:     tenantID,
		Name:         resolvedName,
		Description:  manifest.Description,
		Mode:         manifest.Mode,
		ManifestJSON: canonManifest,
		Assets:       assetInputs,
	})
	if err != nil {
		return fmt.Errorf("bundle: import: create theme %q: %w", resolvedName, err)
	}

	if _, err := tx.SetCampaignTheme(ctx, tenantID, campaignID, &created.ID); err != nil {
		return fmt.Errorf("bundle: import: bind theme %q to campaign: %w", resolvedName, err)
	}

	res.ThemeID = created.ID
	res.ThemeName = created.Name
	res.ThemeAssets = len(assetInputs)
	res.ThemeWallpapersOmitted = pt.omittedWallpapers
	return nil
}

// disambiguateThemeName returns base if no existing Theme in the destination
// Tenant uses it (case-insensitively), or "<base> (2)", "<base> (3)", ...
// truncating base on rune boundaries when needed to stay within
// theme.MaxNameRunes (80) and never producing a reserved built-in name.
func disambiguateThemeName(base string, existing []storage.Theme) (string, error) {
	used := make(map[string]bool, len(existing))
	for _, t := range existing {
		used[strings.ToLower(strings.TrimSpace(t.Name))] = true
	}

	base = strings.TrimSpace(base)
	if !used[strings.ToLower(base)] && !theme.IsReservedName(base) {
		return base, nil
	}

	maxAttempts := len(existing) + 100
	for n := 2; n <= maxAttempts+2; n++ {
		suffix := fmt.Sprintf(" (%d)", n)
		maxPrefixRunes := theme.MaxNameRunes - utf8.RuneCountInString(suffix)
		prefix := strings.TrimRightFunc(truncateRunes(base, maxPrefixRunes), unicode.IsSpace)
		if prefix == "" {
			prefix = "Theme"
		}
		candidate := prefix + suffix
		if !used[strings.ToLower(candidate)] && !theme.IsReservedName(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("could not find a unique theme name for %q", base)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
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

func validateThemeAssetFilename(name string) error {
	if strings.ContainsAny(name, "/\\\x00:") || name == "." || name == ".." || strings.Contains(name, "..") {
		return errors.New("must be a plain filename without path separators")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return errors.New("must not contain control characters")
		}
	}
	return nil
}

func verifyThemeExtMatches(surface, manifestSrc, actualExt string) error {
	srcExt := strings.TrimPrefix(strings.ToLower(path.Ext(manifestSrc)), ".")
	if srcExt == "jpeg" {
		srcExt = "jpg"
	}
	if srcExt != actualExt {
		return fmt.Errorf("%w: wallpapers.%s.src extension (.%s) does not match asset type (.%s)",
			ErrInvalidBundle, surface, srcExt, actualExt)
	}
	return nil
}

func builtinDisplayName(id string) string {
	switch id {
	case theme.BuiltinDarkID:
		return theme.BuiltinDarkName
	case theme.BuiltinLightID:
		return theme.BuiltinLightName
	default:
		return id
	}
}
