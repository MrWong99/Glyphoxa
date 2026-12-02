package fieldcap

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
)

// Metadata the interceptor sets on a refusal. The reason header is the one
// internal/rpc's refusals use, so the web keys every refusal sentence on one
// header (web/src/lib/connectError.ts).
const (
	ReasonHeader = "Glyphoxa-Error-Reason"
	FieldHeader  = "Glyphoxa-Error-Field"

	// ReasonFieldTooLong is a string or bytes value above its cap.
	ReasonFieldTooLong = "field_too_long"
	// ReasonTooManyItems is a list or map with more entries than its cap.
	ReasonTooManyItems = "too_many_items"
)

// NewInterceptor validates every request message a handler receives against
// its Field Caps (ADR-0069): the unary request before the handler runs, and
// each message a stream handler receives at its Receive. A violation answers
// CodeInvalidArgument with the reason and the field path in the metadata;
// the handler never sees the message. Client calls pass through.
func NewInterceptor() connect.Interceptor { return interceptor{} }

type interceptor struct{}

func (interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if req.Spec().IsClient {
			return next(ctx, req)
		}
		if err := check(req.Any()); err != nil {
			return nil, err
		}
		return next(ctx, req)
	}
}

func (interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		return next(ctx, cappedConn{conn})
	}
}

// cappedConn validates each received message.
type cappedConn struct {
	connect.StreamingHandlerConn
}

func (c cappedConn) Receive(msg any) error {
	if err := c.StreamingHandlerConn.Receive(msg); err != nil {
		return err
	}
	return check(msg)
}

// check validates msg when it is a proto message and maps a violation to the
// Connect refusal.
func check(msg any) error {
	m, ok := msg.(proto.Message)
	if !ok {
		return nil
	}
	err := Validate(m)
	var ce *Error
	if !errors.As(err, &ce) {
		return err
	}
	cerr := connect.NewError(connect.CodeInvalidArgument, ce)
	reason := ReasonFieldTooLong
	if ce.Kind == KindTooMany {
		reason = ReasonTooManyItems
	}
	cerr.Meta().Set(ReasonHeader, reason)
	cerr.Meta().Set(FieldHeader, ce.Field)
	return cerr
}
