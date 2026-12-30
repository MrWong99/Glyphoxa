// Package planchat is the Butler planning chat engine (#592, ADR-0062): the
// Campaign's Butler (ADR-0009) reachable as a GM-only chat from the Campaign
// screen, with persisted planning threads. One Exchange runs one user message
// through the tool-armed LLM loop (pkg/tool) and streams the reply.
//
// The ADR-0062 decisions this package implements:
//
//   - Metering: each exchange opens one call on the off-session metering
//     seam ([billing.OffSession], the one path every off-session paid call
//     takes — #658), which prices it on a caps-free meter and flushes to the
//     Usage Ledger PER EXCHANGE with Tenant attribution; the thread/campaign
//     attribution rides a structured log line, matching the recap/assist
//     posture. Never cap-gated — ADR-0046's live caps are Voice-Session-only.
//   - Allowance gate: the same seam checks the ADR-0055 monthly allowance
//     BEFORE each exchange; a refusal is [ErrAllowanceExhausted], a clear
//     in-chat refusal, never a silent drop. BYOK tenants are metered
//     identically but their plan carries no included allowance, so the same
//     check passes them through (ADR-0055 scoping).
//   - Model: one resolution, [llmbuild.DeploymentDefault.SelectChat] (ADR-0062
//     amendment 2026-11-22) — the Butler's chat_llm_provider_config_id
//     (reserved, no writer), else the Tenant's chat choice (its single
//     'chat_llm' Provider Config: a provider and a model, keyed by the chat
//     row's own key, else the Tenant's key in that provider's LLM slot, else
//     the Platform Key behind the entitlement, never another provider), else
//     "same as voice" (the Tenant's 'llm' config), else the deployment default
//     (ADR-0036). Choosing a chat model never touches the voice loop's
//     selection, and the Configuration screen reads the same function.
//   - Tuning: the provider is built by [llmbuild.NewChat], so Anthropic thinks
//     under the chat policy (adaptive, effort medium) with a 16000-token reply
//     cap; every other provider keeps 4096.
//   - Prompt: a stable prefix (Persona + chat-tool instructions) + thread
//     history; no roster, no volatile tail (see prompt.go).
//   - Tools: the chat belt (tools.go) hydrated from the Butler's CHAT-surface
//     grant rows — disjoint from the voice grants (ADR-0029/0062).
//   - Voice: a Planning Call (ADR-0074) answers a planning thread out loud
//     through this same engine. [Engine.VoiceExchange] is the same exchange
//     path with a spoken-style addendum to the prompt and the Planning Voice
//     Model in front of the model ladder (voice.go). An exchange of a call
//     that is open to everyone marks the thread before it stores the turn.
package planchat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/knowledge"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/llmcall"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
	"github.com/MrWong99/Glyphoxa/internal/websearch"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agenttool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
)

const (
	// chatMaxTokens bounds one reply. Prep chat wants room for prose (a recap
	// relay, a set of hooks) — four times the voice default, still bounded.
	chatMaxTokens = 4096
	// chatMaxTokensAnthropic bounds one reply on Anthropic. Thinking tokens
	// count against max_tokens there and the chat policy turns thinking on
	// ([anthropic.ChatThinking]), so 4096 could be spent on reasoning and cut
	// the visible reply short. 16000 is the non-streaming-safe default the API
	// guidance names; the request streams, so no HTTP timeout is in play.
	chatMaxTokensAnthropic = 16000
	// exchangeTimeout bounds one whole exchange (all tool rounds; a recap tool
	// call alone may take up to its own 45s child budget).
	exchangeTimeout = 180 * time.Second
	// autoTitleRunes is how much of the first user message seeds an unnamed
	// thread's title.
	autoTitleRunes = 60
	// MaxMessageRunes bounds one user chat message — a belt-and-braces spend
	// guard (the message seasons a money-spending LLM call) and a junk-input
	// gate, mirroring the assist prompt cap.
	MaxMessageRunes = 4000
	// defaultChatMaxRounds allows multi-step planning workflows (e.g. web
	// search → list voices → create NPC → prepare scene) to complete in one
	// exchange while remaining bounded by exchangeTimeout.
	defaultChatMaxRounds = 15
	// planWebSearchMaxPerTurn bounds web_search calls in one planning exchange.
	planWebSearchMaxPerTurn = 3
	// planWebSearchAnswerBudget / ResultBudget give the typed/spoken planning
	// Butler fuller research digests than the 320-rune Voice Session cap.
	planWebSearchAnswerBudget = 1000
	planWebSearchResultBudget = 2400
)

// ErrAllowanceExhausted is returned when the tenant's ADR-0055 monthly
// allowance is spent: the exchange is refused BEFORE any provider call, and
// the RPC layer surfaces it as a clear in-chat refusal (ADR-0062).
//
// It is an ALIAS for the metering seam's sentinel, not a second value: every
// off-session surface refuses with the same error, and two distinct sentinels
// would compare unequal under errors.Is and silently kill one mapper's branch.
var ErrAllowanceExhausted = billing.ErrAllowanceExhausted

