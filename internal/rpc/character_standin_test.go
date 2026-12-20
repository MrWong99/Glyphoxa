package rpc_test

// The GM side of ADR-0066 on CampaignService: the stand-in voice and consent,
// the proxy Profile write, the entry link, and the journal review. The rule
// under test in the consent and Profile matrices is the same: what belongs to a
// player with an account is the player's to give; the GM decides only for a
// player with no account, or for the Character the GM plays themselves.

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// gmSnowflake is the calling GM's Discord account in these tests.
const gmSnowflake = "42"

// gmWorld is one Campaign with three Characters: one whose player has an
// account, one whose player has none, and the one the GM plays.
type gmWorld struct {
	tenant      uuid.UUID
	campaign    storage.Campaign
	store       *fakeCharacterStore
	srv         *rpc.CampaignServer
	withAccount uuid.UUID
	accountless uuid.UUID
	own         uuid.UUID
}

func newGMWorld() gmWorld {
	tenant := uuid.New()
	w := gmWorld{
		tenant:      tenant,
		campaign:    storage.Campaign{ID: uuid.New(), TenantID: tenant, Name: "Saltmarsh", Language: "en"},
		store:       newFakeCharacterStore(),
		withAccount: uuid.New(), accountless: uuid.New(), own: uuid.New(),
	}
	w.store.campaign = w.campaign
	linked := func() uuid.NullUUID { return uuid.NullUUID{UUID: uuid.New(), Valid: true} }
	w.store.characters = []storage.Character{
		{ID: w.withAccount, CampaignID: w.campaign.ID, Name: "Kira", DiscordUserID: "500", PlayerHasAccount: true, NodeID: linked()},
		{ID: w.accountless, CampaignID: w.campaign.ID, Name: "Borin", DiscordUserID: "600", NodeID: linked()},
		{ID: w.own, CampaignID: w.campaign.ID, Name: "Vex", DiscordUserID: gmSnowflake, PlayerHasAccount: true, NodeID: linked()},
	}
	w.srv = rpc.NewCampaignServerWith(rpc.CampaignStores{Active: w.store, Characters: w.store})
	return w
}

func (w gmWorld) gm() context.Context {
	ctx := auth.WithUser(context.Background(), storage.User{ID: uuid.New(), DiscordUserID: gmSnowflake, Name: "GM Gil"})
	return auth.WithTenant(ctx, w.tenant)
}

func ptr[T any](v T) *T { return &v }

// TestSetCharacterStandIn_ConsentMatrix: the GM cannot switch consent ON for a
// player who has an account; they can for an accountless player (recorded as
// the GM's) and for their own Character (recorded as the player's). Switching
// it OFF is always allowed.
func TestSetCharacterStandIn_ConsentMatrix(t *testing.T) {
	t.Parallel()

	t.Run("on for a player with an account is refused", func(t *testing.T) {
		t.Parallel()
		w := newGMWorld()
		_, err := w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
			Id: w.withAccount.String(), Consent: ptr(true),
		}))
		if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "standin_consent_player_owned" {
			t.Fatalf("got %v reason %q, want FailedPrecondition standin_consent_player_owned", err, errorReason(err))
		}
		if len(w.store.standInUpdates) != 0 {
			t.Error("a refused consent reached storage")
		}
	})

	t.Run("on for an accountless player is the GM's consent", func(t *testing.T) {
		t.Parallel()
		w := newGMWorld()
		resp, err := w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
			Id: w.accountless.String(), Consent: ptr(true),
		}))
		if err != nil {
			t.Fatalf("SetCharacterStandIn: %v", err)
		}
		u := w.store.standInUpdates[0]
		if u.CampaignID != w.campaign.ID || u.Consent == nil || !*u.Consent || u.CallerDiscordUserID != gmSnowflake || u.Voice != nil {
			t.Errorf("stored update = %+v, want consent on as the calling GM, voice untouched", u)
		}
		c := resp.Msg.GetCharacter()
		if !c.GetStandinConsent() || c.GetStandinConsentBy() != "gm" || !c.GetStandinAllowed() || c.GetPlayerHasAccount() {
			t.Errorf("response = %+v, want consent on by gm and allowed", c)
		}
	})

	t.Run("on for the GM's own Character is the player's consent", func(t *testing.T) {
		t.Parallel()
		w := newGMWorld()
		resp, err := w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
			Id: w.own.String(), Consent: ptr(true),
		}))
		if err != nil {
			t.Fatalf("SetCharacterStandIn: %v", err)
		}
		if u := w.store.standInUpdates[0]; u.CallerDiscordUserID != gmSnowflake {
			t.Errorf("caller handed to storage = %q, want the GM's own snowflake %q", u.CallerDiscordUserID, gmSnowflake)
		}
		if c := resp.Msg.GetCharacter(); !c.GetIsOwn() || !c.GetStandinAllowed() || c.GetStandinConsentBy() != "player" {
			t.Errorf("response = %+v, want is_own and allowed", c)
		}
	})

	t.Run("off is always allowed", func(t *testing.T) {
		t.Parallel()
		w := newGMWorld()
		w.store.characters[0].StandInConsent = true
		w.store.characters[0].StandInConsentBy = storage.StandInConsentByPlayer
		resp, err := w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
			Id: w.withAccount.String(), Consent: ptr(false),
		}))
		if err != nil {
			t.Fatalf("SetCharacterStandIn(off): %v", err)
		}
		if u := w.store.standInUpdates[0]; u.Consent == nil || *u.Consent {
			t.Errorf("stored update = %+v, want consent off", u)
		}
		if resp.Msg.GetCharacter().GetStandinConsent() {
			t.Error("response still reports consent")
		}
	})
}

