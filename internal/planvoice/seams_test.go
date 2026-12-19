package planvoice

import (
	"slices"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// These tests pin the two things the Brain has to hand the planning chat
// engine about a call that is open to everyone, over the REAL engine (see
// engine_test.go): that the call is open, as [planchat.VoiceOptions.OpenToAll],
// and that an exchange runs without the Scene tools, as the ctx mark. Each is
// read by the engine and by nothing else, so a Brain that stopped handing one
// over would still pass every test that runs it over a fake engine's record of
// what it was given. Here the effect is asserted where it lands: in the thread
// and in the request the model is sent.

// scenesWithheldLine is how the voice prompt tells the model that this
// exchange has no Scene tools.
const scenesWithheldLine = "are not available for this request"

// An exchange of a call that is open to everyone leaves the thread marked as
// holding other people's speech, and the mark is written before what was heard
// is stored: an unmarked thread never holds that speech, not even for the
// length of one write. It is written once. Whose voice it was does not matter,
// the Game Master's own included; the mark says what kind of call wrote to the
// thread. A call that hears the GM alone leaves the thread unmarked.
func TestBrainOverTheEngine_AnOpenCallMarksTheThreadBeforeItStoresWhatWasHeard(t *testing.T) {
	stored := []string{"append user", "append assistant"}
	for _, tc := range []struct {
		name    string
		open    bool
		speaker string
		marked  bool
	}{
		{name: "a call that hears the GM alone", open: false, speaker: sceneGM, marked: false},
		{name: "an open call, a player is heard", open: true, speaker: scenePlayer, marked: true},
		{name: "an open call, the GM is heard", open: true, speaker: sceneGM, marked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newThreadStore("find_node", "list_scenes", "prepare_scene")
			m := &model{}
			cfg := callConfig(st, engineOver(st, m, nil))
			cfg.OpenToAll = tc.open
			cfg.IsGM = func(id string) bool { return id == sceneGM }
			b := newTestBrain(cfg)

			// The opening line is no exchange: it writes nothing, the mark included.
			b.Greeting(by(tc.speaker))
			if st.thread.OpenCallSpeech || len(st.journal) != 0 {
				t.Fatalf("the greeting wrote to the thread: marked = %v, writes = %q", st.thread.OpenCallSpeech, st.journal)
			}

			if _, err := b.GenerateStream(by(tc.speaker), turn("Who guards the docks?"), nil); err != nil {
				t.Fatalf("first exchange: %v", err)
			}
			want := stored
			if tc.marked {
				want = append([]string{"mark"}, stored...)
			}
			if st.thread.OpenCallSpeech != tc.marked {
				t.Errorf("thread marked as holding open-call speech = %v, want %v", st.thread.OpenCallSpeech, tc.marked)
			}
			if !slices.Equal(st.journal, want) {
				t.Errorf("writes of the first exchange = %q, want %q", st.journal, want)
			}

			if _, err := b.GenerateStream(by(tc.speaker), turn("And at night?"), nil); err != nil {
				t.Fatalf("second exchange: %v", err)
			}
			if want = append(slices.Clone(want), stored...); !slices.Equal(st.journal, want) {
				t.Errorf("writes after the second exchange = %q, want %q", st.journal, want)
			}
		})
	}
}

// userTexts are the user messages of one request to the model, oldest first.
func userTexts(t *testing.T, m *model, n int) []string {
	t.Helper()
	if len(m.reqs) <= n {
		t.Fatalf("the model was asked %d time(s), want request %d", len(m.reqs), n)
	}
	var out []string
	for _, msg := range m.reqs[n].Messages {
		if msg.Role == llm.RoleUser {
			out = append(out, msg.Text)
		}
	}
	return out
}

