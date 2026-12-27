package planchat

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/llmcall"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// The voice surface of the planning chat (ADR-0074). In a Planning Call the
// Campaign's Butler answers a planning thread out loud in a Discord voice
// channel; what it is asked arrives as speech-to-text, what it answers is read
// aloud. The engine does not know any of that: [Engine.VoiceExchange] is
// [Engine.Exchange] with an [exchangeMode], and everything that makes the
// planning chat what it is — the allowance gate, the chat-surface grants, the
// tool belt, the persisted thread, the ledger flush — is the same code.

// exchangeMode is what a Planning Call's exchange does differently from the
// typed chat's. The zero value is the typed chat. The differences, all of them:
//
//   - the model is resolved through SelectPlanningVoice instead of SelectChat
//     (and the priced-only rule of the Platform Key covers that choice too);
//   - the system prompt is the unchanged chat prefix plus [voiceInstructions],
//     which say so when the exchange runs without the Scene tools;
//   - an exchange of a call that is open to everyone marks the thread as
//     holding other people's speech before it stores the user turn;
//   - LLM usage is also handed to usage, the call's spend meter;
//   - a round cut before its usage arrived is metered by an estimate;
//   - the usage log line names the surface.
type exchangeMode struct {
	voice bool
	// usage also receives the exchange's LLM usage. nil = none; never an
	// interface wrapping a nil pointer ([liveSink]).
	usage observe.UsageSink
	// greeted reports whether the caller has heard the Butler's opening. nil
	// reads as true.
	greeted func() bool
	// open says the call hears everyone in the channel ([VoiceOptions.OpenToAll]).
	open bool
}

// surface names the mode in the usage log line.
func (m exchangeMode) surface() string {
	if m.voice {
		return "voice"
	}
	return "chat"
}

// proposalSurface returns the Knowledge Proposal surface for this exchange
// (ADR-0052, ADR-0062, ADR-0074, #646): typed planning chat and GM-only
// Planning Calls are GM-private ('chat'); an Open Planning Call is
// player-audible ('open_planning_call') so it never receives OwnPending echoes
// of 'chat' proposals.
func (m exchangeMode) proposalSurface() storage.ProposalSurface {
	if m.open {
		return storage.ProposalSurfaceOpenPlanningCall
	}
	return storage.ProposalSurfaceChat
}

// systemPrompt is the exchange's system message: the stable prefix, followed
// on a Planning Call by the voice instructions. scenesWithheld is the
// [ScenesWithheld] mark of this exchange's ctx, read anew for every exchange:
// the typed chat's prompt ignores it, a Planning Call's says so.
func (m exchangeMode) systemPrompt(butler storage.Agent, scenesWithheld bool) string {
	if !m.voice {
		return stablePrefix(butler)
	}
	return voicePrefix(butler, m.greeted == nil || m.greeted(), scenesWithheld)
}

// VoiceOptions is what a Planning Call hands each of its exchanges.
type VoiceOptions struct {
	// Usage additionally receives the exchange's LLM usage: the call's spend
	// meter, so its ADR-0046 caps count the Butler's thinking like its speech.
	// nil means none; an interface holding a nil pointer is read as nil too.
	Usage observe.UsageSink
	// Greeted reports whether the caller has already heard the Butler introduce
	// itself in this call. While it reports false the prompt asks for a
	// one-sentence introduction at the start of the answer instead of
	// forbidding one. nil is treated as greeted.
	Greeted func() bool
	// OpenToAll says the call this exchange belongs to hears everyone in the
	// channel, not only the Game Master. The engine then marks the thread as
	// holding other people's speech before it stores the user turn (ADR-0074,
	// section 6), and fails the exchange when it cannot. It says nothing about
	// the Scene tools: those are withheld per exchange through [WithoutScenes].
	OpenToAll bool
}

// VoiceExchange runs one exchange of a Planning Call (ADR-0074) in thread
// threadID of campaign: text is what was heard, ev receives the answer as it
// streams (to be spoken). It is [Engine.Exchange] in every respect but the
// ones [exchangeMode] lists, so the thread it writes is an ordinary planning
// thread and the typed chat can pick it up afterwards.
//
// Cancelling ctx is how a turn is cut (somebody spoke over the Butler): what
// had streamed by then is persisted as the reply and the error wraps
// [ErrStopped], exactly like the typed chat's Stop.
func (e *Engine) VoiceExchange(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev Events, opts VoiceOptions) (Result, error) {
	return e.exchange(ctx, tenantID, campaign, threadID, text, ev, exchangeMode{
		voice:   true,
		usage:   liveSink(opts.Usage),
		greeted: opts.Greeted,
		open:    opts.OpenToAll,
	})
}

// liveSink returns sink, or a true nil when there is none: an interface that
// holds a nil pointer is not nil, and teeing usage into it would dereference
// the pointer on the first metered token.
func liveSink(sink observe.UsageSink) observe.UsageSink {
	if sink == nil {
		return nil
	}
	if v := reflect.ValueOf(sink); v.Kind() == reflect.Pointer && v.IsNil() {
		return nil
	}
	return sink
}

// GreetingFacts is what a Planning Call's opening line is assembled from.
type GreetingFacts struct {
	// ButlerName is the name of the Campaign's Butler.
	ButlerName string
	// Tools are the names of the chat tools an exchange under the same ctx
	// could use: granted to the Butler on the chat surface AND not withheld by
	// a ctx mark ([WithoutScenes], [WithoutTranscripts]). Sorted by name.
	Tools []string
}

