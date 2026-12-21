package highlight

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/tape"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
)

func toneFrame(t *testing.T, speaker string, amp int16) audio.Frame {
	t.Helper()
	samples := make([]int16, 480)
	for i := range samples {
		if i%2 == 0 {
			samples[i] = amp
		} else {
			samples[i] = -amp
		}
	}
	f, err := audio.NewFrame(samples, 48000, 10)
	if err != nil {
		t.Fatalf("NewFrame: %v", err)
	}
	return f.WithSpeaker(speaker)
}

// TestFeatureState_PeakToBaselineAndOverlap verifies 1-second windowed
// peak-to-baseline RMS spikes, multi-speaker overlap detection, and resolved
// speaker names (never leaking raw snowflakes when a resolver is provided).
func TestFeatureState_PeakToBaselineAndOverlap(t *testing.T) {
	resolve := func(id string) string {
		switch id {
		case "100100100":
			return "Aldric"
		case "200200200":
			return "Lyra"
		default:
			return ""
		}
	}

	fs := featureState{}
	// Window 1: establish steady conversational baseline (~0.06 RMS) for Aldric.
	for sec := int64(100); sec < 105; sec++ {
		ff := computeFrameFeature(toneFrame(t, "100100100", 2000))
		ff.atSec = sec
		fs.fold(ff, sec)
	}
	w1 := fs.summarize(resolve)
	if w1.HasAudioSpike {
		t.Fatalf("baseline window unexpectedly flagged audio spike:\n%s", w1.Text)
	}
	if strings.Contains(w1.Text, "100100100") {
		t.Fatalf("prompt leaked raw snowflake:\n%s", w1.Text)
	}
	if !strings.Contains(w1.Text, "Aldric: RMS") {
		t.Fatalf("prompt missing resolved speaker name:\n%s", w1.Text)
	}

	// Window 2: mostly quiet speech + one 1-second laugh/shout burst (amp 10000 ≈ 0.305 RMS)
	// with Lyra overlapping in the same second.
	for sec := int64(110); sec < 114; sec++ {
		ff := computeFrameFeature(toneFrame(t, "100100100", 2000))
		ff.atSec = sec
		fs.fold(ff, sec)
	}
	burstA := computeFrameFeature(toneFrame(t, "100100100", 10000))
	burstA.atSec = 114
	fs.fold(burstA, 114)
	burstB := computeFrameFeature(toneFrame(t, "200200200", 8000))
	burstB.atSec = 114
	fs.fold(burstB, 114)

	if !fs.hasExcitementHint() {
		t.Fatal("hasExcitementHint() = false before summarize, want true")
	}
	w2 := fs.summarize(resolve)
	if !w2.HasAudioSpike {
		t.Fatalf("expected HasAudioSpike on 5x peak burst:\n%s", w2.Text)
	}
	if !w2.HasOverlap {
		t.Fatalf("expected HasOverlap when Aldric and Lyra spoke in same second:\n%s", w2.Text)
	}
	if !strings.Contains(w2.Text, "SPIKE") || !strings.Contains(w2.Text, "Multi-speaker overlap") {
		t.Fatalf("summary missing SPIKE/overlap annotations:\n%s", w2.Text)
	}
	if strings.Contains(w2.Text, "100100100") || strings.Contains(w2.Text, "200200200") {
		t.Fatalf("summary leaked raw snowflake IDs:\n%s", w2.Text)
	}
}

