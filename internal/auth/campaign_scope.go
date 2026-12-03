package auth

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
)

// CampaignScope is the Campaign a request acts on (#692). A request to a
// campaign-scoped procedure may name it in its campaign_id field; the policy
// interceptor extracts it ONCE into the request context, and the one Active
// Campaign resolver (internal/rpc resolveActiveCampaign) validates it against
// the Tenant, the guest pin and the archive state. An empty campaign_id is the
// ambient scope: the resolver walks the caller's Active Campaign as before.
//
// The holder is also where the resolver notes the Campaign it actually
// resolved, explicit or ambient, so code outside the handler (the Audit Trail)
// can read what the handler acted on.
type CampaignScope struct {
	requested uuid.UUID
	explicit  bool
	resolved  atomic.Pointer[uuid.UUID]
}

// NewCampaignScope returns a holder for requested; uuid.Nil is the ambient
// scope (the caller named no Campaign).
func NewCampaignScope(requested uuid.UUID) *CampaignScope {
	return &CampaignScope{requested: requested, explicit: requested != uuid.Nil}
}

// Explicit reports whether the caller named a Campaign. It is also true for a
// named but unparsable id, which the interceptor refuses.
func (s *CampaignScope) Explicit() bool { return s.explicit }

// Resolved returns the Campaign the resolver noted for this request, and false
// when nothing was resolved (yet).
func (s *CampaignScope) Resolved() (uuid.UUID, bool) {
	p := s.resolved.Load()
	if p == nil {
		return uuid.Nil, false
	}
	return *p, true
}

// WithCampaignScope returns a copy of ctx carrying s.
func WithCampaignScope(ctx context.Context, s *CampaignScope) context.Context {
	return context.WithValue(ctx, campaignScopeKey, s)
}

func campaignScopeOf(ctx context.Context) *CampaignScope {
	s, _ := ctx.Value(campaignScopeKey).(*CampaignScope)
	return s
}

// RequestedCampaign returns the Campaign the request named, and false when it
// named none (no holder, or the ambient scope).
func RequestedCampaign(ctx context.Context) (uuid.UUID, bool) {
	s := campaignScopeOf(ctx)
	if s == nil || s.requested == uuid.Nil {
		return uuid.Nil, false
	}
	return s.requested, true
}

// campaignScopedPrefixes are the services whose requests carry a Campaign
// Scope. ChatService is explicit already (ADR-0062) and AuthService's
// campaign_id is a target, so neither is listed.
var campaignScopedPrefixes = []string{
	"/" + managementv1connect.CampaignServiceName + "/",
	"/" + managementv1connect.SessionServiceName + "/",
}

// campaignIDGetter is what every scoped request message implements; the proto
// contract test (campaign_scope_proto_test.go) pins that each one does.
type campaignIDGetter interface{ GetCampaignId() string }

// campaignScopeFor extracts the Campaign Scope of one request. It returns nil,
// nil for a procedure that is not campaign-scoped (another service,
// SetActiveCampaign whose campaign_id is the write target, or a message with
// no campaign_id), an ambient holder for an empty campaign_id, and
// CodeInvalidArgument for one that is not a UUID.
func campaignScopeFor(procedure string, msg any) (*CampaignScope, *connect.Error) {
	if procedure == managementv1connect.CampaignServiceSetActiveCampaignProcedure {
		return nil, nil
	}
	scoped := false
	for _, p := range campaignScopedPrefixes {
		if strings.HasPrefix(procedure, p) {
			scoped = true
			break
		}
	}
	g, ok := msg.(campaignIDGetter)
	if !scoped || !ok {
		return nil, nil
	}
	raw := g.GetCampaignId()
	if raw == "" {
		return NewCampaignScope(uuid.Nil), nil
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return &CampaignScope{explicit: true}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign id"))
	}
	return NewCampaignScope(id), nil
}

// NoteResolvedCampaign records the Campaign the resolver settled on for this
// request. A no-op when ctx carries no holder.
func NoteResolvedCampaign(ctx context.Context, id uuid.UUID) {
	if s := campaignScopeOf(ctx); s != nil {
		s.resolved.Store(&id)
	}
}
