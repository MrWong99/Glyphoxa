package auth

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is the Connect ADAPTER over the shared auth policy (policy.go,
// issue #446). It contains no auth decisions of its own: it maps the Connect
// transport — request headers, the procedure's public/read markers, connect
// error codes — onto [Policy.Evaluate], whose verdict it enforces. The plain
// net/http mounts get the same policy through middleware.go / mounts.go.

// NewPolicyInterceptor gates every Connect call with the shared [Policy]:
// session (who) → CSRF (anti-forgery, ADR-0016) → tenant (which tenant,
// ADR-0039), injecting the resolved operator ([CurrentUser]) and tenant
// ([TenantID]) into the request context.
//
// Unauthenticated requests are rejected with CodeUnauthenticated — INCLUDING
// reads, so the whole API is gated — EXCEPT procedures named in public, which
// are allowed through unauthenticated so they can self-handle the missing
// session (AuthService.GetCurrentUser returns CodeUnauthenticated itself, the
// SPA's 401 → /login probe). CSRF applies to state-changing calls only:
// NO_SIDE_EFFECTS reads (e.g. GetActiveCampaign / GetCurrentUser) mutate
// nothing, and the CSRF cookie is not guaranteed present before the first
// login. The tenant is [TenantOptional]: some Connect procedures are
// tenant-agnostic, so an operator with no bound tenant proceeds tenantless
// (logged) and each handler fails on its own terms — unlike the byte mounts
// (mounts.go), which declare [TenantRequired]. A tenant LOOKUP failure is
// CodeUnavailable on both (#661).
//
// It is a full [connect.Interceptor], not a UnaryInterceptorFunc: a
// UnaryInterceptorFunc's WrapStreamingHandler is a PASS-THROUGH, so mounting a
// server-streaming procedure (the #592 chat exchange is the first) on a
// unary-only stack would serve it with NO session, CSRF, or tenant check. The
// streaming wrap runs the identical policy evaluation on the stream's request
// headers; a Connect stream open is an HTTP POST, so the CSRF double-submit
// check applies to it exactly as to a unary mutation.
func NewPolicyInterceptor(p *Policy, public ...string) connect.Interceptor {
	publicSet := make(map[string]struct{}, len(public))
	for _, proc := range public {
		publicSet[proc] = struct{}{}
	}
	return policyInterceptor{p: p, public: publicSet}
}

// policyInterceptor is [NewPolicyInterceptor]'s value: one shared [Policy]
// evaluation mapped onto both Connect call shapes.
type policyInterceptor struct {
	p      *Policy
	public map[string]struct{}
}

// evaluate runs the shared policy for one procedure against its request
// headers, returning the verdict the two wraps enforce identically.
func (i policyInterceptor) evaluate(ctx context.Context, procedure string, header http.Header, idem connect.IdempotencyLevel) Verdict {
	_, isPublic := i.public[procedure]
	return i.p.Evaluate(ctx, InputFromHeader(header), Check{
		Public: isPublic,
		CSRF:   idem != connect.IdempotencyNoSideEffects,
		Tenant: TenantOptional,
		// The guest gate (ADR-0065): GM-only unless the procedure is in the
		// guest table. Looked up by procedure name, so every service mounted
		// on the stack is covered without declaring anything at the mount.
		Guest: GuestProcedurePosture(procedure),
		// The Rate Limit Class (ADR-0069), from the table that fails closed.
		Class: LimitFor(procedure, idem).Class,
	})
}

// WrapUnary implements [connect.Interceptor] for unary calls — the behavior
// every management RPC has always had.
func (i policyInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (resp connect.AnyResponse, err error) {
		spec := req.Spec()
		v := i.evaluate(ctx, spec.Procedure, req.Header(), spec.IdempotencyLevel)
		audited := i.p.audit != nil && auditedProcedure(spec.IdempotencyLevel)
		if v.Deny != DenyNone {
			if audited {
				i.p.audit.recordDenial(ctx, storage.AuditSourceWeb, spec.Procedure, v, req.Header(), req.Peer().Addr, audit.Targets(req.Any()))
			}
			return nil, denialError(v)
		}
		// The Campaign Scope (#692), extracted once here and validated once by
		// the rpc tier's Active Campaign resolver.
		scope, serr := campaignScopeFor(spec.Procedure, req.Any())
		if serr != nil {
			if audited {
				i.p.audit.recordDone(ctx, storage.AuditSourceWeb, spec.Procedure, connectOutcome(serr), v, scope,
					req.Header(), req.Peer().Addr, audit.Targets(req.Any()), 0)
			}
			return nil, serr
		}
		if scope != nil {
			ctx = WithCampaignScope(ctx, scope)
		}
		// The Plan Limits (ADR-0069 S3, quota.go): check + handler under the
		// Tenant's lock when the procedure counts against one (blob-only rows
		// are checked without it).
		// next is shared by every call: wrap a per-call copy, never next itself.
		call := next
		if row, ok := i.quotaRow(v, spec.Procedure, spec.IdempotencyLevel); ok {
			call = func(ctx context.Context, req connect.AnyRequest) (resp connect.AnyResponse, err error) {
				msg, _ := req.Any().(proto.Message)
				err = guardQuota(ctx, i.p.quota, row, v.Tenant, quotaAdd(row, msg, false), func() error {
					var herr error
					resp, herr = next(ctx, req)
					return herr
				})
				return resp, err
			}
		}
		if !audited {
			return call(v.Context(ctx), req)
		}
		callCtx, targetBag := withAuditTargets(v.Context(ctx))
		start := time.Now()
		defer func() {
			outcome := connectOutcome(err)
			rec := recover()
			if rec != nil {
				outcome = panicOutcome(rec)
			}
			targets := mergeAuditTargets(audit.Targets(req.Any()), targetBag)
			i.p.audit.recordDone(ctx, storage.AuditSourceWeb, spec.Procedure, outcome, v, scope,
				req.Header(), req.Peer().Addr, targets, time.Since(start))
			if rec != nil {
				panic(rec)
			}
		}()
		resp, err = call(callCtx, req)
		return resp, err
	}
}

// WrapStreamingClient implements [connect.Interceptor]. The policy gates the
// SERVER side; this process's outbound Connect clients (none today) pass
// through untouched.
func (i policyInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

// targetCapturingConn wraps a connect.StreamingHandlerConn to capture
// identifier targets via audit.Targets from the first successfully received
// request message (#750). No payload fields are retained.
type targetCapturingConn struct {
	connect.StreamingHandlerConn
	mu       sync.Mutex
	captured bool
	targets  map[string]string
}

func (c *targetCapturingConn) Receive(msg any) error {
	err := c.StreamingHandlerConn.Receive(msg)
	if err == nil {
		c.mu.Lock()
		if !c.captured {
			c.captured = true
			c.targets = audit.Targets(msg)
		}
		c.mu.Unlock()
	}
	return err
}

func (c *targetCapturingConn) capturedTargets() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.targets
}

// WrapStreamingHandler implements [connect.Interceptor]: the same policy
// evaluation as WrapUnary, on the stream's request headers, before the handler
// sees the stream.
func (i policyInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) (err error) {
		spec := conn.Spec()
		v := i.evaluate(ctx, spec.Procedure, conn.RequestHeader(), spec.IdempotencyLevel)
		audited := i.p.audit != nil && auditedProcedure(spec.IdempotencyLevel)
		if v.Deny != DenyNone {
			if audited {
				i.p.audit.recordDenial(ctx, storage.AuditSourceWeb, spec.Procedure, v, conn.RequestHeader(), conn.Peer().Addr, nil)
			}
			return denialError(v)
		}
		// The Plan Limits (ADR-0069 S3): a stream is checked, not locked.
		call := next
		if row, ok := i.quotaRow(v, spec.Procedure, spec.IdempotencyLevel); ok {
			call = func(ctx context.Context, conn connect.StreamingHandlerConn) error {
				if err := i.p.quota.Check(ctx, v.Tenant, quotaAdd(row, nil, true)); err != nil {
					return quotaError(v.Tenant, err)
				}
				return next(ctx, conn)
			}
		}
		if !audited {
			return call(v.Context(ctx), conn)
		}
		wrapped := &targetCapturingConn{StreamingHandlerConn: conn}
		start := time.Now()
		defer func() {
			outcome := connectOutcome(err)
			rec := recover()
			if rec != nil {
				outcome = panicOutcome(rec)
			}
			i.p.audit.recordDone(ctx, storage.AuditSourceWeb, spec.Procedure, outcome, v, nil,
				conn.RequestHeader(), conn.Peer().Addr, wrapped.capturedTargets(), time.Since(start))
			if rec != nil {
				panic(rec)
			}
		}()
		err = call(v.Context(ctx), wrapped)
		return err
	}
}

