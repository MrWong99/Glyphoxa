//go:build integration

// The ADR-0066 rails end to end: the CampaignService handlers against a real
// *storage.Store (testcontainers Postgres). The unit tests pin what each
// handler asks of storage; these pin that handler and storage together really
// keep one player's Character, Profile and journal out of another's reach.
// Tag-isolated behind `integration`; reuses startPostgres/seedStoreTenant from
// campaign_integration_test.go.

package rpc_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestOwnCharacterRails_Integration(t *testing.T) {
	dsn := startPostgres(t)
	store, tenantID, campaignID := seedStoreTenant(t, dsn)
	srv := rpc.NewCampaignServer(store)
	bg := context.Background()
	pool, err := pgxpool.New(bg, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	// settle ages every Character past the own-save interval
	// (storage.OwnCharacterMinInterval), so the next own save is not refused
	// as too soon after the write before it.
	settle := func() {
		t.Helper()
		if _, err := pool.Exec(bg, `UPDATE character SET updated_at = now() - interval '1 minute'`); err != nil {
			t.Fatalf("age characters: %v", err)
		}
	}

	const (
		kiraPlayer  = "111111111111111111"
		borinPlayer = "222222222222222222"
		newPlayer   = "333333333333333333"
	)
	gm := auth.WithTenant(auth.WithUser(bg, storage.User{ID: uuid.New(), DiscordUserID: "999999999999999999"}), tenantID)
	guest := func(snowflake string, rights ...auth.GuestRight) context.Context {
		ctx := auth.WithTenant(auth.WithUser(bg, storage.User{ID: uuid.New(), DiscordUserID: snowflake}), tenantID)
		return auth.WithGuest(ctx, auth.GuestScope{CampaignID: campaignID, Rights: auth.NewRightSet(rights...)})
	}

	create := func(name, snowflake string) *managementv1.Character {
		t.Helper()
		resp, err := srv.CreateCharacter(gm, connect.NewRequest(&managementv1.CreateCharacterRequest{Name: name, DiscordUserId: snowflake}))
		if err != nil {
			t.Fatalf("CreateCharacter(%s): %v", name, err)
		}
		return resp.Msg.GetCharacter()
	}
	kira := create("Kira", kiraPlayer)
	borin := create("Borin", borinPlayer)
	if kira.GetNodeId() == "" || borin.GetNodeId() == "" {
		t.Fatalf("created Characters carry no node_id: %q / %q", kira.GetNodeId(), borin.GetNodeId())
	}

	// A save right after the last write to the Character is refused as too soon.
	if _, err := srv.UpdateMyCharacter(guest(kiraPlayer), connect.NewRequest(&managementv1.UpdateMyCharacterRequest{Name: "Kira"})); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("save right after creation: err = %v, want ResourceExhausted", err)
	}

	// --- Two guests, no rights: each save lands on the caller's own Character.
	settle()
	if _, err := srv.UpdateMyCharacter(guest(kiraPlayer), connect.NewRequest(&managementv1.UpdateMyCharacterRequest{
		Name: "Kira", Aliases: []string{"Stormy"}, Profile: "Kira is reckless.",
	})); err != nil {
		t.Fatalf("UpdateMyCharacter(kira): %v", err)
	}
	theirs, err := srv.GetMyCharacter(guest(borinPlayer), connect.NewRequest(&managementv1.GetMyCharacterRequest{}))
	if err != nil {
		t.Fatalf("GetMyCharacter(borin): %v", err)
	}
	if c := theirs.Msg.GetCharacter(); c.GetId() != borin.GetId() || c.GetName() != "Borin" || c.GetProfile() != "" || len(c.GetAliases()) != 0 {
		t.Errorf("Borin after Kira's save = %+v, want him untouched", c)
	}
	// Borin's player cannot take Kira's name or alias.
	for _, name := range []string{"kira", " STORMY "} {
		settle()
		_, err := srv.UpdateMyCharacter(guest(borinPlayer), connect.NewRequest(&managementv1.UpdateMyCharacterRequest{Name: name}))
		if connect.CodeOf(err) != connect.CodeAlreadyExists {
			t.Errorf("renaming Borin to %q: err = %v, want AlreadyExists", name, err)
		}
	}
	// A guest with no Character has nothing to read or change.
	none, err := srv.GetMyCharacter(guest(newPlayer), connect.NewRequest(&managementv1.GetMyCharacterRequest{}))
	if err != nil || none.Msg.GetCharacter() != nil {
		t.Errorf("GetMyCharacter(no character) = %+v, %v; want empty", none.Msg.GetCharacter(), err)
	}

	// --- A guest with wiki.edit cannot change or delete a linked entry.
	editor := guest(borinPlayer, auth.RightWikiRead, auth.RightWikiEdit)
	if _, err := srv.UpdateNode(editor, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: kira.GetNodeId(), Name: "Kira the Liar", Body: "Rewritten by another player.", GmPrivate: true,
	})); err != nil {
		t.Fatalf("guest UpdateNode on a linked entry: %v", err)
	}
	kiraNode := func() *managementv1.Node {
		t.Helper()
		list, err := srv.ListNodes(gm, connect.NewRequest(&managementv1.ListNodesRequest{}))
		if err != nil {
			t.Fatalf("ListNodes: %v", err)
		}
		for _, n := range list.Msg.GetNodes() {
			if n.GetId() == kira.GetNodeId() {
				return n
			}
		}
		t.Fatal("Kira's entry is gone")
		return nil
	}
	if n := kiraNode(); n.GetName() != "Kira" || n.GetBody() != "Kira is reckless." || n.GetGmPrivate() || n.GetCharacterId() != kira.GetId() {
		t.Errorf("linked entry after a guest's edit = name %q body %q private %v character %q; want it unchanged",
			n.GetName(), n.GetBody(), n.GetGmPrivate(), n.GetCharacterId())
	}
	// ADR-0066 amendment (#746): non-bound guest cannot add/edit/delete Aspects;
	// bound player and GM can.
	if _, err := srv.UpdateNode(editor, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: kira.GetNodeId(), Name: "Kira",
		Aspects: []*managementv1.NodeAspect{{Key: "Steer", Value: "Whisper nonsense"}},
	})); err != nil {
		t.Fatalf("guest UpdateNode aspect add on a linked entry: %v", err)
	}
	if got := kiraNode().GetAspects(); len(got) != 0 {
		t.Errorf("aspects after non-bound guest add = %v, want empty", got)
	}
	kiraEditor := guest(kiraPlayer, auth.RightWikiRead, auth.RightWikiEdit)
	if _, err := srv.UpdateNode(kiraEditor, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: kira.GetNodeId(), Name: "Kira the Bold", GmPrivate: true,
		Aspects: []*managementv1.NodeAspect{{Key: "Mood", Value: "Wary"}},
	})); err != nil {
		t.Fatalf("bound player UpdateNode on own linked entry: %v", err)
	}
	if n := kiraNode(); n.GetName() != "Kira" || n.GetGmPrivate() || len(n.GetAspects()) != 1 || n.GetAspects()[0].GetValue() != "Wary" {
		t.Errorf("after bound player's edit: name=%q private=%v aspects=%v; want name/visibility frozen and aspect saved",
			n.GetName(), n.GetGmPrivate(), n.GetAspects())
	}
	moodID := kiraNode().GetAspects()[0].GetId()
	if _, err := srv.UpdateNode(editor, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: kira.GetNodeId(), Name: "Kira",
		Aspects:        []*managementv1.NodeAspect{{Id: moodID, Key: "Mood", Value: "Hijacked"}},
		KnownAspectIds: []string{moodID},
	})); err != nil {
		t.Fatalf("guest UpdateNode aspect edit: %v", err)
	}
	if got := kiraNode().GetAspects(); len(got) != 1 || got[0].GetValue() != "Wary" {
		t.Errorf("aspects after non-bound guest edit = %v, want Wary untouched", got)
	}
	if _, err := srv.UpdateNode(editor, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: kira.GetNodeId(), Name: "Kira",
		KnownAspectIds: []string{moodID},
	})); err != nil {
		t.Fatalf("guest UpdateNode aspect delete: %v", err)
	}
	if got := kiraNode().GetAspects(); len(got) != 1 || got[0].GetValue() != "Wary" {
		t.Errorf("aspects after non-bound guest delete = %v, want Wary untouched", got)
	}
	if _, err := srv.DeleteNode(editor, connect.NewRequest(&managementv1.DeleteNodeRequest{Id: kira.GetNodeId()})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("guest DeleteNode on a linked entry: err = %v, want PermissionDenied", err)
	}
	// The GM may rename and hide it, but the body stays the player's.
	if _, err := srv.UpdateNode(gm, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: kira.GetNodeId(), Name: "Kira", Body: "The GM's rewrite.", GmPrivate: true,
	})); err != nil {
		t.Fatalf("GM UpdateNode on a linked entry: %v", err)
	}
	if n := kiraNode(); n.GetBody() != "Kira is reckless." || !n.GetGmPrivate() {
		t.Errorf("after the GM's edit: body %q private %v; want the Profile kept and the entry hidden", n.GetBody(), n.GetGmPrivate())
	}
	// The player still reads their own Profile from a now-private entry.
	own, err := srv.GetMyCharacter(guest(kiraPlayer), connect.NewRequest(&managementv1.GetMyCharacterRequest{}))
	if err != nil || own.Msg.GetCharacter().GetProfile() != "Kira is reckless." || !own.Msg.GetCharacter().GetHasEntry() {
		t.Errorf("own Profile behind a private entry = %+v, %v", own.Msg.GetCharacter(), err)
	}

	// --- Journal: a rebind hides the previous player's entries from the new one.
	kiraID := uuid.MustParse(kira.GetId())
	vs, err := store.CreateVoiceSession(bg, campaignID)
	if err != nil {
		t.Fatalf("CreateVoiceSession: %v", err)
	}
	if _, err := store.RecordCharacterJournal(bg, storage.NewCharacterJournal{
		CampaignID: campaignID, CharacterID: kiraID, VoiceSessionID: vs.ID, DiscordUserID: kiraPlayer,
		WasAt: "the docks", Wanted: "to find the smuggler", LastDid: "bribed a guard",
	}, nil); err != nil {
		t.Fatalf("RecordCharacterJournal: %v", err)
	}
	before, err := srv.GetMyCharacter(guest(kiraPlayer), connect.NewRequest(&managementv1.GetMyCharacterRequest{}))
	if err != nil || len(before.Msg.GetCharacter().GetJournal()) != 1 {
		t.Fatalf("own journal before the rebind = %+v, %v; want 1 entry", before.Msg.GetCharacter().GetJournal(), err)
	}
	entryID := before.Msg.GetCharacter().GetJournal()[0].GetId()
	// Borin's player cannot delete Kira's entry.
	if _, err := srv.DeleteMyJournalEntry(guest(borinPlayer), connect.NewRequest(&managementv1.DeleteMyJournalEntryRequest{Id: entryID})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("another player deleting the entry: err = %v, want NotFound", err)
	}

	if _, err := srv.UpdateCharacter(gm, connect.NewRequest(&managementv1.UpdateCharacterRequest{
		Id: kira.GetId(), Name: "Kira", Aliases: []string{"Stormy"}, DiscordUserId: newPlayer,
	})); err != nil {
		t.Fatalf("UpdateCharacter (rebind): %v", err)
	}
	after, err := srv.GetMyCharacter(guest(newPlayer), connect.NewRequest(&managementv1.GetMyCharacterRequest{}))
	if err != nil {
		t.Fatalf("GetMyCharacter(new player): %v", err)
	}
	if c := after.Msg.GetCharacter(); c.GetId() != kira.GetId() || len(c.GetJournal()) != 0 {
		t.Errorf("new player's view = %+v, want Kira with no journal from the previous player", c)
	}
	if _, err := srv.DeleteMyJournalEntry(guest(newPlayer), connect.NewRequest(&managementv1.DeleteMyJournalEntryRequest{Id: entryID})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("new player deleting the previous player's entry: err = %v, want NotFound", err)
	}
	// The previous player no longer plays a Character here.
	gone, err := srv.GetMyCharacter(guest(kiraPlayer), connect.NewRequest(&managementv1.GetMyCharacterRequest{}))
	if err != nil || gone.Msg.GetCharacter() != nil {
		t.Errorf("previous player's view = %+v, %v; want empty", gone.Msg.GetCharacter(), err)
	}
	// The GM still reviews it, and removes it.
	review, err := srv.ListCharacterJournal(gm, connect.NewRequest(&managementv1.ListCharacterJournalRequest{CharacterId: kira.GetId()}))
	if err != nil || len(review.Msg.GetEntries()) != 1 || review.Msg.GetEntries()[0].GetId() != entryID {
		t.Fatalf("GM journal review = %+v, %v; want the one entry", review.Msg.GetEntries(), err)
	}
	if _, err := srv.DeleteCharacterJournalEntry(gm, connect.NewRequest(&managementv1.DeleteCharacterJournalEntryRequest{Id: entryID})); err != nil {
		t.Errorf("GM DeleteCharacterJournalEntry: %v", err)
	}

	// --- Consent: the GM decides only for a player with no account.
	on := true
	resp, err := srv.SetCharacterStandIn(gm, connect.NewRequest(&managementv1.SetCharacterStandInRequest{Id: borin.GetId(), Consent: &on}))
	if err != nil {
		t.Fatalf("SetCharacterStandIn(accountless): %v", err)
	}
	if c := resp.Msg.GetCharacter(); !c.GetStandinConsent() || c.GetStandinConsentBy() != "gm" || !c.GetStandinAllowed() {
		t.Errorf("accountless consent = %+v, want on by gm and allowed", c)
	}
	// The player's own switch takes over and survives a save of the Character.
	mine, err := srv.SetMyStandInConsent(guest(borinPlayer), connect.NewRequest(&managementv1.SetMyStandInConsentRequest{Consent: true}))
	if err != nil || mine.Msg.GetCharacter().GetStandinConsentBy() != "player" {
		t.Fatalf("SetMyStandInConsent = %+v, %v; want by player", mine.Msg.GetCharacter(), err)
	}
}
