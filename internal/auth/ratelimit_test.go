package auth_test

// Rate Limits inside Policy.Evaluate (ADR-0069 S2): the actor bucket set, the
// one guest bucket set per host Tenant, and the daily mutation buckets.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// rlClock is a hand-advanced clock for the limiter.
type rlClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *rlClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func newRLClock() *rlClock { return &rlClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)} }

// roomy is a config whose buckets never bind unless a test tightens one.
func roomy() limits.Config {
	big := limits.Rate{PerMinute: 6000, Burst: 1000}
	cfg := limits.DefaultConfig()
	for _, c := range limits.Classes() {
		cfg.Actor[c], cfg.Guests[c] = big, big
	}
	cfg.ActorDaily, cfg.GuestsDaily, cfg.Denial = big, big, big
	return cfg
}

// byUserWorkspaces resolves each user to their own workspace.
type byUserWorkspaces map[uuid.UUID]storage.Workspace

func (b byUserWorkspaces) ResolveWorkspace(_ context.Context, u storage.User, _ string) (storage.Workspace, error) {
	if w, ok := b[u.ID]; ok {
		return w, nil
	}
	return storage.Workspace{}, storage.ErrNotFound
}

// rlWorld is one operator and two Campaign Guests of the operator's Tenant.
type rlWorld struct {
	op, guestA, guestB storage.User
	tenant, campaign   uuid.UUID
	policy             *auth.Policy
}

const (
	tokOp     = "token-operator"
	tokGuestA = "token-guest-a"
	tokGuestB = "token-guest-b"
)

func newRLWorld(cfg limits.Config) rlWorld {
	w := rlWorld{op: operator(), guestA: operator(), guestB: operator(), tenant: uuid.New(), campaign: uuid.New()}
	authn := fakeAuthN{users: map[string]storage.User{tokOp: w.op, tokGuestA: w.guestA, tokGuestB: w.guestB}}
	guest := storage.Workspace{TenantID: w.tenant, Guest: true, CampaignID: w.campaign,
		Rights: auth.GuestRightStrings(auth.NormalizeGuestRights(allGuestRights))}
	ws := byUserWorkspaces{
		w.op.ID:     {TenantID: w.tenant},
		w.guestA.ID: guest,
		w.guestB.ID: guest,
	}
	l := limits.New(cfg, newRLClock().Now)
	w.policy = auth.NewPolicy(authn, nil).WithWorkspaces(ws).WithLimits(l, cfg, auth.EdgeConfig{})
	return w
}

func write(token string) auth.Input {
	return auth.Input{SessionToken: token, CSRFCookie: csrfValue, CSRFHeader: csrfValue}
}

var (
	writeCheck = auth.Check{CSRF: true, Tenant: auth.TenantOptional, Guest: auth.GuestAny()}
	readCheck  = auth.Check{Tenant: auth.TenantOptional, Guest: auth.GuestAny()}
)

func TestEvaluate_ActorBucketDeniesWithRetryAfter(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Actor[limits.ClassWrite] = limits.Rate{PerMinute: 6, Burst: 2}
	w := newRLWorld(cfg)
	ctx := context.Background()
	for i := range 2 {
		if v := w.policy.Evaluate(ctx, write(tokOp), writeCheck); v.Deny != auth.DenyNone {
			t.Fatalf("write %d denied: %v", i+1, v.Deny)
		}
	}
	v := w.policy.Evaluate(ctx, write(tokOp), writeCheck)
	if v.Deny != auth.DenyRateLimited {
		t.Fatalf("write past the burst: verdict %v, want DenyRateLimited", v.Deny)
	}
	if v.RetryAfter <= 0 || v.RetryAfter > 10*time.Second {
		t.Fatalf("RetryAfter = %v, want (0, 10s]", v.RetryAfter)
	}
	if v.Deny.Message() != "too many requests, slow down" {
		t.Fatalf("message = %q", v.Deny.Message())
	}
	// Reads draw from their own class.
	if v := w.policy.Evaluate(ctx, auth.Input{SessionToken: tokOp}, readCheck); v.Deny != auth.DenyNone {
		t.Fatalf("a read was refused by the write bucket: %v", v.Deny)
	}
	// An explicit class wins over the CSRF default.
	paid := writeCheck
	paid.Class = limits.ClassPaid
	if v := w.policy.Evaluate(ctx, write(tokOp), paid); v.Deny != auth.DenyNone {
		t.Fatalf("a paid call was refused by the write bucket: %v", v.Deny)
	}
}