// connectCode maps a policy [Denial] onto the Connect transport — the
// interceptor-side mirror of middleware.go's [WriteDenial].
func connectCode(d Denial) connect.Code {
	switch d {
	case DenyCSRF, DenyGuest:
		return connect.CodePermissionDenied
	case DenyUnavailable:
		return connect.CodeUnavailable
	case DenyRateLimited:
		return connect.CodeResourceExhausted
	}
	return connect.CodeUnauthenticated
}

// denialError builds the connect error for a denied [Verdict]. A rate-limit
// refusal carries `Glyphoxa-Error-Reason: rate_limited` and Retry-After.
func denialError(v Verdict) *connect.Error {
	err := connect.NewError(connectCode(v.Deny), errors.New(v.Deny.Message()))
	if v.Deny == DenyRateLimited {
		err.Meta().Set(fieldcap.ReasonHeader, "rate_limited")
		err.Meta().Set("Retry-After", retryAfterSeconds(v.RetryAfter))
	}
	return err
}

// The three single-check interceptors below expose ONE policy check each —
// the Connect mirrors of middleware.go's RequireSession / RequireCSRF /
// RequireTenant. Production handlers never compose them by hand: [Policy.Stack]
// runs the full policy in one interceptor. They remain the exported seam for
// mounting an isolated check around a service in tests (e.g. proving a
// mutation is CSRF-gated without standing up the whole stack).