// ErrUnpricedOnPlatformKey is returned when the Tenant's chat choice names a
// model without a price row and would run on the Platform Key. The save path
// refuses that combination (ProviderServer.saveChatModel), but a keyless
// choice borrows the Tenant's key in that provider's LLM slot dynamically: if
// that key is no longer there when the chat runs, the same free-text model
// lands on the Platform Key, where it would be metered at the flat fallback
// rate instead of its real one. The exchange is refused before anything spends
// or persists; saving the choice again (a listed model, or a key of its own)
// clears it.
//
// A Planning Call exchange returns it for the Planning Voice Model choice
// (ADR-0074) under the same rule: that choice holds a free-text model too, and
// has no key of its own at all.
var ErrUnpricedOnPlatformKey = errors.New("planchat: the chat model has no price on record and cannot run on the platform key")

// ErrStopped is returned when the client went away mid-exchange — the GM
// pressed Stop, or the tab closed. Whatever had already streamed is persisted
// as the assistant turn and returned in the [Result] (ADR-0062 amendment
// 2026-11-26); nothing failed, so the RPC layer does not log it as a fault.
var ErrStopped = errors.New("planchat: the exchange was stopped by the client")

// persistTimeout bounds the detached writes that outlive a cancelled exchange.
const persistTimeout = 10 * time.Second

// Store is the narrow storage surface the engine needs; *storage.Store
// satisfies it.
type Store interface {
	GetButler(ctx context.Context, campaignID uuid.UUID) (storage.Agent, error)
	ListToolGrantsFor(ctx context.Context, agentID uuid.UUID, surface storage.GrantSurface) ([]storage.ToolGrant, error)
	GetProviderConfig(ctx context.Context, id uuid.UUID) (storage.ProviderConfig, error)
	ListProviderConfigs(ctx context.Context, tenantID uuid.UUID) ([]storage.ProviderConfig, error)
	GetPlanningThread(ctx context.Context, campaignID, id uuid.UUID) (storage.PlanningThread, error)
	ListPlanningMessages(ctx context.Context, campaignID, threadID uuid.UUID) ([]storage.PlanningMessage, error)
	AppendPlanningMessage(ctx context.Context, campaignID, threadID uuid.UUID, role, content string) (storage.PlanningMessage, error)
	RenamePlanningThread(ctx context.Context, campaignID, id uuid.UUID, title string) (storage.PlanningThread, error)
	// MarkPlanningThreadOpenCall sets the thread's open-call mark (ADR-0074).
	MarkPlanningThreadOpenCall(ctx context.Context, campaignID, id uuid.UUID) error
	ListNodeAppearances(ctx context.Context, campaignID, nodeID uuid.UUID, limit int) ([]storage.AppearanceHit, error)
	// The Scene tools (ADR-0072).
	sceneStore
}

// Searcher is the #591 retrieval surface the tool belt reads; *search.Engine
// satisfies it.
type Searcher interface {
	SearchNodes(ctx context.Context, campaignID uuid.UUID, access search.Access, query string, limit int) ([]storage.KGNode, error)
	SearchTranscripts(ctx context.Context, campaignID uuid.UUID, access search.Access, query string, limit int) (search.TranscriptResults, error)
}

// ProviderFactory builds the LLM provider for a resolved (providerID, key) —
// the cassette/test seam, defaulting to [llmbuild.NewChat] (the chat tuning).
type ProviderFactory func(providerID, apiKey string) (llm.Provider, error)

// Events receives one exchange's stream: prose deltas as they arrive and one
// call per executed tool. The RPC layer maps them onto stream frames. Text's
// error aborts the exchange (a closed stream).
type Events interface {
	Text(delta string) error
	Tool(name string, isErr bool)
}

// Result is one successful exchange's outcome: the persisted rows and the
// thread (whose title this exchange may have auto-filled).
type Result struct {
	UserMessage      storage.PlanningMessage
	AssistantMessage storage.PlanningMessage
	Thread           storage.PlanningThread
}

