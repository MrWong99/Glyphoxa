package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
)

// SetScene switches the live Voice Session's Scene (ADR-0072).
func (s *SessionServer) SetScene(
	_ context.Context,
	_ *connect.Request[managementv1.SetSceneRequest],
) (*connect.Response[managementv1.SetSceneResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not yet"))
}
