package browsercall

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"

	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/planvoice"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/spend"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/sttterms"
	"github.com/MrWong99/Glyphoxa/pkg/voice/audio"
	"github.com/MrWong99/Glyphoxa/pkg/voice/speech"
	"github.com/MrWong99/Glyphoxa/pkg/voice/vad"
	"github.com/MrWong99/Glyphoxa/pkg/voice/vad/silero"
)

// Store is the narrow storage surface required by [Hub]. [*storage.Store]
// satisfies it automatically.
type Store interface {
	TenantForUser(ctx context.Context, userID uuid.UUID) (uuid.UUID, error)
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	GetPlanningThread(ctx context.Context, campaignID, threadID uuid.UUID) (storage.PlanningThread, error)
	GetCampaignGuest(ctx context.Context, campaignID, userID uuid.UUID) (storage.CampaignGuest, error)
	GetButler(ctx context.Context, campaignID uuid.UUID) (storage.Agent, error)
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
	ListCharacters(ctx context.Context, campaignID uuid.UUID) ([]storage.Character, error)
	ListNodes(ctx context.Context, campaignID uuid.UUID) ([]storage.KGNode, error)
	ListScenes(ctx context.Context, campaignID uuid.UUID) ([]storage.Scene, error)
	ListMaps(ctx context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error)
	GetProviderConfigByComponent(ctx context.Context, tenantID uuid.UUID, component storage.Component) (storage.ProviderConfig, error)
	GetTenantSpendCaps(ctx context.Context, tenantID uuid.UUID) (storage.SpendCaps, error)
	AddUsage(ctx context.Context, rows []storage.UsageRow) error
}

var _ Store = (*storage.Store)(nil)

// PresenceChecker reports whether a Tenant already holds a Discord voice
// presence (a Voice Session or a Discord Planning Call) so the one-voice-presence
// invariant (ADR-0074) holds across Discord and Browser transports.
type PresenceChecker interface {
	ActiveVoiceSession(ctx context.Context, tenantID uuid.UUID) (bool, error)
	ActiveDiscordPlanningCall(ctx context.Context, tenantID uuid.UUID) (bool, error)
}

// Config configures a [Hub].
type Config struct {
	Store     Store
	Cipher    *crypto.Cipher
	Engine    planvoice.Exchanger
	Speech    *speech.Registry
	VAD       vad.Engine
	Presence  PresenceChecker
	KeyEnt    llmbuild.PlatformKeyEntitlement
	Allowance billing.AllowanceChecker
	Log       *slog.Logger

	// AllowedOrigins lists additional trusted browser origins (normalized
	// scheme://host[:port], e.g. from DISCORD_OAUTH_REDIRECT_URL). Same-host
	// origins matching r.Host are always permitted.
	AllowedOrigins []string
	// AllowLoopbackOrigins permits http(s)://localhost / 127.0.0.1 / [::1]
	// origins in dev mode (Vite dev proxy). MUST be false in production.
	AllowLoopbackOrigins bool
	// DevMode skips the bound-operator (tenant.operator_user_id) check for the
	// synthetic dev user, mirroring planningGMPredicate(dev, ...).
	DevMode bool

	// Timing overrides (zero uses production defaults).
	BargeInConfirmWindow time.Duration
	IdleTimeout          time.Duration
	KeepaliveInterval    time.Duration
	PongWait             time.Duration
	WriteTimeout         time.Duration
	UsageFlushInterval   time.Duration
	Now                  func() time.Time
}

// Hub manages live 1-to-1 Browser Planning Calls per Tenant and serves the
// WebSocket endpoint GET /api/v1/planning-calls/ws.
type Hub struct {
	store     Store
	cipher    *crypto.Cipher
	engine    planvoice.Exchanger
	speech    *speech.Registry
	vadEngine vad.Engine
	vadOnce   sync.Once
	vadErr    error
	presence  PresenceChecker
	keyEnt    llmbuild.PlatformKeyEntitlement
	allowance billing.AllowanceChecker
	log       *slog.Logger

	allowedOrigins       map[string]struct{}
	allowLoopbackOrigins bool
	devMode              bool

	bargeWindow        time.Duration
	idleTimeout        time.Duration
	keepaliveInterval  time.Duration
	pongWait           time.Duration
	writeTimeout       time.Duration
	usageFlushInterval time.Duration
	now                func() time.Time

	mu        sync.Mutex
	closed    bool
	reserving map[uuid.UUID]struct{}
	active    map[uuid.UUID]*activeCall
	last      map[uuid.UUID]session.PlanningCall
}

