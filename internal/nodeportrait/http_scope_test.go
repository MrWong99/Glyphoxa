package nodeportrait

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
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

// A portrait of campaign B is served when the request's Campaign Scope names
// B, although the ambient Active Campaign is A; a guest of A naming B gets 404.
func TestPortrait_CampaignScopeServesTheNamedCampaign(t *testing.T) {
	tenantID, id, a, b := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	key, err := blob.Key(tenantID, "node", id, "portrait")
	if err != nil {
		t.Fatalf("blob.Key: %v", err)
	}
	blobs := &fakeBlobs{data: map[string][]byte{key: wantBytes}}
	srv := NewServer(&fakePortraitStore{campaignID: b, id: id, blobKey: key}, blobs, scopeResolver(a), nil)

	serve := func(ctx func(context.Context) context.Context) int {
		req := portraitRequest(t, tenantID, id.String())
		req = req.WithContext(ctx(req.Context()))
		rr := httptest.NewRecorder()
		srv.ServePortrait(rr, req)
		return rr.Code
	}
	scopedB := func(c context.Context) context.Context {
		return auth.WithCampaignScope(c, auth.NewCampaignScope(b))
	}
	if code := serve(func(c context.Context) context.Context { return c }); code != http.StatusNotFound {
		t.Fatalf("ambient A: status = %d, want 404", code)
	}
	if code := serve(scopedB); code != http.StatusOK {
		t.Fatalf("scope B: status = %d, want 200", code)
	}
	guestOfA := func(c context.Context) context.Context {
		return scopedB(auth.WithGuest(c, auth.GuestScope{CampaignID: a, Rights: auth.NewRightSet(auth.RightWikiRead)}))
	}
	if code := serve(guestOfA); code != http.StatusNotFound {
		t.Fatalf("guest of A naming B: status = %d, want 404", code)
	}
}