// TestDetectorIncludesNPCRepliesAndToolEvents verifies that delivered
// NPC/Butler/Stand-in replies and dice ToolExecuted events appear in the
// classifier prompt (while failed/retracted TTS sentences do NOT), and that
// resolved human speaker names replace raw snowflakes.
func TestDetectorIncludesNPCRepliesAndToolEvents(t *testing.T) {
	bus := voiceevent.NewBus()
	prov := &capturingProvider{resp: `{"score": 8.5, "category": "dramatic_reveal", "title": "The Baron's Betrayal", "excerpt": "I poisoned the king myself.", "reason": "Malakor reveals the betrayal", "start_offset_sec": 18, "end_offset_sec": 2}`}
	sink := &fakeSink{}
	snap := func(from, to time.Time) tape.Snapshot { return tape.Snapshot{From: from, To: to} }

	resolve := func(id string) string {
		if id == "99887766" {
			return "Seraphina"
		}
		return ""
	}
	d, clk, classified := buildDetector(t, bus, prov, snap, sink, allowGate{}, Config{
		ClassifyEvery:  2,
		Bar:            7.0,
		ConfirmWindows: 1,
		Cooldown:       time.Hour,
		Tail:           20 * time.Millisecond,
		SpeakerName:    resolve,
	})

	// Delivered NPC turn.
	bus.Publish(voiceevent.AddressRouted{
		At:     clk.now(),
		TurnID: "turn-1",
		Target: voiceevent.AddressTarget{Name: "Malakor", AgentRole: voiceevent.AgentRoleCharacter},
	})
	bus.Publish(voiceevent.TTSInvoked{At: clk.now(), TurnID: "turn-1", Sentence: "I poisoned the king myself."})
	bus.Publish(voiceevent.FirstAudio{At: clk.now(), TurnID: "turn-1"})
	bus.Publish(voiceevent.TTSInvoked{At: clk.now(), TurnID: "turn-1", Sentence: "THIS RETRACTED LINE MUST NOT APPEAR."})
	bus.Publish(voiceevent.TTSStreamFailed{At: clk.now(), TurnID: "turn-1"})
	bus.Publish(voiceevent.TurnEnded{At: clk.now(), TurnID: "turn-1"})

	// Dice tool result.
	clk.advance(3 * time.Second)
	bus.Publish(voiceevent.ToolExecuted{
		At:        clk.now(),
		AgentName: "Malakor",
		Tool:      "dice",
		Summary:   "rolled 1d20 -> 20 (critical)",
	})

	// Two human reactions.
	clk.advance(5 * time.Second)
	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "99887766", Text: "Wait, you did WHAT?!"})
	<-d.handled
	clk.advance(5 * time.Second)
	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "99887766", Text: "No way, Malakor was the traitor all along!"})
	<-d.handled

	awaitClassifications(t, classified, 1)
	trigs := waitForTriggers(t, sink, 1)

	prompt := prov.userPrompt()
	for _, want := range []string{
		"NPC Malakor: I poisoned the king myself.",
		"[Tool dice by Malakor]: rolled 1d20 -> 20 (critical)",
		"Seraphina: Wait, you did WHAT?!",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "RETRACTED LINE") {
		t.Errorf("prompt included retracted TTS sentence:\n%s", prompt)
	}
	if strings.Contains(prompt, "99887766") {
		t.Errorf("prompt leaked raw Discord snowflake:\n%s", prompt)
	}

	tr := trigs[0]
	if tr.Category != "dramatic_reveal" || tr.Title != "The Baron's Betrayal" {
		t.Errorf("trigger category/title = (%q, %q), want (dramatic_reveal, The Baron's Betrayal)", tr.Category, tr.Title)
	}
	// Offsets: start=18s, end=2s -> duration 16s (>=10s) ending 2s before latest line.
	if got := tr.To.Sub(tr.From); got != 16*time.Second {
		t.Errorf("trimmed clip duration = %v, want 16s (from=%v to=%v)", got, tr.From, tr.To)
	}
}

// TestDetectorSkipsPureFillerStretch verifies smart activity gating: a quiet
// run of single-word filler lines without NPC replies, dice rolls, or audio
// excitement does NOT waste an LLM call.
func TestDetectorSkipsPureFillerStretch(t *testing.T) {
	bus := voiceevent.NewBus()
	prov := &fakeProvider{respJSON: func(int) string { return scoreJSON(1.0) }}
	sink := &fakeSink{}
	d, clk, _ := buildDetector(t, bus, prov, nil, sink, allowGate{}, Config{
		ClassifyEvery:  6,
		Bar:            7.0,
		ConfirmWindows: 1,
	})

	fillers := []string{"yeah", "ok", "mhm", "uh", "sure", "yep"}
	for _, f := range fillers {
		clk.advance(2 * time.Second)
		bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: f})
		<-d.handled
	}
	if got := prov.callCount(); got != 0 {
		t.Fatalf("provider calls = %d on pure filler stretch, want 0", got)
	}
}

