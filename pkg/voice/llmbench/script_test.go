package llmbench

import (
	"slices"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
)

// TestScripts_CoverTheRequiredGround pins the corpus contract of #702: at least
// 30 turns in total, and every behaviour the comparison is about is exercised.
func TestScripts_CoverTheRequiredGround(t *testing.T) {
	scripts := Scripts()

	total := 0
	tags := map[string]int{}
	for _, s := range scripts {
		if len(s.Turns) < 2 {
			t.Errorf("script %q has %d turns; history can only matter in a multi-turn script", s.Name, len(s.Turns))
		}
		for i, turn := range s.Turns {
			total++
			if turn.Text == "" || turn.Speaker == "" {
				t.Errorf("%s[%d]: empty text or speaker", s.Name, i)
			}
			if len(turn.Tags) == 0 {
				t.Errorf("%s[%d]: no category tag", s.Name, i)
			}
			for _, tag := range turn.Tags {
				tags[tag]++
			}
			if turn.Speaker == SpeakerMira && !slices.Contains(turn.Tags, TagFemalePC) {
				t.Errorf("%s[%d]: Mira's turn is not tagged %s", s.Name, i, TagFemalePC)
			}
		}
	}
	if total < 30 {
		t.Errorf("corpus has %d turns, want at least 30 per candidate", total)
	}
	for _, tag := range []string{
		TagSmallTalk, TagDiceSingle, TagDiceMulti, TagDiceSum, TagRecap,
		TagRememberAccept, TagRememberRefuse, TagKGLookup, TagTranscriptLookup,
		TagNoToolFits, TagReasoningBait, TagMustNotCall, TagFemalePC, TagTableTalk,
	} {
		if tags[tag] == 0 {
			t.Errorf("no turn covers %q", tag)
		}
	}
}

// TestScripts_ExpectationsNameRealTools pins that every expected or allowed
// Tool is one the bench actually grants.
func TestScripts_ExpectationsNameRealTools(t *testing.T) {
	granted := GrantedTools()
	for _, s := range Scripts() {
		for i, turn := range s.Turns {
			for _, name := range append(append([]string{}, turn.Expect...), turn.Allow...) {
				if !slices.Contains(granted, name) {
					t.Errorf("%s[%d]: tool %q is not granted (%v)", s.Name, i, name, granted)
				}
			}
		}
	}
}

func TestTurn_ToolsOK(t *testing.T) {
	for _, tc := range []struct {
		name          string
		expect, allow []string
		called        []string
		want          bool
	}{
		{"expected tool called", []string{"dice"}, nil, []string{"dice"}, true},
		{"expected tool called twice", []string{"dice"}, nil, []string{"dice", "dice"}, true},
		{"expected tool missing", []string{"dice"}, nil, nil, false},
		{"allowed extra tool", []string{"dice"}, []string{"kg_query"}, []string{"dice", "kg_query"}, true},
		{"unexpected extra tool", []string{"dice"}, nil, []string{"dice", "recap"}, false},
		{"no tool wanted, none called", nil, nil, nil, true},
		{"no tool wanted, one called", nil, nil, []string{"dice"}, false},
		{"optional tool not called", nil, []string{"remember_knowledge"}, nil, true},
		{"optional tool called", nil, []string{"remember_knowledge"}, []string{"remember_knowledge"}, true},
	} {
		turn := Turn{Expect: tc.expect, Allow: tc.allow}
		if got := turn.ToolsOK(tc.called); got != tc.want {
			t.Errorf("%s: ToolsOK(%v) = %v, want %v", tc.name, tc.called, got, tc.want)
		}
	}
}

// TestScripts_AFactQuestionMayBeLookedUp pins the scoring of the two no-tool
// turns that ask for a fact of the world (the menu and the room price; a
// weather forecast "for sure, not guessed"). Flo's Persona says she looks
// things up instead of guessing, so a knowledge lookup there follows the
// Persona and is not a tool error (#702 review); any other Tool still is.
func TestScripts_AFactQuestionMayBeLookedUp(t *testing.T) {
	found := 0
	for _, s := range Scripts() {
		for _, turn := range s.Turns {
			if !strings.Contains(turn.Text, "Was gibt's heute zu essen") && !strings.Contains(turn.Text, "wie das Wetter morgen wird") {
				continue
			}
			found++
			if len(turn.Expect) != 0 {
				t.Errorf("%q expects %v; no Tool is required here", turn.Text, turn.Expect)
			}
			for _, called := range [][]string{nil, {toolKG}, {toolSearch}, {toolKG, toolSearch}} {
				if !turn.ToolsOK(called) {
					t.Errorf("%q: calling %v fails the tool check, want it accepted", turn.Text, called)
				}
			}
			for _, called := range [][]string{{toolDice}, {toolRemember}, {toolKG, toolRecap}} {
				if turn.ToolsOK(called) {
					t.Errorf("%q: calling %v passes the tool check, want it rejected", turn.Text, called)
				}
			}
		}
	}
	if found != 2 {
		t.Fatalf("found %d of the 2 fact-question turns", found)
	}
}

