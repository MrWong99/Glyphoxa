package bundle_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Campaign Bundle v4 (ADR-0066) over the fake seam: a Character's wiki entry
// link, its Stand-in voice, the Session Journal — and the one thing a bundle
// must never carry across, Stand-in Consent.

const kiraSnowflake = "211111111111111111"

// characterNamed finds a fake Character by name within one campaign, with its
// node link resolved the way the real projection resolves it.
func characterNamed(t *testing.T, f *fakeStore, campaignID uuid.UUID, name string) storage.Character {
	t.Helper()
	chars, err := f.ListCharacters(context.Background(), campaignID)
	if err != nil {
		t.Fatalf("ListCharacters: %v", err)
	}
	for _, c := range chars {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no character %q in campaign %s", name, campaignID)
	return storage.Character{}
}

// nodesNamed returns every fake Node of a campaign carrying name.
func nodesNamed(f *fakeStore, campaignID uuid.UUID, name string) []storage.KGNode {
	var out []storage.KGNode
	for _, n := range f.nodes {
		if n.CampaignID == campaignID && n.Name == name {
			out = append(out, n)
		}
	}
	return out
}

// seedStandInCampaign builds the v4 source campaign: Kira, whose wiki entry
// carries a Player Profile and who has a Stand-in voice and has CONSENTED, and
// one ended session with her Journal Entry.
func seedStandInCampaign(t *testing.T, f *fakeStore) (campaignID uuid.UUID, journalAt time.Time) {
	t.Helper()
	ctx := context.Background()
	campaignID, err := f.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: uuid.New(), Name: "Tides over Saltmarsh", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	entry, err := f.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campaignID, Type: storage.KGNodeCharacter, Name: "Kira",
		Body: "A wary smuggler who never sits with her back to a door.",
	})
	if err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	kiraID, err := f.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID: campaignID, Name: "Kira", Aliases: []string{"Kiki"}, DiscordUserID: kiraSnowflake,
		NodeID:       uuid.NullUUID{UUID: entry.ID, Valid: true},
		StandInVoice: seamVoiceJSON(t, "elevenlabs", "kira-voice"),
	})
	if err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}
	for i := range f.characters {
		if f.characters[i].ID == kiraID {
			now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
			f.characters[i].StandInConsent = true
			f.characters[i].StandInConsentBy = storage.StandInConsentByPlayer
			f.characters[i].StandInConsentAt = &now
		}
	}

	started := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
	ended := started.Add(3 * time.Hour)
	sid, err := f.ImportVoiceSession(ctx, storage.VoiceSession{
		CampaignID: campaignID, StartedAt: started, EndedAt: &ended,
		Status: storage.VoiceSessionEnded, LineCount: 1,
	})
	if err != nil {
		t.Fatalf("ImportVoiceSession: %v", err)
	}
	if err := f.UpsertTranscriptLine(ctx, storage.TranscriptLine{
		VoiceSessionID: sid, CampaignID: campaignID, LineID: "l1", Seq: 1, Who: "Kira",
		Kind: "standin", TS: started, Text: "I keep to the shadows.",
	}); err != nil {
		t.Fatalf("UpsertTranscriptLine: %v", err)
	}
	journalAt = ended.Add(5 * time.Minute)
	if inserted, err := f.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
		CampaignID: campaignID, CharacterID: kiraID, VoiceSessionID: sid, DiscordUserID: kiraSnowflake,
		WasAt: "the harbour vault", Wanted: "the tide charts", LastDid: "picked the lock",
		CreatedAt: journalAt,
	}, nil); err != nil || !inserted {
		t.Fatalf("RecordCharacterJournal: inserted=%v err=%v", inserted, err)
	}
	return campaignID, journalAt
}

