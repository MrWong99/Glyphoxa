package rpc_test

// SessionService and the Stand-in (ADR-0066): the GM switches a Stand-in on or
// off in the live Voice Session, and GetSession reports which are active.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestSetStandIn_TogglesTheLiveSession: the handler forwards the ctx tenant and
// the canonical Character id, and answers with the resulting active set.
func TestSetStandIn_TogglesTheLiveSession(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	character := uuid.New()
	mgr := &fakeSessionManager{active: true, tenantID: tenantID, current: storage.VoiceSession{ID: uuid.New(), Status: storage.VoiceSessionRunning}}
	client := newSessionClientWithTenant(t, mgr, activeStore(), tenantID)

	// An upper-case id is the same Character: the voice plane keys on the
	// canonical form.
	on, err := client.SetStandIn(context.Background(), connect.NewRequest(&managementv1.SetStandInRequest{
		CharacterId: strings.ToUpper(character.String()), Active: true,
	}))
	if err != nil {
		t.Fatalf("SetStandIn(on): %v", err)
	}
	if got := on.Msg.GetStandinCharacterIds(); len(got) != 1 || got[0] != character.String() {
		t.Errorf("active set = %v, want [%s]", got, character)
	}
	if c := mgr.standInCalls[0]; c.tenantID != tenantID || c.characterID != character.String() || !c.active {
		t.Errorf("manager saw %+v, want the ctx tenant and the canonical id", c)
	}

	off, err := client.SetStandIn(context.Background(), connect.NewRequest(&managementv1.SetStandInRequest{
		CharacterId: character.String(), Active: false,
	}))
	if err != nil {
		t.Fatalf("SetStandIn(off): %v", err)
	}
	if got := off.Msg.GetStandinCharacterIds(); len(got) != 0 {
		t.Errorf("active set after off = %v, want empty", got)
	}
}

// TestSetStandIn_Refusals: every refusal reaches the web as its own code and,
// where the GM can act on it, a machine-readable reason. Wrapped sentinels map
// the same way.
func TestSetStandIn_Refusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{session.ErrCharacterNotInCampaign, connect.CodeNotFound, ""},
		{session.ErrStandInNoConsent, connect.CodeFailedPrecondition, "standin_no_consent"},
		{session.ErrStandInVoiceless, connect.CodeFailedPrecondition, "standin_voiceless"},
		{session.ErrStandInNoEntry, connect.CodeFailedPrecondition, "standin_no_entry"},
		{session.ErrStandInNameCollision, connect.CodeFailedPrecondition, "standin_name_collision"},
		{session.ErrStandInNoticeFailed, connect.CodeFailedPrecondition, "standin_notice_failed"},
		{fmt.Errorf("activate: %w", session.ErrStandInNoConsent), connect.CodeFailedPrecondition, "standin_no_consent"},
		{session.ErrNoActiveSession, connect.CodeFailedPrecondition, "no_active_session"},
		{session.ErrControlPending, connect.CodeUnavailable, ""},
		{session.ErrSplitMode, connect.CodeFailedPrecondition, ""},
		{errors.New("session: record stand-in: connection reset"), connect.CodeInternal, ""},
	}
	for _, tc := range cases {
		mgr := &fakeSessionManager{active: true, standInErr: tc.err}
		client := newSessionClient(t, mgr, activeStore())
		_, err := client.SetStandIn(context.Background(), connect.NewRequest(&managementv1.SetStandInRequest{
			CharacterId: uuid.NewString(), Active: true,
		}))
		if connect.CodeOf(err) != tc.code {
			t.Errorf("%v: code = %v, want %v", tc.err, connect.CodeOf(err), tc.code)
		}
		if got := errorReason(err); got != tc.reason {
			t.Errorf("%v: reason = %q, want %q", tc.err, got, tc.reason)
		}
		var ce *connect.Error
		if errors.As(err, &ce) && strings.Contains(ce.Message(), "connection reset") {
			t.Errorf("%v: an internal failure leaked to the client: %q", tc.err, ce.Message())
		}
	}

	// An id that is no UUID names no Character, session or not.
	mgr := &fakeSessionManager{active: true}
	client := newSessionClient(t, mgr, activeStore())
	_, err := client.SetStandIn(context.Background(), connect.NewRequest(&managementv1.SetStandInRequest{CharacterId: "kira", Active: true}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("non-uuid id: code = %v, want NotFound", connect.CodeOf(err))
	}
	if len(mgr.standInCalls) != 0 {
		t.Error("an unparsable id reached the manager")
	}
}

// TestGetSession_ReportsActiveStandIns: the reload truth for the Stand-ins
// section is the session's read model in the database — the same read whether
// this process hosts the voice loop or a worker does, so the manager is never
// asked. A failed read reports none rather than failing the screen.
func TestGetSession_ReportsActiveStandIns(t *testing.T) {
	t.Parallel()
	sessionID := uuid.New()
	a, b := uuid.New(), uuid.New()
	mgr := &fakeSessionManager{active: true, current: storage.VoiceSession{ID: sessionID, Status: storage.VoiceSessionRunning}}
	store := activeStore()
	store.standInIDs = map[uuid.UUID][]uuid.UUID{sessionID: {a, b}, uuid.New(): {uuid.New()}}
	client := newSessionClient(t, mgr, store)

	resp, err := client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	got := resp.Msg.GetStandinCharacterIds()
	if len(got) != 2 || got[0] != a.String() || got[1] != b.String() {
		t.Errorf("standin_character_ids = %v, want this session's [%s %s]", got, a, b)
	}
	if len(mgr.standInCalls) != 0 {
		t.Error("GetSession asked the manager for the stand-in set")
	}

	store.standInIDsErr = errors.New("db down")
	resp, err = client.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession with a failed stand-in read: %v", err)
	}
	if !resp.Msg.GetActive() || len(resp.Msg.GetStandinCharacterIds()) != 0 {
		t.Errorf("failed read: active=%v ids=%v, want the live session with no stand-ins", resp.Msg.GetActive(), resp.Msg.GetStandinCharacterIds())
	}

	// Idle: no session, no stand-ins.
	idle := newSessionClient(t, &fakeSessionManager{}, store)
	resp, err = idle.GetSession(context.Background(), connect.NewRequest(&managementv1.GetSessionRequest{}))
	if err != nil {
		t.Fatalf("GetSession (idle): %v", err)
	}
	if len(resp.Msg.GetStandinCharacterIds()) != 0 {
		t.Errorf("idle standin_character_ids = %v", resp.Msg.GetStandinCharacterIds())
	}
}
