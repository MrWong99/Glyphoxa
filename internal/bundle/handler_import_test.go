//go:build integration

package bundle_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// fixedAuthN authenticates one token to one specific operator, so the import
// mount's tenant resolution (TenantForUser) has a real user to key off.
type fixedAuthN struct {
	token string
	user  storage.User
}

func (f fixedAuthN) AuthenticateSession(_ context.Context, token string) (storage.User, error) {
	if token == f.token {
		return f.user, nil
	}
	return storage.User{}, storage.ErrNotFound
}

// importRoute mounts ServeImport exactly as cmd/glyphoxa/main.go does — behind
// auth.RequireSession THEN auth.RequireCSRF on POST /api/v1/campaigns/import.
func importRoute(st *storage.Store, authN auth.Authenticator) http.Handler {
	h := &bundle.Handler{Store: st}
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/campaigns/import",
		auth.RequireSession(authN, auth.RequireCSRF(http.HandlerFunc(h.ServeImport))))
	return mux
}

// operatorStore migrates a fresh DB, creates an operator user + bound tenant, and
// returns the store, the user, and the tenant id.
func operatorStore(t *testing.T) (*storage.Store, storage.User, uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	st := storage.New(migratedPool(t))
	user, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "op-1", Name: "Operator"})
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	tenant, err := st.ResolveOperatorTenant(ctx, user.ID)
	if err != nil {
		t.Fatalf("ResolveOperatorTenant: %v", err)
	}
	return st, user, tenant.ID
}

// multipartBundle builds a POST body carrying raw as the "bundle" file field and
// returns the body plus the multipart Content-Type.
func multipartBundle(t *testing.T, raw []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile("bundle", "campaign.glyphoxa.json.gz")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write(raw); err != nil {
		t.Fatalf("write bundle: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	return &buf, w.FormDataContentType()
}

// encodeBundle gzip-encodes a bundle to bytes for upload.
func encodeBundle(t *testing.T, b *bundle.Bundle) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := bundle.Encode(&buf, b); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return buf.Bytes()
}

const (
	importToken = "valid-session-token"
	importCSRF  = "csrf-token-123"
)

// authedImport builds a POST /api/v1/campaigns/import request with the session
// cookie, the CSRF cookie, and the matching X-CSRF-Token header.
func authedImport(t *testing.T, body io.Reader, contentType string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import", body)
	req.Header.Set("Content-Type", contentType)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: importToken})
	req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: importCSRF})
	req.Header.Set("X-CSRF-Token", importCSRF)
	return req
}

