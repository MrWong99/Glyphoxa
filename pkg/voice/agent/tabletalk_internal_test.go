package agent

import (
	"fmt"
	"strings"
	"testing"
)

// TestTableTalk_RoutesPrunedWithHistory: the TurnID index follows the history
// window, so a long session does not grow it without bound.
func TestTableTalk_RoutesPrunedWithHistory(t *testing.T) {
	r := NewReplier(Config{Engine: nopEngine{}, Synthesizer: nopSynth{}, HistoryTurns: 2})
	for i := range 50 {
		r.appendUser(fmt.Sprintf("U%d", i), "question")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.routes) > len(r.history) {
		t.Fatalf("routes holds %d ids for %d history messages, want at most one per message", len(r.routes), len(r.history))
	}
	for i, turn := range r.turnOf {
		if r.routes[turn] == "" {
			t.Errorf("history[%d] (turn %d) lost its TurnID", i, turn)
		}
	}
}

// TestStripAudioTags pins which bracket spans count as tags.
func TestStripAudioTags(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"[laughs] Aye.", "Aye."},
		{"Aye [whispers] lad", "Aye lad"},
		{"[warmly, softly] Hello.", "Hello."},
		{"[sighs] [coughs]", ""},
		{"An [unclosed bracket", "An [unclosed bracket"},
		{"Empty [] stays.", "Empty [] stays."},
		{"Nested [[x]] keeps outer.", "Nested [ ] keeps outer."},
		{"Too long [" + strings.Repeat("a", 41) + "] stays.", "Too long [" + strings.Repeat("a", 41) + "] stays."},
		{"Split [a\nb] stays.", "Split [a b] stays."},
	} {
		if got := stripAudioTags(tc.in); got != tc.want {
			t.Errorf("stripAudioTags(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