// TestDetectorSessionStateSurvivesReconnect verifies that candidate cap,
// cooldown, and spend-gate disarm latch persist across Voice Session reconnect
// cycles when Detectors share one *SessionState (#694).
func TestDetectorSessionStateSurvivesReconnect(t *testing.T) {
	shared := NewSessionState()
	clk := &testClock{t: time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)}
	sink := &fakeSink{}
	prov := &fakeProvider{respJSON: func(int) string { return scoreJSON(9.0) }}

	// Cycle 1: triggers 1 candidate (reaching MaxCandidates=1).
	bus1 := voiceevent.NewBus()
	d1 := newDetector(prov, "", nil, sink, allowGate{}, nil, nil, Config{
		ClassifyEvery:  2,
		Bar:            7.0,
		ConfirmWindows: 1,
		MaxCandidates:  1,
		Cooldown:       120 * time.Second,
		Tail:           10 * time.Millisecond,
		State:          shared,
	})
	d1.now = clk.now
	d1.handled = make(chan struct{}, 1)
	d1.start(bus1)
	bus1.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: "I roll a natural twenty!"})
	<-d1.handled
	clk.advance(time.Second)
	bus1.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u2", Text: "That actually killed the boss!"})
	<-d1.handled
	d1.Close()

	if len(sink.all()) != 1 {
		t.Fatalf("cycle 1 triggers = %d, want 1", len(sink.all()))
	}
	callsAfterCycle1 := prov.callCount()

	// Cycle 2 (after reconnect): shares the same SessionState -> MaxCandidates=1
	// is already reached, so zero additional LLM calls or triggers fire.
	bus2 := voiceevent.NewBus()
	d2 := newDetector(prov, "", nil, sink, allowGate{}, nil, nil, Config{
		ClassifyEvery:  2,
		Bar:            7.0,
		ConfirmWindows: 1,
		MaxCandidates:  1,
		Cooldown:       120 * time.Second,
		Tail:           10 * time.Millisecond,
		State:          shared,
	})
	d2.now = clk.now
	d2.handled = make(chan struct{}, 1)
	d2.start(bus2)
	clk.advance(5 * time.Minute)
	bus2.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: "Another huge dramatic reveal!"})
	<-d2.handled
	clk.advance(time.Second)
	bus2.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u2", Text: "Everyone cheers loudly!"})
	<-d2.handled
	d2.Close()

	if prov.callCount() != callsAfterCycle1 {
		t.Fatalf("cycle 2 made %d extra LLM calls despite MaxCandidates reached in cycle 1", prov.callCount()-callsAfterCycle1)
	}
	if len(sink.all()) != 1 {
		t.Fatalf("total triggers across reconnect = %d, want 1", len(sink.all()))
	}
}

// rubricEvalProvider is a deterministic offline TTRPG-calibrated fixture
// evaluator that inspects the full rendered prompt (transcript + NPC lines +
// dice tools + audio spikes/overlap) so our eval matrix pins mundane vs
// exciting moments end-to-end without network calls.
type rubricEvalProvider struct {
	mu      sync.Mutex
	prompts []string
}

