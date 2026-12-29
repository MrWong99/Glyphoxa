package bundle_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
)

func testThemeSVG() []byte {
	return []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 120 80"><rect width="120" height="80" fill="#101820"/></svg>`)
}

func testThemePNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := range 4 {
		for x := range 4 {
			img.Set(x, y, color.RGBA{R: 0x1a, G: 0x22, B: 0x30, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func validThemeManifestJSON(t *testing.T, name string, withWallpapers bool) json.RawMessage {
	t.Helper()
	opacity := 0.75
	m := theme.Manifest{
		SchemaVersion: 1,
		Name:          name,
		Description:   "Misty harbour parchment and sea-glass accents.",
		Mode:          theme.ModeDark,
		Seeds: theme.Seeds{
			Background:        "#0f1419",
			Foreground:        "#f0f4f8",
			Primary:           "#2b6cb0",
			PrimaryForeground: "#ffffff",
			Accent:            "#d69e2e",
		},
		Overrides: &theme.Overrides{
			Card:         "#161e26",
			Border:       "#ffffff22",
			BorderStrong: "#ffffff44",
		},
	}
	if withWallpapers {
		m.Wallpapers = map[string]theme.WallpaperSpec{
			theme.SurfaceApp: {
				Src:       "assets/app.svg",
				Rendering: theme.RenderingAuto,
				Opacity:   &opacity,
				Veil:      theme.VeilMedium,
			},
			theme.SurfaceSession: {
				Src:       "assets/session.png",
				Rendering: theme.RenderingPixelated,
				Opacity:   &opacity,
				Veil:      theme.VeilStrong,
			},
		}
	}
	norm, err := theme.ValidateManifest(m)
	if err != nil {
		t.Fatalf("ValidateManifest: %v", err)
	}
	raw, err := norm.MarshalCanonical()
	if err != nil {
		t.Fatalf("MarshalCanonical: %v", err)
	}
	return raw
}

func seedCampaignWithTheme(t *testing.T, f *fakeStore, withWallpapers bool) (srcTenantID, srcCampaignID, srcThemeID uuid.UUID, blobKeys []string) {
	t.Helper()
	ctx := context.Background()
	srcTenantID = uuid.New()
	cid, err := f.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: srcTenantID,
		Name:     "Ghosts of Saltmarsh",
		System:   "dnd5e",
		Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}

	tid := uuid.New()
	var assetInputs []storage.ThemeAssetInput
	if withWallpapers {
		svgBytes := testThemeSVG()
		pngBytes := testThemePNG(t)
		appKey, err := blob.Key(srcTenantID, "theme", tid, "app.svg")
		if err != nil {
			t.Fatalf("blob.Key app: %v", err)
		}
		sessKey, err := blob.Key(srcTenantID, "theme", tid, "session.png")
		if err != nil {
			t.Fatalf("blob.Key session: %v", err)
		}
		if err := f.WriteMapImage(ctx, appKey, theme.ContentTypeSVG, svgBytes); err != nil {
			t.Fatalf("WriteMapImage app: %v", err)
		}
		if err := f.WriteMapImage(ctx, sessKey, theme.ContentTypePNG, pngBytes); err != nil {
			t.Fatalf("WriteMapImage session: %v", err)
		}
		vaApp, err := theme.ValidateAsset(theme.SurfaceApp, "app.svg", svgBytes)
		if err != nil {
			t.Fatalf("ValidateAsset app: %v", err)
		}
		vaSess, err := theme.ValidateAsset(theme.SurfaceSession, "session.png", pngBytes)
		if err != nil {
			t.Fatalf("ValidateAsset session: %v", err)
		}
		assetInputs = []storage.ThemeAssetInput{
			{Surface: theme.SurfaceApp, BlobKey: appKey, ContentType: vaApp.ContentType, ByteSize: int64(len(vaApp.Data)), SHA256: vaApp.SHA256},
			{Surface: theme.SurfaceSession, BlobKey: sessKey, ContentType: vaSess.ContentType, ByteSize: int64(len(vaSess.Data)), SHA256: vaSess.SHA256},
		}
		blobKeys = []string{appKey, sessKey}
	}

	created, err := f.CreateTheme(ctx, storage.NewTheme{
		ID:           tid,
		TenantID:     srcTenantID,
		Name:         "Saltmarsh Fog",
		Description:  "Misty harbour parchment and sea-glass accents.",
		Mode:         theme.ModeDark,
		ManifestJSON: validThemeManifestJSON(t, "Saltmarsh Fog", withWallpapers),
		Assets:       assetInputs,
	})
	if err != nil {
		t.Fatalf("CreateTheme: %v", err)
	}
	if _, err := f.SetCampaignTheme(ctx, srcTenantID, cid, &created.ID); err != nil {
		t.Fatalf("SetCampaignTheme: %v", err)
	}
	return srcTenantID, cid, created.ID, blobKeys
}

func multipartServeImportRequest(t *testing.T, b *bundle.Bundle, tenantID uuid.UUID) *http.Request {
	t.Helper()
	var gz bytes.Buffer
	if err := bundle.Encode(&gz, b); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	pw, err := mw.CreateFormFile("bundle", "campaign.glyphoxa.json.gz")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := pw.Write(gz.Bytes()); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return asOperator(req, tenantID)
}

func TestThemeRoundTrip_WithImages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := newFakeStore()
	srcTenantID, srcCampaignID, srcThemeID, srcBlobKeys := seedCampaignWithTheme(t, src, true)

	exported, err := bundle.Export(ctx, src, srcCampaignID, bundle.ExportOptions{IncludeImages: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if exported.FormatVersion != 10 {
		t.Fatalf("FormatVersion = %d, want 10", exported.FormatVersion)
	}
	if exported.Campaign.Theme == nil {
		t.Fatal("exported bundle missing Theme section")
	}
	if len(exported.Campaign.Theme.Assets) != 2 {
		t.Fatalf("exported Theme assets = %d, want 2", len(exported.Campaign.Theme.Assets))
	}

	// Wire round-trip via Encode -> Decode, and verify source IDs / blob keys
	// never leak onto the wire (ADR-0053 §2/§4).
	var wire bytes.Buffer
	if err := bundle.Encode(&wire, exported); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	gzr, err := gzip.NewReader(bytes.NewReader(wire.Bytes()))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	plain, err := io.ReadAll(gzr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	for _, secret := range append([]string{srcTenantID.String(), srcThemeID.String()}, srcBlobKeys...) {
		if bytes.Contains(plain, []byte(secret)) {
			t.Errorf("exported bundle leaked source identifier/key %q", secret)
		}
	}

	decoded, err := bundle.Decode(&wire)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if err := bundle.ValidateCaps(decoded); err != nil {
		t.Fatalf("ValidateCaps: %v", err)
	}

	dst := newFakeStore()
	dstTenantID := uuid.New()
	res, err := bundle.Import(ctx, dst, dstTenantID, decoded)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}

	if res.ThemeID == uuid.Nil {
		t.Fatal("ImportResult.ThemeID is nil")
	}
	if res.ThemeID == srcThemeID {
		t.Fatal("Import reused source Theme UUID instead of minting a fresh one")
	}
	if res.ThemeName != "Saltmarsh Fog" {
		t.Errorf("ThemeName = %q, want %q", res.ThemeName, "Saltmarsh Fog")
	}
	if res.ThemeAssets != 2 || res.ThemeWallpapersOmitted != 0 {
		t.Errorf("ThemeAssets=%d ThemeWallpapersOmitted=%d, want 2/0", res.ThemeAssets, res.ThemeWallpapersOmitted)
	}

	dstCampaign, err := dst.GetCampaign(ctx, res.CampaignID)
	if err != nil {
		t.Fatalf("GetCampaign: %v", err)
	}
	if !dstCampaign.ThemeID.Valid || dstCampaign.ThemeID.UUID != res.ThemeID {
		t.Fatalf("dstCampaign.ThemeID = %+v, want %s", dstCampaign.ThemeID, res.ThemeID)
	}

	dstTheme, err := dst.GetTheme(ctx, dstTenantID, res.ThemeID)
	if err != nil {
		t.Fatalf("GetTheme: %v", err)
	}
	if len(dstTheme.Assets) != 2 {
		t.Fatalf("dstTheme.Assets = %d, want 2", len(dstTheme.Assets))
	}
	wantPrefix := fmt.Sprintf("t/%s/theme/%s/", dstTenantID, res.ThemeID)
	for _, a := range dstTheme.Assets {
		if !strings.HasPrefix(a.BlobKey, wantPrefix) {
			t.Errorf("asset %s blob key %q does not have destination tenant/theme prefix %q", a.Surface, a.BlobKey, wantPrefix)
		}
		raw, ct, err := dst.ReadMapImage(ctx, a.BlobKey)
		if err != nil {
			t.Fatalf("ReadMapImage(%q): %v", a.BlobKey, err)
		}
		if len(raw) == 0 || ct != a.ContentType {
			t.Errorf("asset %s stored bytes len=%d ct=%q, want non-empty ct=%q", a.Surface, len(raw), ct, a.ContentType)
		}
	}
}

func TestThemeRoundTrip_WithoutImagesStripsWallpapersAndKeepsPalette(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := newFakeStore()
	_, srcCampaignID, srcThemeID, _ := seedCampaignWithTheme(t, src, true)

	// Default export has IncludeImages=false: manifest travels, asset bytes do not.
	exported, err := bundle.Export(ctx, src, srcCampaignID, bundle.ExportOptions{IncludeImages: false})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if exported.Campaign.Theme == nil {
		t.Fatal("exported bundle missing Theme section")
	}
	if len(exported.Campaign.Theme.Assets) != 0 {
		t.Fatalf("expected 0 embedded wallpaper assets when IncludeImages=false, got %d", len(exported.Campaign.Theme.Assets))
	}

	dst := newFakeStore()
	dstTenantID := uuid.New()
	res, err := bundle.Import(ctx, dst, dstTenantID, exported)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.ThemeID == uuid.Nil || res.ThemeID == srcThemeID {
		t.Fatalf("unexpected ThemeID %s (src=%s)", res.ThemeID, srcThemeID)
	}
	if res.ThemeAssets != 0 || res.ThemeWallpapersOmitted != 2 {
		t.Errorf("ThemeAssets=%d ThemeWallpapersOmitted=%d, want 0/2", res.ThemeAssets, res.ThemeWallpapersOmitted)
	}
	if len(dst.images) != 0 {
		t.Errorf("expected 0 blobs written when images omitted, got %d", len(dst.images))
	}

	dstTheme, err := dst.GetTheme(ctx, dstTenantID, res.ThemeID)
	if err != nil {
		t.Fatalf("GetTheme: %v", err)
	}
	parsed, err := theme.ParseManifest(dstTheme.ManifestJSON)
	if err != nil {
		t.Fatalf("persisted manifest must remain valid: %v", err)
	}
	if len(parsed.Wallpapers) != 0 {
		t.Errorf("expected omitted wallpapers stripped from persisted manifest, got %+v", parsed.Wallpapers)
	}
	if parsed.Seeds.Background != "#0f1419" || parsed.Seeds.Primary != "#2b6cb0" || parsed.Overrides == nil || parsed.Overrides.Card != "#161e26" {
		t.Errorf("color palette not preserved: %+v", parsed)
	}
}

func TestThemeImport_BuiltinReference(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, id := range []string{theme.BuiltinDarkID, theme.BuiltinLightID} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			dst := newFakeStore()
			dstTenantID := uuid.New()
			b := &bundle.Bundle{
				FormatVersion: bundle.FormatVersion,
				Campaign: bundle.Campaign{
					Name: "Built-in Camp", System: "dnd5e", Language: "en",
					Theme: &bundle.Theme{BuiltinID: id},
				},
			}
			res, err := bundle.Import(ctx, dst, dstTenantID, b)
			if err != nil {
				t.Fatalf("Import: %v", err)
			}
			if res.ThemeID != uuid.Nil {
				t.Errorf("ThemeID = %s, want uuid.Nil for built-in reference", res.ThemeID)
			}
			if res.ThemeBuiltinID != id {
				t.Errorf("ThemeBuiltinID = %q, want %q", res.ThemeBuiltinID, id)
			}
			if len(dst.themes) != 0 {
				t.Errorf("built-in reference should not create a DB theme row, got %d", len(dst.themes))
			}
			c, err := dst.GetCampaign(ctx, res.CampaignID)
			if err != nil {
				t.Fatalf("GetCampaign: %v", err)
			}
			if c.ThemeID.Valid {
				t.Errorf("campaign.ThemeID should stay NULL for built-in reference, got %+v", c.ThemeID)
			}
		})
	}
}

func TestThemeImport_NameCollisionDisambiguation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dst := newFakeStore()
	dstTenantID := uuid.New()

	// Seed an existing Theme with different casing to prove case-insensitive matching.
	if _, err := dst.CreateTheme(ctx, storage.NewTheme{
		TenantID:     dstTenantID,
		Name:         "saltmarsh fog",
		Mode:         theme.ModeDark,
		ManifestJSON: validThemeManifestJSON(t, "saltmarsh fog", false),
	}); err != nil {
		t.Fatalf("seed existing theme: %v", err)
	}

	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "Saltmarsh Import", System: "dnd5e", Language: "en",
			Theme: &bundle.Theme{Manifest: validThemeManifestJSON(t, "Saltmarsh Fog", false)},
		},
	}

	res2, err := bundle.Import(ctx, dst, dstTenantID, b)
	if err != nil {
		t.Fatalf("Import #1: %v", err)
	}
	if res2.ThemeName != "Saltmarsh Fog (2)" {
		t.Fatalf("Import #1 ThemeName = %q, want %q", res2.ThemeName, "Saltmarsh Fog (2)")
	}
	th2, err := dst.GetTheme(ctx, dstTenantID, res2.ThemeID)
	if err != nil {
		t.Fatalf("GetTheme #2: %v", err)
	}
	m2, err := theme.ParseManifest(th2.ManifestJSON)
	if err != nil {
		t.Fatalf("ParseManifest #2: %v", err)
	}
	if m2.Name != "Saltmarsh Fog (2)" {
		t.Errorf("manifest.name = %q, want %q", m2.Name, "Saltmarsh Fog (2)")
	}

	res3, err := bundle.Import(ctx, dst, dstTenantID, b)
	if err != nil {
		t.Fatalf("Import #2: %v", err)
	}
	if res3.ThemeName != "Saltmarsh Fog (3)" {
		t.Fatalf("Import #2 ThemeName = %q, want %q", res3.ThemeName, "Saltmarsh Fog (3)")
	}

	// Long 80-rune name collision must truncate cleanly on rune boundaries so
	// the disambiguated name still fits within theme.MaxNameRunes (80).
	longBase := strings.Repeat("é", theme.MaxNameRunes)
	if _, err := dst.CreateTheme(ctx, storage.NewTheme{
		TenantID:     dstTenantID,
		Name:         longBase,
		Mode:         theme.ModeDark,
		ManifestJSON: validThemeManifestJSON(t, longBase, false),
	}); err != nil {
		t.Fatalf("seed long theme: %v", err)
	}
	longBundle := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "Long Name Import", System: "dnd5e", Language: "en",
			Theme: &bundle.Theme{Manifest: validThemeManifestJSON(t, longBase, false)},
		},
	}
	resLong, err := bundle.Import(ctx, dst, dstTenantID, longBundle)
	if err != nil {
		t.Fatalf("Import long name: %v", err)
	}
	if !strings.HasSuffix(resLong.ThemeName, " (2)") {
		t.Errorf("long ThemeName = %q, want suffix ' (2)'", resLong.ThemeName)
	}
	if runes := utf8.RuneCountInString(resLong.ThemeName); runes > theme.MaxNameRunes {
		t.Errorf("long ThemeName rune count = %d, exceeds %d", runes, theme.MaxNameRunes)
	}
	if !utf8.ValidString(resLong.ThemeName) {
		t.Error("long ThemeName is not valid UTF-8")
	}
}