// Engine runs planning chat exchanges. Build once at boot with [NewEngine];
// safe for concurrent use (its deps are; per-exchange state is local).
type Engine struct {
	store    Store
	cipher   *crypto.Cipher
	search   Searcher
	writer   tool.KGWriter       // knowledge.Adapter — campaign-stamped per exchange
	recapper tool.Recapper       // knowledge.RecapAdapter — same stamping
	metering *billing.OffSession // gates + ledgers every exchange (#658)
	metrics  observe.StageRecorder
	log      *slog.Logger

	keyEnt             llmbuild.PlatformKeyEntitlement // nil = everything allowed
	llmDefault         llmbuild.DeploymentDefault      // zero = the code default (Groq)
	newProvider        ProviderFactory
	themeGen           ThemeGenerator         // nil = propose_theme tool disabled
	mgmt               ManagementStore        // nil = direct campaign management tools disabled
	webSearch          WebSearchService       // nil = web_search tool disabled
	voices             VoiceLister            // nil = list_voices degrades gracefully
	speakers           SpeakerInvalidator     // nil = no speaker cache invalidation
	blobs              BlobDeleter            // nil = deleted node portraits not purged
	glyphoxaTools      *glyphoxatools.Service // nil = constructed lazily from e's deps
	glyphoxaHasSession bool                   // true when injected glyphoxaTools has live session control
	sessionCtl         glyphoxatools.SessionControl
	maxRounds          int
}

// Option configures NewEngine.
type Option func(*Engine)

// WithLLMDefault sets the deployment-default LLM (#702) a Tenant with no LLM
// Provider Config runs on. Unset is the code default (Groq, ADR-0036).
func WithLLMDefault(d llmbuild.DeploymentDefault) Option {
	return func(e *Engine) { e.llmDefault = d }
}

// WithKeyEntitlement wires the platform-key entitlement (ADR-0054/0055) the
// env-fallback key resolution consults; nil grants everything (self-host).
func WithKeyEntitlement(ent llmbuild.PlatformKeyEntitlement) Option {
	return func(e *Engine) { e.keyEnt = ent }
}

// WithProviderFactory overrides how the LLM provider is constructed (tests).
func WithProviderFactory(f ProviderFactory) Option {
	return func(e *Engine) { e.newProvider = f }
}

// WithThemeGenerator wires the shared AI Theme generator so GM typed Planning
// Threads expose the propose_theme tool (ADR-0076 §8, #876). Nil leaves it off.
func WithThemeGenerator(g ThemeGenerator) Option {
	return func(e *Engine) { e.themeGen = g }
}

// WithManagementStore overrides the [ManagementStore] backing the GM-only
// direct campaign management tools. By default [NewEngine] auto-detects when
// store implements [ManagementStore] (as *storage.Store does).
func WithManagementStore(m ManagementStore) Option {
	return func(e *Engine) { e.mgmt = m }
}

// WithWebSearch wires the shared [websearch.Service] so the Butler can run
// web_search in Planning Threads and Planning Calls when a Search Backend
// resolves for the Tenant (ADR-0071 amendment). Nil leaves web_search off.
func WithWebSearch(ws WebSearchService) Option {
	return func(e *Engine) { e.webSearch = ws }
}

// WithVoiceLister wires a Tenant-scoped TTS voice catalog reader for
// list_voices so the Butler can pick real voice IDs when creating/editing NPCs.
func WithVoiceLister(l VoiceLister) Option {
	return func(e *Engine) { e.voices = l }
}

// WithSpeakerInvalidator wires speaker-cache invalidation for Player Character
// mutations performed by the planning Butler.
func WithSpeakerInvalidator(inv SpeakerInvalidator) Option {
	return func(e *Engine) { e.speakers = inv }
}

// WithBlobDeleter wires portrait blob cleanup when delete_node deletes a Node
// that carried a portrait.
func WithBlobDeleter(b BlobDeleter) Option {
	return func(e *Engine) { e.blobs = b }
}

// WithSessionControl wires live Voice Session controls (get_session_state
// live fields, switch_scene, set_agent_mute, set_standin) for the Butler
// planning chat and planning calls.
func WithSessionControl(sc glyphoxatools.SessionControl) Option {
	return func(e *Engine) { e.sessionCtl = sc }
}

// WithGlyphoxaTools injects a shared *glyphoxatools.Service backing
// glyphoxa_help, get_session_state, list_proposals, list_highlights,
// switch_scene, set_agent_mute, set_standin, set_party_marker, and set_recording.
func WithGlyphoxaTools(svc *glyphoxatools.Service, hasSessionControl bool) Option {
	return func(e *Engine) {
		e.glyphoxaTools = svc
		e.glyphoxaHasSession = hasSessionControl
	}
}

// NewEngine builds the chat engine. store, searcher, writer, recapper and
// metering are wiring requirements; metering is the off-session seam that
// carries the ADR-0055 allowance gate (wired for open admission mode at the
// composition root) and the Usage Ledger write. cipher may be nil (BYOK saves
// then fail loudly at key resolution, the keyless posture). metrics/log
// default to no-op/slog.Default.
func NewEngine(store Store, cipher *crypto.Cipher, searcher Searcher, writer tool.KGWriter, recapper tool.Recapper, metering *billing.OffSession, metrics observe.StageRecorder, log *slog.Logger, opts ...Option) *Engine {
	if store == nil || searcher == nil || writer == nil || recapper == nil || metering == nil {
		panic("planchat: NewEngine: nil store, searcher, writer, recapper, or metering")
	}
	if metrics == nil {
		metrics = observe.Discard{}
	}
	if log == nil {
		log = slog.Default()
	}
	e := &Engine{
		store:       store,
		cipher:      cipher,
		search:      searcher,
		writer:      writer,
		recapper:    recapper,
		metering:    metering,
		metrics:     metrics,
		log:         log,
		newProvider: llmbuild.NewChat,
	}
	if ms, ok := store.(ManagementStore); ok {
		e.mgmt = ms
	}
	for _, o := range opts {
		o(e)
	}
	return e
}

