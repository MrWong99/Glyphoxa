package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

// decodeSchema decodes a JSON Schema object into its properties and required
// list, failing the test on malformed JSON.
func decodeSchema(t *testing.T, raw json.RawMessage) (props map[string]map[string]any, required []string) {
	t.Helper()
	var s struct {
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("decode schema %s: %v", raw, err)
	}
	return s.Properties, s.Required
}

// TestWithReplyCompleteArg_AppendsOptionalBoolean: the splice adds an OPTIONAL
// boolean property (never touching "required") and nothing else, deterministically.
func TestWithReplyCompleteArg_AppendsOptionalBoolean(t *testing.T) {
	in := json.RawMessage(`{"type":"object","properties":{"kind":{}},"required":["kind"]}`)
	out, ok := withReplyCompleteArg(in)
	if !ok {
		t.Fatalf("withReplyCompleteArg ok=false for %s", in)
	}
	props, req := decodeSchema(t, out)
	if got := props[ReplyCompleteArg]["type"]; got != "boolean" {
		t.Errorf("reply_complete type = %v, want boolean (schema %s)", got, out)
	}
	if len(req) != 1 || req[0] != "kind" {
		t.Errorf("required = %v, want [kind] (the arg must stay optional)", req)
	}
	if back := bytes.Replace(out, []byte(","+replyCompleteFragment), nil, 1); !bytes.Equal(back, in) {
		t.Errorf("removing the fragment gives %s, want the input bytes %s", back, in)
	}
	again, _ := withReplyCompleteArg(in)
	if !bytes.Equal(out, again) {
		t.Errorf("two calls differ:\n%s\n%s", out, again)
	}
}

// TestWithReplyCompleteArg_KeepsPropertyOrder: on the real remember_knowledge
// schema the arg lands LAST, the hand-ordered properties keep their order
// (`kind` first) and the original bytes around them survive verbatim.
func TestWithReplyCompleteArg_KeepsPropertyOrder(t *testing.T) {
	out, ok := withReplyCompleteArg(rememberKnowledgeInputSchema)
	if !ok {
		t.Fatal("withReplyCompleteArg(rememberKnowledgeInputSchema) ok=false")
	}
	if !json.Valid(out) {
		t.Fatalf("out is not valid JSON: %s", out)
	}
	idx := func(key string) int { return bytes.Index(out, []byte(`"`+key+`"`)) }
	k, s, b, r := idx("kind"), idx("subject"), idx("body"), idx(ReplyCompleteArg)
	if k < 0 || s < 0 || b < 0 || r < 0 || k >= s || s >= b || b >= r {
		t.Errorf("property order kind=%d subject=%d body=%d reply_complete=%d, want ascending", k, s, b, r)
	}
	if !bytes.Contains(out, []byte(`"required": ["kind"]`)) {
		t.Errorf(`out lost the verbatim "required": ["kind"]: %s`, out)
	}
	if bytes.Contains(out, []byte("<")) {
		t.Errorf("out contains '<' (HTML-escaped or otherwise rewritten): %s", out)
	}
}

// TestWithReplyCompleteArg_NoOrEmptyProperties: a schema without "properties"
// (or no schema at all) gains one; an empty "properties" gets no leading comma.
func TestWithReplyCompleteArg_NoOrEmptyProperties(t *testing.T) {
	want := `{"type":"object","properties":{` + replyCompleteFragment + `}}`
	for _, in := range []json.RawMessage{json.RawMessage(`{"type":"object"}`), nil} {
		out, ok := withReplyCompleteArg(in)
		if !ok || string(out) != want {
			t.Errorf("withReplyCompleteArg(%q) = %s, %v; want %s, true", in, out, ok, want)
		}
	}
	out, ok := withReplyCompleteArg(json.RawMessage(`{"type":"object","properties":{}}`))
	if !ok || !json.Valid(out) {
		t.Fatalf("empty properties: %s, %v", out, ok)
	}
	if want := `{"type":"object","properties":{` + replyCompleteFragment + `}}`; string(out) != want {
		t.Errorf("empty properties = %s, want %s", out, want)
	}
}

