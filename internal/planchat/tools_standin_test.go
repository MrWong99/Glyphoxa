package planchat

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/search"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

type nodeHits struct{ nodes []storage.KGNode }

func (n nodeHits) SearchNodes(context.Context, uuid.UUID, search.Access, string, int) ([]storage.KGNode, error) {
	return n.nodes, nil
}

type appearanceHits struct{ hits []storage.AppearanceHit }

func (a appearanceHits) ListNodeAppearances(context.Context, uuid.UUID, uuid.UUID, int) ([]storage.AppearanceHit, error) {
	return a.hits, nil
}

// A Stand-in's Line is stored under the Character's bare name (ADR-0066); its
// kind is the only thing that says an AI spoke it. The planning chat reads
// these results as fact and can file a Knowledge Proposal from them, so the
// mark must survive into the tool result — and only on Stand-in lines.
func TestSearchTranscripts_MarksStandInLines(t *testing.T) {
	at := time.Date(2026, 11, 21, 20, 0, 0, 0, time.UTC)
	tl := searchTranscriptsTool{campaignID: uuid.New(), eng: &fakeSearcher{hits: []search.TranscriptHit{
		{Who: "Kira", Kind: "standin", At: at, Snippet: "I swear to guard the relic."},
		{Who: "Kira", Kind: "player", At: at, Snippet: "I open the door."},
		// A semantic chunk hit: no speaker, the snippet carries its own marks.
		{At: at, Snippet: "Borin: Where to?\nKira (stand-in): North."},
	}}}
	out, err := tl.Execute(context.Background(), []byte(`{"query":"relic"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, want := range []string{
		"Kira (stand-in): I swear to guard the relic.",
		"] Kira: I open the door.",
		"] Borin: Where to?\nKira (stand-in): North.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "] : ") {
		t.Errorf("a speakerless hit rendered an empty speaker:\n%s", out)
	}
	if n := strings.Count(out, "(stand-in)"); n != 2 {
		t.Errorf("%d stand-in marks, want 2 (one added, one already in the chunk):\n%s", n, out)
	}
}

func TestAppearancesOf_MarksStandInLines(t *testing.T) {
	at := time.Date(2026, 11, 21, 20, 0, 0, 0, time.UTC)
	tl := appearancesOfTool{
		campaignID: uuid.New(),
		eng:        nodeHits{nodes: []storage.KGNode{{ID: uuid.New(), Name: "Relic", Type: "item"}}},
		store: appearanceHits{hits: []storage.AppearanceHit{
			{Who: "Kira", Kind: "standin", Text: "I swear to guard the relic.", SessionStartedAt: at},
			{Who: "Kira", Kind: "player", Text: "The relic is heavy.", SessionStartedAt: at},
		}},
	}
	out, err := tl.Execute(context.Background(), []byte(`{"name":"Relic"}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(out, "Kira (stand-in): I swear to guard the relic.") {
		t.Errorf("stand-in mention is not marked:\n%s", out)
	}
	if !strings.Contains(out, "] Kira: The relic is heavy.") {
		t.Errorf("the player's own mention changed:\n%s", out)
	}
}

// The model is told what the mark means by the two tools that can return it.
func TestTranscriptTools_DescribeTheStandInMark(t *testing.T) {
	for name, desc := range map[string]string{
		"search_transcripts": searchTranscriptsTool{}.Description(),
		"appearances_of":     appearancesOfTool{}.Description(),
	} {
		if !strings.Contains(desc, `"(stand-in)"`) || !strings.Contains(desc, "not the player") {
			t.Errorf("%s does not explain the stand-in mark: %q", name, desc)
		}
	}
}

// A Player Character's entry body is the player's own text, not canon: the
// planning chat shows it labelled as such, and leaves every other entry alone.
func TestFormatNode_LabelsAPlayerProfile(t *testing.T) {
	pc := formatNode(storage.KGNode{
		Name: "Kira", Type: storage.KGNodeCharacter, Body: "Secretly afraid of deep water.",
		CharacterID: uuid.NullUUID{UUID: uuid.New(), Valid: true},
	})
	if !strings.Contains(pc, playerProfileLabel+"\nSecretly afraid of deep water.") {
		t.Errorf("a Player Profile is not labelled:\n%s", pc)
	}
	npc := formatNode(storage.KGNode{Name: "Marta", Type: storage.KGNodeCharacter, Body: "Keeps the inn."})
	if strings.Contains(npc, playerProfileLabel) {
		t.Errorf("an ordinary entry carries the Player Profile label:\n%s", npc)
	}
	if empty := formatNode(storage.KGNode{Name: "Kira", CharacterID: uuid.NullUUID{UUID: uuid.New(), Valid: true}}); strings.Contains(empty, playerProfileLabel) {
		t.Errorf("an empty Profile is labelled:\n%s", empty)
	}
}
