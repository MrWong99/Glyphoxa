// Package appassist implements the stateless Global Web App Assistant &
// Interactive Guide (ADR-0080). It works across the entire authenticated web
// app — for GMs (with or without an active campaign) and for Campaign Guests
// (strictly scoped to their Guest Rights) — and never reads or writes
// PlanningThread database tables.
package appassist

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/discordshare"
	"github.com/MrWong99/Glyphoxa/internal/glyphoxatools"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/llmcall"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/agenttool"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/anthropic"
	"github.com/MrWong99/Glyphoxa/pkg/voice/llm/gemini"
)

const (
	// MaxMessageRunes bounds one user assistant message.
	MaxMessageRunes = 4000
	// MaxHistoryMessages bounds how many prior turns are included in context.
	MaxHistoryMessages = 20
	// MaxHistoryRunes bounds the total rune budget across kept history messages.
	MaxHistoryRunes = 16000
	// MaxHistoryItemRunes bounds any individual history message.
	MaxHistoryItemRunes = 4000

	chatMaxTokens          = 4096
	chatMaxTokensAnthropic = 16000
	defaultMaxRounds       = 8
	defaultExchangeTimeout = 90 * time.Second
)

// ErrAllowanceExhausted aliases billing.ErrAllowanceExhausted so the RPC layer
// maps every off-session paid refusal uniformly (ADR-0055/0062/0080).
var ErrAllowanceExhausted = billing.ErrAllowanceExhausted

// ErrUnpricedOnPlatformKey is returned when the Tenant's chat model choice has
// no price on record and would run on the Platform Key.
var ErrUnpricedOnPlatformKey = errors.New("appassist: the chat model has no price on record and cannot run on the platform key")

// ErrStopped is returned when the client cancelled or disconnected mid-exchange.
var ErrStopped = errors.New("appassist: the exchange was stopped by the client")

// ErrEmptyAnswer marks a model that returned no text (and emitted no UI directives
// or action cards).
var ErrEmptyAnswer = errors.New("appassist: the model returned an empty reply")

// Store is the narrow storage surface the app assistant needs. It deliberately
// excludes all PlanningThread / PlanningMessage methods. *storage.Store satisfies it.
type Store interface {
	ListProviderConfigs(ctx context.Context, tenantID uuid.UUID) ([]storage.ProviderConfig, error)
	ListCampaignsInTenant(ctx context.Context, tenantID uuid.UUID) ([]storage.Campaign, error)
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	GetActiveCampaignInTenant(ctx context.Context, tenantID uuid.UUID) (storage.Campaign, error)
	GetDeploymentConfig(ctx context.Context, tenantID uuid.UUID) (storage.DeploymentConfig, error)
}

var _ Store = (*storage.Store)(nil)

// Searcher is the campaign retrieval surface for find_node and search_transcripts.
// *search.Engine satisfies it.
type Searcher interface {
	SearchNodes(ctx context.Context, campaignID uuid.UUID, access search.Access, query string, limit int) ([]storage.KGNode, error)
	SearchTranscripts(ctx context.Context, campaignID uuid.UUID, access search.Access, query string, limit int) (search.TranscriptResults, error)
}

// VoiceChannelLister lists the linked guild's Discord voice channels for the
// request Tenant. *rpc.DeploymentSharer satisfies it.
type VoiceChannelLister interface {
	ListVoiceChannels(ctx context.Context) ([]discordshare.Channel, error)
}

// LiveSessionReader checks whether the Tenant currently has a running Voice Session.
type LiveSessionReader interface {
	Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error)
}

// ProviderFactory builds the LLM provider for a resolved (providerID, apiKey).
type ProviderFactory func(providerID, apiKey string) (llm.Provider, error)

// HistoryMessage is one prior turn from the ephemeral client-local conversation.
type HistoryMessage struct {
	Role    string
	Content string
}

// PageContext carries advisory UI location & language context from the web SPA.
type PageContext struct {
	Screen          string
	View            string
	CampaignID      string
	DisplayLanguage string
	CurrentPath     string
}

// Caller carries the authenticated, server-verified principal and workspace scope.
type Caller struct {
	TenantID        uuid.UUID
	UserID          uuid.UUID
	IsGuest         bool
	IsPlatformAdmin bool
	GuestCampaignID uuid.UUID
	GuestRights     auth.RightSet
	HasCharacter    bool
	Campaign        *storage.Campaign
}