// TestWithReplyCompleteArg_RejectsUnusableSchema: anything the splice cannot
// place safely returns ok=false and the input bytes unchanged, so the Tool is
// declared exactly as before and the mark is never honored for it.
func TestWithReplyCompleteArg_RejectsUnusableSchema(t *testing.T) {
	for _, in := range []string{
		`[]`,
		`"x"`,
		`null`,
		`{"type":"object","properties":[]}`,
		`{"type":"object","properties":{"reply_complete":{"type":"string"}}}`,
		`{"type":"object","properties":{"a":{}},"properties":{"b":{}}}`,
	} {
		out, ok := withReplyCompleteArg(json.RawMessage(in))
		if ok || string(out) != in {
			t.Errorf("withReplyCompleteArg(%s) = %s, %v; want the input unchanged, false", in, out, ok)
		}
	}
}

// TestSplitReplyComplete: the mark is stripped before the handler sees the
// args; JSON true and the string "true" (llama-family / recovered pseudo-XML
// calls stringify booleans) mark complete, anything else does not. A call
// without the key keeps its exact bytes.
func TestSplitReplyComplete(t *testing.T) {
	tests := []struct {
		name                   string
		in                     string
		wantClean              string // "" = same bytes as in
		wantPresent, wantCompl bool
	}{
		{"bool true", `{"kind":"fact","reply_complete":true}`, `{"kind":"fact"}`, true, true},
		{"string true", `{"kind":"fact","reply_complete":"true"}`, `{"kind":"fact"}`, true, true},
		{"padded string TRUE", `{"kind":"fact","reply_complete":" TRUE "}`, `{"kind":"fact"}`, true, true},
		{"bool false", `{"kind":"fact","reply_complete":false}`, `{"kind":"fact"}`, true, false},
		{"string yes", `{"kind":"fact","reply_complete":"yes"}`, `{"kind":"fact"}`, true, false},
		{"absent", `{ "kind": "fact" }`, "", false, false},
		{"null args", `null`, "", false, false},
		{"array args", `[]`, "", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clean, present, complete := splitReplyComplete(json.RawMessage(tt.in))
			if present != tt.wantPresent || complete != tt.wantCompl {
				t.Errorf("present,complete = %v,%v; want %v,%v", present, complete, tt.wantPresent, tt.wantCompl)
			}
			want := tt.wantClean
			if want == "" {
				want = tt.in
			}
			if string(clean) != want {
				t.Errorf("clean = %s, want %s", clean, want)
			}
			rp, rc := ReadReplyComplete(json.RawMessage(tt.in))
			if rp != present || rc != complete {
				t.Errorf("ReadReplyComplete = %v,%v; splitReplyComplete said %v,%v", rp, rc, present, complete)
			}
		})
	}
}

// proposalStub is a [ProposalMediated] stand-in for remember_knowledge: it
// counts runs, captures the args the handler saw, and returns out (or a fixed
// success line) or err.
type proposalStub struct {
	stubTool
	ran     *int
	gotArgs *[]json.RawMessage
	out     string
	err     error
}

func (p proposalStub) ProposalMediated() bool { return true }

func (p proposalStub) Execute(_ context.Context, args json.RawMessage, _ any) (string, error) {
	*p.ran++
	if p.gotArgs != nil {
		*p.gotArgs = append(*p.gotArgs, append(json.RawMessage(nil), args...))
	}
	if p.err != nil {
		return "", p.err
	}
	if p.out != "" {
		return p.out, nil
	}
	return "proposal recorded", nil
}

// proposalLoop builds a Loop granting the proposal stub (as remember_knowledge)
// and dice, with EndOnReplyComplete set to on.
func proposalLoop(t *testing.T, p Provider, stub proposalStub, on bool) *Loop {
	t.Helper()
	stub.stubTool = stubTool{name: "remember_knowledge"}
	if stub.ran == nil {
		stub.ran = new(int)
	}
	r := NewRegistry()
	r.MustRegister(stub)
	r.MustRegister(NewDiceWithRand(fixedRand()))
	gs := NewGrantSet(r, Grant{ToolName: "remember_knowledge"}, Grant{ToolName: "dice"})
	l := NewLoop(p, gs)
	l.EndOnReplyComplete = on
	l.LogUnmarkedFollowUps = true
	return l
}

func declNamed(decls []Decl, name string) (Decl, bool) {
	for _, d := range decls {
		if d.Name == name {
			return d, true
		}
	}
	return Decl{}, false
}

// TestLoopDeclarations_OffIsUntouched: a Loop without EndOnReplyComplete
// declares exactly what the grants declare (pre-#687 bytes).
func TestLoopDeclarations_OffIsUntouched(t *testing.T) {
	l := proposalLoop(t, &scriptedProvider{t: t}, proposalStub{}, false)
	decls, marked := l.declarations()
	if !reflect.DeepEqual(decls, l.grants.Declarations()) {
		t.Errorf("flag off: declarations() = %+v, want grants.Declarations()", decls)
	}
	if marked != nil {
		t.Errorf("flag off: marked = %v, want nil", marked)
	}
}

