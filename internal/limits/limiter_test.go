package limits_test

import (
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// fakeClock is a hand-advanced clock for the limiter.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestAllow_BurstThenRefill(t *testing.T) {
	t.Parallel()
	clk := newClock()
	l := limits.New(limits.DefaultConfig(), clk.Now)
	r := limits.Rate{PerMinute: 60, Burst: 3}
	for i := range 3 {
		if ok, _ := l.Allow(limits.ScopeActor, "u:a", r); !ok {
			t.Fatalf("call %d inside the burst was refused", i+1)
		}
	}
	if ok, _ := l.Allow(limits.ScopeActor, "u:a", r); ok {
		t.Fatal("call past the burst was allowed")
	}
	clk.Advance(time.Second) // 60/min = one token per second
	if ok, _ := l.Allow(limits.ScopeActor, "u:a", r); !ok {
		t.Fatal("a refilled token was refused")
	}
	if ok, _ := l.Allow(limits.ScopeActor, "u:a", r); ok {
		t.Fatal("only one token refilled, the second call was allowed")
	}
	// Another key is untouched.
	if ok, _ := l.Allow(limits.ScopeActor, "u:b", r); !ok {
		t.Fatal("a different key shares the first key's bucket")
	}
}

func TestAllow_ScopesAreIsolated(t *testing.T) {
	t.Parallel()
	clk := newClock()
	cfg := limits.DefaultConfig()
	cfg.MaxKeysPerScope = 4
	l := limits.New(cfg, clk.Now)
	r := limits.Rate{PerMinute: 60, Burst: 2}
	// Half-drain one actor bucket.
	if ok, _ := l.Allow(limits.ScopeActor, "u:a", r); !ok {
		t.Fatal("first actor call refused")
	}
	// Flood the IP scope far past its key bound.
	for i := range 100 {
		l.Allow(limits.ScopeIP, string(rune('A'+i)), r)
		l.Allow(limits.ScopeIP, string(rune('A'+i)), r)
	}
	// The actor bucket kept its state: exactly one token left.
	if ok, _ := l.Allow(limits.ScopeActor, "u:a", r); !ok {
		t.Fatal("the IP flood reset or drained the actor bucket")
	}
	if ok, _ := l.Allow(limits.ScopeActor, "u:a", r); ok {
		t.Fatal("the actor bucket was reset by the IP flood")
	}
	// And a new actor key still gets its own bucket.
	if ok, _ := l.Allow(limits.ScopeActor, "u:b", r); !ok {
		t.Fatal("a new actor key landed in an overflow caused by another scope")
	}
}

func TestAllow_AtCapNewKeysShareOverflow_ExistingKeysKeepState(t *testing.T) {
	t.Parallel()
	clk := newClock()
	cfg := limits.DefaultConfig()
	cfg.MaxKeysPerScope = 2
	l := limits.New(cfg, clk.Now)
	r := limits.Rate{PerMinute: 60, Burst: 1}
	if ok, _ := l.Allow(limits.ScopeIP, "k1", r); !ok {
		t.Fatal("k1 refused")
	}
	if ok, _ := l.Allow(limits.ScopeIP, "k2", r); !ok {
		t.Fatal("k2 refused")
	}
	// Scope is full: k3 and k4 share one overflow bucket.
	if ok, _ := l.Allow(limits.ScopeIP, "k3", r); !ok {
		t.Fatal("k3 (first overflow draw) refused")
	}
	if ok, _ := l.Allow(limits.ScopeIP, "k4", r); ok {
		t.Fatal("k4 got a fresh bucket past the key bound")
	}
	// k1 was not evicted: it is still drained.
	if ok, _ := l.Allow(limits.ScopeIP, "k1", r); ok {
		t.Fatal("k1 was evicted and got a fresh bucket")
	}
}

func TestAllow_RetryAfter(t *testing.T) {
	t.Parallel()
	clk := newClock()
	l := limits.New(limits.DefaultConfig(), clk.Now)
	r := limits.Rate{PerMinute: 6, Burst: 1} // one token per 10 s
	l.Allow(limits.ScopeActor, "u:a", r)
	ok, after := l.Allow(limits.ScopeActor, "u:a", r)
	if ok {
		t.Fatal("second call allowed")
	}
	if after < 9*time.Second || after > 10*time.Second {
		t.Fatalf("retryAfter = %v, want ~10s", after)
	}
	clk.Advance(4 * time.Second)
	_, after = l.Allow(limits.ScopeActor, "u:a", r)
	if after < 5*time.Second || after > 6*time.Second {
		t.Fatalf("retryAfter after 4s = %v, want ~6s", after)
	}
}

func TestNilLimiterAllows(t *testing.T) {
	t.Parallel()
	var l *limits.Limiter
	for range 10 {
		if ok, _ := l.Allow(limits.ScopeActor, "u:a", limits.Rate{Burst: 0}); !ok {
			t.Fatal("nil limiter refused")
		}
	}
	l.Refused("read", limits.ScopeActor)
	l.DenialSuppressed()
}

func TestScaled(t *testing.T) {
	t.Parallel()
	c := limits.DefaultConfig().Scaled(2)
	if got := c.Actor[limits.ClassWrite]; got.PerMinute != 120 || got.Burst != 240 {
		t.Fatalf("scaled write = %+v", got)
	}
	if got := limits.DefaultConfig().Scaled(0.01).Actor[limits.ClassImport]; got.Burst != 1 {
		t.Fatalf("a scaled burst fell below 1: %+v", got)
	}
}
