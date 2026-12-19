package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/planvoice"
	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/storage/crypto"
	"github.com/MrWong99/Glyphoxa/internal/wirenpc"
	"github.com/MrWong99/Glyphoxa/pkg/voice/embeddings"
)

// The Planning Call's composition (ADR-0074): the runner the session Manager
// starts for a call, the control the web tier drives a call with, and the two
// small seams the web tier needs around it.

// newCampaignSearch builds the campaign search engine (#591) both planning
// surfaces use as their tool belt: the ChatService's engine and the Planning
// Call runner's. One function, so the typed chat and the call cannot end up
// with a different transcript tier. Without an embeddings provider the engine
// degrades to the keyword Line search.
func newCampaignSearch(store *storage.Store, log *slog.Logger, embedProvider embeddings.Provider, embedModel string) *search.Engine {
	eng := search.New(store, log)
	if embedProvider != nil {
		eng.SetEmbedder(embedProvider, observe.ProviderOllama, embedModel)
	}
	return eng
}

// planningGMPredicate builds the per-Tenant Game Master predicate of a
// Planning Call (ADR-0074): who the call hears when it is not open to all, and
// who counts as the Game Master inside an open one. Who is heard in an open
// call is not decided here (session.planningSpeakerGate admits everyone).
// isOperator is the bound-only verdict (auth.GMIdentity.IsOperatorOfTenant):
// the Tenant's own operator, without the Platform Admin override the Butler's
// gate of a Voice Session has. The empty (unattributed) speaker is refused
// before the verdict is asked. In dev mode every speaker is the synthetic
// operator, so everyone is admitted, mirroring [gmSpeakerGate].
func planningGMPredicate(dev bool, isOperator func(tenantID uuid.UUID, discordUserID string) bool) func(tenantID uuid.UUID, discordUserID string) bool {
	if dev {
		return func(uuid.UUID, string) bool { return true }
	}
	return func(tenantID uuid.UUID, discordUserID string) bool {
		return discordUserID != "" && isOperator(tenantID, discordUserID)
	}
}

// planningCampaigns is the one store read the runner makes itself.
type planningCampaigns interface {
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
}

// newPlanningRunner builds the session Manager's PlanningRunner: per call it
// loads the Campaign, gives the Butler its call brain over the planning chat
// engine, and runs the voice loop in planning mode until ctx ends. The engine
// is the same kind the ChatService serves (newPlanningChatEngine), so a spoken
// exchange goes down the typed chat's path.
func newPlanningRunner(campaigns planningCampaigns, pool *pgxpool.Pool, cipher *crypto.Cipher, engine *planchat.Engine, log *slog.Logger) session.PlanningRunner {
	return func(ctx context.Context, cfg wirenpc.Config, spec session.PlanningSpec) error {
		campaign, err := campaigns.GetCampaignInTenant(ctx, spec.TenantID, spec.CampaignID)
		if err != nil {
			return fmt.Errorf("planning call: load campaign: %w", err)
		}
		brain := planvoice.New(planningBrainConfig(spec, campaign, engine, log))
		// The call's status reads "thinking" from the brain.
		if spec.SetThinking != nil {
			spec.SetThinking(brain.Thinking)
		}
		return wirenpc.RunPlanningFromDB(ctx, cfg, pool, cipher, wirenpc.PlanningCall{
			Engine:    brain,
			Greeting:  brain.Greeting,
			OnGreeted: brain.MarkGreeted,
			OpenToAll: spec.OpenToAll,
		})
	}
}