func TestServeImport(t *testing.T) {
	ctx := context.Background()
	st, user, tenantID := operatorStore(t)
	route := importRoute(st, fixedAuthN{token: importToken, user: user})

	good := encodeBundle(t, &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign:      bundle.Campaign{Name: "Uploaded Campaign", System: "dnd5e", Language: "en"},
	})

	t.Run("no cookie is 401", func(t *testing.T) {
		body, ct := multipartBundle(t, good)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import", body)
		req.Header.Set("Content-Type", ct)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("code=%d, want 401", rec.Code)
		}
	})

	t.Run("CSRF mismatch is 403", func(t *testing.T) {
		body, ct := multipartBundle(t, good)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/campaigns/import", body)
		req.Header.Set("Content-Type", ct)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: importToken})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: importCSRF})
		req.Header.Set("X-CSRF-Token", "wrong")
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("code=%d, want 403", rec.Code)
		}
	})

	t.Run("a bundle with a dangling ref is 400, not 500", func(t *testing.T) {
		bad := encodeBundle(t, &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "Broken", System: "dnd5e", Language: "en",
				Nodes: []bundle.Node{{ID: "n1", Type: "npc", Name: "Bart"}},
				Edges: []bundle.Edge{{From: "n1", To: "ghost", Type: "knows"}},
			},
		})
		body, ct := multipartBundle(t, bad)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d, want 400; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "unknown to-node") {
			t.Fatalf("body=%s, want the dangling ref named", rec.Body.String())
		}
	})

	t.Run("a value the database refuses is 400 without the database's text", func(t *testing.T) {
		bad := encodeBundle(t, &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "Bad Type", System: "dnd5e", Language: "en",
				Nodes: []bundle.Node{{ID: "n1", Type: "dragon", Name: "Smaug"}},
			},
		})
		body, ct := multipartBundle(t, bad)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d, want 400; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Smaug") || strings.Contains(rec.Body.String(), "kg_node_type") {
			t.Fatalf("body=%s, want the entry named and the enum name kept out", rec.Body.String())
		}
	})

	t.Run("an image-carrying bundle on a handler with no blob store is 400", func(t *testing.T) {
		withImage := encodeBundle(t, &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "Pictured", System: "dnd5e", Language: "en",
				Maps: []bundle.Map{{ID: "m1", Name: "World", ContentType: "image/png", ImageBase64: "iVBORw0KGgo="}},
			},
		})
		body, ct := multipartBundle(t, withImage)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d, want 400; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "no blob store") {
			t.Fatalf("body=%s, want the missing blob store named", rec.Body.String())
		}
	})

	t.Run("every import slot busy is 503", func(t *testing.T) {
		release := bundle.HoldImportSlotsForTest()
		body, ct := multipartBundle(t, good)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		release()
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("code=%d, want 503", rec.Code)
		}
		if rec.Header().Get("Retry-After") == "" {
			t.Fatal("503 without Retry-After")
		}
	})

	t.Run("oversized upload is 413", func(t *testing.T) {
		// The cap is shrunk rather than the payload grown: MaxImportBytes is 192 MiB
		// (#547 — an images-included bundle carries several base64-inflated images,
		// so capping the upload at the PER-IMAGE limit made a producible export
		// un-importable), and allocating that to prove one guard fires is waste.
		defer bundle.SetImportLimitForTest(1 << 20)()
		huge := make([]byte, (1<<20)+4096)
		body, ct := multipartBundle(t, huge)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("code=%d, want 413", rec.Code)
		}
	})

	t.Run("newer version is 400 naming both versions", func(t *testing.T) {
		newer := encodeBundle(t, &bundle.Bundle{
			FormatVersion: bundle.FormatVersion + 1,
			Campaign:      bundle.Campaign{Name: "Future", System: "dnd5e", Language: "en"},
		})
		body, ct := multipartBundle(t, newer)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("code=%d, want 400", rec.Code)
		}
		var payload struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
			t.Fatalf("decode error body: %v", err)
		}
		want := strconv.Itoa(bundle.FormatVersion + 1)
		if !strings.Contains(payload.Error, want) || !strings.Contains(payload.Error, strconv.Itoa(bundle.FormatVersion)) {
			t.Errorf("error %q does not name both versions", payload.Error)
		}
	})

	t.Run("valid upload is 200 with counts and resolves tenant", func(t *testing.T) {
		body, ct := multipartBundle(t, good)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		var payload struct {
			CampaignID string `json:"campaign_id"`
			Name       string `json:"name"`
			Sessions   int    `json:"sessions"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
			t.Fatalf("decode 200 body: %v", err)
		}
		if payload.Name != "Uploaded Campaign" || payload.CampaignID == "" {
			t.Fatalf("payload = %+v", payload)
		}
		if payload.Sessions != 0 {
			t.Errorf("part-1 reported sessions=%d, want 0", payload.Sessions)
		}
		// The campaign landed under the operator's tenant (tenant resolved from the
		// session user, not a client header).
		if _, err := st.FindCampaignByName(ctx, tenantID, "Uploaded Campaign"); err != nil {
			t.Fatalf("imported campaign not found under operator tenant: %v", err)
		}
	})

	t.Run("response carries dropped_participant_refs (stable shape, zero absent)", func(t *testing.T) {
		body, ct := multipartBundle(t, good)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		// The field is ALWAYS present so the response shape is stable for clients: a
		// bundle with no unmappable participant refs still marshals it as 0, never omitted.
		if !strings.Contains(rec.Body.String(), `"dropped_participant_refs"`) {
			t.Errorf("200 body missing dropped_participant_refs field: %s", rec.Body.String())
		}
	})

	t.Run("dropped_participant_refs counts unmappable refs from history", func(t *testing.T) {
		base := time.Date(2026, 6, 7, 20, 0, 0, 0, time.UTC)
		ended := base.Add(time.Hour)
		dropper := encodeBundle(t, &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "Dropped Refs", System: "dnd5e", Language: "en",
				Agents: []bundle.Agent{{ID: "a1", Role: "character", Name: "Bart"}},
				History: &bundle.History{Sessions: []bundle.Session{{
					ID: "s1", StartedAt: base, EndedAt: &ended, Status: "ended", LineCount: 0,
					Chunks: []bundle.Chunk{{
						Content:              "the dragon spoke of gold",
						ParticipatedAgentIDs: []string{"a1", "ghost"},
						StartedAt:            base,
					}},
				}}},
			},
		})
		body, ct := multipartBundle(t, dropper)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		var payload struct {
			DroppedParticipantRefs int `json:"dropped_participant_refs"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
			t.Fatalf("decode 200 body: %v", err)
		}
		if payload.DroppedParticipantRefs != 1 {
			t.Errorf("dropped_participant_refs = %d, want 1 (ghost dropped)", payload.DroppedParticipantRefs)
		}
	})

	// ADR-0066: consent never travels, and the response is where the GM learns
	// it — a reset that is not reported is a Stand-in that silently will not
	// start. The other v4 counters ride the same always-present shape.
	t.Run("v4 counters: consent reset, character entries, journal", func(t *testing.T) {
		base := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
		v4 := encodeBundle(t, &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "Stand-in Counters", System: "dnd5e", Language: "en",
				Characters: []bundle.Character{
					{Name: "Kira", DiscordUserID: "211111111111111111", StandInConsent: true},
				},
				History: &bundle.History{Sessions: []bundle.Session{{
					ID: "s1", StartedAt: base, Status: "ended",
					Journal: []bundle.JournalEntry{
						{DiscordUserID: "211111111111111111", WasAt: "the vault", CreatedAt: base},
						{DiscordUserID: "999", WasAt: "nobody's", CreatedAt: base},
					},
				}}},
			},
		})
		body, ct := multipartBundle(t, v4)
		rec := httptest.NewRecorder()
		route.ServeHTTP(rec, authedImport(t, body, ct))
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
			t.Fatalf("decode 200 body: %v", err)
		}
		for key, want := range map[string]float64{
			"standin_consents_reset":  1,
			"character_nodes":         1,
			"journal_entries":         1,
			"dropped_journal_entries": 1,
		} {
			if got, ok := payload[key]; !ok || got != want {
				t.Errorf("%s = %v (present %v), want %v", key, got, ok, want)
			}
		}
	})
}

