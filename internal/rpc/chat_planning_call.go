package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
)

// The Planning Call procedures of ChatService (ADR-0074). Nothing is wired
// behind them yet, so each reports CodeUnimplemented — the posture of
// PlanningExchange without an engine.

// errPlanningCallUnimplemented is what every Planning Call procedure answers
// until its control is wired.
var errPlanningCallUnimplemented = errors.New("planning call is not available")

// GetPlanningCall reports the Tenant's Planning Call.
func (s *ChatServer) GetPlanningCall(
	context.Context, *connect.Request[managementv1.GetPlanningCallRequest],
) (*connect.Response[managementv1.GetPlanningCallResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errPlanningCallUnimplemented)
}

// StartPlanningCall starts a Planning Call on one planning thread.
func (s *ChatServer) StartPlanningCall(
	context.Context, *connect.Request[managementv1.StartPlanningCallRequest],
) (*connect.Response[managementv1.StartPlanningCallResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errPlanningCallUnimplemented)
}

// StopPlanningCall ends the Tenant's running Planning Call.
func (s *ChatServer) StopPlanningCall(
	context.Context, *connect.Request[managementv1.StopPlanningCallRequest],
) (*connect.Response[managementv1.StopPlanningCallResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errPlanningCallUnimplemented)
}