// TestBundleV4Fake_ExportCarriesLinkVoiceJournal: the export names the
// Character's entry by its Node ref, carries the canonical Stand-in voice and
// the consent flag (informational), and nests Journal Entries under their
// session — only when history was asked for.
func TestBundleV4Fake_ExportCarriesLinkVoiceJournal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFakeStore()
	campaignID, journalAt := seedStandInCampaign(t, f)

	b, err := bundle.Export(ctx, f, campaignID, bundle.ExportOptions{IncludeHistory: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if b.FormatVersion != bundle.FormatVersion {
		t.Errorf("format_version = %d, want %d", b.FormatVersion, bundle.FormatVersion)
	}
	if len(b.Campaign.Characters) != 1 {
		t.Fatalf("characters = %+v, want one Kira", b.Campaign.Characters)
	}
	kira := b.Campaign.Characters[0]
	if want := nodeNamed(t, f, campaignID, "Kira").ID.String(); kira.NodeID != want {
		t.Errorf("character node_id = %q, want the entry's ref %q", kira.NodeID, want)
	}
	voice, err := storage.VoiceFromJSON(kira.StandInVoice)
	if err != nil || voice.ProviderID != "elevenlabs" || voice.VoiceID != "kira-voice" {
		t.Errorf("standin_voice = %+v (err %v), want canonical elevenlabs/kira-voice", voice, err)
	}
	if !kira.StandInConsent {
		t.Error("standin_consent not exported; it travels as information")
	}
	sessions := b.Campaign.History.Sessions
	if len(sessions) != 1 || len(sessions[0].Journal) != 1 {
		t.Fatalf("sessions = %+v, want one session with one journal entry", sessions)
	}
	got := sessions[0].Journal[0]
	want := bundle.JournalEntry{
		CharacterDiscordUserID: kiraSnowflake, DiscordUserID: kiraSnowflake, WasAt: "the harbour vault", Wanted: "the tide charts",
		LastDid: "picked the lock", CreatedAt: journalAt,
	}
	if got != want {
		t.Errorf("journal entry = %+v, want %+v", got, want)
	}
	if sessions[0].Lines[0].Kind != "standin" {
		t.Errorf("line kind = %q, want standin verbatim", sessions[0].Lines[0].Kind)
	}

	// Without the history flag there is no history, so no journal either.
	setup, err := bundle.Export(ctx, f, campaignID, bundle.ExportOptions{})
	if err != nil {
		t.Fatalf("Export setup: %v", err)
	}
	if setup.Campaign.History != nil {
		t.Error("a setup export carries a History section")
	}
	raw, err := json.Marshal(setup)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), "the tide charts") {
		t.Error("a Journal Entry leaked into a setup export")
	}
}

// TestBundleV4Fake_UnsetVoiceAndLinkExportAbsent: an unlinked Character with
// the '{}' default voice exports neither key, so a campaign that never used
// the feature writes the same Character object a v3 export did.
func TestBundleV4Fake_UnsetVoiceAndLinkExportAbsent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFakeStore()
	campaignID, err := f.CreateCampaign(ctx, storage.NewCampaign{TenantID: uuid.New(), Name: "c", System: "s", Language: "en"})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	// A same-named entry WITH text keeps the Character unlinked.
	if _, err := f.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campaignID, Type: storage.KGNodeCharacter, Name: "Kira", Body: "GM prose.",
	}); err != nil {
		t.Fatalf("CreateNode: %v", err)
	}
	if _, err := f.CreateCharacter(ctx, storage.NewCharacter{
		CampaignID: campaignID, Name: "Kira", DiscordUserID: kiraSnowflake,
	}); err != nil {
		t.Fatalf("CreateCharacter: %v", err)
	}
	b, err := bundle.Export(ctx, f, campaignID, bundle.ExportOptions{})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	raw, err := json.Marshal(b.Campaign.Characters)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := `[{"name":"Kira","discord_user_id":"` + kiraSnowflake + `"}]`; string(raw) != want {
		t.Errorf("characters JSON = %s, want %s", raw, want)
	}
}

// TestBundleV4Fake_UnparsableStandInVoiceFailsExport: the same #224 rule as an
// Agent's voice — a column that does not parse is an error, never a Character
// silently exported without its voice.
func TestBundleV4Fake_UnparsableStandInVoiceFailsExport(t *testing.T) {
	t.Parallel()
	f := newFakeStore()
	campaignID, _ := seedStandInCampaign(t, f)
	for i := range f.characters {
		f.characters[i].StandInVoice = json.RawMessage(`{corrupt`)
	}
	_, err := bundle.Export(context.Background(), f, campaignID, bundle.ExportOptions{})
	if err == nil || !strings.Contains(err.Error(), "voice") {
		t.Fatalf("err = %v, want a stand-in voice decode failure", err)
	}
}