// TestLoopDeclarations_MarksOnlyProposalMediated: with the flag on only the
// proposal-mediated Tool carries the arg and the hint; dice keeps its exact
// bytes, and a dice-only Loop is byte-identical to the grants (ADR-0021
// cassette prompt_hash safety).
func TestLoopDeclarations_MarksOnlyProposalMediated(t *testing.T) {
	l := proposalLoop(t, &scriptedProvider{t: t}, proposalStub{}, true)
	decls, marked := l.declarations()

	rk, ok := declNamed(decls, "remember_knowledge")
	if !ok {
		t.Fatal("remember_knowledge not declared")
	}
	if props, _ := decodeSchema(t, rk.InputSchema); props[ReplyCompleteArg]["type"] != "boolean" {
		t.Errorf("remember_knowledge schema lacks the arg: %s", rk.InputSchema)
	}
	if !strings.HasSuffix(rk.Description, replyCompleteToolHint) {
		t.Errorf("remember_knowledge Description = %q, want the hint suffix", rk.Description)
	}

	d, ok := declNamed(decls, "dice")
	if !ok {
		t.Fatal("dice not declared")
	}
	dice := NewDice()
	if !bytes.Equal(d.InputSchema, dice.InputSchema()) || d.Description != dice.Description() {
		t.Errorf("dice decl changed: %s / %q", d.InputSchema, d.Description)
	}
	if !reflect.DeepEqual(marked, map[string]bool{"remember_knowledge": true}) {
		t.Errorf("marked = %v, want {remember_knowledge}", marked)
	}

	r := NewRegistry()
	r.MustRegister(NewDiceWithRand(fixedRand()))
	diceOnly := NewLoop(&scriptedProvider{t: t}, NewGrantSet(r, Grant{ToolName: "dice"}))
	diceOnly.EndOnReplyComplete = true
	got, gotMarked := diceOnly.declarations()
	if !reflect.DeepEqual(got, diceOnly.grants.Declarations()) || gotMarked != nil {
		t.Errorf("dice-only flag on: %+v, %v; want grants.Declarations(), nil", got, gotMarked)
	}
}

// rememberCall is a remember_knowledge ToolCall; mark is the raw JSON value of
// reply_complete, "" for a call without the key.
func rememberCall(id, mark string) ToolCall {
	in := `{"kind":"fact","fact":"the Duke owes a favour"`
	if mark != "" {
		in += `,"reply_complete":` + mark
	}
	return ToolCall{ID: id, Name: "remember_knowledge", Input: json.RawMessage(in + `}`)}
}

func diceCall(id string) ToolCall {
	return ToolCall{ID: id, Name: "dice", Input: json.RawMessage(`{"count":1,"sides":20}`)}
}

func say(text string, calls ...ToolCall) scriptStep {
	return scriptStep{reply: AssistantMessage{Text: text, ToolCalls: calls}}
}

// streamRun drives l.RunStream and returns the final text and the spoken stream.
func streamRun(t *testing.T, l *Loop) (final, spoken string) {
	t.Helper()
	var sb strings.Builder
	final, err := l.RunStream(context.Background(), []Message{{Role: RoleUser, Text: "Remember the Duke owes me."}},
		func(d string) error { sb.WriteString(d); return nil })
	if err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	return final, sb.String()
}

const (
	dukeAnswer = "The Duke owes you a favour, friend."
	dukeRepeat = "As I said, the Duke owes you."
)