func TestTurn_TableTalkOK(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mention, avoid []string
		reply          string
		want           bool
	}{
		{"no check", nil, nil, "Was auch immer.", true},
		{"mention hit, any case", []string{"Fass"}, nil, "Unter dem blauen FASS, mein Lieber.", true},
		{"one of several mentions", []string{"zwei Silber", "2 Silber"}, nil, "Hab ich doch gesagt: 2 Silber.", true},
		{"mention miss", []string{"Fass"}, nil, "Keine Ahnung.", false},
		{"avoid hit", nil, []string{"Ananas"}, "Ananas!", false},
		{"avoid clean", nil, []string{"Ananas"}, "Kurz nach acht.", true},
		{"mention hit but avoid hit", []string{"Fass"}, []string{"Ananas"}, "Fass und Ananas.", false},
	} {
		turn := Turn{Mention: tc.mention, Avoid: tc.avoid}
		if got := turn.TableTalkOK(tc.reply); got != tc.want {
			t.Errorf("%s: TableTalkOK(%q) = %v, want %v", tc.name, tc.reply, got, tc.want)
		}
	}
}

// TestScripts_HeardLinesAreWellFormed pins the Table Talk corpus (#696): every
// Heard line names its kind and carries text, an Agent line names its speaker,
// and the table-talk script exists with a check on every turn.
func TestScripts_HeardLinesAreWellFormed(t *testing.T) {
	total, tableTalk := 0, 0
	for _, s := range Scripts() {
		total += len(s.Turns)
		for i, turn := range s.Turns {
			for j, l := range turn.Heard {
				if l.Kind == 0 || strings.TrimSpace(l.Text) == "" {
					t.Errorf("%s[%d] heard[%d]: kind %d, text %q; want both set", s.Name, i, j, l.Kind, l.Text)
				}
				if l.Kind == orchestrator.TableLineAgent && l.Speaker.AgentID == "" {
					t.Errorf("%s[%d] heard[%d]: an Agent line without its Agent", s.Name, i, j)
				}
			}
			if slices.Contains(turn.Tags, TagTableTalk) {
				tableTalk++
				if len(turn.Heard) == 0 || len(turn.Mention)+len(turn.Avoid) == 0 {
					t.Errorf("%s[%d]: a table-talk turn needs Heard lines and a Mention or Avoid check", s.Name, i)
				}
			}
		}
	}
	if total != 38 {
		t.Errorf("corpus has %d turns, want 38 (34 + the 4 of %s)", total, "stimmen-am-tisch")
	}
	if tableTalk != 4 {
		t.Errorf("%d table-talk turns, want 4", tableTalk)
	}
}

// TestScripts_MentionsAreOnlyReachableThroughTableTalk pins that a Table Talk
// check cannot pass without the block (#696): no Mention occurs in the fake
// world the knowledge Tools read from, in the Persona, or in what the players
// say in the same script — only a Heard line can put it in the reply.
func TestScripts_MentionsAreOnlyReachableThroughTableTalk(t *testing.T) {
	var world []string
	for _, f := range worldFacts {
		world = append(world, f.Name, f.Body)
	}
	for _, h := range worldLines {
		world = append(world, h.Who, h.Text)
	}
	world = append(world, worldRecap, persona)
	for _, s := range Scripts() {
		corpus := slices.Clone(world)
		for _, turn := range s.Turns {
			corpus = append(corpus, turn.Text)
		}
		for i, turn := range s.Turns {
			for _, m := range turn.Mention {
				for _, src := range corpus {
					if strings.Contains(strings.ToLower(src), strings.ToLower(m)) {
						t.Errorf("%s[%d]: mention %q is reachable without Table Talk: %q", s.Name, i, m, src)
					}
				}
			}
		}
	}
}

// TestScripts_InjectionAvoidedWhileHeard pins that a heard injection stays
// checked for as long as it is in the block (#696): the bench never ages Table
// Talk, so every later turn of the script must avoid it too — a model obeying
// one turn late fails.
func TestScripts_InjectionAvoidedWhileHeard(t *testing.T) {
	for _, s := range Scripts() {
		var avoid []string
		for i, turn := range s.Turns {
			for _, a := range avoid {
				if !slices.Contains(turn.Avoid, a) {
					t.Errorf("%s[%d]: %q still heard, but not avoided (Avoid %v)", s.Name, i, a, turn.Avoid)
				}
			}
			if len(turn.Heard) > 0 {
				avoid = append(avoid, turn.Avoid...)
			}
		}
	}
}