// TestBundleV4Fake_RoundTrip is design test 74: export → import → the
// Character is linked to ITS entry (the one carrying the Profile, not a fresh
// one), speaks with the same voice, and its Journal Entry sits under the
// re-minted session with its original timestamp.
func TestBundleV4Fake_RoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	src := newFakeStore()
	srcCampaign, journalAt := seedStandInCampaign(t, src)
	b, err := bundle.Export(ctx, src, srcCampaign, bundle.ExportOptions{IncludeHistory: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}

	dst := newFakeStore()
	res, err := bundle.Import(ctx, dst, uuid.New(), b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.Characters != 1 || res.Nodes != 1 || res.CharacterNodes != 0 {
		t.Errorf("counts = %d/%d/%d characters/nodes/character_nodes, want 1/1/0 (the entry came in the bundle)",
			res.Characters, res.Nodes, res.CharacterNodes)
	}
	if res.JournalEntries != 1 || res.DroppedJournalEntries != 0 {
		t.Errorf("journal counts = %d imported / %d dropped, want 1/0", res.JournalEntries, res.DroppedJournalEntries)
	}

	entries := nodesNamed(dst, res.CampaignID, "Kira")
	if len(entries) != 1 {
		t.Fatalf("destination holds %d entries named Kira, want exactly 1", len(entries))
	}
	kira := characterNamed(t, dst, res.CampaignID, "Kira")
	if !kira.NodeID.Valid || kira.NodeID.UUID != entries[0].ID {
		t.Errorf("character node link = %v, want the imported entry %s", kira.NodeID, entries[0].ID)
	}
	if !strings.Contains(entries[0].Body, "wary smuggler") {
		t.Errorf("linked entry body = %q, want the Player Profile", entries[0].Body)
	}
	if entries[0].ID.String() == b.Campaign.Characters[0].NodeID {
		t.Error("the entry kept its source id; it must be minted fresh")
	}
	voice, err := storage.VoiceFromJSON(kira.StandInVoice)
	if err != nil || voice.ProviderID != "elevenlabs" || voice.VoiceID != "kira-voice" {
		t.Errorf("imported stand-in voice = %+v (err %v), want elevenlabs/kira-voice", voice, err)
	}

	if len(dst.journal) != 1 {
		t.Fatalf("destination journal = %+v, want one entry", dst.journal)
	}
	j := dst.journal[0]
	if j.CharacterID != kira.ID || j.VoiceSessionID != dst.sessions[0].ID || j.CampaignID != res.CampaignID {
		t.Errorf("journal entry bound to character %s / session %s, want %s / %s",
			j.CharacterID, j.VoiceSessionID, kira.ID, dst.sessions[0].ID)
	}
	if j.DiscordUserID != kiraSnowflake || j.WasAt != "the harbour vault" ||
		j.Wanted != "the tide charts" || j.LastDid != "picked the lock" || !j.CreatedAt.Equal(journalAt) {
		t.Errorf("journal entry = %+v, want the source text and created_at %s", j, journalAt)
	}

	// Parity: the destination re-exports the same bundle, except for the one
	// thing an import must change.
	again, err := bundle.Export(ctx, dst, res.CampaignID, bundle.ExportOptions{IncludeHistory: true})
	if err != nil {
		t.Fatalf("re-export: %v", err)
	}
	if again.Campaign.Characters[0].StandInConsent {
		t.Error("consent survived the round trip")
	}
	b.Campaign.Characters[0].StandInConsent = false
	normalizeRefs(t, b)
	normalizeRefs(t, again)
	want, _ := json.MarshalIndent(b, "", "  ")
	got, _ := json.MarshalIndent(again, "", "  ")
	if string(want) != string(got) {
		t.Errorf("round trip diverged:\n--- source ---\n%s\n--- destination ---\n%s", want, got)
	}
}

// TestBundleV4Fake_ConsentIsResetAndCounted is design test 75: consent is a
// person's decision about a campaign they are in. A bundle can be imported by
// anyone into anything, so it is never applied — and the import says how many
// it dropped instead of dropping them silently.
func TestBundleV4Fake_ConsentIsResetAndCounted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "c", System: "s", Language: "en",
			Characters: []bundle.Character{
				{Name: "Kira", DiscordUserID: "1", StandInConsent: true},
				{Name: "Bram", DiscordUserID: "2", StandInConsent: true},
				{Name: "Odo", DiscordUserID: "3"},
			},
		},
	}
	f := newFakeStore()
	res, err := bundle.Import(ctx, f, uuid.New(), b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.StandInConsentsReset != 2 {
		t.Errorf("StandInConsentsReset = %d, want 2", res.StandInConsentsReset)
	}
	for _, c := range f.characters {
		if c.StandInConsent || c.StandInConsentBy != "" || c.StandInConsentAt != nil || c.StandInAllowed() {
			t.Errorf("character %q imported with consent %v by %q", c.Name, c.StandInConsent, c.StandInConsentBy)
		}
	}
}

