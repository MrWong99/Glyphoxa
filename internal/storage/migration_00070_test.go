//go:build integration

package storage_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestMigration00070_PlanningThreadOpenCallSpeech pins the schema change behind
// the open-call mark of a Planning Thread (ADR-0074): 00070 adds
// planning_thread.open_call_speech, not null, default false, and does NOT
// back-mark a thread that existed before it. A binary from before the column
// keeps working on the migrated schema (its thread insert names no such column
// and its reads list their columns), and the Down drops the column and nothing
// else.
func TestMigration00070_PlanningThreadOpenCallSpeech(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 69); err != nil {
		t.Fatalf("migrate up to 00069: %v", err)
	}
	tenantID, err := st.CreateTenant(ctx, "Seeded Co")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	campaignID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Seeded Campaign", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	// The insert of a binary from before 00070, verbatim: it must work on both
	// sides of the migration.
	const oldInsert = `INSERT INTO planning_thread (campaign_id, title) VALUES ($1, $2) RETURNING id`
	var before uuid.UUID
	if err := pool.QueryRow(ctx, oldInsert, campaignID, "from before the column").Scan(&before); err != nil {
		t.Fatalf("seed a thread on the 00069 schema: %v", err)
	}
	// Before 00070 the column does not exist: this is the migration's job.
	if err := st.MarkPlanningThreadOpenCall(ctx, campaignID, before); err == nil {
		t.Fatal("MarkPlanningThreadOpenCall succeeded on a schema without 00070")
	}

	if _, err := provider.UpTo(ctx, 70); err != nil {
		t.Fatalf("apply 00070: %v", err)
	}
	// No backfill: a thread from before the column reads unmarked.
	got, err := st.GetPlanningThread(ctx, campaignID, before)
	if err != nil {
		t.Fatalf("GetPlanningThread after 00070: %v", err)
	}
	if got.OpenCallSpeech {
		t.Error("00070 marked an existing thread; existing threads are not back-marked")
	}
	// An older binary's insert still lands, unmarked.
	var viaOld uuid.UUID
	if err := pool.QueryRow(ctx, oldInsert, campaignID, "older binary").Scan(&viaOld); err != nil {
		t.Fatalf("the pre-00070 insert on the 00070 schema: %v", err)
	}
	if got, err := st.GetPlanningThread(ctx, campaignID, viaOld); err != nil || got.OpenCallSpeech {
		t.Errorf("thread inserted without the column = %+v, err %v; want unmarked", got, err)
	}
	// The column refuses NULL: "unknown" is not a state the export gate handles.
	if _, err := pool.Exec(ctx, `UPDATE planning_thread SET open_call_speech = NULL WHERE id = $1`, before); err == nil {
		t.Error("open_call_speech accepted NULL, want NOT NULL")
	}
	if err := st.MarkPlanningThreadOpenCall(ctx, campaignID, before); err != nil {
		t.Fatalf("MarkPlanningThreadOpenCall after 00070: %v", err)
	}

	if _, err := provider.DownTo(ctx, 69); err != nil {
		t.Fatalf("roll 00070 back: %v", err)
	}
	var columns int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_schema = current_schema() AND table_name = 'planning_thread' AND column_name = 'open_call_speech'`,
	).Scan(&columns); err != nil {
		t.Fatalf("read columns after down: %v", err)
	}
	if columns != 0 {
		t.Error("the Down left open_call_speech on planning_thread")
	}
	var threads int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM planning_thread WHERE campaign_id = $1`, campaignID).Scan(&threads); err != nil {
		t.Fatalf("count threads after down: %v", err)
	}
	if threads != 2 {
		t.Errorf("threads after down = %d, want both kept", threads)
	}

	// The mark does not survive a Down: a second Up starts every thread
	// unmarked again, which is the documented cost of rolling the schema back.
	if _, err := provider.UpTo(ctx, 70); err != nil {
		t.Fatalf("re-apply 00070: %v", err)
	}
	if got, err := st.GetPlanningThread(ctx, campaignID, before); err != nil || got.OpenCallSpeech {
		t.Errorf("thread after the second up = %+v, err %v; want unmarked", got, err)
	}
}