func TestEvaluate_GuestsShareOneTenantBucket(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Guests[limits.ClassWrite] = limits.Rate{PerMinute: 6, Burst: 2}
	w := newRLWorld(cfg)
	ctx := context.Background()
	for i := range 2 {
		if v := w.policy.Evaluate(ctx, write(tokGuestA), writeCheck); v.Deny != auth.DenyNone {
			t.Fatalf("guest A write %d denied: %v", i+1, v.Deny)
		}
	}
	if v := w.policy.Evaluate(ctx, write(tokGuestB), writeCheck); v.Deny != auth.DenyRateLimited {
		t.Fatalf("guest B after guest A drained the Tenant's guest bucket: %v, want DenyRateLimited", v.Deny)
	}
	if v := w.policy.Evaluate(ctx, write(tokOp), writeCheck); v.Deny != auth.DenyNone {
		t.Fatalf("the operator was refused by the guests' bucket: %v", v.Deny)
	}
}

func TestEvaluate_OperatorNeverDrawsGuestBucket(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Guests[limits.ClassWrite] = limits.Rate{PerMinute: 6, Burst: 2}
	w := newRLWorld(cfg)
	ctx := context.Background()
	for i := range 10 {
		if v := w.policy.Evaluate(ctx, write(tokOp), writeCheck); v.Deny != auth.DenyNone {
			t.Fatalf("operator write %d denied: %v", i+1, v.Deny)
		}
	}
	for i := range 2 {
		if v := w.policy.Evaluate(ctx, write(tokGuestA), writeCheck); v.Deny != auth.DenyNone {
			t.Fatalf("guest write %d denied after operator traffic: %v", i+1, v.Deny)
		}
	}
}

func TestEvaluate_DailyBucketOnlyOnMutations(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.ActorDaily = limits.Rate{PerMinute: 0, Burst: 2}
	w := newRLWorld(cfg)
	ctx := context.Background()
	for i := range 10 {
		if v := w.policy.Evaluate(ctx, auth.Input{SessionToken: tokOp}, readCheck); v.Deny != auth.DenyNone {
			t.Fatalf("read %d denied: %v", i+1, v.Deny)
		}
	}
	// Every CSRF-checked call is a mutation whatever its class: it is what the
	// Audit Trail records, and the daily bucket bounds those rows (#752 retired
	// the last unmarked read).
	readClassed := writeCheck
	readClassed.Class = limits.ClassRead
	if v := w.policy.Evaluate(ctx, write(tokOp), readClassed); v.Deny != auth.DenyNone {
		t.Fatalf("read-classed mutation denied: %v", v.Deny)
	}
	if v := w.policy.Evaluate(ctx, write(tokOp), writeCheck); v.Deny != auth.DenyNone {
		t.Fatalf("write denied: %v", v.Deny)
	}
	if v := w.policy.Evaluate(ctx, write(tokOp), writeCheck); v.Deny != auth.DenyRateLimited {
		t.Fatalf("write past the daily budget: %v, want DenyRateLimited", v.Deny)
	}

	// The guests' daily bucket is one per Tenant too.
	cfg = roomy()
	cfg.GuestsDaily = limits.Rate{PerMinute: 0, Burst: 1}
	w = newRLWorld(cfg)
	if v := w.policy.Evaluate(ctx, write(tokGuestA), writeCheck); v.Deny != auth.DenyNone {
		t.Fatalf("guest A write denied: %v", v.Deny)
	}
	if v := w.policy.Evaluate(ctx, write(tokGuestB), writeCheck); v.Deny != auth.DenyRateLimited {
		t.Fatalf("guest B past the Tenant's guest daily budget: %v, want DenyRateLimited", v.Deny)
	}
}

func TestEvaluate_RateCheckBeforeGuestDenial(t *testing.T) {
	t.Parallel()
	cfg := roomy()
	cfg.Actor[limits.ClassWrite] = limits.Rate{PerMinute: 6, Burst: 1}
	w := newRLWorld(cfg)
	ctx := context.Background()
	gmOnly := auth.Check{CSRF: true, Tenant: auth.TenantOptional}
	if v := w.policy.Evaluate(ctx, write(tokGuestA), gmOnly); v.Deny != auth.DenyGuest {
		t.Fatalf("first GM-only probe: %v, want DenyGuest", v.Deny)
	}
	if v := w.policy.Evaluate(ctx, write(tokGuestA), gmOnly); v.Deny != auth.DenyRateLimited {
		t.Fatalf("second GM-only probe: %v, want DenyRateLimited (rate check runs before the guest gate)", v.Deny)
	}
	// A failed CSRF check is rate limited too.
	if v := w.policy.Evaluate(ctx, auth.Input{SessionToken: tokGuestA}, gmOnly); v.Deny != auth.DenyRateLimited {
		t.Fatalf("CSRF probe past the bucket: %v, want DenyRateLimited", v.Deny)
	}
}

func TestEvaluate_NoLimiterNeverLimits(t *testing.T) {
	t.Parallel()
	authn := fakeAuthN{users: map[string]storage.User{tokOp: operator()}}
	p := auth.NewPolicy(authn, nil)
	for i := range 500 {
		if v := p.Evaluate(context.Background(), write(tokOp), auth.Check{CSRF: true, Tenant: auth.TenantNone}); v.Deny != auth.DenyNone {
			t.Fatalf("call %d denied without a limiter: %v", i+1, v.Deny)
		}
	}
}
