package bundle_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Two ways a bundle's own ORDER or KEY used to decide where something landed
// (ADR-0066): a Character without an entry ref adopting the entry a later
// Character names, and a Journal Entry following its player to a Character it
// was never written about.

// TestBundleV4Fake_RefdEntryIsNeverAdoptedByAnEarlierCharacter: two Characters
// share a name; one names the (empty) entry, the other names none. Whatever
// order the bundle lists them in, the entry goes to the Character that names
// it and the other stays unlinked — exactly the source's state. Before, the
// refless one sorted first adopted the entry and the import failed on the ref.
func TestBundleV4Fake_RefdEntryIsNeverAdoptedByAnEarlierCharacter(t *testing.T) {
	t.Parallel()
	refless := bundle.Character{Name: "Twin", DiscordUserID: "1"}
	refd := bundle.Character{Name: "Twin", DiscordUserID: "2", NodeID: "n-twin"}
	for name, characters := range map[string][]bundle.Character{
		"refless first": {refless, refd},
		"ref'd first":   {refd, refless},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := &bundle.Bundle{
				FormatVersion: bundle.FormatVersion,
				Campaign: bundle.Campaign{
					Name: "c", System: "s", Language: "en",
					Nodes:      []bundle.Node{{ID: "n-twin", Type: "character", Name: "Twin"}},
					Characters: characters,
				},
			}
			f := newFakeStore()
			res, err := bundle.Import(context.Background(), f, uuid.New(), b)
			if err != nil {
				t.Fatalf("Import: %v (the bundle is a faithful export of a reachable campaign)", err)
			}
			if res.Characters != 2 || res.CharacterNodes != 0 {
				t.Errorf("counts = %d characters / %d character nodes, want 2 / 0", res.Characters, res.CharacterNodes)
			}
			entries := nodesNamed(f, res.CampaignID, "Twin")
			if len(entries) != 1 {
				t.Fatalf("entries named Twin = %d, want exactly 1", len(entries))
			}
			for _, c := range f.characters {
				c = f.withNode(c)
				switch c.DiscordUserID {
				case "2":
					if !c.NodeID.Valid || c.NodeID.UUID != entries[0].ID {
						t.Errorf("the Character that names the entry is linked to %v, want %s", c.NodeID, entries[0].ID)
					}
				case "1":
					if c.NodeID.Valid {
						t.Errorf("the Character that names no entry was linked to %s, want unlinked", c.NodeID.UUID)
					}
				}
			}
		})
	}
}

// TestBundleV4Fake_JournalFollowsItsCharacter: an entry that names its
// Character is attached to THAT Character with its speaker snapshot kept, even
// when the speaker now plays someone else. One whose Character the bundle does
// not carry is dropped and counted. One that names no Character (a bundle
// written before the field) still follows the snowflake.
func TestBundleV4Fake_JournalFollowsItsCharacter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	started := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
	at := started.Add(4 * time.Hour)
	// Frodo was played by "1" when the entry was written; "2" plays him now and
	// "1" plays Merry.
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "c", System: "s", Language: "en",
			Characters: []bundle.Character{
				{Name: "Frodo", DiscordUserID: "2"},
				{Name: "Merry", DiscordUserID: "1"},
				{Name: "Pippin", DiscordUserID: "3"},
			},
			History: &bundle.History{Sessions: []bundle.Session{{
				ID: "s1", StartedAt: started, Status: "ended",
				Journal: []bundle.JournalEntry{
					{CharacterDiscordUserID: "2", DiscordUserID: "1", WasAt: "Weathertop", CreatedAt: at},
					{CharacterDiscordUserID: "404", DiscordUserID: "1", WasAt: "nowhere", CreatedAt: at},
					{DiscordUserID: "3", WasAt: "the Shire", CreatedAt: at},
				},
			}}},
		},
	}
	f := newFakeStore()
	res, err := bundle.Import(ctx, f, uuid.New(), b)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if res.JournalEntries != 2 || res.DroppedJournalEntries != 1 {
		t.Errorf("journal counts = %d imported / %d dropped, want 2/1", res.JournalEntries, res.DroppedJournalEntries)
	}
	byName := map[string][]storage.CharacterJournalEntry{}
	for _, e := range f.journal {
		for _, c := range f.characters {
			if c.ID == e.CharacterID {
				byName[c.Name] = append(byName[c.Name], e)
			}
		}
	}
	if got := byName["Frodo"]; len(got) != 1 || got[0].WasAt != "Weathertop" || got[0].DiscordUserID != "1" {
		t.Errorf("Frodo's journal = %+v, want the Weathertop entry with speaker snapshot 1", got)
	}
	if got := byName["Merry"]; len(got) != 0 {
		t.Errorf("Merry's journal = %+v: an entry written about Frodo followed its player to another Character", got)
	}
	if got := byName["Pippin"]; len(got) != 1 || got[0].DiscordUserID != "3" {
		t.Errorf("Pippin's journal = %+v, want the entry that names no Character, by its snowflake", got)
	}
}

// TestBundleV4Fake_ExportNamesTheJournalsCharacter: the export keys an entry by
// the Character it belongs to (that Character's CURRENT Discord User, the
// bundle's Character key) beside the speaker snapshot.
func TestBundleV4Fake_ExportNamesTheJournalsCharacter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFakeStore()
	campaignID, _ := seedStandInCampaign(t, f)
	// Kira is handed to another player after the entry was written.
	const newPlayer = "999000999000999000"
	for i := range f.characters {
		if f.characters[i].CampaignID == campaignID && f.characters[i].Name == "Kira" {
			f.characters[i].DiscordUserID = newPlayer
		}
	}
	b, err := bundle.Export(ctx, f, campaignID, bundle.ExportOptions{IncludeHistory: true})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if b.Campaign.History == nil || len(b.Campaign.History.Sessions) != 1 || len(b.Campaign.History.Sessions[0].Journal) != 1 {
		t.Fatalf("exported history = %+v, want one session with one journal entry", b.Campaign.History)
	}
	e := b.Campaign.History.Sessions[0].Journal[0]
	if e.CharacterDiscordUserID != newPlayer || e.DiscordUserID != kiraSnowflake {
		t.Errorf("exported entry = (character %q, speaker %q), want (%q, %q)",
			e.CharacterDiscordUserID, e.DiscordUserID, newPlayer, kiraSnowflake)
	}
}

// A Character bound to nobody is not importable: nobody could consent for it and
// the Stand-in's speaker guard would have no player to recognise.
func TestBundleV4Fake_RefusesACharacterBoundToNobody(t *testing.T) {
	t.Parallel()
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name: "c", System: "s", Language: "en",
			Characters: []bundle.Character{{Name: "Nobody's", DiscordUserID: "  "}},
		},
	}
	f := newFakeStore()
	if _, err := bundle.Import(context.Background(), f, uuid.New(), b); !errors.Is(err, bundle.ErrInvalidBundle) {
		t.Fatalf("Import = %v, want ErrInvalidBundle", err)
	}
	if len(f.characters) != 0 {
		t.Errorf("the refused import created %d Characters", len(f.characters))
	}
}
