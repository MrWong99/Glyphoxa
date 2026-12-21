//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// TestMigration00073_KnowledgeProposalSurface pins migration 00073 (#646,
// ADR-0052/0062/0074): adds knowledge_proposal.surface (NOT NULL, DEFAULT
// 'chat', CHECK IN ('voice', 'chat', 'open_planning_call')). Legacy rows and
// pre-00073 inserts default fail-closed to 'chat' so GM secrets are never
// echoed into player-audible voice surfaces. Down drops the column cleanly
// while keeping every proposal row.
func TestMigration00073_KnowledgeProposalSurface(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 71); err != nil {
		t.Fatalf("migrate up to 00071: %v", err)
	}

	tenantID, err := st.CreateTenant(ctx, "Surface Co")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	campaignID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Surface Campaign", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	butler, err := st.GetButler(ctx, campaignID)
	if err != nil {
		t.Fatalf("GetButler: %v", err)
	}

	payload, err := json.Marshal(tool.ProposedWrite{
		V: kgvocab.ProposalWriteVersion, Kind: kgvocab.KindFact,
		Subject: "Bart", AspectKey: kgvocab.DefaultAspectKey, Fact: "legacy secret",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	// Pre-00073 insert verbatim: must succeed both before and after 00073.
	const oldInsert = `INSERT INTO knowledge_proposal (campaign_id, authoring_agent_id, proposed_write)
		VALUES ($1, $2, $3) RETURNING id`
	var beforeID uuid.UUID
	if err := pool.QueryRow(ctx, oldInsert, campaignID, butler.ID, payload).Scan(&beforeID); err != nil {
		t.Fatalf("seed proposal on 00071 schema: %v", err)
	}

	if _, err := provider.UpTo(ctx, 73); err != nil {
		t.Fatalf("apply 00073: %v", err)
	}

	// Existing rows default fail-closed to 'chat'.
	got, err := st.GetPendingKnowledgeProposal(ctx, campaignID, beforeID)
	if err != nil {
		t.Fatalf("GetPendingKnowledgeProposal after 00073: %v", err)
	}
	if got.Surface != storage.ProposalSurfaceChat {
		t.Errorf("legacy row surface = %q, want %q (fail-closed default)", got.Surface, storage.ProposalSurfaceChat)
	}

	// An older binary's INSERT (omitting surface) still works and defaults to 'chat'.
	var viaOldID uuid.UUID
	if err := pool.QueryRow(ctx, oldInsert, campaignID, butler.ID, payload).Scan(&viaOldID); err != nil {
		t.Fatalf("pre-00073 insert on 00073 schema: %v", err)
	}
	gotOld, err := st.GetPendingKnowledgeProposal(ctx, campaignID, viaOldID)
	if err != nil {
		t.Fatalf("GetPendingKnowledgeProposal(viaOld): %v", err)
	}
	if gotOld.Surface != storage.ProposalSurfaceChat {
		t.Errorf("older-binary insert surface = %q, want %q", gotOld.Surface, storage.ProposalSurfaceChat)
	}

	// All three known surfaces persist and round-trip; empty surface fails closed
	// to 'chat'; invalid non-empty surface is rejected.
	for _, want := range []storage.ProposalSurface{
		storage.ProposalSurfaceVoice,
		storage.ProposalSurfaceChat,
		storage.ProposalSurfaceOpenPlanningCall,
	} {
		if err := st.CreateKnowledgeProposal(ctx, campaignID, butler.ID, payload, want); err != nil {
			t.Fatalf("CreateKnowledgeProposal(%q): %v", want, err)
		}
	}
	if err := st.CreateKnowledgeProposal(ctx, campaignID, butler.ID, payload, ""); err != nil {
		t.Fatalf("CreateKnowledgeProposal(empty): %v", err)
	}
	if err := st.CreateKnowledgeProposal(ctx, campaignID, butler.ID, payload, "unknown"); err == nil {
		t.Error("CreateKnowledgeProposal(unknown) succeeded, want error")
	}

	pending, err := st.ListPendingKnowledgeProposals(ctx, campaignID)
	if err != nil {
		t.Fatalf("ListPendingKnowledgeProposals: %v", err)
	}
	if len(pending) != 6 {
		t.Fatalf("pending count = %d, want 6", len(pending))
	}
	wantSurfaces := []storage.ProposalSurface{
		storage.ProposalSurfaceChat,             // legacy beforeID
		storage.ProposalSurfaceChat,             // viaOldID
		storage.ProposalSurfaceVoice,            // explicit voice
		storage.ProposalSurfaceChat,             // explicit chat
		storage.ProposalSurfaceOpenPlanningCall, // explicit open_planning_call
		storage.ProposalSurfaceChat,             // empty -> fail-closed chat
	}
	for i, want := range wantSurfaces {
		if pending[i].Surface != want {
			t.Errorf("pending[%d].Surface = %q, want %q", i, pending[i].Surface, want)
		}
	}

	// Database constraints enforce NOT NULL and the CHECK whitelist.
	if _, err := pool.Exec(ctx, `UPDATE knowledge_proposal SET surface = NULL WHERE id = $1`, beforeID); err == nil {
		t.Error("surface accepted NULL, want NOT NULL refusal")
	}
	if _, err := pool.Exec(ctx, `UPDATE knowledge_proposal SET surface = 'bogus' WHERE id = $1`, beforeID); err == nil {
		t.Error("surface accepted 'bogus', want CHECK refusal")
	}

	// Down drops the column while preserving every proposal row.
	if _, err := provider.DownTo(ctx, 71); err != nil {
		t.Fatalf("roll 00073 back: %v", err)
	}
	var cols int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_schema = current_schema() AND table_name = 'knowledge_proposal' AND column_name = 'surface'`,
	).Scan(&cols); err != nil {
		t.Fatalf("check column after down: %v", err)
	}
	if cols != 0 {
		t.Error("Down left surface column on knowledge_proposal")
	}
	var count int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM knowledge_proposal WHERE campaign_id = $1`, campaignID,
	).Scan(&count); err != nil {
		t.Fatalf("count proposals after down: %v", err)
	}
	if count != 6 {
		t.Errorf("proposals after down = %d, want all 6 kept", count)
	}

	// Re-applying 00073 works cleanly and defaults existing rows to 'chat'.
	if _, err := provider.UpTo(ctx, 73); err != nil {
		t.Fatalf("re-apply 00073: %v", err)
	}
	gotAgain, err := st.GetPendingKnowledgeProposal(ctx, campaignID, beforeID)
	if err != nil {
		t.Fatalf("GetPendingKnowledgeProposal after second up: %v", err)
	}
	if gotAgain.Surface != storage.ProposalSurfaceChat {
		t.Errorf("surface after second up = %q, want %q", gotAgain.Surface, storage.ProposalSurfaceChat)
	}
}
