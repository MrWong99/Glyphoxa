//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The ADR-0066 rails that only hold if storage itself enforces them: a private
// entry's text never becomes a player's page, a Player Profile never drives a
// public search hit or an image prompt, and an entry the GM organised is not
// "pristine".

// TestSetCharacterNode_RefusesPrivateEntryWithText: the body of a linked entry
// is served to the player as their Profile whatever gm_private says, so the GM
// must not be able to link a PRIVATE entry that already carries text — that
// would hand a secret to the player it was hidden from. A private entry with no
// text, and a public one with text, stay linkable.
func TestSetCharacterNode_RefusesPrivateEntryWithText(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()

	secret, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Kira",
		Body: "Kira is secretly the lost heir; do not tell the player.", GMPrivate: true,
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	// A same-named entry with text exists, so the Character starts unlinked.
	kira := w.pc(t, "Kira", "111111111111111111")
	if kira.NodeID.Valid {
		t.Fatalf("seed: Kira was linked to %v, want unlinked", kira.NodeID.UUID)
	}

	if _, err := w.st.SetCharacterNode(ctx, w.campaign, kira.ID, valid(secret.ID)); !errors.Is(err, storage.ErrCharacterNodePrivateText) {
		t.Fatalf("linking a private entry with text: err = %v, want ErrCharacterNodePrivateText", err)
	}
	if n := w.mustNode(t, secret.ID); n.CharacterID.Valid {
		t.Error("the refused link was written anyway")
	}
	if body, linked, err := w.st.CharacterProfileBody(ctx, w.campaign, kira.ID); err != nil || linked || body != "" {
		t.Errorf("CharacterProfileBody = (%q, linked=%v, %v), want nothing: the secret must not be the player's Profile", body, linked, err)
	}

	// Private but empty: nothing to leak.
	empty, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Kira (hidden)", GMPrivate: true,
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if got, err := w.st.SetCharacterNode(ctx, w.campaign, kira.ID, valid(empty.ID)); err != nil || got.NodeID.UUID != empty.ID {
		t.Errorf("linking an EMPTY private entry = (%v, %v), want it linked", got.NodeID, err)
	}
	// Public with text: the GM hands it over (the link dialog says so).
	public, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Kira of the Vale", Body: "A ranger of the north.",
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if got, err := w.st.SetCharacterNode(ctx, w.campaign, kira.ID, valid(public.ID)); err != nil || got.NodeID.UUID != public.ID {
		t.Errorf("linking a PUBLIC entry with text = (%v, %v), want it linked", got.NodeID, err)
	}
}

// TestSetCharacterStandIn_ConsentRuleIsJudgedUnderTheLock: storage decides who
// may give consent from the row it locks, not from what a caller read earlier.
// So a write that arrives for a Character whose player has an account is
// refused unless the caller IS that player — whatever the caller believed when
// it looked.
func TestSetCharacterStandIn_ConsentRuleIsJudgedUnderTheLock(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const gm, player = "999999999999999999", "111111111111111111"
	w.account(t, gm)
	w.account(t, player)
	yes, no := true, false

	kira := w.pc(t, "Kira", player)
	update := storage.CharacterStandInUpdate{CampaignID: w.campaign, ID: kira.ID, Consent: &yes, CallerDiscordUserID: gm}

	// The GM (bound to nothing here) says yes for a player with an account.
	if _, err := w.st.SetCharacterStandIn(ctx, update); !errors.Is(err, storage.ErrStandInConsentPlayerOwned) {
		t.Fatalf("GM's yes for a player with an account: err = %v, want ErrStandInConsentPlayerOwned", err)
	}
	if got := w.get(t, kira.ID); got.StandInConsent || got.StandInConsentBy != "" || got.StandInAllowed() {
		t.Errorf("after the refusal: consent=%v by=%q, want untouched", got.StandInConsent, got.StandInConsentBy)
	}
	// No caller at all is nobody's own Character.
	update.CallerDiscordUserID = ""
	if _, err := w.st.SetCharacterStandIn(ctx, update); !errors.Is(err, storage.ErrStandInConsentPlayerOwned) {
		t.Errorf("an unknown caller's yes: err = %v, want ErrStandInConsentPlayerOwned", err)
	}

	// The caller plays the Character: it is the player's own consent.
	update.CallerDiscordUserID = player
	got, err := w.st.SetCharacterStandIn(ctx, update)
	if err != nil || !got.StandInConsent || got.StandInConsentBy != storage.StandInConsentByPlayer || !got.StandInAllowed() {
		t.Errorf("own Character = (consent=%v by=%q, %v), want on by the player", got.StandInConsent, got.StandInConsentBy, err)
	}

	// Off is anyone's to switch.
	got, err = w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: kira.ID, Consent: &no, CallerDiscordUserID: gm,
	})
	if err != nil || got.StandInConsent {
		t.Errorf("GM's no = (consent=%v, %v), want off", got.StandInConsent, err)
	}

	// No account: the GM decides, and it is recorded as the GM's.
	borin := w.pc(t, "Borin", "222222222222222222")
	got, err = w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: borin.ID, Consent: &yes, CallerDiscordUserID: gm,
	})
	if err != nil || got.StandInConsentBy != storage.StandInConsentByGM || !got.StandInAllowed() {
		t.Errorf("accountless = (by=%q allowed=%v, %v), want on by the GM", got.StandInConsentBy, got.StandInAllowed(), err)
	}
}