// NewAuthInterceptor enforces only the session check: the glyphoxa_session
// cookie must resolve to an operator, else CodeUnauthenticated — except for
// procedures named in public, which pass through unauthenticated so they can
// self-handle the missing session. A resolved operator rides the context
// ([CurrentUser]).
func NewAuthInterceptor(a Authenticator, public ...string) connect.UnaryInterceptorFunc {
	publicSet := make(map[string]struct{}, len(public))
	for _, proc := range public {
		publicSet[proc] = struct{}{}
	}
	p := NewPolicy(a, nil)
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			_, isPublic := publicSet[req.Spec().Procedure]
			u, hasUser, deny := p.evaluateSession(ctx, cookieValue(req.Header(), SessionCookieName), isPublic)
			if deny != DenyNone {
				return nil, denialError(Verdict{Deny: deny})
			}
			if hasUser {
				ctx = WithUser(ctx, u)
			}
			return next(ctx, req)
		}
	}
}

// NewCSRFInterceptor enforces only the double-submit CSRF check (ADR-0016) on
// state-changing calls; NO_SIDE_EFFECTS reads are exempt.
func NewCSRFInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			deny := evaluateCSRF(
				cookieValue(req.Header(), CSRFCookieName),
				req.Header().Get("X-CSRF-Token"),
				req.Spec().IdempotencyLevel != connect.IdempotencyNoSideEffects,
			)
			if deny != DenyNone {
				return nil, denialError(Verdict{Deny: deny})
			}
			return next(ctx, req)
		}
	}
}

// Stack is the Connect interceptor stack the web tier mounts on every
// management handler. Build it with [Policy.Stack] and apply it with
// [Stack.HandlerOptions]. Every service reuses the same Stack so the gate is
// identical across services.
type Stack struct {
	policy       *Policy
	interceptors []connect.Interceptor
}

// Stack assembles the Connect interceptor stack over this policy — the same
// policy instance the plain-mount table ([MustGuardMounts]) enforces, so the
// two transports cannot gate differently.
//
// Inside the policy interceptor sits the Field Cap check (ADR-0069,
// [fieldcap.NewInterceptor]): every request message of every service is held
// to the caps declared in the proto before a handler sees it. The policy is
// outermost, so an unauthenticated caller is refused before its message is
// walked, and an over-cap refusal is audited like any other handler outcome
// (invalid_argument).
func (p *Policy) Stack(public ...string) *Stack {
	return &Stack{policy: p, interceptors: []connect.Interceptor{
		NewPolicyInterceptor(p, public...),
		fieldcap.NewInterceptor(),
	}}
}

