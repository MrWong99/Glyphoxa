//go:build integration

package storage_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// migrateForJobs migrates up and returns a pool; the job table needs no tenant or
// campaign (its payload carries its own scope), so this skips the campaign seed.
func migrateForJobs(t *testing.T) *storage.Store {
	t.Helper()
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	return storage.New(pool)
}

// eventually polls fn until it returns nil or the deadline elapses, so lease-
// expiry assertions ride the DB clock (a tiny lease + re-claim) instead of local
// clock math.
func eventually(t *testing.T, d time.Duration, fn func() error) {
	t.Helper()
	deadline := time.Now().Add(d)
	var last error
	for time.Now().Before(deadline) {
		if last = fn(); last == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s: %v", d, last)
}

func TestEnqueueThenClaim(t *testing.T) {
	st := migrateForJobs(t)
	ctx := context.Background()

	id, err := st.EnqueueJob(ctx, "test.echo", []byte(`{"n":1}`), 0)
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}

	// A different kind is not claimed.
	if _, err := st.ClaimJob(ctx, []string{"test.other"}, time.Minute); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ClaimJob wrong kind = %v, want ErrNotFound", err)
	}

	j, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
	if err != nil {
		t.Fatalf("ClaimJob: %v", err)
	}
	if j.ID != id {
		t.Errorf("claimed id = %s, want %s", j.ID, id)
	}
	if j.Status != storage.JobRunning {
		t.Errorf("status = %q, want running", j.Status)
	}
	if j.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", j.Attempts)
	}
	if j.MaxAttempts != storage.DefaultJobMaxAttempts {
		t.Errorf("max_attempts = %d, want %d", j.MaxAttempts, storage.DefaultJobMaxAttempts)
	}
	if j.LeasedUntil == nil {
		t.Error("leased_until = nil, want a future lease")
	}
	if string(j.Payload) != `{"n": 1}` && string(j.Payload) != `{"n":1}` {
		t.Errorf("payload = %s, want the enqueued json", j.Payload)
	}

	// Queue now drained: nothing else runnable.
	if _, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ClaimJob drained = %v, want ErrNotFound", err)
	}
}

// TestConcurrentClaimSkipLocked proves FOR UPDATE SKIP LOCKED: two workers
// claiming concurrently against two runnable jobs get two DISTINCT jobs and
// neither blocks on the other's locked candidate.
func TestConcurrentClaimSkipLocked(t *testing.T) {
	st := migrateForJobs(t)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := st.EnqueueJob(ctx, "test.echo", []byte(`{}`), 0); err != nil {
			t.Fatalf("EnqueueJob %d: %v", i, err)
		}
	}

	var wg sync.WaitGroup
	ids := make([]uuid.UUID, 2)
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			j, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
			errs[i], ids[i] = err, j.ID
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent claim %d: %v", i, err)
		}
	}
	if ids[0] == ids[1] {
		t.Fatalf("both workers claimed the same job %s — SKIP LOCKED not isolating", ids[0])
	}
}

// TestLeaseExpiryReclaim: a claimed job whose short lease expires becomes runnable
// again (still below max_attempts) and re-claims as the SAME row with attempts=2.
func TestLeaseExpiryReclaim(t *testing.T) {
	st := migrateForJobs(t)
	ctx := context.Background()

	id, err := st.EnqueueJob(ctx, "test.echo", []byte(`{}`), 5)
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}
	first, err := st.ClaimJob(ctx, []string{"test.echo"}, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("first ClaimJob: %v", err)
	}
	if first.Attempts != 1 {
		t.Fatalf("first attempts = %d, want 1", first.Attempts)
	}

	var second storage.Job
	eventually(t, 2*time.Second, func() error {
		j, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
		if err != nil {
			return err // ErrNotFound until the lease expires
		}
		second = j
		return nil
	})
	if second.ID != id {
		t.Errorf("re-claimed id = %s, want same %s", second.ID, id)
	}
	if second.Attempts != 2 {
		t.Errorf("re-claim attempts = %d, want 2", second.Attempts)
	}
}

