package rpc

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/llmbuild"
	"github.com/MrWong99/Glyphoxa/internal/planchat"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/themegen"
)

// ChatServer implements the Connect ChatService (#592, ADR-0062): the Butler
// planning chat's thread CRUD plus the streaming exchange. GM-only posture:
// the web tier has a single principal today — the operator (ADR-0039/0055
// interim), who IS the GM — so the auth stack is the gate, exactly as the
// SessionService search RPCs (#591) document. When tenant_members lands
// (ADR-0002), the gm Member Role check slots in here.
//
// Every campaign_id on the wire is resolved against the session's tenant; an
// id outside it is CodeNotFound, never a permission hint.
type ChatServer struct {
	store  chatStore
	engine ChatEngine // nil until SetEngine: exchange reports CodeUnimplemented
	log    *slog.Logger

	// calls and voiceChannels back the Planning Call procedures (ADR-0074,
	// chat_planning_call.go); wired by SetPlanningCalls and SetVoiceChannels
	// after construction. Without calls (a web tier with no voice of its own)
	// a start is refused as voice_unavailable and GetPlanningCall reports
	// available=false; without voiceChannels a start that names a voice
	// channel is refused, because the channel cannot be checked.
	calls         PlanningCallControl
	voiceChannels VoiceChannelLister

	// assistant backs AppAssistantExchange (ADR-0080, chat_app_assistant.go);
	// wired by SetAppAssistant. admins is the optional PlatformAdminChecker
	// (SetPlatformAdmins) so Platform Admins can navigate/highlight Admin UI.
	assistant AppAssistantEngine
	admins    PlatformAdminChecker
}

// chatStore is the narrow store surface the handlers need; *storage.Store
// satisfies it.
type chatStore interface {
	GetCampaignInTenant(ctx context.Context, tenantID, id uuid.UUID) (storage.Campaign, error)
	ListPlanningThreads(ctx context.Context, campaignID uuid.UUID) ([]storage.PlanningThread, error)
	GetPlanningThread(ctx context.Context, campaignID, id uuid.UUID) (storage.PlanningThread, error)
	ListPlanningMessagesPage(ctx context.Context, campaignID, threadID uuid.UUID, p storage.PlanningMessagePage) ([]storage.PlanningMessage, error)
	CreatePlanningThread(ctx context.Context, campaignID uuid.UUID, title string) (storage.PlanningThread, error)
	RenamePlanningThread(ctx context.Context, campaignID, id uuid.UUID, title string) (storage.PlanningThread, error)
	DeletePlanningThread(ctx context.Context, campaignID, id uuid.UUID) error
	// The creator-scoped twins (ADR-0065). CreatePlanningThreadBy records who
	// started a thread; the other four are what a Campaign Guest's requests
	// run through, so a guest reads and changes only threads they started.
	CreatePlanningThreadBy(ctx context.Context, campaignID uuid.UUID, title string, createdBy uuid.UUID) (storage.PlanningThread, error)
	GetPlanningThreadBy(ctx context.Context, campaignID, id, createdBy uuid.UUID) (storage.PlanningThread, error)
	ListPlanningThreadsBy(ctx context.Context, campaignID, createdBy uuid.UUID) ([]storage.PlanningThread, error)
	RenamePlanningThreadBy(ctx context.Context, campaignID, id, createdBy uuid.UUID, title string) (storage.PlanningThread, error)
	DeletePlanningThreadBy(ctx context.Context, campaignID, id, createdBy uuid.UUID) error
	// GetCampaignGuest tells a thread a Campaign Guest started from a GM's own:
	// both record their creator, so a Planning Call start (ADR-0074) asks
	// whether that creator is a guest of the Campaign. storage.ErrNotFound when
	// they are not.
	GetCampaignGuest(ctx context.Context, campaignID, userID uuid.UUID) (storage.CampaignGuest, error)
}