// TestSetCharacterStandIn_RefusedConsentWritesNoVoice: a refused save is refused
// whole — the voice riding in the same request is not half-applied.
func TestSetCharacterStandIn_RefusedConsentWritesNoVoice(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const player = "111111111111111111"
	w.account(t, player)
	kira := w.pc(t, "Kira", player)
	yes := true
	voice := json.RawMessage(`{"voice_id":"v1"}`)
	u := storage.CharacterStandInUpdate{
		CampaignID: w.campaign, ID: kira.ID, Voice: &voice, Consent: &yes, CallerDiscordUserID: "999999999999999999",
	}
	if _, err := w.st.SetCharacterStandIn(ctx, u); !errors.Is(err, storage.ErrStandInConsentPlayerOwned) {
		t.Fatalf("err = %v, want ErrStandInConsentPlayerOwned", err)
	}
	if got := w.get(t, kira.ID); string(got.StandInVoice) != "{}" {
		t.Errorf("voice after a refused save = %s, want it untouched", got.StandInVoice)
	}
}

// TestSetCharacterProfile_PlayerOwnedIsJudgedUnderTheLock: the same rule for
// the GM's proxy Profile write.
func TestSetCharacterProfile_PlayerOwnedIsJudgedUnderTheLock(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const gm, player = "999999999999999999", "111111111111111111"
	w.account(t, gm)
	w.account(t, player)
	kira := w.pc(t, "Kira", player)

	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, kira.ID, "Written by the GM.", gm); !errors.Is(err, storage.ErrCharacterProfilePlayerOwned) {
		t.Fatalf("GM writing an account holder's Profile: err = %v, want ErrCharacterProfilePlayerOwned", err)
	}
	if n := w.mustNode(t, kira.NodeID.UUID); n.Body != "" {
		t.Errorf("the refused Profile was written: %q", n.Body)
	}
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, kira.ID, "Mine.", player); err != nil {
		t.Errorf("the player's own proxy write: %v", err)
	}
	// Clearing is always allowed.
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, kira.ID, "", gm); err != nil {
		t.Errorf("GM clearing a Profile: %v", err)
	}
	if n := w.mustNode(t, kira.NodeID.UUID); n.Body != "" {
		t.Errorf("body after the clear = %q", n.Body)
	}
	borin := w.pc(t, "Borin", "222222222222222222")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, borin.ID, "Gruff.", gm); err != nil {
		t.Errorf("GM writing an accountless player's Profile: %v", err)
	}
}