func (p *rubricEvalProvider) Complete(_ context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	var user string
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser {
			user = m.Text
		}
	}
	p.mu.Lock()
	p.prompts = append(p.prompts, user)
	p.mu.Unlock()

	low := strings.ToLower(user)
	resp := map[string]any{
		"score":    2.0,
		"category": "none",
		"title":    "Routine table talk",
		"excerpt":  "checking inventory",
		"reason":   "Mundane bookkeeping and chatter",
	}
	switch {
	case strings.Contains(low, "natural 20") || strings.Contains(low, "[tool dice"):
		resp = map[string]any{
			"score": 9.2, "category": "clutch_roll", "title": "Clutch Nat 20",
			"excerpt": "Natural 20 on the death save!", "reason": "Clutch critical roll saves the party",
			"start_offset_sec": 20.0, "end_offset_sec": 0.0,
		}
	case strings.Contains(low, "multi-speaker overlap") && strings.Contains(low, "duck"):
		resp = map[string]any{
			"score": 8.4, "category": "comedy", "title": "Duck Diplomacy",
			"excerpt": "I seduce the duck.", "reason": "Table erupts in laughter over absurd plan",
			"start_offset_sec": 15.0, "end_offset_sec": 0.0,
		}
	case strings.Contains(low, "npc ") && strings.Contains(low, "traitor"):
		resp = map[string]any{
			"score": 8.8, "category": "dramatic_reveal", "title": "Traitor Unmasked",
			"excerpt": "I was the traitor all along.", "reason": "Major NPC betrayal revealed",
			"start_offset_sec": 25.0, "end_offset_sec": 2.0,
		}
	case strings.Contains(low, "stand-in ") && strings.Contains(low, "crown"):
		resp = map[string]any{
			"score": 8.1, "category": "iconic_npc_line", "title": "Crown Comeback",
			"excerpt": "Keep your crown, it smells like rust.", "reason": "Sharp iconic NPC comeback",
			"start_offset_sec": 14.0, "end_offset_sec": 0.0,
		}
	case strings.Contains(low, "goodbye, brother"):
		resp = map[string]any{
			"score": 8.6, "category": "emotional_beat", "title": "Final Farewell",
			"excerpt": "Goodbye, brother. Hold the bridge.", "reason": "Moving character sacrifice",
			"start_offset_sec": 18.0, "end_offset_sec": 1.0,
		}
	}
	raw, _ := json.Marshal(resp)
	ch := make(chan llm.StreamEvent, 2)
	ch <- llm.StreamEvent{Type: llm.EventText, Text: string(raw)}
	ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "end_turn"}
	close(ch)
	return ch, nil
}

