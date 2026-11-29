package wirenpc

import (
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

// TestBuildCycle_RosterFollowsTheSessionsStandIns pins the composition
// seam of the connect cycle: the Conversation a cycle serves comes with its
// roster already reconciled to the session's active Stand-ins, and following
// them. Without it a Stand-in is announced in the channel, written to
// the read model, shown live in the web app — and never answers; and nothing
// puts it back after a Discord reconnect, which rebuilds the roster from the
// Agents alone.
func TestBuildCycle_RosterFollowsTheSessionsStandIns(t *testing.T) {
	orig := newLLM
	t.Cleanup(func() { newLLM = orig })
	newLLM = func(string, string) (llm.Provider, error) { return stubLLM{}, nil }

	view := &fixedStandIns{}
	view.set(thorin())
	cfg := Config{
		Bus:        voiceevent.NewBus(),
		CampaignID: uuid.New(),
		StandIns:   view,
		npcs:       []npcSpec{specFor("npc-bart", "Bart", ""), specFor("npc-mira", "Mira", "")},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cycle := func() (*Roster, func()) {
		t.Helper()
		conv, roster, release, err := buildCycle(cfg.Bus, log, cfg, &recordingSynth{}, &fakeCyclePump{}, nil)
		if err != nil {
			t.Fatalf("buildCycle: %v", err)
		}
		if conv == nil || roster == nil {
			t.Fatal("buildCycle returned no Conversation or no Roster")
		}
		return roster, release
	}

	roster, release := cycle()
	// Seeded at cycle start.
	if got := routedFrom(roster, "111", "Thorin, what do you think?"); got != thorinID {
		t.Fatalf("an active Stand-in routed to %q at cycle start, want %q", got, thorinID)
	}
	if got := routedFrom(roster, "111", "Bart, a drink"); got != "npc-bart" {
		t.Errorf("an unmuted NPC routed to %q, want npc-bart", got)
	}

	// Followed for the cycle's lifetime.
	view.set()
	cfg.Bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: thorinID, Name: "Thorin", Active: false})
	if got := routedFrom(roster, "111", "Thorin, what do you think?"); got == thorinID {
		t.Error("a Stand-in that stepped back is still routable")
	}

	// The reconnect: the old cycle is released, a new one builds a fresh roster.
	view.set(thorin())
	release()
	cfg.Bus.Publish(voiceevent.StandInChanged{At: time.Now(), CharacterID: thorinID, Name: "Thorin", Active: true})
	if got := routedFrom(roster, "111", "Thorin, what do you think?"); got == thorinID {
		t.Error("a released cycle's roster still follows the bus")
	}
	second, releaseSecond := cycle()
	defer releaseSecond()
	if second == roster {
		t.Fatal("the second cycle reused the first cycle's roster; the test proves nothing")
	}
	if got := routedFrom(second, "111", "Thorin, what do you think?"); got != thorinID {
		t.Fatalf("after a reconnect the active Stand-in routed to %q, want %q", got, thorinID)
	}
}

// TestRun_ReportsTheRostersRoutingNamesOnce: the session Manager's Stand-in name
// rail checks a Character's name against the names the live Matcher holds, and
// this report is where it learns them.
func TestRun_ReportsTheRostersRoutingNamesOnce(t *testing.T) {
	ctx, served := captureFirstCycle(t)
	var reports [][]string
	var beforeCycle bool
	err := Run(ctx, Config{
		Guild: "1", Channel: "2",
		npcs: []npcSpec{
			{agentID: "flo", name: "Flo", aliases: []string{"Florian", "the Smith"}},
			{agentID: "bart", name: "Bart"},
		},
		OnRosterLoaded: func(names []string) {
			_, cycled := served()
			beforeCycle = !cycled
			reports = append(reports, names)
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if want := [][]string{{"Flo", "Florian", "the Smith", "Bart"}}; !reflect.DeepEqual(reports, want) {
		t.Fatalf("reported names = %q, want %q", reports, want)
	}
	if !beforeCycle {
		t.Error("the names were reported after a cycle was already serving")
	}
}

// TestRun_EnvOnlyPath_ReportsTheHardcodedNPC: the roster Run falls back to is
// reported like a loaded one.
func TestRun_EnvOnlyPath_ReportsTheHardcodedNPC(t *testing.T) {
	ctx, _ := captureFirstCycle(t)
	var got []string
	if err := Run(ctx, Config{Guild: "1", Channel: "2", OnRosterLoaded: func(names []string) { got = names }}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(got) == 0 || got[0] != hardcodedNPC().name {
		t.Errorf("reported names = %q, want them to start with the hardcoded NPC %q", got, hardcodedNPC().name)
	}
}
