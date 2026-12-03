package limits

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

// countingStore reports Nodes = how many writes ran so far.
type countingStore struct{ ran *atomic.Int64 }

func (s countingStore) TenantPlanLimits(context.Context, uuid.UUID) (json.RawMessage, bool, error) {
	return json.RawMessage(`{"max_nodes": 10}`), true, nil
}

func (s countingStore) TenantResourceUsage(context.Context, uuid.UUID, bool) (Usage, error) {
	return Usage{Nodes: 7 + s.ran.Load()}, nil
}

func TestGuard_SerialisesPerTenant(t *testing.T) {
	var ran atomic.Int64
	q := NewQuota(countingStore{&ran}, Limits{}, Limits{})
	tenant := uuid.New()
	var wg sync.WaitGroup
	var refused atomic.Int64
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := q.Guard(context.Background(), tenant, Usage{Nodes: 1}, func() error {
				time.Sleep(time.Millisecond) // widen the race window
				ran.Add(1)
				return nil
			})
			if errors.Is(err, ErrLimitReached) {
				refused.Add(1)
			} else if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ran.Load() != 3 || refused.Load() != 13 {
		t.Fatalf("ran %d, refused %d; want exactly 3 and 13", ran.Load(), refused.Load())
	}
	if n := q.locks.size(); n != 0 {
		t.Fatalf("%d lock entries left behind", n)
	}
}

func TestGuard_DifferentTenantsDoNotBlock(t *testing.T) {
	var ran atomic.Int64
	q := NewQuota(countingStore{&ran}, Limits{}, Limits{})
	a, b := uuid.New(), uuid.New()
	inA := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = q.Guard(context.Background(), a, Usage{}, func() error {
			close(inA)
			<-release
			return nil
		})
	}()
	<-inA
	done := make(chan error, 1)
	go func() { done <- q.Guard(context.Background(), b, Usage{}, func() error { return nil }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("tenant b waited on tenant a's lock")
	}
	close(release)
}

func TestGuard_CtxCancelWhileWaiting(t *testing.T) {
	var ran atomic.Int64
	q := NewQuota(countingStore{&ran}, Limits{}, Limits{})
	tenant := uuid.New()
	inA := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = q.Guard(context.Background(), tenant, Usage{}, func() error {
			close(inA)
			<-release
			return nil
		})
	}()
	<-inA
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	called := false
	err := q.Guard(ctx, tenant, Usage{}, func() error { called = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) || called {
		t.Fatalf("err = %v, called = %v", err, called)
	}
	close(release)
	// After both leave, the entry is gone.
	deadline := time.Now().Add(time.Second)
	for q.locks.size() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if q.locks.size() != 0 {
		t.Fatal("lock entry leaked")
	}
}
