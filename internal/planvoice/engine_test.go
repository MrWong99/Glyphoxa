package planvoice

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// These tests run the Brain over the REAL planning chat engine (with an
// in-memory store and a scripted model), where the rest of this package's
// tests use a fake engine: they pin what only the two together can show —
// what a call leaves in the Planning Thread and what the model is sent.

// threadStore is an in-memory planchat.Store holding one Campaign's Butler,
// its chat grants and one planning thread. It is also the Usage Ledger.
type threadStore struct {
	butler   storage.Agent
	grants   []storage.ToolGrant
	thread   storage.PlanningThread
	messages []storage.PlanningMessage
	usage    []storage.UsageRow
	// journal is every write to the thread in the order it was made: "mark"
	// for the open-call mark, "append <role>" for a stored row.
	journal []string
}

func newThreadStore(grantedTools ...string) *threadStore {
	campaignID := uuid.New()
	st := &threadStore{
		butler: storage.Agent{ID: uuid.New(), CampaignID: campaignID, Role: storage.AgentRoleButler, Name: "Glyphoxa"},
		thread: storage.PlanningThread{ID: uuid.New(), CampaignID: campaignID},
	}
	for _, name := range grantedTools {
		st.grants = append(st.grants, storage.ToolGrant{AgentID: st.butler.ID, ToolName: name, Surface: storage.GrantSurfaceChat})
	}
	return st
}

func (s *threadStore) GetButler(context.Context, uuid.UUID) (storage.Agent, error) {
	return s.butler, nil
}
func (s *threadStore) ListToolGrantsFor(context.Context, uuid.UUID, storage.GrantSurface) ([]storage.ToolGrant, error) {
	return s.grants, nil
}
func (s *threadStore) GetProviderConfig(context.Context, uuid.UUID) (storage.ProviderConfig, error) {
	return storage.ProviderConfig{}, storage.ErrNotFound
}
func (s *threadStore) ListProviderConfigs(context.Context, uuid.UUID) ([]storage.ProviderConfig, error) {
	return nil, nil
}
func (s *threadStore) GetPlanningThread(context.Context, uuid.UUID, uuid.UUID) (storage.PlanningThread, error) {
	return s.thread, nil
}
func (s *threadStore) ListPlanningMessages(context.Context, uuid.UUID, uuid.UUID) ([]storage.PlanningMessage, error) {
	return append([]storage.PlanningMessage(nil), s.messages...), nil
}
func (s *threadStore) AppendPlanningMessage(ctx context.Context, _, _ uuid.UUID, role, content string) (storage.PlanningMessage, error) {
	if err := ctx.Err(); err != nil {
		return storage.PlanningMessage{}, err
	}
	m := storage.PlanningMessage{ID: uuid.New(), Seq: int64(len(s.messages) + 1), Role: role, Content: content}
	s.messages = append(s.messages, m)
	s.journal = append(s.journal, "append "+role)
	return m, nil
}
func (s *threadStore) RenamePlanningThread(_ context.Context, _, _ uuid.UUID, title string) (storage.PlanningThread, error) {
	s.thread.Title = title
	return s.thread, nil
}
func (s *threadStore) MarkPlanningThreadOpenCall(context.Context, uuid.UUID, uuid.UUID) error {
	s.thread.OpenCallSpeech = true
	s.journal = append(s.journal, "mark")
	return nil
}
func (s *threadStore) ListNodeAppearances(context.Context, uuid.UUID, uuid.UUID, int) ([]storage.AppearanceHit, error) {
	return nil, nil
}
func (s *threadStore) ListAgents(context.Context, uuid.UUID) ([]storage.Agent, error) {
	return nil, nil
}
func (s *threadStore) ListScenes(context.Context, uuid.UUID) ([]storage.Scene, error) {
	return nil, nil
}
func (s *threadStore) SceneByName(context.Context, uuid.UUID, string) (storage.Scene, error) {
	return storage.Scene{}, storage.ErrNotFound
}
func (s *threadStore) CreateScene(context.Context, uuid.UUID, storage.SceneInput) (storage.Scene, error) {
	return storage.Scene{}, nil
}
func (s *threadStore) UpdateScene(context.Context, uuid.UUID, uuid.UUID, storage.SceneInput) (storage.Scene, error) {
	return storage.Scene{}, nil
}
func (s *threadStore) AddUsage(_ context.Context, rows []storage.UsageRow) error {
	s.usage = append(s.usage, rows...)
	return nil
}

