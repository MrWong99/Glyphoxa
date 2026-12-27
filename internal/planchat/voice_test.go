package planchat

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/llmcall"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// These tests pin the voice surface of the planning chat (ADR-0074): a
// Planning Call's exchange is the typed chat's exchange with a handful of
// named differences, and the typed chat itself is unchanged by it.

// chatPromptGolden is the typed chat's system prompt for the Butler of
// goldenButler, byte for byte as it was before the voice surface existed. It
// is spelled out here, not derived from the package's constants, so an edit to
// the chat instructions — or to how the voice surface wraps them — fails
// loudly instead of moving the expectation along with the code.
const chatPromptGolden = "You are Glyphoxa, the Archivist, this campaign's assistant.\n\n" +
	"Helpful, dry-witted campaign butler.\n\n" +
	"You are chatting with this campaign's GM in the web app between sessions, helping with prep and planning: recalling what happened in past voice sessions, tracking plot threads, and drafting ideas for the next session.\n\n" +
	"Ground your answers in the campaign's actual records using your tools: search_transcripts for what was said in past sessions, find_node for the campaign's wiki entries, appearances_of for when an entity last came up, list_highlights for promoted moments, get_session_state for live or recent session status, and recap for a summary of recent sessions. For questions about how Glyphoxa itself works (UI screens, slash commands, Table Actions, setup, or MCP), call glyphoxa_help rather than guessing. Prefer looking things up over guessing; when the records are silent, say so and mark your own inventions clearly as suggestions.\n\n" +
	"When the GM asks you to note something down — or you have a concrete fact worth keeping — use propose_knowledge; it lands in the Proposals queue for the GM to approve, so propose freely but never claim something is already recorded when it is only proposed.\n\n" +
	"When the GM wants to prepare a scene (a place or situation with the NPCs present in it), use list_scenes to see the existing scenes and the NPC cast, then prepare_scene to save it. Answer in the language the GM writes in."

// goldenStore is a fake store whose Butler renders [chatPromptGolden].
func goldenStore() *fakeStore {
	st := newFakeStore(uuid.New())
	st.butler.Title = "the Archivist"
	return st
}

// systemPrompt is the system message of one provider request.
func systemPrompt(t *testing.T, req llm.Request) string {
	t.Helper()
	if len(req.Messages) == 0 || req.Messages[0].Role != llm.RoleSystem {
		t.Fatalf("request does not open with a system message: %+v", req.Messages)
	}
	return req.Messages[0].Text
}

// voiceExchange runs one Planning Call exchange over st with a plain ctx.
func voiceExchange(t *testing.T, eng *Engine, st *fakeStore, text string, opts VoiceOptions) (Result, *collectEvents, error) {
	t.Helper()
	ev := &collectEvents{}
	res, err := eng.VoiceExchange(context.Background(), uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID, text, ev, opts)
	return res, ev, err
}

// usageSpy is a call's spend meter: it records the usage it is handed.
type usageSpy struct {
	mu       sync.Mutex
	calls    int
	in, out  int
	provider observe.Provider
	model    string
}

func (u *usageSpy) LLMTokens(provider observe.Provider, model string, in, out int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.calls++
	u.in += in
	u.out += out
	u.provider, u.model = provider, model
}
func (u *usageSpy) TTSCharacters(observe.Provider, string, int)     {}
func (u *usageSpy) STTAudioSeconds(observe.Provider, time.Duration) {}

// ledgerTokens sums the LLM tokens the exchange flushed to the Usage Ledger.
func ledgerTokens(st *fakeStore) (in, out int64) {
	for _, r := range st.usage {
		in += r.LLMInputTokens
		out += r.LLMOutputTokens
	}
	return in, out
}

// The refactor's safety pin: the typed chat sends the exact system prompt it
// sent before a Planning Call could share its exchange path.
func TestExchange_SystemPromptIsByteIdenticalToTheChatGolden(t *testing.T) {
	st := goldenStore()
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("A plan.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if err := exchange(t, eng, st); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if got := systemPrompt(t, provider.reqs[0]); got != chatPromptGolden {
		t.Errorf("typed chat system prompt changed:\n got: %q\nwant: %q", got, chatPromptGolden)
	}
}

