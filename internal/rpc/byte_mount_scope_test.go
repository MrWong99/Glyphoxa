package rpc_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/highlight"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// scopeTestAuthN resolves the one session token every request presents.
type scopeTestAuthN struct{ user storage.User }

func (a scopeTestAuthN) AuthenticateSession(_ context.Context, token string) (storage.User, error) {
	if token != "scope-test-session" {
		return storage.User{}, storage.ErrNotFound
	}
	return a.user, nil
}

// scopeTestWorkspace is the workspace the session acts as: the GM's own
// Tenant, or a Campaign Guest of one Campaign.
type scopeTestWorkspace struct{ ws storage.Workspace }

func (s scopeTestWorkspace) ResolveWorkspace(context.Context, storage.User, string) (storage.Workspace, error) {
	return s.ws, nil
}

// clipBlobs is the read side of a blob.Store over fakeRPCBlobs: the clip
// handler only Gets.
type clipBlobs struct{ *fakeRPCBlobs }

func (clipBlobs) Put(context.Context, string, string, io.Reader, int64) error { return nil }
func (clipBlobs) List(context.Context, string) ([]string, error)              { return nil, nil }

var _ blob.Store = clipBlobs{}

// TestByteMount_CampaignScopeEndToEnd joins the whole byte-stream path of a
// Campaign Scope (#692): the guard of a scoped plain mount reads ?campaign=,
// the SessionServer's real ResolveActiveCampaign resolves it (guest pin
// included), and the Highlight clip handler serves by that Campaign. The
// Tenant is live in campaign A throughout.
func TestByteMount_CampaignScopeEndToEnd(t *testing.T) {
	t.Parallel()
	w := newSessionScopeWorld()
	hstore := newFakeHighlightStore(w.tenant)
	inA := seedRPCHighlight(hstore, w.tenant, uuid.New(), w.a.ID, storage.HighlightPromoted)
	inB := seedRPCHighlight(hstore, w.tenant, uuid.New(), w.b.ID, storage.HighlightPromoted)

	log := slog.New(slog.NewTextHandler(&w.logs, &slog.HandlerOptions{Level: slog.LevelError}))
	sessions := rpc.NewSessionServer(w.liveA(), w.store, nil, log)
	clips := highlight.NewClipServer(hstore, clipBlobs{&fakeRPCBlobs{}}, sessions.ResolveActiveCampaign, log)

	serve := func(ws storage.Workspace, target string) int {
		t.Helper()
		policy := auth.NewPolicy(scopeTestAuthN{user: storage.User{ID: uuid.New(), DiscordUserID: "999"}}, nil).
			WithWorkspaces(scopeTestWorkspace{ws: ws})
		// The production row shape of the clip mount (cmd/glyphoxa plainMountRows).
		rows := auth.MustGuardMounts(policy, []auth.GuardedMount{{
			Pattern:       "GET /api/v1/highlights/{id}/clip",
			Tenant:        auth.TenantRequired,
			Guest:         auth.GuestWith(auth.RightHighlightsRead),
			Handler:       http.HandlerFunc(clips.ServeClip),
			CampaignScope: true,
		}})
		mux := http.NewServeMux()
		mux.Handle(rows[0].Pattern, rows[0].Handler)
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "scope-test-session"})
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr.Code
	}
	clipOf := func(h storage.Highlight, campaign uuid.UUID) string {
		target := "/api/v1/highlights/" + h.ID.String() + "/clip"
		if campaign != uuid.Nil {
			target += "?campaign=" + campaign.String()
		}
		return target
	}
	gm := storage.Workspace{TenantID: w.tenant}
	guestOfA := storage.Workspace{
		TenantID: w.tenant, Guest: true, CampaignID: w.a.ID,
		Rights: auth.GuestRightStrings(auth.NormalizeGuestRights([]auth.GuestRight{auth.RightHighlightsRead})),
	}

	cases := []struct {
		name string
		ws   storage.Workspace
		url  string
		want int
	}{
		{"GM ambient (live A) asks for B's clip", gm, clipOf(inB, uuid.Nil), http.StatusNotFound},
		{"GM scoped to B gets B's clip", gm, clipOf(inB, w.b.ID), http.StatusOK},
		{"GM scoped to B does not get A's clip", gm, clipOf(inA, w.b.ID), http.StatusNotFound},
		{"guest of A gets A's clip", guestOfA, clipOf(inA, w.a.ID), http.StatusOK},
		{"guest of A naming B gets 404", guestOfA, clipOf(inB, w.b.ID), http.StatusNotFound},
	}
	for _, c := range cases {
		if got := serve(c.ws, c.url); got != c.want {
			t.Errorf("%s: status = %d, want %d", c.name, got, c.want)
		}
	}
	if w.logs.Len() != 0 {
		t.Fatalf("logged an error: %s", w.logs.String())
	}
}
