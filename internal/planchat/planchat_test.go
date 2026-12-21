package planchat

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
)

// --- fakes -------------------------------------------------------------------

// fakeStore is an in-memory planchat.Store.
type fakeStore struct {
	butler   storage.Agent
	grants   []storage.ToolGrant
	configs  map[uuid.UUID]storage.ProviderConfig
	tenant   map[storage.Component]storage.ProviderConfig
	rows     []storage.ProviderConfig // extra tenant rows (a second row of one Component)
	listErr  error                    // fails ListProviderConfigs
	thread   storage.PlanningThread
	messages []storage.PlanningMessage
	usage    []storage.UsageRow

	// The Scene tools (ADR-0072): the Campaign's Agents and Scenes.
	agents   []storage.Agent
	scenes   []storage.Scene
	sceneErr error // fails CreateScene / UpdateScene

	appendErr error
	// replyErr fails assistant-row writes only (the user turn still lands).
	replyErr error
	nextSeq  int64

	// The open-call mark (ADR-0074): markErr fails the write, marks counts the
	// writes that landed, and writes lists every thread write in order
	// ("mark", "user", "assistant").
	markErr error
	marks   int
	writes  []string
}

func newFakeStore(campaignID uuid.UUID) *fakeStore {
	threadID := uuid.New()
	return &fakeStore{
		butler: storage.Agent{
			ID:         uuid.New(),
			CampaignID: campaignID,
			Role:       storage.AgentRoleButler,
			Name:       "Glyphoxa",
			Persona:    "Helpful, dry-witted campaign butler.",
		},
		configs: map[uuid.UUID]storage.ProviderConfig{},
		tenant:  map[storage.Component]storage.ProviderConfig{},
		thread:  storage.PlanningThread{ID: threadID, CampaignID: campaignID},
	}
}

func (f *fakeStore) GetButler(_ context.Context, campaignID uuid.UUID) (storage.Agent, error) {
	if campaignID != f.butler.CampaignID {
		return storage.Agent{}, storage.ErrNotFound
	}
	return f.butler, nil
}

func (f *fakeStore) ListToolGrantsFor(_ context.Context, agentID uuid.UUID, surface storage.GrantSurface) ([]storage.ToolGrant, error) {
	if surface != storage.GrantSurfaceChat {
		return nil, errors.New("fake: unexpected surface " + string(surface))
	}
	var out []storage.ToolGrant
	for _, g := range f.grants {
		if g.AgentID == agentID {
			out = append(out, g)
		}
	}
	return out, nil
}

func (f *fakeStore) GetProviderConfig(_ context.Context, id uuid.UUID) (storage.ProviderConfig, error) {
	cfg, ok := f.configs[id]
	if !ok {
		return storage.ProviderConfig{}, storage.ErrNotFound
	}
	return cfg, nil
}

// ListProviderConfigs returns the tenant map as rows, each stamped with the
// Component it is keyed under (a test that only sets Provider/Model need not
// repeat it), plus any extra rows a test appended to f.rows.
func (f *fakeStore) ListProviderConfigs(_ context.Context, _ uuid.UUID) ([]storage.ProviderConfig, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]storage.ProviderConfig, 0, len(f.tenant)+len(f.rows))
	for component, cfg := range f.tenant {
		cfg.Component = component
		if component == storage.ComponentLLM {
			cfg.IsActive = true
		}
		out = append(out, cfg)
	}
	return append(out, f.rows...), nil
}

func (f *fakeStore) GetPlanningThread(_ context.Context, campaignID, id uuid.UUID) (storage.PlanningThread, error) {
	if id != f.thread.ID || campaignID != f.thread.CampaignID {
		return storage.PlanningThread{}, storage.ErrNotFound
	}
	return f.thread, nil
}

func (f *fakeStore) ListPlanningMessages(_ context.Context, _, _ uuid.UUID) ([]storage.PlanningMessage, error) {
	return append([]storage.PlanningMessage(nil), f.messages...), nil
}

func (f *fakeStore) AppendPlanningMessage(ctx context.Context, campaignID, threadID uuid.UUID, role, content string) (storage.PlanningMessage, error) {
	// A real store's write fails on a cancelled ctx; so does this one, which is
	// what proves the engine persists a stopped reply on a detached ctx.
	if err := ctx.Err(); err != nil {
		return storage.PlanningMessage{}, err
	}
	if f.appendErr != nil {
		return storage.PlanningMessage{}, f.appendErr
	}
	if f.replyErr != nil && role == storage.PlanningRoleAssistant {
		return storage.PlanningMessage{}, f.replyErr
	}
	f.nextSeq++
	m := storage.PlanningMessage{
		ID: uuid.New(), ThreadID: threadID, CampaignID: campaignID,
		Seq: f.nextSeq, Role: role, Content: content,
	}
	f.messages = append(f.messages, m)
	f.writes = append(f.writes, role)
	return m, nil
}