// TestSweepExpiredJobs: a running job whose lease expired at max_attempts is
// dead-lettered with a last_error; a below-max expired job is left alone.
func TestSweepExpiredJobs(t *testing.T) {
	st := migrateForJobs(t)
	ctx := context.Background()

	// atMax: max_attempts=1, claimed once (attempts==1==max), lease expires.
	atMax, err := st.EnqueueJob(ctx, "test.echo", []byte(`{}`), 1)
	if err != nil {
		t.Fatalf("EnqueueJob atMax: %v", err)
	}
	// belowMax: max_attempts=5, claimed once (attempts==1<max), lease expires.
	belowMax, err := st.EnqueueJob(ctx, "test.echo", []byte(`{}`), 5)
	if err != nil {
		t.Fatalf("EnqueueJob belowMax: %v", err)
	}
	if _, err := st.ClaimJob(ctx, []string{"test.echo"}, 20*time.Millisecond); err != nil {
		t.Fatalf("claim 1: %v", err)
	}
	if _, err := st.ClaimJob(ctx, []string{"test.echo"}, 20*time.Millisecond); err != nil {
		t.Fatalf("claim 2: %v", err)
	}

	var swept int
	eventually(t, 2*time.Second, func() error {
		n, err := st.SweepExpiredJobs(ctx, []string{"test.echo"})
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("no expired-at-max job swept yet")
		}
		swept = n
		return nil
	})
	if swept != 1 {
		t.Fatalf("swept = %d, want 1", swept)
	}

	// atMax is dead with a recorded error.
	dead, err := st.GetJob(ctx, atMax)
	if err != nil {
		t.Fatalf("GetJob atMax: %v", err)
	}
	if dead.Status != storage.JobDead {
		t.Errorf("atMax status = %q, want dead", dead.Status)
	}
	if dead.LastError == nil || *dead.LastError == "" {
		t.Error("atMax last_error empty, want a swept reason")
	}

	// belowMax was NOT swept — it stays retryable.
	alive, err := st.GetJob(ctx, belowMax)
	if err != nil {
		t.Fatalf("GetJob belowMax: %v", err)
	}
	if alive.Status == storage.JobDead {
		t.Error("belowMax dead, want left retryable")
	}
}

// TestTerminalWritesFencedByClaimGeneration proves the claim-generation fence: a
// stale worker A (lease expired) whose job was reclaimed and completed by worker B
// cannot flip the terminal state back. A's late CompleteJob/RetryJob/MarkJobDead —
// carrying A's attempts snapshot — match no row (ErrNotFound) and leave the job
// exactly as B left it, so a done/dead job never silently re-runs (ADR-0049).
func TestTerminalWritesFencedByClaimGeneration(t *testing.T) {
	st := migrateForJobs(t)
	ctx := context.Background()

	id, err := st.EnqueueJob(ctx, "test.echo", []byte(`{}`), 5)
	if err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}

	// Worker A claims (attempts=1) with a tiny lease, then stalls.
	jobA, err := st.ClaimJob(ctx, []string{"test.echo"}, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("A ClaimJob: %v", err)
	}

	// Lease expires; worker B reclaims (attempts=2) and completes it.
	var jobB storage.Job
	eventually(t, 2*time.Second, func() error {
		j, e := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
		if e != nil {
			return e
		}
		jobB = j
		return nil
	})
	if jobB.Attempts != 2 {
		t.Fatalf("B attempts = %d, want 2", jobB.Attempts)
	}
	if err := st.CompleteJob(ctx, id, jobB.Attempts); err != nil {
		t.Fatalf("B CompleteJob: %v", err)
	}

	// Worker A now finishes and issues its late terminal writes with attempts=1.
	// Every one is fenced out (ErrNotFound) — a superseded claim, not applied.
	if err := st.CompleteJob(ctx, id, jobA.Attempts); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("stale CompleteJob = %v, want ErrNotFound (fenced)", err)
	}
	if err := st.RetryJob(ctx, id, jobA.Attempts, "late boom", time.Now()); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("stale RetryJob = %v, want ErrNotFound (fenced)", err)
	}
	if err := st.MarkJobDead(ctx, id, jobA.Attempts, "late dead"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("stale MarkJobDead = %v, want ErrNotFound (fenced)", err)
	}

	// The job is exactly as B left it: done, attempts=2, and NOT re-runnable.
	final, err := st.GetJob(ctx, id)
	if err != nil {
		t.Fatalf("GetJob final: %v", err)
	}
	if final.Status != storage.JobDone {
		t.Errorf("final status = %q, want done (A's stale writes must not flip it)", final.Status)
	}
	if final.Attempts != 2 {
		t.Errorf("final attempts = %d, want 2", final.Attempts)
	}
	if _, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("job re-claimable after stale writes = %v, want ErrNotFound (no re-run)", err)
	}
}

