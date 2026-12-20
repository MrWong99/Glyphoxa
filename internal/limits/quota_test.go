package limits_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

func TestParseLimits_AbsentKeyUsesDefault(t *testing.T) {
	def := limits.BetaDefaults()
	got, err := limits.ParseLimits(json.RawMessage(`{"max_nodes": 10}`), def)
	if err != nil {
		t.Fatal(err)
	}
	if got.Nodes != 10 {
		t.Fatalf("max_nodes = %d, want 10", got.Nodes)
	}
	if got.Campaigns != def.Campaigns || got.BlobBytes != def.BlobBytes {
		t.Fatalf("absent keys did not take the default: %+v", got)
	}
	// An empty or null bag is all defaults.
	for _, raw := range []string{``, `null`, `{}`} {
		got, err := limits.ParseLimits(json.RawMessage(raw), def)
		if err != nil || got != def {
			t.Fatalf("ParseLimits(%q) = %+v, %v; want defaults", raw, got, err)
		}
	}
}

func TestParseLimits_ZeroIsUnlimited(t *testing.T) {
	got, err := limits.ParseLimits(json.RawMessage(`{"max_campaigns": 0}`), limits.BetaDefaults())
	if err != nil {
		t.Fatal(err)
	}
	if got.Campaigns != 0 {
		t.Fatalf("max_campaigns = %d, want 0 (unlimited)", got.Campaigns)
	}
}

func TestParseLimits_RejectsNegativeAndFraction(t *testing.T) {
	for _, raw := range []string{
		`{"max_nodes": -1}`,
		`{"max_nodes": 1.5}`,
		`{"max_nodes": "10"}`,
		`{"max_nodes": null}`, // an empty YAML value: not silently unlimited
		`[1]`,
	} {
		if _, err := limits.ParseLimits(json.RawMessage(raw), limits.BetaDefaults()); err == nil {
			t.Errorf("ParseLimits(%s) accepted", raw)
		}
	}
	_, err := limits.ParseLimits(json.RawMessage(`{"max_pins": -3}`), limits.Limits{})
	if err == nil || !contains(err.Error(), "max_pins") {
		t.Fatalf("error %v does not name the key", err)
	}
}