// A Planning Call's system prompt is the typed chat's, unchanged, with the
// voice instructions behind it: one prefix, so the two surfaces cannot drift.
func TestVoiceExchange_SystemPromptIsTheChatPrefixPlusVoiceInstructions(t *testing.T) {
	st := goldenStore()
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	got := systemPrompt(t, provider.reqs[0])
	addendum, ok := strings.CutPrefix(got, chatPromptGolden)
	if !ok {
		t.Fatalf("voice system prompt does not start with the typed chat's:\n%q", got)
	}
	if !strings.HasPrefix(addendum, "\n\nRight now you are not typing: this conversation is a live voice call in Discord") {
		t.Errorf("voice addendum does not open as specified: %q", addendum)
	}
	for _, want := range []string{
		"read aloud by a speech synthesizer, sentence by sentence",
		"- Keep it short: one to three sentences unless you are asked for more.",
		"- Plain spoken sentences only. No markdown, no lists, no headings, no emoji, no URLs, no code, and never read out ids.",
		"- Before you call a tool, first say one short sentence that you are looking it up",
		"- What you hear is a speech-to-text transcript: names may be misspelled.",
		"- The person speaking is usually the GM; sometimes other people in the call speak to you too.",
		"- Answer in the language the last speaker spoke, whatever language earlier turns were in.",
	} {
		if !strings.Contains(addendum, want) {
			t.Errorf("voice addendum lacks %q", want)
		}
	}
}

// The last voice instruction follows what the caller actually heard: told the
// call was opened, the Butler must not introduce itself again; told it was not
// (the greeting was cut, or the caller spoke first), the first answer carries
// the introduction. No option at all reads as greeted.
func TestVoiceExchange_GreetedOptionSwitchesTheLastInstruction(t *testing.T) {
	const greetedLine = "- You already opened this call by greeting the caller and saying what you can do. Do not introduce yourself again."
	const ungreetedLine = "- You have not introduced yourself in this call yet: start this answer with one short sentence on what you can help with here, then answer."
	cases := []struct {
		name    string
		greeted func() bool
		want    string
		wantNot string
	}{
		{"no option reads as greeted", nil, greetedLine, ungreetedLine},
		{"greeted", func() bool { return true }, greetedLine, ungreetedLine},
		{"not greeted yet", func() bool { return false }, ungreetedLine, greetedLine},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := goldenStore()
			provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
			eng, _, _ := newTestEngine(t, st, provider)

			if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{Greeted: tc.greeted}); err != nil {
				t.Fatalf("VoiceExchange: %v", err)
			}
			got := systemPrompt(t, provider.reqs[0])
			if !strings.HasSuffix(got, "\n"+tc.want) {
				t.Errorf("system prompt does not end with %q:\n%q", tc.want, got)
			}
			if strings.Contains(got, tc.wantNot) {
				t.Errorf("system prompt also carries the other closing line %q", tc.wantNot)
			}
		})
	}
}

