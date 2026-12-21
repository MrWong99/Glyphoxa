package theme_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
)

type fakeAssetStore struct {
	tenantAssets   map[string]storage.ThemeAsset
	campaignAssets map[string]storage.ThemeAsset
}

func assetKey(scopeID, themeID uuid.UUID, surface string) string {
	return scopeID.String() + "|" + themeID.String() + "|" + surface
}

func (f *fakeAssetStore) GetThemeAssetInTenant(_ context.Context, tenantID, themeID uuid.UUID, surface string) (storage.ThemeAsset, error) {
	if a, ok := f.tenantAssets[assetKey(tenantID, themeID, surface)]; ok {
		return a, nil
	}
	return storage.ThemeAsset{}, storage.ErrNotFound
}

func (f *fakeAssetStore) GetCampaignThemeAsset(_ context.Context, campaignID, themeID uuid.UUID, surface string) (storage.ThemeAsset, error) {
	if a, ok := f.campaignAssets[assetKey(campaignID, themeID, surface)]; ok {
		return a, nil
	}
	return storage.ThemeAsset{}, storage.ErrNotFound
}

type fakeBlobStore struct {
	data map[string][]byte
	ct   map[string]string
	gets int
}

func (f *fakeBlobStore) Put(_ context.Context, key, contentType string, r io.Reader, _ int64) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.data[key] = b
	f.ct[key] = contentType
	return nil
}

func (f *fakeBlobStore) Get(_ context.Context, key string) (io.ReadCloser, blob.Meta, error) {
	f.gets++
	b, ok := f.data[key]
	if !ok {
		return nil, blob.Meta{}, blob.ErrNotFound
	}
	return blob.NewReader(b), blob.Meta{ContentType: f.ct[key], Size: int64(len(b))}, nil
}

func (f *fakeBlobStore) Delete(_ context.Context, key string) error {
	delete(f.data, key)
	delete(f.ct, key)
	return nil
}

func (f *fakeBlobStore) List(_ context.Context, _ string) ([]string, error) { return nil, nil }

type staticAuthN struct{ u storage.User }

func (a staticAuthN) AuthenticateSession(_ context.Context, tok string) (storage.User, error) {
	if tok != "tok" {
		return storage.User{}, storage.ErrNotFound
	}
	return a.u, nil
}

type staticWorkspace struct{ ws storage.Workspace }

func (w staticWorkspace) ResolveWorkspace(context.Context, storage.User, string) (storage.Workspace, error) {
	return w.ws, nil
}