// planningBrainConfig is the call the Manager described in spec as its Brain
// sees it. The Game Master predicate goes along for every call: a GM-only call
// does not ask it again, a call open to all asks it per exchange to decide
// whether the Scene tools may be used.
func planningBrainConfig(spec session.PlanningSpec, campaign storage.Campaign, engine planvoice.Exchanger, log *slog.Logger) planvoice.Config {
	return planvoice.Config{
		Engine:    engine,
		TenantID:  spec.TenantID,
		Campaign:  campaign,
		ThreadID:  spec.ThreadID,
		OpenToAll: spec.OpenToAll,
		IsGM:      spec.IsGM,
		Usage:     spec.Usage,
		End:       spec.End,
		Log:       log,
	}
}

// splitControl is the web tier's control in a split deployment (ADR-0057): the
// claim-plane control of the Voice Session and the claim-plane control of the
// Planning Call as one value, so the one control runWeb hands the mounts
// serves both, as the Manager does in all Mode. The two halves share no method
// name.
type splitControl struct {
	*session.IntentControl
	*session.PlanningIntentControl
}

// newSplitControl builds the web tier's claim-plane control over store. The
// Planning Call half is always there, whatever GLYPHOXA_PLANNING_CALL_PLANE
// says: switched off it refuses new calls, and still reports, guards and stops
// one a Voice Instance is hosting. What the switch says is logged here, once.
// metrics counts the offers the web tier gives up unclaimed (nil counts
// nothing).
func newSplitControl(store *storage.Store, log *slog.Logger, getenv func(string) string, metrics session.PlanningClaimMetrics) splitControl {
	logPlanningCallPlane(log, getenv)
	ic := session.NewIntentControl(store, log, voiceIntentControlConfig(getenv))
	ic.SetScenes(store) // names a relayed Scene switch's result (ADR-0072)
	return splitControl{
		IntentControl:         ic,
		PlanningIntentControl: session.NewPlanningIntentControl(store, log, planningIntentControlConfig(getenv, metrics)),
	}
}

// webSessionControl picks the control the web tier serves Voice Sessions and
// Planning Calls with. The choice pivots on withVoice: an all-Mode process
// owns the voice loop and drives its own Manager, with no claim-plane row
// written or read; a web-only one delegates to the plane.
func webSessionControl(mgr *session.Manager, withVoice bool, store *storage.Store, log *slog.Logger, getenv func(string) string, metrics session.PlanningClaimMetrics) sessionControl {
	if withVoice {
		return mgr
	}
	return newSplitControl(store, log, getenv, metrics)
}

// planningCallReader is a control's Planning Call status read: the Manager's,
// and the claim plane's on the web tier of a split deployment.
type planningCallReader interface {
	PlanningCallStatus(tenantID uuid.UUID) (session.PlanningCall, bool)
}

// voicePresence is the live source the Discord health check consults (#150),
// widened to a Planning Call: the check short-circuits to healthy while the
// Tenant has ANY voice presence, because probing Discord then would spend an
// IDENTIFY against the gateway budget the running loop depends on.
type voicePresence struct {
	sessions sessionControl
	calls    planningCallReader // nil when this process runs no calls
}

// newVoicePresence wraps mgr; a control without a Planning Call read (the
// claim-plane IntentControl alone) leaves the Voice Session read as it was.
// On the web tier of a split deployment the call is read from its claim-plane
// row; a read that fails there counts as no call, so the check may probe once
// during a database blip.
func newVoicePresence(mgr sessionControl) voicePresence {
	calls, _ := mgr.(planningCallReader)
	return voicePresence{sessions: mgr, calls: calls}
}

// Active reports the Tenant's live Voice Session; while a Planning Call runs
// instead it reports live with a zero session, which is all the health check
// reads.
func (p voicePresence) Active(ctx context.Context, tenantID uuid.UUID) (storage.VoiceSession, bool, error) {
	vs, live, err := p.sessions.Active(ctx, tenantID)
	if err != nil || live || p.calls == nil {
		return vs, live, err
	}
	if call, ok := p.calls.PlanningCallStatus(tenantID); ok && call.State != session.PlanningStateEnded {
		return storage.VoiceSession{}, true, nil
	}
	return vs, false, nil
}