// Both surfaces declare the same tools for the same grants: a Planning Call
// has the planning chat's belt, on the chat grant surface (the fake store
// refuses any other surface).
func TestVoiceExchange_DeclaresTheSameToolsAsTheTypedChat(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.grants = []storage.ToolGrant{
		{AgentID: st.butler.ID, ToolName: "search_transcripts", Surface: storage.GrantSurfaceChat},
		{AgentID: st.butler.ID, ToolName: "prepare_scene", Surface: storage.GrantSurfaceChat},
		proposeGrant(st),
	}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Typed."), textDone("Spoken.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if err := exchange(t, eng, st); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if _, _, err := voiceExchange(t, eng, st, "And by voice?", VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if len(provider.reqs[0].Tools) != 4 {
		t.Fatalf("typed chat declared %d tools, want the 3 granted + glyphoxa_help", len(provider.reqs[0].Tools))
	}
	if !reflect.DeepEqual(provider.reqs[0].Tools, provider.reqs[1].Tools) {
		t.Errorf("tool declarations differ between the surfaces:\n typed: %+v\n voice: %+v", provider.reqs[0].Tools, provider.reqs[1].Tools)
	}
}

// An exchange marked WithoutScenes (a Planning Call open to everyone in the
// channel) is never offered the Scene tools, whatever the Butler is granted:
// the mark the typed chat sets for guests works the same on the voice surface.
func TestVoiceExchange_WithoutScenesDeclaresNoSceneTool(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.grants = []storage.ToolGrant{
		{AgentID: st.butler.ID, ToolName: "list_scenes", Surface: storage.GrantSurfaceChat},
		{AgentID: st.butler.ID, ToolName: "prepare_scene", Surface: storage.GrantSurfaceChat},
		proposeGrant(st),
	}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("I cannot prepare scenes here.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if _, err := eng.VoiceExchange(WithoutScenes(context.Background()), uuid.New(), storage.Campaign{ID: st.butler.CampaignID},
		st.thread.ID, "Prepare the harbour scene.", &collectEvents{}, VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	var names []string
	for _, d := range provider.reqs[0].Tools {
		names = append(names, d.Name)
	}
	if !slices.Equal(names, []string{"glyphoxa_help", "propose_knowledge"}) {
		t.Errorf("declared tools = %v, want [glyphoxa_help propose_knowledge]", names)
	}
}

// The engine hands its two store reads to SelectPlanningVoice (whose ladder is
// table-tested in llmbuild). Pinned here: with no Planning Voice Model choice
// the result IS the chat resolution at every rung, and a choice outranks it.
func TestResolvePlanningVoiceLLM_Ladder(t *testing.T) {
	st := newFakeStore(uuid.New())
	tenantID := uuid.New()
	eng, _, _ := newTestEngine(t, st, &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("x")}})
	ctx := context.Background()

	sameAsChat := func(rung string) {
		t.Helper()
		chat, err := eng.ResolveChatLLM(ctx, tenantID, st.butler)
		if err != nil {
			t.Fatalf("%s: ResolveChatLLM: %v", rung, err)
		}
		voice, err := eng.ResolvePlanningVoiceLLM(ctx, tenantID, st.butler)
		if err != nil {
			t.Fatalf("%s: ResolvePlanningVoiceLLM: %v", rung, err)
		}
		if !reflect.DeepEqual(chat, voice) {
			t.Fatalf("%s: planning voice = %+v, want the chat resolution %+v", rung, voice, chat)
		}
	}
	sameAsChat("deployment default")
	st.tenant[storage.ComponentLLM] = storage.ProviderConfig{Provider: "groq", Model: "voice-model"}
	sameAsChat("same as voice")
	st.tenant[storage.ComponentChatLLM] = storage.ProviderConfig{Provider: "groq", Model: "chat-model", CredentialsLast4: "env"}
	sameAsChat("chat choice")

	// A row on a provider that is not a chat provider is no choice: ignored.
	st.tenant[storage.ComponentPlanningVoiceLLM] = storage.ProviderConfig{Provider: "openai", Model: "gpt-5", CredentialsLast4: "env"}
	sameAsChat("unusable planning voice row")

	// The Planning Voice Model choice outranks the chat choice; with no model
	// of its own it runs the provider's fast default.
	st.tenant[storage.ComponentPlanningVoiceLLM] = storage.ProviderConfig{Provider: "anthropic", CredentialsLast4: "env"}
	sel, err := eng.ResolvePlanningVoiceLLM(ctx, tenantID, st.butler)
	if err != nil {
		t.Fatalf("ResolvePlanningVoiceLLM: %v", err)
	}
	if sel.Source != llmbuild.ChatSourcePlanningVoice || sel.Provider != "anthropic" ||
		sel.Model != llmbuild.DefaultPlanningVoiceModel("anthropic") || sel.StoredModel != "" {
		t.Fatalf("planning voice choice = %+v, want anthropic on its planning voice default", sel)
	}
	// The typed chat's resolution does not see it.
	if chat, err := eng.ResolveChatLLM(ctx, tenantID, st.butler); err != nil || chat.Source != llmbuild.ChatSourceChoice || chat.Model != "chat-model" {
		t.Fatalf("chat resolution with a planning voice choice = (%+v, %v), want the chat choice untouched", chat, err)
	}

	// A failed read is an error, never a silent default.
	st.listErr = errors.New("db down")
	if _, err := eng.ResolvePlanningVoiceLLM(ctx, tenantID, st.butler); err == nil {
		t.Fatal("a failed provider-config read resolved to a model")
	}
}