// TestPublicSearch_NeverMatchesOnAPlayerProfile: blanking the body of a hit is
// not enough — a query that matches ONLY the Profile must not return the entry
// at all, or the hit itself tells an Agent "Aravel is the one afraid of water".
// The GM's search keeps matching on it; the entry's name and public Aspects
// keep matching in the public search.
func TestPublicSearch_NeverMatchesOnAPlayerProfile(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	view := w.st.PromptKG()

	c := w.pc(t, "Aravel", "111111111111111111")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, c.ID, "Secretly afraid of deep water.", ""); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	if err := w.st.ReplaceNodeAspects(ctx, w.campaign, c.NodeID.UUID, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{{Key: "Class", Value: "Ranger"}},
	}); err != nil {
		t.Fatalf("ReplaceNodeAspects: %v", err)
	}

	for _, q := range []string{"afraid water", "secretly"} {
		hits, err := view.SearchPublicNodes(ctx, w.campaign, q, 10)
		if err != nil {
			t.Fatalf("SearchPublicNodes(%q): %v", q, err)
		}
		if len(hits) != 0 {
			t.Errorf("prompt-facing search for %q returned %q: the Player Profile drove the hit", q, hits[0].Name)
		}
		hits, err = w.st.SearchPublicNodes(ctx, w.campaign, q, 10)
		if err != nil || len(hits) != 0 {
			t.Errorf("Store.SearchPublicNodes(%q) = (%d hits, %v), want none", q, len(hits), err)
		}
	}
	for _, q := range []string{"Aravel", "ranger"} {
		hits, err := view.SearchPublicNodes(ctx, w.campaign, q, 10)
		if err != nil || len(hits) != 1 || hits[0].ID != c.NodeID.UUID || hits[0].Body != "" {
			t.Errorf("prompt-facing search for %q = (%+v, %v), want the entry with a blank body", q, hits, err)
		}
	}
	gm, err := w.st.SearchNodes(ctx, w.campaign, "afraid water", 10)
	if err != nil || len(gm) != 1 || gm[0].Body == "" {
		t.Errorf("GM search on Profile words = (%+v, %v), want the entry with its body", gm, err)
	}

	// The vector follows the LINK, not the text: prose on a public entry is
	// searchable until the entry becomes a Character's, and again once it no
	// longer is.
	eryn, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeCharacter, Name: "Eryn", Body: "A falconer from Hillfar.",
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	falconer := func() int {
		t.Helper()
		hits, err := view.SearchPublicNodes(ctx, w.campaign, "falconer", 10)
		if err != nil {
			t.Fatalf("SearchPublicNodes: %v", err)
		}
		return len(hits)
	}
	if n := falconer(); n != 1 {
		t.Fatalf("unlinked entry: %d hits for its body text, want 1", n)
	}
	pc := w.pc(t, "Eryn", "222222222222222222")
	if _, err := w.st.SetCharacterNode(ctx, w.campaign, pc.ID, valid(eryn.ID)); err != nil {
		t.Fatalf("SetCharacterNode: %v", err)
	}
	if n := falconer(); n != 0 {
		t.Errorf("linked entry: %d hits for what is now a Player Profile, want 0", n)
	}
	other := mkNode(t, w.st, w.campaign, storage.KGNodeCharacter, "Eryn the Younger")
	if _, err := w.st.SetCharacterNode(ctx, w.campaign, pc.ID, valid(other.ID)); err != nil {
		t.Fatalf("SetCharacterNode (away): %v", err)
	}
	if n := falconer(); n != 1 {
		t.Errorf("entry unlinked again: %d hits, want 1", n)
	}
}