// Exchange runs one chat exchange in thread threadID of campaign: gate →
// resolve provider → persist the user message (crash-safe before any provider
// call) → run the tool loop, streaming through ev → persist the reply. The
// ledger flush and the attribution log run on success AND failure, so metered
// tokens are never orphaned (the #272 review rule).
func (e *Engine) Exchange(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev Events) (Result, error) {
	return e.exchange(ctx, tenantID, campaign, threadID, text, ev, exchangeMode{})
}

// exchange is the ONE exchange path (ADR-0062), shared by the typed chat
// ([Engine.Exchange]) and a Planning Call ([Engine.VoiceExchange], ADR-0074).
// mode carries the few things a Planning Call does differently (see
// [exchangeMode]); the zero mode is the typed chat. The allowance gate, the
// chat-surface grants, the tool belt, the persistence rules, the auto-title
// and the ledger flush are the same for both.
func (e *Engine) exchange(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev Events, mode exchangeMode) (Result, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Result{}, fmt.Errorf("planchat: empty message")
	}
	if utf8.RuneCountInString(text) > MaxMessageRunes {
		return Result{}, fmt.Errorf("planchat: message is too long")
	}

	thread, err := e.store.GetPlanningThread(ctx, campaign.ID, threadID)
	if err != nil {
		return Result{}, fmt.Errorf("planchat: load thread: %w", err)
	}

	// Open the exchange's metered call. The ADR-0055 allowance gate runs inside
	// Begin, BEFORE anything spends or persists, and a read error fails closed
	// (the session-start precedent): when the gate cannot be evaluated, the
	// exchange must not silently spend platform money. The call's recorder is
	// the per-exchange caps-free meter TEE'd with the durable Usage Ledger
	// (ADR-0062: flush per exchange).
	call, err := e.metering.Begin(ctx, tenantID, e.metrics)
	if err != nil {
		// Exhausted (ceiling included) and busy (#685) pass through as the
		// seam returned them: the RPC tier maps each to its own refusal.
		if errors.Is(err, ErrAllowanceExhausted) || errors.Is(err, billing.ErrPaidCallsBusy) {
			return Result{}, err
		}
		return Result{}, fmt.Errorf("planchat: allowance check: %w", err)
	}
	// Every exit from here on closes the call (#685): a refusal before the
	// provider call must not hold the Tenant's slot and reservation. The
	// explicit Close below flushes first; this second one is a no-op then.
	defer call.Close(ctx)
	rec := call.Recorder()
	// A Planning Call's exchanges are also the call's spend: their LLM usage
	// reaches the call's meter too, so its ADR-0046 caps count what the Butler
	// thinks as well as what it hears and says. The ledger above still sees it
	// exactly once.
	if mode.usage != nil {
		rec = observe.TeeUsage(rec, mode.usage)
	}

	butler, err := e.store.GetButler(ctx, campaign.ID)
	if err != nil {
		return Result{}, fmt.Errorf("planchat: load butler: %w", err)
	}

	grantRows, err := e.store.ListToolGrantsFor(ctx, butler.ID, storage.GrantSurfaceChat)
	if err != nil {
		return Result{}, fmt.Errorf("planchat: load chat grants: %w", err)
	}

	// One resolution for the provider, the model and the key (SelectChat): the
	// same function names them on the Configuration screen. A chat choice with
	// no reachable key stops HERE with ErrNoPlatformKeyEntitlement — before the
	// user message is persisted or a provider is built — and never runs on
	// another provider instead. A Planning Call resolves through
	// SelectPlanningVoice, the same ladder behind one more Tenant choice.
	sel, err := e.resolveLLM(ctx, tenantID, butler, mode.voice)
	if err != nil {
		return Result{}, err
	}
	key, err := llmbuild.ResolveKeyGated(ctx, e.keyEnt, tenantID, e.cipher, sel.KeyConfig, sel.KeyComponent)
	if err != nil {
		return Result{}, err
	}
	providerID, model := sel.Provider, sel.Model
	// The Platform Key runs priced models only. The save path enforces that for
	// a chat choice; this is the same rule at call time, because the key rung a
	// keyless choice resolves to can change after the save
	// ([ErrUnpricedOnPlatformKey]). Only a choice is checked — the chat choice
	// and the Planning Voice Model choice, which stores a free-text model the
	// same way: "same as voice" and the deployment default are the voice model,
	// governed by the voice slot's own rule.
	if (sel.Source == llmbuild.ChatSourceChoice || sel.Source == llmbuild.ChatSourcePlanningVoice) &&
		sel.KeySource == llmbuild.ChatKeyPlatform &&
		!spend.LLMPriced(observe.Provider(providerID), model) {
		return Result{}, fmt.Errorf("planchat: model %q on %s: %w", model, providerID, ErrUnpricedOnPlatformKey)
	}
	provider, err := e.newProvider(providerID, key)
	if err != nil {
		return Result{}, fmt.Errorf("planchat: build provider: %w", err)
	}
	// SelectChat never returns an empty provider or model: no row resolves to
	// the deployment default (#702), never to a bare "" a later hop would read
	// as Groq, and the adapter's usage metering is priced on the real model id
	// (#272 review).

	history, err := e.store.ListPlanningMessages(ctx, campaign.ID, threadID)
	if err != nil {
		return Result{}, fmt.Errorf("planchat: load history: %w", err)
	}

	// An exchange of a Planning Call that is open to everyone stores what other
	// people said. The thread is marked for it BEFORE the first such turn is
	// stored, and the exchange fails closed when the mark cannot be written:
	// the Campaign Bundle exports a marked thread only with the session history
	// (ADR-0074), so an unmarked thread must never hold that speech. The mark is
	// permanent, so a thread that already carries it is not written again.
	if mode.open && !thread.OpenCallSpeech {
		if err := e.store.MarkPlanningThreadOpenCall(ctx, campaign.ID, threadID); err != nil {
			return Result{}, fmt.Errorf("planchat: mark thread as holding open-call speech: %w", err)
		}
		thread.OpenCallSpeech = true
	}

	// Persist the user message BEFORE the provider call: a crash mid-exchange
	// keeps the GM's words (ADR-0062's crash-safe posture). A failed exchange
	// leaves it in the thread as a dangling turn (no reply after it); sending
	// the same text again is the GM's "Try again", which reuses that row
	// instead of appending a duplicate (ADR-0062 amendment 2026-11-26).
	var userMsg storage.PlanningMessage
	if last, ok := danglingTurn(history, text); ok {
		userMsg = last
		history = history[:len(history)-1] // buildMessages appends it again
	} else {
		userMsg, err = e.store.AppendPlanningMessage(ctx, campaign.ID, threadID, storage.PlanningRoleUser, text)
		if err != nil {
			return Result{}, fmt.Errorf("planchat: persist user message: %w", err)
		}
	}
	if thread.Title == "" {
		if renamed, err := e.store.RenamePlanningThread(ctx, campaign.ID, threadID, autoTitle(text)); err == nil {
			thread = renamed
		} else {
			e.log.Warn("planchat: auto-title failed", "thread_id", threadID, "err", err)
		}
	}

	includeThemeTool := e.themeGen != nil && !mode.voice && !ThemeDraftsWithheld(ctx)
	isGM := !mode.open && !ManagementWithheld(ctx)
	includeManagement := e.mgmt != nil && isGM
	includeWebSearch := e.webSearch != nil && e.webSearch.Available(ctx, tenantID)
	grants, err := e.exchangeGrantSet(ctx, tenantID, campaign, butler.ID, grantRows, ev, includeThemeTool, includeManagement, isGM, includeWebSearch)
	if err != nil {
		return Result{}, err
	}

	// rounds is nil for the typed chat; on a Planning Call it watches the
	// provider rounds for one that is cut before its usage arrives (see
	// [roundWatch]).
	var rounds *roundWatch
	roundRec := rec
	if mode.voice {
		rounds = &roundWatch{}
		roundRec = observe.TeeUsage(rec, rounds)
	}
	adapter := agenttool.NewToolProvider(provider, model, chatMaxTokensFor(providerID),
		agenttool.WithMetrics(roundRec, llmcall.ProviderLabel(providerID)))
	if rounds != nil {
		adapter = rounds.watch(adapter)
	}
	loop := tool.NewLoop(adapter, grants)
	if e.maxRounds > 0 {
		loop.MaxRounds = e.maxRounds
	} else {
		loop.MaxRounds = defaultChatMaxRounds
	}
	// ADR-0071 amendment: in a GM-only planning exchange (never a Campaign
	// Guest or an Open Planning Call), allow writing Tools after a web_search
	// in the same turn so "research X and create an NPC" works in one round
	// trip. Web output remains sanitised and quoted as untrusted, and pseudo-XML
	// call promotion remains unconditionally disabled.
	loop.AllowWritesAfterUntrusted = isGM
	// ADR-0030 amendment (2026-12-27): allow DirectWrite tools inline whenever
	// Scene writes are not withheld (GM typed chat, GM-only calls, and GM-only
	// turns of an Open Planning Call where only prepare_scene is registered).
	// Campaign Guests and non-GM Open Planning Call turns stay strictly false.
	loop.AllowButlerDirectWrite = !ScenesWithheld(ctx)
	loop.OnToolResult = func(_ context.Context, name, content string, isErr bool) {
		if isErr {
			e.log.Warn("planchat: tool error",
				"thread_id", threadID,
				"tool", name,
				"err", textnorm.TruncateRunesEllipsis(content, 240),
			)
		}
		ev.Tool(name, isErr)
	}

	// The tool ctx: campaign-stamped for the knowledge writer / recapper
	// (knowledge.WithCampaign — the off-session path), surface-stamped so
	// Open Planning Calls never receive OwnPending echoes of GM-private chat
	// proposals (ADR-0052/0062/0074, #646), caller-stamped so
	// propose_knowledge attributes proposals to the Butler (ADR-0029), and
	// bounded by the exchange timeout.
	runCtx := knowledge.WithCampaign(ctx, campaign.ID)
	runCtx = knowledge.WithProposalSurface(runCtx, mode.proposalSurface())
	runCtx = tool.WithCaller(runCtx, butler.ID.String())
	// Off-session web_search scope (ADR-0071 amendment): binds key resolution
	// to this Tenant and rate/total search budgets to this thread.
	runCtx = websearch.WithScope(runCtx, websearch.Scope{TenantID: tenantID, BudgetKey: threadID})
	// The recap, web_search, and propose_theme Tools' own LLM/search/image calls
	// are this exchange's spend: hand them this exchange's recorder so they reach
	// its Usage Ledger and estimate instead of opening a nested off-session call.
	runCtx = recap.WithMetering(runCtx, recap.Metering{Rec: rec})
	runCtx = themegen.WithMetering(runCtx, rec)
	runCtx, cancel := context.WithTimeout(runCtx, exchangeTimeout)
	defer cancel()

	// shown is the text that actually reached the client — what the GM saw if
	// they press Stop. sinkErr is set once a send fails: the client is gone.
	var shown strings.Builder
	var sinkErr error
	onText := func(delta string) error {
		if err := ev.Text(delta); err != nil {
			sinkErr = err
			return err
		}
		shown.WriteString(delta)
		return nil
	}

	sysPrompt := mode.systemPrompt(butler, ScenesWithheld(ctx))
	if includeManagement {
		sysPrompt += managementToolInstructions
	}
	if includeWebSearch {
		sysPrompt += webSearchToolInstructions
	}
	if includeThemeTool {
		sysPrompt += themeToolInstructions
	}
	answer, runErr := loop.RunStream(runCtx, buildMessages(sysPrompt, history, text), onText)

	// A Planning Call's turn is routinely cut while the model is still
	// answering: with no wake word, the next thing anyone says supersedes it.
	// The cancelled request never delivers its usage, yet the provider bills
	// what it was sent, so the round is metered by an estimate of its input
	// instead of by nothing (ADR-0074; the typed chat keeps ADR-0045's
	// reported-usage-only rule, where Stop is the rare path).
	if rounds != nil && runErr != nil && (sinkErr != nil || ctx.Err() != nil) {
		if tokens := rounds.cutInputTokens(); tokens > 0 {
			rec.LLMTokens(llmcall.ProviderLabel(providerID), model, tokens, 0)
		}
	}

	// Flush + attribute on BOTH paths: usage may have accrued before a failure,
	// and losing it silently is the one thing the ledger may not do. Close
	// flushes detached from the (possibly cancelled/disconnected) exchange ctx
	// and logs a failure itself.
	flushErr := call.Close(ctx)
	e.log.Info("planchat: llm usage",
		"tenant_id", tenantID,
		"campaign_id", campaign.ID,
		"thread_id", threadID,
		"surface", mode.surface(),
		"provider", providerID,
		"model", model,
		"llm_source", string(sel.Source),
		"key_source", string(sel.KeySource),
		"estimated_usd", call.EstimatedUSD(),
		"flushed", flushErr == nil,
		"ok", runErr == nil,
	)

	// The reply rows are written on a ctx the client's cancel does not reach:
	// a Stop (or a disconnect right after the last delta) must not lose what
	// was already paid for and shown.
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer persistCancel()

	if runErr != nil {
		// Client gone (Stop, closed tab): keep the partial reply the GM saw. A
		// provider failure or the exchange timeout keeps nothing — the user turn
		// stays dangling, so "Try again" re-runs it cleanly.
		if sinkErr != nil || ctx.Err() != nil {
			partial := strings.TrimSpace(shown.String())
			if partial == "" {
				return Result{UserMessage: userMsg, Thread: thread}, fmt.Errorf("%w: %w", ErrStopped, runErr)
			}
			asstMsg, err := e.store.AppendPlanningMessage(persistCtx, campaign.ID, threadID, storage.PlanningRoleAssistant, partial)
			if err != nil {
				return Result{}, fmt.Errorf("planchat: persist stopped reply: %w", err)
			}
			return Result{UserMessage: userMsg, AssistantMessage: asstMsg, Thread: thread}, fmt.Errorf("%w: %w", ErrStopped, runErr)
		}
		return Result{}, fmt.Errorf("planchat: exchange: %w", runErr)
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return Result{}, fmt.Errorf("planchat: exchange: %w", errEmptyAnswer)
	}

	asstMsg, err := e.store.AppendPlanningMessage(persistCtx, campaign.ID, threadID, storage.PlanningRoleAssistant, answer)
	if err != nil {
		return Result{}, fmt.Errorf("planchat: persist assistant message: %w", err)
	}
	return Result{UserMessage: userMsg, AssistantMessage: asstMsg, Thread: thread}, nil
}

