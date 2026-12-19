package planchat

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// These tests pin what a Planning Call that is open to everyone in the channel
// (ADR-0074) changes in an exchange: the thread is marked as holding other
// people's speech before the first such turn is stored, and an exchange that
// runs without the Scene tools is told so.

// openCall is the option set of an exchange of a call open to everyone.
var openCall = VoiceOptions{OpenToAll: true}

// The first exchange of an open call marks the thread BEFORE it stores what
// was heard, and hands the marked thread back.
func TestVoiceExchange_OpenCallMarksTheThreadBeforeTheUserTurn(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	res, _, err := voiceExchange(t, eng, st, "Who guards the docks?", openCall)
	if err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if want := []string{"mark", storage.PlanningRoleUser, storage.PlanningRoleAssistant}; !slices.Equal(st.writes, want) {
		t.Errorf("thread writes = %v, want %v", st.writes, want)
	}
	if !st.thread.OpenCallSpeech {
		t.Error("the thread is not marked after an open-call exchange")
	}
	if !res.Thread.OpenCallSpeech {
		t.Error("the exchange's result carries the thread unmarked")
	}
}

// Fail closed: when the mark cannot be written the exchange fails, nothing is
// stored and the model is never called. Other people's speech must not land in
// a thread the export gate cannot see.
func TestVoiceExchange_OpenCallMarkFailureStoresNothing(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.thread.Title = "Docks"
	markErr := errors.New("db down")
	st.markErr = markErr
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	_, ev, err := voiceExchange(t, eng, st, "Who guards the docks?", openCall)
	if !errors.Is(err, markErr) {
		t.Fatalf("VoiceExchange = %v, want the mark's failure", err)
	}
	if len(st.messages) != 0 || len(st.writes) != 0 {
		t.Errorf("a failed mark still wrote to the thread: messages %+v, writes %v", st.messages, st.writes)
	}
	if provider.calls != 0 || ev.text.Len() != 0 {
		t.Errorf("a failed mark still reached the model: %d calls, text %q", provider.calls, ev.text.String())
	}
	if st.thread.OpenCallSpeech {
		t.Error("the thread reads marked although the write failed")
	}
}

// A thread that is already marked is not written again: every exchange of an
// open call after the first skips the write.
func TestVoiceExchange_OpenCallSkipsTheMarkOnAMarkedThread(t *testing.T) {
	st := newFakeStore(uuid.New())
	// Would fail the exchange if the engine tried to write the mark again.
	st.thread.OpenCallSpeech = true
	st.markErr = errors.New("the mark must not be written twice")
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	res, _, err := voiceExchange(t, eng, st, "Who guards the docks?", openCall)
	if err != nil {
		t.Fatalf("VoiceExchange on a marked thread: %v", err)
	}
	if st.marks != 0 {
		t.Errorf("mark writes = %d, want none on a marked thread", st.marks)
	}
	if !res.Thread.OpenCallSpeech {
		t.Error("the exchange's result lost the mark")
	}
}

// Two exchanges of one open call write the mark once.
func TestVoiceExchange_OpenCallMarksOncePerThread(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	for _, heard := range []string{"Who guards the docks?", "And at night?"} {
		if _, _, err := voiceExchange(t, eng, st, heard, openCall); err != nil {
			t.Fatalf("VoiceExchange(%q): %v", heard, err)
		}
	}
	if st.marks != 1 {
		t.Errorf("mark writes = %d over two exchanges, want 1", st.marks)
	}
}

// A repeated utterance reuses the dangling turn instead of appending one. The
// thread is marked all the same: the open call is writing to it.
func TestVoiceExchange_OpenCallMarksWhenItReusesADanglingTurn(t *testing.T) {
	st := newFakeStore(uuid.New())
	st.thread.Title = "Docks"
	st.messages = []storage.PlanningMessage{{ID: uuid.New(), Role: storage.PlanningRoleUser, Content: "Who guards the docks?"}}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", openCall); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if want := []string{"mark", storage.PlanningRoleAssistant}; !slices.Equal(st.writes, want) {
		t.Errorf("thread writes = %v, want %v", st.writes, want)
	}
}