// Request is one App Assistant exchange input.
type Request struct {
	Caller      Caller
	Message     string
	History     []HistoryMessage
	PageContext PageContext
}

// UIDirective instructs the web SPA to navigate, spotlight a guide target, or
// open a UI surface.
type UIDirective struct {
	Kind        string
	Screen      string
	View        string
	CampaignID  string
	TargetID    string
	Title       string
	Description string
	UIAction    string
}

// ActionCard is a 1-click user-confirmed action proposal rendered in the UI.
type ActionCard struct {
	ID           string
	Kind         string
	Title        string
	Description  string
	ConfirmLabel string
	Params       map[string]string
	Destructive  bool
}

// Events receives streaming outputs for one exchange.
type Events interface {
	Text(delta string) error
	Tool(name string, isErr bool)
	UIDirective(d UIDirective) error
	ActionCard(c ActionCard) error
}

// Result is the final assembled response of one exchange.
type Result struct {
	FullText string
}

// Engine executes Global Web App Assistant exchanges. Safe for concurrent use.
type Engine struct {
	store    Store
	cipher   *crypto.Cipher
	metering *billing.OffSession
	metrics  observe.StageRecorder
	log      *slog.Logger

	keyEnt            llmbuild.PlatformKeyEntitlement
	llmDefault        llmbuild.DeploymentDefault
	newProvider       ProviderFactory
	search            Searcher
	glyphoxaTools     *glyphoxatools.Service
	hasGlyphoxaStore  bool
	hasSessionControl bool
	voiceChannels     VoiceChannelLister
	liveSessions      LiveSessionReader
	envBotToken       string
	maxRounds         int
	timeout           time.Duration
}

// Option configures NewEngine.
type Option func(*Engine)

// WithLLMDefault sets the deployment-default LLM.
func WithLLMDefault(d llmbuild.DeploymentDefault) Option {
	return func(e *Engine) { e.llmDefault = d }
}

// WithKeyEntitlement sets the platform-key entitlement gate.
func WithKeyEntitlement(ent llmbuild.PlatformKeyEntitlement) Option {
	return func(e *Engine) { e.keyEnt = ent }
}

// WithProviderFactory overrides LLM provider construction (tests).
func WithProviderFactory(f ProviderFactory) Option {
	return func(e *Engine) { e.newProvider = f }
}

// WithSearcher wires the campaign search engine for find_node & search_transcripts.
func WithSearcher(s Searcher) Option {
	return func(e *Engine) { e.search = s }
}

// WithGlyphoxaTools wires the shared *glyphoxatools.Service for help, campaign
// read/write tools, and live session controls.
func WithGlyphoxaTools(svc *glyphoxatools.Service, hasSessionControl bool) Option {
	return func(e *Engine) {
		e.glyphoxaTools = svc
		e.hasGlyphoxaStore = svc != nil
		e.hasSessionControl = hasSessionControl
	}
}

// WithVoiceChannels wires Discord voice-channel listing for list_voice_channels.
func WithVoiceChannels(l VoiceChannelLister) Option {
	return func(e *Engine) { e.voiceChannels = l }
}

// WithLiveSessions wires live Voice Session inspection for get_setup_status.
func WithLiveSessions(r LiveSessionReader) Option {
	return func(e *Engine) { e.liveSessions = r }
}

// WithEnvBotToken lets get_setup_status detect when a central Bot token is configured.
func WithEnvBotToken(tok string) Option {
	return func(e *Engine) { e.envBotToken = tok }
}

// WithMaxRounds overrides the maximum tool rounds per exchange (tests).
func WithMaxRounds(n int) Option {
	return func(e *Engine) { e.maxRounds = n }
}

// WithTimeout overrides the per-exchange timeout (tests).
func WithTimeout(d time.Duration) Option {
	return func(e *Engine) { e.timeout = d }
}