// VoiceGreetingFacts reads what the Butler of campaign can truthfully say
// about itself when it opens a Planning Call: its name and the tools it may
// use. The tool names come from the same grant filtering an exchange runs
// ([Engine.grantSet]), under the same ctx marks, so the greeting never offers
// what the call cannot do. It calls no model and spends nothing.
//
// The Tenant is not read: like an exchange, this trusts its caller to have
// checked that campaign is the Tenant's. The parameter keeps the call shaped
// like [Engine.VoiceExchange], whose caller holds both.
func (e *Engine) VoiceGreetingFacts(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign) (GreetingFacts, error) {
	butler, err := e.store.GetButler(ctx, campaign.ID)
	if err != nil {
		return GreetingFacts{}, fmt.Errorf("planchat: load butler: %w", err)
	}
	grantRows, err := e.store.ListToolGrantsFor(ctx, butler.ID, storage.GrantSurfaceChat)
	if err != nil {
		return GreetingFacts{}, fmt.Errorf("planchat: load chat grants: %w", err)
	}
	includeManagement := e.mgmt != nil && !ManagementWithheld(ctx)
	isGM := !ManagementWithheld(ctx)
	includeWebSearch := e.webSearch != nil && e.webSearch.Available(ctx, tenantID)
	grants, err := e.exchangeGrantSet(ctx, tenantID, campaign, butler.ID, grantRows, nil, false, includeManagement, isGM, includeWebSearch)
	if err != nil {
		return GreetingFacts{}, err
	}
	decls := grants.Declarations()
	facts := GreetingFacts{ButlerName: butler.Name, Tools: make([]string, 0, len(decls))}
	for _, d := range decls {
		facts.Tools = append(facts.Tools, d.Name)
	}
	return facts, nil
}

// ResolvePlanningVoiceLLM names the LLM a Planning Call exchange for this
// Butler's Campaign would run: the same two reads as [Engine.ResolveChatLLM],
// handed to [llmbuild.DeploymentDefault.SelectPlanningVoice]. With no Planning
// Voice Model choice it returns exactly what ResolveChatLLM returns. It
// resolves no key and builds nothing; exported for the same pin at the
// composition root.
func (e *Engine) ResolvePlanningVoiceLLM(ctx context.Context, tenantID uuid.UUID, butler storage.Agent) (llmbuild.ChatLLM, error) {
	return e.resolveLLM(ctx, tenantID, butler, true)
}

// roundWatch sits between a Planning Call exchange's tool loop and its
// provider adapter and notices a round that was cut before the provider
// reported its usage. It counts the rounds the loop starts and, as a usage
// sink teed onto the adapter's recorder, the rounds the adapter metered (the
// adapter meters each round at most once); one more started than metered is
// the cut round. Of that round it keeps the size of what was sent.
//
// The typed chat does not use it: there a Stop mid-generation is the rare path
// and ADR-0045's rule stands (meter what the provider reported, never an
// estimate). In a Planning Call the cut is the common path — there is no wake
// word, so the next thing anyone says supersedes the turn — and an unmetered
// cancelled request is spend the allowance and the call's caps never see.
type roundWatch struct {
	next tool.StreamingProvider

	mu        sync.Mutex
	started   int
	metered   int
	sentRunes int // of the latest round's request
}

// watch puts w in front of next and returns the provider the loop drives.
func (w *roundWatch) watch(next tool.StreamingProvider) tool.StreamingProvider {
	w.next = next
	return w
}

func (w *roundWatch) Generate(ctx context.Context, messages []tool.Message, tools []tool.Decl) (tool.AssistantMessage, error) {
	w.begin(messages, tools)
	return w.next.Generate(ctx, messages, tools)
}

func (w *roundWatch) GenerateStream(ctx context.Context, messages []tool.Message, tools []tool.Decl, onText func(delta string) error) (tool.AssistantMessage, error) {
	w.begin(messages, tools)
	return w.next.GenerateStream(ctx, messages, tools, onText)
}

// begin notes one more round and the size of its request.
func (w *roundWatch) begin(messages []tool.Message, tools []tool.Decl) {
	runes := requestRunes(messages, tools)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.started++
	w.sentRunes = runes
}

// LLMTokens notes that the adapter metered a round. The other two usage
// methods are never called on an LLM adapter's recorder.
func (w *roundWatch) LLMTokens(observe.Provider, string, int, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.metered++
}

func (w *roundWatch) TTSCharacters(observe.Provider, string, int)     {}
func (w *roundWatch) STTAudioSeconds(observe.Provider, time.Duration) {}

// cutInputTokens is the estimated input-token count of the round that ended
// without metered usage, or 0 when every started round was metered (or none
// was started). The estimate is the repo's one token heuristic
// ([llmcall.EstimateTokens]) over everything the request carried.
func (w *roundWatch) cutInputTokens() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.metered >= w.started {
		return 0
	}
	return llmcall.EstimateTokens(w.sentRunes)
}

// requestRunes sizes one provider request: the conversation's prose, the tool
// calls and results it carries from earlier rounds, and the declared tools.
func requestRunes(messages []tool.Message, tools []tool.Decl) int {
	total := 0
	for _, m := range messages {
		total += utf8.RuneCountInString(m.Text)
		for _, c := range m.ToolCalls {
			total += utf8.RuneCountInString(c.Name) + utf8.RuneCount(c.Input)
		}
		for _, r := range m.ToolResults {
			total += utf8.RuneCountInString(r.Content)
		}
	}
	for _, d := range tools {
		total += utf8.RuneCountInString(d.Name) + utf8.RuneCountInString(d.Description) + utf8.RuneCount(d.InputSchema)
	}
	return total
}