func (f *fakeStore) MarkPlanningThreadOpenCall(_ context.Context, campaignID, id uuid.UUID) error {
	if f.markErr != nil {
		return f.markErr
	}
	if id != f.thread.ID || campaignID != f.thread.CampaignID {
		return storage.ErrNotFound
	}
	f.thread.OpenCallSpeech = true
	f.marks++
	f.writes = append(f.writes, "mark")
	return nil
}

func (f *fakeStore) RenamePlanningThread(_ context.Context, _, _ uuid.UUID, title string) (storage.PlanningThread, error) {
	f.thread.Title = title
	return f.thread, nil
}

func (f *fakeStore) ListNodeAppearances(_ context.Context, _, _ uuid.UUID, _ int) ([]storage.AppearanceHit, error) {
	return nil, nil
}

func (f *fakeStore) AddUsage(_ context.Context, rows []storage.UsageRow) error {
	f.usage = append(f.usage, rows...)
	return nil
}

// fakeSearcher records queries and returns scripted results.
type fakeSearcher struct {
	transcriptQueries []string
	hits              []search.TranscriptHit
}

func (f *fakeSearcher) SearchNodes(context.Context, uuid.UUID, search.Access, string, int) ([]storage.KGNode, error) {
	return nil, nil
}

func (f *fakeSearcher) SearchTranscripts(_ context.Context, _ uuid.UUID, _ search.Access, query string, _ int) (search.TranscriptResults, error) {
	f.transcriptQueries = append(f.transcriptQueries, query)
	return search.TranscriptResults{Hits: f.hits}, nil
}

// fakeWriter / fakeRecapper satisfy the tool seams; the engine ctor requires
// them even when a test's grants never arm the corresponding tools.
type fakeWriter struct{ proposals int }

func (f *fakeWriter) OwnNode(context.Context, string) (tool.KGNodeRef, bool, error) {
	return tool.KGNodeRef{}, false, nil
}
func (f *fakeWriter) CreateProposal(context.Context, string, tool.ProposedWrite) error {
	f.proposals++
	return nil
}
func (f *fakeWriter) ExistingKnowledge(context.Context, string, tool.ProposedWrite) (tool.KnownForTarget, error) {
	return tool.KnownForTarget{}, nil
}

type fakeRecapper struct{}

func (fakeRecapper) RecapLastSessions(context.Context, int) (string, error) {
	return "Last session: the party met Bart.", nil
}

// scriptedProvider replays one llm.StreamEvent script per Complete call and
// records every request it was sent.
type scriptedProvider struct {
	calls   int
	scripts [][]llm.StreamEvent
	reqs    []llm.Request
}

func (p *scriptedProvider) Complete(_ context.Context, req llm.Request) (<-chan llm.StreamEvent, error) {
	p.reqs = append(p.reqs, req)
	script := p.scripts[min(p.calls, len(p.scripts)-1)]
	p.calls++
	ch := make(chan llm.StreamEvent, len(script))
	for _, ev := range script {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

// collectEvents records the exchange's stream.
type collectEvents struct {
	text  strings.Builder
	tools []string
}

func (c *collectEvents) Text(delta string) error { c.text.WriteString(delta); return nil }
func (c *collectEvents) Tool(name string, _ bool) {
	c.tools = append(c.tools, name)
}

// textDone is a one-round script: prose, then done.
func textDone(text string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.EventText, Text: text},
		{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}},
		{Type: llm.EventDone, StopReason: "end_turn"},
	}
}

func newTestEngine(t *testing.T, st *fakeStore, provider llm.Provider, opts ...Option) (*Engine, *fakeSearcher, *fakeWriter) {
	t.Helper()
	searcher := &fakeSearcher{}
	writer := &fakeWriter{}
	opts = append(opts, WithProviderFactory(func(string, string) (llm.Provider, error) {
		return provider, nil
	}))
	eng := NewEngine(st, nil, searcher, writer, fakeRecapper{}, billing.NewOffSession(st, nil, nil), nil, nil, opts...)
	return eng, searcher, writer
}

