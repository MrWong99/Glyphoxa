// Package websearch is the Butler's Web Search (ADR-0071): the [Service] behind
// the `web_search` Tool, and the [Provider] seam a Search Backend implements.
//
// The Tool itself (pkg/tool) knows nothing about backends, keys or money. This
// package owns all of it for one search: which Voice Session is asking, whose
// key pays, the session's spend gate, the per-session search budget, the
// timeout, the metering and the sentence the Butler says when there is no
// answer. v1 has one backend, [AnthropicProvider].
//
// Web Search is not a Component (ADR-0004): it has no Provider Config row of its
// own and rides the Anthropic key of the `llm` slot.
package websearch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/recap"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// Backend is the deployment's Search Backend selection, read from
// GLYPHOXA_WEB_SEARCH_BACKEND (Helm `webSearch.backend`).
type Backend string

const (
	// BackendAuto is the default: web search is on for every Tenant where a
	// supported search key resolves (Gemini first, then Anthropic).
	BackendAuto Backend = "auto"
	// BackendGemini selects Gemini's Google Search grounding backend explicitly.
	BackendGemini Backend = "gemini"
	// BackendAnthropic selects Anthropic's server-side web search backend explicitly.
	BackendAnthropic Backend = "anthropic"
	// BackendOff disables web search for the whole deployment: the Tool is
	// never offered, whatever the Butler's grant says.
	BackendOff Backend = "off"
)

// ParseBackend reads a GLYPHOXA_WEB_SEARCH_BACKEND value. Blank is auto. An
// unknown value is OFF plus an error for the caller to log: a typo must not
// switch a paid feature on, and must not stop the process either.
func ParseBackend(v string) (Backend, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", string(BackendAuto):
		return BackendAuto, nil
	case string(BackendGemini):
		return BackendGemini, nil
	case string(BackendAnthropic):
		return BackendAnthropic, nil
	case string(BackendOff):
		return BackendOff, nil
	default:
		return BackendOff, fmt.Errorf("websearch: unknown backend %q (want auto, gemini, anthropic or off); web search stays off", v)
	}
}

var (
	// ErrNotConfigured reports that no key resolves for the Tenant's search:
	// no Anthropic key of its own and no platform key to fall back to. It is
	// the ONE sentinel for that condition; a [KeyResolver] and a [Provider]
	// both return it rather than minting their own.
	ErrNotConfigured = errors.New("websearch: no search backend is configured")
	// ErrNoActiveSession reports a search asked for outside a live Voice
	// Session: there is no Tenant to resolve a key for and no session to
	// meter against.
	ErrNoActiveSession = errors.New("websearch: web search needs a live voice session")
	// ErrNotEnabled reports that the backend account has web search switched
	// off (Anthropic: Console → Settings → Capabilities), so every call fails
	// until an administrator of that account turns it on.
	ErrNotEnabled = errors.New("websearch: web search is not enabled for this provider account")
	// ErrUnauthorized reports that the backend rejected the key.
	ErrUnauthorized = errors.New("websearch: the search backend rejected the key")
	// ErrBilledResponseUnreadable reports that the backend accepted the request
	// and answered it, so the search is billed, but the response could not be
	// read: it did not decode or was too large. There is no answer to relay and
	// no usage to meter by; the [Service] charges one search fee, as it does for
	// a search cut off by the timeout.
	ErrBilledResponseUnreadable = errors.New("websearch: the search backend's response was billed but could not be read")
)

// The sentences the Butler is given when a search produced nothing to relay.
// They are results, not errors: the Butler has something to say and the tool
// loop's no-progress counter does not tick. None of them invites a retry in the
// same turn; the Tool refuses a second search per turn anyway.
const (
	NoticeTimeout    = "The web search took too long."
	NoticeSpendCap   = "This session has reached its spend cap, so I can't search the web right now."
	NoticeLimit      = "I've reached the web search limit for this session."
	NoticeNotSetUp   = "Web search isn't set up for this table."
	NoticeNotEnabled = "Web search isn't switched on for this table's Anthropic account."
	NoticeBusy       = "The web search is busy right now. Try again in a moment."
	NoticeNoAnswer   = tool.WebSearchNoAnswerNotice
)

// searchTimeout bounds one search. The Butler's turn is silent until its last
// tool round ends, so this is dead air at the table.
//
// Set from the pre-flight of 2026-12-10 (ADR-0071): eleven live runs of the
// shipped request shape took 2.2 to 3.5 s, p95 about 2.9 s. The rule is p95 plus
// two seconds; six rather than five because the sample is small and a false
// timeout costs both the fee and the answer. A var so tests can shrink it.
var searchTimeout = 6 * time.Second

// Request is one search.
type Request struct {
	// Query is the normalised search phrase; nothing else leaves the platform.
	Query string
}

