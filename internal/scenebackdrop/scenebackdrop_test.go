package scenebackdrop

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type fakeSceneStore struct {
	scenes map[uuid.UUID]storage.Scene
	err    error
}

func (f *fakeSceneStore) GetScene(_ context.Context, campaignID, id uuid.UUID) (storage.Scene, error) {
	if f.err != nil {
		return storage.Scene{}, f.err
	}
	sc, ok := f.scenes[id]
	if !ok || sc.CampaignID != campaignID {
		return storage.Scene{}, storage.ErrNotFound
	}
	return sc, nil
}

type fakeBlobStore struct {
	blobs    map[string]fakeBlob
	getCalls int
	err      error
}

type fakeBlob struct {
	data        []byte
	contentType string
	metaSize    int64 // overrides len(data) when > 0
}

func (f *fakeBlobStore) Put(context.Context, string, string, io.Reader, int64) error { return nil }
func (f *fakeBlobStore) Delete(context.Context, string) error                        { return nil }
func (f *fakeBlobStore) List(context.Context, string) ([]string, error)              { return nil, nil }
func (f *fakeBlobStore) Get(_ context.Context, key string) (io.ReadCloser, blob.Meta, error) {
	f.getCalls++
	if f.err != nil {
		return nil, blob.Meta{}, f.err
	}
	b, ok := f.blobs[key]
	if !ok {
		return nil, blob.Meta{}, blob.ErrNotFound
	}
	sz := int64(len(b.data))
	if b.metaSize != 0 {
		sz = b.metaSize
	}
	return blob.NewReader(b.data), blob.Meta{ContentType: b.contentType, Size: sz}, nil
}

func TestRev(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	if got := Rev("", now); got != "" {
		t.Fatalf("Rev(empty) = %q, want empty", got)
	}
	key := "t/11111111-1111-1111-1111-111111111111/map/22222222-2222-2222-2222-222222222222/image"
	r1 := Rev(key, now)
	if r1 == "" || strings.Contains(r1, `"`) || strings.Contains(r1, "11111111") {
		t.Fatalf("unexpected rev %q (must be non-empty, unquoted, and opaque)", r1)
	}
	if r2 := Rev(key, now); r1 != r2 {
		t.Fatalf("Rev not deterministic: %q vs %q", r1, r2)
	}
	if r3 := Rev(key, now.Add(time.Second)); r3 == r1 {
		t.Fatalf("Rev did not change on UpdatedAt change: %q", r3)
	}
	if r4 := Rev(key+"2", now); r4 == r1 {
		t.Fatalf("Rev did not change on BlobKey change: %q", r4)
	}
}

