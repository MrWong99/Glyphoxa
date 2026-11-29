//go:build integration

package bundle_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/bundle"
)

// TestServeConvertedImport_Postgres drives the converting mount against a real
// database behind the session + CSRF gate: the fake-store tests prove the
// transport, this proves the shared tail still lands a converted bundle — maps
// and pins included — in the session user's Tenant.
func TestServeConvertedImport_Postgres(t *testing.T) {
	ctx := context.Background()
	st, user, tenantID := operatorStore(t)
	conv := &recordingConverter{
		bundle:  smallConvertedBundle(),
		notices: []bundle.Notice{{Code: "foundry_pages_skipped", Count: 2}},
	}
	h := &bundle.Handler{Store: st}
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/campaigns/import/foundry",
		auth.RequireSession(fixedAuthN{token: importToken, user: user},
			auth.RequireCSRF(h.ServeConvertedImport(convertField, 1<<20, conv.convert))))

	authed := func() *http.Request {
		req := convertRequest(t, fieldPart("visibility", "open"), filePart("world.zip", "zip-bytes"))
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: importToken})
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: importCSRF})
		req.Header.Set("X-CSRF-Token", importCSRF)
		return req
	}

	t.Run("no cookie is 401 and the converter never runs", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, convertRequest(t, filePart("world.zip", "zip-bytes")))
		if rec.Code != http.StatusUnauthorized || conv.calls != 0 {
			t.Fatalf("code=%d converter calls=%d, want 401 and 0", rec.Code, conv.calls)
		}
	})

	t.Run("a converted upload is imported into the operator's tenant", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, authed())
		if rec.Code != http.StatusOK {
			t.Fatalf("code=%d body=%q, want 200", rec.Code, rec.Body.String())
		}
		var payload struct {
			CampaignID string          `json:"campaign_id"`
			Name       string          `json:"name"`
			Nodes      int             `json:"nodes"`
			Edges      int             `json:"edges"`
			Maps       int             `json:"maps"`
			Pins       int             `json:"pins"`
			Notices    []bundle.Notice `json:"notices"`
		}
		if err := json.NewDecoder(rec.Body).Decode(&payload); err != nil {
			t.Fatalf("decode 200 body: %v", err)
		}
		if payload.Name != "Stormwreck" || payload.Nodes != 2 || payload.Edges != 1 || payload.Maps != 1 || payload.Pins != 1 {
			t.Errorf("payload = %+v", payload)
		}
		if len(payload.Notices) != 1 || payload.Notices[0] != (bundle.Notice{Code: "foundry_pages_skipped", Count: 2}) {
			t.Errorf("notices = %+v", payload.Notices)
		}
		c, err := st.FindCampaignByName(ctx, tenantID, "Stormwreck")
		if err != nil {
			t.Fatalf("imported campaign not found under the operator's tenant: %v", err)
		}
		if c.ID.String() != payload.CampaignID {
			t.Errorf("campaign id %s, response said %s", c.ID, payload.CampaignID)
		}
		if conv.options["visibility"] != "open" {
			t.Errorf("options = %v", conv.options)
		}
	})
}
