package tool

import (
	"context"
	"sync"
	"testing"
)

func TestRunState_ClaimPerRunCountsPerName(t *testing.T) {
	ctx := withRunState(context.Background())
	for claim := 1; claim <= 2; claim++ {
		if !claimPerRun(ctx, "a", 2) {
			t.Fatalf("claim %d of a cap of 2 must succeed", claim)
		}
	}
	if claimPerRun(ctx, "a", 2) {
		t.Error("the third claim must be refused")
	}
	if !claimPerRun(ctx, "b", 1) {
		t.Error("another name has its own count")
	}
}

func TestRunState_WithRunStateKeepsAnExistingState(t *testing.T) {
	ctx := withRunState(context.Background())
	if !claimPerRun(ctx, "a", 1) {
		t.Fatal("first claim")
	}
	markUntrusted(ctx)
	// RunStream's non-streaming fallback calls Run with the same ctx: the second
	// install must not reset the cap or the taint.
	again := withRunState(ctx)
	if claimPerRun(again, "a", 1) {
		t.Error("re-installing run state reset a spent claim")
	}
	if !runUntrusted(again) {
		t.Error("re-installing run state cleared the taint")
	}
}

func TestRunState_RunsAreIsolated(t *testing.T) {
	a := withRunState(context.Background())
	b := withRunState(context.Background())
	claimPerRun(a, "x", 1)
	markUntrusted(a)
	if !claimPerRun(b, "x", 1) {
		t.Error("a claim in one run was spent in another")
	}
	if runUntrusted(b) {
		t.Error("one run's taint leaked into another")
	}
}

func TestRunState_AbsentStateIsPermissiveAndInert(t *testing.T) {
	ctx := context.Background()
	if !claimPerRun(ctx, "a", 0) {
		t.Error("with no run state there is nothing to count against")
	}
	markUntrusted(ctx) // must not panic
	if runUntrusted(ctx) {
		t.Error("with no run state nothing can be tainted")
	}
}

func TestRunState_ConcurrentClaimsHonourTheCap(t *testing.T) {
	ctx := withRunState(context.Background())
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if claimPerRun(ctx, "a", 3) {
				mu.Lock()
				won++
				mu.Unlock()
			}
			markUntrusted(ctx)
			_ = runUntrusted(ctx)
		}()
	}
	wg.Wait()
	if won != 3 {
		t.Errorf("%d claims won, want exactly 3", won)
	}
}
