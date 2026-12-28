package rpc

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/appassist"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// AppAssistantEngine is the exchange surface [appassist.Engine] provides.
type AppAssistantEngine interface {
	Exchange(ctx context.Context, req appassist.Request, ev appassist.Events) (appassist.Result, error)
}

// PlatformAdminChecker reports whether a user holds Platform Admin standing.
// auth.PlatformAdmins satisfies it.
type PlatformAdminChecker interface {
	Is(u storage.User) bool
}

// guestCharacterReader is an optional store capability for checking whether a
// Campaign Guest has a bound Player Character in their guest Campaign.
type guestCharacterReader interface {
	GetCharacterByDiscordUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (storage.Character, error)
}

// SetAppAssistant wires the stateless Global Web App Assistant engine (ADR-0080).
// Unwired, AppAssistantExchange reports CodeUnimplemented.
func (s *ChatServer) SetAppAssistant(engine AppAssistantEngine) {
	s.assistant = engine
}

// SetPlatformAdmins wires the Platform Admin checker so AppAssistantExchange
// knows whether the caller may navigate to or spotlight the Admin screen.
func (s *ChatServer) SetPlatformAdmins(admins PlatformAdminChecker) {
	s.admins = admins
}

type appAssistantStreamEvents struct {
	ctx    context.Context
	stream *connect.ServerStream[managementv1.AppAssistantExchangeResponse]
}

func (a appAssistantStreamEvents) Text(delta string) error {
	if err := a.ctx.Err(); err != nil {
		return err
	}
	if delta == "" {
		return nil
	}
	return a.stream.Send(&managementv1.AppAssistantExchangeResponse{
		Event: &managementv1.AppAssistantExchangeResponse_TextDelta{
			TextDelta: delta,
		},
	})
}

func (a appAssistantStreamEvents) Tool(name string, isErr bool) {
	_ = a.stream.Send(&managementv1.AppAssistantExchangeResponse{
		Event: &managementv1.AppAssistantExchangeResponse_ToolCall{
			ToolCall: &managementv1.PlanningToolActivity{
				ToolName: name,
				IsError:  isErr,
			},
		},
	})
}

func (a appAssistantStreamEvents) UIDirective(d appassist.UIDirective) error {
	if err := a.ctx.Err(); err != nil {
		return err
	}
	return a.stream.Send(&managementv1.AppAssistantExchangeResponse{
		Event: &managementv1.AppAssistantExchangeResponse_UiDirective{
			UiDirective: &managementv1.AppAssistantUIDirective{
				Kind:        d.Kind,
				Screen:      d.Screen,
				View:        d.View,
				CampaignId:  d.CampaignID,
				TargetId:    d.TargetID,
				Title:       d.Title,
				Description: d.Description,
				UiAction:    d.UIAction,
			},
		},
	})
}

func (a appAssistantStreamEvents) ActionCard(c appassist.ActionCard) error {
	if err := a.ctx.Err(); err != nil {
		return err
	}
	return a.stream.Send(&managementv1.AppAssistantExchangeResponse{
		Event: &managementv1.AppAssistantExchangeResponse_ActionCard{
			ActionCard: &managementv1.AppAssistantActionCard{
				Id:           c.ID,
				Kind:         c.Kind,
				Title:        c.Title,
				Description:  c.Description,
				ConfirmLabel: c.ConfirmLabel,
				Params:       c.Params,
				Destructive:  c.Destructive,
			},
		},
	})
}