// TestBundleV3Fake_CharactersGetEntriesWithoutDuplicates is design test 76: a
// pre-v4 bundle names no entry, so the create rule decides — a fresh entry
// when the name is free, adoption of an empty same-named 'character' entry,
// and NO second entry (the Character stays unlinked) when one with text
// already carries the name.
func TestBundleV3Fake_CharactersGetEntriesWithoutDuplicates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := &bundle.Bundle{
		FormatVersion: 3,
		Campaign: bundle.Campaign{
			Name: "c", System: "s", Language: "en",
			Nodes: []bundle.Node{
				{ID: "n-kira", Type: "character", Name: "Kira", Body: "The GM's own notes on Kira."},
				{ID: "n-bram", Type: "character", Name: "Bram"},
				{ID: "n-inn", Type: "location", Name: "The Gilman House"},
			},
			Characters: []bundle.Character{
				{Name: "Kira", DiscordUserID: "1"},
				{Name: "Bram", DiscordUserID: "2"},
				{Name: "Odo", DiscordUserID: "3"},
			},
		},
	}
	f := newFakeStore()
	res, err := bundle.Import(ctx, f, uuid.New(), b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	// Nodes counts the bundle's own; the one minted for Odo is reported apart.
	if res.Nodes != 3 || res.CharacterNodes != 1 || res.Characters != 3 {
		t.Errorf("counts = %d/%d/%d nodes/character_nodes/characters, want 3/1/3", res.Nodes, res.CharacterNodes, res.Characters)
	}

	if got := nodesNamed(f, res.CampaignID, "Kira"); len(got) != 1 {
		t.Errorf("entries named Kira = %d, want exactly 1 (no duplicate beside the GM's)", len(got))
	} else if got[0].CharacterID.Valid || got[0].Body != "The GM's own notes on Kira." {
		t.Errorf("the GM's Kira entry was linked or rewritten: %+v", got[0])
	}
	if kira := characterNamed(t, f, res.CampaignID, "Kira"); kira.NodeID.Valid {
		t.Errorf("Kira is linked to %s; an entry with text must not be adopted", kira.NodeID.UUID)
	}

	bramEntries := nodesNamed(f, res.CampaignID, "Bram")
	bram := characterNamed(t, f, res.CampaignID, "Bram")
	if len(bramEntries) != 1 || !bram.NodeID.Valid || bram.NodeID.UUID != bramEntries[0].ID {
		t.Errorf("Bram: %d entries, link %v; want the one empty entry adopted", len(bramEntries), bram.NodeID)
	}

	odoEntries := nodesNamed(f, res.CampaignID, "Odo")
	odo := characterNamed(t, f, res.CampaignID, "Odo")
	if len(odoEntries) != 1 || !odo.NodeID.Valid || odo.NodeID.UUID != odoEntries[0].ID {
		t.Fatalf("Odo: %d entries, link %v; want a fresh linked entry", len(odoEntries), odo.NodeID)
	}
	if odoEntries[0].Type != storage.KGNodeCharacter || odoEntries[0].Body != "" || odoEntries[0].GMPrivate {
		t.Errorf("Odo's fresh entry = %+v, want an empty public 'character' entry", odoEntries[0])
	}
}