// guestThreadOwner returns the user a Campaign Guest's thread access is
// confined to (ADR-0065), and false for a GM, who sees every thread of the
// Campaign — guests' included. A guest request with no user in its context
// cannot happen behind the policy; if it did, uuid.Nil owns no thread, so it
// would see nothing.
func guestThreadOwner(ctx context.Context) (uuid.UUID, bool) {
	if _, guest := auth.Guest(ctx); !guest {
		return uuid.Nil, false
	}
	u, _ := auth.CurrentUser(ctx)
	return u.ID, true
}

// ChatEngine is the exchange surface [planchat.Engine] provides; the seam a
// unit test fakes to drive the streaming handler without an LLM.
type ChatEngine interface {
	Exchange(ctx context.Context, tenantID uuid.UUID, campaign storage.Campaign, threadID uuid.UUID, text string, ev planchat.Events) (planchat.Result, error)
}

var _ managementv1connect.ChatServiceHandler = (*ChatServer)(nil)

// NewChatServer builds the ChatService over the store. The exchange engine is
// wired separately ([ChatServer.SetEngine]) so keyless test compositions can
// exercise the thread CRUD without an LLM stack.
func NewChatServer(store chatStore, log *slog.Logger) *ChatServer {
	if log == nil {
		log = slog.Default()
	}
	return &ChatServer{store: store, log: log}
}

// SetEngine wires the planning chat engine. Called once at boot; unwired,
// PlanningExchange reports CodeUnimplemented (the SetSearch posture).
func (s *ChatServer) SetEngine(engine ChatEngine) {
	s.engine = engine
}

// Handler builds the Connect HTTP handler for ChatService and returns its
// mount path + handler, mirroring (*CampaignServer).Handler.
func (s *ChatServer) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return managementv1connect.NewChatServiceHandler(s, opts...)
}

// maxThreadTitleRunes bounds a thread title on the wire.
const maxThreadTitleRunes = 200

// chatCampaign resolves and authorizes the request's campaign: parsed, then
// loaded WITHIN the session's tenant — an id in another tenant reads back as
// CodeNotFound (the storage scoping makes it invisible, never forbidden).
func (s *ChatServer) chatCampaign(ctx context.Context, rawCampaignID string) (storage.Campaign, *connect.Error) {
	tenantID, ok := auth.TenantID(ctx)
	if !ok {
		return storage.Campaign{}, connect.NewError(connect.CodeUnauthenticated, errors.New("no tenant in context"))
	}
	id, err := uuid.Parse(rawCampaignID)
	if err != nil {
		return storage.Campaign{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid campaign id"))
	}
	// The campaign id is client input. For a Campaign Guest the context's
	// Tenant is the HOST Tenant, so the tenant scope below would happily
	// resolve any of the host's other Campaigns: a guest may name their own
	// Campaign and nothing else (ADR-0065).
	if guestCampaignMismatch(ctx, id) {
		return storage.Campaign{}, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
	}
	c, err := s.store.GetCampaignInTenant(ctx, tenantID, id)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Campaign{}, connect.NewError(connect.CodeNotFound, errors.New("campaign not found"))
	}
	if err != nil {
		return storage.Campaign{}, internalErr(s.log, "chat: load campaign failed", err, "campaign_id", id)
	}
	return c, nil
}

// parseThreadID validates a thread id on the wire.
func parseThreadID(raw string) (uuid.UUID, *connect.Error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid thread id"))
	}
	return id, nil
}

