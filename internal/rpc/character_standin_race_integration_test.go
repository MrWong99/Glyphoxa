//go:build integration

package rpc_test

import (
	"context"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The ownership rule of ADR-0066 against a real store, where it can go stale:
// consent and the Profile of a player with an account are that player's to
// give — judged on the binding the WRITE lands on, not on a Character the
// handler read a moment earlier.

// rebindingCharacters is the real store with one seam: after the handler's
// first read of a Character, afterRead runs — the concurrent request that
// commits between a handler's read and its write.
type rebindingCharacters struct {
	*storage.Store
	once      sync.Once
	afterRead func()
}

func (r *rebindingCharacters) GetCharacter(ctx context.Context, campaignID, id uuid.UUID) (storage.Character, error) {
	c, err := r.Store.GetCharacter(ctx, campaignID, id)
	r.once.Do(r.afterRead)
	return c, err
}

// raceWorld is a Campaign whose GM plays Kira themselves — until a rebind hands
// her to a player who has an account and has NOT consented.
type raceWorld struct {
	store    *storage.Store
	campaign uuid.UUID
	gm       context.Context
	kira     *managementv1.Character
	srv      *rpc.CampaignServer // the handlers, with the rebind racing every first read
}

const (
	raceGM     = "999999999999999999"
	racePlayer = "111111111111111111"
)

func newRaceWorld(t *testing.T) raceWorld {
	t.Helper()
	dsn := startPostgres(t)
	store, tenantID, campaignID := seedStoreTenant(t, dsn)
	bg := context.Background()
	for _, snowflake := range []string{raceGM, racePlayer} {
		if _, err := store.UpsertUser(bg, storage.UpsertUserParams{DiscordUserID: snowflake, Name: "user-" + snowflake}); err != nil {
			t.Fatalf("UpsertUser: %v", err)
		}
	}
	w := raceWorld{
		store:    store,
		campaign: campaignID,
		gm:       auth.WithTenant(auth.WithUser(bg, storage.User{ID: uuid.New(), DiscordUserID: raceGM}), tenantID),
	}
	created, err := rpc.NewCampaignServer(store).CreateCharacter(w.gm,
		connect.NewRequest(&managementv1.CreateCharacterRequest{Name: "Kira", DiscordUserId: raceGM}))
	if err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}
	w.kira = created.Msg.GetCharacter()
	kiraID := uuid.MustParse(w.kira.GetId())

	racing := &rebindingCharacters{Store: store, afterRead: func() {
		if _, err := store.UpdateCharacter(bg, storage.CharacterUpdate{
			ID: kiraID, CampaignID: campaignID, Name: "Kira", DiscordUserID: racePlayer,
		}); err != nil {
			t.Errorf("the racing rebind: %v", err)
		}
	}}
	w.srv = rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Characters: racing})
	return w
}

// TestSetCharacterStandIn_RebindBetweenReadAndWrite_Integration: the GM's
// "yes" for the Character they play is the player's own consent. If the
// Character is handed to another player before that write lands, the write
// must not stamp THAT player's consent — they never gave it.
func TestSetCharacterStandIn_RebindBetweenReadAndWrite_Integration(t *testing.T) {
	w := newRaceWorld(t)
	on := true
	_, err := w.srv.SetCharacterStandIn(w.gm, connect.NewRequest(&managementv1.SetCharacterStandInRequest{
		Id: w.kira.GetId(), Consent: &on,
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "standin_consent_player_owned" {
		t.Errorf("consent written across a rebind: err = %v reason %q, want FailedPrecondition standin_consent_player_owned", err, errorReason(err))
	}
	got, err := w.store.GetCharacter(context.Background(), w.campaign, uuid.MustParse(w.kira.GetId()))
	if err != nil {
		t.Fatalf("GetCharacter: %v", err)
	}
	if got.DiscordUserID != racePlayer {
		t.Fatalf("seed: Kira is bound to %s, want the rebind to have landed", got.DiscordUserID)
	}
	if got.StandInConsent || got.StandInConsentBy != "" || got.StandInAllowed() {
		t.Errorf("Kira is now %s's, with consent=%v by=%q allowed=%v — a consent that player never gave",
			racePlayer, got.StandInConsent, got.StandInConsentBy, got.StandInAllowed())
	}
}

// TestSetCharacterProfile_RebindBetweenReadAndWrite_Integration: the same for
// the GM's proxy Profile write.
func TestSetCharacterProfile_RebindBetweenReadAndWrite_Integration(t *testing.T) {
	w := newRaceWorld(t)
	_, err := w.srv.SetCharacterProfile(w.gm, connect.NewRequest(&managementv1.SetCharacterProfileRequest{
		Id: w.kira.GetId(), Profile: "Written by the GM about their own Character.",
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "character_profile_player_owned" {
		t.Errorf("Profile written across a rebind: err = %v reason %q, want FailedPrecondition character_profile_player_owned", err, errorReason(err))
	}
	body, _, err := w.store.CharacterProfileBody(context.Background(), w.campaign, uuid.MustParse(w.kira.GetId()))
	if err != nil {
		t.Fatalf("CharacterProfileBody: %v", err)
	}
	if body != "" {
		t.Errorf("the new player's Profile = %q, want it empty: the GM wrote it in their name", body)
	}
}

// TestSetCharacterNode_PrivateEntryWithTextNeverReachesThePlayer_Integration:
// the GM's secret notes on a private entry must not become readable through
// the player's own "My character" page by linking the entry.
func TestSetCharacterNode_PrivateEntryWithTextNeverReachesThePlayer_Integration(t *testing.T) {
	dsn := startPostgres(t)
	store, tenantID, campaignID := seedStoreTenant(t, dsn)
	srv := rpc.NewCampaignServer(store)
	bg := context.Background()
	gm := auth.WithTenant(auth.WithUser(bg, storage.User{ID: uuid.New(), DiscordUserID: raceGM}), tenantID)
	guest := auth.WithGuest(
		auth.WithTenant(auth.WithUser(bg, storage.User{ID: uuid.New(), DiscordUserID: racePlayer}), tenantID),
		auth.GuestScope{CampaignID: campaignID, Rights: auth.NewRightSet()})

	const secretText = "Kira is secretly the lost heir; do not tell the player."
	secret, err := store.CreateNode(bg, storage.NewKGNode{
		CampaignID: campaignID, Type: storage.KGNodeCharacter, Name: "Kira", Body: secretText, GMPrivate: true,
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	created, err := srv.CreateCharacter(gm, connect.NewRequest(&managementv1.CreateCharacterRequest{Name: "Kira", DiscordUserId: racePlayer}))
	if err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}
	kira := created.Msg.GetCharacter()
	if kira.GetNodeId() != "" {
		t.Fatalf("seed: Kira was linked to %s, want unlinked (a same-named entry with text exists)", kira.GetNodeId())
	}

	_, err = srv.SetCharacterNode(gm, connect.NewRequest(&managementv1.SetCharacterNodeRequest{
		Id: kira.GetId(), NodeId: secret.ID.String(),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "character_node_private_text" {
		t.Errorf("linking the private entry: err = %v reason %q, want FailedPrecondition character_node_private_text", err, errorReason(err))
	}
	mine, err := srv.GetMyCharacter(guest, connect.NewRequest(&managementv1.GetMyCharacterRequest{}))
	if err != nil {
		t.Fatalf("GetMyCharacter: %v", err)
	}
	if got := mine.Msg.GetCharacter().GetProfile(); got != "" {
		t.Errorf("the player's My character shows %q — the GM's private text", got)
	}
}