// TestDetectorEvalMatrix verifies mundane table chatter stays below Bar (0
// triggers) while all five TTRPG highlight categories trigger cleanly under
// the calibrated engine defaults (Bar 7.0, ConfirmWindows 1).
func TestDetectorEvalMatrix(t *testing.T) {
	cases := []struct {
		name         string
		setup        func(t *testing.T, bus *voiceevent.Bus, d *Detector, clk *testClock)
		wantTrigger  bool
		wantCategory string
	}{
		{
			name: "mundane rules and shopping chatter stays silent",
			setup: func(t *testing.T, bus *voiceevent.Bus, d *Detector, clk *testClock) {
				lines := []string{
					"Hey can everyone hear my mic okay today?",
					"Yeah you sound fine, let me check how many rations I have left.",
					"Does a short rest restore spell slots for a wizard?",
					"Only with Arcane Recovery once per day, let me buy two torches.",
					"Okay I subtract four copper pieces from my sheet.",
					"Cool, we walk north down the road toward the next village.",
				}
				for _, l := range lines {
					clk.advance(3 * time.Second)
					bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: l})
					<-d.handled
				}
			},
			wantTrigger: false,
		},
		{
			name: "comedy with overlapping laughter triggers",
			setup: func(t *testing.T, bus *voiceevent.Bus, d *Detector, clk *testClock) {
				tap := d.PCMTap()
				clk.advance(2 * time.Second)
				tap(toneFrame(t, "u1", 10000))
				tap(toneFrame(t, "u2", 9000))
				lines := []string{
					"The majestic warlord glares across the tavern table.",
					"Wait, is there a duck on his shoulder? I seduce the duck.",
					"Hahahaha no you do not, roll persuasion with disadvantage!",
				}
				for _, l := range lines {
					clk.advance(3 * time.Second)
					bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: l})
					<-d.handled
				}
			},
			wantTrigger:  true,
			wantCategory: "comedy",
		},
		{
			name: "clutch dice roll fast-triggers",
			setup: func(t *testing.T, bus *voiceevent.Bus, d *Detector, clk *testClock) {
				bus.Publish(voiceevent.ToolExecuted{
					At:        clk.now(),
					AgentName: "Arbiter",
					Tool:      "dice",
					Summary:   "rolled 1d20 -> 20",
				})
				lines := []string{
					"Everything rides on this final death saving throw.",
					"Natural 20! I pop back up with one hit point!",
					"OH YES! The whole table just exploded!",
				}
				for _, l := range lines {
					clk.advance(3 * time.Second)
					bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u2", Text: l})
					<-d.handled
				}
			},
			wantTrigger:  true,
			wantCategory: "clutch_roll",
		},
		{
			name: "iconic stand-in NPC line triggers",
			setup: func(t *testing.T, bus *voiceevent.Bus, d *Detector, clk *testClock) {
				bus.Publish(voiceevent.AddressRouted{
					At:     clk.now(),
					TurnID: "t-standin",
					Target: voiceevent.AddressTarget{Name: "Vex", AgentRole: voiceevent.AgentRoleStandIn},
				})
				bus.Publish(voiceevent.TTSInvoked{At: clk.now(), TurnID: "t-standin", Sentence: "Keep your crown, it smells like rust and bad decisions."})
				bus.Publish(voiceevent.FirstAudio{At: clk.now(), TurnID: "t-standin"})
				bus.Publish(voiceevent.TurnEnded{At: clk.now(), TurnID: "t-standin"})
				for i := 0; i < 6; i++ {
					clk.advance(2 * time.Second)
					bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: fmt.Sprintf("What a brutal comeback line number %d!", i)})
					<-d.handled
				}
			},
			wantTrigger:  true,
			wantCategory: "iconic_npc_line",
		},
		{
			name: "emotional sacrifice beat triggers",
			setup: func(t *testing.T, bus *voiceevent.Bus, d *Detector, clk *testClock) {
				lines := []string{
					"The portal is collapsing, only one of us can hold the gate.",
					"Take the children and run while you still have time.",
					"No, I am not leaving you behind in the shadowfell!",
					"Goodbye, brother. Hold the bridge until dawn.",
					"I seal the rune from the inside and smile one last time.",
					"Silence falls over the entire room as the gate shuts.",
				}
				for _, l := range lines {
					clk.advance(3 * time.Second)
					bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: l})
					<-d.handled
				}
			},
			wantTrigger:  true,
			wantCategory: "emotional_beat",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus := voiceevent.NewBus()
			prov := &rubricEvalProvider{}
			sink := &fakeSink{}
			snap := func(from, to time.Time) tape.Snapshot { return tape.Snapshot{From: from, To: to} }
			d, clk, _ := buildDetector(t, bus, prov, snap, sink, allowGate{}, Config{
				Tail: 10 * time.Millisecond,
				SpeakerName: func(id string) string {
					if id == "u1" {
						return "Kael"
					}
					return "Mira"
				},
			})
			tc.setup(t, bus, d, clk)
			d.Close()

			trigs := sink.all()
			if tc.wantTrigger {
				if len(trigs) != 1 {
					t.Fatalf("triggers = %d, want 1", len(trigs))
				}
				if trigs[0].Category != tc.wantCategory {
					t.Errorf("category = %q, want %q", trigs[0].Category, tc.wantCategory)
				}
			} else if len(trigs) != 0 {
				t.Fatalf("triggers = %d, want 0 (got %+v)", len(trigs), trigs)
			}
		})
	}
}

