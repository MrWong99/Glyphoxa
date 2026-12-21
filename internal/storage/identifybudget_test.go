//go:build integration

package storage_test

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestIdentifyBudget_CrossProcessSharing proves that two separate Store/pool
// instances (modelling two Voice Instances in a fleet) share one per-application
// IDENTIFY token bucket atomically, and concurrent reservations serialize with
// no lost updates (#686).
func TestIdentifyBudget_CrossProcessSharing(t *testing.T) {
	dsn := startPostgres(t)
	poolA := openPool(t, dsn)
	poolB := openPool(t, dsn)
	storeA := storage.New(poolA)
	storeB := storage.New(poolB)
	ctx := context.Background()

	const (
		appID  = "123456789012345678"
		burst  = 4
		refill = 3 * time.Minute
	)

	// Two reservations from process A and two from process B exhaust the shared burst of 4.
	for i := range 2 {
		toks, ts, err := storeA.ReserveIdentifyToken(ctx, appID, burst, refill)
		if err != nil {
			t.Fatalf("process A reserve %d: %v", i+1, err)
		}
		if toks < 0 {
			t.Fatalf("process A reserve %d tokens = %f, want >= 0", i+1, toks)
		}
		if ts.IsZero() {
			t.Fatalf("process A reserve %d returned zero timestamp", i+1)
		}
	}
	for i := range 2 {
		toks, _, err := storeB.ReserveIdentifyToken(ctx, appID, burst, refill)
		if err != nil {
			t.Fatalf("process B reserve %d: %v", i+1, err)
		}
		if toks < 0 {
			t.Fatalf("process B reserve %d tokens = %f, want >= 0", i+1, toks)
		}
	}

	// Fifth reservation (from process A) must now wait ~1 refill interval (~-1 token).
	toks5, _, err := storeA.ReserveIdentifyToken(ctx, appID, burst, refill)
	if err != nil {
		t.Fatalf("process A reserve 5: %v", err)
	}
	if toks5 > -0.95 || toks5 < -1.05 {
		t.Fatalf("5th reservation tokens = %f, want ~-1.0", toks5)
	}

	// Sixth reservation (from process B) queues behind the fifth (~-2 tokens).
	toks6, _, err := storeB.ReserveIdentifyToken(ctx, appID, burst, refill)
	if err != nil {
		t.Fatalf("process B reserve 6: %v", err)
	}
	if toks6 > -1.95 || toks6 < -2.05 {
		t.Fatalf("6th reservation tokens = %f, want ~-2.0", toks6)
	}

	// Concurrent burst contention across both pools on a fresh application:
	// 12 goroutines competing for a burst of 4 must yield exactly 4 immediate
	// (tokens >= 0) and 8 queued (tokens < 0), with the lowest balance ~-8.
	const concurrentApp = "999888777666555444"
	const workers = 12
	results := make([]float64, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		st := storeA
		if i%2 == 1 {
			st = storeB
		}
		wg.Add(1)
		go func(idx int, s *storage.Store) {
			defer wg.Done()
			<-start
			results[idx], _, errs[idx] = s.ReserveIdentifyToken(ctx, concurrentApp, burst, refill)
		}(i, st)
	}
	close(start)
	wg.Wait()

	var immediate int
	minTok := math.Inf(1)
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("concurrent reserve %d: %v", i, errs[i])
		}
		if results[i] >= 0 {
			immediate++
		}
		if results[i] < minTok {
			minTok = results[i]
		}
	}
	if immediate != burst {
		t.Fatalf("concurrent immediate admissions = %d, want %d (results=%v)", immediate, burst, results)
	}
	wantMin := float64(burst - workers)
	if minTok < wantMin-0.05 || minTok > wantMin+0.05 {
		t.Fatalf("lowest token balance after %d concurrent reserves = %f, want ~%f", workers, minTok, wantMin)
	}
}