// MaxRequestBytes bounds one Connect request message on every service the
// stack guards by default. connect-go reads — and gzip-inflates — the whole
// request body BEFORE the policy interceptor runs, so this cap is what an
// UNAUTHENTICATED caller can make the web tier buffer per request: without it
// that is unbounded, and at the old one-size-fits-all 48 MiB it was still a
// cheap memory-exhaustion lever on every service. No request message outside
// CampaignService carries bytes, and 1 MiB is far above the largest text
// message any of them accepts. Over the cap, connect answers
// CodeResourceExhausted without buffering the body.
const MaxRequestBytes = 1 << 20

// MaxUploadRequestBytes is the read cap of the ONE service that takes image
// uploads over Connect (CampaignService: CreateMap / ReplaceMapImage /
// SetNodePortrait). The largest legitimate message is an image at the blob cap
// of 32 MiB (ADR-0048), which the SPA's JSON transport base64-inflates by 4/3
// to ~43 MiB; 48 MiB leaves headroom for the rest of the message. It is only
// reachable through [Stack.UploadHandler], which puts the session check in
// front of it.
const MaxUploadRequestBytes = 48 << 20

// MaxCampaignRequestBytes is the read cap of every CampaignService procedure
// that is not an upload ([Stack.UploadHandler]). It is above
// [MaxRequestBytes] because CampaignService carries the longest text fields
// (a Node body and its aspects): a request at its Field Caps, JSON-encoded
// with escapes, must still fit, or a valid request would be refused as
// oversized instead of reaching the Field Cap check that names the field.
//
// Sized by TestReadCaps_FitTheFieldCapWorstCase (cmd/glyphoxa), which fills
// every request to its caps with runes JSON.stringify escapes to six bytes:
// the largest, ApplyGeneratedKnowledge, is ~1.49 MiB (UpdateNode's body plus
// aspects alone pass 1 MiB), so 1 MiB is too small and 2 MiB leaves ~25%
// headroom. A client that escapes every non-ASCII rune as a surrogate pair
// (12 bytes) can exceed it at the caps; the SPA never does.
const MaxCampaignRequestBytes = 2 << 20

// MaxAudioRequestBytes is the read cap of short dictation audio uploads
// (VoiceService.TranscribeAudio, ADR-0077). The audio Field Cap is 2 MiB
// (2,097,152 bytes), which Connect's JSON transport base64-inflates by 4/3 to
// ~2.67 MiB; 3 MiB leaves headroom for the JSON envelope and metadata fields
// while staying far below the 48 MiB image-upload cap and avoiding the
// image-upload concurrency semaphore.
const MaxAudioRequestBytes = 3 << 20

// UploadBodyReadTimeout is how long an AUTHENTICATED upload may take to send
// its body — the 48 MiB Connect image upload and the 192 MiB bundle import. It
// is sized so a slow home uplink still finishes (192 MiB in 30 minutes needs
// under 1 Mbit/s). The web listener arms a short default body deadline on every
// request (web.DefaultBodyReadTimeout); this longer one REPLACES it only after
// the session check has passed ([Stack.UploadHandler], a [GuardedMount] with
// BodyReadTimeout set), so a caller without a valid session never gets more
// than the short default to hold a connection open.
const UploadBodyReadTimeout = 30 * time.Minute

// HandlerOptions returns the connect.HandlerOptions that install the stack on a
// generated handler, e.g. authServer.Handler(stack.HandlerOptions()...): the
// interceptor chain plus the [MaxRequestBytes] read cap. Production mounts use
// [Stack.Handler], which adds the hard stop on the raw body; the bare options
// remain for tests that mount a service in isolation.
func (s *Stack) HandlerOptions() []connect.HandlerOption {
	return s.handlerOptions(MaxRequestBytes)
}

// bodySlack is the room left above a message cap for what is body but not
// message: protocol envelopes and the like. A body exceeding cap+bodySlack
// cannot contain an acceptable message.
const bodySlack = 4 << 10