// rows is the thread as "role: content" lines.
func (s *threadStore) rows() []string {
	var out []string
	for _, m := range s.messages {
		out = append(out, m.Role+": "+m.Content)
	}
	return out
}

// noSearch, noWrites and noRecap fill the engine's tool seams; no test here
// lets the model call a tool.
type noSearch struct{}

func (noSearch) SearchNodes(context.Context, uuid.UUID, search.Access, string, int) ([]storage.KGNode, error) {
	return nil, nil
}
func (noSearch) SearchTranscripts(context.Context, uuid.UUID, search.Access, string, int) (search.TranscriptResults, error) {
	return search.TranscriptResults{}, nil
}

type noWrites struct{}

func (noWrites) OwnNode(context.Context, string) (tool.KGNodeRef, bool, error) {
	return tool.KGNodeRef{}, false, nil
}
func (noWrites) CreateProposal(context.Context, string, tool.ProposedWrite) error { return nil }
func (noWrites) ExistingKnowledge(context.Context, string, tool.ProposedWrite) (tool.KnownForTarget, error) {
	return tool.KnownForTarget{}, nil
}

type noRecap struct{}

func (noRecap) RecapLastSessions(context.Context, int) (string, error) { return "", nil }

// model answers every request with one sentence and records what it was sent.
// before, when set, runs before the n-th answer (from 0) is given. fail, when
// set, is asked after it with the request's ctx: an error it returns is the
// request's outcome and no answer is given. deltas, when set, gives the text
// deltas of the n-th answer; nil from it leaves the one sentence.
type model struct {
	reqs   []llm.Request
	before func(n int)
	fail   func(ctx context.Context, n int) error
	deltas func(n int) []string
}

func (m *model) Complete(ctx context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	n := len(m.reqs)
	m.reqs = append(m.reqs, req)
	if m.before != nil {
		m.before(n)
	}
	if m.fail != nil {
		if err := m.fail(ctx, n); err != nil {
			return nil, err
		}
	}
	texts := []string{"The night watch."}
	if m.deltas != nil {
		if d := m.deltas(n); d != nil {
			texts = d
		}
	}
	ch := make(chan llm.StreamEvent, len(texts)+2)
	for _, text := range texts {
		ch <- llm.StreamEvent{Type: llm.EventText, Text: text}
	}
	ch <- llm.StreamEvent{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}
	ch <- llm.StreamEvent{Type: llm.EventDone, StopReason: "end_turn"}
	close(ch)
	return ch, nil
}

// declared is the names of the tools one request offered the model.
func declared(req llm.Request) []string {
	var names []string
	for _, d := range req.Tools {
		names = append(names, d.Name)
	}
	slices.Sort(names)
	return names
}

// engineOver builds the planning chat engine over st and m, gated by
// allowance (nil = no gate).
func engineOver(st *threadStore, m *model, allowance billing.AllowanceChecker) *planchat.Engine {
	return planchat.NewEngine(st, nil, noSearch{}, noWrites{}, noRecap{}, billing.NewOffSession(st, allowance, nil), nil, nil,
		planchat.WithProviderFactory(func(string, string) (llm.Provider, error) { return m, nil }))
}

// callConfig is a GM-only call on st's thread, answered by eng.
func callConfig(st *threadStore, eng *planchat.Engine) Config {
	return Config{
		Engine:   eng,
		TenantID: uuid.New(),
		Campaign: storage.Campaign{ID: st.butler.CampaignID, Language: "en"},
		ThreadID: st.thread.ID,
	}
}

