package presence

import (
	"context"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

// TestRegistry_SlashLimiter: past a Discord user's slash budget (ADR-0069) a
// command gets an ephemeral "slow down", runs no handler, does no Gate read and
// writes no Audit Trail row. Another user is unaffected.
func TestRegistry_SlashLimiter(t *testing.T) {
	sink := make(chanSink, 8)
	reg := testRegistry(testGuild, operatorID)
	reg.SetAudit(sink)
	rate := limits.Rate{PerMinute: 1, Burst: 1}
	reg.SetLimiter(limits.New(limits.DefaultConfig(), time.Now), rate)
	runs := 0
	reg.Register(Command{Path: "glyphoxa ok", Handle: func(_ context.Context, ic *Interaction) error {
		runs++
		return ic.ReplyEphemeral("done")
	}})

	reg.dispatch(context.Background(), "glyphoxa ok", &Interaction{guildID: testGuild, userID: operatorID, resp: &fakeResponder{}})
	nextEvent(t, sink)

	resp := &fakeResponder{}
	reg.dispatch(context.Background(), "glyphoxa ok", &Interaction{guildID: testGuild, userID: operatorID, resp: resp})
	if runs != 1 {
		t.Fatalf("handler ran %d times, want 1", runs)
	}
	if len(resp.replies) != 1 || !resp.replies[0].ephemeral || resp.replies[0].content != slashSlowDown {
		t.Fatalf("over-budget reply = %+v, want one ephemeral %q", resp.replies, slashSlowDown)
	}
	select {
	case e := <-sink:
		t.Fatalf("a rate-limited command was audited: %+v", e)
	case <-time.After(50 * time.Millisecond):
	}

	reg.dispatch(context.Background(), "glyphoxa ok", &Interaction{guildID: testGuild, userID: "333333333333", resp: &fakeResponder{}})
	if runs != 2 {
		t.Fatalf("another user's command was limited by the first user's bucket (runs=%d)", runs)
	}
}