// ListPlanningThreads returns the campaign's threads, most recently touched
// first.
func (s *ChatServer) ListPlanningThreads(
	ctx context.Context,
	req *connect.Request[managementv1.ListPlanningThreadsRequest],
) (*connect.Response[managementv1.ListPlanningThreadsResponse], error) {
	c, cerr := s.chatCampaign(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	var threads []storage.PlanningThread
	var err error
	if owner, guest := guestThreadOwner(ctx); guest {
		threads, err = s.store.ListPlanningThreadsBy(ctx, c.ID, owner)
	} else {
		threads, err = s.store.ListPlanningThreads(ctx, c.ID)
	}
	if err != nil {
		return nil, internalErr(s.log, "ListPlanningThreads: store list failed", err, "campaign_id", c.ID)
	}
	out := mapSlice(threads, toProtoPlanningThread)
	return connect.NewResponse(&managementv1.ListPlanningThreadsResponse{Threads: out}), nil
}

// GetPlanningThread returns one thread with a keyset-paginated window of its
// messages in seq ascending order (#831). Page 1 (empty page_token) returns
// the latest page_size messages; next_page_token loads older messages before
// the earliest returned seq.
func (s *ChatServer) GetPlanningThread(
	ctx context.Context,
	req *connect.Request[managementv1.GetPlanningThreadRequest],
) (*connect.Response[managementv1.GetPlanningThreadResponse], error) {
	pageSize, err := clampPageSize(req.Msg.GetPageSize(), defaultPlanningMessagesPageSize, maxPlanningMessagesPageSize)
	if err != nil {
		return nil, err
	}
	page := storage.PlanningMessagePage{Limit: pageSize + 1}
	if tok := strings.TrimSpace(req.Msg.GetPageToken()); tok != "" {
		beforeSeq, derr := decodeSeqCursor(tok)
		if derr != nil {
			return nil, derr
		}
		page.BeforeSeq = beforeSeq
	}

	c, cerr := s.chatCampaign(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	threadID, terr := parseThreadID(req.Msg.GetThreadId())
	if terr != nil {
		return nil, terr
	}
	thread, err := s.threadFor(ctx, c.ID, threadID)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("thread not found"))
	}
	if err != nil {
		return nil, internalErr(s.log, "GetPlanningThread: store get failed", err, "thread_id", threadID)
	}
	messages, err := s.store.ListPlanningMessagesPage(ctx, c.ID, threadID, page)
	if err != nil {
		return nil, internalErr(s.log, "GetPlanningThread: list messages failed", err, "thread_id", threadID)
	}
	var nextToken string
	if len(messages) > pageSize {
		// messages are ordered seq ASC; drop the oldest lookahead row(s) and
		// emit a cursor strictly before the earliest returned seq.
		messages = messages[len(messages)-pageSize:]
		nextToken = encodeSeqCursor(messages[0].Seq)
	}
	out := mapSlice(messages, toProtoPlanningMessage)
	return connect.NewResponse(&managementv1.GetPlanningThreadResponse{
		Thread:        toProtoPlanningThread(thread),
		Messages:      out,
		NextPageToken: nextToken,
	}), nil
}

// CreatePlanningThread creates an empty thread; title may be empty (the first
// exchange auto-fills it).
// threadFor loads a thread as the caller may see it: any thread of the
// Campaign for a GM, only one they started for a Campaign Guest. A thread that
// is not theirs is storage.ErrNotFound, like one that does not exist.
func (s *ChatServer) threadFor(ctx context.Context, campaignID, threadID uuid.UUID) (storage.PlanningThread, error) {
	if owner, guest := guestThreadOwner(ctx); guest {
		return s.store.GetPlanningThreadBy(ctx, campaignID, threadID, owner)
	}
	return s.store.GetPlanningThread(ctx, campaignID, threadID)
}

func (s *ChatServer) CreatePlanningThread(
	ctx context.Context,
	req *connect.Request[managementv1.CreatePlanningThreadRequest],
) (*connect.Response[managementv1.CreatePlanningThreadResponse], error) {
	c, cerr := s.chatCampaign(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	title := strings.TrimSpace(req.Msg.GetTitle())
	if utf8.RuneCountInString(title) > maxThreadTitleRunes {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("title is too long"))
	}
	// Every thread records who started it (ADR-0065) — a GM's too, so the
	// column means the same for every row written from here on.
	var thread storage.PlanningThread
	var err error
	if u, ok := auth.CurrentUser(ctx); ok {
		thread, err = s.store.CreatePlanningThreadBy(ctx, c.ID, title, u.ID)
	} else {
		thread, err = s.store.CreatePlanningThread(ctx, c.ID, title)
	}
	if err != nil {
		return nil, internalErr(s.log, "CreatePlanningThread: store create failed", err, "campaign_id", c.ID)
	}
	return connect.NewResponse(&managementv1.CreatePlanningThreadResponse{Thread: toProtoPlanningThread(thread)}), nil
}

