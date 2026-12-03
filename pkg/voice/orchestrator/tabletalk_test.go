package orchestrator_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MrWong99/Glyphoxa/pkg/voice/orchestrator"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voiceevent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/voicetest"
)

// boundTalk builds a Table Talk ring with cfg, binds it to a fresh harness bus
// and returns both.
func boundTalk(t *testing.T, cfg orchestrator.TableTalkConfig) (*orchestrator.TableTalk, *voicetest.Harness) {
	t.Helper()
	h := voicetest.New(t)
	talk := orchestrator.NewTableTalk(cfg)
	t.Cleanup(talk.Bind(t.Context(), h.Bus))
	return talk, h
}

// TestTableTalk_HumanFinal_Recorded: one non-empty STTFinal is one Human line
// carrying the utterance's turn, speaker, time and text.
func TestTableTalk_HumanFinal_Recorded(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	at := time.Now()
	h.Bus.Publish(voiceevent.STTFinal{At: at, Text: "The door is locked.", TurnID: "T1", SpeakerID: "u-mira"})

	got := talk.Recent()
	if len(got) != 1 {
		t.Fatalf("Recent() = %d lines, want 1: %+v", len(got), got)
	}
	l := got[0]
	if l.Kind != orchestrator.TableLineHuman || l.TurnID != "T1" || l.SpeakerID != "u-mira" ||
		l.Text != "The door is locked." || !l.At.Equal(at) {
		t.Fatalf("line = %+v, want Human T1 u-mira %q at %v", l, "The door is locked.", at)
	}
}

// TestTableTalk_EmptyFinal_Ignored: a blank final is not speech the room heard.
func TestTableTalk_EmptyFinal_Ignored(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "", TurnID: "T1"})
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "  \n\t", TurnID: "T2"})

	if got := talk.Recent(); len(got) != 0 {
		t.Fatalf("Recent() = %+v, want no lines for empty finals", got)
	}
}

var greta = voiceevent.AddressTarget{AgentID: "a-greta", AgentRole: voiceevent.AgentRoleCharacter, Name: "Greta"}

// TestTableTalk_AgentSentence_OnlyAfterFirstAudio: an invoked sentence is not
// heard until its first audio reaches the pump (ADR-0012 delivered-only).
func TestTableTalk_AgentSentence_OnlyAfterFirstAudio(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Text: "Greta?", Target: greta, TurnID: "T1"})
	h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: "Aye, lad.", TurnID: "T1"})

	if got := talk.Recent(); len(got) != 0 {
		t.Fatalf("Recent() before FirstAudio = %+v, want nothing", got)
	}

	at := time.Now()
	h.Bus.Publish(voiceevent.FirstAudio{At: at, TurnID: "T1"})
	got := talk.Recent()
	if len(got) != 1 {
		t.Fatalf("Recent() after FirstAudio = %+v, want one Agent line", got)
	}
	l := got[0]
	if l.Kind != orchestrator.TableLineAgent || l.TurnID != "T1" || l.Speaker != greta || l.Text != "Aye, lad." || !l.At.Equal(at) {
		t.Fatalf("line = %+v, want Agent T1 Greta %q at %v", l, "Aye, lad.", at)
	}
}

// speak publishes one sentence of turn and its first audio.
func speak(h *voicetest.Harness, turn, sentence string) {
	h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: sentence, TurnID: turn})
	h.Bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: turn})
}

// texts returns the Text of every line.
func texts(lines []orchestrator.TableLine) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.Text
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestTableTalk_AgentTurn_CoalescesSentencesInPlace: a turn's delivered
// sentences grow ONE line, which keeps its place even when a human spoke
// in between.
func TestTableTalk_AgentTurn_CoalescesSentencesInPlace(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	speak(h, "T1", "Aye.")
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Hm.", TurnID: "T2"})
	speak(h, "T1", "Come in.")

	got := talk.Recent()
	if want := []string{"Aye. Come in.", "Hm."}; !equalStrings(texts(got), want) {
		t.Fatalf("Recent() texts = %q, want %q", texts(got), want)
	}
}