// Result is one page a search returned.
type Result struct {
	Title   string
	URL     string
	Snippet string
}

// Usage is what one search cost, as the backend reported it.
type Usage struct {
	// Searches is the number of billed searches.
	Searches int
	// LLMModel is the model the backend ran to answer, the price key for the
	// two token counts. "" for a backend that runs no model. A backend sets it
	// from its own REQUEST constant, never from a response field: a dated
	// snapshot id in a response has no price row and would be charged at the
	// conservative default, fifty times the real rate.
	LLMModel     string
	InputTokens  int
	OutputTokens int
}

// Status classifies a search that came back without a transport error.
type Status int

const (
	// StatusAnswer: Answer and/or Results hold something to relay.
	StatusAnswer Status = iota
	// StatusNoAnswer: the backend ran but produced nothing usable.
	StatusNoAnswer
	// StatusBusy: the backend reported it is rate limited.
	StatusBusy
)

// Response is a Search Backend's reply.
type Response struct {
	Status Status
	// Answer is a short plain-prose digest; "" for a snippet backend.
	Answer string
	// Results are the pages behind the answer, most relevant first.
	Results []Result
	// Unverified reports that the backend ran NO search and Answer is its
	// model's own recollection.
	Unverified bool
	// Usage is metered whatever the Status: a 200 response is billed.
	Usage Usage
	// Detail is a short machine reason for the log ("pause_turn",
	// "max_uses_exceeded"). Never shown to the model.
	Detail string
}

// Provider is one Search Backend. A second backend (Brave, Tavily) is added by
// implementing it; it then also needs its own per-search fee row in the spend
// price map, keyed by its Name.
//
// Search returns a [Response] for anything the backend answered, including "no
// answer" and "busy", and an error only when no usable response exists. The
// sentinels [ErrNotConfigured], [ErrNotEnabled] and [ErrUnauthorized] choose the
// Butler's sentence; any other error reads as "busy". A backend that answered
// and billed but whose response could not be read returns
// [ErrBilledResponseUnreadable], so the search is still charged. An empty apiKey must be
// refused with [ErrNotConfigured] before anything is constructed: an adapter
// that falls back to an env key on "" would spend the deployment's key behind
// the entitlement gate's back.
type Provider interface {
	Name() observe.Provider
	Search(ctx context.Context, apiKey string, req Request) (Response, error)
}

// KeyResolver returns the key a Tenant's search runs on. It returns
// [ErrNotConfigured] when there is none and
// [llmbuild.ErrNoPlatformKeyEntitlement] when the only key is the platform's and
// the Tenant may not use it.
type KeyResolver func(ctx context.Context, tenantID uuid.UUID) (string, error)

// BackendEntry pairs one Search Backend with its per-Tenant [KeyResolver].
// Used by [NewMulti] to build a prioritized fallback chain (e.g. Gemini first,
// then Anthropic under [BackendAuto]).
type BackendEntry struct {
	Provider Provider
	Keys     KeyResolver
}

// Service runs the Butler's web searches. It implements [tool.WebSearcher]. One
// value serves every Voice Session of the process; everything per-session comes
// from the ctx (the session [session.Identity] and its [recap.Metering]).
type Service struct {
	backends []BackendEntry
	log      *slog.Logger
	budgets  *budgets

	// notEnabledWarned holds the Tenants already warned that their backend
	// account has web search switched off: one WARN each, not one per search.
	notEnabledWarned sync.Map
}

// New builds the Service over one backend and the key resolver. A nil log
// discards. There is no process-wide recorder: a search meters on the asking
// session's recorder or does not run.
func New(p Provider, keys KeyResolver, log *slog.Logger) *Service {
	if p == nil {
		panic("websearch: New: nil provider")
	}
	if keys == nil {
		panic("websearch: New: nil key resolver")
	}
	return NewMulti(log, BackendEntry{Provider: p, Keys: keys})
}

// NewMulti builds a Service over one or more prioritized backends. For each
// Tenant, the first backend whose [KeyResolver] yields a key serves that
// Tenant's search. A non-sentinel resolver error (store/decrypt fault or
// cancelled ctx) fails closed immediately without skipping to later backends.
func NewMulti(log *slog.Logger, backends ...BackendEntry) *Service {
	if len(backends) == 0 {
		panic("websearch: NewMulti: at least one backend is required")
	}
	copied := make([]BackendEntry, len(backends))
	for i, b := range backends {
		if b.Provider == nil {
			panic("websearch: NewMulti: nil provider")
		}
		if b.Keys == nil {
			panic("websearch: NewMulti: nil key resolver")
		}
		copied[i] = b
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{backends: copied, log: log, budgets: newBudgets(time.Now)}
}

// resolveBackend walks the configured backends in priority order and returns
// the first one for which a key resolves for tenantID.
func (s *Service) resolveBackend(ctx context.Context, tenantID uuid.UUID) (Provider, string, error) {
	var missErr error
	for _, b := range s.backends {
		key, err := b.Keys(ctx, tenantID)
		if err == nil {
			return b.Provider, key, nil
		}
		if errors.Is(err, ErrNotConfigured) || errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
			if missErr == nil {
				missErr = err
			}
			continue
		}
		return nil, "", err
	}
	if missErr == nil {
		missErr = ErrNotConfigured
	}
	return nil, "", missErr
}