// An exchange refused before anything is stored leaves the thread unmarked:
// the mark belongs to the first WRITE of an open call, not to its start.
func TestVoiceExchange_OpenCallRefusedBeforeTheWriteDoesNotMark(t *testing.T) {
	st := newFakeStore(uuid.New())
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("unreachable")}}
	eng, _, _ := newTestEngine(t, st, provider, withAllowance(exhaustedAllowance{}))

	if _, _, err := voiceExchange(t, eng, st, "Who guards the docks?", openCall); !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("VoiceExchange = %v, want ErrAllowanceExhausted", err)
	}
	if st.marks != 0 || st.thread.OpenCallSpeech {
		t.Errorf("a refused exchange marked the thread (%d writes)", st.marks)
	}
}

// Only an open call marks. The typed chat never does, a call that hears the
// Game Master alone never does, and the mark does not follow the Scene tools:
// an exchange without them is not thereby an open call's.
func TestExchange_OnlyAnOpenCallMarksTheThread(t *testing.T) {
	cases := []struct {
		name string
		run  func(eng *Engine, st *fakeStore) error
	}{
		{"typed chat", func(eng *Engine, st *fakeStore) error {
			_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID, "Plan it", &collectEvents{})
			return err
		}},
		{"typed chat without the Scene tools", func(eng *Engine, st *fakeStore) error {
			_, err := eng.Exchange(WithoutScenes(context.Background()), uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID, "Plan it", &collectEvents{})
			return err
		}},
		{"call that hears only the Game Master", func(eng *Engine, st *fakeStore) error {
			_, err := eng.VoiceExchange(context.Background(), uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID, "Plan it", &collectEvents{}, VoiceOptions{})
			return err
		}},
		{"call exchange without the Scene tools", func(eng *Engine, st *fakeStore) error {
			_, err := eng.VoiceExchange(WithoutScenes(context.Background()), uuid.New(), storage.Campaign{ID: st.butler.CampaignID}, st.thread.ID, "Plan it", &collectEvents{}, VoiceOptions{})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore(uuid.New())
			// Would fail the exchange if the engine tried to write the mark.
			st.markErr = errors.New("this exchange must not mark the thread")
			provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("A plan.")}}
			eng, _, _ := newTestEngine(t, st, provider)

			if err := tc.run(eng, st); err != nil {
				t.Fatalf("exchange: %v", err)
			}
			if st.thread.OpenCallSpeech || st.marks != 0 {
				t.Errorf("the thread was marked (%d writes)", st.marks)
			}
		})
	}
}

// The mark says nothing about the Scene tools: an open call's exchange that is
// not marked WithoutScenes (every merged fragment came from the Game Master)
// still declares them, and still marks the thread.
func TestVoiceExchange_OpenCallKeepsTheSceneToolsUnlessWithheld(t *testing.T) {
	st := sceneGrantedStore()
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Saved.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if _, _, err := voiceExchange(t, eng, st, "Prepare the harbour scene.", openCall); err != nil {
		t.Fatalf("VoiceExchange: %v", err)
	}
	if got, want := declared(provider.reqs[0]), []string{"list_scenes", "prepare_scene", "propose_knowledge"}; !slices.Equal(got, want) {
		t.Errorf("declared tools = %v, want %v", got, want)
	}
	if strings.Contains(systemPrompt(t, provider.reqs[0]), scenesWithheldGolden) {
		t.Error("the prompt says the Scene tools are unavailable while they are declared")
	}
	if !st.thread.OpenCallSpeech {
		t.Error("the open call did not mark the thread")
	}
}