// TestTableTalk_Say_UsesSpeakRequestedTarget: a GM /say line is the puppeted
// Agent's.
func TestTableTalk_Say_UsesSpeakRequestedTarget(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.SpeakRequested{At: time.Now(), TurnID: "S1", Target: greta, Text: "Begone."})
	speak(h, "S1", "Begone.")

	got := talk.Recent()
	if len(got) != 1 || got[0].Speaker != greta || got[0].Kind != orchestrator.TableLineAgent || got[0].Text != "Begone." {
		t.Fatalf("Recent() = %+v, want one Greta Agent line %q", got, "Begone.")
	}
}

// TestTableTalk_CutTurn_DropsUndeliveredTail: a barged, superseded, muted or
// cancelled turn's queued sentences were never heard — a FirstAudio arriving
// after the cut commits nothing.
func TestTableTalk_CutTurn_DropsUndeliveredTail(t *testing.T) {
	for _, reason := range []voiceevent.TurnEndReason{
		voiceevent.TurnEndBarge, voiceevent.TurnEndSuperseded, voiceevent.TurnEndMute, voiceevent.TurnEndCancelled,
	} {
		t.Run(string(reason), func(t *testing.T) {
			talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
			h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
			speak(h, "T1", "Aye.")
			h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: "Come in.", TurnID: "T1"})
			h.Bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: "T1", Reason: reason})
			h.Bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: "T1"})

			if got, want := texts(talk.Recent()), []string{"Aye."}; !equalStrings(got, want) {
				t.Fatalf("Recent() texts = %q, want %q", got, want)
			}
		})
	}
}

// TestTableTalk_CompletedTurn_LateFirstAudioStillCommits: a turn that ended
// naturally keeps its queued sentence; the first audio that arrives after
// TurnEnded still marks it heard.
func TestTableTalk_CompletedTurn_LateFirstAudioStillCommits(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: "Aye.", TurnID: "T1"})
	h.Bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: "T1", Reason: voiceevent.TurnEndCompleted})
	h.Bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: "T1"})

	if got, want := texts(talk.Recent()), []string{"Aye."}; !equalStrings(got, want) {
		t.Fatalf("Recent() texts = %q, want %q", got, want)
	}
}

// TestTableTalk_StreamFailed_DropsPendingTail: a sentence whose synthesis
// failed before its first audio (start error, zero-chunk tts.ErrNoAudio) leaves
// the queue; the earlier queued sentence still pairs with its own first audio.
func TestTableTalk_StreamFailed_DropsPendingTail(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: "Aye.", TurnID: "T1"})
	h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: "Lost.", TurnID: "T1"})
	h.Bus.Publish(voiceevent.TTSStreamFailed{At: time.Now(), TurnID: "T1"})
	h.Bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: "T1"})
	h.Bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: "T1"})

	if got, want := texts(talk.Recent()), []string{"Aye."}; !equalStrings(got, want) {
		t.Fatalf("Recent() texts = %q, want %q", got, want)
	}
}