// A Planning Call runs the Planning Voice Model when the Tenant chose one,
// while the typed chat of the same Tenant keeps its own model.
func TestVoiceExchange_RunsThePlanningVoiceModelWhileTheChatKeepsItsOwn(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.tenant[storage.ComponentChatLLM] = storage.ProviderConfig{Provider: "groq", Model: "openai/gpt-oss-120b", CredentialsLast4: "env"}
	st.tenant[storage.ComponentPlanningVoiceLLM] = storage.ProviderConfig{Provider: "anthropic", CredentialsLast4: "env"}
	spy := &modelSpy{scriptedProvider: scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Spoken."), textDone("Typed.")}}}
	eng, built := chatEngine(st, nil, spy)

	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if built.id != "anthropic" || spy.models[0] != llmbuild.DefaultPlanningVoiceModel("anthropic") {
		t.Errorf("voice exchange ran %s/%s, want anthropic on its planning voice default", built.id, spy.models[0])
	}
	if err := exchange(t, eng, st); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if built.id != "groq" || spy.models[1] != "openai/gpt-oss-120b" {
		t.Errorf("typed exchange ran %s/%s, want the chat choice groq/openai/gpt-oss-120b", built.id, spy.models[1])
	}
}

// With no Planning Voice Model choice a Planning Call runs whatever the
// Planning chat runs.
func TestVoiceExchange_NoPlanningVoiceChoiceRunsTheChatModel(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.tenant[storage.ComponentChatLLM] = storage.ProviderConfig{Provider: "anthropic", Model: "claude-opus-5-5", CredentialsLast4: "env"}
	spy := oneReply()
	eng, built := chatEngine(st, nil, spy)

	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if built.id != "anthropic" || spy.models[0] != "claude-opus-5-5" {
		t.Errorf("voice exchange ran %s/%s, want the chat choice anthropic/claude-opus-5-5", built.id, spy.models[0])
	}
}

// What is heard and what is answered land in the planning thread like a typed
// exchange's rows. The sentence the Butler says before a tool call is spoken
// (it streams) but is not part of the stored answer: the row is the final
// round's text, as in the typed chat.
func TestVoiceExchange_PersistsBothRowsWithoutTheToolRoundPreamble(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.grants = []storage.ToolGrant{{AgentID: st.butler.ID, ToolName: "search_transcripts", Surface: storage.GrantSurfaceChat}}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventText, Text: "Let me look that up."},
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "search_transcripts", Input: []byte(`{"query":"the cult"}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("The cult last appeared at the docks."),
	}}
	eng, searcher, _ := newTestEngine(t, st, provider)

	res, ev, err := voiceExchange(t, eng, st, "  What happened with the cult?  ", VoiceOptions{})
	if err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if len(searcher.transcriptQueries) != 1 {
		t.Fatalf("transcript searches = %v, want the one the model asked for", searcher.transcriptQueries)
	}
	if len(st.messages) != 2 {
		t.Fatalf("thread rows = %+v, want the utterance and the answer", st.messages)
	}
	if st.messages[0].Role != storage.PlanningRoleUser || st.messages[0].Content != "What happened with the cult?" {
		t.Errorf("user row = %s %q, want the trimmed utterance", st.messages[0].Role, st.messages[0].Content)
	}
	if st.messages[1].Role != storage.PlanningRoleAssistant || st.messages[1].Content != "The cult last appeared at the docks." {
		t.Errorf("assistant row = %s %q, want the final round's text only", st.messages[1].Role, st.messages[1].Content)
	}
	if res.AssistantMessage.ID != st.messages[1].ID || res.UserMessage.ID != st.messages[0].ID {
		t.Errorf("result does not carry the persisted rows")
	}
	if spoken := ev.text.String(); !strings.Contains(spoken, "Let me look that up.") || !strings.Contains(spoken, "The cult last appeared at the docks.") {
		t.Errorf("streamed text = %q, want the tool-round sentence and the answer", spoken)
	}
	// The first utterance titles an unnamed thread, as a typed message does.
	if res.Thread.Title != "What happened with the cult?" {
		t.Errorf("auto-title = %q", res.Thread.Title)
	}
}

// A turn cut while the answer is streaming (somebody spoke over the Butler)
// keeps what had streamed as the reply, on a ctx the cancel does not reach —
// the typed chat's Stop rule.
func TestVoiceExchange_CancelMidStreamKeepsThePartialReply(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{{
		{Type: llm.EventText, Text: "The docks are "},
		{Type: llm.EventText, Text: "guarded by the watch."},
		{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}},
		{Type: llm.EventDone, StopReason: "end_turn"},
	}}}
	eng, _, _ := newTestEngine(t, st, provider)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res, err := eng.VoiceExchange(ctx, uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID,
		"Who guards the docks?", &stopEvents{cancel: cancel}, VoiceOptions{})
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	if len(st.messages) != 2 || st.messages[1].Role != storage.PlanningRoleAssistant || st.messages[1].Content != "The docks are" {
		t.Fatalf("thread rows = %+v, want the utterance and the partial reply", st.messages)
	}
	if res.AssistantMessage.ID != st.messages[1].ID {
		t.Errorf("result does not carry the persisted partial reply")
	}
}

// A turn cut before the Butler said anything leaves the utterance in the
// thread without a reply — the dangling turn the next utterance follows.
func TestVoiceExchange_CancelBeforeAnyTextLeavesTheUtteranceDangling(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("never heard")}}
	eng, _, _ := newTestEngine(t, st, provider)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res, err := eng.VoiceExchange(ctx, uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID,
		"Who guards the docks?", &stopEvents{cancel: cancel, stopFirst: true}, VoiceOptions{})
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	if len(st.messages) != 1 || st.messages[0].Role != storage.PlanningRoleUser {
		t.Fatalf("thread rows = %+v, want only the utterance", st.messages)
	}
	if res.UserMessage.ID != st.messages[0].ID || res.AssistantMessage.ID != uuid.Nil {
		t.Errorf("result = %+v, want the utterance row and no reply", res)
	}
}

// The exchange's LLM usage reaches the call's spend meter as well as the Usage
// Ledger — and the ledger exactly once, so nothing is billed twice.
func TestVoiceExchange_UsageReachesTheCallMeterAndTheLedgerOnce(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)
	meter := &usageSpy{}

	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{Usage: meter}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if meter.calls != 1 || meter.in != 10 || meter.out != 5 {
		t.Errorf("call meter saw %d reports, %d/%d tokens; want one report of 10/5", meter.calls, meter.in, meter.out)
	}
	if meter.provider != observe.ProviderGemini || meter.model == "" {
		t.Errorf("call meter usage attributed to %q/%q, want gemini and its model", meter.provider, meter.model)
	}
	if len(st.usage) != 1 {
		t.Fatalf("ledger rows = %+v, want exactly one", st.usage)
	}
	if in, out := ledgerTokens(st); in != 10 || out != 5 {
		t.Errorf("ledger tokens = %d/%d, want 10/5", in, out)
	}
}

// The recap Tool's own model calls are the exchange's spend, so they count
// against the call's caps too.
func TestVoiceExchange_RecapToolSpendReachesTheCallMeter(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.grants = []storage.ToolGrant{{AgentID: st.butler.ID, ToolName: "recap", Surface: storage.GrantSurfaceChat}}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "recap", Input: []byte(`{"sessions":1}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("Last time, the party met Bart."),
	}}
	eng := NewEngine(st, nil, &fakeSearcher{}, &fakeWriter{}, &meteringRecapper{}, billing.NewOffSession(st, nil, nil), nil, nil,
		WithProviderFactory(func(string, string) (llm.Provider, error) { return provider, nil }))
	meter := &usageSpy{}

	if _, _, err := voiceExchange(t, eng, st, "What happened last time?", VoiceOptions{Usage: meter}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if meter.in < 7000 {
		t.Errorf("call meter input tokens = %d, want >= 7000 (the recap Tool's tokens included)", meter.in)
	}
}