// TestRetryJobReturnsToPendingWithBackoff exercises RetryJob's happy path
// against Postgres: returning a claimed job to pending with recorded last_error,
// cleared lease, and explicit run_after backoff (#645).
func TestRetryJobReturnsToPendingWithBackoff(t *testing.T) {
	st := migrateForJobs(t)
	ctx := context.Background()

	idA, err := st.EnqueueJob(ctx, "test.echo", []byte(`{"id":"a"}`), 5)
	if err != nil {
		t.Fatalf("EnqueueJob A: %v", err)
	}
	idB, err := st.EnqueueJob(ctx, "test.echo", []byte(`{"id":"b"}`), 5)
	if err != nil {
		t.Fatalf("EnqueueJob B: %v", err)
	}

	claim1, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
	if err != nil {
		t.Fatalf("ClaimJob 1: %v", err)
	}
	claim2, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
	if err != nil {
		t.Fatalf("ClaimJob 2: %v", err)
	}
	// Map claims back to idA / idB deterministically regardless of ordering.
	if claim1.ID != idA {
		idA, idB = claim1.ID, claim2.ID
	}

	futureRun := time.Now().Add(time.Hour)
	if err := st.RetryJob(ctx, idA, 1, "boom", futureRun); err != nil {
		t.Fatalf("RetryJob A: %v", err)
	}
	if err := st.RetryJob(ctx, idB, 1, "boom", time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("RetryJob B: %v", err)
	}

	gotA, err := st.GetJob(ctx, idA)
	if err != nil {
		t.Fatalf("GetJob A: %v", err)
	}
	if gotA.Status != storage.JobPending {
		t.Errorf("job A status = %q, want pending", gotA.Status)
	}
	if gotA.LastError == nil || *gotA.LastError != "boom" {
		t.Errorf("job A last_error = %v, want %q", gotA.LastError, "boom")
	}
	if gotA.LeasedUntil != nil {
		t.Errorf("job A leased_until = %v, want nil", gotA.LeasedUntil)
	}
	if remaining := time.Until(gotA.RunAfter); remaining < 55*time.Minute || remaining > 65*time.Minute {
		t.Errorf("job A run_after in %s, want ~1h", remaining)
	}

	// Only job B is due now; re-claiming bumps Attempts to 2, and queue is then empty.
	reclaimed, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
	if err != nil {
		t.Fatalf("re-ClaimJob B: %v", err)
	}
	if reclaimed.ID != idB {
		t.Errorf("re-claimed id = %s, want B (%s)", reclaimed.ID, idB)
	}
	if reclaimed.Attempts != 2 {
		t.Errorf("re-claimed attempts = %d, want 2", reclaimed.Attempts)
	}
	if _, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("ClaimJob after B claimed = %v, want ErrNotFound (A still backed off)", err)
	}
}

