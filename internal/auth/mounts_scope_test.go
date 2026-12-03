package auth_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
)

// scopeRecorder is a mount handler that records the Campaign Scope it saw.
type scopeRecorder struct {
	calls     int
	holder    *auth.CampaignScope
	requested uuid.UUID
	explicit  bool
}

func (s *scopeRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.calls++
	s.holder = auth.CampaignScopeOf(r.Context())
	s.requested, s.explicit = auth.RequestedCampaign(r.Context())
	w.WriteHeader(http.StatusOK)
}

// scopedMount guards one GET row whose CampaignScope flag is scoped.
func scopedMount(t *testing.T, scoped bool) (http.Handler, *scopeRecorder) {
	t.Helper()
	rec := &scopeRecorder{}
	guarded := auth.MustGuardMounts(testPolicy(), []auth.GuardedMount{
		{Pattern: "GET /img/{id}", Tenant: auth.TenantRequired, Handler: rec, CampaignScope: scoped},
	})
	return guarded[0].Handler, rec
}

func serveAuthed(h http.Handler, target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: validToken})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// A scoped mount reads ?campaign= into the request's Campaign Scope (#692),
// so the resolver-backed byte streams resolve the named Campaign.
func TestGuard_CampaignQueryParamSetsScope(t *testing.T) {
	t.Parallel()
	h, rec := scopedMount(t, true)
	want := uuid.New()
	if w := serveAuthed(h, "/img/x?campaign="+want.String()); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if !rec.explicit || rec.requested != want {
		t.Fatalf("RequestedCampaign = %v, %v; want %v, true", rec.requested, rec.explicit, want)
	}
}

func TestGuard_InvalidCampaignParamIs400(t *testing.T) {
	t.Parallel()
	h, rec := scopedMount(t, true)
	for _, raw := range []string{"not-a-uuid", uuid.Nil.String()} {
		w := serveAuthed(h, "/img/x?campaign="+raw)
		if w.Code != http.StatusBadRequest || w.Body.String() != "invalid campaign\n" {
			t.Fatalf("campaign=%q: status = %d body %q, want 400 invalid campaign", raw, w.Code, w.Body.String())
		}
	}
	if rec.calls != 0 {
		t.Fatalf("handler ran %d times, want 0", rec.calls)
	}
}

// A mount that resolves no Campaign never reads the parameter: garbage in it
// must not 400 an import or the SSE relay.
func TestGuard_UnscopedRowIgnoresCampaignParam(t *testing.T) {
	t.Parallel()
	h, rec := scopedMount(t, false)
	if w := serveAuthed(h, "/img/x?campaign=x"); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if rec.calls != 1 || rec.holder != nil {
		t.Fatalf("calls = %d holder = %+v, want the handler reached with no holder", rec.calls, rec.holder)
	}
}

func TestGuard_NoParamIsAmbient(t *testing.T) {
	t.Parallel()
	h, rec := scopedMount(t, true)
	if w := serveAuthed(h, "/img/x"); w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if rec.explicit || rec.holder == nil || rec.holder.Explicit() {
		t.Fatalf("holder = %+v explicit %v, want an ambient holder", rec.holder, rec.explicit)
	}
}