// scenesWithheldGolden is the instruction a Planning Call exchange gets when
// it runs without the Scene tools, spelled out so an edit to it is a visible
// change.
const scenesWithheldGolden = "- The scene tools (list_scenes and prepare_scene) are not available for this request: this call is open to everyone in the channel, and in such a call a scene is prepared only when the Game Master alone asked for it. If you are asked to list, prepare or save a scene, say so in one sentence and suggest that the Game Master asks again on their own, or prepares the scene by typing once the call has ended."

// sceneGrantedStore is a fake store whose Butler holds both Scene grants and
// propose_knowledge on the chat surface, and renders [chatPromptGolden].
func sceneGrantedStore() *fakeStore {
	st := goldenStore()
	st.grants = []storage.ToolGrant{
		{AgentID: st.butler.ID, ToolName: "list_scenes", Surface: storage.GrantSurfaceChat},
		{AgentID: st.butler.ID, ToolName: "prepare_scene", Surface: storage.GrantSurfaceChat},
		proposeGrant(st),
	}
	return st
}

// declared lists the tool names of one provider request, sorted.
func declared(req llm.Request) []string {
	names := make([]string, 0, len(req.Tools))
	for _, d := range req.Tools {
		names = append(names, d.Name)
	}
	slices.Sort(names)
	return names
}

// The stable prefix tells the model to use list_scenes and prepare_scene. A
// call exchange that runs without them is told so, after the stable prefix
// and before the closing line, so the Butler explains itself instead of
// claiming a save it could not make.
func TestVoiceExchange_WithoutScenesSaysSoInTheVoiceAddendum(t *testing.T) {
	for _, greeted := range []bool{true, false} {
		st := sceneGrantedStore()
		provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("I cannot prepare scenes here.")}}
		eng, _, _ := newTestEngine(t, st, provider)

		if _, err := eng.VoiceExchange(WithoutScenes(context.Background()), uuid.New(), storage.Campaign{ID: st.butler.CampaignID},
			st.thread.ID, "Prepare the harbour scene.", &collectEvents{}, VoiceOptions{Greeted: func() bool { return greeted }}); err != nil {
			t.Fatalf("VoiceExchange: %v", err)
		}
		got := systemPrompt(t, provider.reqs[0])
		addendum, ok := strings.CutPrefix(got, chatPromptGolden)
		if !ok {
			t.Fatalf("greeted=%v: voice system prompt does not start with the typed chat's:\n%q", greeted, got)
		}
		if n := strings.Count(addendum, scenesWithheldGolden); n != 1 {
			t.Errorf("greeted=%v: the addendum carries the Scene instruction %d times, want once:\n%q", greeted, n, addendum)
		}
		last := voiceGreetedLine
		if !greeted {
			last = voiceUngreetedLine
		}
		if !strings.HasSuffix(got, "\n"+scenesWithheldGolden+"\n"+last) {
			t.Errorf("greeted=%v: the Scene instruction is not the line before the closing one:\n%q", greeted, got)
		}
	}
}

// With the Scene tools available the instruction is absent, on a call that
// hears only the Game Master and on an open one alike.
func TestVoiceExchange_WithScenesCarriesNoSceneInstruction(t *testing.T) {
	for _, opts := range []VoiceOptions{{}, openCall} {
		st := sceneGrantedStore()
		provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Saved.")}}
		eng, _, _ := newTestEngine(t, st, provider)

		if _, _, err := voiceExchange(t, eng, st, "Prepare the harbour scene.", opts); err != nil {
			t.Fatalf("VoiceExchange: %v", err)
		}
		if got := systemPrompt(t, provider.reqs[0]); strings.Contains(got, "not available for this request") {
			t.Errorf("open=%v: the prompt says the Scene tools are unavailable while they are declared:\n%q", opts.OpenToAll, got)
		}
	}
}

