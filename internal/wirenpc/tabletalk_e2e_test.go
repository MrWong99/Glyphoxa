package wirenpc_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// lastTail returns the volatile tail (the trailing system message) of the
// model's n-th request (1-based), or "" when that request has none.
func (p *oneLineLLM) lastTail(t *testing.T, n int) string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.reqs) < n {
		t.Fatalf("model saw %d requests, want at least %d", len(p.reqs), n)
	}
	msgs := p.reqs[n-1].Messages
	if last := msgs[len(msgs)-1]; last.Role == llm.RoleSystem {
		return last.Text
	}
	return ""
}

func (p *oneLineLLM) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reqs)
}

// inOrder reports whether every part occurs in s, each after the one before.
func inOrder(s string, parts ...string) bool {
	for _, p := range parts {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}

// TestTableTalk_EndToEnd runs Table Talk through the REAL session Manager and
// the REAL voice loop from wirenpc.Run down (ring, Conversation, Roster, Cast,
// Replier); only Discord, the model and the synthesizer are faked. Greta hears
// what was said to Bart, what Bart said back, and the table chatter addressed
// to nobody; after a Discord reconnect Bart's fresh Replier still knows what he
// said himself.
func TestTableTalk_EndToEnd(t *testing.T) {
	const (
		u1   = "900000000000000001"
		u2   = "900000000000000002"
		line = "Aye, it is."
	)
	model := &oneLineLLM{line: line}
	cycles := wirenpc.ServeCyclesWithoutDiscord(t, model, &voiceLog{})

	log := slog.New(slog.DiscardHandler)
	processBus := voiceevent.NewBus()
	store := &sessionStore{sessions: map[uuid.UUID]storage.VoiceSession{}}
	run := func(ctx context.Context, cfg wirenpc.Config) error {
		return wirenpc.RunWithNPCsForTest(ctx, cfg, "Bart", "Greta")
	}
	mgr := session.NewManager(store, run, wirenpc.Config{Token: "test-token", Bus: processBus, TableTalk: true}, nil, log, true,
		session.Deps{Registry: session.NewRegistry()})
	t.Cleanup(mgr.Shutdown)

	if _, err := mgr.Start(context.Background(), uuid.New(), uuid.New(), ""); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cycle := cycles.Next(t)

	cycle.Hear(u1, "t1", "Bart, is the cellar open?")
	cycle.Delivered(t, "t1")
	if id, _ := cycle.Routes(u2, "I do not trust him."); id != "" {
		t.Fatalf("the aside routed to %q, want nobody", id)
	}
	cycle.Hear(u2, "t2", "I do not trust him.")
	cycle.Hear(u1, "t3", "Greta, what do you think?")
	eventually(t, "Greta's request", func() bool { return model.count() == 2 })

	greta := model.lastTail(t, 2)
	if !strings.Contains(greta, agent.TableTalkHeading) {
		t.Fatalf("Greta's tail has no Table Talk block:\n%s", greta)
	}
	if !inOrder(greta,
		"> Player / DM: Bart, is the cellar open?",
		"> NPC Bart: "+line,
		"> Player / DM: I do not trust him.") {
		t.Errorf("Greta's tail lacks what the room heard, in order:\n%s", greta)
	}
	if strings.Contains(greta, "Greta, what do you think?") {
		t.Errorf("Greta's tail repeats the utterance she is answering:\n%s", greta)
	}

	// A Discord reconnect rebuilds every Replier with empty history; the
	// session's ring is rebound, so Bart's own delivered line comes back as his.
	cycle.Drop()
	next := cycles.Next(t)
	next.Hear(u1, "t4", "Bart, and now?")
	eventually(t, "Bart's request after the reconnect", func() bool { return model.count() == 3 })
	if bart := model.lastTail(t, 3); !strings.Contains(bart, "> You: "+line) {
		t.Errorf("Bart's tail after the reconnect lacks his own line as You:\n%s", bart)
	}
}