// A call leaves an ordinary planning thread behind: what was heard and what
// was answered, nothing else. The thinking cue is spoken but not stored, the
// model is told to introduce itself only until it has answered once, and the
// call's meter sees what the model used.
func TestBrainOverTheEngine_AnswersTheThreadByVoice(t *testing.T) {
	st := newThreadStore("find_node", "list_scenes", "prepare_scene")
	tm := newTimers()
	m := &model{}
	usage := &meter{}
	cfg := callConfig(st, engineOver(st, m, nil))
	cfg.Usage = usage
	b := cueBrain(cfg, tm)

	// The model is slow on the first question: the cue goes out before it
	// answers.
	var out spoken
	m.before = func(n int) {
		if n != 0 {
			return
		}
		tm.fire(t, thinkingCueDelay, 1)
		out.awaitFirst(t)
	}
	full, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), out.onText)
	if err != nil || full != "The night watch." {
		t.Fatalf("first turn = (%q, %v)", full, err)
	}
	if got := out.all(); !slices.Equal(got, []string{"One moment. ", "The night watch."}) {
		t.Errorf("voice loop heard %q, want the cue and then the answer", got)
	}
	if _, err := b.GenerateStream(context.Background(), turn("And at night?"), nil); err != nil {
		t.Fatalf("second turn: %v", err)
	}

	want := []string{
		"user: Who guards the docks?", "assistant: The night watch.",
		"user: And at night?", "assistant: The night watch.",
	}
	if got := st.rows(); !slices.Equal(got, want) {
		t.Errorf("thread rows = %q, want %q", got, want)
	}
	if st.thread.Title != "Who guards the docks?" {
		t.Errorf("thread title = %q, want it taken from the first utterance", st.thread.Title)
	}
	first, second := m.reqs[0].Messages[0].Text, m.reqs[1].Messages[0].Text
	if !strings.Contains(first, "You have not introduced yourself in this call yet") {
		t.Errorf("first exchange's prompt does not ask for the introduction:\n%s", first)
	}
	if !strings.Contains(second, "Do not introduce yourself again") || strings.Contains(second, "You have not introduced yourself") {
		t.Errorf("second exchange's prompt still asks for the introduction:\n%s", second)
	}
	if got := declared(m.reqs[0]); !slices.Equal(got, []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene"}) {
		t.Errorf("tools declared in the GM's call = %v, want the granted belt", got)
	}
	if usage.tokens != 30 {
		t.Errorf("call meter tokens = %d, want both exchanges' 15", usage.tokens)
	}
	if len(st.usage) != 2 {
		t.Errorf("ledger rows = %d, want one per exchange", len(st.usage))
	}
}

// When the opening line was heard, the first answer does not introduce the
// Butler again.
func TestBrainOverTheEngine_AGreetedCallSkipsTheIntroduction(t *testing.T) {
	st := newThreadStore()
	m := &model{}
	b := newTestBrain(callConfig(st, engineOver(st, m, nil)))

	b.MarkGreeted()
	if _, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil); err != nil {
		t.Fatalf("GenerateStream: %v", err)
	}
	if prompt := m.reqs[0].Messages[0].Text; !strings.Contains(prompt, "Do not introduce yourself again") {
		t.Errorf("prompt of a greeted call asks for an introduction:\n%s", prompt)
	}
}