// RenamePlanningThread sets a thread's title (required non-empty).
func (s *ChatServer) RenamePlanningThread(
	ctx context.Context,
	req *connect.Request[managementv1.RenamePlanningThreadRequest],
) (*connect.Response[managementv1.RenamePlanningThreadResponse], error) {
	c, cerr := s.chatCampaign(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	threadID, terr := parseThreadID(req.Msg.GetThreadId())
	if terr != nil {
		return nil, terr
	}
	title := strings.TrimSpace(req.Msg.GetTitle())
	if title == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("title must not be empty"))
	}
	if utf8.RuneCountInString(title) > maxThreadTitleRunes {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("title is too long"))
	}
	var thread storage.PlanningThread
	var err error
	if owner, guest := guestThreadOwner(ctx); guest {
		thread, err = s.store.RenamePlanningThreadBy(ctx, c.ID, threadID, owner, title)
	} else {
		thread, err = s.store.RenamePlanningThread(ctx, c.ID, threadID, title)
	}
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("thread not found"))
	}
	if err != nil {
		return nil, internalErr(s.log, "RenamePlanningThread: store rename failed", err, "thread_id", threadID)
	}
	return connect.NewResponse(&managementv1.RenamePlanningThreadResponse{Thread: toProtoPlanningThread(thread)}), nil
}

// DeletePlanningThread removes a thread and its messages.
func (s *ChatServer) DeletePlanningThread(
	ctx context.Context,
	req *connect.Request[managementv1.DeletePlanningThreadRequest],
) (*connect.Response[managementv1.DeletePlanningThreadResponse], error) {
	c, cerr := s.chatCampaign(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return nil, cerr
	}
	threadID, terr := parseThreadID(req.Msg.GetThreadId())
	if terr != nil {
		return nil, terr
	}
	// The thread a running Planning Call writes to cannot be deleted from
	// under it (ADR-0074): end the call first.
	if cerr := s.refuseThreadInCall(ctx, c.ID, threadID); cerr != nil {
		return nil, cerr
	}
	var err error
	if owner, guest := guestThreadOwner(ctx); guest {
		err = s.store.DeletePlanningThreadBy(ctx, c.ID, threadID, owner)
	} else {
		err = s.store.DeletePlanningThread(ctx, c.ID, threadID)
	}
	if errors.Is(err, storage.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("thread not found"))
	}
	if err != nil {
		return nil, internalErr(s.log, "DeletePlanningThread: store delete failed", err, "thread_id", threadID)
	}
	return connect.NewResponse(&managementv1.DeletePlanningThreadResponse{}), nil
}

// streamEvents adapts one exchange's engine events onto the server stream.
// Send errors (a gone client) propagate through Text and abort the exchange.
// A cancelled request fails Text before it sends: a write into a stopped
// stream can still land in a buffer and report success, and the engine needs
// the failure to stop spending and keep what was already shown.
type streamEvents struct {
	ctx    context.Context
	stream *connect.ServerStream[managementv1.PlanningExchangeResponse]
}

func (s streamEvents) Text(delta string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if delta == "" {
		return nil
	}
	return s.stream.Send(&managementv1.PlanningExchangeResponse{
		Frame: &managementv1.PlanningExchangeResponse_Text{
			Text: &managementv1.PlanningTextDelta{Delta: delta},
		},
	})
}

func (s streamEvents) Tool(name string, isErr bool) {
	// A tool-activity frame is advisory UI garnish: a send failure here is
	// ignored — the next Text send surfaces the dead stream and aborts.
	_ = s.stream.Send(&managementv1.PlanningExchangeResponse{
		Frame: &managementv1.PlanningExchangeResponse_Tool{
			Tool: &managementv1.PlanningToolActivity{ToolName: name, IsError: isErr},
		},
	})
}