// A caller that has no meter may hand over a nil pointer wrapped in the
// interface; that reads as "no meter", not as a meter to dereference.
func TestVoiceExchange_NilMeterPointerIsNoMeter(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	var none *usageSpy
	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{Usage: none}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if in, _ := ledgerTokens(st); in != 10 {
		t.Errorf("ledger input tokens = %d, want the exchange metered as usual", in)
	}
}

// The allowance gate is the typed chat's: an exhausted allowance refuses the
// exchange before anything is persisted or spent.
func TestVoiceExchange_AllowanceExhaustedRefusesBeforeAnything(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("never reached")}}
	eng, _, _ := newTestEngine(t, st, provider, withAllowance(exhaustedAllowance{}))
	meter := &usageSpy{}

	_, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{Usage: meter})
	if !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("err = %v, want ErrAllowanceExhausted", err)
	}
	if provider.calls != 0 || len(st.messages) != 0 || meter.calls != 0 {
		t.Errorf("provider calls = %d, thread rows = %d, meter reports = %d; want nothing spent or persisted",
			provider.calls, len(st.messages), meter.calls)
	}
}

// The priced-only rule of the Platform Key covers the Planning Voice Model
// choice as it covers the chat choice: a free-text model without a price row
// does not run on the Platform Key. The typed chat of the same Tenant, whose
// ladder never sees that row, is not affected.
func TestVoiceExchange_UnpricedPlanningVoiceModelOnThePlatformKeyIsRefused(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.tenant[storage.ComponentPlanningVoiceLLM] = storage.ProviderConfig{Provider: "anthropic", Model: "claude-not-priced-9", CredentialsLast4: "env"}
	spy := oneReply()
	eng, built := chatEngine(st, nil, spy)

	_, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{})
	if !errors.Is(err, ErrUnpricedOnPlatformKey) {
		t.Fatalf("err = %v, want ErrUnpricedOnPlatformKey", err)
	}
	if built.calls != 0 || spy.calls != 0 || len(st.messages) != 0 {
		t.Errorf("built = %d, provider calls = %d, thread rows = %d; want a refusal before anything", built.calls, spy.calls, len(st.messages))
	}
	if err := exchange(t, eng, st); err != nil {
		t.Fatalf("typed Exchange with an unpriced planning voice choice: %v", err)
	}
}