// TestServeImportLargeUploadWithoutTempDir is #657: the production image is
// FROM scratch with a read-only root, so there is no temp directory. FormFile
// spilled any upload over 32 MiB to one and failed; the streaming multipart
// reader must import a bundle well past that with TMPDIR pointing nowhere.
func TestServeImportLargeUploadWithoutTempDir(t *testing.T) {
	ctx := context.Background()
	pool := migratedPool(t)
	st := storage.New(pool)
	user, err := st.UpsertUser(ctx, storage.UpsertUserParams{DiscordUserID: "op-big", Name: "Operator"})
	if err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}
	tenant, err := st.ResolveOperatorTenant(ctx, user.ID)
	if err != nil {
		t.Fatalf("ResolveOperatorTenant: %v", err)
	}
	h := &bundle.Handler{Store: st, Blobs: blob.NewPostgres(pool)}
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/campaigns/import",
		auth.RequireSession(fixedAuthN{token: importToken, user: user}, auth.RequireCSRF(http.HandlerFunc(h.ServeImport))))

	// Two incompressible images, each under blob.MaxSize, so the gzipped bundle
	// is ~40 MiB: past FormFile's 32 MiB in-memory limit, within MaxImportBytes.
	maps := make([]bundle.Map, 2)
	for i := range maps {
		raw := make([]byte, 20<<20)
		if _, err := rand.Read(raw); err != nil {
			t.Fatal(err)
		}
		maps[i] = bundle.Map{
			ID: "m" + strconv.Itoa(i), Name: "Map " + strconv.Itoa(i),
			ContentType: "image/png", ImageBase64: base64.StdEncoding.EncodeToString(raw),
			WidthPx: 1024, HeightPx: 1024,
		}
	}
	big := encodeBundle(t, &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign:      bundle.Campaign{Name: "Big Backup", System: "dnd5e", Language: "en", Maps: maps},
	})
	if len(big) <= 32<<20 {
		t.Fatalf("bundle is %d MiB compressed; the test needs > 32 MiB", len(big)>>20)
	}

	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	body, ct := multipartBundle(t, big)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, authedImport(t, body, ct))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
	}
	var payload struct {
		Maps int `json:"maps"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
		t.Fatalf("decode 200 body: %v", err)
	}
	if payload.Maps != 2 {
		t.Errorf("maps = %d, want 2", payload.Maps)
	}
	if _, err := st.FindCampaignByName(ctx, tenant.ID, "Big Backup"); err != nil {
		t.Fatalf("imported campaign not found: %v", err)
	}
}