// ThemeDraft implements [planchat.ThemeDraftSink], streaming a transient Theme
// Draft Card frame from the GM-only propose_theme tool (ADR-0076 §8). Drafts
// live only in the live browser chat session and are never persisted.
func (s streamEvents) ThemeDraft(draft themegen.Draft) {
	_ = s.stream.Send(&managementv1.PlanningExchangeResponse{
		Frame: &managementv1.PlanningExchangeResponse_ThemeDraft{
			ThemeDraft: toProtoThemeDraft(draft),
		},
	})
}

// PlanningExchange runs one chat exchange, streaming deltas and tool activity,
// closing with one done frame on success. See chatExchangeErr for the error
// vocabulary.
func (s *ChatServer) PlanningExchange(
	ctx context.Context,
	req *connect.Request[managementv1.PlanningExchangeRequest],
	stream *connect.ServerStream[managementv1.PlanningExchangeResponse],
) error {
	if s.engine == nil {
		return connect.NewError(connect.CodeUnimplemented, errors.New("planning chat is not enabled on this server"))
	}
	c, cerr := s.chatCampaign(ctx, req.Msg.GetCampaignId())
	if cerr != nil {
		return cerr
	}
	threadID, terr := parseThreadID(req.Msg.GetThreadId())
	if terr != nil {
		return terr
	}
	text := strings.TrimSpace(req.Msg.GetMessage())
	if text == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("message must not be empty"))
	}
	if utf8.RuneCountInString(text) > planchat.MaxMessageRunes {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("message is too long"))
	}
	tenantID, _ := auth.TenantID(ctx) // present: chatCampaign already required it

	// A Campaign Guest (ADR-0065) may only talk in a thread they started: the
	// engine loads the thread by campaign alone, and its history is the whole
	// earlier conversation. Checked here, before anything is persisted or spent.
	if _, guest := guestThreadOwner(ctx); guest {
		if _, err := s.threadFor(ctx, c.ID, threadID); err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return connect.NewError(connect.CodeNotFound, errors.New("thread not found"))
			}
			return internalErr(s.log, "PlanningExchange: load thread failed", err, "thread_id", threadID)
		}
	}
	// A typed exchange and a Planning Call's spoken ones would interleave their
	// rows in one thread (ADR-0074): while a call runs on this thread, it is
	// the only writer. After the guest check, so a guest learns nothing about a
	// thread that is not theirs.
	if cerr := s.refuseThreadInCall(ctx, c.ID, threadID); cerr != nil {
		return cerr
	}
	// planning.use reveals the wiki, secrets included — that is in the right's
	// definition. It does not reveal the spoken record: without
	// transcripts.read the exchange runs with no tool that reads it.
	if auth.GuestLacks(ctx, auth.RightTranscriptsRead) {
		ctx = planchat.WithoutTranscripts(ctx)
	}
	if auth.GuestLacks(ctx, auth.RightHighlightsRead) {
		ctx = planchat.WithoutHighlights(ctx)
	}
	// Scenes, direct campaign management, and AI Theme drafts are GM-only
	// (ADR-0062, ADR-0072, ADR-0076 §8, the guest gate): no guest exchange
	// carries direct write tools or propose_theme.
	if _, guest := auth.Guest(ctx); guest {
		ctx = planchat.WithoutScenes(ctx)
		ctx = planchat.WithoutManagement(ctx)
		ctx = planchat.WithoutThemeDrafts(ctx)
	}

	// The only guest-reachable paid procedure (guest_gate.go): a guest's
	// exchange holds the guest share of the Tenant's paid slots (#685).
	ctx = paidCtx(ctx)
	res, err := s.engine.Exchange(ctx, tenantID, c, threadID, text, streamEvents{ctx: ctx, stream: stream})
	if err != nil {
		// The client went away (Stop, closed tab): the engine has already kept
		// whatever streamed (ADR-0062 amendment 2026-11-26). Nobody reads this
		// error and nothing failed, so it is no fault to log — the sends that
		// failed after the cancel are expected, not a broken server.
		if errors.Is(err, planchat.ErrStopped) || ctx.Err() != nil {
			s.log.Info("PlanningExchange: stopped by the client",
				"thread_id", threadID, "kept_partial", res.AssistantMessage.ID != uuid.Nil)
			return connect.NewError(connect.CodeCanceled, errors.New("the exchange was stopped"))
		}
		return s.chatExchangeErr(threadID, err)
	}
	return stream.Send(&managementv1.PlanningExchangeResponse{
		Frame: &managementv1.PlanningExchangeResponse_Done{
			Done: &managementv1.PlanningExchangeDone{
				AssistantMessage: toProtoPlanningMessage(res.AssistantMessage),
				Thread:           toProtoPlanningThread(res.Thread),
			},
		},
	})
}