// TestSetCharacterStandIn_Voice: the voice is the GM's to pick for any
// Character, and saving it alone leaves consent exactly as it is.
func TestSetCharacterStandIn_Voice(t *testing.T) {
	t.Parallel()
	w := newGMWorld()
	resp, err := w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
		Id: w.withAccount.String(), Voice: ptr("voice-abc"),
	}))
	if err != nil {
		t.Fatalf("SetCharacterStandIn(voice): %v", err)
	}
	u := w.store.standInUpdates[0]
	if u.Consent != nil {
		t.Errorf("a voice-only save sent consent %v", *u.Consent)
	}
	if u.Voice == nil {
		t.Fatal("voice did not reach storage")
	}
	stored, err := storage.VoiceFromJSON(*u.Voice)
	if err != nil || stored.VoiceID != "voice-abc" || stored.ProviderID == "" {
		t.Errorf("stored voice = %+v (%v), want a full voice for voice-abc", stored, err)
	}
	if got := resp.Msg.GetCharacter().GetStandinVoice(); got != "voice-abc" {
		t.Errorf("response standin_voice = %q", got)
	}

	// Clearing it stores the empty voice.
	resp, err = w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
		Id: w.withAccount.String(), Voice: ptr(""),
	}))
	if err != nil {
		t.Fatalf("SetCharacterStandIn(clear voice): %v", err)
	}
	if got := resp.Msg.GetCharacter().GetStandinVoice(); got != "" {
		t.Errorf("cleared standin_voice = %q", got)
	}
}

