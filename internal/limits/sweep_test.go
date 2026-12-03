package limits

import (
	"testing"
	"time"
)

func TestSweep_DropsIdleKeys(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	l := New(DefaultConfig(), func() time.Time { return now })
	fast := Rate{PerMinute: 600, Burst: 2}
	slow := Rate{PerMinute: 0.1, Burst: 3} // 30 min to refill one token
	l.Allow(ScopeActor, "idle", fast)
	l.Allow(ScopeActor, "busy", fast)
	for range 3 {
		l.Allow(ScopeActor, "drained", slow)
	}
	l.Allow(ScopeActorDaily, "daily", fast)

	now = now.Add(11 * time.Minute)
	l.Allow(ScopeActor, "busy", fast)
	l.sweep()

	keys := func(s Scope) map[string]bool {
		out := map[string]bool{}
		for k := range l.scopes[s].keys {
			out[k.key] = true
		}
		return out
	}
	got := keys(ScopeActor)
	if got["idle"] {
		t.Error("an idle, full bucket was kept")
	}
	if !got["busy"] {
		t.Error("a recently used bucket was dropped")
	}
	if !got["drained"] {
		t.Error("an idle bucket that is not full yet was dropped: dropping it would hand back its burst")
	}
	if !keys(ScopeActorDaily)["daily"] {
		t.Error("a daily bucket was dropped before its 26 h idle TTL")
	}
	now = now.Add(27 * time.Hour)
	l.sweep()
	if keys(ScopeActorDaily)["daily"] {
		t.Error("an idle daily bucket survived 26 h")
	}
}