// NewEngine constructs an App Assistant Engine. store and metering are required.
func NewEngine(
	store Store,
	cipher *crypto.Cipher,
	metering *billing.OffSession,
	metrics observe.StageRecorder,
	log *slog.Logger,
	opts ...Option,
) *Engine {
	if store == nil || metering == nil {
		panic("appassist: NewEngine: nil store or metering")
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
		metering:    metering,
		metrics:     metrics,
		log:         log,
		newProvider: llmbuild.NewChat,
		maxRounds:   defaultMaxRounds,
		timeout:     defaultExchangeTimeout,
	}
	for _, o := range opts {
		o(e)
	}
	if e.glyphoxaTools == nil {
		// Always at least provide glyphoxa_help even when no full service is wired.
		e.glyphoxaTools = glyphoxatools.New(glyphoxatools.Deps{})
	}
	return e
}

// Exchange runs one stateless App Assistant exchange, streaming prose deltas,
// tool activity, UI directives, and action cards through ev.
func (e *Engine) Exchange(ctx context.Context, req Request, ev Events) (Result, error) {
	if req.Caller.TenantID == uuid.Nil {
		return Result{}, errors.New("appassist: missing tenant id")
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		return Result{}, errors.New("appassist: empty message")
	}
	if utf8.RuneCountInString(msg) > MaxMessageRunes {
		return Result{}, errors.New("appassist: message is too long")
	}
	if ev == nil {
		return Result{}, errors.New("appassist: nil event sink")
	}

	// Open metered off-session call (ADR-0055 monthly allowance + concurrency cap).
	call, err := e.metering.Begin(ctx, req.Caller.TenantID, e.metrics)
	if err != nil {
		if errors.Is(err, ErrAllowanceExhausted) || errors.Is(err, billing.ErrPaidCallsBusy) {
			return Result{}, err
		}
		return Result{}, fmt.Errorf("appassist: allowance check: %w", err)
	}
	defer call.Close(ctx)
	rec := call.Recorder()

	// Resolve Tenant chat LLM via the exact same ladder as planchat.
	configs, err := e.store.ListProviderConfigs(ctx, req.Caller.TenantID)
	if err != nil {
		return Result{}, fmt.Errorf("appassist: load provider configs: %w", err)
	}
	sel := e.llmDefault.SelectChat(nil, configs)
	key, err := llmbuild.ResolveKeyGated(ctx, e.keyEnt, req.Caller.TenantID, e.cipher, sel.KeyConfig, sel.KeyComponent)
	if err != nil {
		return Result{}, err
	}
	if sel.Source == llmbuild.ChatSourceChoice &&
		sel.KeySource == llmbuild.ChatKeyPlatform &&
		!spend.LLMPriced(observe.Provider(sel.Provider), sel.Model) {
		return Result{}, fmt.Errorf("appassist: model %q on %s: %w", sel.Model, sel.Provider, ErrUnpricedOnPlatformKey)
	}
	provider, err := e.newProvider(sel.Provider, key)
	if err != nil {
		return Result{}, fmt.Errorf("appassist: build provider: %w", err)
	}

	// Wrap event sink to track UI emissions and client disconnects cleanly.
	var emittedUI bool
	trackedSink := &trackingEvents{
		inner:     ev,
		onEmitted: func() { emittedUI = true },
	}

	grants, err := e.buildGrantSet(req.Caller, trackedSink)
	if err != nil {
		return Result{}, err
	}

	adapter := agenttool.NewToolProvider(provider, sel.Model, chatMaxTokensFor(sel.Provider),
		agenttool.WithMetrics(rec, llmcall.ProviderLabel(sel.Provider)))
	loop := tool.NewLoop(adapter, grants)
	if e.maxRounds > 0 {
		loop.MaxRounds = e.maxRounds
	} else {
		loop.MaxRounds = defaultMaxRounds
	}
	loop.AllowWritesAfterUntrusted = false
	// Allow GM non-destructive direct writes (create_npc, prepare_scene, etc.);
	// strictly false for Campaign Guests.
	loop.AllowButlerDirectWrite = !req.Caller.IsGuest
	loop.OnToolResult = func(_ context.Context, name, content string, isErr bool) {
		if isErr {
			e.log.Warn("appassist: tool error",
				"tenant_id", req.Caller.TenantID,
				"is_guest", req.Caller.IsGuest,
				"tool", name,
				"err", textnorm.TruncateRunesEllipsis(content, 240),
			)
		}
		ev.Tool(name, isErr)
	}

	timeout := e.timeout
	if timeout <= 0 {
		timeout = defaultExchangeTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var sinkErr error
	onText := func(delta string) error {
		if err := ev.Text(delta); err != nil {
			sinkErr = err
			return err
		}
		return nil
	}

	sysPrompt := buildSystemPrompt(req.Caller, req.PageContext)
	history := SanitizeHistory(req.History)
	answer, runErr := loop.RunStream(runCtx, buildMessages(sysPrompt, history, msg), onText)

	flushErr := call.Close(ctx)
	var campaignID uuid.UUID
	if req.Caller.Campaign != nil {
		campaignID = req.Caller.Campaign.ID
	} else if req.Caller.IsGuest {
		campaignID = req.Caller.GuestCampaignID
	}
	e.log.Info("appassist: llm usage",
		"tenant_id", req.Caller.TenantID,
		"campaign_id", campaignID,
		"is_guest", req.Caller.IsGuest,
		"provider", sel.Provider,
		"model", sel.Model,
		"llm_source", string(sel.Source),
		"key_source", string(sel.KeySource),
		"estimated_usd", call.EstimatedUSD(),
		"flushed", flushErr == nil,
		"ok", runErr == nil,
	)

	if runErr != nil {
		if sinkErr != nil || ctx.Err() != nil {
			return Result{}, fmt.Errorf("%w: %w", ErrStopped, runErr)
		}
		return Result{}, fmt.Errorf("appassist: exchange: %w", runErr)
	}
	answer = strings.TrimSpace(answer)
	if answer == "" && !emittedUI {
		return Result{}, ErrEmptyAnswer
	}
	return Result{FullText: answer}, nil
}

// buildGrantSet constructs the strictly role- and scope-filtered tool set for caller.
func (e *Engine) buildGrantSet(caller Caller, sink Events) (*tool.GrantSet, error) {
	reg := tool.NewRegistry()
	var grants []tool.Grant
	add := func(t tool.Tool) error {
		if err := reg.Register(t); err != nil {
			return fmt.Errorf("appassist: register %s: %w", t.Name(), err)
		}
		grants = append(grants, tool.Grant{ToolName: t.Name()})
		return nil
	}

	// 1. UI guide & action proposal tools (always available; each validates role & rights server-side).
	for _, ut := range []tool.Tool{
		navigateUITool{store: e.store, caller: caller, sink: sink},
		highlightUITool{store: e.store, caller: caller, sink: sink},
		openUITool{caller: caller, sink: sink},
		proposeActionTool{store: e.store, caller: caller, sink: sink},
	} {
		if err := add(ut); err != nil {
			return nil, err
		}
	}

	// 2. glyphoxa_help (always available for GM and Guest).
	gxtCaller := glyphoxatools.Caller{
		TenantID: caller.TenantID,
		IsGM:     !caller.IsGuest,
		Surface:  glyphoxatools.SurfaceChat,
	}
	if caller.Campaign != nil {
		gxtCaller.CampaignID = caller.Campaign.ID
	} else if caller.IsGuest {
		gxtCaller.CampaignID = caller.GuestCampaignID
	}
	if err := add(newGlyphoxaToolAdapter(e.glyphoxaTools, gxtCaller, glyphoxatools.ToolHelp)); err != nil {
		return nil, err
	}

	// 3. Campaign Guest branch — strictly filtered by Guest Rights. NEVER exposes
	//    GM tools, tenant-wide setup/campaigns/channels, or any writes.
	if caller.IsGuest {
		cid := caller.GuestCampaignID
		if cid == uuid.Nil && caller.Campaign != nil {
			cid = caller.Campaign.ID
		}
		if cid != uuid.Nil {
			if e.search != nil && caller.GuestRights.Has(auth.RightWikiRead) {
				if err := add(findNodeTool{
					eng:         e.search,
					campaignID:  cid,
					allowSecret: caller.GuestRights.Has(auth.RightWikiSecrets),
				}); err != nil {
					return nil, err
				}
			}
			if e.search != nil && caller.GuestRights.Has(auth.RightTranscriptsRead) {
				if err := add(searchTranscriptsTool{
					eng:        e.search,
					campaignID: cid,
					access:     search.AccessCampaignTranscripts,
				}); err != nil {
					return nil, err
				}
			}
			if e.hasGlyphoxaStore && caller.GuestRights.Has(auth.RightHighlightsRead) {
				// gxtCaller.IsGM is strictly false here -> promoted-only highlights.
				if err := add(newGlyphoxaToolAdapter(e.glyphoxaTools, gxtCaller, glyphoxatools.ToolListHighlights)); err != nil {
					return nil, err
				}
			}
		}
		return tool.NewGrantSet(reg, grants...), nil
	}

	// 4. GM tenant-wide tools (work WITH OR WITHOUT an active campaign).
	var activeID uuid.UUID
	if caller.Campaign != nil {
		activeID = caller.Campaign.ID
	}
	for _, tt := range []tool.Tool{
		listCampaignsTool{store: e.store, tenantID: caller.TenantID, activeCampaignID: activeID},
		getSetupStatusTool{
			store:       e.store,
			cipher:      e.cipher,
			keyEnt:      e.keyEnt,
			llmDefault:  e.llmDefault,
			live:        e.liveSessions,
			envBotToken: e.envBotToken,
			caller:      caller,
		},
		listVoiceChannelsTool{store: e.store, lister: e.voiceChannels, tenantID: caller.TenantID},
	} {
		if err := add(tt); err != nil {
			return nil, err
		}
	}

	// 5. GM campaign-scoped tools (only when a tenant-owned campaign is active).
	//    NEVER expose delete_* tools!
	if caller.Campaign != nil {
		if e.search != nil {
			if err := add(findNodeTool{
				eng:         e.search,
				campaignID:  caller.Campaign.ID,
				allowSecret: true,
			}); err != nil {
				return nil, err
			}
			if err := add(searchTranscriptsTool{
				eng:        e.search,
				campaignID: caller.Campaign.ID,
				access:     search.AccessOperator,
			}); err != nil {
				return nil, err
			}
		}

		if e.hasGlyphoxaStore {
			gmCampaignTools := []string{
				// Reads
				glyphoxatools.ToolGetCampaign,
				glyphoxatools.ToolListAgents,
				glyphoxatools.ToolListCharacters,
				glyphoxatools.ToolListScenes,
				glyphoxatools.ToolGetSessionState,
				glyphoxatools.ToolListProposals,
				glyphoxatools.ToolListHighlights,
				glyphoxatools.ToolListVoices,
				// Non-destructive writes (NEVER delete_*)
				glyphoxatools.ToolCreateNPC,
				glyphoxatools.ToolUpdateAgent,
				glyphoxatools.ToolCreateCharacter,
				glyphoxatools.ToolPrepareScene,
				glyphoxatools.ToolCreateNode,
				glyphoxatools.ToolUpdateNode,
				glyphoxatools.ToolManageEdge,
				glyphoxatools.ToolUpdateCampaign,
				glyphoxatools.ToolSetPartyMarker,
			}
			if e.hasSessionControl {
				gmCampaignTools = append(gmCampaignTools,
					glyphoxatools.ToolSwitchScene,
					glyphoxatools.ToolSetAgentMute,
					glyphoxatools.ToolSetStandIn,
					glyphoxatools.ToolSetRecording,
				)
			}
			for _, name := range gmCampaignTools {
				if err := add(newGlyphoxaToolAdapter(e.glyphoxaTools, gxtCaller, name)); err != nil {
					return nil, err
				}
			}
		}
	}

	return tool.NewGrantSet(reg, grants...), nil
}

type trackingEvents struct {
	inner     Events
	onEmitted func()
}

func (t *trackingEvents) Text(delta string) error { return t.inner.Text(delta) }
func (t *trackingEvents) Tool(name string, isErr bool) {
	t.inner.Tool(name, isErr)
}
func (t *trackingEvents) UIDirective(d UIDirective) error {
	if err := t.inner.UIDirective(d); err != nil {
		return err
	}
	t.onEmitted()
	return nil
}
func (t *trackingEvents) ActionCard(c ActionCard) error {
	if err := t.inner.ActionCard(c); err != nil {
		return err
	}
	t.onEmitted()
	return nil
}

func chatMaxTokensFor(providerID string) int {
	if providerID == anthropic.ProviderID || providerID == gemini.ProviderID {
		return chatMaxTokensAnthropic
	}
	return chatMaxTokens
}