// The same free-text model on the Tenant's OWN key in that provider's slot is
// the Tenant's business.
func TestVoiceExchange_UnpricedPlanningVoiceModelOnTheTenantsOwnKeyRuns(t *testing.T) {
	cipher := testCipher(t)
	st := newFakeStore(uuid.New())
	st.tenant[storage.ComponentPlanningVoiceLLM] = storage.ProviderConfig{Provider: "anthropic", Model: "claude-not-priced-9", CredentialsLast4: "env"}
	st.tenant[storage.ComponentLLM] = sealed(t, cipher, "anthropic", "", "test-anthropic-own-key-5151")
	spy := oneReply()
	eng, built := chatEngine(st, cipher, spy)

	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if built.key != "test-anthropic-own-key-5151" || spy.models[0] != "claude-not-priced-9" {
		t.Errorf("built with key %q, model %q; want the Tenant's own key and the free-text model", built.key, spy.models[0])
	}
}

// The usage log line says which surface an exchange ran on, so a pod log
// tells a Planning Call's spend from the typed chat's.
func TestExchange_UsageLogNamesTheSurface(t *testing.T) {
	var logs bytes.Buffer
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Typed."), textDone("Spoken.")}}
	eng := NewEngine(st, nil, &fakeSearcher{}, &fakeWriter{}, fakeRecapper{}, billing.NewOffSession(st, nil, nil), nil,
		slog.New(slog.NewTextHandler(&logs, nil)),
		WithProviderFactory(func(string, string) (llm.Provider, error) { return provider, nil }))

	if err := exchange(t, eng, st); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if _, _, err := voiceExchange(t, eng, st, "And by voice?", VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "planchat: llm usage") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "surface=chat") || !strings.Contains(lines[1], "surface=voice") {
		t.Errorf("usage log lines = %q, want surface=chat then surface=voice", lines)
	}
}

// thinkingProvider accepts a request and then says nothing until the request
// is cancelled: a model still thinking when the turn is cut. No usage event
// ever arrives, exactly like a provider whose stream was torn down.
type thinkingProvider struct {
	started chan struct{}
	once    sync.Once
}

func (p *thinkingProvider) Complete(ctx context.Context, _ llm.Request) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	p.once.Do(func() { close(p.started) })
	return ch, nil
}

// cutWhileThinking runs run against a provider that never answers, cancels the
// exchange once the request is out, and returns run's error.
func cutWhileThinking(t *testing.T, provider *thinkingProvider, run func(ctx context.Context) error) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	select {
	case <-provider.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the provider was never asked")
	}
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the exchange did not return after its ctx was cancelled")
		return nil
	}
}

