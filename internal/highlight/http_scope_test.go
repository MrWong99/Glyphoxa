package highlight

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// scopeResolver stands in for the rpc tier's Active Campaign resolver under
// a Campaign Scope (#692): a named Campaign wins over the ambient one, and a
// guest naming a Campaign other than their own resolves to nothing.
func scopeResolver(ambient uuid.UUID) func(context.Context) (uuid.UUID, bool, error) {
	return func(ctx context.Context) (uuid.UUID, bool, error) {
		want, ok := auth.RequestedCampaign(ctx)
		if !ok {
			return ambient, true, nil
		}
		if g, guest := auth.Guest(ctx); guest && g.CampaignID != want {
			return uuid.Nil, false, nil
		}
		return want, true, nil
	}
}

// All three Highlight byte routes serve campaign B's Highlight when the
// request's Campaign Scope names B, although the ambient Active Campaign is
// A; a guest of A naming B gets 404.
func TestHighlightAssets_CampaignScopeServesTheNamedCampaign(t *testing.T) {
	_, store, blobs, tenantID, id := assetFixture(t)
	a, b := uuid.New(), uuid.New()
	store.campaignID = b
	store.status = storage.HighlightPromoted // what a guest may see at all
	srv := NewClipServer(store, blobs, scopeResolver(a), testLog())

	scopedB := func(c context.Context) context.Context {
		return auth.WithCampaignScope(c, auth.NewCampaignScope(b))
	}
	guestOfA := func(c context.Context) context.Context {
		return scopedB(auth.WithGuest(c, auth.GuestScope{CampaignID: a, Rights: auth.NewRightSet(auth.RightHighlightsRead)}))
	}
	for kind, route := range assetRoutes(srv) {
		serve := func(ctx func(context.Context) context.Context) int {
			req := assetRequest(tenantID, id, kind, nil)
			req = req.WithContext(ctx(req.Context()))
			rr := httptest.NewRecorder()
			route.serve(rr, req)
			return rr.Code
		}
		if code := serve(func(c context.Context) context.Context { return c }); code != http.StatusNotFound {
			t.Fatalf("%s ambient A: status = %d, want 404", kind, code)
		}
		if code := serve(scopedB); code != http.StatusOK {
			t.Fatalf("%s scope B: status = %d, want 200", kind, code)
		}
		if code := serve(guestOfA); code != http.StatusNotFound {
			t.Fatalf("%s guest of A naming B: status = %d, want 404", kind, code)
		}
	}
}
