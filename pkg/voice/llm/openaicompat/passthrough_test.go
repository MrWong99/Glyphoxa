package openaicompat

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

func TestToolExtraStore_FIFOEviction(t *testing.T) {
	s := newToolExtraStore()
	total := maxToolExtras + 44
	for i := range total {
		id := fmt.Sprintf("call_%d", i)
		payload := json.RawMessage(fmt.Sprintf(`{"google":{"thought_signature":"sig_%d"}}`, i))
		s.put(id, payload)
	}

	if len(s.extras) != maxToolExtras {
		t.Fatalf("len(extras) = %d, want %d", len(s.extras), maxToolExtras)
	}
	if len(s.order) != maxToolExtras {
		t.Fatalf("len(order) = %d, want %d", len(s.order), maxToolExtras)
	}

	evicted := total - maxToolExtras
	for i := range evicted {
		id := fmt.Sprintf("call_%d", i)
		if got := s.get(id); got != nil {
			t.Errorf("evicted key %q still present: %s", id, got)
		}
	}
	for i := evicted; i < total; i++ {
		id := fmt.Sprintf("call_%d", i)
		want := fmt.Sprintf(`{"google":{"thought_signature":"sig_%d"}}`, i)
		if got := string(s.get(id)); got != want {
			t.Errorf("key %q = %s, want %s", id, got, want)
		}
	}
}

func TestToolExtraStore_IgnoresInvalidAndCopies(t *testing.T) {
	var nilStore *toolExtraStore
	nilStore.put("call_1", json.RawMessage(`{"a":1}`))
	if got := nilStore.get("call_1"); got != nil {
		t.Errorf("nil store get = %s, want nil", got)
	}

	s := newToolExtraStore()
	s.put("", json.RawMessage(`{"a":1}`))
	s.put("call_empty", nil)
	s.put("call_null", json.RawMessage(`null`))
	s.put("call_bad", json.RawMessage(`{not json`))
	if len(s.extras) != 0 {
		t.Errorf("expected 0 entries after invalid puts, got %d", len(s.extras))
	}

	orig := json.RawMessage(`{"google":{"thought_signature":"orig"}}`)
	s.put("call_ok", orig)
	orig[0] = 'X' // mutating caller buffer must not corrupt stored value

	got := s.get("call_ok")
	if string(got) != `{"google":{"thought_signature":"orig"}}` {
		t.Fatalf("stored value corrupted by caller mutation: %s", got)
	}
	got[0] = 'Y' // mutating returned copy must not corrupt stored value
	if again := string(s.get("call_ok")); again != `{"google":{"thought_signature":"orig"}}` {
		t.Fatalf("stored value corrupted by getter mutation: %s", again)
	}
}

func TestToolExtraStore_ConcurrentRace(t *testing.T) {
	s := newToolExtraStore()
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 64 {
				id := fmt.Sprintf("w%d_c%d", worker, i)
				raw := json.RawMessage(fmt.Sprintf(`{"google":{"thought_signature":"%s"}}`, id))
				s.put(id, raw)
				_ = s.get(id)
			}
		}(g)
	}
	wg.Wait()
	if len(s.extras) > maxToolExtras {
		t.Fatalf("store exceeded cap: %d > %d", len(s.extras), maxToolExtras)
	}
}