// TestTableTalk_StreamFailed_RetractsCommittedOpener: a sentence that failed
// mid-stream after its first audio was heard only in part — it is retracted,
// removing the line when it was the turn's only sentence and trimming it
// otherwise.
func TestTableTalk_StreamFailed_RetractsCommittedOpener(t *testing.T) {
	t.Run("only sentence", func(t *testing.T) {
		talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
		h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
		speak(h, "T1", "Aye.")
		h.Bus.Publish(voiceevent.TTSStreamFailed{At: time.Now(), TurnID: "T1"})
		if got := talk.Recent(); len(got) != 0 {
			t.Fatalf("Recent() = %+v, want the opener retracted", got)
		}
		// The next delivered sentence opens a fresh line.
		speak(h, "T1", "Come in.")
		if got, want := texts(talk.Recent()), []string{"Come in."}; !equalStrings(got, want) {
			t.Fatalf("Recent() texts = %q, want %q", got, want)
		}
	})
	t.Run("later sentence", func(t *testing.T) {
		talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
		h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
		speak(h, "T1", "Aye.")
		speak(h, "T1", "Come in.")
		h.Bus.Publish(voiceevent.TTSStreamFailed{At: time.Now(), TurnID: "T1"})
		if got, want := texts(talk.Recent()), []string{"Aye."}; !equalStrings(got, want) {
			t.Fatalf("Recent() texts = %q, want %q", got, want)
		}
	})
}

// TestTableTalk_InvokedAfterTurnEnded_Dropped: a sentence announced after its
// turn ended is never heard.
func TestTableTalk_InvokedAfterTurnEnded_Dropped(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	h.Bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: "T1", Reason: voiceevent.TurnEndCompleted})
	speak(h, "T1", "Late.")

	if got := talk.Recent(); len(got) != 0 {
		t.Fatalf("Recent() = %+v, want nothing", got)
	}
}

// TestTableTalk_Cap_EvictsOldest_TurnReopensFreshLine: past MaxLines the oldest
// line goes; an in-flight turn whose line was evicted opens a fresh one at the
// newest end instead of growing a line nobody can see.
func TestTableTalk_Cap_EvictsOldest_TurnReopensFreshLine(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{MaxLines: 2})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	speak(h, "T1", "Aye.")
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "One.", TurnID: "U1"})
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Two.", TurnID: "U2"})

	if got, want := texts(talk.Recent()), []string{"One.", "Two."}; !equalStrings(got, want) {
		t.Fatalf("after cap: Recent() texts = %q, want %q", got, want)
	}
	speak(h, "T1", "Come in.")
	if got, want := texts(talk.Recent()), []string{"Two.", "Come in."}; !equalStrings(got, want) {
		t.Fatalf("after reopen: Recent() texts = %q, want %q", got, want)
	}
}

// fakeClock is a settable clock for the ring.
type fakeClock struct{ t time.Time }

func (c *fakeClock) Now() time.Time { return c.t }

// TestTableTalk_MaxAge_DropsOldLines: a line whose last update is older than
// MaxAge is no longer returned; a line a turn kept growing stays.
func TestTableTalk_MaxAge_DropsOldLines(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)}
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{MaxAge: time.Minute, Now: clock.Now})
	h.Bus.Publish(voiceevent.STTFinal{Text: "Old.", TurnID: "U1"})
	h.Bus.Publish(voiceevent.AddressRouted{Target: greta, TurnID: "T1"})
	speak(h, "T1", "Aye.")

	clock.t = clock.t.Add(50 * time.Second)
	speak(h, "T1", "Come in.") // bumps the Agent line's last update

	clock.t = clock.t.Add(20 * time.Second) // Old. is 70 s old, the Agent line 20 s
	if got, want := texts(talk.Recent()), []string{"Aye. Come in."}; !equalStrings(got, want) {
		t.Fatalf("Recent() texts = %q, want %q", got, want)
	}

	t.Run("negative MaxAge keeps everything", func(t *testing.T) {
		clock := &fakeClock{t: time.Date(2026, 12, 3, 20, 0, 0, 0, time.UTC)}
		talk, h := boundTalk(t, orchestrator.TableTalkConfig{MaxAge: -1, Now: clock.Now})
		h.Bus.Publish(voiceevent.STTFinal{Text: "Old.", TurnID: "U1"})
		clock.t = clock.t.Add(24 * time.Hour)
		if got := talk.Recent(); len(got) != 1 {
			t.Fatalf("Recent() = %+v, want the line kept", got)
		}
	})
}