// TestRunStream_ReplyCompleteEndsTurn — #687: the round that spoke the answer
// and filed the proposal marked complete ends the Turn; the follow-up round
// that would answer a second time never runs.
func TestRunStream_ReplyCompleteEndsTurn(t *testing.T) {
	p := &scriptedStreamingProvider{scriptedProvider: scriptedProvider{t: t, steps: []scriptStep{
		say(dukeAnswer, rememberCall("c1", "true")),
		say(dukeRepeat),
	}}}
	ran := 0
	var got []json.RawMessage
	l := proposalLoop(t, p, proposalStub{ran: &ran, gotArgs: &got}, true)
	results := 0
	l.OnToolResult = func(context.Context, string, string, bool) { results++ }

	final, spoken := streamRun(t, l)

	if p.calls != 1 {
		t.Errorf("provider calls = %d, want 1 (no follow-up generation)", p.calls)
	}
	if strings.TrimSpace(spoken) != dukeAnswer || final != dukeAnswer {
		t.Errorf("spoken = %q, final = %q; want %q", spoken, final, dukeAnswer)
	}
	if ran != 1 || results != 1 {
		t.Errorf("tool ran %d times, OnToolResult %d times; want 1, 1", ran, results)
	}
	if len(got) != 1 || bytes.Contains(got[0], []byte(ReplyCompleteArg)) {
		t.Errorf("handler args = %s; want one call without %s", got, ReplyCompleteArg)
	}
	rk, _ := declNamed(p.seenDecls[0], "remember_knowledge")
	if !bytes.Contains(rk.InputSchema, []byte(ReplyCompleteArg)) {
		t.Errorf("declared schema lacks the arg: %s", rk.InputSchema)
	}

	t.Run("nothing-saved result also ends the turn", func(t *testing.T) {
		p := &scriptedStreamingProvider{scriptedProvider: scriptedProvider{t: t, steps: []scriptStep{
			say(dukeAnswer, rememberCall("c1", "true")),
			say(dukeRepeat),
		}}}
		l := proposalLoop(t, p, proposalStub{out: `Already noted — "x" is already known, so no new suggestion was saved.`}, true)
		streamRun(t, l)
		if p.calls != 1 {
			t.Errorf("provider calls = %d, want 1", p.calls)
		}
	})
}

func streamingScript(t *testing.T, steps ...scriptStep) *scriptedStreamingProvider {
	return &scriptedStreamingProvider{scriptedProvider: scriptedProvider{t: t, steps: steps}}
}

// TestRunStream_OptOutLoopKeepsFollowUp — the planning-chat shape: a Loop that
// never sets EndOnReplyComplete declares no arg, leaves a model-invented key
// untouched for the handler, and keeps the follow-up round as the answer.
func TestRunStream_OptOutLoopKeepsFollowUp(t *testing.T) {
	p := streamingScript(t, say(dukeAnswer, rememberCall("c1", "true")), say(dukeRepeat))
	var got []json.RawMessage
	l := proposalLoop(t, p, proposalStub{gotArgs: &got}, false)

	final, _ := streamRun(t, l)

	if p.calls != 2 || final != dukeRepeat {
		t.Errorf("calls = %d, final = %q; want 2, %q", p.calls, final, dukeRepeat)
	}
	rk, _ := declNamed(p.seenDecls[0], "remember_knowledge")
	if bytes.Contains(rk.InputSchema, []byte(ReplyCompleteArg)) {
		t.Errorf("opt-out loop declared the arg: %s", rk.InputSchema)
	}
	if len(got) != 1 || !bytes.Contains(got[0], []byte(ReplyCompleteArg)) {
		t.Errorf("handler args = %s; want the model's input untouched", got)
	}
}

// TestRunStream_ToolErrorKeepsFollowUp: a failed proposal must still be
// spoken about, so an error result never ends the turn, mark or not.
func TestRunStream_ToolErrorKeepsFollowUp(t *testing.T) {
	p := streamingScript(t, say("Noted.", rememberCall("c1", "true")), say("I could not save that."))
	l := proposalLoop(t, p, proposalStub{err: errors.New("store down")}, true)

	_, spoken := streamRun(t, l)

	if p.calls != 2 {
		t.Fatalf("calls = %d, want 2", p.calls)
	}
	if !strings.Contains(spoken, "Noted.") || !strings.Contains(spoken, "I could not save that.") {
		t.Errorf("spoken = %q; want both rounds", spoken)
	}
	msgs := p.seenMessages[1]
	if last := msgs[len(msgs)-1]; len(last.ToolResults) != 1 || !last.ToolResults[0].IsError {
		t.Errorf("follow-up round did not get the error result: %+v", last)
	}
}