// A Planning Call turn cut before the provider reported any usage is still
// metered: the request was sent and is billed, so an estimate of its input
// reaches the Usage Ledger and the call's meter. Without it a caller who keeps
// interrupting the Butler would spend the platform's money unseen.
func TestVoiceExchange_CutBeforeUsageRecordsAnInputEstimate(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &thinkingProvider{started: make(chan struct{})}
	eng, _, _ := newTestEngine(t, st, provider)
	meter := &usageSpy{}
	const utterance = "Who guards the docks at night?"

	err := cutWhileThinking(t, provider, func(ctx context.Context) error {
		_, err := eng.VoiceExchange(ctx, uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID,
			utterance, &collectEvents{}, VoiceOptions{Usage: meter})
		return err
	})
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	// No chat-grant tools are granted, so the request was the system prompt,
	// the utterance, and the always-on glyphoxa_help tool declaration.
	if in, out := ledgerTokens(st); in <= int64(llmcall.EstimateTokens(utf8.RuneCountInString(voicePrefix(st.butler, true, false))+utf8.RuneCountInString(utterance))) || out != 0 {
		t.Errorf("ledger tokens = %d/%d, want a positive input estimate exceeding the prompt alone and no output", in, out)
	}
	if in, _ := ledgerTokens(st); meter.calls != 1 || int64(meter.in) != in || meter.out != 0 {
		t.Errorf("call meter saw %d reports of %d/%d tokens, want one matching ledger %d/0", meter.calls, meter.in, meter.out, in)
	}
	if len(st.messages) != 1 || st.messages[0].Role != storage.PlanningRoleUser {
		t.Errorf("thread rows = %+v, want only the utterance", st.messages)
	}
}

// A turn cut after a tool round is estimated on what the CUT round was sent:
// the earlier round reported its usage and is not counted again, and the
// tool's result — most of the second request — is part of the estimate.
func TestVoiceExchange_CutInALaterRoundEstimatesThatRoundOnly(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.grants = []storage.ToolGrant{{AgentID: st.butler.ID, ToolName: "recap", Surface: storage.GrantSurfaceChat}}
	first := &scriptedProvider{scripts: [][]llm.StreamEvent{{
		{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "recap", Input: []byte(`{"sessions":1}`)}},
		{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 40, OutputTokens: 8}},
		{Type: llm.EventDone, StopReason: "tool_use"},
	}}}
	thinking := &thinkingProvider{started: make(chan struct{})}
	provider := &roundsProvider{rounds: []llm.Provider{first, thinking}}
	eng, _, _ := newTestEngine(t, st, provider)

	err := cutWhileThinking(t, thinking, func(ctx context.Context) error {
		_, err := eng.VoiceExchange(ctx, uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID,
			"What happened last time?", &collectEvents{}, VoiceOptions{})
		return err
	})
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	in, out := ledgerTokens(st)
	if out != 8 {
		t.Errorf("ledger output tokens = %d, want the first round's 8", out)
	}
	// The recap result alone ("Last session: the party met Bart.") is 33 runes;
	// with the system prompt in front the second request estimates to far more
	// than the first round's reported 40.
	estimate := in - 40
	if floor := int64(llmcall.EstimateTokens(utf8.RuneCountInString(voicePrefix(st.butler, true, false)))); estimate <= floor {
		t.Errorf("estimate for the cut round = %d tokens, want more than the system prompt's %d (the tool result and declarations count)", estimate, floor)
	}
}

// roundsProvider answers the n-th request with the n-th provider.
type roundsProvider struct {
	mu     sync.Mutex
	next   int
	rounds []llm.Provider
}

func (p *roundsProvider) Complete(ctx context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	round := p.rounds[min(p.next, len(p.rounds)-1)]
	p.next++
	p.mu.Unlock()
	return round.Complete(ctx, req)
}

