package planchat

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/knowledge"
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
	if got, want := declared(provider.reqs[0]), []string{"glyphoxa_help", "list_scenes", "prepare_scene", "propose_knowledge"}; !slices.Equal(got, want) {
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
	if got := declared(provider.reqs[0]); !slices.Equal(got, []string{"glyphoxa_help", "propose_knowledge"}) {
		t.Errorf("declared tools = %v, want [glyphoxa_help propose_knowledge]", got)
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

	withTools := []string{"glyphoxa_help", "list_scenes", "prepare_scene", "propose_knowledge"}
	withoutTools := []string{"glyphoxa_help", "propose_knowledge"}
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

// memProposalStore is a minimal in-memory knowledge.Store + knowledge.PromptKG
// used to drive the real knowledge.Adapter through planchat.Engine.
type memProposalStore struct {
	nodes     []storage.KGNode
	proposals []storage.KnowledgeProposal
}

func (m *memProposalStore) SearchTranscriptLines(context.Context, uuid.UUID, string, int) ([]storage.TranscriptLine, error) {
	return nil, nil
}
func (m *memProposalStore) AgentLinkedNode(context.Context, uuid.UUID) (storage.KGNode, bool, error) {
	return storage.KGNode{}, false, nil
}
func (m *memProposalStore) CreateKnowledgeProposal(_ context.Context, campaignID, agentID uuid.UUID, proposedWrite []byte, surface storage.ProposalSurface) error {
	m.proposals = append(m.proposals, storage.KnowledgeProposal{
		ID:               uuid.New(),
		CampaignID:       campaignID,
		AuthoringAgentID: agentID,
		ProposedWrite:    append([]byte(nil), proposedWrite...),
		Status:           "pending",
		Surface:          surface,
	})
	return nil
}
func (m *memProposalStore) ListPendingKnowledgeProposals(_ context.Context, campaignID uuid.UUID) ([]storage.KnowledgeProposal, error) {
	var out []storage.KnowledgeProposal
	for _, p := range m.proposals {
		if p.CampaignID == campaignID && p.Status == "pending" {
			out = append(out, p)
		}
	}
	return out, nil
}
func (m *memProposalStore) ListNodes(_ context.Context, campaignID uuid.UUID) ([]storage.KGNode, error) {
	return m.nodes, nil
}
func (m *memProposalStore) SearchPublicNodes(context.Context, uuid.UUID, string, int) ([]storage.KGNode, error) {
	return nil, nil
}
func (m *memProposalStore) AgentNodeFacts(context.Context, uuid.UUID) ([]storage.KGNode, error) {
	return nil, nil
}

// toolResultTexts collects every tool result content delivered in req.Messages.
func toolResultTexts(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		for _, r := range m.ToolResults {
			b.WriteString(r.Content)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// TestExchange_ProposalSurfaceSeparation pins #646 end-to-end through
// planchat.Engine and the real knowledge.Adapter:
//   - typed planning chat and GM-only Planning Calls stamp 'chat' and share
//     same-surface OwnPending echoes;
//   - Open Planning Calls (OpenToAll=true) stamp 'open_planning_call', never
//     receive OwnPending echoes (or "Already noted" dedup oracles) of 'chat'
//     proposals, still silently deduplicate exact repeats across surfaces, and
//     receive same-surface echoes of their own 'open_planning_call' proposals.
func TestExchange_ProposalSurfaceSeparation(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.grants = []storage.ToolGrant{proposeGrant(st)}
	mem := &memProposalStore{
		nodes: []storage.KGNode{{ID: uuid.New(), CampaignID: campaignID, Name: "Bart"}},
	}
	adapter := knowledge.New(mem, mem)

	const (
		chatSecret   = "Bart secretly leads the Red Hand cult"
		gmCallSecret = "Bart hides the cult cipher under the cellar stairs"
		openFirst    = "Bart sells roasted chestnuts on market day"
		openSecond   = "Bart closes the tavern at midnight"
	)

	proposeScript := func(id, fact string) [][]llm.StreamEvent {
		return [][]llm.StreamEvent{
			{
				{Type: llm.EventToolCall, ToolCall: llm.ToolCall{
					ID:    id,
					Name:  "propose_knowledge",
					Input: []byte(`{"kind":"fact","subject":"Bart","fact":"` + fact + `"}`),
				}},
				{Type: llm.EventDone, StopReason: "tool_use"},
			},
			textDone("Noted."),
		}
	}

	run := func(scripts [][]llm.StreamEvent, exec func(eng *Engine) error) string {
		t.Helper()
		provider := &scriptedProvider{scripts: scripts}
		eng := NewEngine(st, nil, &fakeSearcher{}, adapter, fakeRecapper{},
			billing.NewOffSession(st, nil, nil), nil, nil,
			WithProviderFactory(func(string, string) (llm.Provider, error) { return provider, nil }))
		if err := exec(eng); err != nil {
			t.Fatalf("exchange failed: %v", err)
		}
		if len(provider.reqs) < 2 {
			t.Fatalf("provider calls = %d, want at least 2 (tool round + follow-up)", len(provider.reqs))
		}
		return toolResultTexts(provider.reqs[1])
	}

	tenantID := uuid.New()
	campaign := storage.Campaign{ID: campaignID}

	// 1. Typed planning chat files a GM secret -> surface 'chat'.
	run(proposeScript("c1", chatSecret), func(eng *Engine) error {
		_, err := eng.Exchange(context.Background(), tenantID, campaign, st.thread.ID, "Note Bart's secret.", &collectEvents{})
		return err
	})
	if len(mem.proposals) != 1 || mem.proposals[0].Surface != storage.ProposalSurfaceChat {
		t.Fatalf("after typed chat: proposals = %+v, want 1 row with surface=%q", mem.proposals, storage.ProposalSurfaceChat)
	}

	// 2. GM-only Planning Call files another secret -> surface 'chat', echoes typed chat secret.
	gmCallToolOut := run(proposeScript("c2", gmCallSecret), func(eng *Engine) error {
		_, err := eng.VoiceExchange(context.Background(), tenantID, campaign, st.thread.ID, "Note the cipher too.", &collectEvents{}, VoiceOptions{})
		return err
	})
	if len(mem.proposals) != 2 || mem.proposals[1].Surface != storage.ProposalSurfaceChat {
		t.Fatalf("after GM-only call: proposals = %+v, want 2 rows with surface=%q", mem.proposals, storage.ProposalSurfaceChat)
	}
	if !strings.Contains(gmCallToolOut, chatSecret) {
		t.Errorf("GM-only call tool result did not echo typed chat proposal: %q", gmCallToolOut)
	}

	// 3. Open Planning Call files a fact -> surface 'open_planning_call', NEVER echoes 'chat' secrets.
	openToolOut1 := run(proposeScript("c3", openFirst), func(eng *Engine) error {
		_, err := eng.VoiceExchange(context.Background(), tenantID, campaign, st.thread.ID, "Bart sells chestnuts.", &collectEvents{}, openCall)
		return err
	})
	if len(mem.proposals) != 3 || mem.proposals[2].Surface != storage.ProposalSurfaceOpenPlanningCall {
		t.Fatalf("after open call 1: proposals = %+v, want 3rd row with surface=%q", mem.proposals, storage.ProposalSurfaceOpenPlanningCall)
	}
	if strings.Contains(openToolOut1, chatSecret) || strings.Contains(openToolOut1, gmCallSecret) {
		t.Errorf("open planning call echoed GM-private chat proposal: %q", openToolOut1)
	}

	// 4. Open Planning Call files a second fact -> echoes its OWN open_planning_call
	//    proposal, still never the 'chat' secrets.
	openToolOut2 := run(proposeScript("c4", openSecond), func(eng *Engine) error {
		_, err := eng.VoiceExchange(context.Background(), tenantID, campaign, st.thread.ID, "Bart closes at midnight.", &collectEvents{}, openCall)
		return err
	})
	if len(mem.proposals) != 4 || mem.proposals[3].Surface != storage.ProposalSurfaceOpenPlanningCall {
		t.Fatalf("after open call 2: proposals = %+v, want 4th row with surface=%q", mem.proposals, storage.ProposalSurfaceOpenPlanningCall)
	}
	if !strings.Contains(openToolOut2, openFirst) {
		t.Errorf("open planning call did not echo its own prior proposal: %q", openToolOut2)
	}
	if strings.Contains(openToolOut2, chatSecret) || strings.Contains(openToolOut2, gmCallSecret) {
		t.Errorf("open planning call second call echoed GM-private chat proposal: %q", openToolOut2)
	}

	// 5. Open Planning Call re-proposes the EXACT typed chat secret -> silently
	//    deduplicated (still 4 rows), no "Already noted" oracle, no secret echoed.
	openDupOut := run(proposeScript("c5", chatSecret), func(eng *Engine) error {
		_, err := eng.VoiceExchange(context.Background(), tenantID, campaign, st.thread.ID, "Does Bart lead the Red Hand?", &collectEvents{}, openCall)
		return err
	})
	if len(mem.proposals) != 4 {
		t.Errorf("open call repeat created a duplicate row: count = %d, want 4", len(mem.proposals))
	}
	if strings.Contains(openDupOut, "Already noted") || strings.Contains(openDupOut, chatSecret) || strings.Contains(openDupOut, gmCallSecret) {
		t.Errorf("open planning call leaked chat secret via dedup oracle: %q", openDupOut)
	}
	if !strings.Contains(openDupOut, "Noted — saved for the GM's review.") {
		t.Errorf("open planning call cross-surface dup did not return ordinary saved response: %q", openDupOut)
	}
}