// NewHub constructs a Browser Planning Call Hub. Safe to call with a nil-pool
// storage.Store in wiring tests (performs zero DB I/O at construction).
func NewHub(cfg Config) *Hub {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	reg := cfg.Speech
	if reg == nil {
		reg = speech.DefaultRegistry()
	}
	allowed := make(map[string]struct{}, len(cfg.AllowedOrigins))
	for _, raw := range cfg.AllowedOrigins {
		if norm := normalizeOrigin(raw); norm != "" {
			allowed[norm] = struct{}{}
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Hub{
		store:                cfg.Store,
		cipher:               cfg.Cipher,
		engine:               cfg.Engine,
		speech:               reg,
		vadEngine:            cfg.VAD,
		presence:             cfg.Presence,
		keyEnt:               cfg.KeyEnt,
		allowance:            cfg.Allowance,
		log:                  log,
		allowedOrigins:       allowed,
		allowLoopbackOrigins: cfg.AllowLoopbackOrigins,
		devMode:              cfg.DevMode,
		bargeWindow:          cmp.Or(cfg.BargeInConfirmWindow, DefaultBargeInConfirmWindow),
		idleTimeout:          cmp.Or(cfg.IdleTimeout, DefaultIdleTimeout),
		keepaliveInterval:    cmp.Or(cfg.KeepaliveInterval, DefaultKeepaliveInterval),
		pongWait:             cmp.Or(cfg.PongWait, DefaultPongWait),
		writeTimeout:         cmp.Or(cfg.WriteTimeout, DefaultWriteTimeout),
		usageFlushInterval:   cmp.Or(cfg.UsageFlushInterval, DefaultUsageFlushInterval),
		now:                  nowFn,
		reserving:            make(map[uuid.UUID]struct{}),
		active:               make(map[uuid.UUID]*activeCall),
		last:                 make(map[uuid.UUID]session.PlanningCall),
	}
}

func (h *Hub) resolveVAD() (vad.Engine, error) {
	if h.vadEngine != nil {
		return h.vadEngine, nil
	}
	h.vadOnce.Do(func() {
		h.vadEngine, h.vadErr = silero.New()
	})
	return h.vadEngine, h.vadErr
}

// IsActive reports whether tenantID currently holds or is reserving a Browser
// Planning Call. Safe to call under another manager's lock (takes only h.mu).
func (h *Hub) IsActive(tenantID uuid.UUID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.active[tenantID]; ok {
		return true
	}
	_, reserving := h.reserving[tenantID]
	return reserving
}

// PlanningCallStatus returns tenantID's running Browser Planning Call, or its
// recent ended tombstone (within 10 minutes), matching session.Manager's
// PlanningCallStatus contract.
func (h *Hub) PlanningCallStatus(tenantID uuid.UUID) (session.PlanningCall, bool) {
	h.mu.Lock()
	if c, ok := h.active[tenantID]; ok {
		h.mu.Unlock()
		return c.snapshot(), true
	}
	last, ok := h.last[tenantID]
	if !ok {
		h.mu.Unlock()
		return session.PlanningCall{}, false
	}
	if h.now().Sub(last.EndedAt) >= planningTombstoneTTL {
		delete(h.last, tenantID)
		h.mu.Unlock()
		return session.PlanningCall{}, false
	}
	h.mu.Unlock()
	return last, true
}

// Stop terminates tenantID's active Browser Planning Call and waits for it to
// unwind cleanly, returning the ended PlanningCall snapshot.
func (h *Hub) Stop(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, error) {
	h.mu.Lock()
	c := h.active[tenantID]
	h.mu.Unlock()
	if c == nil {
		return session.PlanningCall{}, session.ErrNoPlanningCall
	}
	c.requestEnd(EndReasonStopped, session.PlanningEndStopped, "stopped by GM")
	select {
	case <-c.done:
		return c.snapshot(), nil
	case <-ctx.Done():
		return session.PlanningCall{}, ctx.Err()
	}
}

// Shutdown gracefully terminates every active Browser Planning Call and refuses
// new upgrades.
func (h *Hub) Shutdown(ctx context.Context) {
	h.mu.Lock()
	h.closed = true
	calls := make([]*activeCall, 0, len(h.active))
	for _, c := range h.active {
		calls = append(calls, c)
	}
	h.mu.Unlock()

	for _, c := range calls {
		c.requestEnd(EndReasonStopped, session.PlanningEndStopped, "server shutting down")
	}
	for _, c := range calls {
		select {
		case <-c.done:
		case <-ctx.Done():
			return
		}
	}
}

// ServeWS handles GET /api/v1/planning-calls/ws?campaign=<id>&thread=<id>.
// All authentication, origin, authorization, Campaign/Thread validation,
// allowance, and one-voice-presence checks fail closed BEFORE WebSocket upgrade.
//
// When called as a plain (non-upgrade) same-origin GET probe — used by the
// browser client to recover the exact HTTP status and JSON {code, message}
// after an opaque WebSocket 1006 handshake failure — ServeWS runs the identical
// pre-upgrade checks without reserving a slot or upgrading, returning the exact
// refusal JSON or 426 Upgrade Required if all checks pass.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	isUpgrade := websocket.IsWebSocketUpgrade(r)

	// 1. Strict same-origin validation BEFORE upgrade (prevents CSWSH).
	if !h.originAllowedForRequest(r, isUpgrade) {
		writeJSONError(w, http.StatusForbidden, "origin_denied", "cross-origin websocket request denied")
		return
	}

	// 2. Session & Tenant identity (already authenticated by auth.MustGuardMounts,
	// re-verified here fail-closed for standalone tests and defense-in-depth).
	user, hasUser := auth.CurrentUser(ctx)
	tenantID, hasTenant := auth.TenantID(ctx)
	if !hasUser || !hasTenant || tenantID == uuid.Nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated", "sign in required")
		return
	}
	if _, isGuest := auth.Guest(ctx); isGuest {
		writeJSONError(w, http.StatusForbidden, "gm_only", "only the GM may start a planning call")
		return
	}

	// 3. Bound-operator GM-only check per ADR-0074 (tenant.operator_user_id;
	// never another Tenant's Platform Admin).
	if !h.devMode {
		ownTenant, err := h.store.TenantForUser(ctx, user.ID)
		if errors.Is(err, storage.ErrNotFound) || (err == nil && ownTenant != tenantID) {
			writeJSONError(w, http.StatusForbidden, "gm_only", "only the tenant's GM may start a planning call")
			return
		}
		if err != nil {
			h.log.Error("browsercall: verify tenant operator failed", "err", err, "tenant_id", tenantID)
			writeJSONError(w, http.StatusInternalServerError, "internal", "failed to verify operator identity")
			return
		}
	}

	if h.engine == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "planning engine is not available")
		return
	}

	// 4. Parse and validate ?campaign= and ?thread= query parameters.
	campID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("campaign")))
	if err != nil || campID == uuid.Nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_campaign", "valid campaign query parameter is required")
		return
	}
	threadID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("thread")))
	if err != nil || threadID == uuid.Nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_thread", "valid thread query parameter is required")
		return
	}

	camp, err := h.store.GetCampaignInTenant(ctx, tenantID, campID)
	if errors.Is(err, storage.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "campaign_not_found", "campaign not found")
		return
	}
	if err != nil {
		h.log.Error("browsercall: load campaign failed", "err", err, "campaign_id", campID)
		writeJSONError(w, http.StatusInternalServerError, "internal", "failed to load campaign")
		return
	}
	if camp.ArchivedAt != nil {
		writeJSONError(w, http.StatusPreconditionFailed, "campaign_archived", "campaign is archived")
		return
	}

	thread, err := h.store.GetPlanningThread(ctx, camp.ID, threadID)
	if errors.Is(err, storage.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, "thread_not_found", "planning thread not found")
		return
	}
	if err != nil {
		h.log.Error("browsercall: load thread failed", "err", err, "thread_id", threadID)
		writeJSONError(w, http.StatusInternalServerError, "internal", "failed to load planning thread")
		return
	}
	if thread.CreatedBy.Valid {
		_, gErr := h.store.GetCampaignGuest(ctx, camp.ID, thread.CreatedBy.UUID)
		if gErr == nil {
			writeJSONError(w, http.StatusForbidden, "thread_guest_owned", "this conversation belongs to a guest — start the call from one of your own")
			return
		}
		if !errors.Is(gErr, storage.ErrNotFound) {
			h.log.Error("browsercall: check guest thread failed", "err", gErr, "thread_id", threadID)
			writeJSONError(w, http.StatusInternalServerError, "internal", "failed to validate thread ownership")
			return
		}
	}

	// 5. Plan allowance / Platform Spend Ceiling pre-check (ADR-0054/0055).
	var allowanceRemaining *float64
	var ceilingTighter bool
	if h.allowance != nil {
		state, aErr := h.allowance.AllowanceState(ctx, tenantID)
		if aErr != nil {
			h.log.Error("browsercall: allowance check failed", "err", aErr, "tenant_id", tenantID)
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "allowance check failed")
			return
		}
		if state.CeilingReached() {
			writeJSONError(w, http.StatusTooManyRequests, "platform_budget_exhausted", "the deployment's monthly platform budget is used up")
			return
		}
		if state.Exhausted() {
			writeJSONError(w, http.StatusPaymentRequired, "allowance_exhausted", "this month's included usage is used up")
			return
		}
		allowanceRemaining = state.RemainingUSD()
		ceilingTighter = state.CeilingTighter()
	}

	// 6. Enforce one-voice-presence rule (ADR-0074). For real upgrades, reserve
	// atomically under h.mu; for non-upgrade diagnostic probes, inspect without
	// reserving so a probe can never block a concurrent upgrade.
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "shutting_down", "server is shutting down")
		return
	}
	if _, live := h.active[tenantID]; live {
		h.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "planning_call_active", "a planning call is already running")
		return
	}
	if _, res := h.reserving[tenantID]; res {
		h.mu.Unlock()
		writeJSONError(w, http.StatusConflict, "planning_call_active", "a planning call is already starting")
		return
	}
	if isUpgrade {
		h.reserving[tenantID] = struct{}{}
	}
	h.mu.Unlock()

	committed := false
	if isUpgrade {
		defer func() {
			if !committed {
				h.mu.Lock()
				delete(h.reserving, tenantID)
				h.mu.Unlock()
			}
		}()
	}

	if h.presence != nil {
		vsLive, pErr := h.presence.ActiveVoiceSession(ctx, tenantID)
		if pErr != nil {
			h.log.Error("browsercall: check active voice session failed", "err", pErr, "tenant_id", tenantID)
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "could not verify active voice session status")
			return
		}
		if vsLive {
			writeJSONError(w, http.StatusConflict, "voice_session_active", "a voice session is already running")
			return
		}
		pcLive, pErr := h.presence.ActiveDiscordPlanningCall(ctx, tenantID)
		if pErr != nil {
			h.log.Error("browsercall: check active discord planning call failed", "err", pErr, "tenant_id", tenantID)
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "could not verify active planning call status")
			return
		}
		if pcLive {
			writeJSONError(w, http.StatusConflict, "planning_call_active", "a planning call is already running")
			return
		}
	}

	// 7. Load Butler, Campaign Keyterms, pluggable STT/TTS, spend caps, and VAD.
	resolved, err := h.prepareSpeech(ctx, tenantID, camp)
	if err != nil {
		if errors.Is(err, errPlatformKeyDenied) {
			writeJSONError(w, http.StatusPreconditionFailed, "key_required", err.Error())
			return
		}
		if errors.Is(err, speech.ErrUnknownProvider) {
			writeJSONError(w, http.StatusPreconditionFailed, "unsupported_provider", err.Error())
			return
		}
		h.log.Error("browsercall: prepare speech failed", "err", err, "tenant_id", tenantID, "campaign_id", camp.ID)
		writeJSONError(w, http.StatusServiceUnavailable, "speech_unavailable", "speech services could not be initialized")
		return
	}

	if !isUpgrade {
		writeJSONError(w, http.StatusUpgradeRequired, "upgrade_required", "websocket upgrade required")
		return
	}

	rec, err := h.speech.NewSTT(speech.STTConfig{
		Provider: resolved.sttProvider,
		APIKey:   resolved.sttKey,
		Language: resolved.language,
		Terms:    resolved.terms,
		Logger:   h.log,
	})
	if err != nil {
		h.log.Error("browsercall: build STT failed", "err", err, "provider", resolved.sttProvider)
		writeJSONError(w, http.StatusServiceUnavailable, "stt_unavailable", "speech-to-text is unavailable")
		return
	}
	synth, err := h.speech.NewTTS(speech.TTSConfig{
		Provider: resolved.ttsProvider,
		APIKey:   resolved.ttsKey,
	})
	if err != nil {
		h.log.Error("browsercall: build TTS failed", "err", err, "provider", resolved.ttsProvider)
		writeJSONError(w, http.StatusServiceUnavailable, "tts_unavailable", "text-to-speech is unavailable")
		return
	}

	vadEng, err := h.resolveVAD()
	if err != nil {
		h.log.Error("browsercall: init Silero VAD failed", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "vad_unavailable", "voice activity detector unavailable")
		return
	}
	vadSess, err := vadEng.NewSession(vad.Config{
		SampleRate:       InputSampleRate,
		FrameSizeMs:      InputFrameMs,
		SpeechThreshold:  0.5,
		SilenceThreshold: 0.35,
	})
	if err != nil {
		h.log.Error("browsercall: create VAD session failed", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "vad_unavailable", "voice activity detector session failed")
		return
	}

	storeCaps, err := h.store.GetTenantSpendCaps(ctx, tenantID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		_ = vadSess.Close()
		h.log.Error("browsercall: load spend caps failed", "err", err, "tenant_id", tenantID)
		writeJSONError(w, http.StatusInternalServerError, "internal", "failed to load spend caps")
		return
	}

	// 8. Upgrade HTTP connection to WebSocket.
	upgrader := websocket.Upgrader{
		ReadBufferSize:  MaxBinaryMessageBytes,
		WriteBufferSize: 32 << 10,
		CheckOrigin:     h.originAllowed,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		_ = vadSess.Close()
		h.log.Warn("browsercall: websocket upgrade failed", "err", err, "tenant_id", tenantID)
		return
	}

	callCtx, cancel := context.WithCancel(context.Background())
	call := &activeCall{
		id:                 uuid.New(),
		tenantID:           tenantID,
		campaignID:         camp.ID,
		threadID:           thread.ID,
		startedAt:          h.now(),
		conn:               conn,
		log:                h.log,
		vadSession:         vadSess,
		recognizer:         rec,
		synthesizer:        synth,
		sttProvider:        resolved.sttProvider,
		ttsProvider:        resolved.ttsProvider,
		voice:              resolved.voice,
		butlerName:         resolved.butlerName,
		ledger:             billing.NewLedger(tenantID, nil),
		usage:              h.store.AddUsage,
		bargeWindow:        h.bargeWindow,
		idleTimeout:        h.idleTimeout,
		keepaliveInterval:  h.keepaliveInterval,
		pongWait:           h.pongWait,
		writeTimeout:       h.writeTimeout,
		usageFlushInterval: h.usageFlushInterval,
		now:                h.now,
		cancel:             cancel,
		done:               make(chan struct{}),
		outbound:           make(chan outMsg, outboundQueueSize),
		utterances:         make(chan []audio.Frame, 8),
		state:              StateIdle,
	}

	// Spend meter (ADR-0046/0055): soft cap and hard cap both end a Planning Call.
	caps := spend.Caps{SoftUSD: storeCaps.SoftUSD, HardUSD: storeCaps.HardUSD}
	hardMsg := "estimated spend crossed the hard cap"
	hardCode := "spend_cap_hard: " + hardMsg
	if allowanceRemaining != nil && (caps.HardUSD == nil || *allowanceRemaining < *caps.HardUSD) {
		caps.HardUSD = allowanceRemaining
		if ceilingTighter {
			hardMsg = "deployment monthly platform budget reached"
			hardCode = "platform_budget_exhausted: " + hardMsg
		} else {
			hardMsg = "monthly plan allowance reached"
			hardCode = "allowance_exhausted: " + hardMsg
		}
	}
	if caps.SoftUSD != nil || caps.HardUSD != nil {
		call.meter = spend.NewMeter(caps, h.log,
			func() {
				call.requestEnd(EndReasonSpendCap, "spend_cap_soft: estimated spend crossed the soft cap", "Estimated spend crossed the soft cap")
			},
			func() {
				call.requestEnd(EndReasonSpendCap, hardCode, hardMsg)
			})
	}

	call.brain = planvoice.New(planvoice.Config{
		Engine:    h.engine,
		TenantID:  tenantID,
		Campaign:  camp,
		ThreadID:  thread.ID,
		OpenToAll: false,
		Usage:     call.meter,
		End: func(reason string) {
			endReason, msg := mapBrainEndReason(reason)
			call.requestEnd(endReason, reason, msg)
		},
		Log: h.log,
	})

	// Commit slot swap under h.mu.
	h.mu.Lock()
	delete(h.reserving, tenantID)
	committed = true
	if h.closed {
		h.mu.Unlock()
		cancel()
		_ = vadSess.Close()
		_ = conn.Close()
		return
	}
	h.active[tenantID] = call
	delete(h.last, tenantID)
	h.mu.Unlock()

	h.log.Info("browser planning call started",
		"call_id", call.id, "tenant", tenantID, "campaign", camp.ID, "thread", thread.ID)

	call.run(callCtx)

	snap := call.snapshot()
	h.mu.Lock()
	if h.active[tenantID] == call {
		delete(h.active, tenantID)
	}
	h.last[tenantID] = snap
	h.mu.Unlock()

	h.log.Info("browser planning call ended",
		"call_id", call.id, "tenant", tenantID, "campaign", camp.ID, "thread", thread.ID,
		"reason", snap.EndReason)
}