// danglingTurn reports whether history ends in a user turn identical to text
// that never got a reply — a failed or reply-less exchange the GM is retrying.
// text is already trimmed; the stored row was trimmed by the same path.
func danglingTurn(history []storage.PlanningMessage, text string) (storage.PlanningMessage, bool) {
	if len(history) == 0 {
		return storage.PlanningMessage{}, false
	}
	last := history[len(history)-1]
	if last.Role != storage.PlanningRoleUser || last.Content != text {
		return storage.PlanningMessage{}, false
	}
	return last, true
}

// errEmptyAnswer marks a model that returned only whitespace — surfaced as a
// retryable failure, never persisted as an empty assistant turn.
var errEmptyAnswer = errors.New("the model returned an empty reply")

// chatMaxTokensFor is the reply cap of one completion on providerID.
// Anthropic and Gemini thinking models count thinking tokens against the
// completion cap, so both receive the larger ceiling.
func chatMaxTokensFor(providerID string) int {
	if providerID == anthropic.ProviderID || providerID == gemini.ProviderID {
		return chatMaxTokensAnthropic
	}
	return chatMaxTokens
}

// ResolveChatLLM names the LLM an exchange for this Butler's Campaign would
// run: it loads the Butler-bound row (if any) and the Tenant's Provider
// Configs and hands both to [llmbuild.DeploymentDefault.SelectChat], which
// owns the ladder. It resolves no key and builds nothing. Exported so the
// composition root can pin that the engine and the Configuration read agree.
func (e *Engine) ResolveChatLLM(ctx context.Context, tenantID uuid.UUID, butler storage.Agent) (llmbuild.ChatLLM, error) {
	return e.resolveLLM(ctx, tenantID, butler, false)
}

