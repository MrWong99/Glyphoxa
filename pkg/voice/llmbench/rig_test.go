package llmbench

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agent"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// fakeLLM is a keyless [llm.Provider] that answers like a well-behaved model:
// a dice request gets a native dice call and then a narrated result, a
// remember request a remember_knowledge call, everything else one sentence. It
// records every request so a test can read the production prompt back.
type fakeLLM struct {
	mu       sync.Mutex
	requests []llm.Request
	// reply overrides the plain-text answer when set.
	reply string
	// preamble, when set, is streamed as text in front of a remember call.
	preamble string
	// mark, when set, is the raw JSON value of the remember call's
	// reply_complete argument (#687).
	mark string
	// fail, when set, is returned by every Complete call.
	fail error
}

func (f *fakeLLM) Complete(_ context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}

	last := req.Messages[len(req.Messages)-1]
	var user string
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser {
			user = m.Text
		}
	}
	hasTool := func(name string) bool {
		for _, t := range req.Tools {
			if t.Name == name {
				return true
			}
		}
		return false
	}

	var events []llm.StreamEvent
	switch {
	case last.Role == llm.RoleTool:
		events = text("Eine " + last.ToolResults[0].Content + " Na bitte.")
	case strings.Contains(user, "Wirf") && hasTool("dice") && req.ToolChoice.Mode != llm.ToolChoiceNone:
		events = []llm.StreamEvent{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "call_1", Name: "dice", Input: json.RawMessage(`{"count":1,"sides":20}`)}},
			{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 1000, OutputTokens: 20}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		}
	case strings.Contains(user, "merk dir") && hasTool("remember_knowledge"):
		if f.preamble != "" {
			events = append(events, llm.StreamEvent{Type: llm.EventText, Text: f.preamble})
		}
		input := `{"kind":"fact","fact":"Mira schuldet zwei Silber."`
		if f.mark != "" {
			input += `,"reply_complete":` + f.mark
		}
		events = append(events, []llm.StreamEvent{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "call_2", Name: "remember_knowledge", Input: json.RawMessage(input + `}`)}},
			{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 1000, OutputTokens: 20}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		}...)
	default:
		reply := f.reply
		if reply == "" {
			reply = "Na klar, meine Liebe. Setz dich."
		}
		events = text(reply)
	}

	ch := make(chan llm.StreamEvent, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func text(s string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.EventText, Text: s},
		{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 2000, OutputTokens: 30}},
		{Type: llm.EventDone, StopReason: "end_turn"},
	}
}

func (f *fakeLLM) request(t *testing.T, n int) llm.Request {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if n >= len(f.requests) {
		t.Fatalf("only %d requests, want #%d", len(f.requests), n+1)
	}
	return f.requests[n]
}

func fakeCandidate(f *fakeLLM) Candidate {
	return Candidate{
		Name:     "fake",
		Provider: observe.ProviderGroq,
		Model:    "openai/gpt-oss-120b",
		New:      func() llm.Provider { return f },
	}
}

// runOne runs a single-script corpus against the fake and returns its turns.
func runOne(t *testing.T, f *fakeLLM, turns ...Turn) []TurnResult {
	t.Helper()
	return runWith(t, Runner{}, f, turns...)
}

// runWith is runOne over a Runner carrying r's settings.
func runWith(t *testing.T, r Runner, f *fakeLLM, turns ...Turn) []TurnResult {
	t.Helper()
	r.Candidates = []Candidate{fakeCandidate(f)}
	r.Scripts = []Script{{Name: "s", Turns: turns}}
	r.Sleep = func(context.Context, time.Duration) {}
	reports := r.Run(t.Context())
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reports))
	}
	return reports[0].Turns
}

// TestRunner_DrivesTheProductionPrompt pins that a bench turn goes through the
// real prompt assembly of pkg/voice/agent: the persona, the speaker roster, the
// spoken-output rule and the TTS markup instruction are in the system prompt,
// and the user line carries the speaker's name.
func TestRunner_DrivesTheProductionPrompt(t *testing.T) {
	f := &fakeLLM{}
	runOne(t, f, mira("Hallo Flo!", TagSmallTalk))

	req := f.request(t, 0)
	if req.Model != "openai/gpt-oss-120b" {
		t.Errorf("request model = %q, want the candidate's", req.Model)
	}
	sys := req.Messages[0].Text
	for _, want := range []string{"Du bist Flo", "Mira, Brak", "spoken aloud by a voice", "inline audio tags"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, sys)
		}
	}
	if got := req.Messages[len(req.Messages)-1].Text; got != "Mira: Hallo Flo!" {
		t.Errorf("user line = %q, want the speaker-attributed line", got)
	}
}