// TestSeedContexts_NeverCarryAPlayerProfile: the image-prompt seeds are
// prompt-facing reads too. A portrait or a map generated for a Character's
// entry is seeded from its name and public Aspects, not from the player's text.
func TestSeedContexts_NeverCarryAPlayerProfile(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	c := w.pc(t, "Aravel", "111111111111111111")
	if _, err := w.st.SetCharacterProfile(ctx, w.campaign, c.ID, "Secretly afraid of deep water.", ""); err != nil {
		t.Fatalf("SetCharacterProfile: %v", err)
	}
	if err := w.st.ReplaceNodeAspects(ctx, w.campaign, c.NodeID.UUID, storage.KGNodeAspectWrite{
		Rows: []storage.NewKGNodeAspect{{Key: "Class", Value: "Ranger"}},
	}); err != nil {
		t.Fatalf("ReplaceNodeAspects: %v", err)
	}

	portrait, err := w.st.PortraitSeedContext(ctx, w.campaign, c.NodeID.UUID)
	if err != nil {
		t.Fatalf("PortraitSeedContext: %v", err)
	}
	if portrait.Body != "" {
		t.Errorf("PortraitSeedContext carried the Player Profile %q into an image prompt", portrait.Body)
	}
	if portrait.Name != "Aravel" || len(portrait.Aspects) != 1 {
		t.Errorf("PortraitSeedContext = (%q, %+v), want the name and the public Aspect", portrait.Name, portrait.Aspects)
	}
	anchor, _, err := w.st.MapSeedContext(ctx, w.campaign, c.NodeID.UUID)
	if err != nil {
		t.Fatalf("MapSeedContext: %v", err)
	}
	if anchor.Body != "" {
		t.Errorf("MapSeedContext carried the Player Profile %q into an image prompt", anchor.Body)
	}

	// An ordinary entry still seeds from its prose.
	inn, err := w.st.CreateNode(ctx, storage.NewKGNode{
		CampaignID: w.campaign, Type: storage.KGNodeLocation, Name: "The Gilded Eel", Body: "A harbour inn.",
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if got, err := w.st.PortraitSeedContext(ctx, w.campaign, inn.ID); err != nil || got.Body != "A harbour inn." {
		t.Errorf("PortraitSeedContext(ordinary) = (%q, %v), want its body", got.Body, err)
	}
}

// TestDeleteCharacter_KeepsAnEntryTheGMOrganised: "pristine" means nobody built
// on the entry. A tag, a board slot, a recorded appearance or a visibility the
// GM chose is building on it — every one of them would cascade away with the
// Node — so such an entry is kept when its Character goes.
func TestDeleteCharacter_KeepsAnEntryTheGMOrganised(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	session := w.session(t, w.campaign)

	cases := map[string]func(t *testing.T, nodeID uuid.UUID){
		"tagged": func(t *testing.T, nodeID uuid.UUID) {
			if err := w.st.SetNodeTags(ctx, w.campaign, nodeID, []string{"party"}); err != nil {
				t.Fatalf("SetNodeTags: %v", err)
			}
		},
		"on a board": func(t *testing.T, nodeID uuid.UUID) {
			board, err := w.st.CreateBoard(ctx, w.campaign, "Tonight "+nodeID.String()[:8])
			if err != nil {
				t.Fatalf("CreateBoard: %v", err)
			}
			if err := w.st.UpdateBoard(ctx, w.campaign, board.ID, board.Name, []uuid.UUID{nodeID}); err != nil {
				t.Fatalf("UpdateBoard: %v", err)
			}
		},
		"made private": func(t *testing.T, nodeID uuid.UUID) {
			if _, err := w.pool.Exec(ctx, `UPDATE kg_node SET gm_private = true WHERE id = $1`, nodeID); err != nil {
				t.Fatalf("make private: %v", err)
			}
		},
		"named in a session": func(t *testing.T, nodeID uuid.UUID) {
			at := time.Date(2026, 7, 5, 18, 0, 0, 0, time.UTC)
			lineID := "u:" + nodeID.String()[:8]
			if err := w.st.UpsertTranscriptLine(ctx, storage.TranscriptLine{
				VoiceSessionID: session, CampaignID: w.campaign, LineID: lineID, Seq: int64(nodeID[0]) + 1,
				Who: "GM", Kind: "player", TS: at, Text: "hello",
			}); err != nil {
				t.Fatalf("UpsertTranscriptLine: %v", err)
			}
			if err := w.st.RecordNodeAppearances(ctx, []storage.NodeAppearance{{
				NodeID: nodeID, CampaignID: w.campaign, VoiceSessionID: session, LineID: lineID, At: at,
			}}); err != nil {
				t.Fatalf("RecordNodeAppearances: %v", err)
			}
		},
	}
	snowflake := 100000000000000000
	for name, organise := range cases {
		t.Run(name, func(t *testing.T) {
			snowflake++
			c := w.pc(t, "PC "+name, strconv.Itoa(snowflake))
			if !c.NodeID.Valid {
				t.Fatal("seed: no auto-created entry")
			}
			organise(t, c.NodeID.UUID)
			if err := w.st.DeleteCharacter(ctx, w.campaign, c.ID); err != nil {
				t.Fatalf("DeleteCharacter: %v", err)
			}
			kept, ok := w.node(t, c.NodeID.UUID)
			if !ok {
				t.Fatal("the entry the GM organised was deleted with the Character")
			}
			if kept.CharacterID.Valid {
				t.Error("the kept entry is still linked")
			}
		})
	}

	// Control: an entry nobody touched still goes with its Character.
	c := w.pc(t, "Untouched", "199999999999999999")
	if err := w.st.DeleteCharacter(ctx, w.campaign, c.ID); err != nil {
		t.Fatalf("DeleteCharacter: %v", err)
	}
	if _, ok := w.node(t, c.NodeID.UUID); ok {
		t.Error("a pristine auto-created entry was kept")
	}
}

// TestStandInActivationAndWithdrawalSerialize pins the lock rail
// [storage.Store.ActivateSessionStandIn] documents: an activation and a consent
// withdrawal on one Character never interleave. Whichever starts second WAITS
// for the first to commit, and in both orders the end state is consent off with
// no live row left behind it.
func TestStandInActivationAndWithdrawalSerialize(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const player = "111111111111111111"
	c := w.pc(t, "Aravel", player)
	session := w.session(t, w.campaign)

	// race holds `first` open inside a transaction, starts `second` and reports
	// whether second finished while first was still uncommitted.
	race := func(t *testing.T, first, second func(st *storage.Store) error) (overtook bool) {
		t.Helper()
		if _, err := w.st.SetOwnStandInConsent(ctx, w.campaign, player, true); err != nil {
			t.Fatalf("SetOwnStandInConsent(true): %v", err)
		}
		held, release := make(chan struct{}), make(chan struct{})
		firstDone, secondDone := make(chan error, 1), make(chan error, 1)
		go func() {
			firstDone <- w.st.InTx(ctx, func(tx *storage.Store) error {
				if err := first(tx); err != nil {
					close(held)
					return err
				}
				close(held)
				<-release
				return nil
			})
		}()
		<-held
		go func() { secondDone <- second(w.st) }()
		select {
		case err := <-secondDone:
			overtook = true
			if err != nil {
				t.Errorf("second: %v", err)
			}
			close(release)
		case <-time.After(750 * time.Millisecond):
			close(release)
			if err := <-secondDone; err != nil {
				t.Errorf("second: %v", err)
			}
		}
		if err := <-firstDone; err != nil {
			t.Errorf("first: %v", err)
		}
		return overtook
	}
	activate := func(st *storage.Store) error {
		_, err := st.ActivateSessionStandIn(ctx, w.campaign, session, c.ID)
		return err
	}
	withdraw := func(st *storage.Store) error {
		_, err := st.SetOwnStandInConsent(ctx, w.campaign, player, false)
		return err
	}
	assertWithdrawn := func(t *testing.T) {
		t.Helper()
		if got := w.get(t, c.ID); got.StandInConsent {
			t.Error("consent is still on")
		}
		if ids, err := w.st.SessionStandInIDs(ctx, session); err != nil || len(ids) != 0 {
			t.Errorf("live read model = (%v, %v), want empty: a row survived a withdrawn consent", ids, err)
		}
	}

	t.Run("withdrawal waits for an open activation", func(t *testing.T) {
		if race(t, activate, withdraw) {
			t.Error("the withdrawal committed while the activation was still open")
		}
		assertWithdrawn(t)
	})
	t.Run("activation waits for an open withdrawal", func(t *testing.T) {
		if race(t, withdraw, activate) {
			t.Error("the activation ran while the withdrawal was still open")
		}
		assertWithdrawn(t)
	})
}

// TestProxyWritesWaitForAnOpenRebind pins the row lock the proxy rule is judged
// under ([storage.Store.SetCharacterStandIn], [storage.Store.SetCharacterProfile]):
// a GM's write that starts while a rebind is still uncommitted must WAIT for it
// and then be judged on the new binding. The GM plays the Character when the
// write starts, so a rule read without the lock would call it the GM's own and
// let a consent, or a Profile, land in the new player's name.
func TestProxyWritesWaitForAnOpenRebind(t *testing.T) {
	w := newPCWorld(t)
	ctx := context.Background()
	const gm, player = "999999999999999999", "111111111111111111"
	w.account(t, gm)
	w.account(t, player)

	// duringRebind holds the rebind gm -> player open in a transaction, starts
	// write and releases the rebind once write is waiting (or has overtaken it).
	duringRebind := func(t *testing.T, c storage.Character, write func() error) error {
		t.Helper()
		held, release := make(chan struct{}), make(chan struct{})
		rebindDone, writeDone := make(chan error, 1), make(chan error, 1)
		go func() {
			rebindDone <- w.st.InTx(ctx, func(tx *storage.Store) error {
				_, err := tx.UpdateCharacter(ctx, storage.CharacterUpdate{
					ID: c.ID, CampaignID: w.campaign, Name: c.Name, DiscordUserID: player,
				})
				close(held)
				if err != nil {
					return err
				}
				<-release
				return nil
			})
		}()
		<-held
		go func() { writeDone <- write() }()
		var err error
		select {
		case err = <-writeDone:
			t.Error("the write finished while the rebind was still open")
			close(release)
		case <-time.After(750 * time.Millisecond):
			close(release)
			err = <-writeDone
		}
		if rerr := <-rebindDone; rerr != nil {
			t.Fatalf("rebind: %v", rerr)
		}
		return err
	}

	t.Run("consent", func(t *testing.T) {
		c := w.pc(t, "Kira", gm)
		yes := true
		err := duringRebind(t, c, func() error {
			_, err := w.st.SetCharacterStandIn(ctx, storage.CharacterStandInUpdate{
				CampaignID: w.campaign, ID: c.ID, Consent: &yes, CallerDiscordUserID: gm,
			})
			return err
		})
		if !errors.Is(err, storage.ErrStandInConsentPlayerOwned) {
			t.Errorf("GM's yes across the rebind: err = %v, want ErrStandInConsentPlayerOwned", err)
		}
		got := w.get(t, c.ID)
		if got.DiscordUserID != player {
			t.Fatalf("bound to %q, want the new player", got.DiscordUserID)
		}
		if got.StandInConsent || got.StandInConsentBy != "" || got.StandInAllowed() {
			t.Errorf("consent=%v by=%q allowed=%v on the new player's Character, want none",
				got.StandInConsent, got.StandInConsentBy, got.StandInAllowed())
		}
	})
	t.Run("profile", func(t *testing.T) {
		// The first sub-test left the player bound to Kira; free them for Borin.
		if _, err := w.pool.Exec(ctx, `DELETE FROM character WHERE campaign_id = $1`, w.campaign); err != nil {
			t.Fatalf("clear characters: %v", err)
		}
		c := w.pc(t, "Borin", gm)
		err := duringRebind(t, c, func() error {
			_, err := w.st.SetCharacterProfile(ctx, w.campaign, c.ID, "GM text", gm)
			return err
		})
		if !errors.Is(err, storage.ErrCharacterProfilePlayerOwned) {
			t.Errorf("GM's Profile across the rebind: err = %v, want ErrCharacterProfilePlayerOwned", err)
		}
		if body, _, err := w.st.CharacterProfileBody(ctx, w.campaign, c.ID); err != nil || body != "" {
			t.Errorf("Profile after the refusal = (%q, %v), want empty: it was written in the new player's name", body, err)
		}
	})
}