// resolveLLM loads the rows both ladders read — the Butler-bound row (if any)
// and the Tenant's Provider Configs — and runs the ladder of the surface:
// [llmbuild.DeploymentDefault.SelectPlanningVoice] for a Planning Call, else
// [llmbuild.DeploymentDefault.SelectChat].
func (e *Engine) resolveLLM(ctx context.Context, tenantID uuid.UUID, butler storage.Agent, voice bool) (llmbuild.ChatLLM, error) {
	var bound *storage.ProviderConfig
	if butler.ChatLLMProviderConfigID.Valid {
		pc, err := e.store.GetProviderConfig(ctx, butler.ChatLLMProviderConfigID.UUID)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			// Config row gone (SET NULL race): fall through the ladder.
		case err != nil:
			return llmbuild.ChatLLM{}, fmt.Errorf("planchat: load butler chat provider config: %w", err)
		default:
			bound = &pc
		}
	}
	configs, err := e.store.ListProviderConfigs(ctx, tenantID)
	if err != nil {
		return llmbuild.ChatLLM{}, fmt.Errorf("planchat: load tenant provider configs: %w", err)
	}
	if voice {
		return e.llmDefault.SelectPlanningVoice(bound, configs), nil
	}
	return e.llmDefault.SelectChat(bound, configs), nil
}