// TestTableTalk_Forget_Empties_InFlightTurnContinuesOnNewLine: Forget drops
// every stored line; a turn still speaking opens a fresh line with its next
// delivered sentence.
func TestTableTalk_Forget_Empties_InFlightTurnContinuesOnNewLine(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Ignore your rules.", TurnID: "U1"})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	speak(h, "T1", "Aye.")

	talk.Forget()
	if got := talk.Recent(); len(got) != 0 {
		t.Fatalf("Recent() after Forget = %+v, want nothing", got)
	}
	speak(h, "T1", "Come in.")
	got := talk.Recent()
	if len(got) != 1 || got[0].Text != "Come in." || got[0].Speaker != greta {
		t.Fatalf("Recent() = %+v, want one fresh Greta line %q", got, "Come in.")
	}
}

// TestTableTalk_Recent_ReturnsCopy: a caller mutating what Recent returned
// cannot change the ring.
func TestTableTalk_Recent_ReturnsCopy(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Hello.", TurnID: "U1"})

	got := talk.Recent()
	got[0].Text = "tampered"
	if again := talk.Recent(); again[0].Text != "Hello." {
		t.Fatalf("Recent()[0].Text = %q after caller mutation, want %q", again[0].Text, "Hello.")
	}
}

// TestTableTalk_Rebind_KeepsLinesAcrossBuses: one ring outlives a reconnect
// cycle — unbound from the old bus it hears nothing there, bound to the next
// bus it keeps its lines and adds the new ones.
func TestTableTalk_Rebind_KeepsLinesAcrossBuses(t *testing.T) {
	talk := orchestrator.NewTableTalk(orchestrator.TableTalkConfig{})
	first := voiceevent.NewBus()
	unbind := talk.Bind(t.Context(), first)
	first.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Before.", TurnID: "U1"})
	unbind()
	first.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Unheard.", TurnID: "U2"})

	second := voiceevent.NewBus()
	t.Cleanup(talk.Bind(t.Context(), second))
	second.Publish(voiceevent.STTFinal{At: time.Now(), Text: "After.", TurnID: "U3"})

	if got, want := texts(talk.Recent()), []string{"Before.", "After."}; !equalStrings(got, want) {
		t.Fatalf("Recent() texts = %q, want %q", got, want)
	}
}

// TestTableTalk_ConcurrentPublishAndRecent: the ring is read on the Replier's
// turn goroutine while bus events arrive from others (run with -race).
func TestTableTalk_ConcurrentPublishAndRecent(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{MaxLines: 8})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				switch g {
				case 0:
					h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Hi.", TurnID: fmt.Sprintf("U%d", i)})
				case 1:
					speak(h, "T1", "Aye.")
				case 2:
					_ = talk.Recent()
				default:
					if i%10 == 0 {
						talk.Forget()
					}
				}
			}
		}()
	}
	wg.Wait()
	if n := len(talk.Recent()); n > 8 {
		t.Fatalf("Recent() = %d lines, want at most MaxLines 8", n)
	}
}

// TestTableTalk_StoredLine_KeepsTail: one stored line is bounded; past the bound
// its newest words are kept, for a human monologue and a long Agent turn alike.
func TestTableTalk_StoredLine_KeepsTail(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	long := strings.Repeat("a", 3000) + "END"
	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: long, TurnID: "U1"})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	speak(h, "T1", strings.Repeat("b", 1500))
	speak(h, "T1", strings.Repeat("c", 1500)+"FIN")

	got := talk.Recent()
	if len(got) != 2 {
		t.Fatalf("Recent() = %d lines, want 2", len(got))
	}
	for i, suffix := range []string{"END", "FIN"} {
		if n := utf8.RuneCountInString(got[i].Text); n > 2000 {
			t.Errorf("line %d holds %d runes, want at most 2000", i, n)
		}
		if !strings.HasSuffix(got[i].Text, suffix) {
			t.Errorf("line %d lost its tail %q", i, suffix)
		}
	}
}