func TestSetCharacterStandIn_UnknownCharacter(t *testing.T) {
	t.Parallel()
	w := newGMWorld()
	if _, err := w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
		Id: uuid.NewString(), Consent: ptr(false),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("unknown id: err = %v, want NotFound", err)
	}
	if _, err := w.srv.SetCharacterStandIn(w.gm(), connect.NewRequest(&managementv1.SetCharacterStandInRequest{
		Id: "nope",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("bad id: err = %v, want InvalidArgument", err)
	}
}

// TestSetCharacterProfile_Matrix: the same ownership rule for the Profile text;
// clearing it is always allowed.
func TestSetCharacterProfile_Matrix(t *testing.T) {
	t.Parallel()
	w := newGMWorld()
	w.store.profiles[w.withAccount] = "The player's own words."

	_, err := w.srv.SetCharacterProfile(w.gm(), connect.NewRequest(&managementv1.SetCharacterProfileRequest{
		Id: w.withAccount.String(), Profile: "The GM's words instead.",
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "character_profile_player_owned" {
		t.Fatalf("writing over an account holder's Profile: got %v reason %q", err, errorReason(err))
	}
	if w.store.profiles[w.withAccount] != "The player's own words." {
		t.Error("a refused Profile write changed the Profile")
	}

	for _, id := range []uuid.UUID{w.accountless, w.own} {
		if _, err := w.srv.SetCharacterProfile(w.gm(), connect.NewRequest(&managementv1.SetCharacterProfileRequest{
			Id: id.String(), Profile: "Written by the GM.",
		})); err != nil {
			t.Errorf("SetCharacterProfile(%s): %v", id, err)
		}
		if w.store.profiles[id] != "Written by the GM." {
			t.Errorf("profile of %s = %q", id, w.store.profiles[id])
		}
	}

	// Clearing is always allowed, including an account holder's.
	if _, err := w.srv.SetCharacterProfile(w.gm(), connect.NewRequest(&managementv1.SetCharacterProfileRequest{
		Id: w.withAccount.String(), Profile: "",
	})); err != nil {
		t.Fatalf("clearing a Profile: %v", err)
	}
	if w.store.profiles[w.withAccount] != "" {
		t.Error("the Profile was not cleared")
	}

	// The same 3000-rune cap as the player's own save.
	sets := w.store.profileSets
	if _, err := w.srv.SetCharacterProfile(w.gm(), connect.NewRequest(&managementv1.SetCharacterProfileRequest{
		Id: w.accountless.String(), Profile: strings.Repeat("ä", 3001),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("3001 runes: err = %v, want InvalidArgument", err)
	}
	if w.store.profileSets != sets {
		t.Error("an over-limit Profile reached storage")
	}

	// No entry to hold the text: the GM links one first.
	w.store.characters[1].NodeID = uuid.NullUUID{}
	_, err = w.srv.SetCharacterProfile(w.gm(), connect.NewRequest(&managementv1.SetCharacterProfileRequest{
		Id: w.accountless.String(), Profile: "x",
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || errorReason(err) != "character_no_entry" {
		t.Errorf("unlinked Character: got %v reason %q", err, errorReason(err))
	}
	if _, err := w.srv.SetCharacterProfile(w.gm(), connect.NewRequest(&managementv1.SetCharacterProfileRequest{
		Id: uuid.NewString(), Profile: "",
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("unknown id: err = %v, want NotFound", err)
	}
}

// TestSetCharacterNode: "" creates an entry, an id links that entry, and each
// storage refusal has its own reason.
func TestSetCharacterNode(t *testing.T) {
	t.Parallel()
	w := newGMWorld()
	node := uuid.New()

	resp, err := w.srv.SetCharacterNode(w.gm(), connect.NewRequest(&managementv1.SetCharacterNodeRequest{
		Id: w.accountless.String(), NodeId: node.String(),
	}))
	if err != nil {
		t.Fatalf("SetCharacterNode(link): %v", err)
	}
	if got := w.store.nodeLinks[0]; !got.Valid || got.UUID != node {
		t.Errorf("stored link = %+v, want %s", got, node)
	}
	if resp.Msg.GetCharacter().GetNodeId() != node.String() {
		t.Errorf("response node_id = %q", resp.Msg.GetCharacter().GetNodeId())
	}

	if _, err := w.srv.SetCharacterNode(w.gm(), connect.NewRequest(&managementv1.SetCharacterNodeRequest{
		Id: w.accountless.String(),
	})); err != nil {
		t.Fatalf("SetCharacterNode(create): %v", err)
	}
	if w.store.nodeLinks[1].Valid {
		t.Error(`an empty node_id must ask storage to create the entry`)
	}

	if _, err := w.srv.SetCharacterNode(w.gm(), connect.NewRequest(&managementv1.SetCharacterNodeRequest{
		Id: w.accountless.String(), NodeId: "nope",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("bad node id: err = %v, want InvalidArgument", err)
	}

	for _, tc := range []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{storage.ErrCharacterNodeUnlinkable, connect.CodeFailedPrecondition, "character_node_unlinkable"},
		{storage.ErrCharacterNodePrivateText, connect.CodeFailedPrecondition, "character_node_private_text"},
		{storage.ErrCharacterEntryNameTaken, connect.CodeFailedPrecondition, "character_entry_name_taken"},
		{storage.ErrNotFound, connect.CodeNotFound, ""},
	} {
		w.store.setNodeErr = tc.err
		_, err := w.srv.SetCharacterNode(w.gm(), connect.NewRequest(&managementv1.SetCharacterNodeRequest{
			Id: w.accountless.String(), NodeId: node.String(),
		}))
		if connect.CodeOf(err) != tc.code || errorReason(err) != tc.reason {
			t.Errorf("%v: got code %v reason %q, want %v %q", tc.err, connect.CodeOf(err), errorReason(err), tc.code, tc.reason)
		}
	}
}

// TestCharacterJournal_GMReview: the GM reads every snapshot of a Character's
// journal (the previous player's included) and deletes any entry of the
// Campaign.
func TestCharacterJournal_GMReview(t *testing.T) {
	t.Parallel()
	w := newGMWorld()
	a := storage.CharacterJournalEntry{ID: uuid.New(), CampaignID: w.campaign.ID, CharacterID: w.withAccount, DiscordUserID: "500", WasAt: "the docks"}
	b := storage.CharacterJournalEntry{ID: uuid.New(), CampaignID: w.campaign.ID, CharacterID: w.withAccount, DiscordUserID: "111", WasAt: "the tavern"}
	other := storage.CharacterJournalEntry{ID: uuid.New(), CampaignID: w.campaign.ID, CharacterID: w.accountless, DiscordUserID: "600", WasAt: "the mine"}
	w.store.journal = []storage.CharacterJournalEntry{a, b, other}

	list, err := w.srv.ListCharacterJournal(w.gm(), connect.NewRequest(&managementv1.ListCharacterJournalRequest{CharacterId: w.withAccount.String()}))
	if err != nil {
		t.Fatalf("ListCharacterJournal: %v", err)
	}
	if got := list.Msg.GetEntries(); len(got) != 2 || got[0].GetId() != a.ID.String() || got[1].GetId() != b.ID.String() {
		t.Fatalf("entries = %+v, want both snapshots of this Character", got)
	}
	if w.store.journalLimit != 50 || w.store.journalSpeaker != "" {
		t.Errorf("journal read limit=%d speaker=%q, want 50 and every speaker", w.store.journalLimit, w.store.journalSpeaker)
	}
	if _, err := w.srv.ListCharacterJournal(w.gm(), connect.NewRequest(&managementv1.ListCharacterJournalRequest{CharacterId: "nope"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("bad character id: err = %v, want InvalidArgument", err)
	}

	if _, err := w.srv.DeleteCharacterJournalEntry(w.gm(), connect.NewRequest(&managementv1.DeleteCharacterJournalEntryRequest{Id: b.ID.String()})); err != nil {
		t.Fatalf("DeleteCharacterJournalEntry: %v", err)
	}
	if len(w.store.journal) != 2 {
		t.Errorf("journal holds %d entries after the delete, want 2", len(w.store.journal))
	}
	if _, err := w.srv.DeleteCharacterJournalEntry(w.gm(), connect.NewRequest(&managementv1.DeleteCharacterJournalEntryRequest{Id: b.ID.String()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("deleting it again: err = %v, want NotFound", err)
	}
	if _, err := w.srv.DeleteCharacterJournalEntry(w.gm(), connect.NewRequest(&managementv1.DeleteCharacterJournalEntryRequest{Id: "nope"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("bad id: err = %v, want InvalidArgument", err)
	}
}

// TestCreateCharacter_ResponseCarriesNodeID: storage links an entry while
// creating the Character, and the response already names it — the Players
// panel needs no second read to show the link.
func TestCreateCharacter_ResponseCarriesNodeID(t *testing.T) {
	t.Parallel()
	w := newGMWorld()
	resp, err := w.srv.CreateCharacter(w.gm(), connect.NewRequest(&managementv1.CreateCharacterRequest{
		Name: "Aravel", DiscordUserId: "111111111111111111",
	}))
	if err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}
	created := w.store.characters[len(w.store.characters)-1]
	if got := resp.Msg.GetCharacter().GetNodeId(); got == "" || got != created.NodeID.UUID.String() {
		t.Errorf("response node_id = %q, want the stored link %s", got, created.NodeID.UUID)
	}
}

// TestListCharacters_CarriesStandInFields: every stand-in field of a Character
// reaches the wire, and is_own marks only the Character bound to the caller.
func TestListCharacters_CarriesStandInFields(t *testing.T) {
	t.Parallel()
	w := newGMWorld()
	w.store.characters[0].StandInConsent = true
	w.store.characters[0].StandInConsentBy = storage.StandInConsentByGM // stale: the player has since made an account
	w.store.characters[0].StandInVoice = voiceJSON(t, "voice-abc")
	w.store.characters[1].NodeID = uuid.NullUUID{}

	resp, err := w.srv.ListCharacters(w.gm(), connect.NewRequest(&managementv1.ListCharactersRequest{}))
	if err != nil {
		t.Fatalf("ListCharacters: %v", err)
	}
	got := resp.Msg.GetCharacters()
	if len(got) != 3 {
		t.Fatalf("characters = %d, want 3", len(got))
	}
	kira, borin, vex := got[0], got[1], got[2]
	if kira.GetNodeId() != w.store.characters[0].NodeID.UUID.String() || !kira.GetStandinConsent() ||
		kira.GetStandinConsentBy() != "gm" || kira.GetStandinVoice() != "voice-abc" || !kira.GetPlayerHasAccount() {
		t.Errorf("kira = %+v", kira)
	}
	if kira.GetStandinAllowed() {
		t.Error("the GM's consent for a player who now has an account must not read as allowed")
	}
	if kira.GetIsOwn() || borin.GetIsOwn() || !vex.GetIsOwn() {
		t.Errorf("is_own = %v/%v/%v, want only the GM's own Character", kira.GetIsOwn(), borin.GetIsOwn(), vex.GetIsOwn())
	}
	if borin.GetNodeId() != "" {
		t.Errorf("unlinked Character node_id = %q, want empty", borin.GetNodeId())
	}
}

// TestGuest_LinkedEntryIsProtected: a guest with wiki.edit edits the wiki, but
// a Player Character's entry is frozen for them — the handler asks storage to
// protect it on every guest update and refuses to delete it — while the GM
// keeps both.
func TestGuest_LinkedEntryIsProtected(t *testing.T) {
	t.Parallel()
	w := newHostWorld()
	nodes := newFakeKGNodeStore()
	nodes.fakeActive = w.active
	w.active.campaign = w.guestCampaign
	w.active.forUser = w.guestCampaign
	linked := storage.KGNode{
		ID: uuid.New(), CampaignID: w.guestCampaign.ID, Type: storage.KGNodeCharacter, Name: "Kira", Body: "Kira is reckless.",
		CharacterID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
	}
	plain := storage.KGNode{ID: uuid.New(), CampaignID: w.guestCampaign.ID, Type: storage.KGNodeLocation, Name: "The Docks"}
	nodes.nodes = []storage.KGNode{linked, plain}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: w.active, KGNodes: nodes, Secrets: secretsOf()})
	guest := asGuest(w.tenant, w.guestCampaign.ID, auth.RightWikiRead, auth.RightWikiEdit)

	if _, err := srv.UpdateNode(guest, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: linked.ID.String(), Name: "Kira the Liar", Body: "Rewritten by another player.", GmPrivate: true,
	})); err != nil {
		t.Fatalf("guest UpdateNode: %v", err)
	}
	if u := nodes.nodeUpdates[0]; !u.ProtectLinked {
		t.Error("a guest's update did not ask storage to protect a linked entry")
	}
	if _, err := srv.UpdateNode(asGM(w.tenant), connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: linked.ID.String(), Name: "Kira",
	})); err != nil {
		t.Fatalf("GM UpdateNode: %v", err)
	}
	if u := nodes.nodeUpdates[1]; u.ProtectLinked {
		t.Error("the GM's update must stay free to rename and hide a linked entry")
	}

	_, err := srv.DeleteNode(guest, connect.NewRequest(&managementv1.DeleteNodeRequest{Id: linked.ID.String()}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("guest deleting a linked entry: err = %v, want PermissionDenied", err)
	}
	if len(nodes.nodeDeletes) != 0 {
		t.Fatal("the refused delete reached storage")
	}
	if _, err := srv.DeleteNode(guest, connect.NewRequest(&managementv1.DeleteNodeRequest{Id: plain.ID.String()})); err != nil {
		t.Errorf("guest deleting an ordinary entry: %v", err)
	}
	if _, err := srv.DeleteNode(guest, connect.NewRequest(&managementv1.DeleteNodeRequest{Id: uuid.NewString()})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("guest deleting a missing entry: err = %v, want NotFound", err)
	}
	if _, err := srv.DeleteNode(asGM(w.tenant), connect.NewRequest(&managementv1.DeleteNodeRequest{Id: linked.ID.String()})); err != nil {
		t.Errorf("GM deleting a linked entry: %v", err)
	}
}

// TestGuest_LinkedEntryAspectsProtected covers ADR-0066 amendment (#746,
// Option (a)): only the GM and the bound player may add, edit, or delete
// Aspects on a linked Character Node; other guests (and guests without a
// Discord identity) cannot.
func TestGuest_LinkedEntryAspectsProtected(t *testing.T) {
	t.Parallel()
	const (
		kiraDiscord  = "111111111111111111"
		otherDiscord = "222222222222222222"
	)
	w := newHostWorld()
	nodes := newFakeKGNodeStore()
	nodes.fakeActive = w.active
	w.active.campaign = w.guestCampaign
	w.active.forUser = w.guestCampaign

	kiraCharID := uuid.New()
	initialAspect := storage.KGNodeAspect{ID: uuid.New(), Position: 0, Key: "Temper", Value: "Stubborn"}
	linked := storage.KGNode{
		ID: uuid.New(), CampaignID: w.guestCampaign.ID, Type: storage.KGNodeCharacter,
		Name: "Kira", Body: "Kira is reckless.",
		CharacterID: uuid.NullUUID{UUID: kiraCharID, Valid: true},
	}
	plain := storage.KGNode{ID: uuid.New(), CampaignID: w.guestCampaign.ID, Type: storage.KGNodeLocation, Name: "The Docks"}
	nodes.nodes = []storage.KGNode{linked, plain}
	nodes.aspects[linked.ID] = []storage.KGNodeAspect{initialAspect}
	nodes.characterOwners = map[uuid.UUID]string{kiraCharID: kiraDiscord}

	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: w.active, KGNodes: nodes, Secrets: secretsOf()})
	gm := asGM(w.tenant)
	boundPlayer := auth.WithUser(asGuest(w.tenant, w.guestCampaign.ID, auth.RightWikiRead, auth.RightWikiEdit), storage.User{DiscordUserID: kiraDiscord})
	otherGuest := auth.WithUser(asGuest(w.tenant, w.guestCampaign.ID, auth.RightWikiRead, auth.RightWikiEdit), storage.User{DiscordUserID: otherDiscord})
	noSnowflakeGuest := asGuest(w.tenant, w.guestCampaign.ID, auth.RightWikiRead, auth.RightWikiEdit)

	assertAspects := func(t *testing.T, got []*managementv1.NodeAspect, want []struct{ key, val string }) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("aspects count = %d, want %d (%v)", len(got), len(want), got)
		}
		for i := range want {
			if got[i].GetKey() != want[i].key || got[i].GetValue() != want[i].val {
				t.Errorf("aspect[%d] = (%q, %q), want (%q, %q)", i, got[i].GetKey(), got[i].GetValue(), want[i].key, want[i].val)
			}
		}
	}

	// Non-bound guest: add, edit, delete are all ignored on the linked node.
	for name, caller := range map[string]context.Context{"other guest": otherGuest, "no snowflake guest": noSnowflakeGuest} {
		t.Run(name+"/refused add edit delete", func(t *testing.T) {
			// Add
			resp, err := srv.UpdateNode(caller, connect.NewRequest(&managementv1.UpdateNodeRequest{
				Id: linked.ID.String(), Name: "Kira",
				Aspects: []*managementv1.NodeAspect{
					{Id: initialAspect.ID.String(), Key: "Temper", Value: "Stubborn"},
					{Key: "Note", Value: "Steered by someone else"},
				},
				KnownAspectIds: []string{initialAspect.ID.String()},
			}))
			if err != nil {
				t.Fatalf("UpdateNode add: %v", err)
			}
			assertAspects(t, resp.Msg.GetNode().GetAspects(), []struct{ key, val string }{{"Temper", "Stubborn"}})

			// Edit
			resp, err = srv.UpdateNode(caller, connect.NewRequest(&managementv1.UpdateNodeRequest{
				Id: linked.ID.String(), Name: "Kira",
				Aspects:        []*managementv1.NodeAspect{{Id: initialAspect.ID.String(), Key: "Temper", Value: "Hijacked"}},
				KnownAspectIds: []string{initialAspect.ID.String()},
			}))
			if err != nil {
				t.Fatalf("UpdateNode edit: %v", err)
			}
			assertAspects(t, resp.Msg.GetNode().GetAspects(), []struct{ key, val string }{{"Temper", "Stubborn"}})

			// Delete
			resp, err = srv.UpdateNode(caller, connect.NewRequest(&managementv1.UpdateNodeRequest{
				Id: linked.ID.String(), Name: "Kira",
				Aspects:        nil,
				KnownAspectIds: []string{initialAspect.ID.String()},
			}))
			if err != nil {
				t.Fatalf("UpdateNode delete: %v", err)
			}
			assertAspects(t, resp.Msg.GetNode().GetAspects(), []struct{ key, val string }{{"Temper", "Stubborn"}})
		})
	}

	// Handler passes caller DiscordUserID for guests and clears ProtectLinked for GM.
	lastUpdate := nodes.nodeUpdates[len(nodes.nodeUpdates)-1]
	if !lastUpdate.ProtectLinked {
		t.Error("guest UpdateNode did not set ProtectLinked")
	}

	// Non-bound guest can still edit Aspects on an unlinked node.
	plainResp, err := srv.UpdateNode(otherGuest, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: plain.ID.String(), Name: "The Docks",
		Aspects: []*managementv1.NodeAspect{{Key: "Smell", Value: "Brine"}},
	}))
	if err != nil {
		t.Fatalf("other guest UpdateNode on unlinked node: %v", err)
	}
	assertAspects(t, plainResp.Msg.GetNode().GetAspects(), []struct{ key, val string }{{"Smell", "Brine"}})

	// Bound player: add, edit, delete succeed (ProtectLinked remains true for name/body/visibility).
	resp, err := srv.UpdateNode(boundPlayer, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: linked.ID.String(), Name: "Kira",
		Aspects: []*managementv1.NodeAspect{
			{Id: initialAspect.ID.String(), Key: "Temper", Value: "Bold"},
			{Key: "Vow", Value: "Protect the harbor"},
		},
		KnownAspectIds: []string{initialAspect.ID.String()},
	}))
	if err != nil {
		t.Fatalf("bound player UpdateNode add+edit: %v", err)
	}
	u := nodes.nodeUpdates[len(nodes.nodeUpdates)-1]
	if !u.ProtectLinked || u.CallerDiscordUserID != kiraDiscord {
		t.Errorf("bound player UpdateNode flags = (ProtectLinked=%v, caller=%q), want (true, %q)",
			u.ProtectLinked, u.CallerDiscordUserID, kiraDiscord)
	}
	assertAspects(t, resp.Msg.GetNode().GetAspects(), []struct{ key, val string }{
		{"Temper", "Bold"}, {"Vow", "Protect the harbor"},
	})
	vowID := resp.Msg.GetNode().GetAspects()[1].GetId()
	resp, err = srv.UpdateNode(boundPlayer, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: linked.ID.String(), Name: "Kira",
		Aspects:        []*managementv1.NodeAspect{{Id: initialAspect.ID.String(), Key: "Temper", Value: "Bold"}},
		KnownAspectIds: []string{initialAspect.ID.String(), vowID},
	}))
	if err != nil {
		t.Fatalf("bound player UpdateNode delete: %v", err)
	}
	assertAspects(t, resp.Msg.GetNode().GetAspects(), []struct{ key, val string }{{"Temper", "Bold"}})

	// GM: add, edit, delete succeed with ProtectLinked=false and no caller Discord id.
	resp, err = srv.UpdateNode(gm, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: linked.ID.String(), Name: "Kira",
		Aspects: []*managementv1.NodeAspect{
			{Id: initialAspect.ID.String(), Key: "Temper", Value: "Reckless"},
			{Key: "Debt", Value: "Owes the Guild"},
		},
		KnownAspectIds: []string{initialAspect.ID.String()},
	}))
	if err != nil {
		t.Fatalf("GM UpdateNode add+edit: %v", err)
	}
	u = nodes.nodeUpdates[len(nodes.nodeUpdates)-1]
	if u.ProtectLinked || u.CallerDiscordUserID != "" {
		t.Errorf("GM UpdateNode flags = (ProtectLinked=%v, caller=%q), want (false, empty)",
			u.ProtectLinked, u.CallerDiscordUserID)
	}
	assertAspects(t, resp.Msg.GetNode().GetAspects(), []struct{ key, val string }{
		{"Temper", "Reckless"}, {"Debt", "Owes the Guild"},
	})
	debtID := resp.Msg.GetNode().GetAspects()[1].GetId()
	resp, err = srv.UpdateNode(gm, connect.NewRequest(&managementv1.UpdateNodeRequest{
		Id: linked.ID.String(), Name: "Kira",
		Aspects:        nil,
		KnownAspectIds: []string{initialAspect.ID.String(), debtID},
	}))
	if err != nil {
		t.Fatalf("GM UpdateNode delete: %v", err)
	}
	assertAspects(t, resp.Msg.GetNode().GetAspects(), nil)
}

