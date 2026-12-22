package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/billing"
	"github.com/MrWong99/Glyphoxa/internal/browsercall"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
)

// browserPlanningCallWSPattern is the plain-HTTP WebSocket mount for 1-to-1
// live Browser Planning Calls (ADR-0079).
const browserPlanningCallWSPattern = "GET /api/v1/planning-calls/ws"

// browserPlanningCallMaxStreams bounds concurrent WebSocket handshake/active
// streams per signed-in GM actor on the browser planning call endpoint (allows
// a second attempt to reach the handler and receive a clean 409 Conflict).
const browserPlanningCallMaxStreams = 2

type planningCallStatusCtx interface {
	PlanningCallStatusContext(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, bool, error)
}

// browserCallPresence lets browsercall.Hub inspect Discord voice presence
// (Voice Sessions and Discord Planning Calls) across both all-mode (*session.Manager)
// and split-mode (splitControl).
type browserCallPresence struct {
	sessions sessionControl
	calls    rpc.PlanningCallControl
}

func (p browserCallPresence) ActiveVoiceSession(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	if p.sessions == nil {
		return false, nil
	}
	_, live, err := p.sessions.Active(ctx, tenantID)
	return live, err
}

func (p browserCallPresence) ActiveDiscordPlanningCall(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	if p.calls == nil {
		return false, nil
	}
	if ctxReader, ok := p.calls.(planningCallStatusCtx); ok {
		call, has, err := ctxReader.PlanningCallStatusContext(ctx, tenantID)
		if err != nil {
			return false, err
		}
		return has && call.State != session.PlanningStateEnded, nil
	}
	call, has := p.calls.PlanningCallStatus(tenantID)
	return has && call.State != session.PlanningStateEnded, nil
}

// combinedPlanningControl unifies Discord Planning Calls (inner, optional) and
// Browser Planning Calls (browser) under rpc.PlanningCallControl so
// GetPlanningCall, StopPlanningCall, ChatServer's thread guard, and
// TenantEraser see and stop both seamlessly (ADR-0079).
type combinedPlanningControl struct {
	inner   rpc.PlanningCallControl // nil when Discord voice calls are unavailable
	browser *browsercall.Hub
}

func (c *combinedPlanningControl) StartPlanningCall(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string, opts session.PlanningOptions) (session.PlanningCall, error) {
	if c.browser != nil && c.browser.IsActive(tenantID) {
		return session.PlanningCall{}, session.ErrPlanningCallActive
	}
	if c.inner == nil || !c.inner.PlanningAvailable() {
		return session.PlanningCall{}, session.ErrVoiceUnavailable
	}
	return c.inner.StartPlanningCall(ctx, tenantID, campaignID, voiceChannelID, opts)
}

func (c *combinedPlanningControl) StopPlanningCall(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, error) {
	if c.browser != nil && c.browser.IsActive(tenantID) {
		return c.browser.Stop(ctx, tenantID)
	}
	if c.inner == nil {
		return session.PlanningCall{}, session.ErrNoPlanningCall
	}
	return c.inner.StopPlanningCall(ctx, tenantID)
}

func (c *combinedPlanningControl) PlanningCallStatus(tenantID uuid.UUID) (session.PlanningCall, bool) {
	if c.browser != nil {
		if bc, ok := c.browser.PlanningCallStatus(tenantID); ok && bc.State != session.PlanningStateEnded {
			return bc, true
		}
	}
	var (
		dc    session.PlanningCall
		hasDC bool
	)
	if c.inner != nil {
		dc, hasDC = c.inner.PlanningCallStatus(tenantID)
		if hasDC && dc.State != session.PlanningStateEnded {
			return dc, true
		}
	}
	var (
		bc    session.PlanningCall
		hasBC bool
	)
	if c.browser != nil {
		bc, hasBC = c.browser.PlanningCallStatus(tenantID)
	}
	return newerPlanningTombstone(bc, hasBC, dc, hasDC)
}