// In a call open to all, an exchange merged from several things that were said
// is offered the Scene tools only when every one of them was said by the Game
// Master. One fragment of somebody else, whichever came first, takes the tools
// out of the request and puts the line into the prompt that tells the model
// they are missing, so it does not claim a save it cannot make. The verdict is
// the exchange's own: the next one the GM asks alone has the tools again.
func TestBrainOverTheEngine_AnOpenCallOffersTheSceneToolsOnlyWhenTheGMAloneWasMergedIn(t *testing.T) {
	belt := []string{"find_node", "list_scenes", "prepare_scene", "propose_knowledge"}
	withheld := []string{"find_node", "propose_knowledge"}

	st := newThreadStore(belt...)
	m := &model{}
	cfg := callConfig(st, engineOver(st, m, nil))
	cfg.OpenToAll = true
	cfg.IsGM = func(id string) bool { return id == sceneGM }
	tm := newTimers()
	b := settlingBrain(cfg, tm)

	for i, tc := range []struct {
		name string
		// first is cut while it settles and merged into second's exchange.
		first, second string
		scenes        bool
	}{
		{name: "the GM in two breaths", first: sceneGM, second: sceneGM, scenes: true},
		{name: "a player, then the GM", first: scenePlayer, second: sceneGM, scenes: false},
		{name: "the GM, then a player", first: sceneGM, second: scenePlayer, scenes: false},
		{name: "the GM in two breaths again", first: sceneGM, second: sceneGM, scenes: true},
	} {
		cutWhileSettling(t, b, tm, 2*i+1, tc.first, "Prepare the harbour scene.")
		answerSettled(t, b, tm, 2*i+2, tc.second, "Set it at night.")

		if len(m.reqs) != i+1 {
			t.Fatalf("%s: the model was asked %d time(s), want %d: one request per merged exchange", tc.name, len(m.reqs), i+1)
		}
		asked := userTexts(t, m, i)
		if got := asked[len(asked)-1]; got != "Prepare the harbour scene. Set it at night." {
			t.Errorf("%s: the model was asked %q, want both fragments as one question", tc.name, got)
		}
		want := withheld
		if tc.scenes {
			want = belt
		}
		if got := declared(m.reqs[i]); !slices.Equal(got, want) {
			t.Errorf("%s: tools declared = %v, want %v", tc.name, got, want)
		}
		if got := strings.Contains(m.reqs[i].Messages[0].Text, scenesWithheldLine); got == tc.scenes {
			t.Errorf("%s: the prompt says the Scene tools are missing = %v, want %v", tc.name, got, !tc.scenes)
		}
	}
	if !st.thread.OpenCallSpeech {
		t.Error("the open call left its thread unmarked")
	}
}

// A call that hears the GM alone offers the Scene tools for every exchange,
// merged or not, and never tells the model they are missing. The predicate is
// not what decides it there: everyone such a call hears has passed it already,
// so even one that knows nobody takes nothing away.
func TestBrainOverTheEngine_AGMOnlyCallOffersTheSceneToolsForAMergedExchange(t *testing.T) {
	belt := []string{"find_node", "list_scenes", "prepare_scene", "propose_knowledge"}
	st := newThreadStore(belt...)
	m := &model{}
	cfg := callConfig(st, engineOver(st, m, nil))
	cfg.IsGM = func(string) bool { return false }
	tm := newTimers()
	b := settlingBrain(cfg, tm)

	cutWhileSettling(t, b, tm, 1, sceneGM, "Prepare the harbour scene.")
	answerSettled(t, b, tm, 2, "", "Set it at night.")

	if len(m.reqs) != 1 {
		t.Fatalf("the model was asked %d time(s), want once", len(m.reqs))
	}
	if got := declared(m.reqs[0]); !slices.Equal(got, belt) {
		t.Errorf("tools declared in the GM's own call = %v, want the granted belt %v", got, belt)
	}
	if strings.Contains(m.reqs[0].Messages[0].Text, scenesWithheldLine) {
		t.Error("the prompt of the GM's own call says the Scene tools are missing")
	}
	if st.thread.OpenCallSpeech || slices.Contains(st.journal, "mark") {
		t.Errorf("the GM's own call marked its thread: writes = %q", st.journal)
	}
}