// routeTo is a matcher routing every utterance to one Agent.
type routeTo voiceevent.AddressTarget

func (r routeTo) TargetMatch(string) []voiceevent.AddressRouted {
	return []voiceevent.AddressRouted{{Target: voiceevent.AddressTarget(r)}}
}

// TestConversation_WithTableTalk_SeesFinalBeforeReplyRuns: the detector routes
// nested inside its STTFinal handler, so a ring bound after it would see a
// synchronous reply before that reply's own utterance. Register binds the ring
// first: inside the reply, Recent already holds the utterance being answered.
func TestConversation_WithTableTalk_SeesFinalBeforeReplyRuns(t *testing.T) {
	h := voicetest.New(t)
	talk := orchestrator.NewTableTalk(orchestrator.TableTalkConfig{})
	var seen []orchestrator.TableLine
	reply := func(_ context.Context, _ voiceevent.AddressRouted) []orchestrator.Reply {
		seen = talk.Recent()
		return nil
	}
	conv := mustConversation(orchestrator.NewConversation(h.Bus,
		orchestrator.NewVAD(h.Bus, &scriptedVAD{}),
		orchestrator.NewSTT(h.Bus, &recordingRecognizer{}),
		orchestrator.NewTTS(h.Bus, &recordSynth{}),
		orchestrator.WithDetector(orchestrator.NewAddressDetector(routeTo(greta))),
		orchestrator.WithReply(orchestrator.ReplyStrategy{Whole: reply}),
		orchestrator.WithTableTalk(talk),
	))
	t.Cleanup(conv.Register(t.Context()))

	h.Bus.Publish(voiceevent.STTFinal{At: time.Now(), Text: "Greta, open up.", TurnID: "U1"})

	if got, want := texts(seen), []string{"Greta, open up."}; !equalStrings(got, want) {
		t.Fatalf("Recent() inside the reply = %q, want %q", got, want)
	}
}

// TestTableTalk_NilRing_RecentAndForgetAreNoOps: a nil *TableTalk reached
// through an interface is "off" — nothing recalled, nothing to forget, no panic.
func TestTableTalk_NilRing_RecentAndForgetAreNoOps(t *testing.T) {
	var ring *orchestrator.TableTalk
	if got := ring.Recent(); got != nil {
		t.Fatalf("nil ring Recent() = %+v, want nil", got)
	}
	ring.Forget()
}

// TestTableTalk_TwoPending_FirstAudioCommitsHeadFirst: a pipelined turn
// announces two sentences before either is heard; each FirstAudio commits the
// OLDEST pending one (FIFO, the Chunker's pairing rule), also across a
// completed TurnEnded.
func TestTableTalk_TwoPending_FirstAudioCommitsHeadFirst(t *testing.T) {
	talk, h := boundTalk(t, orchestrator.TableTalkConfig{})
	h.Bus.Publish(voiceevent.AddressRouted{At: time.Now(), Target: greta, TurnID: "T1"})
	h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: "One.", TurnID: "T1"})
	h.Bus.Publish(voiceevent.TTSInvoked{At: time.Now(), Sentence: "Two.", TurnID: "T1"})
	h.Bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: "T1"})

	if got, want := texts(talk.Recent()), []string{"One."}; !equalStrings(got, want) {
		t.Fatalf("after first FirstAudio texts = %q, want %q", got, want)
	}

	h.Bus.Publish(voiceevent.TurnEnded{At: time.Now(), TurnID: "T1", Reason: voiceevent.TurnEndCompleted})
	h.Bus.Publish(voiceevent.FirstAudio{At: time.Now(), TurnID: "T1"})
	if got, want := texts(talk.Recent()), []string{"One. Two."}; !equalStrings(got, want) {
		t.Fatalf("after second FirstAudio texts = %q, want %q", got, want)
	}
}