func (c *combinedPlanningControl) PlanningCallStatusContext(ctx context.Context, tenantID uuid.UUID) (session.PlanningCall, bool, error) {
	if c.browser != nil {
		if bc, ok := c.browser.PlanningCallStatus(tenantID); ok && bc.State != session.PlanningStateEnded {
			return bc, true, nil
		}
	}
	var (
		dc    session.PlanningCall
		hasDC bool
	)
	if c.inner != nil {
		if reader, ok := c.inner.(planningCallStatusCtx); ok {
			var err error
			dc, hasDC, err = reader.PlanningCallStatusContext(ctx, tenantID)
			if err != nil {
				return session.PlanningCall{}, false, err
			}
		} else {
			dc, hasDC = c.inner.PlanningCallStatus(tenantID)
		}
		if hasDC && dc.State != session.PlanningStateEnded {
			return dc, true, nil
		}
	}
	var (
		bc    session.PlanningCall
		hasBC bool
	)
	if c.browser != nil {
		bc, hasBC = c.browser.PlanningCallStatus(tenantID)
	}
	snap, ok := newerPlanningTombstone(bc, hasBC, dc, hasDC)
	return snap, ok, nil
}

func (c *combinedPlanningControl) PlanningAvailable() bool {
	return c.browser != nil || (c.inner != nil && c.inner.PlanningAvailable())
}

func newerPlanningTombstone(a session.PlanningCall, hasA bool, b session.PlanningCall, hasB bool) (session.PlanningCall, bool) {
	switch {
	case hasA && !hasB:
		return a, true
	case !hasA && hasB:
		return b, true
	case hasA && hasB:
		if a.EndedAt.After(b.EndedAt) {
			return a, true
		}
		return b, true
	default:
		return session.PlanningCall{}, false
	}
}

// browserAwareSessionControl wraps sessionControl so Start refuses a Discord
// Voice Session while a Browser Planning Call is active in split-mode too.
type browserAwareSessionControl struct {
	sessionControl
	browser *browsercall.Hub
}

func (b *browserAwareSessionControl) Start(ctx context.Context, tenantID, campaignID uuid.UUID, voiceChannelID string) (storage.VoiceSession, error) {
	if b.browser != nil && b.browser.IsActive(tenantID) {
		return storage.VoiceSession{}, session.ErrPlanningCallActive
	}
	return b.sessionControl.Start(ctx, tenantID, campaignID, voiceChannelID)
}

func newBrowserCallHub(
	ctx context.Context,
	store *storage.Store,
	cipher *crypto.Cipher,
	chatEngine *planchat.Engine,
	mgr sessionControl,
	innerCalls rpc.PlanningCallControl,
	keyEnt llmbuild.PlatformKeyEntitlement,
	offSession *billing.OffSession,
	oauthRedirectURL string,
	log *slog.Logger,
) *browsercall.Hub {
	dev := devMode(os.Getenv)
	var allowedOrigins []string
	if origin := browsercall.OriginFromURL(oauthRedirectURL); origin != "" {
		allowedOrigins = append(allowedOrigins, origin)
	}
	var allowance billing.AllowanceChecker
	if offSession != nil {
		allowance = offSession.Allowance()
	}
	idleWindow := browsercall.DefaultIdleTimeout
	if policy := voiceIdleClosePolicy(os.Getenv); policy.Window > 0 {
		idleWindow = policy.Window
	}

	hub := browsercall.NewHub(browsercall.Config{
		Store:                store,
		Cipher:               cipher,
		Engine:               chatEngine,
		Presence:             browserCallPresence{sessions: mgr, calls: innerCalls},
		KeyEnt:               keyEnt,
		Allowance:            allowance,
		Log:                  log,
		AllowedOrigins:       allowedOrigins,
		AllowLoopbackOrigins: dev,
		DevMode:              dev,
		IdleTimeout:          idleWindow,
	})

	// Hook process shutdown so active browser calls receive a clean "ended"
	// frame and flush their Usage Ledger before exit.
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		hub.Shutdown(sctx)
	}()

	// Notify an in-process session.Manager so Discord slash-command starts also
	// respect an active Browser Planning Call.
	if sm, ok := mgr.(*session.Manager); ok {
		sm.SetExternalPlanningActive(hub.IsActive)
	}
	return hub
}
