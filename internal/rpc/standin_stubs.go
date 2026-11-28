package rpc

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
)

// TEMPORARY (ADR-0066, #527): Unimplemented stubs for the ten procedures the
// proto gained, so the tree compiles while their handlers are written. The
// handler package deletes this file; nothing here may outlive that.

var errStandInUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("not implemented yet"))

func (s *CampaignServer) GetMyCharacter(context.Context, *connect.Request[managementv1.GetMyCharacterRequest]) (*connect.Response[managementv1.GetMyCharacterResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) UpdateMyCharacter(context.Context, *connect.Request[managementv1.UpdateMyCharacterRequest]) (*connect.Response[managementv1.UpdateMyCharacterResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) SetMyStandInConsent(context.Context, *connect.Request[managementv1.SetMyStandInConsentRequest]) (*connect.Response[managementv1.SetMyStandInConsentResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) DeleteMyJournalEntry(context.Context, *connect.Request[managementv1.DeleteMyJournalEntryRequest]) (*connect.Response[managementv1.DeleteMyJournalEntryResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) SetCharacterStandIn(context.Context, *connect.Request[managementv1.SetCharacterStandInRequest]) (*connect.Response[managementv1.SetCharacterStandInResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) SetCharacterProfile(context.Context, *connect.Request[managementv1.SetCharacterProfileRequest]) (*connect.Response[managementv1.SetCharacterProfileResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) SetCharacterNode(context.Context, *connect.Request[managementv1.SetCharacterNodeRequest]) (*connect.Response[managementv1.SetCharacterNodeResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) ListCharacterJournal(context.Context, *connect.Request[managementv1.ListCharacterJournalRequest]) (*connect.Response[managementv1.ListCharacterJournalResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *CampaignServer) DeleteCharacterJournalEntry(context.Context, *connect.Request[managementv1.DeleteCharacterJournalEntryRequest]) (*connect.Response[managementv1.DeleteCharacterJournalEntryResponse], error) {
	return nil, errStandInUnimplemented
}

func (s *SessionServer) SetStandIn(context.Context, *connect.Request[managementv1.SetStandInRequest]) (*connect.Response[managementv1.SetStandInResponse], error) {
	return nil, errStandInUnimplemented
}