func TestParseLimits_IgnoresUnknownKeys(t *testing.T) {
	got, err := limits.ParseLimits(json.RawMessage(`{"max_dragons": -7, "seats": "x", "max_maps": 2}`), limits.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Maps != 2 {
		t.Fatalf("max_maps = %d", got.Maps)
	}
}

func TestParseLimits_EveryKeyMapsToAField(t *testing.T) {
	for i, r := range limits.Resources() {
		raw := json.RawMessage(`{"` + string(r) + `": ` + itoa(i+1) + `}`)
		got, err := limits.ParseLimits(raw, limits.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		if got.Of(r) != int64(i+1) {
			t.Fatalf("%s did not land in its field: %+v", r, got)
		}
	}
	if n := len(limits.Resources()); n != 13 {
		t.Fatalf("%d known keys, want 13", n)
	}
}

func TestResolve_NoPlanUsesNoPlanLimits(t *testing.T) {
	def := limits.BetaDefaults()
	// Open Admission Mode: a Plan-less Tenant gets the beta defaults.
	got, err := limits.Resolve(nil, false, def, def)
	if err != nil || got != def {
		t.Fatalf("open, no plan = %+v, %v; want beta defaults", got, err)
	}
	// Allowlist mode: no Plan means unlimited.
	got, err = limits.Resolve(nil, false, def, limits.Limits{})
	if err != nil || got != (limits.Limits{}) {
		t.Fatalf("allowlist, no plan = %+v, %v; want unlimited", got, err)
	}
	// With a Plan the bag is read against the defaults.
	got, err = limits.Resolve(json.RawMessage(`{"max_maps": 3}`), true, def, limits.Limits{})
	if err != nil || got.Maps != 3 || got.Nodes != def.Nodes {
		t.Fatalf("plan = %+v, %v", got, err)
	}
}

// fakeQuotaStore is a hand-written [limits.QuotaStore].
type fakeQuotaStore struct {
	raw          json.RawMessage
	hasPlan      bool
	usage        limits.Usage
	err          error
	historyAsked bool
}

func (f *fakeQuotaStore) TenantPlanLimits(context.Context, uuid.UUID) (json.RawMessage, bool, error) {
	return f.raw, f.hasPlan, f.err
}

func (f *fakeQuotaStore) TenantResourceUsage(_ context.Context, _ uuid.UUID, withHistory bool) (limits.Usage, error) {
	f.historyAsked = withHistory
	return f.usage, f.err
}

func TestQuota_CheckAtLimitRefuses(t *testing.T) {
	st := &fakeQuotaStore{raw: json.RawMessage(`{"max_nodes": 5}`), hasPlan: true, usage: limits.Usage{Nodes: 5}}
	q := limits.NewQuota(st, limits.Limits{}, limits.Limits{})
	err := q.Check(context.Background(), uuid.New(), limits.Usage{Nodes: 1})
	var ex *limits.ExceededError
	if !errors.As(err, &ex) || !errors.Is(err, limits.ErrLimitReached) {
		t.Fatalf("err = %v, want ExceededError", err)
	}
	if ex.Resource != limits.MaxNodes || ex.Limit != 5 || ex.Used != 5 {
		t.Fatalf("ExceededError = %+v", ex)
	}
	// One below the cap passes.
	st.usage.Nodes = 4
	if err := q.Check(context.Background(), uuid.New(), limits.Usage{Nodes: 1}); err != nil {
		t.Fatalf("under cap refused: %v", err)
	}
	// A resource the call does not add to is not checked, even when over.
	st.usage = limits.Usage{Nodes: 99}
	if err := q.Check(context.Background(), uuid.New(), limits.Usage{Maps: 1}); err != nil {
		t.Fatalf("unrelated resource refused: %v", err)
	}
	if st.historyAsked {
		t.Fatal("history usage asked for a call that adds none")
	}
	// Unlimited (0) never refuses.
	st.raw = json.RawMessage(`{"max_nodes": 0}`)
	if err := q.Check(context.Background(), uuid.New(), limits.Usage{Nodes: 1}); err != nil {
		t.Fatalf("unlimited refused: %v", err)
	}
}

func TestQuota_HistoryUsageAskedOnlyWhenAdded(t *testing.T) {
	st := &fakeQuotaStore{hasPlan: true}
	q := limits.NewQuota(st, limits.BetaDefaults(), limits.Limits{})
	if err := q.Check(context.Background(), uuid.New(), limits.Usage{HistoryBytes: 10}); err != nil {
		t.Fatal(err)
	}
	if !st.historyAsked {
		t.Fatal("history usage not asked for a History add")
	}
}

func TestQuota_GuestsAndInvitationsEachAgainstMaxGuests(t *testing.T) {
	st := &fakeQuotaStore{raw: json.RawMessage(`{"max_guests": 2}`), hasPlan: true, usage: limits.Usage{Guests: 2, Invitations: 0}}
	q := limits.NewQuota(st, limits.Limits{}, limits.Limits{})
	ctx := context.Background()
	if err := q.Check(ctx, uuid.New(), limits.Usage{Guests: 1}); !errors.Is(err, limits.ErrLimitReached) {
		t.Fatalf("guest at cap: %v", err)
	}
	// Invitations are compared on their own: 2 guests do not block an invitation.
	if err := q.Check(ctx, uuid.New(), limits.Usage{Invitations: 1}); err != nil {
		t.Fatalf("invitation refused by guest count: %v", err)
	}
	st.usage = limits.Usage{Invitations: 2}
	err := q.Check(ctx, uuid.New(), limits.Usage{Invitations: 1})
	var ex *limits.ExceededError
	if !errors.As(err, &ex) || ex.Resource != limits.MaxGuests {
		t.Fatalf("invitation at cap: %v", err)
	}
}

func TestQuota_ReadErrorPropagates(t *testing.T) {
	boom := errors.New("db down")
	q := limits.NewQuota(&fakeQuotaStore{err: boom}, limits.BetaDefaults(), limits.BetaDefaults())
	err := q.Check(context.Background(), uuid.New(), limits.Usage{Nodes: 1})
	if !errors.Is(err, boom) || errors.Is(err, limits.ErrLimitReached) {
		t.Fatalf("err = %v, want the read error", err)
	}
	if _, err := q.For(context.Background(), uuid.New()); !errors.Is(err, boom) {
		t.Fatalf("For err = %v", err)
	}
}

func TestQuota_NilAllows(t *testing.T) {
	var q *limits.Quota
	if err := q.Check(context.Background(), uuid.New(), limits.Usage{Nodes: 1}); err != nil {
		t.Fatal(err)
	}
	ran := false
	if err := q.Guard(context.Background(), uuid.New(), limits.Usage{Nodes: 1}, func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("nil Guard: ran=%v err=%v", ran, err)
	}
	if l, err := q.For(context.Background(), uuid.New()); err != nil || l != (limits.Limits{}) {
		t.Fatalf("nil For = %+v, %v", l, err)
	}
}

func TestExceededError_MessageNamesLimit(t *testing.T) {
	e := &limits.ExceededError{Resource: limits.MaxMaps, Limit: 40, Used: 40}
	if !contains(e.Error(), "40") || !contains(e.Error(), "maps") {
		t.Fatalf("message %q", e.Error())
	}
}

type fakeQuotaMetrics struct{ keys []string }

func (m *fakeQuotaMetrics) PlanLimitRefused(limit string) { m.keys = append(m.keys, limit) }

func TestQuota_WithMetricsRecordsRefusalOnly(t *testing.T) {
	m := &fakeQuotaMetrics{}
	st := &fakeQuotaStore{hasPlan: true, raw: json.RawMessage(`{"max_maps": 1}`), usage: limits.Usage{Maps: 0}}
	q := limits.NewQuota(st, limits.BetaDefaults(), limits.BetaDefaults()).WithMetrics(m)
	ctx := context.Background()

	// Passing check must not increment.
	if err := q.Check(ctx, uuid.New(), limits.Usage{Maps: 1}); err != nil {
		t.Fatalf("passing Check = %v", err)
	}
	if len(m.keys) != 0 {
		t.Fatalf("passing Check recorded %v", m.keys)
	}

	// Refusal records the exact limit key.
	st.usage = limits.Usage{Maps: 1}
	if err := q.Check(ctx, uuid.New(), limits.Usage{Maps: 1}); !errors.Is(err, limits.ErrLimitReached) {
		t.Fatalf("refused Check = %v, want ErrLimitReached", err)
	}
	if len(m.keys) != 1 || m.keys[0] != string(limits.MaxMaps) {
		t.Fatalf("recorded keys = %v, want [%s]", m.keys, limits.MaxMaps)
	}

	// Read error must not increment.
	st.err = errors.New("db down")
	if err := q.Check(ctx, uuid.New(), limits.Usage{Maps: 1}); err == nil {
		t.Fatal("expected read error")
	}
	if len(m.keys) != 1 {
		t.Fatalf("read error recorded %v, want only prior refusal", m.keys)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func itoa(i int) string { return strconv.Itoa(i) }
