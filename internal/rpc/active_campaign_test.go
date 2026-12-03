package rpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// countingResolver is an activeCampaignResolver over a fixed campaign set
// that counts every read, so a test pins how many store round trips a
// resolution costs (#692: "resolves 1-3 extra queries").
type countingResolver struct {
	byID     map[uuid.UUID]storage.Campaign
	forUser  storage.Campaign
	recent   storage.Campaign
	inTenant []uuid.UUID // ids GetCampaignInTenant was asked for
	forUserN int
	recentN  int
}

func newCountingResolver(cs ...storage.Campaign) *countingResolver {
	r := &countingResolver{byID: map[uuid.UUID]storage.Campaign{}}
	for _, c := range cs {
		r.byID[c.ID] = c
	}
	return r
}

func (r *countingResolver) GetCampaignInTenant(_ context.Context, tenantID, id uuid.UUID) (storage.Campaign, error) {
	r.inTenant = append(r.inTenant, id)
	c, ok := r.byID[id]
	if !ok || c.TenantID != tenantID {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return c, nil
}

func (r *countingResolver) GetActiveCampaignForUserInTenant(context.Context, uuid.UUID, string) (storage.Campaign, error) {
	r.forUserN++
	if r.forUser.ID == uuid.Nil {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return r.forUser, nil
}

func (r *countingResolver) GetActiveCampaignInTenant(context.Context, uuid.UUID) (storage.Campaign, error) {
	r.recentN++
	if r.recent.ID == uuid.Nil {
		return storage.Campaign{}, storage.ErrNotFound
	}
	return r.recent, nil
}

// scopeFixture is one Tenant with campaigns A (durable + live) and B, and a
// GM request context.
type scopeFixture struct {
	tenant uuid.UUID
	a, b   storage.Campaign
	store  *countingResolver
	liveN  int
	live   func(context.Context) (uuid.UUID, bool)
	ctx    context.Context
}

func newScopeFixture() *scopeFixture {
	f := &scopeFixture{tenant: uuid.New()}
	f.a = storage.Campaign{ID: uuid.New(), TenantID: f.tenant, Name: "A"}
	f.b = storage.Campaign{ID: uuid.New(), TenantID: f.tenant, Name: "B"}
	f.store = newCountingResolver(f.a, f.b)
	f.store.forUser, f.store.recent = f.a, f.a
	f.live = func(context.Context) (uuid.UUID, bool) { f.liveN++; return f.a.ID, true }
	ctx := auth.WithTenant(context.Background(), f.tenant)
	f.ctx = auth.WithUser(ctx, storage.User{ID: uuid.New(), DiscordUserID: "1001"})
	return f
}

// scoped returns the fixture's ctx naming id as its Campaign Scope.
func (f *scopeFixture) scoped(id uuid.UUID) (context.Context, *auth.CampaignScope) {
	s := auth.NewCampaignScope(id)
	return auth.WithCampaignScope(f.ctx, s), s
}

func TestResolve_RequestedBeatsLiveAndDurable(t *testing.T) {
	t.Parallel()
	f := newScopeFixture()
	ctx, _ := f.scoped(f.b.ID)
	c, err := resolveActiveCampaign(ctx, f.live, f.store)
	if err != nil || c.ID != f.b.ID {
		t.Fatalf("resolved %v, %v; want B", c.Name, err)
	}
}

// The explicit path costs exactly ONE store read: no live lookup, no durable
// selection, no most-recent fallback.
func TestResolve_RequestedIsOneStoreRead(t *testing.T) {
	t.Parallel()
	f := newScopeFixture()
	ctx, _ := f.scoped(f.b.ID)
	if _, err := resolveActiveCampaign(ctx, f.live, f.store); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(f.store.inTenant) != 1 || f.liveN != 0 || f.store.forUserN != 0 || f.store.recentN != 0 {
		t.Fatalf("reads: GetCampaignInTenant %d, live %d, forUser %d, recent %d; want 1, 0, 0, 0",
			len(f.store.inTenant), f.liveN, f.store.forUserN, f.store.recentN)
	}
}

func TestResolve_RequestedOtherTenantIsNotFound(t *testing.T) {
	t.Parallel()
	f := newScopeFixture()
	foreign := storage.Campaign{ID: uuid.New(), TenantID: uuid.New()}
	f.store.byID[foreign.ID] = foreign
	ctx, _ := f.scoped(foreign.ID)
	if _, err := resolveActiveCampaign(ctx, f.live, f.store); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// A guest may name only their own Campaign; any other id of the host Tenant
// looks exactly like one that does not exist, and is never read.
func TestResolve_GuestMayNameOnlyOwnCampaign(t *testing.T) {
	t.Parallel()
	f := newScopeFixture()
	f.ctx = auth.WithGuest(f.ctx, auth.GuestScope{CampaignID: f.a.ID})

	ctx, _ := f.scoped(f.b.ID)
	if _, err := resolveActiveCampaign(ctx, f.live, f.store); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("other campaign: err = %v, want ErrNotFound", err)
	}
	if slices.Contains(f.store.inTenant, f.b.ID) {
		t.Fatal("the store was asked for the guest's foreign campaign")
	}

	ctx, _ = f.scoped(f.a.ID)
	if c, err := resolveActiveCampaign(ctx, f.live, f.store); err != nil || c.ID != f.a.ID {
		t.Fatalf("own campaign: %v, %v; want A", c.Name, err)
	}
}

func TestErrCampaignArchived_IsNotFound(t *testing.T) {
	t.Parallel()
	if !errors.Is(errCampaignArchived, storage.ErrNotFound) {
		t.Fatal("errCampaignArchived does not wrap ErrNotFound")
	}
	plain := fmt.Errorf("storage: get campaign: %w", storage.ErrNotFound)
	if errors.Is(plain, errCampaignArchived) {
		t.Fatal("a plain ErrNotFound reads as archived")
	}
}

// campaignFor words an archived scope as FailedPrecondition campaign_archived,
// not NotFound: it tests errCampaignArchived first. A guest pinned to an
// archived Campaign is unchanged (served as before).
func TestCampaignFor_RequestedArchivedIsFailedPrecondition(t *testing.T) {
	t.Parallel()
	f := newScopeFixture()
	now := time.Now()
	f.b.ArchivedAt = &now
	f.store.byID[f.b.ID] = f.b
	src := &activeCampaignSource{live: f.live, store: f.store}

	ctx, _ := f.scoped(f.b.ID)
	_, err := src.campaignFor(ctx, "Test")
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || scopeErrReason(err) != reasonCampaignArchived {
		t.Fatalf("err = %v (reason %q), want FailedPrecondition %s", err, scopeErrReason(err), reasonCampaignArchived)
	}

	missing, _ := f.scoped(uuid.New())
	if _, err := src.campaignFor(missing, "Test"); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("missing scope: err = %v, want NotFound", err)
	}

	f.ctx = auth.WithGuest(f.ctx, auth.GuestScope{CampaignID: f.b.ID})
	gctx, _ := f.scoped(f.b.ID)
	if c, err := src.campaignFor(gctx, "Test"); err != nil || c.ID != f.b.ID {
		t.Fatalf("guest pinned to archived: %v, %v; want B served", c.Name, err)
	}
	if c, err := src.campaignFor(f.ctx, "Test"); err != nil || c.ID != f.b.ID {
		t.Fatalf("guest ambient on archived pin: %v, %v; want B served", c.Name, err)
	}
}

func TestResolve_NotesResolvedCampaign(t *testing.T) {
	t.Parallel()
	f := newScopeFixture()

	ctx, s := f.scoped(f.b.ID)
	if _, err := resolveActiveCampaign(ctx, f.live, f.store); err != nil {
		t.Fatalf("requested: %v", err)
	}
	if got, ok := s.Resolved(); !ok || got != f.b.ID {
		t.Fatalf("requested: Resolved = %v, %v; want B", got, ok)
	}

	ctx, s = f.scoped(uuid.Nil)
	if _, err := resolveActiveCampaign(ctx, f.live, f.store); err != nil {
		t.Fatalf("ambient: %v", err)
	}
	if got, ok := s.Resolved(); !ok || got != f.a.ID {
		t.Fatalf("ambient: Resolved = %v, %v; want A (live)", got, ok)
	}
}

// scopeErrReason reads the machine-readable refusal reason off err.
func scopeErrReason(err error) string {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return ""
	}
	return ce.Meta().Get(errorReasonHeader)
}
