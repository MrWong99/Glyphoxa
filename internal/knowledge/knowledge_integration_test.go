//go:build integration

// Drives the #296 knowledge adapter against a real Postgres (testcontainers):
// storage's real SearchNodes / SearchTranscriptLines behind the neutral tool
// seams, proving the load-bearing gm_private DROP (SearchNodes returns private
// Nodes; SearchFacts must not), the campaign-scoping from the active session, and
// the no-session error. Tag-isolated behind `integration` (ADR-0033).

package knowledge_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/knowledge"
	"github.com/MrWong99/Glyphoxa/internal/pgtest"
	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Cleanup()
	os.Exit(code)
}

func startPostgres(t *testing.T) string {
	t.Helper()
	return pgtest.MigratedDB(t)
}

func seedCampaign(t *testing.T, dsn string) (*storage.Store, uuid.UUID) {
	t.Helper()
	ctx := context.Background()

	pool := pgtest.OpenPool(t, dsn)

	var tenantID, campaignID uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name) VALUES ('Acme TTRPG') RETURNING id`).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO campaign (tenant_id, name, system, language)
		 VALUES ($1, 'Lost Mine', 'dnd5e', 'en') RETURNING id`, tenantID).Scan(&campaignID); err != nil {
		t.Fatalf("insert campaign: %v", err)
	}
	return storage.New(pool), campaignID
}

func TestAdapter_SearchFactsDropsGMPrivate_RealDB(t *testing.T) {
	dsn := startPostgres(t)
	store, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()

	// FIVE gm_private Nodes that all match the term, plus ONE public match. All six
	// rank on "duke"; the private ones are inserted LAST so — newest-first within
	// equal ts_rank — they sort ABOVE the public one. With a LIMIT of 1, a post-fetch
	// Go filter would fetch only the top private row and return NOTHING, starving the
	// public match ranked past the limit (the reviewer's finding). The query-level
	// exclusion (SearchPublicNodes) must still surface the public Node.
	if _, err := store.CreateNode(ctx, storage.NewKGNode{
		CampaignID: campaignID, Type: storage.KGNodeNPC, Name: "Duke Aldric", Body: "rules the city openly",
	}); err != nil {
		t.Fatalf("create public node: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := store.CreateNode(ctx, storage.NewKGNode{
			CampaignID: campaignID, Type: storage.KGNodeFaction,
			Name: "Duke Shadow Cabal", Body: "GM eyes only duke secret", GMPrivate: true,
		}); err != nil {
			t.Fatalf("create private node %d: %v", i, err)
		}
	}

	adapter := knowledge.New(store, store.PromptKG())

	// The adapter resolves its Campaign from the run context's session.Identity (#488).
	liveCtx := session.NewContext(ctx, session.Identity{CampaignID: campaignID})

	// LIMIT 1 is the discriminating case: the private rows out-rank the public one,
	// so only a BEFORE-LIMIT exclusion can return the public fact.
	facts, err := adapter.SearchFacts(liveCtx, "duke", 1)
	if err != nil {
		t.Fatalf("SearchFacts: %v", err)
	}
	if len(facts) != 1 || facts[0].Name != "Duke Aldric" {
		t.Fatalf("facts = %+v, want the public Duke Aldric — private hits above the LIMIT must not starve it", facts)
	}
	for _, f := range facts {
		if f.Name == "Duke Shadow Cabal" {
			t.Fatalf("gm_private Node leaked through SearchFacts: %+v", facts)
		}
	}
}

func TestAdapter_SearchTranscriptCampaignScoped_RealDB(t *testing.T) {
	dsn := startPostgres(t)
	store, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()

	sess, err := store.CreateVoiceSession(ctx, campaignID)
	if err != nil {
		t.Fatalf("create voice session: %v", err)
	}
	if err := store.UpsertTranscriptLine(ctx, storage.TranscriptLine{
		VoiceSessionID: sess.ID, CampaignID: campaignID, LineID: "l1", Seq: 1,
		Who: "Bart", Kind: "npc", TS: time.Now(), Text: "I remember your promise, traveler.",
	}); err != nil {
		t.Fatalf("upsert transcript line: %v", err)
	}

	adapter := knowledge.New(store, store.PromptKG())
	liveCtx := session.NewContext(ctx, session.Identity{CampaignID: campaignID})

	hits, err := adapter.SearchTranscript(liveCtx, "promise", 10)
	if err != nil {
		t.Fatalf("SearchTranscript: %v", err)
	}
	if len(hits) != 1 || hits[0].Who != "Bart" || hits[0].Kind != "npc" {
		t.Fatalf("hits = %+v, want the one Bart line", hits)
	}

	// No active session → the campaign-scoped reads error, never read cross-campaign.
	idle := knowledge.New(store, store.PromptKG())
	if _, err := idle.SearchTranscript(ctx, "promise", 10); !errors.Is(err, knowledge.ErrNoActiveSession) {
		t.Errorf("SearchTranscript idle = %v, want ErrNoActiveSession", err)
	}
	if _, err := idle.SearchFacts(ctx, "duke", 10); !errors.Is(err, knowledge.ErrNoActiveSession) {
		t.Errorf("SearchFacts idle = %v, want ErrNoActiveSession", err)
	}
}