// In a call open to all the model is never offered the Scene tools, although
// the Butler is granted them, and the opening line does not promise them. The
// GM's own call has both.
func TestBrainOverTheEngine_OpenToAllHasNoSceneTools(t *testing.T) {
	for _, open := range []bool{false, true} {
		st := newThreadStore("find_node", "list_scenes", "prepare_scene", "propose_knowledge")
		m := &model{}
		cfg := callConfig(st, engineOver(st, m, nil))
		cfg.OpenToAll = open
		b := newTestBrain(cfg)

		greeting := b.Greeting(context.Background())
		if !strings.Contains(greeting, "I am Glyphoxa") || !strings.Contains(greeting, "search the campaign wiki") {
			t.Errorf("open = %v: greeting does not name the Butler and its wiki search: %s", open, greeting)
		}
		if got := strings.Contains(greeting, "prepare scenes"); got == open {
			t.Errorf("open = %v: greeting offers scenes = %v: %s", open, got, greeting)
		}
		if len(st.messages) != 0 || len(m.reqs) != 0 {
			t.Errorf("open = %v: the greeting wrote %d rows and asked the model %d times", open, len(st.messages), len(m.reqs))
		}

		if _, err := b.GenerateStream(context.Background(), turn("Prepare the harbour scene."), nil); err != nil {
			t.Fatalf("open = %v: GenerateStream: %v", open, err)
		}
		want := []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene", "propose_knowledge"}
		if open {
			want = []string{"find_node", "glyphoxa_help", "propose_knowledge"}
		}
		if got := declared(m.reqs[0]); !slices.Equal(got, want) {
			t.Errorf("open = %v: tools declared = %v, want %v", open, got, want)
		}
	}
}

// In a call open to all the model is offered the Scene tools for an exchange
// only the Game Master was heard for, and not for one a player was heard for:
// the belt is decided per exchange, from who the voice loop says spoke.
func TestBrainOverTheEngine_OpenToAllOffersTheGMTheSceneTools(t *testing.T) {
	st := newThreadStore("find_node", "list_scenes", "prepare_scene", "propose_knowledge")
	m := &model{}
	cfg := callConfig(st, engineOver(st, m, nil))
	cfg.OpenToAll = true
	cfg.IsGM = func(id string) bool { return id == sceneGM }
	b := newTestBrain(cfg)

	for i, tc := range []struct {
		speaker string
		want    []string
	}{
		{sceneGM, []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene", "propose_knowledge"}},
		{scenePlayer, []string{"find_node", "glyphoxa_help", "propose_knowledge"}},
		{sceneGM, []string{"find_node", "glyphoxa_help", "list_scenes", "prepare_scene", "propose_knowledge"}},
	} {
		if _, err := b.GenerateStream(by(tc.speaker), turn("Prepare the harbour scene."), nil); err != nil {
			t.Fatalf("exchange %d: GenerateStream: %v", i, err)
		}
		if got := declared(m.reqs[i]); !slices.Equal(got, tc.want) {
			t.Errorf("exchange %d by %s: tools declared = %v, want %v", i, tc.speaker, got, tc.want)
		}
	}
}

// spentAllowance is a Tenant whose monthly allowance is used up.
type spentAllowance struct{}

func (spentAllowance) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	included := 5.0
	return spend.AllowanceState{IncludedUSD: &included, MonthUSD: 5.0}, nil
}

// The engine's own allowance refusal ends the call: nothing is stored, the
// model is not asked, and the reason is the one the web shows.
func TestBrainOverTheEngine_AnExhaustedAllowanceEndsTheCall(t *testing.T) {
	st := newThreadStore()
	m := &model{}
	var ended endSpy
	cfg := callConfig(st, engineOver(st, m, spentAllowance{}))
	cfg.End = ended.end
	b := newTestBrain(cfg)

	full, err := b.GenerateStream(context.Background(), turn("Who guards the docks?"), nil)
	if full != "" || err != nil {
		t.Fatalf("GenerateStream = (%q, %v), want a silent end", full, err)
	}
	if got := ended.all(); !slices.Equal(got, []string{ReasonAllowanceExhausted}) {
		t.Errorf("End calls = %q, want the allowance reason once", got)
	}
	if len(st.messages) != 0 || len(m.reqs) != 0 {
		t.Errorf("a refused exchange stored %d rows and asked the model %d times", len(st.messages), len(m.reqs))
	}
}