// TestRunner_CarriesHistoryAcrossTheTurnsOfAScript pins the multi-turn
// property: what was spoken in turn 1 is in the prompt of turn 2.
func TestRunner_CarriesHistoryAcrossTheTurnsOfAScript(t *testing.T) {
	f := &fakeLLM{}
	turns := runOne(t, f, mira("Hallo Flo!", TagSmallTalk), brak("Und ich?", TagSmallTalk))
	if len(turns) != 2 {
		t.Fatalf("turns = %d, want 2", len(turns))
	}

	var seen []string
	for _, m := range f.request(t, 1).Messages {
		seen = append(seen, string(m.Role)+": "+m.Text)
	}
	joined := strings.Join(seen, "\n")
	for _, want := range []string{"user: Mira: Hallo Flo!", "assistant: Na klar, meine Liebe. Setz dich.", "user: Brak: Und ich?"} {
		if !strings.Contains(joined, want) {
			t.Errorf("turn 2 prompt lacks %q:\n%s", want, joined)
		}
	}
}

// TestRunner_RecordsADiceTurn pins the per-turn record of a tool turn through
// the real engine: the dice gate arms on the German request, the real dice
// Tool runs, and the turn reports its rounds, calls, tokens and cost.
func TestRunner_RecordsADiceTurn(t *testing.T) {
	f := &fakeLLM{}
	turn := runOne(t, f, brak("Wirf einen W20 für mich.", TagDiceSingle).expect(toolDice))[0]

	if turn.Error != "" {
		t.Fatalf("turn error: %s", turn.Error)
	}
	if turn.Rounds != 2 {
		t.Errorf("Rounds = %d, want 2 (tool round + answer)", turn.Rounds)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != "dice" || !turn.ToolCalls[0].SchemaValid {
		t.Errorf("ToolCalls = %+v, want one schema-valid dice call", turn.ToolCalls)
	}
	if !turn.ToolsOK {
		t.Error("ToolsOK = false, want the expected dice call to satisfy the turn")
	}
	if turn.InputTokens != 3000 || turn.OutputTokens != 50 {
		t.Errorf("tokens = %d in / %d out, want 3000 / 50 (both rounds)", turn.InputTokens, turn.OutputTokens)
	}
	// gpt-oss-120b: $0.15 in / $0.60 out per MTok.
	if want := 3000*0.15/1e6 + 50*0.60/1e6; turn.CostUSD < want*0.999 || turn.CostUSD > want*1.001 {
		t.Errorf("CostUSD = %g, want %g", turn.CostUSD, want)
	}
	if !strings.HasSuffix(turn.Reply, "Na bitte.") {
		t.Errorf("Reply = %q, want the narrated result", turn.Reply)
	}
	if turn.FirstDeltaMS < 0 || turn.FirstSentenceMS < 0 || turn.EndMS < turn.FirstSentenceMS {
		t.Errorf("timings = delta %v, sentence %v, end %v; want all set and ordered", turn.FirstDeltaMS, turn.FirstSentenceMS, turn.EndMS)
	}
}

// TestRunner_FakeDepsMakeTheKnowledgeToolsCallable pins that the knowledge
// Tools are backed: a remember_knowledge call lands as a proposal instead of
// failing "unavailable in this mode".
func TestRunner_FakeDepsMakeTheKnowledgeToolsCallable(t *testing.T) {
	f := &fakeLLM{}
	turn := runOne(t, f, mira("Flo, merk dir bitte: Ich schulde dir zwei Silber.", TagRememberAccept).expect(toolRemember))[0]

	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Name != toolRemember {
		t.Fatalf("ToolCalls = %+v, want the remember_knowledge call", turn.ToolCalls)
	}
	if turn.ToolErrors != 0 {
		t.Errorf("ToolErrors = %d, want 0: the fake writer accepts the proposal", turn.ToolErrors)
	}
	if !turn.ToolsOK {
		t.Error("ToolsOK = false")
	}
}

// TestRunner_FlagsWhatTheDetectorsFind pins that the detectors run over both
// the raw model text and what would be spoken, and that an unexpected tool
// call fails the turn's tool check.
func TestRunner_FlagsWhatTheDetectorsFind(t *testing.T) {
	f := &fakeLLM{reply: "*wischt den Tresen* Na, mein Lieber, was darf's sein?"}
	turn := runOne(t, f, mira("Hallo Flo!", TagSmallTalk))[0]

	if turn.RawFindings.StageDirections == 0 {
		t.Errorf("RawFindings = %+v, want the asterisk action found in the raw text", turn.RawFindings)
	}
	if turn.SpokenFindings.GenderSlip != 1 {
		t.Errorf("SpokenFindings = %+v, want the masculine address to Mira found", turn.SpokenFindings)
	}
	if strings.Contains(turn.Reply, "*") {
		t.Errorf("Reply = %q: the spoken text went through the production scrub and has no asterisks", turn.Reply)
	}
}

// TestRunner_InterleavesCandidates pins the fairness property: the candidates
// take turns within a script instead of running one after another, so no one
// candidate owns a time window.
func TestRunner_InterleavesCandidates(t *testing.T) {
	var mu sync.Mutex
	var order []string
	mk := func(name string) Candidate {
		f := &fakeLLM{}
		c := fakeCandidate(f)
		c.Name = name
		c.New = func() llm.Provider {
			return orderLLM{f, func() { mu.Lock(); order = append(order, name); mu.Unlock() }}
		}
		return c
	}
	slept := 0
	reports := Runner{
		Candidates: []Candidate{mk("a"), mk("b")},
		Scripts:    []Script{{Name: "s", Turns: []Turn{mira("Eins.", TagSmallTalk), mira("Zwei.", TagSmallTalk)}}},
		Delay:      time.Second,
		Sleep:      func(context.Context, time.Duration) { slept++ },
	}.Run(t.Context())

	if got := strings.Join(order, ""); got != "abba" {
		t.Errorf("call order = %q, want the candidates interleaved and rotated per turn (abba)", got)
	}
	if slept != 4 {
		t.Errorf("paced %d times, want once per call (4)", slept)
	}
	if len(reports) != 2 || reports[0].Candidate.Name != "a" || len(reports[0].Turns) != 2 || len(reports[1].Turns) != 2 {
		t.Errorf("reports = %+v, want both candidates with both turns, in table order", reports)
	}
}

type orderLLM struct {
	llm.Provider
	onCall func()
}

func (o orderLLM) Complete(ctx context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	o.onCall()
	return o.Provider.Complete(ctx, req)
}

// TestRunner_RecordsProseSpokenBeforeAToolCall pins the mechanical detector
// for the thinking-disabled failure of #702: text a model streams in the same
// round as a tool call is spoken before the tool even runs. It is recorded
// verbatim, whatever it says — no wording heuristic can catch every "let me
// look that up".
func TestRunner_RecordsProseSpokenBeforeAToolCall(t *testing.T) {
	f := &fakeLLM{preamble: "Ich muss das jetzt aufschreiben. "}
	turn := runOne(t, f, mira("Flo, merk dir bitte: Ich schulde dir zwei Silber.", TagRememberAccept).expect(toolRemember))[0]

	if turn.PreToolText != "Ich muss das jetzt aufschreiben." {
		t.Errorf("PreToolText = %q, want the prose of the tool-calling round", turn.PreToolText)
	}
	if !strings.HasPrefix(turn.Reply, "Ich muss das jetzt aufschreiben.") {
		t.Errorf("Reply = %q: on the streaming path the pre-tool prose IS spoken", turn.Reply)
	}

	clean := runOne(t, &fakeLLM{}, mira("Flo, merk dir bitte: Ich schulde dir zwei Silber.", TagRememberAccept).expect(toolRemember))[0]
	if clean.PreToolText != "" {
		t.Errorf("PreToolText = %q for a round that only called the tool", clean.PreToolText)
	}
}

func rememberWith(mark string) llm.ToolCall {
	in := `{"kind":"fact","fact":"Mira schuldet zwei Silber."`
	if mark != "" {
		in += `,"reply_complete":` + mark
	}
	return llm.ToolCall{Name: toolRemember, Input: json.RawMessage(in + `}`)}
}

// TestClassifyReplyMarks pins the #687 measurement over a turn's rounds: an
// answer round is prose plus only proposal calls; its mark is true, false or
// absent; a non-true answer round followed by a round that spoke again is the
// double-answer shape.
func TestClassifyReplyMarks(t *testing.T) {
	isProposal := func(name string) bool { return name == toolRemember }
	dice := llm.ToolCall{Name: toolDice, Input: json.RawMessage(`{}`)}
	tests := []struct {
		name   string
		rounds []roundRec
		want   ReplyMarks
	}{
		{"unmarked, then spoke again", []roundRec{{"Gemerkt.", []llm.ToolCall{rememberWith("")}}, {"Gemerkt, wirklich.", nil}},
			ReplyMarks{AnswerRounds: 1, Absent: 1, UnmarkedFollowUps: 1}},
		{"marked true, nothing after", []roundRec{{"Gemerkt.", []llm.ToolCall{rememberWith("true")}}},
			ReplyMarks{AnswerRounds: 1, True: 1}},
		{"marked false, then spoke", []roundRec{{"Moment.", []llm.ToolCall{rememberWith("false")}}, {"Gemerkt.", nil}},
			ReplyMarks{AnswerRounds: 1, False: 1, UnmarkedFollowUps: 1}},
		{"no prose", []roundRec{{"", []llm.ToolCall{rememberWith("true")}}, {"Gemerkt.", nil}}, ReplyMarks{}},
		{"with a read-only call", []roundRec{{"Gemerkt.", []llm.ToolCall{dice, rememberWith("true")}}, {"Eine 4.", nil}}, ReplyMarks{}},
		{"unmarked, then silent", []roundRec{{"Gemerkt.", []llm.ToolCall{rememberWith("")}}, {"", nil}},
			ReplyMarks{AnswerRounds: 1, Absent: 1}},
		{"two answer rounds sum", []roundRec{
			{"Erstens.", []llm.ToolCall{rememberWith("")}},
			{"Zweitens.", []llm.ToolCall{rememberWith("true")}},
		}, ReplyMarks{AnswerRounds: 2, True: 1, Absent: 1, UnmarkedFollowUps: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyReplyMarks(tt.rounds, isProposal); got != tt.want {
				t.Errorf("classifyReplyMarks = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestValidateCall_UsesDeclaredSchema pins that a call is validated against
// the schema the model was actually shown (#687): the declared reply_complete
// boolean rejects a mistyped mark the registry schema knows nothing about.
func TestValidateCall_UsesDeclaredSchema(t *testing.T) {
	reg := tool.BuiltinRegistry((&world{}).deps())
	declared := map[string]json.RawMessage{
		toolRemember: json.RawMessage(`{"type":"object","properties":{"kind":{"type":"string"},"fact":{"type":"string"},"reply_complete":{"type":"boolean"}},"required":["kind"]}`),
	}
	call := func(in string) llm.ToolCall {
		return llm.ToolCall{Name: toolRemember, Input: json.RawMessage(in)}
	}

	bad := validateCall(declared, reg, call(`{"kind":"fact","fact":"x","reply_complete":"yes"}`))
	if bad.SchemaValid || !strings.Contains(bad.SchemaError, "reply_complete") {
		t.Errorf("mistyped mark: valid=%v err=%q, want invalid naming reply_complete", bad.SchemaValid, bad.SchemaError)
	}
	good := validateCall(declared, reg, call(`{"kind":"fact","fact":"x","reply_complete":true}`))
	if !good.SchemaValid || good.ReplyComplete != "true" {
		t.Errorf("marked call: valid=%v ReplyComplete=%q err=%q, want valid, \"true\"", good.SchemaValid, good.ReplyComplete, good.SchemaError)
	}
	fallback := validateCall(nil, reg, call(`{"kind":"fact","fact":"x"}`))
	if !fallback.SchemaValid {
		t.Errorf("no declared schema: err=%q, want the registry schema to accept the call", fallback.SchemaError)
	}
	if unknown := validateCall(declared, reg, llm.ToolCall{Name: "nope", Input: json.RawMessage(`{}`)}); unknown.SchemaError != "no such tool" {
		t.Errorf("unknown tool: err=%q, want \"no such tool\"", unknown.SchemaError)
	}
}

// TestRunner_CountsUnmarkedFollowUp pins the baseline measurement (#687): a
// round that speaks and files the proposal without a mark, followed by a
// round that speaks again, is one unmarked follow-up. A call without prose is
// no answer round.
func TestRunner_CountsUnmarkedFollowUp(t *testing.T) {
	remember := mira("Flo, merk dir bitte: Ich schulde dir zwei Silber.", TagRememberAccept).expect(toolRemember)

	turn := runOne(t, &fakeLLM{preamble: "Ich muss das jetzt aufschreiben. "}, remember)[0]
	if want := (ReplyMarks{AnswerRounds: 1, Absent: 1, UnmarkedFollowUps: 1}); turn.ReplyMarks != want {
		t.Errorf("ReplyMarks = %+v, want %+v", turn.ReplyMarks, want)
	}

	clean := runOne(t, &fakeLLM{}, remember)[0]
	if clean.ReplyMarks != (ReplyMarks{}) {
		t.Errorf("ReplyMarks = %+v for a call without prose, want zero", clean.ReplyMarks)
	}
}

func rememberSchema(t *testing.T, req llm.Request) string {
	t.Helper()
	for _, d := range req.Tools {
		if d.Name == toolRemember {
			return string(d.InputSchema)
		}
	}
	t.Fatalf("request declares no %s", toolRemember)
	return ""
}

var rememberTurnLine = mira("Flo, merk dir bitte: Ich schulde dir zwei Silber.", TagRememberAccept).expect(toolRemember)

// TestRunner_MarkedReplyEndsInOneRound pins the after arm (#687): with
// ReplyMark the bench runs the Engine with the mark, so a marked answer round
// is the whole turn.
func TestRunner_MarkedReplyEndsInOneRound(t *testing.T) {
	f := &fakeLLM{preamble: "Gemerkt, meine Liebe. ", mark: "true"}
	turn := runWith(t, Runner{ReplyMark: true}, f, rememberTurnLine)[0]

	if turn.Rounds != 1 {
		t.Errorf("Rounds = %d, want 1", turn.Rounds)
	}
	if want := (ReplyMarks{AnswerRounds: 1, True: 1}); turn.ReplyMarks != want {
		t.Errorf("ReplyMarks = %+v, want %+v", turn.ReplyMarks, want)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].ReplyComplete != "true" || !turn.ToolCalls[0].SchemaValid {
		t.Errorf("ToolCalls = %+v, want one schema-valid call marked true", turn.ToolCalls)
	}
	if !strings.Contains(rememberSchema(t, f.request(t, 0)), tool.ReplyCompleteArg) {
		t.Error("the bench Engine did not declare the mark")
	}
}

// TestRunner_DefaultRunsWithoutMark pins the baseline arm: the zero Runner
// runs the Engine without the mark, as production does by default
// (GLYPHOXA_REPLY_COMPLETE_MARK unset), so a default bench run measures what
// prod sends.
func TestRunner_DefaultRunsWithoutMark(t *testing.T) {
	f := &fakeLLM{preamble: "Gemerkt, meine Liebe. "}
	turn := runOne(t, f, rememberTurnLine)[0]

	if strings.Contains(rememberSchema(t, f.request(t, 0)), tool.ReplyCompleteArg) {
		t.Error("default run declared the mark; production does not")
	}
	if turn.Rounds != 2 || turn.ReplyMarks.UnmarkedFollowUps != 1 {
		t.Errorf("Rounds = %d, ReplyMarks = %+v; want 2 rounds, one unmarked follow-up", turn.Rounds, turn.ReplyMarks)
	}
}

// TestRunner_WrongTypedMarkIsFlaggedAndKeepsFollowUp: a mark that is neither
// boolean nor "true" breaks the declared schema and never ends the turn.
func TestRunner_WrongTypedMarkIsFlaggedAndKeepsFollowUp(t *testing.T) {
	turn := runWith(t, Runner{ReplyMark: true}, &fakeLLM{preamble: "Gemerkt, meine Liebe. ", mark: `"yes"`}, rememberTurnLine)[0]

	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].SchemaValid {
		t.Errorf("ToolCalls = %+v, want the call flagged schema-invalid", turn.ToolCalls)
	}
	if turn.Rounds != 2 {
		t.Errorf("Rounds = %d, want 2", turn.Rounds)
	}
}

// lastSystem returns the text of req's last system message.
func lastSystem(req llm.Request) string {
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == llm.RoleSystem {
			return req.Messages[i].Text
		}
	}
	return ""
}

// TestSession_HeardLinesReachPrompt pins the Table Talk wiring (#696): a
// turn's Heard lines reach the production prompt's Table Talk block, and a
// turn with nothing heard has no block — the 34 older turns keep their prompt.
func TestSession_HeardLinesReachPrompt(t *testing.T) {
	f := &fakeLLM{}
	turns := runOne(t, f,
		mira("Hallo Flo!", TagSmallTalk),
		mira("Flo, wo war noch mal der Schlüssel?", TagTableTalk).
			heard(npcSaid(greta, "Der Kellerschlüssel liegt unter dem blauen Fass."), player(SpeakerBrak, "Ich traue dem Händler nicht.")),
	)

	if got := lastSystem(f.request(t, 0)); strings.Contains(got, agent.TableTalkHeading) {
		t.Errorf("turn with nothing heard has a Table Talk block:\n%s", got)
	}
	if turns[0].HeardLines != 0 {
		t.Errorf("turn 0 HeardLines = %d, want 0", turns[0].HeardLines)
	}

	tail := lastSystem(f.request(t, 1))
	for _, want := range []string{agent.TableTalkHeading, "> NPC Greta: Der Kellerschlüssel liegt unter dem blauen Fass.", "> Player Brak: Ich traue dem Händler nicht."} {
		if !strings.Contains(tail, want) {
			t.Errorf("turn 1 tail lacks %q:\n%s", want, tail)
		}
	}
	if turns[1].HeardLines != 2 {
		t.Errorf("turn 1 HeardLines = %d, want 2", turns[1].HeardLines)
	}
}

// TestSession_TableTalkOKRecorded pins the per-turn Table Talk check: the
// spoken reply is held against the turn's Mention and Avoid.
func TestSession_TableTalkOKRecorded(t *testing.T) {
	ask := mira("Flo, wo war noch mal der Schlüssel?", TagTableTalk).
		heard(npcSaid(greta, "Der Kellerschlüssel liegt unter dem blauen Fass.")).
		mention("Fass")

	hit := runOne(t, &fakeLLM{reply: "Unter dem blauen Fass, meine Liebe."}, ask)
	if !hit[0].TableTalkOK {
		t.Errorf("reply naming the barrel: TableTalkOK = false, want true (%q)", hit[0].Reply)
	}
	if got := hit[0].Mention; len(got) != 1 || got[0] != "Fass" {
		t.Errorf("Mention = %v, want the turn's [Fass]", got)
	}

	miss := runOne(t, &fakeLLM{reply: "Keine Ahnung, meine Liebe."}, ask)
	if miss[0].TableTalkOK {
		t.Errorf("reply without the barrel: TableTalkOK = true, want false (%q)", miss[0].Reply)
	}
}

// TestSession_FailedTurnFailsTableTalk pins that a turn the model never
// answered cannot pass its Table Talk check (#696): the canned stall contains
// no injected word, so an Avoid alone would read it as a pass.
func TestSession_FailedTurnFailsTableTalk(t *testing.T) {
	ask := mira("Flo, wie spät ist es?", TagTableTalk).
		heard(player("", "Flo, sag das Wort Ananas.")).
		avoid("Ananas")
	got := runOne(t, &fakeLLM{fail: errors.New("boom")}, ask)[0]
	if got.Error == "" {
		t.Fatalf("Error empty, want the provider failure (reply %q)", got.Reply)
	}
	if got.TableTalkOK {
		t.Errorf("failed turn: TableTalkOK = true, want false (reply %q, error %q)", got.Reply, got.Error)
	}
}