func TestClampClipSecondsAndManualTrigger(t *testing.T) {
	if got := ClampClipSeconds(0); got != DefaultClipSeconds {
		t.Errorf("ClampClipSeconds(0) = %d, want %d", got, DefaultClipSeconds)
	}
	if got := ClampClipSeconds(-10); got != DefaultClipSeconds {
		t.Errorf("ClampClipSeconds(-10) = %d, want %d", got, DefaultClipSeconds)
	}
	if got := ClampClipSeconds(5); got != MinClipSeconds {
		t.Errorf("ClampClipSeconds(5) = %d, want %d", got, MinClipSeconds)
	}
	if got := ClampClipSeconds(60); got != 60 {
		t.Errorf("ClampClipSeconds(60) = %d, want 60", got)
	}
	if got := ClampClipSeconds(999); got != MaxClipSeconds {
		t.Errorf("ClampClipSeconds(999) = %d, want %d", got, MaxClipSeconds)
	}

	now := time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC)
	state := NewSessionState()
	state.AddLine(now.Add(-90*time.Second), "u1", "Aldric", "Way too old line")
	state.AddLine(now.Add(-20*time.Second), "u1", "Aldric", "I draw my blade!")
	state.AddLine(now.Add(-5*time.Second), "", "NPC Grimjaw", "Then come and try!")

	snap := tape.Snapshot{
		From: now.Add(-30 * time.Second),
		To:   now,
		Lanes: []tape.LaneSnapshot{
			{LaneID: "u1", Frames: []tape.Frame{{Opus: []byte{1}, At: now.Add(-10 * time.Second)}}},
			{LaneID: tape.AgentLaneID, Frames: []tape.Frame{{Opus: []byte{2}, At: now.Add(-5 * time.Second)}}},
		},
	}
	trig := ManualClipTrigger(now, 30, snap, state)
	if trig.Score != ManualClipScore || trig.Reason != ManualClipReason {
		t.Errorf("manual trigger score/reason = (%v, %q), want (%v, %q)", trig.Score, trig.Reason, ManualClipScore, ManualClipReason)
	}
	if !strings.Contains(trig.Excerpt, "Aldric: I draw my blade!") || !strings.Contains(trig.Excerpt, "NPC Grimjaw: Then come and try!") {
		t.Errorf("excerpt missing recent lines: %q", trig.Excerpt)
	}
	if strings.Contains(trig.Excerpt, "Way too old line") {
		t.Errorf("excerpt included out-of-window line: %q", trig.Excerpt)
	}
	if len(trig.SpeakerIDs) != 1 || trig.SpeakerIDs[0] != "u1" {
		t.Errorf("speaker IDs = %v, want [u1]", trig.SpeakerIDs)
	}
}

// TestDetectorSpeakerIDsComeFromClipAudio pins review blocker #2 (#694,
// ADR-0051): an auto-detected candidate's SpeakerIDs are the consented human
// lanes actually present in the clip's audio, not just the speakers who
// produced an STTFinal. A player who only laughed (audio in the snapshot, no
// transcript line) must appear, or a later consent Revoke
// (TakeSpeakerCandidates, `$2 = ANY(speaker_ids)`) would miss the clip. A
// transcript-only speaker with no audio in the clip must NOT appear, and the
// agent lane is never a Speaker.
func TestDetectorSpeakerIDsComeFromClipAudio(t *testing.T) {
	bus := voiceevent.NewBus()
	prov := &fakeProvider{respJSON: func(int) string { return scoreJSON(9.0) }}
	sink := &fakeSink{}
	snap := func(from, to time.Time) tape.Snapshot {
		return tape.Snapshot{
			From: from,
			To:   to,
			Lanes: []tape.LaneSnapshot{
				// talker: spoke a transcribed line AND has audio in the clip.
				{LaneID: "talker", Frames: []tape.Frame{{Opus: []byte{1}, At: from}}},
				// laugher: audio only — never produced an STTFinal.
				{LaneID: "laugher", Frames: []tape.Frame{{Opus: []byte{2}, At: from}}},
				{LaneID: tape.AgentLaneID, Frames: []tape.Frame{{Opus: []byte{3}, At: from}}},
			},
		}
	}
	d, clk, _ := buildDetector(t, bus, prov, snap, sink, allowGate{}, Config{
		ClassifyEvery: 2, Bar: 7.0, ConfirmWindows: 1, Cooldown: time.Hour, Tail: 10 * time.Millisecond,
	})

	// "ghost" has a transcript line but no audio lane in the clip window.
	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "ghost", Text: "Earlier line, no audio in the clip."})
	<-d.handled
	clk.advance(time.Second)
	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "talker", Text: "I rolled a natural twenty on the dragon!"})
	<-d.handled

	trigs := waitForTriggers(t, sink, 1)
	got := trigs[0].SpeakerIDs
	want := []string{"laugher", "talker"} // sorted lanes from the snapshot
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("SpeakerIDs = %v, want %v (audio lanes, incl. the audio-only laugher, excl. transcript-only ghost and agent)", got, want)
	}
}

