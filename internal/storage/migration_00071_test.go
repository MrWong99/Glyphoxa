//go:build integration

package storage_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// planningRowInsert writes a planning row the way no Store function does: with
// a free status and an optional thread and voice_sessions binding, so the
// constraints of 00071 can be probed directly.
const planningRowInsert = `INSERT INTO voice_session_intents
	   (tenant_id, campaign_id, kind, status, thread_id, voice_session_id)
	 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`

// TestMigration00071_PlanningCallIntents pins the schema change that lets a
// Planning Call cross the claim plane (ADR-0074, ADR-0057): 00071 keeps every
// existing row a Voice Session Intent, an older binary's insert works on both
// sides of it, a planning row can be neither 'pending' nor 'live' nor bound to
// a voice_sessions row, its thread must belong to its Campaign and takes the
// row with it, a Tenant has one offer at a time, and the Down restores the old
// shape without leaving a planning row behind.
func TestMigration00071_PlanningCallIntents(t *testing.T) {
	dsn := startEmptyPostgres(t)
	db := openSQL(t, dsn)
	pool := openPool(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	provider, err := storage.NewMigrationProvider(db)
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 70); err != nil {
		t.Fatalf("migrate up to 00070: %v", err)
	}
	tenantID, campaignID, threadID := planningSeed(t, pool)

	// The insert of a binary from before 00071, verbatim: it must work on both
	// sides of the migration. Three rows of an older fleet, in a status each.
	oldInsert := func(tenantID, campaignID uuid.UUID) uuid.UUID {
		t.Helper()
		got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyInsertIntent, tenantID, campaignID, ""))
		if err != nil {
			t.Fatalf("the pre-00071 insert: %v", err)
		}
		if got.Status != "pending" {
			t.Fatalf("the pre-00071 insert wrote status %q, want pending", got.Status)
		}
		return got.ID
	}
	before := map[string]uuid.UUID{}
	for _, status := range []string{"pending", "live", "done"} {
		tn, camp, _ := planningSeed(t, pool)
		id := oldInsert(tn, camp)
		if _, err := pool.Exec(ctx, `UPDATE voice_session_intents SET status = $2 WHERE id = $1`, id, status); err != nil {
			t.Fatalf("seed a %s row on the 00070 schema: %v", status, err)
		}
		before[status] = id
	}
	// Before 00071 there is nothing to write a call start into.
	if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); err == nil {
		t.Fatal("CreatePlanningCallIntent succeeded on a schema without 00071")
	}

	hasColumn := func(column string) bool {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.columns
			  WHERE table_schema = current_schema() AND table_name = 'voice_session_intents' AND column_name = $1`,
			column).Scan(&n); err != nil {
			t.Fatalf("read columns: %v", err)
		}
		return n == 1
	}
	hasIndex := func(name string) bool {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1`, name).Scan(&n); err != nil {
			t.Fatalf("read indexes: %v", err)
		}
		return n == 1
	}

	// The Up gives up instead of queueing behind a long reader. A backup's
	// pg_dump holds ACCESS SHARE on the table for its whole run; every
	// heartbeat of the claim plane would queue behind a waiting ALTER.
	reader, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin reader: %v", err)
	}
	if _, err := reader.Exec(ctx, `LOCK TABLE voice_session_intents IN ACCESS SHARE MODE`); err != nil {
		t.Fatalf("take ACCESS SHARE: %v", err)
	}
	began := time.Now()
	_, upErr := provider.UpTo(ctx, 71)
	waited := time.Since(began)
	if err := reader.Rollback(ctx); err != nil {
		t.Fatalf("release the reader: %v", err)
	}
	if upErr == nil {
		t.Fatal("00071 applied while another transaction held the table")
	}
	if waited < 4*time.Second || waited > 20*time.Second {
		t.Errorf("00071 gave up after %v, want about the 5s lock_timeout", waited)
	}
	if hasColumn("kind") || hasIndex("voice_session_intents_one_offer_per_tenant") {
		t.Fatal("a failed 00071 left part of itself behind")
	}
	if version, err := provider.GetDBVersion(ctx); err != nil || version != 70 {
		t.Fatalf("schema version after the failed Up = (%d, %v), want 70", version, err)
	}

	if _, err := provider.UpTo(ctx, 71); err != nil {
		t.Fatalf("apply 00071: %v", err)
	}

	// Every row from before is a Voice Session Intent, in the status it had.
	for status, id := range before {
		got := mustGetIntent(t, st, id)
		if got.Kind != storage.VoiceIntentKindSession || string(got.Status) != status ||
			got.ThreadID.Valid || got.OpenToAll || got.CallState != "" || got.CallActivity != "" {
			t.Errorf("row from before 00071 (%s) = %+v, want an unchanged session row", status, got)
		}
	}
	// An older binary's insert still lands, as a session row.
	if got := mustGetIntent(t, st, oldInsert(tenantID, campaignID)); got.Kind != storage.VoiceIntentKindSession || got.Status != storage.VoiceIntentPending {
		t.Errorf("row of the pre-00071 insert on the 00071 schema = (%q, %q), want (session, pending)", got.Kind, got.Status)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM voice_session_intents WHERE tenant_id = $1`, tenantID); err != nil {
		t.Fatalf("clear tenant: %v", err)
	}

	// What no writer can store.
	vsID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO voice_sessions (id, campaign_id, status) VALUES ($1, $2, 'ended')`, vsID, campaignID); err != nil {
		t.Fatalf("insert voice session: %v", err)
	}
	thread := uuid.NullUUID{UUID: threadID, Valid: true}
	for _, c := range []struct {
		name    string
		kind    string
		status  string
		thread  uuid.NullUUID
		session uuid.NullUUID
	}{
		{"a planning row in pending", "planning", "pending", thread, uuid.NullUUID{}},
		{"a planning row in live", "planning", "live", thread, uuid.NullUUID{}},
		{"a planning row in a status nobody knows", "planning", "paused", thread, uuid.NullUUID{}},
		{"a planning row bound to a voice_sessions row", "planning", "claimed", thread, uuid.NullUUID{UUID: vsID, Valid: true}},
		{"a planning row without a thread", "planning", "offered", uuid.NullUUID{}, uuid.NullUUID{}},
		{"a session row in offered", "session", "offered", uuid.NullUUID{}, uuid.NullUUID{}},
	} {
		var id uuid.UUID
		err := pool.QueryRow(ctx, planningRowInsert, tenantID, campaignID, c.kind, c.status, c.thread, c.session).Scan(&id)
		if sqlState(err) != "23514" {
			t.Errorf("%s: err = %v, want a CHECK violation (23514)", c.name, err)
		}
	}
	// Every status a planning row does move through is accepted.
	for _, status := range []string{"offered", "claimed", "done", "failed", "dead"} {
		var id uuid.UUID
		if err := pool.QueryRow(ctx, planningRowInsert, tenantID, campaignID, "planning", status, thread, uuid.NullUUID{}).Scan(&id); err != nil {
			t.Errorf("a planning row in %s: %v", status, err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM voice_session_intents WHERE id = $1`, id); err != nil {
			t.Fatalf("delete probe row: %v", err)
		}
	}

	// The thread must be one of the row's Campaign.
	_, otherCampaign, otherThread := planningSeed(t, pool)
	var id uuid.UUID
	err = pool.QueryRow(ctx, planningRowInsert, tenantID, campaignID, "planning", "offered",
		uuid.NullUUID{UUID: otherThread, Valid: true}, uuid.NullUUID{}).Scan(&id)
	if sqlState(err) != "23503" {
		t.Errorf("a thread of another Campaign (%s): err = %v, want a foreign-key violation (23503)", otherCampaign, err)
	}

	// One offer per Tenant, and the offer is outside the one-live index: an
	// older binary's insert goes through beside it.
	offer, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", true)
	if err != nil {
		t.Fatalf("CreatePlanningCallIntent after 00071: %v", err)
	}
	err = pool.QueryRow(ctx, planningRowInsert, tenantID, campaignID, "planning", "offered", thread, uuid.NullUUID{}).Scan(&id)
	if sqlState(err) != "23505" {
		t.Errorf("a second offer: err = %v, want a unique violation (23505)", err)
	}
	sessionIntent := oldInsert(tenantID, campaignID)
	// With the presence taken the offer cannot become the call.
	_, err = pool.Exec(ctx, `UPDATE voice_session_intents SET status = 'claimed' WHERE id = $1`, offer.ID)
	if sqlState(err) != "23505" {
		t.Errorf("claiming an offer under a pending Voice Session Intent: err = %v, want 23505", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM voice_session_intents WHERE id = $1`, sessionIntent); err != nil {
		t.Fatalf("delete session intent: %v", err)
	}
	// And a claimed call refuses the older binary's insert.
	if _, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); err != nil {
		t.Fatalf("ClaimPlanningCallIntent: %v", err)
	}
	if _, err := scanLegacyIntent(pool.QueryRow(ctx, legacyInsertIntent, tenantID, campaignID, "")); sqlState(err) != "23505" {
		t.Errorf("the pre-00071 insert during a claimed call: err = %v, want 23505", err)
	}

	// Deleting the thread takes the call's row with it.
	if err := st.DeletePlanningThread(ctx, campaignID, threadID); err != nil {
		t.Fatalf("DeletePlanningThread: %v", err)
	}
	if _, err := st.GetVoiceSessionIntent(ctx, offer.ID); err == nil {
		t.Error("the call's row outlived its thread")
	}

	// Down: planning rows go, session rows stay, the old shape is back.
	threadID = planningThread(t, pool, campaignID)
	thread = uuid.NullUUID{UUID: threadID, Valid: true}
	for _, status := range []string{"offered", "claimed", "done"} {
		if err := pool.QueryRow(ctx, planningRowInsert, tenantID, campaignID, "planning", status, thread, uuid.NullUUID{}).Scan(&id); err != nil {
			t.Fatalf("seed a %s planning row: %v", status, err)
		}
	}
	if _, err := provider.DownTo(ctx, 70); err != nil {
		t.Fatalf("roll 00071 back: %v", err)
	}
	for _, column := range []string{"kind", "thread_id", "open_to_all", "call_state", "call_activity"} {
		if hasColumn(column) {
			t.Errorf("the Down left column %s", column)
		}
	}
	for _, index := range []string{"voice_session_intents_one_offer_per_tenant", "voice_session_intents_planning_tenant_idx"} {
		if hasIndex(index) {
			t.Errorf("the Down left index %s", index)
		}
	}
	if !hasIndex("voice_session_intents_one_live_per_tenant") {
		t.Error("the Down dropped the one-live index, which 00071 does not own")
	}
	var constraints int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_constraint
		  WHERE conrelid = 'voice_session_intents'::regclass
		    AND conname IN ('voice_session_intents_thread_fk', 'voice_session_intents_planning_shape', 'voice_session_intents_offered_is_planning')`,
	).Scan(&constraints); err != nil {
		t.Fatalf("read constraints: %v", err)
	}
	if constraints != 0 {
		t.Errorf("the Down left %d of the three constraints", constraints)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM voice_session_intents`).Scan(&rows); err != nil {
		t.Fatalf("count rows after down: %v", err)
	}
	if rows != len(before) {
		t.Errorf("rows after the Down = %d, want the %d session rows from before and no planning row", rows, len(before))
	}
	for status, id := range before {
		got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyGetIntent, id))
		if err != nil || got.Status != status {
			t.Errorf("session row (%s) after the Down = (%q, %v)", status, got.Status, err)
		}
	}
	// The older binary keeps working on the rolled-back schema, and a row it
	// writes there is a session row after the next Up.
	between := oldInsert(tenantID, campaignID)
	if _, err := provider.UpTo(ctx, 71); err != nil {
		t.Fatalf("re-apply 00071: %v", err)
	}
	if got := mustGetIntent(t, st, between); got.Kind != storage.VoiceIntentKindSession {
		t.Errorf("row written between the Down and the second Up has kind %q, want session", got.Kind)
	}
}