// withAllowance swaps the engine's metering seam for one carrying the given
// allowance gate over the same fake ledger — what the composition root wires
// in open admission mode.
func withAllowance(a billing.AllowanceChecker) Option {
	return func(e *Engine) {
		e.metering = billing.NewOffSession(e.store.(billing.UsageWriter), a, nil)
	}
}

// --- tests -------------------------------------------------------------------

func TestExchange_StreamsPersistsAndTitles(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Here is a plan.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	res, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"Draft three hooks for next session", &ev)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if got := ev.text.String(); got != "Here is a plan." {
		t.Errorf("streamed text = %q", got)
	}
	if len(st.messages) != 2 {
		t.Fatalf("persisted messages = %d, want 2", len(st.messages))
	}
	if st.messages[0].Role != storage.PlanningRoleUser || st.messages[1].Role != storage.PlanningRoleAssistant {
		t.Errorf("roles = %s/%s", st.messages[0].Role, st.messages[1].Role)
	}
	if st.messages[1].Content != "Here is a plan." {
		t.Errorf("assistant content = %q", st.messages[1].Content)
	}
	// The first exchange auto-titles the unnamed thread from the user message.
	if res.Thread.Title != "Draft three hooks for next session" {
		t.Errorf("auto-title = %q", res.Thread.Title)
	}
	// Per-exchange ledger flush (ADR-0062): the usage row landed with tenant
	// attribution and non-zero token counts.
	if len(st.usage) == 0 {
		t.Fatalf("no usage rows flushed")
	}
	if st.usage[0].LLMInputTokens != 10 || st.usage[0].LLMOutputTokens != 5 {
		t.Errorf("usage tokens = %d/%d, want 10/5", st.usage[0].LLMInputTokens, st.usage[0].LLMOutputTokens)
	}
}

func TestExchange_ToolCallRoundFiresEventAndGrantGate(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.grants = []storage.ToolGrant{{AgentID: st.butler.ID, ToolName: "search_transcripts", Surface: storage.GrantSurfaceChat}}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "search_transcripts", Input: []byte(`{"query":"the cult"}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("The cult last appeared at the docks."),
	}}
	eng, searcher, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"What happened with the cult?", &ev)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if len(searcher.transcriptQueries) != 1 || searcher.transcriptQueries[0] != "the cult" {
		t.Errorf("searcher queries = %v", searcher.transcriptQueries)
	}
	if len(ev.tools) != 1 || ev.tools[0] != "search_transcripts" {
		t.Errorf("tool events = %v", ev.tools)
	}
}

// meteringRecapper stands in for the recap engine behind the recap Tool: like the
// real one it charges its LLM usage to the metering the ctx carries.
type meteringRecapper struct{ sawMetering bool }

func (m *meteringRecapper) RecapLastSessions(ctx context.Context, _ int) (string, error) {
	if mt, ok := recap.MeteringFrom(ctx); ok && mt.Rec != nil {
		m.sawMetering = true
		mt.Rec.LLMTokens(observe.ProviderGroq, "openai/gpt-oss-120b", 7000, 900)
	}
	return "Last session: the party met Bart.", nil
}

// TestExchange_RecapToolSpendLandsInTheExchangeLedger (A1): the recap Tool's own
// LLM calls are part of the exchange's spend, so they must reach the Usage Ledger
// the exchange flushes. Before, the shared recap engine metered on the process
// recorder only and the tokens never reached the tenant's ledger.
func TestExchange_RecapToolSpendLandsInTheExchangeLedger(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.grants = []storage.ToolGrant{{AgentID: st.butler.ID, ToolName: "recap", Surface: storage.GrantSurfaceChat}}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "recap", Input: []byte(`{"sessions":1}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("Last time, the party met Bart."),
	}}
	recapper := &meteringRecapper{}
	eng := NewEngine(st, nil, &fakeSearcher{}, &fakeWriter{}, recapper, billing.NewOffSession(st, nil, nil), nil, nil,
		WithProviderFactory(func(string, string) (llm.Provider, error) { return provider, nil }))

	var ev collectEvents
	if _, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"What happened last time?", &ev); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !recapper.sawMetering {
		t.Fatal("recap Tool ran without the exchange's metering on its ctx")
	}
	var in int64
	for _, r := range st.usage {
		in += r.LLMInputTokens
	}
	if in < 7000 {
		t.Errorf("ledger LLM input tokens = %d, want >= 7000 (the recap Tool's tokens included)", in)
	}
}