// TestRunStream_FillerPreambleKeepsAnswer: "Moment." before a proposal call is
// a filler, not the answer; a call marked false, unmarked, or marked with a
// non-true value keeps the follow-up that actually answers.
func TestRunStream_FillerPreambleKeepsAnswer(t *testing.T) {
	for _, tc := range []struct{ name, mark string }{
		{"marked false", "false"},
		{"no key", ""},
		{"wrong value", `"yes"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := streamingScript(t, say("Moment.", rememberCall("c1", tc.mark)), say(dukeAnswer))
			l := proposalLoop(t, p, proposalStub{}, true)

			_, spoken := streamRun(t, l)

			if p.calls != 2 {
				t.Errorf("calls = %d, want 2", p.calls)
			}
			mi, ai := strings.Index(spoken, "Moment."), strings.Index(spoken, dukeAnswer)
			if mi < 0 || ai < mi {
				t.Errorf("spoken = %q; want the filler, then the answer", spoken)
			}
		})
	}
}

// TestRunStream_OnePerRoundProposalsAllRun: a model that files one proposal
// per round marks only the last; every earlier round still runs and every
// proposal is filed.
func TestRunStream_OnePerRoundProposalsAllRun(t *testing.T) {
	t.Run("prose on both rounds", func(t *testing.T) {
		p := streamingScript(t,
			say("Noting the Duke.", rememberCall("a", "false")),
			say(dukeAnswer, rememberCall("b", "true")),
			say(dukeRepeat))
		ran := 0
		l := proposalLoop(t, p, proposalStub{ran: &ran}, true)
		final, _ := streamRun(t, l)
		if p.calls != 2 || ran != 2 || final != dukeAnswer {
			t.Errorf("calls = %d, ran = %d, final = %q; want 2, 2, %q", p.calls, ran, final, dukeAnswer)
		}
	})
	t.Run("last proposal without prose", func(t *testing.T) {
		p := streamingScript(t,
			say("Noting the Duke.", rememberCall("a", "false")),
			say("", rememberCall("b", "true")),
			say("Done."))
		ran := 0
		l := proposalLoop(t, p, proposalStub{ran: &ran}, true)
		final, _ := streamRun(t, l)
		if p.calls != 3 || ran != 2 || final != "Done." {
			t.Errorf("calls = %d, ran = %d, final = %q; want 3, 2, Done.", p.calls, ran, final)
		}
	})
}

// TestRunStream_MarkNeedsProseAndOnlyProposalCalls: the honor rule. No prose
// means nothing was answered; a read-only call means the model asked for a
// result it has not read. Parallel proposals need only one true.
func TestRunStream_MarkNeedsProseAndOnlyProposalCalls(t *testing.T) {
	for _, tc := range []struct {
		name      string
		step      scriptStep
		wantCalls int
		wantRan   int
	}{
		{"no prose", say("", rememberCall("c1", "true")), 2, 1},
		{"with a read-only call", say(dukeAnswer, diceCall("d1"), rememberCall("c1", "true")), 2, 1},
		{"parallel proposals, one true", say(dukeAnswer, rememberCall("c1", "false"), rememberCall("c2", "true")), 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := streamingScript(t, tc.step, say(dukeRepeat))
			ran := 0
			l := proposalLoop(t, p, proposalStub{ran: &ran}, true)
			streamRun(t, l)
			if p.calls != tc.wantCalls || ran != tc.wantRan {
				t.Errorf("calls = %d, ran = %d; want %d, %d", p.calls, ran, tc.wantCalls, tc.wantRan)
			}
		})
	}
}

// TestRun_ReplyCompleteReturnsRoundText: the batch path (dice-armed Turns run
// Loop.Run buffered) honors the mark too, and RunStream over a non-streaming
// provider forwards the round-0 answer exactly once.
func TestRun_ReplyCompleteReturnsRoundText(t *testing.T) {
	p := &scriptedProvider{t: t, steps: []scriptStep{say(dukeAnswer, rememberCall("c1", "true")), say(dukeRepeat)}}
	l := proposalLoop(t, p, proposalStub{}, true)
	final, err := l.Run(context.Background(), []Message{{Role: RoleUser, Text: "Remember the Duke owes me."}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if p.calls != 1 || final != dukeAnswer {
		t.Errorf("calls = %d, final = %q; want 1, %q", p.calls, final, dukeAnswer)
	}

	p2 := &scriptedProvider{t: t, steps: []scriptStep{say(dukeAnswer, rememberCall("c1", "true")), say(dukeRepeat)}}
	l2 := proposalLoop(t, p2, proposalStub{}, true)
	var deltas []string
	if _, err := l2.RunStream(context.Background(), nil, func(d string) error { deltas = append(deltas, d); return nil }); err != nil {
		t.Fatalf("RunStream: %v", err)
	}
	if len(deltas) != 1 || deltas[0] != dukeAnswer {
		t.Errorf("onText got %q; want the answer once", deltas)
	}
}

// TestRunStream_OverBudgetRoundIgnoresMark: an over-budget round's calls are
// refused, so its mark can never end the turn (the proposal would vanish);
// the forced final-answer round runs as before.
func TestRunStream_OverBudgetRoundIgnoresMark(t *testing.T) {
	p := streamingScript(t,
		say("", diceCall("d1")),
		say(dukeAnswer, rememberCall("c1", "true")),
		say("Final words."))
	ran := 0
	l := proposalLoop(t, p, proposalStub{ran: &ran}, true)
	l.MaxRounds = 1

	final, _ := streamRun(t, l)

	if ran != 0 {
		t.Errorf("over-budget proposal ran %d times, want 0 (refused)", ran)
	}
	if p.calls != 3 || !p.seenFinal[len(p.seenFinal)-1] || final != "Final words." {
		t.Errorf("calls = %d, last final-marked = %v, final = %q; want the final-answer round", p.calls, p.seenFinal[len(p.seenFinal)-1], final)
	}
}

// residualLogs runs l.RunStream once with the default slog logger captured and
// returns every "follow-up round spoke" record's attributes.
func residualLogs(t *testing.T, l *Loop) []map[string]string {
	t.Helper()
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(orig) })
	streamRun(t, l)
	var out []map[string]string
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var rec map[string]any
		if json.Unmarshal(line, &rec) != nil || !strings.HasPrefix(fmt.Sprint(rec["msg"]), "tool: follow-up round spoke") {
			continue
		}
		attrs := map[string]string{}
		for k, v := range rec {
			attrs[k] = fmt.Sprint(v)
		}
		out = append(out, attrs)
	}
	return out
}

// TestRunStream_ResidualLoggedWithMarkOff — #687 review: the mark ships off, so
// the INFO line for the double answer (a prose round that filed a proposal,
// then a round that spoke again) must fire with the mark off too, or an
// operator has no production signal for when to turn it on. Off, it says the
// mark was not declared; a non-proposal round followed by prose stays quiet.
func TestRunStream_ResidualLoggedWithMarkOff(t *testing.T) {
	off := proposalLoop(t, streamingScript(t, say(dukeAnswer, rememberCall("c1", "")), say(dukeRepeat)), proposalStub{}, false)
	got := residualLogs(t, off)
	if len(got) != 1 || got[0]["mark"] != "absent" || got[0]["mark_declared"] != "false" {
		t.Errorf("mark off: residual records = %v; want one with mark=absent mark_declared=false", got)
	}

	on := proposalLoop(t, streamingScript(t, say(dukeAnswer, rememberCall("c1", "false")), say(dukeRepeat)), proposalStub{}, true)
	if got := residualLogs(t, on); len(got) != 1 || got[0]["mark"] != "false" || got[0]["mark_declared"] != "true" {
		t.Errorf("mark on: residual records = %v; want one with mark=false mark_declared=true", got)
	}

	quiet := proposalLoop(t, streamingScript(t, say(dukeAnswer, rememberCall("c1", "")), say(dukeRepeat)), proposalStub{}, false)
	quiet.LogUnmarkedFollowUps = false
	if got := residualLogs(t, quiet); len(got) != 0 {
		t.Errorf("LogUnmarkedFollowUps unset (planning chat): residual records = %v; want none", got)
	}

	dice := proposalLoop(t, streamingScript(t, say("Let me roll.", diceCall("d1")), say("A twelve.")), proposalStub{}, false)
	if got := residualLogs(t, dice); len(got) != 0 {
		t.Errorf("dice round: residual records = %v; want none", got)
	}

	// (a) Error result from proposal tool + spoken follow-up: not logged.
	errRound := proposalLoop(t, streamingScript(t, say(dukeAnswer, rememberCall("c1", "")), say("Sorry, could not note that.")), proposalStub{err: errors.New("boom")}, false)
	if got := residualLogs(t, errRound); len(got) != 0 {
		t.Errorf("errored proposal round: residual records = %v; want none", got)
	}

	// (b) Proposal round followed by a silent tool round, then prose: not directly followed.
	indirect := proposalLoop(t, streamingScript(t, say(dukeAnswer, rememberCall("c1", "")), say("", diceCall("d1")), say(dukeRepeat)), proposalStub{}, false)
	if got := residualLogs(t, indirect); len(got) != 0 {
		t.Errorf("indirect follow-up: residual records = %v; want none", got)
	}

	// (c) Proposal round followed by a silent final round: did not speak again.
	silent := proposalLoop(t, streamingScript(t, say(dukeAnswer, rememberCall("c1", "")), say("")), proposalStub{}, false)
	if got := residualLogs(t, silent); len(got) != 0 {
		t.Errorf("silent follow-up: residual records = %v; want none", got)
	}
}