// TestIdentifyBudget_SurvivesRestart proves that closing a process's pool and
// opening a fresh Store (modelling a pod restart loop) preserves the spent
// bucket instead of refilling the burst, and that a quiet stretch refills up to
// burst without exceeding it (#686).
func TestIdentifyBudget_SurvivesRestart(t *testing.T) {
	dsn := startPostgres(t)
	ctx := context.Background()

	const (
		appID  = "222333444555666777"
		burst  = 4
		refill = 3 * time.Minute
	)

	// Process 1 spends the entire burst and exits (pool closed).
	pool1 := openPool(t, dsn)
	store1 := storage.New(pool1)
	for i := range burst {
		toks, _, err := store1.ReserveIdentifyToken(ctx, appID, burst, refill)
		if err != nil {
			t.Fatalf("boot 1 reserve %d: %v", i+1, err)
		}
		if toks < 0 {
			t.Fatalf("boot 1 reserve %d tokens = %f, want >= 0", i+1, toks)
		}
	}
	pool1.Close()

	// Process 2 boots fresh against the same database: the burst is still empty.
	pool2 := openPool(t, dsn)
	store2 := storage.New(pool2)
	toks, _, err := store2.ReserveIdentifyToken(ctx, appID, burst, refill)
	if err != nil {
		t.Fatalf("boot 2 reserve: %v", err)
	}
	if toks > -0.95 {
		t.Fatalf("boot 2 tokens = %f, want ~-1.0 (restart must not refill the burst)", toks)
	}

	// Simulate 24 quiet hours by backdating updated_at: bucket refills up to burst, never past it.
	if _, err := pool2.Exec(ctx,
		`UPDATE discord_identify_budget SET updated_at = updated_at - interval '24 hours' WHERE app_id = $1`,
		appID,
	); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}
	for i := range burst {
		toks, _, err := store2.ReserveIdentifyToken(ctx, appID, burst, refill)
		if err != nil {
			t.Fatalf("post-refill reserve %d: %v", i+1, err)
		}
		if toks < 0 {
			t.Fatalf("post-refill reserve %d tokens = %f, want >= 0", i+1, toks)
		}
	}
	toksAfter, _, err := store2.ReserveIdentifyToken(ctx, appID, burst, refill)
	if err != nil {
		t.Fatalf("post-refill reserve %d: %v", burst+1, err)
	}
	if toksAfter >= 0 {
		t.Fatalf("tokens after exhausting refilled burst = %f, want < 0 (bucket refilled past burst)", toksAfter)
	}
}