func TestExchange_UngrantedToolIsRefused(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	// NO chat grants: the model hallucinates a tool call anyway; the loop must
	// feed back an error result, never execute (ADR-0029), and the second round
	// answers in prose.
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "search_transcripts", Input: []byte(`{"query":"x"}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("Answering without tools."),
	}}
	eng, searcher, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "hi", &ev)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if len(searcher.transcriptQueries) != 0 {
		t.Errorf("ungranted tool executed: %v", searcher.transcriptQueries)
	}
}

// exhaustedAllowance reports a spent monthly allowance.
type exhaustedAllowance struct{}

func (exhaustedAllowance) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	included := 10.0
	return spend.AllowanceState{IncludedUSD: &included, MonthUSD: 10.0}, nil
}

func TestExchange_AllowanceExhaustedRefusesBeforeAnything(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("never reached")}}
	eng, _, _ := newTestEngine(t, st, provider, withAllowance(exhaustedAllowance{}))

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "hi", &ev)
	if !errors.Is(err, ErrAllowanceExhausted) {
		t.Fatalf("err = %v, want ErrAllowanceExhausted", err)
	}
	if provider.calls != 0 {
		t.Errorf("provider called %d times despite refusal", provider.calls)
	}
	if len(st.messages) != 0 {
		t.Errorf("refused exchange persisted %d messages", len(st.messages))
	}
}

// erroringAllowance fails the allowance read.
type erroringAllowance struct{}

func (erroringAllowance) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	return spend.AllowanceState{}, errors.New("ledger down")
}

func TestExchange_AllowanceReadFailureFailsClosed(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("never reached")}}
	eng, _, _ := newTestEngine(t, st, provider, withAllowance(erroringAllowance{}))

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "hi", &ev)
	if err == nil || provider.calls != 0 {
		t.Fatalf("err = %v, provider calls = %d; want fail-closed refusal", err, provider.calls)
	}
}

func TestExchange_EmptyModelAnswerIsErrorNotPersisted(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("   ")}}
	eng, _, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "hi", &ev)
	if err == nil {
		t.Fatalf("want error on empty answer")
	}
	// The user message stays (crash-safe posture); no assistant row.
	for _, m := range st.messages {
		if m.Role == storage.PlanningRoleAssistant {
			t.Errorf("empty answer was persisted: %+v", m)
		}
	}
}

func TestExchange_UnknownThreadIsNotFound(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("x")}}
	eng, _, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, uuid.New(), "hi", &ev)
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// The engine loads the rows and hands them to llmbuild's SelectChat, which owns
// the ladder (its table tests are there). Pinned here: each rung is reachable
// through the engine's two store reads, including the Butler-bound one.
func TestResolveChatLLM_Ladder(t *testing.T) {
	campaignID := uuid.New()
	tenantID := uuid.New()
	st := newFakeStore(campaignID)
	eng, _, _ := newTestEngine(t, st, &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("x")}})
	ctx := context.Background()

	// Rung 3: nothing configured → the deployment default on the platform key.
	sel, err := eng.ResolveChatLLM(ctx, tenantID, st.butler)
	if err != nil || sel.Source != llmbuild.ChatSourceDefault || sel.KeyConfig != nil || sel.KeyComponent != storage.ComponentChatLLM {
		t.Fatalf("empty ladder = (%+v, %v)", sel, err)
	}
	if sel.Provider != "gemini" || sel.Model == "" {
		t.Fatalf("empty ladder resolved %s/%q, want gemini and its default model", sel.Provider, sel.Model)
	}

	// Rung 2: the tenant 'llm' config — same as voice.
	st.tenant[storage.ComponentLLM] = storage.ProviderConfig{Provider: "groq", Model: "voice-model"}
	sel, err = eng.ResolveChatLLM(ctx, tenantID, st.butler)
	if err != nil || sel.Source != llmbuild.ChatSourceVoice || sel.Model != "voice-model" || sel.KeyComponent != storage.ComponentLLM {
		t.Fatalf("llm rung = (%+v, %v)", sel, err)
	}

	// Rung 1: the tenant chat choice outranks it.
	st.tenant[storage.ComponentChatLLM] = storage.ProviderConfig{Provider: "groq", Model: "chat-model", CredentialsLast4: "env"}
	sel, err = eng.ResolveChatLLM(ctx, tenantID, st.butler)
	if err != nil || sel.Source != llmbuild.ChatSourceChoice || sel.Model != "chat-model" {
		t.Fatalf("chat choice rung = (%+v, %v)", sel, err)
	}

	// Rung 0: the Butler's own chat slot outranks everything.
	id := uuid.New()
	st.configs[id] = storage.ProviderConfig{ID: id, Component: storage.ComponentChatLLM, Provider: "anthropic", Model: "butler-model"}
	st.butler.ChatLLMProviderConfigID = uuid.NullUUID{UUID: id, Valid: true}
	sel, err = eng.ResolveChatLLM(ctx, tenantID, st.butler)
	if err != nil || sel.Source != llmbuild.ChatSourceButler || sel.Provider != "anthropic" || sel.Model != "butler-model" {
		t.Fatalf("butler rung = (%+v, %v)", sel, err)
	}

	// A binding to a row that is gone (the SET NULL race) falls through.
	delete(st.configs, id)
	sel, err = eng.ResolveChatLLM(ctx, tenantID, st.butler)
	if err != nil || sel.Source != llmbuild.ChatSourceChoice {
		t.Fatalf("dangling butler binding = (%+v, %v), want the tenant chat choice", sel, err)
	}

	// A failed read is an error, never a silent default.
	st.listErr = errors.New("db down")
	if _, err = eng.ResolveChatLLM(ctx, tenantID, st.butler); err == nil {
		t.Fatal("a failed provider-config read resolved to a model")
	}
}

// stopEvents is a client that presses Stop after the first streamed delta: it
// cancels the exchange ctx (what the RPC layer sees when the browser aborts)
// and every later send fails, like a dead stream does.
type stopEvents struct {
	cancel    context.CancelFunc
	stopFirst bool // Stop lands before the first delta reaches the client
	text      strings.Builder
	sent      int
}

func (s *stopEvents) Text(delta string) error {
	if s.stopFirst {
		s.cancel()
		return context.Canceled
	}
	if s.sent > 0 {
		return context.Canceled
	}
	s.text.WriteString(delta)
	s.sent++
	s.cancel()
	return nil
}
func (s *stopEvents) Tool(string, bool) {}

// TestExchange_StopPersistsThePartialReply: Stop (a client cancel) with text
// already streamed keeps that text as the assistant turn, written on a ctx the
// cancel does not reach (ADR-0062 amendment), so a refetch shows what the GM saw.
func TestExchange_StopPersistsThePartialReply(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{{
		{Type: llm.EventText, Text: "The docks are "},
		{Type: llm.EventText, Text: "guarded by the watch."},
		{Type: llm.EventUsage, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}},
		{Type: llm.EventDone, StopReason: "end_turn"},
	}}}
	eng, _, _ := newTestEngine(t, st, provider)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := &stopEvents{cancel: cancel}
	res, err := eng.Exchange(ctx, uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "Who guards the docks?", ev)
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	if len(st.messages) != 2 {
		t.Fatalf("persisted messages = %d (%+v), want the user turn and the partial reply", len(st.messages), st.messages)
	}
	if st.messages[1].Role != storage.PlanningRoleAssistant || st.messages[1].Content != "The docks are" {
		t.Errorf("partial reply = %s %q, want assistant %q", st.messages[1].Role, st.messages[1].Content, "The docks are")
	}
	if res.AssistantMessage.ID != st.messages[1].ID {
		t.Errorf("result does not carry the persisted partial reply")
	}
}

// TestExchange_StopBeforeAnyTextPersistsNoReply: nothing streamed, nothing to
// keep — the user turn stays and is the dangling turn a retry reuses.
func TestExchange_StopBeforeAnyTextPersistsNoReply(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("never seen")}}
	eng, _, _ := newTestEngine(t, st, provider)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := &stopEvents{cancel: cancel, stopFirst: true}
	_, err := eng.Exchange(ctx, uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "hi", ev)
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	if len(st.messages) != 1 || st.messages[0].Role != storage.PlanningRoleUser {
		t.Fatalf("messages = %+v, want only the user turn", st.messages)
	}
	for _, m := range st.messages {
		if m.Role == storage.PlanningRoleAssistant {
			t.Errorf("an empty stop persisted a reply: %+v", m)
		}
	}
}

// TestExchange_StoppedReplyWriteFailureIsAnError: a stopped partial that cannot
// be written is reported as a failure, not as a clean stop — the result carries
// no reply the client could take for persisted.
func TestExchange_StoppedReplyWriteFailureIsAnError(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.replyErr = errors.New("disk full")
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{{
		{Type: llm.EventText, Text: "The docks are "},
		{Type: llm.EventText, Text: "guarded."},
		{Type: llm.EventDone, StopReason: "end_turn"},
	}}}
	eng, _, _ := newTestEngine(t, st, provider)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res, err := eng.Exchange(ctx, uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "Who guards the docks?", &stopEvents{cancel: cancel})
	if err == nil || errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want a persist failure that is not a clean stop", err)
	}
	if !errors.Is(err, st.replyErr) {
		t.Errorf("err = %v, want it to wrap the write failure", err)
	}
	if res.AssistantMessage.ID != uuid.Nil {
		t.Errorf("result carries a reply that was never written: %+v", res.AssistantMessage)
	}
	if len(st.messages) != 1 || st.messages[0].Role != storage.PlanningRoleUser {
		t.Fatalf("messages = %+v, want only the user turn", st.messages)
	}
}

// cancelAfterText cancels the exchange ctx once the last delta has reached the
// client, but reports the send as delivered: the client went away right after
// reading the whole answer.
type cancelAfterText struct {
	cancel context.CancelFunc
	text   strings.Builder
}

func (c *cancelAfterText) Text(delta string) error {
	c.text.WriteString(delta)
	c.cancel()
	return nil
}
func (c *cancelAfterText) Tool(string, bool) {}

// TestExchange_CancelAfterTheAnswerStillPersistsIt: a disconnect that lands
// after the model finished must not lose the answer — it is written on a ctx
// the cancel does not reach, and the exchange reports success.
func TestExchange_CancelAfterTheAnswerStillPersistsIt(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The night watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ev := &cancelAfterText{cancel: cancel}
	res, err := eng.Exchange(ctx, uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "Who guards the docks?", ev)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if len(st.messages) != 2 || st.messages[1].Role != storage.PlanningRoleAssistant || st.messages[1].Content != "The night watch." {
		t.Fatalf("messages = %+v, want the user turn and the full answer", st.messages)
	}
	if res.AssistantMessage.ID != st.messages[1].ID {
		t.Errorf("result does not carry the persisted answer")
	}
}

// TestExchange_ProviderFailureDoesNotPersistAPartial: only Stop keeps a partial.
// A provider that breaks off mid-reply leaves the user turn dangling, so the
// GM's "Try again" re-runs it instead of continuing from a broken reply.
func TestExchange_ProviderFailureDoesNotPersistAPartial(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{{
		{Type: llm.EventText, Text: "The docks are"},
		{Type: llm.EventError, Err: "connection reset"},
	}}}
	eng, _, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID, "hi", &ev)
	if err == nil || errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want a provider failure that is not a stop", err)
	}
	if len(st.messages) != 1 || st.messages[0].Role != storage.PlanningRoleUser {
		t.Fatalf("messages = %+v, want only the dangling user turn", st.messages)
	}
}

// countUserTurns counts the user turns carrying text in one provider request.
func countUserTurns(req llm.Request, text string) int {
	n := 0
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser && m.Text == text {
			n++
		}
	}
	return n
}

// TestExchange_RetryReusesTheDanglingUserTurn: a failed exchange left the GM's
// message without a reply; sending the same text again is a retry — the row is
// reused (one user turn in the thread) and the model sees the question once.
func TestExchange_RetryReusesTheDanglingUserTurn(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.thread.Title = "Docks"
	st.messages = []storage.PlanningMessage{
		{ID: uuid.New(), Role: storage.PlanningRoleUser, Content: "Earlier question"},
		{ID: uuid.New(), Role: storage.PlanningRoleAssistant, Content: "Earlier answer"},
		{ID: uuid.New(), Role: storage.PlanningRoleUser, Content: "Who guards the docks?"},
	}
	dangling := st.messages[2].ID
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The watch does.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	res, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"  Who guards the docks?  ", &ev)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if len(st.messages) != 4 {
		t.Fatalf("messages = %d, want the reused user turn plus one reply", len(st.messages))
	}
	if res.UserMessage.ID != dangling {
		t.Errorf("user message = %s, want the reused row %s", res.UserMessage.ID, dangling)
	}
	if st.messages[3].Role != storage.PlanningRoleAssistant || st.messages[3].Content != "The watch does." {
		t.Errorf("reply = %+v", st.messages[3])
	}
	if got := countUserTurns(provider.reqs[0], "Who guards the docks?"); got != 1 {
		t.Errorf("the model saw the question %d times, want once", got)
	}
}

// TestExchange_DifferentTextAfterADanglingTurnAppends: only an identical
// message is a retry; anything else is a new turn.
func TestExchange_DifferentTextAfterADanglingTurnAppends(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.thread.Title = "Docks"
	st.messages = []storage.PlanningMessage{{ID: uuid.New(), Role: storage.PlanningRoleUser, Content: "Who guards the docks?"}}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("The watch.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	if _, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"And at night?", &ev); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if len(st.messages) != 3 || st.messages[1].Content != "And at night?" {
		t.Fatalf("messages = %+v, want the old turn, the new turn and a reply", st.messages)
	}
	// The earlier dangling turn is still history the model sees.
	if got := countUserTurns(provider.reqs[0], "Who guards the docks?"); got != 1 {
		t.Errorf("history lost the earlier turn (seen %d times)", got)
	}
}

// TestExchange_AnsweredTurnIsNotReused: the same question asked again after it
// WAS answered is a new turn, not a retry.
func TestExchange_AnsweredTurnIsNotReused(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.thread.Title = "Docks"
	st.messages = []storage.PlanningMessage{
		{ID: uuid.New(), Role: storage.PlanningRoleUser, Content: "Recap please"},
		{ID: uuid.New(), Role: storage.PlanningRoleAssistant, Content: "Here it is."},
	}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Again.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	var ev collectEvents
	if _, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"Recap please", &ev); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if len(st.messages) != 4 {
		t.Fatalf("messages = %d, want a fresh user turn and reply appended", len(st.messages))
	}
}

func TestTrimHistory_KeepsNewestWithinBudget(t *testing.T) {
	long := strings.Repeat("x", historyCharBudget) // one message eating the whole budget
	history := []storage.PlanningMessage{
		{Role: storage.PlanningRoleUser, Content: long},
		{Role: storage.PlanningRoleAssistant, Content: "recent answer"},
		{Role: storage.PlanningRoleUser, Content: "recent question"},
	}
	kept := trimHistory(history)
	if len(kept) != 2 {
		t.Fatalf("kept = %d messages, want the 2 newest", len(kept))
	}
	if kept[0].Content != "recent answer" || kept[1].Content != "recent question" {
		t.Errorf("kept wrong messages: %+v", kept)
	}
}

func TestAutoTitle(t *testing.T) {
	if got := autoTitle("Plan the heist\nwith details"); got != "Plan the heist" {
		t.Errorf("autoTitle multiline = %q", got)
	}
	long := strings.Repeat("ä", autoTitleRunes+10)
	if got := autoTitle(long); got != strings.Repeat("ä", autoTitleRunes)+"…" {
		t.Errorf("autoTitle long = %q (len %d)", got, len([]rune(got)))
	}
}

func TestStablePrefix_IsStableAcrossExchanges(t *testing.T) {
	butler := storage.Agent{Name: "Glyphoxa", Persona: "Dry wit."}
	a := stablePrefix(butler)
	b := stablePrefix(butler)
	if a != b {
		t.Errorf("stable prefix differs between calls")
	}
	if !strings.Contains(a, "Dry wit.") {
		t.Errorf("persona missing from prefix: %q", a)
	}
}

// roomyAllowance has plenty left: only the in-flight cap can refuse.
type roomyAllowance struct{}

func (roomyAllowance) AllowanceState(context.Context, uuid.UUID) (spend.AllowanceState, error) {
	included := 100.0
	return spend.AllowanceState{IncludedUSD: &included}, nil
}

// A Tenant with its maximum of paid calls in flight gets the busy sentinel
// itself, unwrapped like the exhausted one (#685): the RPC tier maps it to a
// retryable refusal, and nothing is spent or persisted.
func TestExchange_BusyPassesThrough(t *testing.T) {
	campaignID, tenantID := uuid.New(), uuid.New()
	st := newFakeStore(campaignID)
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("never reached")}}
	eng, _, _ := newTestEngine(t, st, provider, withAllowance(roomyAllowance{}))
	for range 3 {
		if _, err := eng.metering.Begin(context.Background(), tenantID, nil); err != nil {
			t.Fatalf("holding a slot: %v", err)
		}
	}

	var ev collectEvents
	_, err := eng.Exchange(context.Background(), tenantID, storage.Campaign{ID: campaignID}, st.thread.ID, "hi", &ev)
	if err != billing.ErrPaidCallsBusy { //nolint:errorlint // identity: passed through unwrapped
		t.Fatalf("err = %v, want billing.ErrPaidCallsBusy itself", err)
	}
	if provider.calls != 0 || len(st.messages) != 0 {
		t.Errorf("provider calls = %d, messages = %d; want nothing spent or persisted", provider.calls, len(st.messages))
	}
}

// proposeGrant is the Butler's campaign-wide chat grant of propose_knowledge.
func proposeGrant(st *fakeStore) storage.ToolGrant {
	return storage.ToolGrant{AgentID: st.butler.ID, ToolName: "propose_knowledge", Surface: storage.GrantSurfaceChat,
		Config: []byte(`{"scope":"campaign"}`)}
}

// TestExchange_DoesNotDeclareReplyComplete pins #687's opt-out: the planning
// chat's loop never honors the reply_complete mark, so it never declares it
// (a declared-but-unhonored mark would leave the follow-up round empty,
// errEmptyAnswer).
func TestExchange_DoesNotDeclareReplyComplete(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.grants = []storage.ToolGrant{proposeGrant(st)}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{textDone("Noted.")}}
	eng, _, _ := newTestEngine(t, st, provider)

	if _, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"Bart owes the party two silver.", &collectEvents{}); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	var found bool
	for _, d := range provider.reqs[0].Tools {
		if d.Name != "propose_knowledge" {
			continue
		}
		found = true
		if strings.Contains(string(d.InputSchema), tool.ReplyCompleteArg) || strings.Contains(d.Description, tool.ReplyCompleteArg) {
			t.Errorf("planning chat declared the reply mark: %s / %q", d.InputSchema, d.Description)
		}
	}
	if !found {
		t.Fatal("propose_knowledge not declared")
	}
}

// TestExchange_ProposalRoundKeepsFollowUpAnswer pins the case that reverted
// the first #687 fix: in the planning chat the round after a proposal IS the
// persisted answer (ADR-0062), so even a model-invented reply_complete:true
// never ends the exchange early.
func TestExchange_ProposalRoundKeepsFollowUpAnswer(t *testing.T) {
	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.grants = []storage.ToolGrant{proposeGrant(st)}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventText, Text: "I'll note that."},
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "propose_knowledge",
				Input: []byte(`{"kind":"fact","subject":"Bart","fact":"Bart owes the party two silver.","reply_complete":true}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("Proposed - it waits in the queue."),
	}}
	eng, _, writer := newTestEngine(t, st, provider)

	if _, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"Bart owes the party two silver.", &collectEvents{}); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if provider.calls != 2 {
		t.Errorf("provider calls = %d, want 2 (the follow-up round runs)", provider.calls)
	}
	if n := len(st.messages); n != 2 || st.messages[1].Content != "Proposed - it waits in the queue." {
		t.Errorf("persisted = %+v, want the follow-up round's text as the answer", st.messages)
	}
	if writer.proposals != 1 {
		t.Errorf("proposals = %d, want 1", writer.proposals)
	}
}