// TestEnqueueJobAtDefersUntilDue exercises EnqueueJobAt's future run_after
// deferral, zero-time immediate fallback with DefaultJobMaxAttempts, and
// becoming claimable once run_after arrives (#645).
func TestEnqueueJobAtDefersUntilDue(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	st := storage.New(pool)
	ctx := context.Background()

	deferredID, err := st.EnqueueJobAt(ctx, "test.echo", nil, 0, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("EnqueueJobAt deferred: %v", err)
	}
	// Deferred job is not claimable yet.
	if _, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ClaimJob with only deferred job = %v, want ErrNotFound", err)
	}
	got, err := st.GetJob(ctx, deferredID)
	if err != nil {
		t.Fatalf("GetJob deferred: %v", err)
	}
	if got.Status != storage.JobPending || got.MaxAttempts != storage.DefaultJobMaxAttempts {
		t.Errorf("deferred job = status %q max_attempts %d, want pending / %d", got.Status, got.MaxAttempts, storage.DefaultJobMaxAttempts)
	}
	if remaining := time.Until(got.RunAfter); remaining < 55*time.Minute || remaining > 65*time.Minute {
		t.Errorf("deferred run_after in %s, want ~1h", remaining)
	}

	// Zero time falls back to immediate run_after and DefaultJobMaxAttempts.
	immID, err := st.EnqueueJobAt(ctx, "test.echo", []byte(`{"imm":true}`), 0, time.Time{})
	if err != nil {
		t.Fatalf("EnqueueJobAt zero time: %v", err)
	}
	claimed, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
	if err != nil {
		t.Fatalf("ClaimJob immediate: %v", err)
	}
	if claimed.ID != immID || claimed.MaxAttempts != storage.DefaultJobMaxAttempts {
		t.Errorf("claimed immediate = (id=%s max=%d), want (id=%s max=%d)",
			claimed.ID, claimed.MaxAttempts, immID, storage.DefaultJobMaxAttempts)
	}

	// Backdating deferred run_after into the past makes it claimable.
	if _, err := pool.Exec(ctx,
		`UPDATE job SET run_after = now() - interval '1 second' WHERE id = $1`, deferredID); err != nil {
		t.Fatalf("backdate run_after: %v", err)
	}
	due, err := st.ClaimJob(ctx, []string{"test.echo"}, time.Minute)
	if err != nil {
		t.Fatalf("ClaimJob after backdate: %v", err)
	}
	if due.ID != deferredID {
		t.Errorf("claimed after backdate = %s, want %s", due.ID, deferredID)
	}
}