func (h *Hub) prepareSpeech(ctx context.Context, tenantID uuid.UUID, camp storage.Campaign) (resolvedSpeech, error) {
	butler, err := h.store.GetButler(ctx, camp.ID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return resolvedSpeech{}, fmt.Errorf("browsercall: load butler: %w", err)
	}
	lang := sttterms.LanguageCode(camp.Language)

	sttProvider, sttKey, err := h.resolveSTT(ctx, tenantID)
	if err != nil {
		return resolvedSpeech{}, err
	}
	if !h.speech.HasSTT(sttProvider) {
		return resolvedSpeech{}, fmt.Errorf("%w: %s", speech.ErrUnknownProvider, sttProvider)
	}

	ttsProvider, ttsKey, voice, err := h.resolveTTS(ctx, tenantID, butler, lang)
	if err != nil {
		return resolvedSpeech{}, err
	}
	if !h.speech.HasTTS(ttsProvider) {
		return resolvedSpeech{}, fmt.Errorf("%w: %s", speech.ErrUnknownProvider, ttsProvider)
	}

	terms, err := h.collectGMKeyterms(ctx, camp)
	if err != nil {
		return resolvedSpeech{}, err
	}

	return resolvedSpeech{
		sttProvider: sttProvider,
		sttKey:      sttKey,
		ttsProvider: ttsProvider,
		ttsKey:      ttsKey,
		voice:       voice,
		language:    lang,
		terms:       terms,
		butlerName:  cmp.Or(strings.TrimSpace(butler.Name), "Butler"),
	}, nil
}