func TestThemeImport_BackwardsCompatibilityV1ToV7(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for v := 1; v <= 7; v++ {
		raw := fmt.Sprintf(`{"format_version":%d,"exported_at":"2026-07-10T20:00:00Z","campaign":{"name":"Legacy v%d","system":"dnd5e","language":"en","agents":[]}}`, v, v)
		b, err := bundle.Decode(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("Decode v%d: %v", v, err)
		}
		dst := newFakeStore()
		res, err := bundle.Import(ctx, dst, uuid.New(), b)
		if err != nil {
			t.Fatalf("Import v%d: %v", v, err)
		}
		if res.ThemeID != uuid.Nil || res.ThemeBuiltinID != "" {
			t.Errorf("v%d unexpectedly imported a theme: id=%s builtin=%q", v, res.ThemeID, res.ThemeBuiltinID)
		}
	}
}

func TestThemeImport_AdversarialRejection(t *testing.T) {
	t.Parallel()

	pngBytes := testThemePNG(t)
	svgBytes := testThemeSVG()
	gifBytes := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")

	cases := map[string]*bundle.Theme{
		"empty theme object": {},
		"both builtin_id and manifest": {
			BuiltinID: theme.BuiltinDarkID,
			Manifest:  validThemeManifestJSON(t, "Both", false),
		},
		"unknown builtin_id": {
			BuiltinID: "midnight-purple",
		},
		"builtin with assets": {
			BuiltinID: theme.BuiltinDarkID,
			Assets: []bundle.ThemeAsset{{
				Surface:    theme.SurfaceApp,
				Filename:   "app.svg",
				DataBase64: base64.StdEncoding.EncodeToString(svgBytes),
			}},
		},
		"future schema_version": {
			Manifest: json.RawMessage(`{"schema_version":2,"name":"Future","mode":"dark","seeds":{"background":"#000000","foreground":"#ffffff","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d69e2e"}}`),
		},
		"unknown field inside manifest": {
			Manifest: json.RawMessage(`{"schema_version":1,"name":"Sneaky","mode":"dark","custom_css":"body{display:none}","seeds":{"background":"#000000","foreground":"#ffffff","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d69e2e"}}`),
		},
		"low WCAG contrast": {
			Manifest: json.RawMessage(`{"schema_version":1,"name":"Unreadable","mode":"dark","seeds":{"background":"#222222","foreground":"#333333","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d69e2e"}}`),
		},
		"reserved built-in name": {
			Manifest: json.RawMessage(`{"schema_version":1,"name":"Arcane Dark","mode":"dark","seeds":{"background":"#000000","foreground":"#ffffff","primary":"#2b6cb0","primaryForeground":"#ffffff","accent":"#d69e2e"}}`),
		},
		"SVG with script tag": {
			Manifest: validThemeManifestJSON(t, "XSS SVG", true),
			Assets: []bundle.ThemeAsset{{
				Surface:     theme.SurfaceApp,
				Filename:    "app.svg",
				ContentType: theme.ContentTypeSVG,
				DataBase64:  base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><script>alert(1)</script></svg>`)),
			}},
		},
		"SVG with DTD internal subset": {
			Manifest: validThemeManifestJSON(t, "XXE SVG", true),
			Assets: []bundle.ThemeAsset{{
				Surface:     theme.SurfaceApp,
				Filename:    "app.svg",
				ContentType: theme.ContentTypeSVG,
				DataBase64:  base64.StdEncoding.EncodeToString([]byte(`<!DOCTYPE svg [<!ENTITY xxe "evil">]><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10"/></svg>`)),
			}},
		},
		"SVG with external href": {
			Manifest: validThemeManifestJSON(t, "SSRF SVG", true),
			Assets: []bundle.ThemeAsset{{
				Surface:     theme.SurfaceApp,
				Filename:    "app.svg",
				ContentType: theme.ContentTypeSVG,
				DataBase64:  base64.StdEncoding.EncodeToString([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><image href="https://evil.example/track.png"/></svg>`)),
			}},
		},
		"GIF disguised as PNG": {
			Manifest: validThemeManifestJSON(t, "GIF Spoof", true),
			Assets: []bundle.ThemeAsset{{
				Surface:     theme.SurfaceSession,
				Filename:    "session.png",
				ContentType: theme.ContentTypePNG,
				DataBase64:  base64.StdEncoding.EncodeToString(gifBytes),
			}},
		},
		"unreferenced asset surface": {
			Manifest: validThemeManifestJSON(t, "Unreferenced", false),
			Assets: []bundle.ThemeAsset{{
				Surface:     theme.SurfaceApp,
				Filename:    "app.svg",
				ContentType: theme.ContentTypeSVG,
				DataBase64:  base64.StdEncoding.EncodeToString(svgBytes),
			}},
		},
		"duplicate asset surface": {
			Manifest: validThemeManifestJSON(t, "Duplicate Surface", true),
			Assets: []bundle.ThemeAsset{
				{Surface: theme.SurfaceApp, Filename: "app.svg", DataBase64: base64.StdEncoding.EncodeToString(svgBytes)},
				{Surface: theme.SurfaceApp, Filename: "app.svg", DataBase64: base64.StdEncoding.EncodeToString(svgBytes)},
			},
		},
		"path traversal in asset filename": {
			Manifest: validThemeManifestJSON(t, "Traversal", true),
			Assets: []bundle.ThemeAsset{{
				Surface:    theme.SurfaceApp,
				Filename:   "../app.svg",
				DataBase64: base64.StdEncoding.EncodeToString(svgBytes),
			}},
		},
		"spoofed content_type": {
			Manifest: validThemeManifestJSON(t, "Spoofed CT", true),
			Assets: []bundle.ThemeAsset{{
				Surface:     theme.SurfaceSession,
				Filename:    "session.png",
				ContentType: theme.ContentTypeSVG,
				DataBase64:  base64.StdEncoding.EncodeToString(pngBytes),
			}},
		},
		"invalid base64": {
			Manifest: validThemeManifestJSON(t, "Bad B64", true),
			Assets: []bundle.ThemeAsset{{
				Surface:    theme.SurfaceApp,
				Filename:   "app.svg",
				DataBase64: "%%%not-base64%%%",
			}},
		},
	}

	for name, bt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dst := newFakeStore()
			b := &bundle.Bundle{
				FormatVersion: bundle.FormatVersion,
				Campaign: bundle.Campaign{
					Name: "Adversarial", System: "dnd5e", Language: "en",
					Theme: bt,
				},
			}
			_, err := bundle.Import(context.Background(), dst, uuid.New(), b)
			if !errors.Is(err, bundle.ErrInvalidBundle) {
				t.Fatalf("err = %v, want ErrInvalidBundle", err)
			}
			if len(dst.campaigns) != 0 || len(dst.themes) != 0 || len(dst.images) != 0 {
				t.Errorf("rejected import wrote state: campaigns=%d themes=%d blobs=%d",
					len(dst.campaigns), len(dst.themes), len(dst.images))
			}
		})
	}
}

func TestThemeImport_NoBlobStoreRejectsEmbeddedAssets(t *testing.T) {
	t.Parallel()
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "No Blobs", System: "dnd5e", Language: "en",
			Theme: &bundle.Theme{
				Manifest: validThemeManifestJSON(t, "With Assets", true),
				Assets: []bundle.ThemeAsset{{
					Surface:    theme.SurfaceApp,
					Filename:   "app.svg",
					DataBase64: base64.StdEncoding.EncodeToString(testThemeSVG()),
				}},
			},
		},
	}
	_, err := bundle.Import(context.Background(), noBlobTx{newFakeStore()}, uuid.New(), b)
	if !errors.Is(err, bundle.ErrInvalidBundle) || !strings.Contains(err.Error(), "no blob store") {
		t.Fatalf("err = %v, want ErrInvalidBundle naming no blob store", err)
	}
}

func TestThemeImport_RollbackSweepsOrphanBlobsOnDetachedContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	dst := newFakeStore()

	var sweepSawLiveCtx int
	dst.deleteImageFn = func(sweepCtx context.Context, _ string) error {
		if sweepCtx.Err() != nil {
			t.Errorf("orphan blob sweep inherited canceled context: %v", sweepCtx.Err())
		} else {
			sweepSawLiveCtx++
		}
		return nil
	}

	// Build a bundle with a valid Theme carrying 2 wallpaper assets AND a
	// dangling Edge that forces the import transaction to fail AFTER the Theme
	// wallpaper blobs were written. Cancel the caller ctx right before COMMIT
	// failure via commitFailTx so both mid-tx failure and canceled-ctx sweep are proven.
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "Doomed Theme Import", System: "dnd5e", Language: "en",
			Theme: &bundle.Theme{
				Manifest: validThemeManifestJSON(t, "Rollback Theme", true),
				Assets: []bundle.ThemeAsset{
					{
						Surface:     theme.SurfaceApp,
						Filename:    "app.svg",
						ContentType: theme.ContentTypeSVG,
						DataBase64:  base64.StdEncoding.EncodeToString(testThemeSVG()),
					},
					{
						Surface:     theme.SurfaceSession,
						Filename:    "session.png",
						ContentType: theme.ContentTypePNG,
						DataBase64:  base64.StdEncoding.EncodeToString(testThemePNG(t)),
					},
				},
			},
			Nodes: []bundle.Node{{ID: "n1", Type: "location", Name: "Harbour"}},
			Edges: []bundle.Edge{{From: "n1", To: "missing-node", Type: "knows"}},
		},
	}

	// Cancel ctx before calling Import; fakeStore doesn't block on ctx during
	// writes, so this directly tests that Import's post-failure sweep detaches
	// from an already-canceled caller ctx!
	cancel()

	_, err := bundle.Import(ctx, dst, uuid.New(), b)
	if err == nil {
		t.Fatal("expected import failure from dangling edge")
	}
	if len(dst.images) != 0 {
		t.Fatalf("rollback left %d orphaned theme wallpaper blob(s): %v", len(dst.images), dst.images)
	}
	if len(dst.deletedImages) != 2 {
		t.Fatalf("expected 2 deleted theme wallpaper blobs, got %d (%v)", len(dst.deletedImages), dst.deletedImages)
	}
	if sweepSawLiveCtx != 2 {
		t.Fatalf("sweepSawLiveCtx = %d, want 2", sweepSawLiveCtx)
	}
}

func TestServeImport_ThemePlanLimitsAndResponseSummary(t *testing.T) {
	svgB64 := base64.StdEncoding.EncodeToString(testThemeSVG())
	pngBytes := testThemePNG(t)
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)

	makeThemeBundle := func(withAssets bool) *bundle.Bundle {
		var assets []bundle.ThemeAsset
		if withAssets {
			assets = []bundle.ThemeAsset{
				{Surface: theme.SurfaceApp, Filename: "app.svg", ContentType: theme.ContentTypeSVG, DataBase64: svgB64},
				{Surface: theme.SurfaceSession, Filename: "session.png", ContentType: theme.ContentTypePNG, DataBase64: pngB64},
			}
		}
		return &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "Saltmarsh", System: "dnd5e", Language: "en",
				Theme: &bundle.Theme{
					Manifest: validThemeManifestJSON(t, "Saltmarsh Fog", true),
					Assets:   assets,
				},
			},
		}
	}

	t.Run("max_themes exceeded returns 409 naming limit", func(t *testing.T) {
		st := newFakeStore()
		ps := &planStore{bag: `{"max_themes": 10}`, usage: limits.Usage{Themes: 10}}
		h := &bundle.Handler{Quota: limits.NewQuota(ps, limits.Limits{}, limits.Limits{})}
		h.SetImportStoreForTest(st)

		rec := httptest.NewRecorder()
		h.ServeImport(rec, multipartServeImportRequest(t, makeThemeBundle(false), uuid.New()))
		assertRefusedNamingLimit(t, st, rec, "this import needs 11 themes", "your plan allows 10 themes")
		if len(st.themes) != 0 {
			t.Errorf("refused import persisted %d themes", len(st.themes))
		}
	})

	t.Run("max_blob_bytes exceeded by wallpaper assets returns 409 naming limit", func(t *testing.T) {
		st := newFakeStore()
		ps := &planStore{bag: `{"max_blob_bytes": 50}`, usage: limits.Usage{BlobBytes: 0}}
		h := &bundle.Handler{Quota: limits.NewQuota(ps, limits.Limits{}, limits.Limits{})}
		h.SetImportStoreForTest(st)

		rec := httptest.NewRecorder()
		h.ServeImport(rec, multipartServeImportRequest(t, makeThemeBundle(true), uuid.New()))
		assertRefusedNamingLimit(t, st, rec, "of images and audio", "your plan allows 50 bytes")
		if len(st.images) != 0 {
			t.Errorf("refused import wrote %d blobs", len(st.images))
		}
	})

	t.Run("built-in theme does not consume max_themes", func(t *testing.T) {
		st := newFakeStore()
		ps := &planStore{bag: `{"max_themes": 1}`, usage: limits.Usage{Themes: 1}}
		h := &bundle.Handler{Quota: limits.NewQuota(ps, limits.Limits{}, limits.Limits{})}
		h.SetImportStoreForTest(st)

		b := &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "Built-in Camp", System: "dnd5e", Language: "en",
				Theme: &bundle.Theme{BuiltinID: theme.BuiltinLightID},
			},
		}
		rec := httptest.NewRecorder()
		h.ServeImport(rec, multipartServeImportRequest(t, b, uuid.New()))
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp["theme_builtin_id"] != theme.BuiltinLightID || resp["theme_name"] != theme.BuiltinLightName {
			t.Errorf("unexpected theme summary in response: %+v", resp)
		}
	})

	t.Run("successful import returns Theme summary fields", func(t *testing.T) {
		st := newFakeStore()
		ps := &planStore{bag: `{"max_themes": 10, "max_blob_bytes": 1048576}`}
		h := &bundle.Handler{Quota: limits.NewQuota(ps, limits.Limits{}, limits.Limits{})}
		h.SetImportStoreForTest(st)

		rec := httptest.NewRecorder()
		h.ServeImport(rec, multipartServeImportRequest(t, makeThemeBundle(false), uuid.New()))
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp["theme_id"] == "" || resp["theme_id"] == nil {
			t.Errorf("missing theme_id in response: %+v", resp)
		}
		if resp["theme_name"] != "Saltmarsh Fog" {
			t.Errorf("theme_name = %v, want Saltmarsh Fog", resp["theme_name"])
		}
		if resp["theme_assets"] != float64(0) || resp["theme_wallpapers_omitted"] != float64(2) {
			t.Errorf("theme_assets=%v theme_wallpapers_omitted=%v, want 0/2", resp["theme_assets"], resp["theme_wallpapers_omitted"])
		}
	})
}