// The typed chat keeps ADR-0045's rule: a Stop before the provider reported
// usage meters nothing, never an estimate.
func TestExchange_StopBeforeUsageRecordsNoEstimate(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &thinkingProvider{started: make(chan struct{})}
	eng, _, _ := newTestEngine(t, st, provider)

	err := cutWhileThinking(t, provider, func(ctx context.Context) error {
		_, err := eng.Exchange(ctx, uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID,
			"Who guards the docks at night?", &collectEvents{})
		return err
	})
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	if in, out := ledgerTokens(st); in != 0 || out != 0 {
		t.Errorf("ledger tokens = %d/%d, want none for a typed Stop without reported usage", in, out)
	}
}

// A voice exchange that ran to its end is metered by what the provider
// reported and by nothing else: the estimate is for a cut round only.
func TestVoiceExchange_CompletedExchangeRecordsNoEstimate(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	// The ctx is cancelled as the last delta lands: the round had finished.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := eng.VoiceExchange(ctx, uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID,
		"Who guards the docks?", &cancelAfterText{cancel: cancel}, VoiceOptions{}); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if in, out := ledgerTokens(st); in != 10 || out != 5 {
		t.Errorf("ledger tokens = %d/%d, want the reported 10/5 only", in, out)
	}
}

// What the Butler may say it can do when it opens a call is read from the same
// grant filtering an exchange runs: the granted chat tools that exist, minus
// what the ctx withholds. Reading it asks no model and spends nothing.
func TestVoiceGreetingFacts_NamesTheButlerAndItsUsableTools(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.grants = []storage.ToolGrant{
		{AgentID: st.butler.ID, ToolName: "search_transcripts", Surface: storage.GrantSurfaceChat},
		{AgentID: st.butler.ID, ToolName: "find_node", Surface: storage.GrantSurfaceChat},
		{AgentID: st.butler.ID, ToolName: "list_scenes", Surface: storage.GrantSurfaceChat},
		{AgentID: st.butler.ID, ToolName: "prepare_scene", Surface: storage.GrantSurfaceChat},
		// A grant for a tool the chat belt does not hold grants nothing.
		{AgentID: st.butler.ID, ToolName: "web_search", Surface: storage.GrantSurfaceChat},
		// Another Agent's grant is not the Butler's.
		{AgentID: uuid.New(), ToolName: "recap", Surface: storage.GrantSurfaceChat},
	}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("never asked")}}
	eng, _, _ := newTestEngine(t, st, provider)
	campaign := storage.Campaign{ID: st.butler.CampaignID}

	cases := []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{"the GM's call", context.Background(), []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene", "search_transcripts"}},
		{"scenes withheld", WithoutScenes(context.Background()), []string{"find_node", "glyphoxa_help", "search_transcripts"}},
		{"transcripts withheld", WithoutTranscripts(context.Background()), []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts, err := eng.VoiceGreetingFacts(tc.ctx, uuid.New(), campaign)
			if err != nil {
				t.Fatalf("VoiceGreetingFacts: %v", err)
			}
			if facts.ButlerName != "Glyphoxa" {
				t.Errorf("butler name = %q, want Glyphoxa", facts.ButlerName)
			}
			if !slices.Equal(facts.Tools, tc.want) {
				t.Errorf("tools = %v, want %v", facts.Tools, tc.want)
			}
		})
	}
	if provider.calls != 0 || len(st.usage) != 0 || len(st.messages) != 0 {
		t.Errorf("provider calls = %d, ledger rows = %d, thread rows = %d; want a read that spends and writes nothing",
			provider.calls, len(st.usage), len(st.messages))
	}
}

// A Butler with no chat grants has a name and nothing to offer; a Campaign
// without a Butler is an error the caller turns into its generic greeting.
func TestVoiceGreetingFacts_NoGrantsAndNoButler(t *testing.T) {
	st := newFakeStore(uuid.New())
	eng, _, _ := newTestEngine(t, st, &scriptedProvider{})

	facts, err := eng.VoiceGreetingFacts(context.Background(), uuid.New(), storage.Campaign{ID: st.butler.CampaignID})
	if err != nil || facts.ButlerName != "Glyphoxa" || !slices.Equal(facts.Tools, []string{"glyphoxa_help"}) {
		t.Fatalf("facts = (%+v, %v), want the name and only always-on glyphoxa_help", facts, err)
	}
	if _, err := eng.VoiceGreetingFacts(context.Background(), uuid.New(), storage.Campaign{ID: uuid.New()}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound for a campaign without a Butler", err)
	}
}