func TestAssetServer_AuthorizationAndHeaders(t *testing.T) {
	t.Parallel()

	tenantA := uuid.New()
	tenantB := uuid.New()
	campaignA := uuid.New()
	campaignOther := uuid.New()
	themeBound := uuid.New()
	themeUnbound := uuid.New()
	themeOtherTenant := uuid.New()
	now := time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC)

	keyBound, _ := blob.Key(tenantA, "theme", themeBound, "app.svg")
	keyUnbound, _ := blob.Key(tenantA, "theme", themeUnbound, "app.png")
	keyOther, _ := blob.Key(tenantB, "theme", themeOtherTenant, "app.svg")

	assetBound := storage.ThemeAsset{
		ThemeID: themeBound, Surface: "app", BlobKey: keyBound,
		ContentType: theme.ContentTypeSVG, ByteSize: int64(len(sampleSVG)), UpdatedAt: now,
	}
	assetUnbound := storage.ThemeAsset{
		ThemeID: themeUnbound, Surface: "app", BlobKey: keyUnbound,
		ContentType: theme.ContentTypePNG, ByteSize: int64(len(samplePNG)), UpdatedAt: now,
	}
	assetOther := storage.ThemeAsset{
		ThemeID: themeOtherTenant, Surface: "app", BlobKey: keyOther,
		ContentType: theme.ContentTypeSVG, ByteSize: int64(len(sampleSVG)), UpdatedAt: now,
	}

	store := &fakeAssetStore{
		tenantAssets: map[string]storage.ThemeAsset{
			assetKey(tenantA, themeBound, "app"):       assetBound,
			assetKey(tenantA, themeUnbound, "app"):     assetUnbound,
			assetKey(tenantB, themeOtherTenant, "app"): assetOther,
		},
		campaignAssets: map[string]storage.ThemeAsset{
			assetKey(campaignA, themeBound, "app"): assetBound,
		},
	}
	blobs := &fakeBlobStore{
		data: map[string][]byte{keyBound: sampleSVG, keyUnbound: samplePNG, keyOther: sampleSVG},
		ct:   map[string]string{keyBound: theme.ContentTypeSVG, keyUnbound: theme.ContentTypePNG, keyOther: theme.ContentTypeSVG},
	}
	srv := theme.NewAssetServer(store, blobs, slog.New(slog.DiscardHandler))

	send := func(ws storage.Workspace, url string, inm string) *httptest.ResponseRecorder {
		t.Helper()
		policy := auth.NewPolicy(staticAuthN{u: storage.User{ID: uuid.New(), DiscordUserID: "1"}}, nil).
			WithWorkspaces(staticWorkspace{ws: ws})
		rows := auth.MustGuardMounts(policy, []auth.GuardedMount{{
			Pattern:       "GET /api/v1/themes/{themeId}/assets/{surface}",
			Tenant:        auth.TenantRequired,
			Guest:         auth.GuestAny(),
			Handler:       http.HandlerFunc(srv.ServeAsset),
			CampaignScope: true,
		}})
		mux := http.NewServeMux()
		mux.Handle(rows[0].Pattern, rows[0].Handler)
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "tok"})
		if inm != "" {
			req.Header.Set("If-None-Match", inm)
		}
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	gmA := storage.Workspace{TenantID: tenantA}
	guestA := storage.Workspace{TenantID: tenantA, Guest: true, CampaignID: campaignA}

	// 1. Tenant Member reads any Theme owned by their active Tenant, with hardened headers & ETag.
	rr := send(gmA, "/api/v1/themes/"+themeBound.String()+"/assets/app", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("GM own bound theme: status = %d, want 200", rr.Code)
	}
	if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rr.Header().Get("Content-Security-Policy"); got != theme.AssetCSP {
		t.Errorf("CSP = %q, want %q", got, theme.AssetCSP)
	}
	if got := rr.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("Cache-Control = %q, want private, no-cache", got)
	}
	etag := rr.Header().Get("ETag")
	if etag != blob.ServeETag(keyBound, now) {
		t.Errorf("ETag = %q, want %q", etag, blob.ServeETag(keyBound, now))
	}

	// 2. If-None-Match -> 304 without reading the blob store again.
	getsBefore := blobs.gets
	rr304 := send(gmA, "/api/v1/themes/"+themeBound.String()+"/assets/app", etag)
	if rr304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match: status = %d, want 304", rr304.Code)
	}
	if blobs.gets != getsBefore {
		t.Errorf("304 triggered blob read: gets %d -> %d", getsBefore, blobs.gets)
	}

	// 3. Tenant Member reads another unbound Theme in own Tenant -> 200.
	if rr := send(gmA, "/api/v1/themes/"+themeUnbound.String()+"/assets/app", ""); rr.Code != http.StatusOK {
		t.Errorf("GM own unbound theme: status = %d, want 200", rr.Code)
	}

	// 4. Tenant Member requesting Tenant B's Theme -> 404.
	if rr := send(gmA, "/api/v1/themes/"+themeOtherTenant.String()+"/assets/app", ""); rr.Code != http.StatusNotFound {
		t.Errorf("GM cross-tenant theme: status = %d, want 404", rr.Code)
	}

	// 5. Campaign Guest WITH matching ?campaign= and bound theme -> 200 + sandbox CSP.
	rrGuest := send(guestA, "/api/v1/themes/"+themeBound.String()+"/assets/app?campaign="+campaignA.String(), "")
	if rrGuest.Code != http.StatusOK {
		t.Fatalf("Guest matching campaign & bound theme: status = %d, want 200", rrGuest.Code)
	}
	if got := rrGuest.Header().Get("Content-Security-Policy"); got != theme.AssetCSP {
		t.Errorf("Guest CSP = %q, want %q", got, theme.AssetCSP)
	}

	// 6. Campaign Guest WITHOUT ?campaign= -> 404.
	if rr := send(guestA, "/api/v1/themes/"+themeBound.String()+"/assets/app", ""); rr.Code != http.StatusNotFound {
		t.Errorf("Guest without ?campaign=: status = %d, want 404", rr.Code)
	}

	// 7. Campaign Guest with wrong ?campaign= -> 404.
	if rr := send(guestA, "/api/v1/themes/"+themeBound.String()+"/assets/app?campaign="+campaignOther.String(), ""); rr.Code != http.StatusNotFound {
		t.Errorf("Guest wrong ?campaign=: status = %d, want 404", rr.Code)
	}

	// 8. Campaign Guest requesting an unbound Theme of host Tenant -> 404.
	if rr := send(guestA, "/api/v1/themes/"+themeUnbound.String()+"/assets/app?campaign="+campaignA.String(), ""); rr.Code != http.StatusNotFound {
		t.Errorf("Guest unbound host theme: status = %d, want 404", rr.Code)
	}

	// 9. Campaign Guest requesting another Tenant's Theme -> 404.
	if rr := send(guestA, "/api/v1/themes/"+themeOtherTenant.String()+"/assets/app?campaign="+campaignA.String(), ""); rr.Code != http.StatusNotFound {
		t.Errorf("Guest cross-tenant theme: status = %d, want 404", rr.Code)
	}

	// 10. Invalid surface / invalid themeId -> 404.
	if rr := send(gmA, "/api/v1/themes/"+themeBound.String()+"/assets/login", ""); rr.Code != http.StatusNotFound {
		t.Errorf("invalid surface: status = %d, want 404", rr.Code)
	}
	if rr := send(gmA, "/api/v1/themes/not-a-uuid/assets/app", ""); rr.Code != http.StatusNotFound {
		t.Errorf("invalid themeId: status = %d, want 404", rr.Code)
	}
}
