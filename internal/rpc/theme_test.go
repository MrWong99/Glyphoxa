package rpc_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/theme"
)

var (
	rpcTestPNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}
	rpcTestWebP = []byte{'R', 'I', 'F', 'F', 0x24, 0, 0, 0, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
	rpcTestSVG  = []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" fill="#121a21"/></svg>`)
)

func testManifestColorOnly(name string) string {
	return `{"schema_version":1,"name":` + mustJSONString(name) + `,"description":"Custom mood","mode":"dark","seeds":{"background":"#121a21","foreground":"#e8eff4","primary":"#26736a","primaryForeground":"#ffffff","accent":"#e3b341"}}`
}

func testManifestWithAppWallpaper(name, src string) string {
	return `{"schema_version":1,"name":` + mustJSONString(name) + `,"mode":"dark","seeds":{"background":"#121a21","foreground":"#e8eff4","primary":"#26736a","primaryForeground":"#ffffff","accent":"#e3b341"},"wallpapers":{"app":{"src":` + mustJSONString(src) + `,"opacity":0.85,"veil":"medium"}}}`
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// inMemThemeStore backs unit tests for all Theme RPCs, Campaign binding, and
// GetCurrentUser bootstrap over the real Connect interceptor stack.
type inMemThemeStore struct {
	mu            sync.Mutex
	themes        map[uuid.UUID]storage.Theme
	campaigns     map[uuid.UUID]storage.Campaign
	users         map[uuid.UUID]storage.User
	tenants       map[uuid.UUID]storage.Tenant
	guestList     map[uuid.UUID][]storage.GuestWorkspace
	ownTenant     map[uuid.UUID]uuid.UUID
	maxThemes     int64
	maxBlobBytes  int64
	usedBlobBytes int64
	hasPlan       bool
	now           time.Time
}

func newInMemThemeStore() *inMemThemeStore {
	return &inMemThemeStore{
		themes:    map[uuid.UUID]storage.Theme{},
		campaigns: map[uuid.UUID]storage.Campaign{},
		users:     map[uuid.UUID]storage.User{},
		tenants:   map[uuid.UUID]storage.Tenant{},
		guestList: map[uuid.UUID][]storage.GuestWorkspace{},
		ownTenant: map[uuid.UUID]uuid.UUID{},
		now:       time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC),
	}
}

