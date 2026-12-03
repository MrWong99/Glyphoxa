package limits

import (
	"sync"
	"testing"
)

func TestGate_PerKeyAndTotal(t *testing.T) {
	t.Parallel()
	g := NewGate(2, 3)
	if _, ok := g.Acquire("a"); !ok {
		t.Fatal("first a refused")
	}
	relA2, ok := g.Acquire("a")
	if !ok {
		t.Fatal("second a refused")
	}
	if _, ok := g.Acquire("a"); ok {
		t.Fatal("third a admitted past the per-key bound of 2")
	}
	if _, ok := g.Acquire("b"); !ok {
		t.Fatal("first b refused under the total of 3")
	}
	if _, ok := g.Acquire("c"); ok {
		t.Fatal("c admitted past the total of 3")
	}
	relA2()
	if _, ok := g.Acquire("c"); !ok {
		t.Fatal("c refused after a slot was released")
	}
}

func TestGate_ZeroIsUnbounded(t *testing.T) {
	t.Parallel()
	perKeyOnly := NewGate(1, 0)
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		if _, ok := perKeyOnly.Acquire(k); !ok {
			t.Fatalf("%s refused with no total bound", k)
		}
	}
	totalOnly := NewGate(0, 3)
	for range 3 {
		if _, ok := totalOnly.Acquire("a"); !ok {
			t.Fatal("refused under the total with no per-key bound")
		}
	}
	if _, ok := totalOnly.Acquire("a"); ok {
		t.Fatal("admitted past the total")
	}
}

func TestGate_ReleaseIdempotent(t *testing.T) {
	t.Parallel()
	g := NewGate(1, 1)
	rel, ok := g.Acquire("a")
	if !ok {
		t.Fatal("refused")
	}
	rel()
	rel() // a second release must not free a slot someone else holds
	if _, ok := g.Acquire("a"); !ok {
		t.Fatal("refused after release")
	}
	if _, ok := g.Acquire("b"); ok {
		t.Fatal("a double release freed a second slot")
	}
}

func TestGate_Concurrent(t *testing.T) {
	t.Parallel()
	g := NewGate(0, 5)
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok := g.Acquire("k"); ok {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if admitted != 5 {
		t.Fatalf("admitted %d, want 5", admitted)
	}
}

func TestNilGate(t *testing.T) {
	t.Parallel()
	var g *Gate
	rel, ok := g.Acquire("a")
	if !ok || rel == nil {
		t.Fatal("a nil Gate must admit with a usable release")
	}
	rel()
}