// The typed chat's prompt is the stable prefix and nothing else, also for an
// exchange without the Scene tools (a Campaign Guest's): the instruction is a
// voice addendum, and the prefix stays byte-identical for prompt caching.
func TestExchange_WithoutScenesKeepsTheTypedPromptByteIdentical(t *testing.T) {
	st := sceneGrantedStore()
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("A plan.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if _, err := eng.Exchange(WithoutScenes(context.Background()), uuid.New(), storage.Campaign{ID: st.butler.CampaignID},
		st.thread.ID, "Plan it", &collectEvents{}); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if got := systemPrompt(t, provider.reqs[0]); got != chatPromptGolden {
		t.Errorf("typed chat system prompt changed under WithoutScenes:\n got: %q\nwant: %q", got, chatPromptGolden)
	}
	if got := declared(provider.reqs[0]); !slices.Equal(got, []string{"propose_knowledge"}) {
		t.Errorf("declared tools = %v, want only propose_knowledge", got)
	}
}

// The Scene tools are decided per exchange, from that exchange's ctx alone:
// in one open call on one thread they come and go with who was heard. Nothing
// is remembered from the exchange before, neither the belt nor the prompt
// line, and the typed chat on the same thread afterwards has the full belt.
func TestVoiceExchange_SceneToolsFollowEachExchangeOfOneCall(t *testing.T) {
	st := sceneGrantedStore()
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Understood.")}}
	eng, _, _ := newTestEngine(t, st, provider)
	campaign := storage.Campaign{ID: st.butler.CampaignID}
	tenantID := uuid.New()

	withTools := []string{"list_scenes", "prepare_scene", "propose_knowledge"}
	withoutTools := []string{"propose_knowledge"}
	steps := []struct {
		heard    string
		withheld bool
	}{
		{"Somebody at the table: prepare the harbour scene.", true},
		{"The Game Master alone: prepare the harbour scene.", false},
		{"Somebody at the table again: and the market scene.", true},
		{"The Game Master alone again: and the market scene.", false},
	}
	for i, step := range steps {
		ctx := context.Background()
		if step.withheld {
			ctx = WithoutScenes(ctx)
		}
		if _, err := eng.VoiceExchange(ctx, tenantID, campaign, st.thread.ID, step.heard, &collectEvents{}, openCall); err != nil {
			t.Fatalf("exchange %d: %v", i, err)
		}
		req := provider.reqs[i]
		want := withTools
		if step.withheld {
			want = withoutTools
		}
		if got := declared(req); !slices.Equal(got, want) {
			t.Errorf("exchange %d (withheld=%v): declared tools = %v, want %v", i, step.withheld, got, want)
		}
		if got := strings.Contains(systemPrompt(t, req), scenesWithheldGolden); got != step.withheld {
			t.Errorf("exchange %d (withheld=%v): Scene instruction present = %v", i, step.withheld, got)
		}
	}

	// The greeting facts are read the same way, per ctx.
	facts, err := eng.VoiceGreetingFacts(context.Background(), tenantID, campaign)
	if err != nil {
		t.Fatalf("VoiceGreetingFacts: %v", err)
	}
	if !slices.Equal(facts.Tools, withTools) {
		t.Errorf("greeting tools after withheld exchanges = %v, want %v", facts.Tools, withTools)
	}
	facts, err = eng.VoiceGreetingFacts(WithoutScenes(context.Background()), tenantID, campaign)
	if err != nil {
		t.Fatalf("VoiceGreetingFacts (withheld): %v", err)
	}
	if !slices.Equal(facts.Tools, withoutTools) {
		t.Errorf("greeting tools under WithoutScenes = %v, want %v", facts.Tools, withoutTools)
	}

	// The typed chat on the same thread, after the call: the full belt, and
	// the unchanged prefix.
	if _, err := eng.Exchange(context.Background(), tenantID, campaign, st.thread.ID, "Save the harbour scene.", &collectEvents{}); err != nil {
		t.Fatalf("typed exchange: %v", err)
	}
	typed := provider.reqs[len(steps)]
	if got := declared(typed); !slices.Equal(got, withTools) {
		t.Errorf("typed chat after the call: declared tools = %v, want %v", got, withTools)
	}
	if got := systemPrompt(t, typed); got != chatPromptGolden {
		t.Errorf("typed chat after the call: prompt changed:\n%q", got)
	}
}
