package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// max_guests at redemption (ADR-0069 S3): the callback asks the host
// Tenant's limit for the link's Campaign and hands it to the redemption.
func TestOAuthCallback_CampaignJoin_GuestLimit(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	var asked uuid.UUID
	limit := func(_ context.Context, id uuid.UUID) (int, error) { asked = id; return 25, nil }

	gs := &fakeGuests{
		kinds:     map[string]string{campaignToken: storage.InvitationCampaign},
		campaigns: map[string]uuid.UUID{campaignToken: campaignID},
		redeemErr: storage.ErrGuestLimit,
	}
	adm := guestAdmission(auth.AdmissionOpen, &fakeSignup{created: true}, &fakeAccess{}, gs)
	adm.GuestLimit = limit
	store := &fakeOAuthStore{}
	rec := accessRound{du: invitee, aup: true, join: campaignToken}.run(t, adm, store)

	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login?error=guest_limit" {
		t.Fatalf("status = %d, Location = %q; want the guest_limit login error", rec.Code, rec.Header().Get("Location"))
	}
	if asked != campaignID {
		t.Errorf("limit asked for campaign %s, want %s", asked, campaignID)
	}
	if len(gs.redemptions) != 1 || gs.redemptions[0].MaxGuests != 25 {
		t.Fatalf("redemptions = %+v, want MaxGuests 25", gs.redemptions)
	}
	assertNoSession(t, rec)
	if store.createCalls != 0 {
		t.Error("a session was minted for a refused join")
	}
}

type fakeQuotaMetrics struct{ keys []string }

func (m *fakeQuotaMetrics) PlanLimitRefused(limit string) { m.keys = append(m.keys, limit) }

func TestOAuthCallback_CampaignJoin_GuestLimitRecordsMetric(t *testing.T) {
	t.Parallel()
	gs := &fakeGuests{
		kinds:     map[string]string{campaignToken: storage.InvitationCampaign},
		campaigns: map[string]uuid.UUID{campaignToken: uuid.New()},
		redeemErr: storage.ErrGuestLimit,
	}
	adm := guestAdmission(auth.AdmissionOpen, &fakeSignup{created: true}, &fakeAccess{}, gs)
	adm.GuestLimit = func(context.Context, uuid.UUID) (int, error) { return 25, nil }
	m := &fakeQuotaMetrics{}
	o := auth.NewOAuth(&fakeOAuthStore{}, &fakeDiscord{user: invitee}, "/", adm, auth.EdgeConfig{}, nil)
	o.SetQuotaMetrics(m)
	form := url.Values{"code": {"the-code"}, "state": {"st-1"}}
	req := httptest.NewRequest(http.MethodGet, "/auth/discord/callback?"+form.Encode(), nil)
	req.AddCookie(&http.Cookie{Name: "glyphoxa_oauth_state", Value: "st-1.aup"})
	req.AddCookie(&http.Cookie{Name: "glyphoxa_join", Value: campaignToken})
	rec := httptest.NewRecorder()
	o.Callback(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/login?error=guest_limit" {
		t.Fatalf("status = %d, Location = %q", rec.Code, rec.Header().Get("Location"))
	}
	if len(m.keys) != 1 || m.keys[0] != string(limits.MaxGuests) {
		t.Fatalf("recorded keys = %v, want [%s]", m.keys, limits.MaxGuests)
	}
}

func TestOAuthCallback_CampaignJoin_GuestLimitReadFails(t *testing.T) {
	t.Parallel()
	gs := &fakeGuests{
		kinds:     map[string]string{campaignToken: storage.InvitationCampaign},
		campaigns: map[string]uuid.UUID{campaignToken: uuid.New()},
	}
	adm := guestAdmission(auth.AdmissionOpen, &fakeSignup{created: true}, &fakeAccess{}, gs)
	adm.GuestLimit = func(context.Context, uuid.UUID) (int, error) { return 0, errors.New("db down") }
	rec := accessRound{du: invitee, aup: true, join: campaignToken}.run(t, adm, &fakeOAuthStore{})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (fail closed)", rec.Code)
	}
	if len(gs.redemptions) != 0 {
		t.Error("redeemed without a guest limit")
	}
}