// TestCountJobBacklog verifies CountJobBacklog's runnable predicate against
// Postgres: counts due-pending and expired-lease-retryable running jobs, while
// excluding future-pending, fresh-lease running, expired-at-max running, dead,
// done, and unrequested kinds (#645).
func TestCountJobBacklog(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	st := storage.New(pool)
	ctx := context.Background()

	// 1. Due pending -> counted.
	if _, err := st.EnqueueJob(ctx, "test.echo", nil, 5); err != nil {
		t.Fatalf("enqueue due pending: %v", err)
	}
	// 2. Future pending -> NOT counted.
	if _, err := st.EnqueueJobAt(ctx, "test.echo", nil, 5, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("enqueue future pending: %v", err)
	}
	// 3. Running with fresh lease -> NOT counted.
	freshID, err := st.EnqueueJob(ctx, "test.echo", nil, 5)
	if err != nil {
		t.Fatalf("enqueue fresh running: %v", err)
	}
	// 4. Running with expired lease and attempts < max_attempts -> counted.
	expiredRetryableID, err := st.EnqueueJob(ctx, "test.echo", nil, 5)
	if err != nil {
		t.Fatalf("enqueue expired retryable: %v", err)
	}
	// 5. Running with expired lease at max_attempts -> NOT counted.
	expiredAtMaxID, err := st.EnqueueJob(ctx, "test.echo", nil, 1)
	if err != nil {
		t.Fatalf("enqueue expired at max: %v", err)
	}
	// 6. Dead -> NOT counted.
	deadID, err := st.EnqueueJob(ctx, "test.echo", nil, 5)
	if err != nil {
		t.Fatalf("enqueue dead: %v", err)
	}
	// 7. Due pending of a different kind -> excluded unless requested.
	if _, err := st.EnqueueJob(ctx, "test.other", nil, 5); err != nil {
		t.Fatalf("enqueue other kind: %v", err)
	}

	// Move jobs 3..6 directly into their target post-claim states so job 1 stays
	// untouched pending.
	if _, err := pool.Exec(ctx,
		`UPDATE job SET status = 'running', attempts = 1, leased_until = now() + interval '5 minutes' WHERE id = $1`,
		freshID); err != nil {
		t.Fatalf("set fresh running: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE job SET status = 'running', attempts = 1, leased_until = now() - interval '1 second' WHERE id = ANY($1)`,
		[]uuid.UUID{expiredRetryableID, expiredAtMaxID}); err != nil {
		t.Fatalf("set expired running: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE job SET status = 'dead', attempts = 1, last_error = 'fatal', leased_until = NULL WHERE id = $1`,
		deadID); err != nil {
		t.Fatalf("set dead: %v", err)
	}

	counts, err := st.CountJobBacklog(ctx, []string{"test.echo", "test.empty"})
	if err != nil {
		t.Fatalf("CountJobBacklog: %v", err)
	}
	if counts["test.echo"] != 2 {
		t.Errorf("backlog[test.echo] = %d, want 2 (1 due pending + 1 expired-lease retryable running); full map=%v",
			counts["test.echo"], counts)
	}
	if _, present := counts["test.empty"]; present {
		t.Errorf("backlog unexpectedly included empty kind: %v", counts)
	}
	if _, present := counts["test.other"]; present {
		t.Errorf("backlog included unrequested kind test.other: %v", counts)
	}
}

// TestPruneTerminalJobsBefore pins #827 terminal job retention: old 'done' and
// 'dead' rows (updated_at < cutoff) are removed, while recent terminal rows
// and active ('pending'/'running') rows of ANY age are untouched.
func TestPruneTerminalJobsBefore(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	now := time.Now().UTC()
	oldTime := now.Add(-45 * 24 * time.Hour)
	recentTime := now.Add(-5 * 24 * time.Hour)
	cutoff := now.Add(-30 * 24 * time.Hour)

	insert := func(status string, updatedAt time.Time) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx,
			`INSERT INTO job (kind, payload, status, created_at, updated_at)
			 VALUES ('test.prune', '{}', $1, $2, $3) RETURNING id`,
			status, updatedAt, updatedAt).Scan(&id); err != nil {
			t.Fatalf("insert %s job: %v", status, err)
		}
		return id
	}

	oldDone := insert("done", oldTime)
	oldDead := insert("dead", oldTime)
	recentDone := insert("done", recentTime)
	recentDead := insert("dead", recentTime)
	oldPending := insert("pending", oldTime)
	oldRunning := insert("running", oldTime)

	pruned, err := st.PruneTerminalJobsBefore(ctx, cutoff)
	if err != nil {
		t.Fatalf("PruneTerminalJobsBefore: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("PruneTerminalJobsBefore = %d, want 2 (oldDone + oldDead)", pruned)
	}

	// Idempotent second pass removes nothing.
	if again, err := st.PruneTerminalJobsBefore(ctx, cutoff); err != nil || again != 0 {
		t.Fatalf("second PruneTerminalJobsBefore = (%d, %v), want (0, nil)", again, err)
	}

	for _, gone := range []uuid.UUID{oldDone, oldDead} {
		if _, err := st.GetJob(ctx, gone); !errors.Is(err, storage.ErrNotFound) {
			t.Errorf("old terminal job %s still present: err = %v, want ErrNotFound", gone, err)
		}
	}
	for _, kept := range []uuid.UUID{recentDone, recentDead, oldPending, oldRunning} {
		if _, err := st.GetJob(ctx, kept); err != nil {
			t.Errorf("job %s should have been kept, got err = %v", kept, err)
		}
	}
}