func TestServeBackdrop_GM(t *testing.T) {
	t.Parallel()
	tenantID, campaignID, otherCampaign, sceneID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	blobKey := "t/" + tenantID.String() + "/map/" + uuid.NewString() + "/image"
	imgBytes := []byte("fake-png-bytes")

	store := &fakeSceneStore{
		scenes: map[uuid.UUID]storage.Scene{
			sceneID: {
				ID:                sceneID,
				CampaignID:        campaignID,
				Name:              "The Tavern",
				BackdropBlobKey:   blobKey,
				BackdropUpdatedAt: now,
			},
		},
	}
	blobs := &fakeBlobStore{
		blobs: map[string]fakeBlob{
			blobKey: {data: imgBytes, contentType: "image/png"},
		},
	}
	resolve := func(ctx context.Context) (uuid.UUID, bool, error) {
		if reqCamp, ok := auth.RequestedCampaign(ctx); ok {
			return reqCamp, true, nil
		}
		return campaignID, true, nil
	}
	srv := NewServer(store, blobs, resolve, nil, slog.New(slog.DiscardHandler))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/scenes/{id}/backdrop", srv.ServeBackdrop)

	doReq := func(ctx context.Context, path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated -> 401.
	if rec := doReq(context.Background(), "/api/v1/scenes/"+sceneID.String()+"/backdrop", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}

	gmCtx := auth.WithTenant(context.Background(), tenantID)
	rev := Rev(blobKey, now)

	// Matching ?v=<rev> -> 200 OK with private, max-age=300 and strong ETag.
	rec := doReq(gmCtx, "/api/v1/scenes/"+sceneID.String()+"/backdrop?v="+rev, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GM status = %d, want 200", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), imgBytes) {
		t.Fatalf("body = %q, want %q", rec.Body.String(), string(imgBytes))
	}
	if got := rec.Header().Get("Cache-Control"); got != CacheControlVersioned {
		t.Errorf("Cache-Control = %q, want %q", got, CacheControlVersioned)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != BackdropCSP {
		t.Errorf("CSP = %q, want %q", got, BackdropCSP)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	// Conditional 304 must NOT hit blobs.Get again.
	callsBefore := blobs.getCalls
	rec304 := doReq(gmCtx, "/api/v1/scenes/"+sceneID.String()+"/backdrop?v="+rev, map[string]string{"If-None-Match": etag})
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("304 status = %d, want 304", rec304.Code)
	}
	if blobs.getCalls != callsBefore {
		t.Fatalf("304 fetched blob (%d -> %d)", callsBefore, blobs.getCalls)
	}

	// Omitting ?v= falls back to private, no-cache.
	recNoV := doReq(gmCtx, "/api/v1/scenes/"+sceneID.String()+"/backdrop", nil)
	if recNoV.Code != http.StatusOK {
		t.Fatalf("GM no-v status = %d, want 200", recNoV.Code)
	}
	if got := recNoV.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("Cache-Control without ?v= = %q, want private, no-cache", got)
	}

	// Foreign campaign scope -> 404.
	otherCtx := auth.WithCampaignScope(gmCtx, auth.NewCampaignScope(otherCampaign))
	if rec := doReq(otherCtx, "/api/v1/scenes/"+sceneID.String()+"/backdrop", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("other campaign status = %d, want 404", rec.Code)
	}

	// Invalid UUID -> 404.
	if rec := doReq(gmCtx, "/api/v1/scenes/not-a-uuid/backdrop", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("invalid uuid status = %d, want 404", rec.Code)
	}

	// Scene with no backdrop blob -> 404.
	noBackdropID := uuid.New()
	store.scenes[noBackdropID] = storage.Scene{ID: noBackdropID, CampaignID: campaignID, Name: "Empty"}
	if rec := doReq(gmCtx, "/api/v1/scenes/"+noBackdropID.String()+"/backdrop", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("no-backdrop scene status = %d, want 404", rec.Code)
	}
}

func TestServeBackdrop_GuestSecurity(t *testing.T) {
	t.Parallel()
	tenantID, guestCampaign, otherCampaign := uuid.New(), uuid.New(), uuid.New()
	activeSceneID, inactiveSceneID, emptySceneID := uuid.New(), uuid.New(), uuid.New()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	activeKey := "t/" + tenantID.String() + "/node/" + uuid.NewString() + "/portrait"
	inactiveKey := "t/" + tenantID.String() + "/map/" + uuid.NewString() + "/image"

	store := &fakeSceneStore{
		scenes: map[uuid.UUID]storage.Scene{
			activeSceneID: {
				ID:                activeSceneID,
				CampaignID:        guestCampaign,
				Name:              "Secret Cavern",
				BackdropBlobKey:   activeKey,
				BackdropUpdatedAt: now,
			},
			inactiveSceneID: {
				ID:                inactiveSceneID,
				CampaignID:        guestCampaign,
				Name:              "Prepared Boss Room",
				BackdropBlobKey:   inactiveKey,
				BackdropUpdatedAt: now,
			},
			emptySceneID: {
				ID:         emptySceneID,
				CampaignID: guestCampaign,
				Name:       "No Image Yet",
			},
		},
	}
	blobs := &fakeBlobStore{
		blobs: map[string]fakeBlob{
			activeKey:   {data: []byte("cavern-bytes"), contentType: "image/webp"},
			inactiveKey: {data: []byte("boss-bytes"), contentType: "image/png"},
		},
	}

	var currentActive uuid.UUID
	var isLive bool
	srv := NewServer(store, blobs, nil, func(_ context.Context, tid, cid uuid.UUID) (uuid.UUID, bool, error) {
		if tid != tenantID || cid != guestCampaign || !isLive {
			return uuid.Nil, false, nil
		}
		return currentActive, currentActive != uuid.Nil, nil
	}, slog.New(slog.DiscardHandler))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/scenes/{id}/backdrop", srv.ServeBackdrop)

	guestCtx := auth.WithTenant(context.Background(), tenantID)
	guestCtx = auth.WithGuest(guestCtx, auth.GuestScope{
		CampaignID: guestCampaign,
		Rights:     auth.NewRightSet(auth.RightTranscriptsRead),
	})

	call := func(ctx context.Context, id uuid.UUID) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/scenes/"+id.String()+"/backdrop", nil).WithContext(ctx)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Idle session -> 404 even for a valid scene with a backdrop.
	if rec := call(guestCtx, activeSceneID); rec.Code != http.StatusNotFound {
		t.Fatalf("guest idle status = %d, want 404", rec.Code)
	}

	// Live session with activeSceneID active:
	isLive = true
	currentActive = activeSceneID

	// Active scene -> 200 OK (even though guest lacks maps.read and wiki.read).
	rec := call(guestCtx, activeSceneID)
	if rec.Code != http.StatusOK || rec.Body.String() != "cavern-bytes" {
		t.Fatalf("guest active scene = %d / %q, want 200 / cavern-bytes", rec.Code, rec.Body.String())
	}

	// Inactive prepared scene in the SAME campaign -> 404 (cannot enumerate scenes!).
	if rec := call(guestCtx, inactiveSceneID); rec.Code != http.StatusNotFound {
		t.Fatalf("guest inactive scene status = %d, want 404", rec.Code)
	}

	// Mismatched ?campaign= scope -> 404.
	wrongCampCtx := auth.WithCampaignScope(guestCtx, auth.NewCampaignScope(otherCampaign))
	if rec := call(wrongCampCtx, activeSceneID); rec.Code != http.StatusNotFound {
		t.Fatalf("guest wrong campaign scope status = %d, want 404", rec.Code)
	}

	// Active scene whose linked Map/Node has no image or was deleted -> 404.
	currentActive = emptySceneID
	if rec := call(guestCtx, emptySceneID); rec.Code != http.StatusNotFound {
		t.Fatalf("guest active scene without image status = %d, want 404", rec.Code)
	}

	// Nil activeScene resolver fails closed with 404.
	closedSrv := NewServer(store, blobs, nil, nil, slog.New(slog.DiscardHandler))
	closedMux := http.NewServeMux()
	closedMux.HandleFunc("GET /api/v1/scenes/{id}/backdrop", closedSrv.ServeBackdrop)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/scenes/"+activeSceneID.String()+"/backdrop", nil).WithContext(guestCtx)
	recClosed := httptest.NewRecorder()
	closedMux.ServeHTTP(recClosed, req)
	if recClosed.Code != http.StatusNotFound {
		t.Fatalf("nil activeScene resolver status = %d, want 404", recClosed.Code)
	}
}

type fakeAnnouncerStore struct {
	campaign storage.Campaign
	campErr  error
	dep      storage.DeploymentConfig
	depErr   error
}

func (f *fakeAnnouncerStore) GetCampaignInTenant(context.Context, uuid.UUID, uuid.UUID) (storage.Campaign, error) {
	return f.campaign, f.campErr
}
func (f *fakeAnnouncerStore) GetDeploymentConfig(context.Context, uuid.UUID) (storage.DeploymentConfig, error) {
	return f.dep, f.depErr
}

func TestDiscordAnnouncer(t *testing.T) {
	t.Parallel()
	tenantID, campaignID := uuid.New(), uuid.New()
	blobKey := "t/" + tenantID.String() + "/map/" + uuid.NewString() + "/image"

	type postCall struct {
		token, channelID, caption, filename, contentType string
		data                                             []byte
	}

	newAnnouncer := func(channelID, guildID string, guildChannels []discordshare.Channel, b fakeBlob) (*DiscordAnnouncer, *[]postCall) {
		var posts []postCall
		st := &fakeAnnouncerStore{
			campaign: storage.Campaign{ID: campaignID, TenantID: tenantID, SceneDiscordChannelID: channelID},
			dep:      storage.DeploymentConfig{TenantID: tenantID, GuildID: guildID},
		}
		blobs := &fakeBlobStore{blobs: map[string]fakeBlob{}}
		if len(b.data) > 0 || b.metaSize > 0 {
			blobs.blobs[blobKey] = b
		}
		ann := NewDiscordAnnouncer(st, blobs, nil, "env-bot-token", slog.New(slog.DiscardHandler))
		ann.listChannelsFn = func(context.Context, string, string, *slog.Logger) ([]discordshare.Channel, error) {
			return guildChannels, nil
		}
		ann.postFileFn = func(_ context.Context, token, ch, caption, filename, contentType string, data []byte, _ *slog.Logger) error {
			posts = append(posts, postCall{token, ch, caption, filename, contentType, append([]byte(nil), data...)})
			return nil
		}
		return ann, &posts
	}

	t.Run("posts spoiler-free caption and image for valid linked channel", func(t *testing.T) {
		ann, posts := newAnnouncer("123456789012345678", "999999999999999999",
			[]discordshare.Channel{{ID: "123456789012345678", Name: "scenes"}},
			fakeBlob{data: []byte("webp-img"), contentType: "image/webp"})
		ann.AnnounceScene(context.Background(), tenantID, campaignID, "The Rusty\nAnchor\r\nInn", blobKey)
		if len(*posts) != 1 {
			t.Fatalf("posts = %d, want 1", len(*posts))
		}
		p := (*posts)[0]
		if p.channelID != "123456789012345678" || p.token != "env-bot-token" {
			t.Errorf("got channel=%q token=%q", p.channelID, p.token)
		}
		if p.caption != "**Scene: The Rusty Anchor Inn**" {
			t.Errorf("caption = %q, want spoiler-free sanitized scene title", p.caption)
		}
		if p.filename != "scene.webp" || p.contentType != "image/webp" {
			t.Errorf("file = %q (%q), want scene.webp (image/webp)", p.filename, p.contentType)
		}
		if string(p.data) != "webp-img" {
			t.Errorf("data = %q, want webp-img", string(p.data))
		}
	})

	t.Run("disabled when channel is empty", func(t *testing.T) {
		ann, posts := newAnnouncer("", "999999999999999999",
			[]discordshare.Channel{{ID: "123456789012345678", Name: "scenes"}},
			fakeBlob{data: []byte("img"), contentType: "image/png"})
		ann.AnnounceScene(context.Background(), tenantID, campaignID, "Tavern", blobKey)
		if len(*posts) != 0 {
			t.Fatalf("posts = %d, want 0", len(*posts))
		}
	})

	t.Run("cross-tenant protection refuses channel outside linked guild", func(t *testing.T) {
		ann, posts := newAnnouncer("555555555555555555", "999999999999999999",
			[]discordshare.Channel{{ID: "123456789012345678", Name: "scenes"}},
			fakeBlob{data: []byte("img"), contentType: "image/png"})
		ann.AnnounceScene(context.Background(), tenantID, campaignID, "Tavern", blobKey)
		if len(*posts) != 0 {
			t.Fatalf("cross-guild channel must not be posted to; got %d posts", len(*posts))
		}
	})

	t.Run("skips oversize blob by metadata size", func(t *testing.T) {
		ann, posts := newAnnouncer("123456789012345678", "999999999999999999",
			[]discordshare.Channel{{ID: "123456789012345678", Name: "scenes"}},
			fakeBlob{data: []byte("x"), contentType: "image/png", metaSize: discordshare.MaxUploadBytes + 1})
		ann.AnnounceScene(context.Background(), tenantID, campaignID, "Huge Map", blobKey)
		if len(*posts) != 0 {
			t.Fatalf("oversize blob must be skipped; got %d posts", len(*posts))
		}
	})

	t.Run("skips oversize blob by stream length even when meta size is zero", func(t *testing.T) {
		huge := bytes.Repeat([]byte("a"), int(discordshare.MaxUploadBytes)+1)
		ann, posts := newAnnouncer("123456789012345678", "999999999999999999",
			[]discordshare.Channel{{ID: "123456789012345678", Name: "scenes"}},
			fakeBlob{data: huge, contentType: "image/jpeg"})
		ann.AnnounceScene(context.Background(), tenantID, campaignID, "Huge Stream", blobKey)
		if len(*posts) != 0 {
			t.Fatalf("oversize stream must be skipped; got %d posts", len(*posts))
		}
	})

	t.Run("swallows Discord PostFile errors cleanly", func(t *testing.T) {
		ann, _ := newAnnouncer("123456789012345678", "999999999999999999",
			[]discordshare.Channel{{ID: "123456789012345678", Name: "scenes"}},
			fakeBlob{data: []byte("img"), contentType: "image/png"})
		ann.postFileFn = func(context.Context, string, string, string, string, string, []byte, *slog.Logger) error {
			return errors.New("discord 503")
		}
		// Must not panic.
		ann.AnnounceScene(context.Background(), tenantID, campaignID, "Tavern", blobKey)
	})
}