// originAllowedForRequest enforces strict same-origin validation (fail closed).
// WebSocket upgrades ALWAYS require a valid same-origin Origin header; plain
// non-upgrade GET diagnostic probes (where browsers omit Origin on same-origin
// fetch) may alternatively present Sec-Fetch-Site: same-origin.
func (h *Hub) originAllowedForRequest(r *http.Request, isUpgrade bool) bool {
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		return h.originAllowed(r)
	}
	if !isUpgrade && strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "same-origin") {
		return true
	}
	return false
}

// originAllowed enforces strict same-origin WebSocket validation (fail closed).
func (h *Hub) originAllowed(r *http.Request) bool {
	rawOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if rawOrigin == "" {
		return false
	}
	u, err := url.Parse(rawOrigin)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if sameOriginHost(u.Scheme, u.Host, r.Host) {
		return true
	}
	if _, ok := h.allowedOrigins[normalizeOrigin(rawOrigin)]; ok {
		return true
	}
	if h.allowLoopbackOrigins && isLoopbackHost(u.Hostname()) {
		return true
	}
	return false
}

func sameOriginHost(scheme, originHost, reqHost string) bool {
	if strings.EqualFold(originHost, reqHost) {
		return true
	}
	return strings.EqualFold(stripDefaultPort(scheme, originHost), stripDefaultPort(scheme, reqHost))
}

func stripDefaultPort(scheme, hostport string) string {
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport
	}
	if (scheme == "https" && p == "443") || (scheme == "http" && p == "80") {
		return h
	}
	return hostport
}

// OriginFromURL extracts a normalized "scheme://host[:port]" origin from an
// absolute URL (such as DISCORD_OAUTH_REDIRECT_URL). Returns "" if invalid.
func OriginFromURL(raw string) string {
	return normalizeOrigin(raw)
}

func normalizeOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"code":    code,
		"message": msg,
	})
}
