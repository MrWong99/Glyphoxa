package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type stubQuotaStore struct {
	hasPlan bool
	err     error
}

func (s stubQuotaStore) TenantPlanLimits(context.Context, uuid.UUID) (json.RawMessage, bool, error) {
	return nil, s.hasPlan, s.err
}

func (s stubQuotaStore) TenantResourceUsage(context.Context, uuid.UUID, bool) (limits.Usage, error) {
	return limits.Usage{}, s.err
}

func TestPlanQuota_PlanlessTenantByAdmissionMode(t *testing.T) {
	ctx := context.Background()
	open, err := newPlanQuota(stubQuotaStore{}, auth.AdmissionOpen).For(ctx, uuid.New())
	if err != nil || open != limits.BetaDefaults() {
		t.Fatalf("open, no plan = %+v, %v; want beta defaults", open, err)
	}
	allow, err := newPlanQuota(stubQuotaStore{}, auth.AdmissionAllowlist).For(ctx, uuid.New())
	if err != nil || allow != (limits.Limits{}) {
		t.Fatalf("allowlist, no plan = %+v, %v; want unlimited", allow, err)
	}
}

// The blob store both roots build carries the quota: a quota read failure
// refuses the Put before the pool is touched.
func TestQuotaBlobStore_CarriesTheQuota(t *testing.T) {
	boom := errors.New("db down")
	bs := quotaBlobStore(blob.NewPostgres(nil), newPlanQuota(stubQuotaStore{err: boom}, auth.AdmissionOpen))
	key, err := blob.Key(uuid.New(), "map", uuid.New(), "image")
	if err != nil {
		t.Fatal(err)
	}
	if err := bs.Put(context.Background(), key, "image/png", bytes.NewReader([]byte{1}), 1); !errors.Is(err, boom) {
		t.Fatalf("Put err = %v, want the quota read error", err)
	}
}

// Both process roots (runVoiceWorker and runWeb) wrap their blob store with
// the quota; nothing in main.go builds an unlimited one.
func TestBlobStores_BothRootsCarryTheQuota(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	if n := strings.Count(s, "blob.NewPostgres(pool)"); n != 2 {
		t.Fatalf("main.go builds %d blob stores, want 2 (worker and web)", n)
	}
	wrapped := regexp.MustCompile(`blobStore = quotaBlobStore\(blobStore, newPlanQuota\(store, admission\)\)`)
	if n := len(wrapped.FindAllString(s, -1)); n != 2 {
		t.Fatalf("main.go wraps %d blob stores with the quota, want 2", n)
	}
	// Each root wraps BEFORE it hands the store to the voice deps (the
	// Highlight Saver), or the Saver would hold the unlimited store.
	rest := s
	for root := range 2 {
		at := strings.Index(rest, "blob.NewPostgres(pool)")
		rest = rest[at:]
		wrap := wrapped.FindStringIndex(rest)
		deps := strings.Index(rest, "vd := buildVoiceDeps(")
		if wrap == nil || deps < 0 || wrap[0] > deps {
			t.Fatalf("root %d hands its blob store to buildVoiceDeps before wrapping it with the quota", root)
		}
		rest = rest[deps:]
	}
}

type stubCampaigns struct{ tenant uuid.UUID }

func (s stubCampaigns) GetCampaign(context.Context, uuid.UUID) (storage.Campaign, error) {
	return storage.Campaign{TenantID: s.tenant}, nil
}

func TestGuestLimitFor_ReadsTheCampaignsTenant(t *testing.T) {
	fn := guestLimitFor(stubCampaigns{tenant: uuid.New()}, newPlanQuota(stubQuotaStore{}, auth.AdmissionOpen))
	n, err := fn(context.Background(), uuid.New())
	if err != nil || n != int(limits.BetaDefaults().Guests) {
		t.Fatalf("guest limit = %d, %v; want %d", n, err, limits.BetaDefaults().Guests)
	}
}