// TestListNodes_CarriesCharacterID: the wiki learns which entry is a Player
// Character's (its body is then the Player Profile).
func TestListNodes_CarriesCharacterID(t *testing.T) {
	t.Parallel()
	nodes := newFakeKGNodeStore()
	nodes.campaign = storage.Campaign{ID: uuid.New()}
	character := uuid.New()
	nodes.nodes = []storage.KGNode{
		{ID: uuid.New(), Type: storage.KGNodeCharacter, Name: "Kira", Body: "Kira is reckless.", CharacterID: uuid.NullUUID{UUID: character, Valid: true}},
		{ID: uuid.New(), Type: storage.KGNodeLocation, Name: "The Docks"},
	}
	client := campaignClient(t, rpc.CampaignStores{Active: nodes, KGNodes: nodes})

	resp, err := client.ListNodes(context.Background(), connect.NewRequest(&managementv1.ListNodesRequest{}))
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	got := resp.Msg.GetNodes()
	if got[0].GetCharacterId() != character.String() || got[0].GetBody() != "Kira is reckless." {
		t.Errorf("linked entry = %+v, want its character_id and the Profile body for the GM", got[0])
	}
	if got[1].GetCharacterId() != "" {
		t.Errorf("ordinary entry character_id = %q, want empty", got[1].GetCharacterId())
	}
}