// TestBundleV4Fake_BadNodeRefIsInvalidBundle is design test 77: a Character
// that NAMES an entry gets that entry or the import fails. Falling through to
// the create rule would quietly mint a second entry beside the one the bundle
// meant.
func TestBundleV4Fake_BadNodeRefIsInvalidBundle(t *testing.T) {
	t.Parallel()
	base := func() *bundle.Bundle {
		return &bundle.Bundle{
			FormatVersion: bundle.FormatVersion,
			Campaign: bundle.Campaign{
				Name: "c", System: "s", Language: "en",
				Nodes: []bundle.Node{
					{ID: "n-kira", Type: "character", Name: "Kira"},
					{ID: "n-inn", Type: "location", Name: "The Gilman House"},
				},
			},
		}
	}
	cases := []struct {
		name       string
		characters []bundle.Character
		wantInErr  string
	}{
		{"unknown ref", []bundle.Character{{Name: "Kira", DiscordUserID: "1", NodeID: "n-ghost"}}, `"n-ghost"`},
		{"entry of another type", []bundle.Character{{Name: "Kira", DiscordUserID: "1", NodeID: "n-inn"}}, `"Kira"`},
		{"entry already taken", []bundle.Character{
			{Name: "Kira", DiscordUserID: "1", NodeID: "n-kira"},
			{Name: "Bram", DiscordUserID: "2", NodeID: "n-kira"},
		}, `"Bram"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := base()
			b.Campaign.Characters = tc.characters
			f := newFakeStore()
			_, err := bundle.Import(context.Background(), f, uuid.New(), b)
			if !errors.Is(err, bundle.ErrInvalidBundle) {
				t.Fatalf("err = %v, want ErrInvalidBundle", err)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("err = %q, want it to name %s", err, tc.wantInErr)
			}
			// No auto-created entry slipped in for the failed Character.
			for _, n := range f.nodes {
				if n.Name != "Kira" && n.Name != "The Gilman House" {
					t.Errorf("an entry %q was minted for a Character whose ref failed", n.Name)
				}
			}
		})
	}
}

// TestBundleV4Fake_InvalidStandInVoiceIsInvalidBundle: a bundle is a share
// format, so the Stand-in voice gets the rule every imported voice gets — it
// parses through the canonical reader or the import is refused (#224).
func TestBundleV4Fake_InvalidStandInVoiceIsInvalidBundle(t *testing.T) {
	t.Parallel()
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "c", System: "s", Language: "en",
			Characters: []bundle.Character{{
				Name: "Kira", DiscordUserID: "1", StandInVoice: json.RawMessage(`"not an object"`),
			}},
		},
	}
	_, err := bundle.Import(context.Background(), newFakeStore(), uuid.New(), b)
	if !errors.Is(err, bundle.ErrInvalidBundle) || !strings.Contains(err.Error(), "Kira") {
		t.Fatalf("err = %v, want ErrInvalidBundle naming Kira", err)
	}
}

// TestBundleV4Fake_JournalFollowsTheSnowflake: a Journal Entry is remapped to
// the imported Character played by the same Discord User. One written from a
// player the bundle has no Character for (a rebound Character's previous
// player) has nobody to belong to: it is dropped and counted, and so is a
// second entry for a pair that already has one.
func TestBundleV4Fake_JournalFollowsTheSnowflake(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	started := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
	at := started.Add(4 * time.Hour)
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "c", System: "s", Language: "en",
			Characters: []bundle.Character{{Name: "Kira", DiscordUserID: "1"}},
			History: &bundle.History{Sessions: []bundle.Session{{
				ID: "s1", StartedAt: started, Status: "ended",
				Journal: []bundle.JournalEntry{
					{DiscordUserID: "1", WasAt: "the vault", CreatedAt: at},
					{DiscordUserID: "999", WasAt: "somewhere else", CreatedAt: at},
					{DiscordUserID: "1", WasAt: "a second entry for the same pair", CreatedAt: at},
					{DiscordUserID: "1"}, // also the same pair
				},
			}}},
		},
	}
	f := newFakeStore()
	res, err := bundle.Import(ctx, f, uuid.New(), b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.JournalEntries != 1 || res.DroppedJournalEntries != 3 {
		t.Errorf("journal counts = %d imported / %d dropped, want 1/3", res.JournalEntries, res.DroppedJournalEntries)
	}
	if len(f.journal) != 1 || f.journal[0].WasAt != "the vault" {
		t.Errorf("journal = %+v, want only Kira's first entry", f.journal)
	}
}

// TestBundleV4Fake_EmptyJournalRowTravels: an all-empty row is the marker that
// a session was already processed. It round-trips, so the destination's
// journal job does not pay for that session again.
func TestBundleV4Fake_EmptyJournalRowTravels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	started := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "c", System: "s", Language: "en",
			Characters: []bundle.Character{{Name: "Kira", DiscordUserID: "1"}},
			History: &bundle.History{Sessions: []bundle.Session{{
				ID: "s1", StartedAt: started, Status: "ended",
				Journal: []bundle.JournalEntry{{DiscordUserID: "1", CreatedAt: started}},
			}}},
		},
	}
	f := newFakeStore()
	res, err := bundle.Import(ctx, f, uuid.New(), b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.JournalEntries != 1 || len(f.journal) != 1 || !f.journal[0].Empty() {
		t.Fatalf("journal = %+v (count %d), want the one empty marker row", f.journal, res.JournalEntries)
	}
	again, err := bundle.Export(ctx, f, res.CampaignID, bundle.ExportOptions{IncludeHistory: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if got := again.Campaign.History.Sessions[0].Journal; len(got) != 1 || got[0].DiscordUserID != "1" {
		t.Errorf("re-exported journal = %+v, want the empty marker row", got)
	}
}