// Available reports whether a search could run for tenantID: a key resolves for
// at least one configured backend. The session hydration asks once per session
// start and offers the Tool to the Butler only on true, so a Tenant with no
// backend never sees it declared.
func (s *Service) Available(ctx context.Context, tenantID uuid.UUID) bool {
	_, _, err := s.resolveBackend(ctx, tenantID)
	if err == nil {
		return true
	}
	if !errors.Is(err, ErrNotConfigured) && !errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement) {
		s.log.Warn("websearch: key resolution failed; web search is not offered for this session",
			"tenant_id", tenantID, "err", err)
	}
	return false
}

// Scope identifies an off-session caller (such as a Butler planning chat or
// Planning Call exchange) for key resolution and per-scope search budgeting
// when no live Voice Session identity sits on the context.
type Scope struct {
	TenantID  uuid.UUID
	BudgetKey uuid.UUID
}

type scopeKey struct{}

// WithScope attaches an off-session web-search [Scope] to ctx.
func WithScope(ctx context.Context, s Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, s)
}

// ScopeFrom extracts the off-session [Scope] from ctx, reporting ok=false when
// absent or incomplete.
func ScopeFrom(ctx context.Context) (Scope, bool) {
	s, ok := ctx.Value(scopeKey{}).(Scope)
	if !ok || s.TenantID == uuid.Nil || s.BudgetKey == uuid.Nil {
		return Scope{}, false
	}
	return s, true
}

func notice(text string) (tool.WebSearchResult, error) {
	return tool.WebSearchResult{Notice: text}, nil
}

