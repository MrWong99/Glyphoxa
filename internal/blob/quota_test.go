//go:build integration

package blob_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/limits"
)

func capAt(n int64) func(context.Context, uuid.UUID) (int64, error) {
	return func(context.Context, uuid.UUID) (int64, error) { return n, nil }
}

func put(t *testing.T, s *blob.Postgres, key string, n int) error {
	t.Helper()
	return s.Put(context.Background(), key, "image/png", bytes.NewReader(make([]byte, n)), int64(n))
}

func TestPut_QuotaRefusesOverCap(t *testing.T) {
	base, pool := newStore(t)
	tenant := seedTenant(t, pool, "acme")
	store := base.WithTenantQuota(capAt(100))
	if err := put(t, store, mustKey(t, tenant, uuid.New(), "a.png"), 60); err != nil {
		t.Fatal(err)
	}
	err := put(t, store, mustKey(t, tenant, uuid.New(), "b.png"), 41)
	var ex *limits.ExceededError
	if !errors.As(err, &ex) || ex.Resource != limits.MaxBlobBytes || ex.Limit != 100 || ex.Used != 60 {
		t.Fatalf("over cap err = %v", err)
	}
	if n := countBlobs(t, pool, tenant); n != 1 {
		t.Fatalf("rows = %d, refused Put wrote", n)
	}
	// Exactly at the cap fits.
	if err := put(t, store, mustKey(t, tenant, uuid.New(), "c.png"), 40); err != nil {
		t.Fatalf("at cap: %v", err)
	}
	// Another Tenant is not charged for this one's bytes.
	other := seedTenant(t, pool, "other")
	if err := put(t, store, mustKey(t, other, uuid.New(), "d.png"), 90); err != nil {
		t.Fatalf("other tenant: %v", err)
	}
}

func TestPut_ReplacingSameKeyCountsDelta(t *testing.T) {
	base, pool := newStore(t)
	tenant := seedTenant(t, pool, "acme")
	store := base.WithTenantQuota(capAt(100))
	key := mustKey(t, tenant, uuid.New(), "map.png")
	if err := put(t, store, key, 80); err != nil {
		t.Fatal(err)
	}
	// Replacing the 80-byte blob with 90 bytes needs 90, not 170.
	if err := put(t, store, key, 90); err != nil {
		t.Fatalf("replace: %v", err)
	}
}

func TestPut_ConcurrentPutsCannotOvershoot(t *testing.T) {
	base, pool := newStore(t)
	tenant := seedTenant(t, pool, "acme")
	store := base.WithTenantQuota(capAt(100))
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.Put(context.Background(), mustKey(t, tenant, uuid.New(), "x.png"), "image/png", bytes.NewReader(make([]byte, 30)), 30); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			} else if !errors.Is(err, limits.ErrLimitReached) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok != 3 {
		t.Fatalf("%d Puts of 30 bytes passed a 100-byte cap, want 3", ok)
	}
}

func TestPut_NoQuotaFnUnchanged(t *testing.T) {
	store, pool := newStore(t)
	tenant := seedTenant(t, pool, "acme")
	for i := range 3 {
		if err := put(t, store, mustKey(t, tenant, uuid.New(), "n.png"), 1000*(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	// A zero limit is unlimited.
	if err := put(t, store.WithTenantQuota(capAt(0)), mustKey(t, tenant, uuid.New(), "z.png"), 5000); err != nil {
		t.Fatal(err)
	}
	// A quota read error fails closed.
	boom := errors.New("db down")
	failing := store.WithTenantQuota(func(context.Context, uuid.UUID) (int64, error) { return 0, boom })
	if err := put(t, failing, mustKey(t, tenant, uuid.New(), "f.png"), 1); !errors.Is(err, boom) {
		t.Fatalf("read error = %v", err)
	}
}