// AppAssistantExchange runs one stateless Global Web App Assistant exchange
// (ADR-0080). Works for both GMs (with or without a selected campaign) and
// Campaign Guests (strictly pinned to their guest Campaign and Guest Rights).
func (s *ChatServer) AppAssistantExchange(
	ctx context.Context,
	req *connect.Request[managementv1.AppAssistantExchangeRequest],
	stream *connect.ServerStream[managementv1.AppAssistantExchangeResponse],
) error {
	if s.assistant == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("app assistant is not enabled on this server"))
	}
	tenantID, ok := auth.TenantID(ctx)
	if !ok {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("no tenant in context"))
	}
	msg := strings.TrimSpace(req.Msg.GetMessage())
	if msg == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("message must not be empty"))
	}
	if utf8.RuneCountInString(msg) > appassist.MaxMessageRunes {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("message is too long"))
	}

	user, hasUser := auth.CurrentUser(ctx)
	isAdmin := hasUser && s.admins != nil && s.admins.Is(user)
	caller := appassist.Caller{
		TenantID:        tenantID,
		UserID:          user.ID,
		IsPlatformAdmin: isAdmin,
	}

	rawCID := strings.TrimSpace(req.Msg.GetCampaignId())
	if guest, isGuest := auth.Guest(ctx); isGuest {
		// Campaign Guests are pinned strictly to their own guest Campaign. Any
		// attempt to name a different campaign returns CodeNotFound (invisible).
		if rawCID != "" {
			parsed, err := uuid.Parse(rawCID)
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign id"))
			}
			if parsed != guest.CampaignID {
				return connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
			}
		}
		c, err := s.store.GetCampaignInTenant(ctx, tenantID, guest.CampaignID)
		if errors.Is(err, storage.ErrNotFound) {
			return connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
		}
		if err != nil {
			return internalErr(s.log, "AppAssistantExchange: load guest campaign failed", err, "campaign_id", guest.CampaignID)
		}
		if c.ArchivedAt != nil {
			return reasonErr(connect.CodeFailedPrecondition, reasonCampaignArchived, "campaign is archived")
		}
		hasChar := false
		if hasUser && user.DiscordUserID != "" {
			if reader, ok := s.store.(guestCharacterReader); ok {
				if _, err := reader.GetCharacterByDiscordUser(ctx, guest.CampaignID, user.DiscordUserID); err == nil {
					hasChar = true
				}
			}
		}
		caller.IsGuest = true
		caller.GuestCampaignID = guest.CampaignID
		caller.GuestRights = guest.Rights
		caller.HasCharacter = hasChar
		caller.Campaign = &c
	} else if rawCID != "" {
		parsed, err := uuid.Parse(rawCID)
		if err != nil {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign id"))
		}
		c, err := s.store.GetCampaignInTenant(ctx, tenantID, parsed)
		if errors.Is(err, storage.ErrNotFound) {
			return connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
		}
		if err != nil {
			return internalErr(s.log, "AppAssistantExchange: load campaign failed", err, "campaign_id", parsed)
		}
		if c.ArchivedAt != nil {
			return reasonErr(connect.CodeFailedPrecondition, reasonCampaignArchived, "campaign is archived")
		}
		caller.Campaign = &c
	}

	rawHistory := req.Msg.GetHistory()
	history := make([]appassist.HistoryMessage, 0, len(rawHistory))
	for _, h := range rawHistory {
		history = append(history, appassist.HistoryMessage{
			Role:    h.GetRole(),
			Content: h.GetContent(),
		})
	}

	pc := req.Msg.GetPageContext()
	pageCtx := appassist.PageContext{
		Screen:          pc.GetScreen(),
		View:            pc.GetView(),
		CampaignID:      pc.GetCampaignId(),
		DisplayLanguage: pc.GetDisplayLanguage(),
		CurrentPath:     pc.GetCurrentPath(),
	}
	if caller.IsGuest {
		pageCtx.CampaignID = caller.GuestCampaignID.String()
	} else if caller.Campaign != nil {
		pageCtx.CampaignID = caller.Campaign.ID.String()
	} else {
		pageCtx.CampaignID = ""
	}

	// Mark guest calls under billing.AsGuest so all guests of a Tenant share at
	// most the guest concurrency slot (#685).
	ctx = paidCtx(ctx)
	res, err := s.assistant.Exchange(ctx, appassist.Request{
		Caller:      caller,
		Message:     msg,
		History:     history,
		PageContext: pageCtx,
	}, appAssistantStreamEvents{ctx: ctx, stream: stream})
	if err != nil {
		if errors.Is(err, appassist.ErrStopped) || ctx.Err() != nil {
			s.log.Info("AppAssistantExchange: stopped by the client", "tenant_id", tenantID, "is_guest", caller.IsGuest)
			return connect.NewError(connect.CodeCanceled, errors.New("the exchange was stopped"))
		}
		return s.appAssistantErr(tenantID, err)
	}

	return stream.Send(&managementv1.AppAssistantExchangeResponse{
		Event: &managementv1.AppAssistantExchangeResponse_Done{
			Done: &managementv1.AppAssistantDoneEvent{
				FullText: res.FullText,
			},
		},
	})
}

const appAssistantSubject = "the app assistant"

func (s *ChatServer) appAssistantErr(tenantID uuid.UUID, err error) *connect.Error {
	if ce, ok := paidRefusal(err); ok {
		return ce
	}
	switch {
	case errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement):
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("no LLM provider is available: save an API key in Configuration or choose a plan that includes usage"))
	case errors.Is(err, appassist.ErrUnpricedOnPlatformKey):
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the configured chat model has no price on record and cannot run on the platform key — choose a listed model or save your own API key in Setup"))
	}
	if cerr := upstreamErr("AppAssistantExchange", appAssistantSubject, err); cerr != nil {
		return cerr
	}
	s.log.Error("AppAssistantExchange: exchange failed", "tenant_id", tenantID, "err", err)
	cerr := connect.NewError(connect.CodeUnavailable,
		errors.New("the app assistant is unavailable right now — try again in a moment"))
	cerr.Meta().Set(errorReasonHeader, reasonUnclassified)
	return cerr
}