// chatExchangeSubject names what the GM asked this surface for in upstream
// rejections (the assistSubject discipline).
const chatExchangeSubject = "the planning chat"

// chatExchangeErr maps an exchange failure onto its Connect code:
//
//   - an exhausted ADR-0055 allowance is CodeResourceExhausted — the clear
//     in-chat refusal ADR-0062 requires, actionable (upgrade / next month);
//   - a refused platform-key entitlement is CodeFailedPrecondition (save a
//     key, ADR-0054);
//   - an unknown thread is CodeNotFound;
//   - a classified upstream rejection keeps its classification (shared with
//     the assist/maps surfaces);
//   - anything left is logged raw and returned as a static CodeUnavailable —
//     provider failures are the expected failure mode here, not an internal
//     fault, and a retry may succeed. It carries [reasonUnclassified], so the
//     web tells it apart from the classified provider rejections above (a
//     rejected key, a provider outage) and does not send the GM to the
//     provider settings for what may be a storage fault.
func (s *ChatServer) chatExchangeErr(threadID uuid.UUID, err error) *connect.Error {
	if ce, ok := paidRefusal(err); ok {
		return ce
	}
	switch {
	case errors.Is(err, llmbuild.ErrNoPlatformKeyEntitlement):
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("no LLM provider is available: save an API key in Configuration or choose a plan that includes usage"))
	case errors.Is(err, storage.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("thread not found"))
	}
	if cerr := upstreamErr("PlanningExchange", chatExchangeSubject, err); cerr != nil {
		return cerr
	}
	s.log.Error("PlanningExchange: exchange failed", "thread_id", threadID, "err", err)
	cerr := connect.NewError(connect.CodeUnavailable,
		errors.New("the planning chat is unavailable right now — try again in a moment"))
	cerr.Meta().Set(errorReasonHeader, reasonUnclassified)
	return cerr
}

// reasonUnclassified is the [errorReasonHeader] value on a planning-chat
// failure no rule above could name.
const reasonUnclassified = "unclassified"

// toProtoPlanningThread maps a storage thread onto the wire, its open-call
// mark included (ADR-0074).
func toProtoPlanningThread(t storage.PlanningThread) *managementv1.PlanningThread {
	return &managementv1.PlanningThread{
		Id:             t.ID.String(),
		CampaignId:     t.CampaignID.String(),
		Title:          t.Title,
		CreatedAt:      timestamppb.New(t.CreatedAt),
		UpdatedAt:      timestamppb.New(t.UpdatedAt),
		OpenCallSpeech: t.OpenCallSpeech,
	}
}

// toProtoPlanningMessage maps a storage message onto the wire.
func toProtoPlanningMessage(m storage.PlanningMessage) *managementv1.PlanningMessage {
	return &managementv1.PlanningMessage{
		Id:        m.ID.String(),
		Role:      m.Role,
		Content:   m.Content,
		CreatedAt: timestamppb.New(m.CreatedAt),
	}
}