// SearchWeb implements [tool.WebSearcher]: one search for the Voice Session or
// off-session Planning Scope ctx belongs to.
//
// Before anything is sent it refuses, with a notice and no charge, when the ctx
// carries neither a session nor an off-session [Scope], or no metering (an
// unledgered paid call must not happen), when the session's spend gate is
// closed, when no key resolves, and when the search budget is spent. Once the
// request is out, every outcome is accounted for: a response is metered as
// reported, and a search cut off by the timeout or by the turn being superseded
// is charged one search fee, since the backend may well have run it. So is a
// response the backend sent and billed that could not be read.
//
// The only error returned is the caller's own cancelled ctx; then nothing is
// spoken.
func (s *Service) SearchWeb(ctx context.Context, query string) (tool.WebSearchResult, error) {
	if err := ctx.Err(); err != nil {
		return tool.WebSearchResult{}, err
	}
	var tenantID, budgetID uuid.UUID
	var logKey string
	if id, ok := session.FromContext(ctx); ok {
		tenantID = id.TenantID
		budgetID = id.SessionID
		logKey = "session_id"
	} else if sc, ok := ScopeFrom(ctx); ok {
		tenantID = sc.TenantID
		budgetID = sc.BudgetKey
		logKey = "scope_id"
	} else {
		s.log.Warn("websearch: refused", "reason", ErrNoActiveSession)
		return notice(NoticeNotSetUp)
	}
	metering, ok := recap.MeteringFrom(ctx)
	if !ok || metering.Rec == nil {
		// Fail closed: without the caller's recorder the search would reach
		// neither the spend meter nor the Usage Ledger.
		s.log.Warn("websearch: refused, the context carries no metering", logKey, budgetID)
		return notice(NoticeNotSetUp)
	}
	if metering.Gate != nil && !metering.Gate.AllowTurn() {
		return notice(NoticeSpendCap)
	}

	provider, key, err := s.resolveBackend(ctx, tenantID)
	switch {
	case errors.Is(err, ErrNotConfigured), errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement):
		return notice(NoticeNotSetUp)
	case err != nil:
		if cerr := ctx.Err(); cerr != nil {
			return tool.WebSearchResult{}, cerr
		}
		s.log.Error("websearch: key resolution failed", logKey, budgetID, "err", err)
		return notice(NoticeBusy)
	}

	// Budgets count attempts that reach the backend; the refusals above do not
	// consume them.
	if !s.budgets.take(budgetID) {
		s.log.Info("websearch: refused, search limit reached", logKey, budgetID)
		return notice(NoticeLimit)
	}

	rec := metering.Rec
	name := provider.Name()
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, searchTimeout)
	resp, err := provider.Search(cctx, key, Request{Query: query})
	childErr := cctx.Err()
	cancel()
	took := time.Since(start)

	logSearch := func(level slog.Level, outcome string, searches int, extra ...any) {
		attrs := append([]any{
			"outcome", outcome,
			"duration_ms", took.Milliseconds(),
			"searches", searches,
			"input_tokens", resp.Usage.InputTokens,
			"output_tokens", resp.Usage.OutputTokens,
			logKey, budgetID,
			// The length only: the Transcript Line already holds the spoken
			// question, and a query log would be new personal-data storage.
			"query_runes", utf8.RuneCountInString(query),
		}, extra...)
		s.log.Log(ctx, level, "websearch: search", attrs...)
	}

	if err != nil {
		switch {
		case ctx.Err() != nil:
			// The turn was superseded or the session ended with the request
			// already out. Not a provider fault, but one fee is recorded.
			rec.ProviderCall(observe.StageWebSearch, name, observe.OutcomeCanceled)
			rec.LLMTokens(name, spend.WebSearchModel, 0, 1)
			logSearch(slog.LevelInfo, "canceled", 1)
			return tool.WebSearchResult{}, ctx.Err()
		case childErr != nil || errors.Is(err, context.DeadlineExceeded):
			// Our own deadline, with the turn still alive.
			rec.ProviderCall(observe.StageWebSearch, name, observe.OutcomeTimeout)
			rec.ProviderError(observe.StageWebSearch, name)
			rec.LLMTokens(name, spend.WebSearchModel, 0, 1)
			logSearch(slog.LevelWarn, "timeout", 1)
			return notice(NoticeTimeout)
		}
		rec.ProviderCall(observe.StageWebSearch, name, observe.OutcomeError)
		rec.ProviderError(observe.StageWebSearch, name)
		switch {
		case errors.Is(err, ErrNotEnabled):
			if _, warned := s.notEnabledWarned.LoadOrStore(tenantID, struct{}{}); !warned {
				s.log.Warn("websearch: web search is switched off for this tenant's backend account; "+
					"enable it in the provider console or revoke the web_search grant",
					"tenant_id", tenantID, "err", err)
			}
			logSearch(slog.LevelInfo, "not_enabled", 0)
			return notice(NoticeNotEnabled)
		case errors.Is(err, ErrNotConfigured), errors.Is(err, ErrUnauthorized):
			logSearch(slog.LevelWarn, "unauthorized", 0, "err", err)
			return notice(NoticeNotSetUp)
		case errors.Is(err, ErrBilledResponseUnreadable):
			// The backend answered and billed; only the response was unusable.
			// With no usage block to go by, one search fee is recorded. Left
			// uncharged, a response shape the decoder stops understanding would
			// run every search at $0 on the meter and the ledger.
			rec.LLMTokens(name, spend.WebSearchModel, 0, 1)
			logSearch(slog.LevelWarn, "unreadable_response", 1, "err", err)
			return notice(NoticeBusy)
		}
		// The vendor's message is logged here and goes no further: it never
		// reaches the model.
		logSearch(slog.LevelWarn, "error", 0, "err", err)
		return notice(NoticeBusy)
	}

	// A response is billed as reported, whatever it says.
	rec.ProviderCall(observe.StageWebSearch, name, observe.OutcomeOK)
	u := resp.Usage
	if u.LLMModel != "" && (u.InputTokens > 0 || u.OutputTokens > 0) {
		rec.LLMTokens(name, u.LLMModel, u.InputTokens, u.OutputTokens)
	}
	if u.Searches > 0 {
		rec.LLMTokens(name, spend.WebSearchModel, 0, u.Searches)
	}

	switch resp.Status {
	case StatusBusy:
		logSearch(slog.LevelWarn, "busy", u.Searches, "detail", resp.Detail)
		return notice(NoticeBusy)
	case StatusNoAnswer:
		logSearch(slog.LevelInfo, "no_answer", u.Searches, "detail", resp.Detail)
		return notice(NoticeNoAnswer)
	}
	out := tool.WebSearchResult{Answer: strings.TrimSpace(resp.Answer), Unverified: resp.Unverified}
	hasSnippet := false
	for _, r := range resp.Results {
		out.Sources = append(out.Sources, tool.WebSearchSource{Title: r.Title, URL: r.URL, Snippet: r.Snippet})
		hasSnippet = hasSnippet || strings.TrimSpace(r.Snippet) != ""
	}
	if out.Answer == "" && !hasSnippet {
		logSearch(slog.LevelInfo, "no_answer", u.Searches, "detail", "empty")
		return notice(NoticeNoAnswer)
	}
	outcome := "ok"
	if out.Unverified {
		outcome = "unverified"
	}
	logSearch(slog.LevelInfo, outcome, u.Searches)
	return out, nil
}