// Handler builds a guarded service's handler with the default
// [MaxRequestBytes] cap, e.g.
//
//	path, handler := stack.Handler(authServer.Handler)
//
// On top of [Stack.HandlerOptions] it stops READING an over-cap body.
// connect-go's own cap bounds what it BUFFERS, but having hit it connect
// drains the rest of the body to io.Discard to report its size — so an
// unauthenticated caller could still make the server pull an arbitrarily long
// stream through. http.MaxBytesHandler ends the read at the cap (and closes the
// connection); connect still answers CodeResourceExhausted.
func (s *Stack) Handler(build func(...connect.HandlerOption) (string, http.Handler)) (string, http.Handler) {
	path, h := build(s.handlerOptions(MaxRequestBytes)...)
	return path, http.MaxBytesHandler(h, MaxRequestBytes+bodySlack)
}

func (s *Stack) handlerOptions(readMax int) []connect.HandlerOption {
	return []connect.HandlerOption{
		connect.WithReadMaxBytes(readMax),
		connect.WithInterceptors(s.interceptors...),
	}
}

// UploadHandler builds the handler of the service that accepts image uploads
// and returns it ALREADY wrapped in the pre-body session check. build is the
// generated service's Handler method and uploadProcedures the procedures that
// carry an image, e.g.
//
//	path, handler := stack.UploadHandler(campaignSrv.Handler, createMapProc, ...)
//
// It is the only way to obtain the [MaxUploadRequestBytes] read cap: the
// large-cap options are not exported on their own, so the cap cannot be
// mounted without the check that makes it safe. Only the named upload
// procedures get it; every other procedure of the service reads at most
// [MaxCampaignRequestBytes] (ADR-0069 S2b). It panics without upload
// procedures.
//
// connect-go buffers the request before any interceptor runs, so the policy
// interceptor cannot stop an unauthenticated caller from making the server
// read 48 MiB. The wrapper therefore authenticates on the HEADERS alone, one
// layer out, and rejects a missing or invalid session before a single body
// byte is read. It is the session half of the policy only — the interceptor
// still runs the full gate (CSRF, tenant) on the decoded call — and the
// principal it resolves rides the request context so the interceptor does not
// authenticate the same token a second time. Only once the session has passed
// is an upload's body deadline extended to [UploadBodyReadTimeout].
//
// It denies EVERY sessionless request, so build must be a service with no
// public procedures (CampaignService has none; the two public probes live on
// AuthService). The denial is written in the caller's RPC protocol, with the
// same code and message the interceptor would have answered.
func (s *Stack) UploadHandler(build func(...connect.HandlerOption) (string, http.Handler), uploadProcedures ...string) (string, http.Handler) {
	if len(uploadProcedures) == 0 {
		panic("auth: UploadHandler needs the upload procedures: without them every procedure would read at the upload cap")
	}
	uploads := make(map[string]struct{}, len(uploadProcedures))
	for _, proc := range uploadProcedures {
		uploads[proc] = struct{}{}
	}
	// Built twice (ADR-0069 S2b): connect-go buffers and gzip-inflates up to
	// its read cap before any interceptor runs, so one build at the upload
	// cap would let every procedure buffer 48 MiB. The path (already
	// /api-stripped by web.APIMount) is the generated procedure name.
	path, small := build(s.handlerOptions(MaxCampaignRequestBytes)...)
	small = http.MaxBytesHandler(small, MaxCampaignRequestBytes+bodySlack)
	_, big := build(s.handlerOptions(MaxUploadRequestBytes)...)
	big = http.MaxBytesHandler(big, MaxUploadRequestBytes+bodySlack)
	// Uploads in flight hold a slot from the session check to the response:
	// the bound on what they buffer (ADR-0069 S2b).
	gate := limits.NewGate(UploadsPerActor, UploadsInFlight)
	errs := connect.NewErrorWriter()
	policy := s.policy
	if policy == nil {
		// A hand-built zero Stack has no authenticator: fail closed.
		policy = NewPolicy(nil, nil)
	}
	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := cookieValue(r.Header, SessionCookieName)
		u, _, deny := policy.evaluateSession(r.Context(), token, false)
		if deny != DenyNone {
			abandonBody(w, r)
			_ = errs.Write(w, r, denialError(Verdict{Deny: deny}))
			return
		}
		ctx := withVerifiedSession(r.Context(), token, u)
		// Only a POST is an upload: a cookie-only GET (SameSite=Lax lets a
		// cross-site navigation carry the session) goes to the small build,
		// which connect answers 405 without a draw or a Gate slot.
		if _, upload := uploads[r.URL.Path]; !upload || r.Method != http.MethodPost {
			small.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		// The actor's Rate Limit, drawn on the headers so a refused upload
		// is never read; the interceptor then skips the actor buckets.
		if v, limited := policy.limitActor(u, true, Check{CSRF: true, Class: LimitFor(r.URL.Path, connect.IdempotencyUnknown).Class}); limited {
			abandonBody(w, r)
			_ = errs.Write(w, r, denialError(v))
			return
		}
		ctx = withRateChecked(ctx, u)
		release, ok := gate.Acquire(gateKey(Verdict{User: u}))
		if !ok {
			policy.gateRefused(gateKindUpload)
			abandonBody(w, r)
			_ = errs.Write(w, r, uploadsBusyError())
			return
		}
		defer release()
		extendBodyDeadline(w, UploadBodyReadTimeout)
		big.ServeHTTP(w, r.WithContext(ctx))
	})
}