// TestMigration00071_DownLeavesNoPlanningRow runs the Down while planning rows
// are being written. Without its kind column a planning row would read as a
// Voice Session Intent, so none may survive: a write either commits before the
// Down takes the table, and is deleted by it, or runs after and fails on the
// missing column.
func TestMigration00071_DownLeavesNoPlanningRow(t *testing.T) {
	// Pin schema version 00071 before launching concurrent writers so DownTo(70)
	// rolls back ONLY migration 00071 instead of also rolling back later
	// migrations (e.g. 00075 dropping FK tables referencing tenant/campaign,
	// which deadlocks against concurrent voice_session_intents INSERTs).
	dsn := startEmptyPostgres(t)
	pool := openPool(t, dsn)
	ctx := context.Background()
	provider, err := storage.NewMigrationProvider(openSQL(t, dsn))
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.UpTo(ctx, 71); err != nil {
		t.Fatalf("migrate up to 00071: %v", err)
	}
	tenantID, campaignID, threadID := planningSeed(t, pool)

	// Writers of settled planning rows: no unique index limits them, so they
	// can write without pause on both sides of the Down.
	const writers = 4
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		written []uuid.UUID
		stop    atomic.Bool
		refused atomic.Int64
	)
	thread := uuid.NullUUID{UUID: threadID, Valid: true}
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				var id uuid.UUID
				err := pool.QueryRow(ctx, planningRowInsert, tenantID, campaignID, "planning", "done", thread, uuid.NullUUID{}).Scan(&id)
				if err != nil {
					refused.Add(1)
					continue
				}
				mu.Lock()
				written = append(written, id)
				mu.Unlock()
			}
		}()
	}

	// Let the writers get going, roll back under them, and keep them writing
	// for a moment against the old schema.
	time.Sleep(300 * time.Millisecond)
	_, downErr := provider.DownTo(ctx, 70)
	time.Sleep(300 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
	if downErr != nil {
		t.Fatalf("roll 00071 back under writers: %v", downErr)
	}
	if len(written) == 0 || refused.Load() == 0 {
		t.Fatalf("the race did not happen: %d rows written before the Down, %d writes refused after it", len(written), refused.Load())
	}

	var survivors int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM voice_session_intents WHERE id = ANY($1)`, written).Scan(&survivors); err != nil {
		t.Fatalf("count survivors: %v", err)
	}
	if survivors != 0 {
		t.Fatalf("%d of %d planning rows survived the Down", survivors, len(written))
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM voice_session_intents`).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 0 {
		t.Fatalf("%d rows on the plane after the Down, want none", rows)
	}
}