// TestIdentifyBudget_RefundAndIsolation proves RefundIdentifyToken credits one
// token capped at burst, handles absent rows cleanly, isolates separate app IDs,
// and rejects invalid arguments (#686).
func TestIdentifyBudget_RefundAndIsolation(t *testing.T) {
	dsn := startPostgres(t)
	pool := openPool(t, dsn)
	st := storage.New(pool)
	ctx := context.Background()

	const (
		appA   = "100000000000000001"
		appB   = "100000000000000002"
		burst  = 4
		refill = 3 * time.Minute
	)

	// Refunding an absent row is a no-op returning full burst.
	toks, ts, err := st.RefundIdentifyToken(ctx, appA, burst, refill)
	if err != nil {
		t.Fatalf("refund absent row: %v", err)
	}
	if toks != float64(burst) || !ts.IsZero() {
		t.Fatalf("refund absent row = (%f, %v), want (%d, zero)", toks, ts, burst)
	}

	// Exhaust appA's burst; appB stays untouched.
	for range burst {
		if _, _, err := st.ReserveIdentifyToken(ctx, appA, burst, refill); err != nil {
			t.Fatalf("reserve appA: %v", err)
		}
	}
	toksB, _, err := st.ReserveIdentifyToken(ctx, appB, burst, refill)
	if err != nil {
		t.Fatalf("reserve appB: %v", err)
	}
	if toksB < float64(burst-1)-0.05 {
		t.Fatalf("appB tokens = %f, want ~%d (separate app IDs must not share a bucket)", toksB, burst-1)
	}

	// Refund one token on appA: next reservation is admitted immediately.
	refToks, refTS, err := st.RefundIdentifyToken(ctx, appA, burst, refill)
	if err != nil {
		t.Fatalf("refund appA: %v", err)
	}
	if refToks < 0.95 || refToks > 1.05 || refTS.IsZero() {
		t.Fatalf("refund appA = (%f, %v), want (~1.0, non-zero)", refToks, refTS)
	}
	toksA, _, err := st.ReserveIdentifyToken(ctx, appA, burst, refill)
	if err != nil {
		t.Fatalf("reserve appA after refund: %v", err)
	}
	if toksA < -0.05 || toksA > 0.05 {
		t.Fatalf("appA tokens after 1 refund + 1 reserve = %f, want ~0.0", toksA)
	}

	// Refunding repeatedly never pushes tokens above burst.
	for range burst + 3 {
		refToks, _, err = st.RefundIdentifyToken(ctx, appA, burst, refill)
		if err != nil {
			t.Fatalf("repeat refund: %v", err)
		}
		if refToks > float64(burst) {
			t.Fatalf("refund pushed tokens to %f, want <= %d", refToks, burst)
		}
	}

	// Input validation.
	if _, _, err := st.ReserveIdentifyToken(ctx, "", burst, refill); err == nil {
		t.Error("ReserveIdentifyToken with empty appID succeeded, want error")
	}
	if _, _, err := st.ReserveIdentifyToken(ctx, appA, 0, refill); err == nil {
		t.Error("ReserveIdentifyToken with burst=0 succeeded, want error")
	}
	if _, _, err := st.ReserveIdentifyToken(ctx, appA, burst, 0); err == nil {
		t.Error("ReserveIdentifyToken with refill=0 succeeded, want error")
	}
	if _, _, err := st.RefundIdentifyToken(ctx, "", burst, refill); err == nil {
		t.Error("RefundIdentifyToken with empty appID succeeded, want error")
	}
}

// TestMigration00072_IdentifyBudget pins migration 00072's up, constraint,
// rollback, and re-apply behavior (#686).
func TestMigration00072_IdentifyBudget(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 71); err != nil {
		t.Fatalf("migrate up to 00071: %v", err)
	}

	// Before 00072 the table does not exist.
	if _, _, err := st.ReserveIdentifyToken(ctx, "42", 4, 3*time.Minute); err == nil {
		t.Fatal("ReserveIdentifyToken succeeded on a schema without 00072")
	}

	if _, err := provider.UpTo(ctx, 72); err != nil {
		t.Fatalf("apply 00072: %v", err)
	}
	// Empty app_id is rejected by the table CHECK constraint.
	if _, err := pool.Exec(ctx, `INSERT INTO discord_identify_budget (app_id, tokens) VALUES ('', 4)`); err == nil {
		t.Error("discord_identify_budget accepted empty app_id, want CHECK violation")
	}
	if toks, _, err := st.ReserveIdentifyToken(ctx, "42", 4, 3*time.Minute); err != nil || toks < 2.9 {
		t.Fatalf("ReserveIdentifyToken after 00072 = (%f, %v), want (~3.0, nil)", toks, err)
	}

	if _, err := provider.DownTo(ctx, 71); err != nil {
		t.Fatalf("roll 00072 back: %v", err)
	}
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (
		     SELECT 1 FROM information_schema.tables
		      WHERE table_schema = current_schema() AND table_name = 'discord_identify_budget'
		 )`,
	).Scan(&exists); err != nil {
		t.Fatalf("check table existence after down: %v", err)
	}
	if exists {
		t.Error("00072 Down left discord_identify_budget behind")
	}

	if _, err := provider.UpTo(ctx, 72); err != nil {
		t.Fatalf("re-apply 00072: %v", err)
	}
	if toks, _, err := st.ReserveIdentifyToken(ctx, "42", 4, 3*time.Minute); err != nil || toks < 2.9 {
		t.Fatalf("ReserveIdentifyToken after re-apply = (%f, %v), want (~3.0, nil)", toks, err)
	}
}