// AudioHandler builds the handler of a service with short dictation audio
// procedures (VoiceService.TranscribeAudio, ADR-0077) behind a pre-body
// header-only session check. Only the named audioProcedures receive
// [MaxAudioRequestBytes] (3 MiB); every other procedure on the service stays at
// [MaxRequestBytes] (1 MiB). Unlike [Stack.UploadHandler], dictation audio does
// NOT share the 48 MiB [UploadsInFlight] image-upload semaphore and keeps the
// listener's short default body read deadline.
func (s *Stack) AudioHandler(build func(...connect.HandlerOption) (string, http.Handler), audioProcedures ...string) (string, http.Handler) {
	if len(audioProcedures) == 0 {
		panic("auth: AudioHandler needs the audio procedures: without them every procedure would read at the audio cap")
	}
	audio := make(map[string]struct{}, len(audioProcedures))
	for _, proc := range audioProcedures {
		audio[proc] = struct{}{}
	}
	path, small := build(s.handlerOptions(MaxRequestBytes)...)
	small = http.MaxBytesHandler(small, MaxRequestBytes+bodySlack)
	_, medium := build(s.handlerOptions(MaxAudioRequestBytes)...)
	medium = http.MaxBytesHandler(medium, MaxAudioRequestBytes+bodySlack)
	errs := connect.NewErrorWriter()
	policy := s.policy
	if policy == nil {
		policy = NewPolicy(nil, nil)
	}
	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := cookieValue(r.Header, SessionCookieName)
		u, _, deny := policy.evaluateSession(r.Context(), token, false)
		if deny != DenyNone {
			abandonBody(w, r)
			_ = errs.Write(w, r, denialError(Verdict{Deny: deny}))
			return
		}
		ctx := withVerifiedSession(r.Context(), token, u)
		if _, isAudio := audio[r.URL.Path]; !isAudio || r.Method != http.MethodPost {
			small.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if v, limited := policy.limitActor(u, true, Check{CSRF: true, Class: LimitFor(r.URL.Path, connect.IdempotencyUnknown).Class}); limited {
			abandonBody(w, r)
			_ = errs.Write(w, r, denialError(v))
			return
		}
		ctx = withRateChecked(ctx, u)
		medium.ServeHTTP(w, r.WithContext(ctx))
	})
}

// abandonBody tells net/http not to wait for the rest of a request body the
// handler is refusing unread. Without it an HTTP/1.1 server tries to drain the
// unsent body after the handler returns so the connection can be reused — and
// a client that declared a large body and never sends it holds the connection
// until the read deadline. `Connection: close` makes the server answer and
// hang up. It is HTTP/1.1 only: on HTTP/2 a refused stream is simply reset,
// and closing the connection would kill its other streams.
func abandonBody(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 && r.ContentLength != 0 {
		w.Header().Set("Connection", "close")
	}
}

// extendBodyDeadline replaces the listener's default body read deadline with a
// longer one, for a request that has passed authentication. Best effort: a
// ResponseWriter that cannot set deadlines (a test recorder) is left alone.
func extendBodyDeadline(w http.ResponseWriter, d time.Duration) {
	if d > 0 {
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(d))
	}
}