// TestExchange_ProposalRoundLogsNoUnmarkedFollowUp — #687 review: the planning
// chat's normal flow is prose + a proposal call, then the follow-up round that
// IS the persisted answer (ADR-0062). The voice-only "follow-up round spoke"
// INFO line reads as a double answer, so this flow must never log it.
func TestExchange_ProposalRoundLogsNoUnmarkedFollowUp(t *testing.T) {
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(orig) })

	campaignID := uuid.New()
	st := newFakeStore(campaignID)
	st.grants = []storage.ToolGrant{proposeGrant(st)}
	provider := &scriptedProvider{scripts: [][]llm.StreamEvent{
		{
			{Type: llm.EventText, Text: "I'll note that."},
			{Type: llm.EventToolCall, ToolCall: llm.ToolCall{ID: "c1", Name: "propose_knowledge",
				Input: []byte(`{"kind":"fact","subject":"Bart","fact":"Bart owes the party two silver."}`)}},
			{Type: llm.EventDone, StopReason: "tool_use"},
		},
		textDone("Proposed - it waits in the queue."),
	}}
	eng, _, writer := newTestEngine(t, st, provider)

	if _, err := eng.Exchange(context.Background(), uuid.New(), storage.Campaign{ID: campaignID}, st.thread.ID,
		"Bart owes the party two silver.", &collectEvents{}); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if writer.proposals != 1 || provider.calls != 2 {
		t.Fatalf("proposals = %d, provider calls = %d; want 1 and 2 (the flow under test ran)", writer.proposals, provider.calls)
	}
	if strings.Contains(buf.String(), "follow-up round spoke") {
		t.Errorf("planning chat logged the voice double-answer line:\n%s", buf.String())
	}
}