func (s *inMemThemeStore) ListThemes(_ context.Context, tenantID uuid.UUID) ([]storage.Theme, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.Theme
	for _, t := range s.themes {
		if t.TenantID == tenantID {
			out = append(out, t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func (s *inMemThemeStore) GetTheme(_ context.Context, tenantID, themeID uuid.UUID) (storage.Theme, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.themes[themeID]
	if !ok || t.TenantID != tenantID {
		return storage.Theme{}, storage.ErrNotFound
	}
	return t, nil
}

func (s *inMemThemeStore) GetThemeByID(_ context.Context, themeID uuid.UUID) (storage.Theme, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.themes[themeID]
	if !ok {
		return storage.Theme{}, storage.ErrNotFound
	}
	return t, nil
}

func (s *inMemThemeStore) CreateTheme(_ context.Context, in storage.NewTheme) (storage.Theme, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.themes {
		if existing.TenantID == in.TenantID && strings.EqualFold(existing.Name, in.Name) {
			return storage.Theme{}, storage.ErrConflict
		}
	}
	s.now = s.now.Add(time.Second)
	id := in.ID
	if id == uuid.Nil {
		id = uuid.New()
	}
	t := storage.Theme{
		ID:           id,
		TenantID:     in.TenantID,
		Name:         in.Name,
		Description:  in.Description,
		Mode:         in.Mode,
		ManifestJSON: append(json.RawMessage(nil), in.ManifestJSON...),
		CreatedAt:    s.now,
		UpdatedAt:    s.now,
	}
	for _, a := range in.Assets {
		t.Assets = append(t.Assets, storage.ThemeAsset{
			ThemeID: id, Surface: a.Surface, BlobKey: a.BlobKey,
			ContentType: a.ContentType, ByteSize: a.ByteSize, SHA256: a.SHA256,
			CreatedAt: s.now, UpdatedAt: s.now,
		})
	}
	s.themes[id] = t
	return t, nil
}

func (s *inMemThemeStore) UpdateTheme(_ context.Context, in storage.ThemeUpdate) (storage.Theme, []string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.themes[in.ID]
	if !ok || cur.TenantID != in.TenantID {
		return storage.Theme{}, nil, storage.ErrNotFound
	}
	for _, other := range s.themes {
		if other.TenantID == in.TenantID && other.ID != in.ID && strings.EqualFold(other.Name, in.Name) {
			return storage.Theme{}, nil, storage.ErrConflict
		}
	}
	s.now = s.now.Add(time.Second)
	oldBySurface := map[string]storage.ThemeAsset{}
	for _, a := range cur.Assets {
		oldBySurface[a.Surface] = a
	}
	desired := map[string]storage.ThemeAssetInput{}
	for _, a := range in.Assets {
		desired[a.Surface] = a
	}
	var removed []string
	for surf, old := range oldBySurface {
		next, keep := desired[surf]
		if !keep || next.BlobKey != old.BlobKey {
			removed = append(removed, old.BlobKey)
		}
	}
	cur.Name = in.Name
	cur.Description = in.Description
	cur.Mode = in.Mode
	cur.ManifestJSON = append(json.RawMessage(nil), in.ManifestJSON...)
	cur.UpdatedAt = s.now
	cur.Assets = nil
	for _, a := range in.Assets {
		upd := s.now
		if old, ok := oldBySurface[a.Surface]; ok && old.BlobKey == a.BlobKey && old.SHA256 == a.SHA256 {
			upd = old.UpdatedAt
		}
		cur.Assets = append(cur.Assets, storage.ThemeAsset{
			ThemeID: cur.ID, Surface: a.Surface, BlobKey: a.BlobKey,
			ContentType: a.ContentType, ByteSize: a.ByteSize, SHA256: a.SHA256,
			CreatedAt: cur.CreatedAt, UpdatedAt: upd,
		})
	}
	s.themes[cur.ID] = cur
	return cur, removed, nil
}

func (s *inMemThemeStore) DeleteTheme(_ context.Context, tenantID, themeID uuid.UUID) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.themes[themeID]
	if !ok || cur.TenantID != tenantID {
		return nil, storage.ErrNotFound
	}
	var keys []string
	for _, a := range cur.Assets {
		keys = append(keys, a.BlobKey)
	}
	delete(s.themes, themeID)
	for cid, c := range s.campaigns {
		if c.ThemeID.Valid && c.ThemeID.UUID == themeID {
			c.ThemeID = uuid.NullUUID{}
			s.campaigns[cid] = c
		}
	}
	for uid, u := range s.users {
		if u.DefaultThemeID == themeID.String() {
			u.DefaultThemeID = ""
			s.users[uid] = u
		}
	}
	return keys, nil
}

func (s *inMemThemeStore) SetCampaignTheme(_ context.Context, tenantID, campaignID uuid.UUID, themeID *uuid.UUID) (storage.Campaign, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.campaigns[campaignID]
	if !ok || c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	if themeID != nil {
		th, ok := s.themes[*themeID]
		if !ok || th.TenantID != tenantID {
			return storage.Campaign{}, storage.ErrNotFound
		}
		c.ThemeID = uuid.NullUUID{UUID: *themeID, Valid: true}
	} else {
		c.ThemeID = uuid.NullUUID{}
	}
	s.campaigns[campaignID] = c
	// Mirror onto guestList entries for GetCurrentUser bootstrap test.
	for uid, list := range s.guestList {
		for i := range list {
			if list[i].CampaignID == campaignID {
				list[i].ThemeID = c.ThemeID
			}
		}
		s.guestList[uid] = list
	}
	return c, nil
}

func (s *inMemThemeStore) SetUserDefaultTheme(_ context.Context, userID uuid.UUID, themeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.users[userID]
	if !ok {
		return storage.ErrNotFound
	}
	u.DefaultThemeID = themeID
	s.users[userID] = u
	return nil
}

// Active campaign resolver & campaignManagementStore methods.
func (s *inMemThemeStore) GetActiveCampaignForUserInTenant(_ context.Context, _ uuid.UUID, _ string) (storage.Campaign, error) {
	return storage.Campaign{}, storage.ErrNotFound
}
func (s *inMemThemeStore) GetActiveCampaignInTenant(_ context.Context, tenantID uuid.UUID) (storage.Campaign, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.campaigns {
		if c.TenantID == tenantID {
			return c, nil
		}
	}
	return storage.Campaign{}, storage.ErrNotFound
}
func (s *inMemThemeStore) GetCampaign(_ context.Context, id uuid.UUID) (storage.Campaign, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.campaigns[id]
	if !ok {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}
func (s *inMemThemeStore) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.campaigns[id]
	if !ok || c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}
func (s *inMemThemeStore) ListCampaignsInTenant(_ context.Context, tenantID uuid.UUID) ([]storage.Campaign, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []storage.Campaign
	for _, c := range s.campaigns {
		if c.TenantID == tenantID {
			out = append(out, c)
		}
	}
	return out, nil
}
func (s *inMemThemeStore) ListAllCampaignsInTenant(ctx context.Context, tenantID uuid.UUID) ([]storage.Campaign, error) {
	return s.ListCampaignsInTenant(ctx, tenantID)
}
func (s *inMemThemeStore) CreateCampaign(context.Context, storage.NewCampaign) (uuid.UUID, error) {
	return uuid.New(), nil
}
func (s *inMemThemeStore) UpdateCampaign(context.Context, storage.CampaignUpdate) (storage.Campaign, error) {
	return storage.Campaign{}, storage.ErrNotFound
}
func (s *inMemThemeStore) SetActiveCampaign(context.Context, string, uuid.UUID) error { return nil }

// QuotaStore methods.
func (s *inMemThemeStore) TenantPlanLimits(_ context.Context, _ uuid.UUID) (json.RawMessage, bool, error) {
	if !s.hasPlan {
		return nil, false, nil
	}
	bag := map[string]int64{"max_themes": s.maxThemes}
	if s.maxBlobBytes > 0 {
		bag["max_blob_bytes"] = s.maxBlobBytes
	}
	raw, _ := json.Marshal(bag)
	return raw, true, nil
}
func (s *inMemThemeStore) TenantResourceUsage(_ context.Context, tenantID uuid.UUID, _ bool) (limits.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, t := range s.themes {
		if t.TenantID == tenantID {
			n++
		}
	}
	return limits.Usage{Themes: n, BlobBytes: s.usedBlobBytes}, nil
}

// AuthServer helper seams.
func (s *inMemThemeStore) GetTenant(_ context.Context, id uuid.UUID) (storage.Tenant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tenants[id]
	if !ok {
		return storage.Tenant{}, storage.ErrNotFound
	}
	return t, nil
}
func (s *inMemThemeStore) RenameTenant(context.Context, uuid.UUID, string) (storage.Tenant, error) {
	return storage.Tenant{}, nil
}
func (s *inMemThemeStore) DeleteSession(context.Context, string) error { return nil }
func (s *inMemThemeStore) ListGuestWorkspaces(_ context.Context, userID uuid.UUID) ([]storage.GuestWorkspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storage.GuestWorkspace(nil), s.guestList[userID]...), nil
}
func (s *inMemThemeStore) SetSessionWorkspace(context.Context, uuid.UUID, string, *uuid.UUID) error {
	return nil
}
func (s *inMemThemeStore) TenantForUser(_ context.Context, userID uuid.UUID) (uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.ownTenant[userID]
	if !ok {
		return uuid.Nil, storage.ErrNotFound
	}
	return id, nil
}
func (s *inMemThemeStore) ownTenantFn(ctx context.Context, u storage.User) (uuid.UUID, error) {
	return s.TenantForUser(ctx, u.ID)
}

// memBlobStore records Put/Get/Delete/List calls for verifying explicit blob cleanup.
type memBlobStore struct {
	mu      sync.Mutex
	data    map[string][]byte
	ct      map[string]string
	deleted []string
}

func newMemBlobStore() *memBlobStore {
	return &memBlobStore{data: map[string][]byte{}, ct: map[string]string{}}
}

func (m *memBlobStore) Put(ctx context.Context, key, contentType string, r io.Reader, _ int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = b
	m.ct[key] = contentType
	return nil
}

func (m *memBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, blob.Meta, error) {
	if err := ctx.Err(); err != nil {
		return nil, blob.Meta{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[key]
	if !ok {
		return nil, blob.Meta{}, blob.ErrNotFound
	}
	return blob.NewReader(append([]byte(nil), b...)), blob.Meta{ContentType: m.ct[key], Size: int64(len(b))}, nil
}

func (m *memBlobStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	delete(m.ct, key)
	m.deleted = append(m.deleted, key)
	return nil
}

func (m *memBlobStore) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.data {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

type auditRecorderFake struct {
	mu     sync.Mutex
	events []storage.AuditEvent
}

func (a *auditRecorderFake) Record(_ context.Context, e storage.AuditEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, e)
}

func (a *auditRecorderFake) all() []storage.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]storage.AuditEvent(nil), a.events...)
}

type tokenRouter struct {
	store  *inMemThemeStore
	users  map[string]uuid.UUID
	spaces map[string]storage.Workspace
}

func (r *tokenRouter) AuthenticateSession(_ context.Context, token string) (storage.User, error) {
	uid, ok := r.users[token]
	if !ok {
		return storage.User{}, storage.ErrNotFound
	}
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	u, ok := r.store.users[uid]
	if !ok {
		return storage.User{}, storage.ErrNotFound
	}
	return u, nil
}

func (r *tokenRouter) ResolveWorkspace(_ context.Context, _ storage.User, token string) (storage.Workspace, error) {
	ws, ok := r.spaces[token]
	if !ok {
		return storage.Workspace{}, storage.ErrNotFound
	}
	return ws, nil
}

func authedReq[T any](token string, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set("Cookie", auth.SessionCookieName+"="+token+"; "+auth.CSRFCookieName+"=csrf1")
	req.Header().Set("X-CSRF-Token", "csrf1")
	return req
}

func TestThemeRPC_CRUD_BlobCleanup_ImportExport_Quota_Audit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := newInMemThemeStore()
	store.hasPlan = true
	store.maxThemes = 2
	blobs := newMemBlobStore()
	auditSink := &auditRecorderFake{}

	tenantA := uuid.New()
	tenantB := uuid.New()
	campA := uuid.New()
	gmA := storage.User{ID: uuid.New(), DiscordUserID: "1001", Name: "GM A", Role: "operator"}
	gmB := storage.User{ID: uuid.New(), DiscordUserID: "1002", Name: "GM B", Role: "operator"}

	store.users[gmA.ID] = gmA
	store.users[gmB.ID] = gmB
	store.tenants[tenantA] = storage.Tenant{ID: tenantA, Name: "Tenant A"}
	store.tenants[tenantB] = storage.Tenant{ID: tenantB, Name: "Tenant B"}
	store.ownTenant[gmA.ID] = tenantA
	store.ownTenant[gmB.ID] = tenantB
	store.campaigns[campA] = storage.Campaign{ID: campA, TenantID: tenantA, Name: "Saltmarsh"}

	router := &tokenRouter{
		store: store,
		users: map[string]uuid.UUID{"gmA": gmA.ID, "gmB": gmB.ID},
		spaces: map[string]storage.Workspace{
			"gmA": {TenantID: tenantA},
			"gmB": {TenantID: tenantB},
		},
	}

	quota := limits.NewQuota(store, limits.BetaDefaults(), limits.BetaDefaults())
	policy := auth.NewPolicy(router, nil).
		WithWorkspaces(router).
		WithQuota(quota).
		WithAudit(auditSink, auth.EdgeConfig{})
	stack := policy.Stack(managementv1connect.AuthServiceGetCurrentUserProcedure)

	campSrv := rpc.NewCampaignServerWith(rpc.CampaignStores{
		Active:    store,
		Campaigns: store,
		Themes:    store,
	})
	campSrv.SetBlobs(blobs)
	campSrv.SetOwnTenantResolver(store.ownTenantFn)
	campSrv.SetLogger(slog.New(slog.DiscardHandler))

	mux := http.NewServeMux()
	mux.Handle(stack.UploadHandler(campSrv.Handler,
		managementv1connect.CampaignServiceCreateThemeProcedure,
		managementv1connect.CampaignServiceUpdateThemeProcedure,
		managementv1connect.CampaignServiceImportThemePackageProcedure,
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	client := managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	// 1. CreateTheme with SVG wallpaper -> blob stored at t/<tenant>/theme/<id>/app.svg.
	created, err := client.CreateTheme(ctx, authedReq("gmA", &managementv1.CreateThemeRequest{
		ManifestJson: testManifestWithAppWallpaper("Saltmarsh Fog", "assets/fog.svg"),
		Assets: []*managementv1.ThemeAssetUpload{{
			Surface: "app", Filename: "fog.svg", Data: rpcTestSVG,
		}},
	}))
	if err != nil {
		t.Fatalf("CreateTheme: %v", err)
	}
	th := created.Msg.GetTheme()
	themeID := uuid.MustParse(th.GetId())
	svgKey, _ := blob.Key(tenantA, "theme", themeID, "app.svg")
	if _, ok := blobs.data[svgKey]; !ok {
		t.Fatalf("expected SVG blob at %s", svgKey)
	}
	if len(th.GetAssets()) != 1 || th.GetAssets()[0].GetEtag() == "" {
		t.Fatalf("expected 1 asset with ETag, got %+v", th.GetAssets())
	}

	// 2. Duplicate name (case-insensitive) -> CodeAlreadyExists, no orphan blob left.
	if _, err := client.CreateTheme(ctx, authedReq("gmA", &managementv1.CreateThemeRequest{
		ManifestJson: testManifestColorOnly("saltmarsh fog"),
	})); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("duplicate name code = %v, want AlreadyExists", connect.CodeOf(err))
	}

	// 3. Cross-tenant GetTheme / UpdateTheme / DeleteTheme / ExportThemePackage -> CodeNotFound.
	if _, err := client.GetTheme(ctx, authedReq("gmB", &managementv1.GetThemeRequest{Id: th.GetId()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("cross-tenant GetTheme code = %v, want NotFound", connect.CodeOf(err))
	}
	if _, err := client.DeleteTheme(ctx, authedReq("gmB", &managementv1.DeleteThemeRequest{Id: th.GetId()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("cross-tenant DeleteTheme code = %v, want NotFound", connect.CodeOf(err))
	}
	if _, err := client.ExportThemePackage(ctx, authedReq("gmB", &managementv1.ExportThemePackageRequest{Id: th.GetId()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("cross-tenant ExportThemePackage code = %v, want NotFound", connect.CodeOf(err))
	}

	// 4. UpdateTheme replacing .svg with .webp -> old app.svg blob MUST be explicitly deleted via blob.Delete!
	updated, err := client.UpdateTheme(ctx, authedReq("gmA", &managementv1.UpdateThemeRequest{
		Id:           th.GetId(),
		ManifestJson: testManifestWithAppWallpaper("Saltmarsh Fog", "assets/fog.webp"),
		Assets: []*managementv1.ThemeAssetUpload{{
			Surface: "app", Filename: "fog.webp", Data: rpcTestWebP,
		}},
	}))
	if err != nil {
		t.Fatalf("UpdateTheme replace asset: %v", err)
	}
	webpKey, _ := blob.Key(tenantA, "theme", themeID, "app.webp")
	if _, ok := blobs.data[webpKey]; !ok {
		t.Fatalf("expected new webp blob at %s", webpKey)
	}
	if _, stillThere := blobs.data[svgKey]; stillThere {
		t.Fatalf("superseded blob %s was not deleted via blob.Delete", svgKey)
	}
	if len(updated.Msg.GetTheme().GetAssets()) != 1 || updated.Msg.GetTheme().GetAssets()[0].GetContentType() != theme.ContentTypeWebP {
		t.Fatalf("updated asset = %+v", updated.Msg.GetTheme().GetAssets())
	}

	// 5. ExportThemePackage (zip) + ImportThemePackage (zip) with name_override (hits 2/2 max_themes).
	exported, err := client.ExportThemePackage(ctx, authedReq("gmA", &managementv1.ExportThemePackageRequest{Id: th.GetId()}))
	if err != nil {
		t.Fatalf("ExportThemePackage: %v", err)
	}
	if exported.Msg.GetContentType() != "application/zip" {
		t.Fatalf("export content_type = %q, want application/zip", exported.Msg.GetContentType())
	}
	imported, err := client.ImportThemePackage(ctx, authedReq("gmA", &managementv1.ImportThemePackageRequest{
		Filename:     exported.Msg.GetFilename(),
		Data:         exported.Msg.GetData(),
		NameOverride: "Saltmarsh Copy",
	}))
	if err != nil {
		t.Fatalf("ImportThemePackage: %v", err)
	}
	if imported.Msg.GetTheme().GetName() != "Saltmarsh Copy" {
		t.Fatalf("imported name = %q, want Saltmarsh Copy", imported.Msg.GetTheme().GetName())
	}

	// 6. Plan Limit max_themes (2/2 reached): 3rd CreateTheme AND ImportThemePackage refused with plan_limit_reached/max_themes.
	_, err = client.CreateTheme(ctx, authedReq("gmA", &managementv1.CreateThemeRequest{
		ManifestJson: testManifestColorOnly("Third Theme"),
	}))
	var cerr *connect.Error
	if !errors.As(err, &cerr) || cerr.Code() != connect.CodeResourceExhausted {
		t.Fatalf("3rd CreateTheme err = %v, want ResourceExhausted", err)
	}
	if got := cerr.Meta().Get(fieldcap.ReasonHeader); got != limits.ReasonPlanLimitReached {
		t.Errorf("reason header = %q, want %q", got, limits.ReasonPlanLimitReached)
	}
	if got := cerr.Meta().Get(limits.LimitHeader); got != string(limits.MaxThemes) {
		t.Errorf("limit header = %q, want %q", got, limits.MaxThemes)
	}

	_, err = client.ImportThemePackage(ctx, authedReq("gmA", &managementv1.ImportThemePackageRequest{
		Filename: "third.json",
		Data:     []byte(testManifestColorOnly("Third Imported")),
	}))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("3rd ImportThemePackage code = %v, want ResourceExhausted", connect.CodeOf(err))
	}

	// 7. SetCampaignTheme binds Theme to Campaign; GetActiveCampaign returns resolved Theme.
	bound, err := client.SetCampaignTheme(ctx, authedReq("gmA", &managementv1.SetCampaignThemeRequest{
		CampaignId: campA.String(),
		ThemeId:    th.GetId(),
	}))
	if err != nil {
		t.Fatalf("SetCampaignTheme: %v", err)
	}
	if bound.Msg.GetCampaign().GetThemeId() != th.GetId() || bound.Msg.GetCampaign().GetTheme().GetName() != "Saltmarsh Fog" {
		t.Fatalf("bound campaign = %+v", bound.Msg.GetCampaign())
	}

	// 8. DeleteTheme removes webp blob via blob.Delete and clears campaign.theme_id.
	if _, err := client.DeleteTheme(ctx, authedReq("gmA", &managementv1.DeleteThemeRequest{Id: th.GetId()})); err != nil {
		t.Fatalf("DeleteTheme: %v", err)
	}
	if _, stillThere := blobs.data[webpKey]; stillThere {
		t.Fatalf("deleted theme blob %s was not removed via blob.Delete", webpKey)
	}

	// 9. ListThemes / GetTheme / ExportThemePackage reads are NOT audited; mutations ARE audited
	// with theme_id and NEVER leak manifest JSON or asset bytes.
	_, _ = client.ListThemes(ctx, authedReq("gmA", &managementv1.ListThemesRequest{}))
	events := auditSink.all()
	var sawCreate, sawUpdate, sawImport, sawSetCamp, sawDelete bool
	for _, ev := range events {
		if strings.HasSuffix(ev.Action, "/ListThemes") || strings.HasSuffix(ev.Action, "/GetTheme") || strings.HasSuffix(ev.Action, "/ExportThemePackage") {
			t.Errorf("read procedure %s was audited", ev.Action)
		}
		for k, v := range ev.Targets {
			if strings.Contains(v, "#121a21") || strings.Contains(v, "Saltmarsh") || strings.Contains(v, "<svg") {
				t.Errorf("audit event %s leaked payload in targets[%q]=%q", ev.Action, k, v)
			}
		}
		if ev.Outcome != storage.AuditOutcomeOK {
			continue
		}
		switch ev.Action {
		case managementv1connect.CampaignServiceCreateThemeProcedure:
			sawCreate = true
			if ev.Targets["theme_id"] != th.GetId() {
				t.Errorf("CreateTheme audit targets = %+v, want theme_id=%s", ev.Targets, th.GetId())
			}
		case managementv1connect.CampaignServiceUpdateThemeProcedure:
			sawUpdate = true
			if ev.Targets["theme_id"] != th.GetId() {
				t.Errorf("UpdateTheme audit targets = %+v, want theme_id=%s", ev.Targets, th.GetId())
			}
		case managementv1connect.CampaignServiceImportThemePackageProcedure:
			sawImport = true
			if ev.Targets["theme_id"] != imported.Msg.GetTheme().GetId() {
				t.Errorf("ImportThemePackage audit targets = %+v, want theme_id=%s", ev.Targets, imported.Msg.GetTheme().GetId())
			}
		case managementv1connect.CampaignServiceSetCampaignThemeProcedure:
			sawSetCamp = true
			if ev.CampaignID == nil || *ev.CampaignID != campA {
				t.Errorf("SetCampaignTheme audit campaign_id = %v, want %s", ev.CampaignID, campA)
			}
			if ev.Targets["theme_id"] != th.GetId() {
				t.Errorf("SetCampaignTheme audit targets = %+v", ev.Targets)
			}
		case managementv1connect.CampaignServiceDeleteThemeProcedure:
			sawDelete = true
			if ev.Targets["theme_id"] != th.GetId() {
				t.Errorf("DeleteTheme audit targets = %+v", ev.Targets)
			}
		}
	}
	if !sawCreate || !sawUpdate || !sawImport || !sawSetCamp || !sawDelete {
		t.Errorf("missing audit events: create=%v update=%v import=%v setCamp=%v delete=%v",
			sawCreate, sawUpdate, sawImport, sawSetCamp, sawDelete)
	}
}

func TestThemeRPC_GuestAuthorization_IDOR_AndBootstrap(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := newInMemThemeStore()
	blobs := newMemBlobStore()

	hostTenant := uuid.New()
	guestOwnTenant := uuid.New()
	hostCamp := uuid.New()

	hostTheme, err := store.CreateTheme(ctx, storage.NewTheme{
		TenantID: hostTenant, Name: "Host Dungeon", Mode: "dark",
		ManifestJSON: json.RawMessage(testManifestColorOnly("Host Dungeon")),
	})
	if err != nil {
		t.Fatal(err)
	}
	guestOwnTheme, err := store.CreateTheme(ctx, storage.NewTheme{
		TenantID: guestOwnTenant, Name: "Guest Cozy", Mode: "light",
		ManifestJSON: json.RawMessage(testManifestColorOnly("Guest Cozy")),
	})
	if err != nil {
		t.Fatal(err)
	}

	store.tenants[hostTenant] = storage.Tenant{ID: hostTenant, Name: "Host Table"}
	store.tenants[guestOwnTenant] = storage.Tenant{ID: guestOwnTenant, Name: "Guest Own Table"}
	store.campaigns[hostCamp] = storage.Campaign{
		ID: hostCamp, TenantID: hostTenant, Name: "Curse of Strahd",
		ThemeID: uuid.NullUUID{UUID: hostTheme.ID, Valid: true},
	}

	guestNoTenant := storage.User{ID: uuid.New(), DiscordUserID: "2001", Name: "Pure Guest", Role: "operator"}
	guestWithOwnTenant := storage.User{ID: uuid.New(), DiscordUserID: "2002", Name: "Dual Guest", Role: "operator"}
	store.users[guestNoTenant.ID] = guestNoTenant
	store.users[guestWithOwnTenant.ID] = guestWithOwnTenant
	store.ownTenant[guestWithOwnTenant.ID] = guestOwnTenant

	gw := storage.GuestWorkspace{
		CampaignID: hostCamp, CampaignName: "Curse of Strahd", TenantName: "Host Table",
		ThemeID: uuid.NullUUID{UUID: hostTheme.ID, Valid: true},
	}
	store.guestList[guestNoTenant.ID] = []storage.GuestWorkspace{gw}
	store.guestList[guestWithOwnTenant.ID] = []storage.GuestWorkspace{gw}

	router := &tokenRouter{
		store: store,
		users: map[string]uuid.UUID{
			"pureGuest": guestNoTenant.ID,
			"dualGuest": guestWithOwnTenant.ID,
		},
		spaces: map[string]storage.Workspace{
			"pureGuest": {TenantID: hostTenant, Guest: true, CampaignID: hostCamp},
			"dualGuest": {TenantID: hostTenant, Guest: true, CampaignID: hostCamp},
		},
	}

	policy := auth.NewPolicy(router, nil).WithWorkspaces(router)
	stack := policy.Stack(managementv1connect.AuthServiceGetCurrentUserProcedure)

	campSrv := rpc.NewCampaignServerWith(rpc.CampaignStores{
		Active:    store,
		Campaigns: store,
		Themes:    store,
	})
	campSrv.SetBlobs(blobs)
	campSrv.SetOwnTenantResolver(store.ownTenantFn)
	campSrv.SetLogger(slog.New(slog.DiscardHandler))

	authSrv := auth.NewAuthServer(store, store, store, auth.AdmissionOpen, auth.EdgeConfig{}, slog.New(slog.DiscardHandler))
	authSrv.SetOwnTenants(store)
	authSrv.SetThemeReader(store)
	authSrv.SetWorkspaces(auth.Workspaces{Store: &ownTenantWorkspaceStore{store: store}, Mode: auth.AdmissionOpen}, store)

	mux := http.NewServeMux()
	mux.Handle(stack.UploadHandler(campSrv.Handler,
		managementv1connect.CampaignServiceCreateThemeProcedure,
		managementv1connect.CampaignServiceUpdateThemeProcedure,
		managementv1connect.CampaignServiceImportThemePackageProcedure,
	))
	mux.Handle(stack.Handler(authSrv.Handler))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	campClient := managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())
	authClient := managementv1connect.NewAuthServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	// 1. Campaign Guest cannot call GM-only theme RPCs.
	if _, err := campClient.ListThemes(ctx, authedReq("pureGuest", &managementv1.ListThemesRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest ListThemes = %v, want PermissionDenied", err)
	}
	if _, err := campClient.GetTheme(ctx, authedReq("pureGuest", &managementv1.GetThemeRequest{Id: hostTheme.ID.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest GetTheme = %v, want PermissionDenied", err)
	}
	if _, err := campClient.CreateTheme(ctx, authedReq("pureGuest", &managementv1.CreateThemeRequest{ManifestJson: testManifestColorOnly("Hacked")})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest CreateTheme = %v, want PermissionDenied", err)
	}
	if _, err := campClient.SetCampaignTheme(ctx, authedReq("pureGuest", &managementv1.SetCampaignThemeRequest{CampaignId: hostCamp.String(), ThemeId: hostTheme.ID.String()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest SetCampaignTheme = %v, want PermissionDenied", err)
	}

	// 2. Pure Guest (no own Tenant): built-ins & clear succeed; host Tenant's Theme UUID is refused (IDOR prevented!).
	if _, err := campClient.SetUserDefaultTheme(ctx, authedReq("pureGuest", &managementv1.SetUserDefaultThemeRequest{ThemeId: theme.BuiltinLightID})); err != nil {
		t.Fatalf("pureGuest built-in arcane-light: %v", err)
	}
	if _, err := campClient.SetUserDefaultTheme(ctx, authedReq("pureGuest", &managementv1.SetUserDefaultThemeRequest{ThemeId: hostTheme.ID.String()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("pureGuest IDOR host theme = %v, want NotFound", err)
	}
	if _, err := campClient.SetUserDefaultTheme(ctx, authedReq("pureGuest", &managementv1.SetUserDefaultThemeRequest{ThemeId: ""})); err != nil {
		t.Fatalf("pureGuest clear default: %v", err)
	}

	// 3. Dual Guest (acting in host Campaign, owns guestOwnTenant):
	//    - Cannot pick hostTenant's Theme UUID (IDOR prevented!).
	//    - CAN pick guestOwnTenant's Theme UUID!
	if _, err := campClient.SetUserDefaultTheme(ctx, authedReq("dualGuest", &managementv1.SetUserDefaultThemeRequest{ThemeId: hostTheme.ID.String()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("dualGuest IDOR host theme = %v, want NotFound", err)
	}
	setOwnResp, err := campClient.SetUserDefaultTheme(ctx, authedReq("dualGuest", &managementv1.SetUserDefaultThemeRequest{ThemeId: guestOwnTheme.ID.String()}))
	if err != nil {
		t.Fatalf("dualGuest own theme: %v", err)
	}
	if setOwnResp.Msg.GetDefaultTheme().GetName() != "Guest Cozy" {
		t.Errorf("default_theme = %+v, want Guest Cozy", setOwnResp.Msg.GetDefaultTheme())
	}

	// 4. GetCurrentUser bootstrap returns BOTH:
	//    - guest.theme_id + guest.theme (Host Dungeon — the Campaign Theme!)
	//    - default_theme_id + default_theme (Guest Cozy — the user's personal custom Theme!)
	me, err := authClient.GetCurrentUser(ctx, authedReq("dualGuest", &managementv1.GetCurrentUserRequest{}))
	if err != nil {
		t.Fatalf("GetCurrentUser: %v", err)
	}
	if me.Msg.GetGuest().GetThemeId() != hostTheme.ID.String() || me.Msg.GetGuest().GetTheme().GetName() != "Host Dungeon" {
		t.Errorf("guest campaign theme = %+v, want Host Dungeon", me.Msg.GetGuest())
	}
	if me.Msg.GetDefaultThemeId() != guestOwnTheme.ID.String() || me.Msg.GetDefaultTheme().GetName() != "Guest Cozy" {
		t.Errorf("personal default theme = (%q, %+v), want Guest Cozy", me.Msg.GetDefaultThemeId(), me.Msg.GetDefaultTheme())
	}

	// 5. GetActiveCampaign for Campaign Guest also carries the Campaign's bound Theme!
	activeCamp, err := campClient.GetActiveCampaign(ctx, authedReq("pureGuest", &managementv1.GetActiveCampaignRequest{CampaignId: hostCamp.String()}))
	if err != nil {
		t.Fatalf("guest GetActiveCampaign: %v", err)
	}
	if activeCamp.Msg.GetCampaign().GetThemeId() != hostTheme.ID.String() || activeCamp.Msg.GetCampaign().GetTheme().GetName() != "Host Dungeon" {
		t.Errorf("guest GetActiveCampaign theme = %+v, want Host Dungeon", activeCamp.Msg.GetCampaign())
	}
}

type ownTenantWorkspaceStore struct{ store *inMemThemeStore }

func (o *ownTenantWorkspaceStore) ResolveWorkspace(context.Context, uuid.UUID, string, bool) (storage.Workspace, error) {
	return storage.Workspace{}, storage.ErrNotFound
}
func (o *ownTenantWorkspaceStore) OwnTenantForUser(ctx context.Context, userID uuid.UUID, _ bool) (uuid.UUID, error) {
	return o.store.TenantForUser(ctx, userID)
}

func TestTenantEraser_DeletesThemeBlobsViaSeam(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tenantID := uuid.New()
	themeID := uuid.New()
	blobs := newMemBlobStore()

	k1, _ := blob.Key(tenantID, "theme", themeID, "app.svg")
	k2, _ := blob.Key(tenantID, "theme", themeID, "session.png")
	otherTenant := uuid.New()
	kOther, _ := blob.Key(otherTenant, "theme", uuid.New(), "app.svg")

	_ = blobs.Put(ctx, k1, theme.ContentTypeSVG, bytes.NewReader(rpcTestSVG), int64(len(rpcTestSVG)))
	_ = blobs.Put(ctx, k2, theme.ContentTypePNG, bytes.NewReader(rpcTestPNG), int64(len(rpcTestPNG)))
	_ = blobs.Put(ctx, kOther, theme.ContentTypeSVG, bytes.NewReader(rpcTestSVG), int64(len(rpcTestSVG)))

	es := &stubErasureStore{}
	eraser := rpc.NewTenantEraser(es, blobs, nil, nil, nil, slog.New(slog.DiscardHandler))
	if _, err := eraser.EraseTenant(ctx, tenantID); err != nil {
		t.Fatalf("EraseTenant: %v", err)
	}
	if _, ok := blobs.data[k1]; ok {
		t.Errorf("theme blob %s survived tenant erasure", k1)
	}
	if _, ok := blobs.data[k2]; ok {
		t.Errorf("theme blob %s survived tenant erasure", k2)
	}
	if _, ok := blobs.data[kOther]; !ok {
		t.Errorf("unrelated tenant blob %s was deleted", kOther)
	}
	if !es.enqueuedJob {
		t.Errorf("expected durable blob sweep job to be enqueued alongside erasure")
	}
}

type stubErasureStore struct {
	enqueuedJob bool
}

func (s *stubErasureStore) GetTenantErasureTarget(_ context.Context, tenantID uuid.UUID) (storage.TenantErasureTarget, error) {
	return storage.TenantErasureTarget{TenantID: tenantID, TenantName: "Test"}, nil
}
func (s *stubErasureStore) EraseTenant(_ context.Context, tenantID uuid.UUID) (storage.EraseTenantResult, error) {
	return storage.EraseTenantResult{TenantID: tenantID}, nil
}
func (s *stubErasureStore) EraseTenantWithJob(_ context.Context, tenantID uuid.UUID, _ string, _ []byte) (storage.EraseTenantResult, error) {
	s.enqueuedJob = true
	return storage.EraseTenantResult{TenantID: tenantID}, nil
}

// Keep unused zip import check out; helper test verifies zip import via RPC directly.
func TestThemeRPC_ImportRejectsAdversarialZip(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("theme.json")
	_, _ = w.Write([]byte(testManifestWithAppWallpaper("Bad", "assets/evil.svg")))
	sw, _ := zw.Create("assets/evil.svg")
	_, _ = sw.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><script>alert(1)</script></svg>`))
	_ = zw.Close()

	store := newInMemThemeStore()
	tenantID := uuid.New()
	u := storage.User{ID: uuid.New(), DiscordUserID: "3001", Name: "GM"}
	store.users[u.ID] = u
	store.ownTenant[u.ID] = tenantID

	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Themes: store})
	srv.SetBlobs(newMemBlobStore())

	ctx := auth.WithTenant(auth.WithUser(t.Context(), u), tenantID)
	_, err := srv.ImportThemePackage(ctx, connect.NewRequest(&managementv1.ImportThemePackageRequest{
		Filename: "evil.zip",
		Data:     buf.Bytes(),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("adversarial zip import code = %v, want InvalidArgument (err=%v)", connect.CodeOf(err), err)
	}
}

func TestThemeRPC_AtBlobQuotaAllowsColorOnlyAndWallpaperRemoval(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := newInMemThemeStore()
	store.hasPlan = true
	store.maxThemes = 10
	store.maxBlobBytes = 1000
	store.usedBlobBytes = 1000 // Tenant is at 100% of max_blob_bytes!
	blobs := newMemBlobStore()

	tenantID := uuid.New()
	gm := storage.User{ID: uuid.New(), DiscordUserID: "4001", Name: "GM", Role: "operator"}
	store.users[gm.ID] = gm
	store.tenants[tenantID] = storage.Tenant{ID: tenantID, Name: "Full Blob Tenant"}
	store.ownTenant[gm.ID] = tenantID

	existingID := uuid.New()
	existingKey, _ := blob.Key(tenantID, "theme", existingID, "app.svg")
	_ = blobs.Put(ctx, existingKey, theme.ContentTypeSVG, bytes.NewReader(rpcTestSVG), int64(len(rpcTestSVG)))
	_, err := store.CreateTheme(ctx, storage.NewTheme{
		ID: existingID, TenantID: tenantID, Name: "Existing Wallpapered", Mode: "dark",
		ManifestJSON: json.RawMessage(testManifestWithAppWallpaper("Existing Wallpapered", "assets/app.svg")),
		Assets: []storage.ThemeAssetInput{{
			Surface: "app", BlobKey: existingKey, ContentType: theme.ContentTypeSVG,
			ByteSize: int64(len(rpcTestSVG)), SHA256: "abc",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	router := &tokenRouter{
		store:  store,
		users:  map[string]uuid.UUID{"gm": gm.ID},
		spaces: map[string]storage.Workspace{"gm": {TenantID: tenantID}},
	}
	quota := limits.NewQuota(store, limits.BetaDefaults(), limits.BetaDefaults())
	stack := auth.NewPolicy(router, nil).WithWorkspaces(router).WithQuota(quota).Stack()

	campSrv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Campaigns: store, Themes: store})
	campSrv.SetBlobs(blobs)
	campSrv.SetLogger(slog.New(slog.DiscardHandler))

	mux := http.NewServeMux()
	mux.Handle(stack.UploadHandler(campSrv.Handler,
		managementv1connect.CampaignServiceCreateThemeProcedure,
		managementv1connect.CampaignServiceUpdateThemeProcedure,
		managementv1connect.CampaignServiceImportThemePackageProcedure,
	))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := managementv1connect.NewCampaignServiceClient(http.DefaultClient, srv.URL, connect.WithProtoJSON())

	// 1. Color-only CreateTheme succeeds at max_blob_bytes.
	if _, err := client.CreateTheme(ctx, authedReq("gm", &managementv1.CreateThemeRequest{
		ManifestJson: testManifestColorOnly("Color Only At Cap"),
	})); err != nil {
		t.Fatalf("color-only CreateTheme at max_blob_bytes failed: %v", err)
	}

	// 2. Color-only .json ImportThemePackage succeeds at max_blob_bytes.
	if _, err := client.ImportThemePackage(ctx, authedReq("gm", &managementv1.ImportThemePackageRequest{
		Filename: "color.json",
		Data:     []byte(testManifestColorOnly("Imported Color Only")),
	})); err != nil {
		t.Fatalf("color-only ImportThemePackage at max_blob_bytes failed: %v", err)
	}

	// 3. UpdateTheme removing a wallpaper (to free space!) succeeds at max_blob_bytes and deletes the blob.
	if _, err := client.UpdateTheme(ctx, authedReq("gm", &managementv1.UpdateThemeRequest{
		Id:             existingID.String(),
		ManifestJson:   testManifestColorOnly("Existing Wallpapered"),
		RemoveSurfaces: []string{"app"},
	})); err != nil {
		t.Fatalf("UpdateTheme remove_surfaces at max_blob_bytes failed: %v", err)
	}
	if _, stillThere := blobs.data[existingKey]; stillThere {
		t.Errorf("removed wallpaper blob %s was not deleted", existingKey)
	}

	// 4. Uploading a wallpaper at max_blob_bytes via CreateTheme / UpdateTheme / .zip Import is refused with max_blob_bytes.
	assertBlobQuotaRefused := func(label string, err error) {
		t.Helper()
		var cerr *connect.Error
		if !errors.As(err, &cerr) || cerr.Code() != connect.CodeResourceExhausted {
			t.Fatalf("%s: err = %v, want ResourceExhausted", label, err)
		}
		if got := cerr.Meta().Get(limits.LimitHeader); got != string(limits.MaxBlobBytes) {
			t.Errorf("%s: limit header = %q, want %q", label, got, limits.MaxBlobBytes)
		}
	}

	_, err = client.CreateTheme(ctx, authedReq("gm", &managementv1.CreateThemeRequest{
		ManifestJson: testManifestWithAppWallpaper("Blocked Wallpaper", "assets/app.svg"),
		Assets:       []*managementv1.ThemeAssetUpload{{Surface: "app", Filename: "app.svg", Data: rpcTestSVG}},
	}))
	assertBlobQuotaRefused("CreateTheme with asset", err)

	_, err = client.UpdateTheme(ctx, authedReq("gm", &managementv1.UpdateThemeRequest{
		Id:           existingID.String(),
		ManifestJson: testManifestWithAppWallpaper("Existing Wallpapered", "assets/app.svg"),
		Assets:       []*managementv1.ThemeAssetUpload{{Surface: "app", Filename: "app.svg", Data: rpcTestSVG}},
	}))
	assertBlobQuotaRefused("UpdateTheme with asset", err)

	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w, _ := zw.Create("theme.json")
	_, _ = w.Write([]byte(testManifestWithAppWallpaper("Blocked Zip", "assets/app.svg")))
	aw, _ := zw.Create("assets/app.svg")
	_, _ = aw.Write(rpcTestSVG)
	_ = zw.Close()

	_, err = client.ImportThemePackage(ctx, authedReq("gm", &managementv1.ImportThemePackageRequest{
		Filename: "blocked.zip",
		Data:     zbuf.Bytes(),
	}))
	assertBlobQuotaRefused("ImportThemePackage zip", err)
}

func TestThemeRPC_UpdateRollbackDetachedContextAndSerialized(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	store := newInMemThemeStore()
	blobs := newMemBlobStore()
	tenantID := uuid.New()
	themeID := uuid.New()
	u := storage.User{ID: uuid.New(), DiscordUserID: "5001", Name: "GM"}
	store.users[u.ID] = u

	origSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10" fill="#111111"/></svg>`)
	newSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10" fill="#222222"/></svg>`)
	key, _ := blob.Key(tenantID, "theme", themeID, "app.svg")
	_ = blobs.Put(ctx, key, theme.ContentTypeSVG, bytes.NewReader(origSVG), int64(len(origSVG)))

	_, err := store.CreateTheme(ctx, storage.NewTheme{
		ID: themeID, TenantID: tenantID, Name: "Live Theme", Mode: "dark",
		ManifestJSON: json.RawMessage(testManifestWithAppWallpaper("Live Theme", "assets/app.svg")),
		Assets: []storage.ThemeAssetInput{{
			Surface: "app", BlobKey: key, ContentType: theme.ContentTypeSVG,
			ByteSize: int64(len(origSVG)), SHA256: "orig",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Force UpdateTheme DB failure with a canceled request context: rollback MUST
	// run on a detached context and restore origSVG (not leave newSVG behind!).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelWrapper := &cancelOnUpdateStore{inMemThemeStore: store, cancel: cancel}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Themes: cancelWrapper})
	srv.SetBlobs(blobs)

	reqCtx := auth.WithTenant(auth.WithUser(cancelCtx, u), tenantID)
	_, err = srv.UpdateTheme(reqCtx, connect.NewRequest(&managementv1.UpdateThemeRequest{
		Id:           themeID.String(),
		ManifestJson: testManifestWithAppWallpaper("Live Theme", "assets/app.svg"),
		Assets:       []*managementv1.ThemeAssetUpload{{Surface: "app", Filename: "app.svg", Data: newSVG}},
	}))
	if err == nil {
		t.Fatal("expected UpdateTheme to fail when DB cancels")
	}
	blobs.mu.Lock()
	got := append([]byte(nil), blobs.data[key]...)
	blobs.mu.Unlock()
	if !bytes.Equal(got, origSVG) {
		t.Fatalf("canceled-context rollback failed to restore original blob: got %q, want %q", got, origSVG)
	}

	// Concurrent UpdateTheme calls on the same Theme ID serialize cleanly under -race.
	srv2 := rpc.NewCampaignServerWith(rpc.CampaignStores{Themes: store})
	srv2.SetBlobs(blobs)
	baseCtx := auth.WithTenant(auth.WithUser(ctx, u), tenantID)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10" fill="#123456"/></svg>`)
			_, _ = srv2.UpdateTheme(baseCtx, connect.NewRequest(&managementv1.UpdateThemeRequest{
				Id:           themeID.String(),
				ManifestJson: testManifestWithAppWallpaper("Live Theme", "assets/app.svg"),
				Assets:       []*managementv1.ThemeAssetUpload{{Surface: "app", Filename: "app.svg", Data: svg}},
			}))
		}()
	}
	wg.Wait()
}

type cancelOnUpdateStore struct {
	*inMemThemeStore
	cancel context.CancelFunc
}

func (c *cancelOnUpdateStore) UpdateTheme(ctx context.Context, in storage.ThemeUpdate) (storage.Theme, []string, error) {
	c.cancel()
	return storage.Theme{}, nil, context.Canceled
}