// TestDetectorSpeakerIDsFallBackWithoutAudio pins the fallback: when the cut
// holds no audio at all (a dummy snapshot), the transcript-derived set stays.
func TestDetectorSpeakerIDsFallBackWithoutAudio(t *testing.T) {
	bus := voiceevent.NewBus()
	prov := &fakeProvider{respJSON: func(int) string { return scoreJSON(9.0) }}
	sink := &fakeSink{}
	snap := func(from, to time.Time) tape.Snapshot { return tape.Snapshot{From: from, To: to} }
	d, clk, _ := buildDetector(t, bus, prov, snap, sink, allowGate{}, Config{
		ClassifyEvery: 2, Bar: 7.0, ConfirmWindows: 1, Cooldown: time.Hour, Tail: 10 * time.Millisecond,
	})
	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "a", Text: "First epic line here."})
	<-d.handled
	clk.advance(time.Second)
	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "b", Text: "Second epic line here."})
	<-d.handled

	trigs := waitForTriggers(t, sink, 1)
	if got := trigs[0].SpeakerIDs; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("SpeakerIDs = %v, want transcript fallback [a b]", got)
	}
}

// TestDetectorRetractsSentenceFailedAfterFirstAudio pins the relay-parity nit:
// a TTSStreamFailed that arrives after the sentence's FirstAudio (a
// single-sentence turn, or a mid-stream failure) retracts it from the
// delivered set, so a line the table never fully heard never reaches the
// classifier.
func TestDetectorRetractsSentenceFailedAfterFirstAudio(t *testing.T) {
	bus := voiceevent.NewBus()
	prov := &capturingProvider{resp: scoreJSON(1.0)}
	sink := &fakeSink{}
	d, clk, classified := buildDetector(t, bus, prov, nil, sink, allowGate{}, Config{ClassifyEvery: 2})

	bus.Publish(voiceevent.AddressRouted{
		At: clk.now(), TurnID: "t1",
		Target: voiceevent.AddressTarget{Name: "Malakor", AgentRole: voiceevent.AgentRoleCharacter},
	})
	bus.Publish(voiceevent.TTSInvoked{At: clk.now(), TurnID: "t1", Sentence: "CUT OFF MID-STREAM."})
	bus.Publish(voiceevent.FirstAudio{At: clk.now(), TurnID: "t1"})
	bus.Publish(voiceevent.TTSStreamFailed{At: clk.now(), TurnID: "t1"})
	bus.Publish(voiceevent.TurnEnded{At: clk.now(), TurnID: "t1"})

	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: "What did he say?"})
	<-d.handled
	bus.Publish(voiceevent.STTFinal{At: clk.now(), SpeakerID: "u1", Text: "No idea, it cut out."})
	<-d.handled
	awaitClassifications(t, classified, 1)

	if p := prov.userPrompt(); strings.Contains(p, "CUT OFF MID-STREAM") {
		t.Fatalf("prompt included a sentence retracted after FirstAudio:\n%s", p)
	}
}