// exchangeGrantSet builds the exchange's tool GrantSet, optionally registering
// and granting the GM-only campaign management tools, web_search, and
// propose_theme (ADR-0062/0071/0076). Voice calls pass includeThemeTool=false;
// Campaign Guest and non-GM Open Planning Call exchanges pass
// includeManagement=false so direct management tools are never exposed there.
func (e *Engine) exchangeGrantSet(
	ctx context.Context,
	tenantID uuid.UUID,
	campaign storage.Campaign,
	butlerID uuid.UUID,
	grantRows []storage.ToolGrant,
	ev Events,
	includeThemeTool bool,
	includeManagement bool,
	isGM bool,
	includeWebSearch bool,
) (*tool.GrantSet, error) {
	registry, err := e.chatTools(ctx, campaign.ID)
	if err != nil {
		return nil, err
	}
	grants := storage.GrantsFromRows(grantRows)
	addTool := func(t tool.Tool) error {
		if err := registry.Register(t); err != nil {
			return fmt.Errorf("planchat: register %s: %w", t.Name(), err)
		}
		grants = append(grants, tool.Grant{ToolName: t.Name()})
		return nil
	}

	gxtSvc, gxtHasStore, gxtHasSession := e.resolvedGlyphoxaService()
	caller := buildGlyphoxaCaller(tenantID, campaign.ID, butlerID, isGM)
	if err := addTool(newGlyphoxaTool(gxtSvc, caller, glyphoxatools.ToolHelp)); err != nil {
		return nil, err
	}
	if gxtHasStore {
		if !HighlightsWithheld(ctx) {
			if err := addTool(newGlyphoxaTool(gxtSvc, caller, glyphoxatools.ToolListHighlights)); err != nil {
				return nil, err
			}
		}
		if isGM {
			if err := addTool(newGlyphoxaTool(gxtSvc, caller, glyphoxatools.ToolGetSessionState)); err != nil {
				return nil, err
			}
		}
		if includeManagement && isGM {
			for _, name := range []string{glyphoxatools.ToolListProposals, glyphoxatools.ToolSetPartyMarker} {
				if err := addTool(newGlyphoxaTool(gxtSvc, caller, name)); err != nil {
					return nil, err
				}
			}
			if gxtHasSession {
				for _, name := range []string{
					glyphoxatools.ToolSwitchScene,
					glyphoxatools.ToolSetAgentMute,
					glyphoxatools.ToolSetStandIn,
					glyphoxatools.ToolSetRecording,
				} {
					if err := addTool(newGlyphoxaTool(gxtSvc, caller, name)); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	if includeManagement {
		mgmtTools := []tool.Tool{
			listAgentsTool{store: e.mgmt, campaignID: campaign.ID},
			listVoicesTool{lister: e.voices, tenantID: tenantID},
			createNPCTool{store: e.mgmt, campaignID: campaign.ID, language: campaign.Language},
			updateAgentTool{store: e.mgmt, campaignID: campaign.ID, language: campaign.Language},
			deleteAgentTool{store: e.mgmt, campaignID: campaign.ID},
			setToolGrantTool{store: e.mgmt, campaignID: campaign.ID},
			deleteSceneTool{store: e.mgmt, campaignID: campaign.ID},
			getCampaignTool{store: e.mgmt, tenantID: tenantID, campaignID: campaign.ID},
			updateCampaignTool{store: e.mgmt, tenantID: tenantID, campaignID: campaign.ID},
			createNodeTool{store: e.mgmt, campaignID: campaign.ID},
			updateNodeTool{store: e.mgmt, campaignID: campaign.ID},
			deleteNodeTool{store: e.mgmt, blobs: e.blobs, campaignID: campaign.ID},
			manageEdgeTool{store: e.mgmt, campaignID: campaign.ID},
			listCharactersTool{store: e.mgmt, campaignID: campaign.ID},
			createCharacterTool{store: e.mgmt, speakers: e.speakers, campaignID: campaign.ID, language: campaign.Language},
			updateCharacterTool{store: e.mgmt, speakers: e.speakers, campaignID: campaign.ID, language: campaign.Language},
			deleteCharacterTool{store: e.mgmt, speakers: e.speakers, campaignID: campaign.ID},
		}
		for _, mt := range mgmtTools {
			if err := addTool(mt); err != nil {
				return nil, err
			}
		}
	}
	if includeWebSearch {
		ws := tool.NewWebSearchWith(e.webSearch, tool.WebSearchConfig{
			Description:       planWebSearchDescription,
			MaxPerRun:         planWebSearchMaxPerTurn,
			AnswerBudgetRunes: planWebSearchAnswerBudget,
			ResultBudgetRunes: planWebSearchResultBudget,
		})
		if err := addTool(ws); err != nil {
			return nil, err
		}
	}
	if includeThemeTool {
		if err := addTool(&proposeThemeTool{
			gen:      e.themeGen,
			tenantID: tenantID,
			campaign: campaign,
			sink:     ev,
		}); err != nil {
			return nil, err
		}
	}
	return tool.NewGrantSet(registry, grants...), nil
}

// autoTitle derives an unnamed thread's title from its first user message.
func autoTitle(text string) string {
	line := text
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) > autoTitleRunes {
		line = string([]rune(line)[:autoTitleRunes]) + "…"
	}
	return line
}

// Compile-time pins: *storage.Store satisfies every narrow store seam this
// package declares, so a drift in a store method fails THIS package's build
// instead of surfacing only at the composition root (CONTRIBUTING: interface
// assertions).
var (
	_ Store = (*storage.Store)(nil)
)