// TestListKnowledgeProposals_NamesTheJournalCharacter: a suggestion the Session
// Journal filed says whose journal it came from.
func TestListKnowledgeProposals_NamesTheJournalCharacter(t *testing.T) {
	t.Parallel()
	store := newFakeProposalStore()
	store.campaign = storage.Campaign{ID: uuid.New()}
	store.pendingProposals = []storage.KnowledgeProposal{
		{ID: uuid.New(), AuthoringAgentID: uuid.New(), JournalCharacterID: uuid.NullUUID{UUID: uuid.New(), Valid: true}, JournalCharacterName: "Kira"},
		{ID: uuid.New(), AuthoringAgentID: uuid.New()},
	}
	client := proposalClient(t, store)

	resp, err := client.ListKnowledgeProposals(context.Background(), connect.NewRequest(&managementv1.ListKnowledgeProposalsRequest{}))
	if err != nil {
		t.Fatalf("ListKnowledgeProposals: %v", err)
	}
	got := resp.Msg.GetProposals()
	if len(got) != 2 || got[0].GetJournalCharacterName() != "Kira" || got[1].GetJournalCharacterName() != "" {
		t.Errorf("journal_character_name = %q / %q, want Kira / empty", got[0].GetJournalCharacterName(), got[1].GetJournalCharacterName())
	}
}
