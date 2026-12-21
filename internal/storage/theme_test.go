//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestThemes_CRUD_Bindings_AndErasureCascade(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantA, campA := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	tenantB, err := st.CreateTenant(ctx, "Tenant B")
	if err != nil {
		t.Fatal(err)
	}
	campB := insertCampaign(t, st, tenantB, "Campaign B")

	manifest := json.RawMessage(`{"schema_version":1,"name":"Saltmarsh Fog","mode":"dark","seeds":{"background":"#121a21","foreground":"#e8eff4","primary":"#26736a","primaryForeground":"#ffffff","accent":"#e3b341"}}`)

	// 1. CreateTheme + assets.
	t1, err := st.CreateTheme(ctx, storage.NewTheme{
		TenantID:     tenantA,
		Name:         "Saltmarsh Fog",
		Description:  "Sea-slate palette",
		Mode:         "dark",
		ManifestJSON: manifest,
		Assets: []storage.ThemeAssetInput{{
			Surface:     "app",
			BlobKey:     "t/" + tenantA.String() + "/theme/" + uuid.NewString() + "/app.svg",
			ContentType: "image/svg+xml",
			ByteSize:    128,
			SHA256:      "abc123",
		}},
	})
	if err != nil {
		t.Fatalf("CreateTheme: %v", err)
	}
	if len(t1.Assets) != 1 || t1.Assets[0].Surface != "app" {
		t.Fatalf("created assets = %+v", t1.Assets)
	}

	// 2. Unique (tenant_id, lower(name)) conflict within same tenant, allowed in another tenant.
	if _, err := st.CreateTheme(ctx, storage.NewTheme{
		TenantID: tenantA, Name: "saltmarsh fog", Mode: "dark", ManifestJSON: manifest,
	}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("duplicate lower(name) err = %v, want ErrConflict", err)
	}
	if _, err := st.CreateTheme(ctx, storage.NewTheme{
		TenantID: tenantB, Name: "Saltmarsh Fog", Mode: "dark", ManifestJSON: manifest,
	}); err != nil {
		t.Fatalf("same name in another tenant failed: %v", err)
	}

	// 3. Tenant isolation on GetTheme and GetThemeAssetInTenant.
	if _, err := st.GetTheme(ctx, tenantB, t1.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-tenant GetTheme = %v, want ErrNotFound", err)
	}
	if _, err := st.GetThemeAssetInTenant(ctx, tenantB, t1.ID, "app"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-tenant GetThemeAssetInTenant = %v, want ErrNotFound", err)
	}

	// 4. Bind to Campaign A; verify Campaign Guest scoped asset lookup succeeds for campA and fails for campB.
	if _, err := st.SetCampaignTheme(ctx, tenantA, campA, &t1.ID); err != nil {
		t.Fatalf("SetCampaignTheme: %v", err)
	}
	if _, err := st.SetCampaignTheme(ctx, tenantB, campB, &t1.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-tenant SetCampaignTheme = %v, want ErrNotFound", err)
	}
	if _, err := st.GetCampaignThemeAsset(ctx, campA, t1.ID, "app"); err != nil {
		t.Errorf("GetCampaignThemeAsset(campA): %v", err)
	}
	if _, err := st.GetCampaignThemeAsset(ctx, campB, t1.ID, "app"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("GetCampaignThemeAsset(campB) = %v, want ErrNotFound", err)
	}

	// 5. UpdateTheme replacing surface blob returns superseded blob key.
	newKey := "t/" + tenantA.String() + "/theme/" + t1.ID.String() + "/app.webp"
	oldKey := t1.Assets[0].BlobKey
	upd, removedKeys, err := st.UpdateTheme(ctx, storage.ThemeUpdate{
		ID: t1.ID, TenantID: tenantA, Name: "Saltmarsh Fog", Mode: "dark", ManifestJSON: manifest,
		Assets: []storage.ThemeAssetInput{{
			Surface: "app", BlobKey: newKey, ContentType: "image/webp", ByteSize: 256, SHA256: "def456",
		}},
	})
	if err != nil {
		t.Fatalf("UpdateTheme: %v", err)
	}
	if len(removedKeys) != 1 || removedKeys[0] != oldKey {
		t.Errorf("removedKeys = %v, want [%s]", removedKeys, oldKey)
	}
	if len(upd.Assets) != 1 || upd.Assets[0].BlobKey != newKey {
		t.Errorf("updated assets = %+v", upd.Assets)
	}

	// 6. Set users.default_theme_id -> DeleteTheme clears both campaign.theme_id and users.default_theme_id!
	u, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "777001", Name: "Ada"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserDefaultTheme(ctx, u.ID, t1.ID.String()); err != nil {
		t.Fatalf("SetUserDefaultTheme: %v", err)
	}
	gotU, err := st.GetUserByID(ctx, u.ID)
	if err != nil || gotU.DefaultThemeID != t1.ID.String() {
		t.Fatalf("user default_theme_id = %q, err=%v", gotU.DefaultThemeID, err)
	}

	delKeys, err := st.DeleteTheme(ctx, tenantA, t1.ID)
	if err != nil {
		t.Fatalf("DeleteTheme: %v", err)
	}
	if len(delKeys) != 1 || delKeys[0] != newKey {
		t.Errorf("DeleteTheme keys = %v, want [%s]", delKeys, newKey)
	}
	cAfter, err := st.GetCampaign(ctx, campA)
	if err != nil || cAfter.ThemeID.Valid {
		t.Errorf("campaign.theme_id after DeleteTheme = %+v, err=%v; want NULL", cAfter.ThemeID, err)
	}
	uAfter, err := st.GetUserByID(ctx, u.ID)
	if err != nil || uAfter.DefaultThemeID != "" {
		t.Errorf("user.default_theme_id after DeleteTheme = %q, err=%v; want empty", uAfter.DefaultThemeID, err)
	}

	// 7. GDPR Art. 17 EraseTenant cascades themes, theme_assets, and clears users.default_theme_id.
	t2, err := st.CreateTheme(ctx, storage.NewTheme{
		TenantID: tenantA, Name: "To Erase", Mode: "light", ManifestJSON: manifest,
		Assets: []storage.ThemeAssetInput{{
			Surface: "planning", BlobKey: "t/" + tenantA.String() + "/theme/erase/planning.png",
			ContentType: "image/png", ByteSize: 64, SHA256: "999",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetUserDefaultTheme(ctx, u.ID, t2.ID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EraseTenant(ctx, tenantA); err != nil {
		t.Fatalf("EraseTenant: %v", err)
	}
	if _, err := st.GetThemeByID(ctx, t2.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("theme survived EraseTenant: %v", err)
	}
	uErased, err := st.GetUserByID(ctx, u.ID)
	if err != nil || uErased.DefaultThemeID != "" {
		t.Errorf("user.default_theme_id after EraseTenant = %q, err=%v; want cleared", uErased.DefaultThemeID, err)
	}
}
