//go:build integration

package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// The statements below are the claim-plane SQL of the releases before Planning
// Calls reached it, copied from internal/storage/voiceintent.go at v0.27.0.
// That file is identical at v0.26.1, and the status predicates have been these
// literals in every revision since the table was added. They are frozen here
// on purpose: a Voice Instance or web tier of an older release keeps issuing
// exactly these against a database a newer release has written planning rows
// into (a rollout, a rollback, a mixed fleet). Do not update them when the
// Store's queries change; they pin what released binaries do.
const (
	legacyIntentColumns = `
	id, tenant_id, campaign_id, voice_channel_id, status, instance_id, voice_session_id,
	stop_requested, last_error, created_at, claimed_at, heartbeat_at, ended_at`

	legacyInsertIntent = `INSERT INTO voice_session_intents (tenant_id, campaign_id, voice_channel_id)
		 VALUES ($1, $2, $3)
		 RETURNING ` + legacyIntentColumns

	legacyClaimIntent = `UPDATE voice_session_intents
		    SET status = 'claimed',
		        instance_id = $1,
		        claimed_at = now(),
		        heartbeat_at = now()
		  WHERE id = (
		        SELECT id FROM voice_session_intents
		         WHERE status = 'pending'
		         ORDER BY created_at, id
		         FOR UPDATE SKIP LOCKED
		         LIMIT 1
		  )
		 RETURNING ` + legacyIntentColumns

	legacyMarkLive = `UPDATE voice_session_intents
		    SET status = 'live',
		        voice_session_id = $3,
		        heartbeat_at = now()
		  WHERE id = $1 AND instance_id = $2 AND status = 'claimed'
		 RETURNING ` + legacyIntentColumns

	legacyHeartbeat = `UPDATE voice_session_intents
		    SET heartbeat_at = now()
		  WHERE id = $1 AND instance_id = $2 AND status IN ('claimed', 'live')
		 RETURNING stop_requested`

	legacyRequestStop = `UPDATE voice_session_intents
		    SET status = CASE WHEN status = 'pending' THEN 'done' ELSE status END,
		        stop_requested = true,
		        ended_at = CASE WHEN status = 'pending' THEN now() ELSE ended_at END
		  WHERE id = $1 AND status IN ('pending', 'claimed', 'live')
		 RETURNING ` + legacyIntentColumns

	legacyFinish = `UPDATE voice_session_intents
		    SET status = $3, last_error = $4, ended_at = now()
		  WHERE id = $1 AND instance_id = $2 AND status IN ('claimed', 'live')
		 RETURNING ` + legacyIntentColumns

	legacyRelease = `UPDATE voice_session_intents
		    SET status = 'pending', instance_id = '', claimed_at = NULL, heartbeat_at = NULL
		  WHERE id = $1 AND instance_id = $2 AND status = 'claimed' AND NOT stop_requested`

	legacyReap = `UPDATE voice_session_intents
		    SET status = 'dead',
		        last_error = CASE WHEN last_error = '' THEN 'worker heartbeat expired' ELSE last_error END,
		        ended_at = now()
		  WHERE status IN ('claimed', 'live')
		    AND heartbeat_at < now() - make_interval(secs => $1)`

	legacyReconcile = `UPDATE voice_sessions vs
		    SET ended_at = now(), status = $1, end_reason = $2
		  WHERE vs.status = $3
		    AND (
		         EXISTS (
		               SELECT 1 FROM voice_session_intents i
		                WHERE i.voice_session_id = vs.id
		                  AND i.status IN ('dead', 'done', 'failed')
		         )
		         OR NOT EXISTS (
		               SELECT 1 FROM voice_session_intents i
		                WHERE i.campaign_id = vs.campaign_id
		                  AND i.status IN ('pending', 'claimed', 'live')
		         )
		    )`

	legacyReapOne = `UPDATE voice_session_intents
		    SET status = 'dead',
		        last_error = CASE WHEN last_error = '' THEN 'worker heartbeat expired' ELSE last_error END,
		        ended_at = now()
		  WHERE id = $1
		    AND status IN ('claimed', 'live')
		    AND heartbeat_at < now() - make_interval(secs => $2)`

	legacyGetIntent = `SELECT ` + legacyIntentColumns + ` FROM voice_session_intents WHERE id = $1`

	legacyCampaignLive = `SELECT 1 FROM voice_session_intents
		  WHERE campaign_id = $1 AND status IN ('pending', 'claimed', 'live')
		  LIMIT 1`

	legacyAnyLive = `SELECT 1 FROM voice_session_intents
		  WHERE status IN ('pending', 'claimed', 'live') LIMIT 1`

	legacyLiveForTenant = `SELECT ` + legacyIntentColumns + `
		   FROM voice_session_intents
		  WHERE tenant_id = $1 AND status IN ('pending', 'claimed', 'live')
		  ORDER BY created_at DESC
		  LIMIT 1`
)

// legacyIntent is what a released binary scans from legacyIntentColumns.
type legacyIntent struct {
	ID             uuid.UUID
	TenantID       uuid.UUID
	CampaignID     uuid.UUID
	VoiceChannelID string
	Status         string
	InstanceID     string
	VoiceSessionID uuid.NullUUID
	StopRequested  bool
	LastError      string
	CreatedAt      time.Time
	ClaimedAt      *time.Time
	HeartbeatAt    *time.Time
	EndedAt        *time.Time
}

func scanLegacyIntent(row pgx.Row) (legacyIntent, error) {
	var v legacyIntent
	err := row.Scan(
		&v.ID, &v.TenantID, &v.CampaignID, &v.VoiceChannelID, &v.Status, &v.InstanceID, &v.VoiceSessionID,
		&v.StopRequested, &v.LastError, &v.CreatedAt, &v.ClaimedAt, &v.HeartbeatAt, &v.EndedAt,
	)
	return v, err
}

// legacyExists runs one of the frozen `SELECT 1` reads.
func legacyExists(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) bool {
	t.Helper()
	var one int
	err := pool.QueryRow(context.Background(), sql, args...).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		t.Fatalf("legacy read: %v", err)
	}
	return true
}

// TestLegacyBinariesAgainstPlanningRows is the pin of the rule the split
// design rests on: a binary of an older release must never run a Planning
// Call as a Voice Session, and must never be left holding or blocking the
// Tenant's voice presence because of one. It runs the released SQL, verbatim,
// against planning rows in every status.
func TestLegacyBinariesAgainstPlanningRows(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	const oldWorker = "old-vi-1"
	const expiry = 30 * time.Second

	// One planning row in every status, each in a Tenant of its own.
	settledCall := func(status storage.VoiceSessionIntentStatus) storage.VoiceSessionIntent {
		t.Helper()
		c := startedCall(t, pool, st, "new-vi-1")
		done, err := st.FinishVoiceSessionIntent(ctx, c.ID, "new-vi-1", status, "stopped")
		if err != nil {
			t.Fatalf("finish %s: %v", status, err)
		}
		return done
	}
	done := settledCall(storage.VoiceIntentDone)
	failed := settledCall(storage.VoiceIntentFailed)
	dead := startedCall(t, pool, st, "new-vi-1")
	ageIntent(t, pool, dead.ID, "heartbeat_at", time.Minute)
	if ok, err := st.ReapVoiceSessionIntentIfExpired(ctx, dead.ID, expiry); err != nil || !ok {
		t.Fatalf("reap = (%v, %v)", ok, err)
	}
	fresh := startedCall(t, pool, st, "new-vi-1")
	stale := startedCall(t, pool, st, "new-vi-gone")
	ageIntent(t, pool, stale.ID, "heartbeat_at", time.Minute)
	admission := claimedCall(t, pool, st, "new-vi-1")
	offered := offerCall(t, pool, st)
	// Past the new claim's window, so no planning claim below can take it. No
	// released statement looks at the age of an offer.
	ageIntent(t, pool, offered.ID, "created_at", storage.PlanningCallOfferClaimWindow+time.Second)
	all := map[string]storage.VoiceSessionIntent{
		"offered": offered, "claimed in admission": admission, "claimed": fresh, "claimed, stale": stale,
		"done": done, "failed": failed, "dead": dead,
	}
	for name, row := range all {
		all[name] = mustGetIntent(t, st, row.ID)
	}
	if all["dead"].Status != storage.VoiceIntentDead || all["offered"].Status != storage.VoiceIntentOffered {
		t.Fatalf("fixture: dead row is %q, offered row is %q", all["dead"].Status, all["offered"].Status)
	}

	t.Run("the old claim takes no planning row", func(t *testing.T) {
		for range 3 {
			got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyClaimIntent, oldWorker))
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("old claim = (%s %q, %v), want no row", got.ID, got.Status, err)
			}
		}
		for name, row := range all {
			if got := mustGetIntent(t, st, row.ID); got.InstanceID == oldWorker {
				t.Errorf("the old claim took the %s planning row", name)
			}
		}
	})

	t.Run("no write can make a planning row claimable or live", func(t *testing.T) {
		vsID := uuid.New()
		if _, err := pool.Exec(ctx,
			`INSERT INTO voice_sessions (id, campaign_id, status) VALUES ($1, $2, 'ended')`, vsID, fresh.CampaignID); err != nil {
			t.Fatalf("insert voice session: %v", err)
		}
		for name, row := range all {
			for _, status := range []string{"pending", "live"} {
				_, err := pool.Exec(ctx, `UPDATE voice_session_intents SET status = $2 WHERE id = $1`, row.ID, status)
				if sqlState(err) != "23514" {
					t.Errorf("%s row -> %s: err = %v, want a CHECK violation (23514)", name, status, err)
				}
			}
			_, err := pool.Exec(ctx, `UPDATE voice_session_intents SET voice_session_id = $2 WHERE id = $1`, row.ID, vsID)
			if sqlState(err) != "23514" {
				t.Errorf("%s row bound to a voice_sessions row: err = %v, want 23514", name, err)
			}
		}

		// The old release-back and the old go-live, aimed at a claimed call with
		// the instance id that holds it: the fence passes and the CHECK refuses.
		_, err := pool.Exec(ctx, legacyRelease, admission.ID, "new-vi-1")
		if sqlState(err) != "23514" {
			t.Errorf("old release of a claimed call: err = %v, want 23514", err)
		}
		_, err = scanLegacyIntent(pool.QueryRow(ctx, legacyMarkLive, fresh.ID, "new-vi-1", vsID))
		if sqlState(err) != "23514" {
			t.Errorf("old mark-live of a claimed call: err = %v, want 23514", err)
		}
		// With its own instance id, which holds no planning row, neither matches.
		if tag, err := pool.Exec(ctx, legacyRelease, admission.ID, oldWorker); err != nil || tag.RowsAffected() != 0 {
			t.Errorf("old release under the old instance = (%d, %v), want no row", tag.RowsAffected(), err)
		}
		if _, err := scanLegacyIntent(pool.QueryRow(ctx, legacyMarkLive, fresh.ID, oldWorker, vsID)); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("old mark-live under the old instance: err = %v, want no row", err)
		}
		if _, err := scanLegacyIntent(pool.QueryRow(ctx, legacyFinish, fresh.ID, oldWorker, "failed", "x")); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("old finish under the old instance: err = %v, want no row", err)
		}
		var stop bool
		if err := pool.QueryRow(ctx, legacyHeartbeat, fresh.ID, oldWorker).Scan(&stop); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("old heartbeat under the old instance: err = %v, want no row", err)
		}
		for name, row := range all {
			got := mustGetIntent(t, st, row.ID)
			if got.Status != row.Status || got.VoiceSessionID.Valid || got.InstanceID != row.InstanceID {
				t.Errorf("%s row changed: status %q instance %q session %v", name, got.Status, got.InstanceID, got.VoiceSessionID)
			}
		}
	})

	t.Run("old reads see a claimed call and no other planning row", func(t *testing.T) {
		for name, row := range all {
			wantPresence := row.Status == storage.VoiceIntentClaimed
			got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyLiveForTenant, row.TenantID))
			if wantPresence && (err != nil || got.ID != row.ID || got.Status != "claimed") {
				t.Errorf("%s: old presence read = (%s %q, %v), want the call", name, got.ID, got.Status, err)
			}
			if !wantPresence && !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("%s: old presence read = (%s %q, %v), want no row", name, got.ID, got.Status, err)
			}
			if live := legacyExists(t, pool, legacyCampaignLive, row.CampaignID); live != wantPresence {
				t.Errorf("%s: old Campaign guard = %v, want %v", name, live, wantPresence)
			}
			// The old read by id lists its columns and still works.
			if got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyGetIntent, row.ID)); err != nil || got.Status != string(row.Status) {
				t.Errorf("%s: old read by id = (%q, %v), want %q", name, got.Status, err, row.Status)
			}
		}
		if !legacyExists(t, pool, legacyAnyLive) {
			t.Error("old any-live read = false with claimed calls on the plane")
		}
	})

	t.Run("the old insert: refused while a call is claimed, accepted while it is only offered", func(t *testing.T) {
		_, err := scanLegacyIntent(pool.QueryRow(ctx, legacyInsertIntent, fresh.TenantID, fresh.CampaignID, ""))
		if sqlState(err) != "23505" {
			t.Fatalf("old insert during a claimed call: err = %v, want 23505", err)
		}
		// A second Tenant with only an offer, so the shared rows stay as they are.
		onlyOffered := offerCall(t, pool, st)
		got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyInsertIntent, onlyOffered.TenantID, onlyOffered.CampaignID, ""))
		if err != nil || got.Status != "pending" {
			t.Fatalf("old insert during an offer = (%q, %v), want a pending row", got.Status, err)
		}
		if row := mustGetIntent(t, st, got.ID); row.Kind != storage.VoiceIntentKindSession || row.ThreadID.Valid {
			t.Fatalf("row of the old insert = (kind %q, thread %v), want a session row", row.Kind, row.ThreadID)
		}
		// The session wins: the old claim takes it, and the call's claim is refused.
		claimed, err := scanLegacyIntent(pool.QueryRow(ctx, legacyClaimIntent, oldWorker))
		if err != nil || claimed.ID != got.ID {
			t.Fatalf("old claim of its own row = (%s, %v), want %s", claimed.ID, err, got.ID)
		}
		if _, err := st.ClaimPlanningCallIntent(ctx, "new-vi-1"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("planning claim against an old session intent: err = %v, want ErrNotFound", err)
		}
		if n := presenceRows(t, pool, onlyOffered.TenantID); n != 1 {
			t.Fatalf("presence rows = %d, want the session's one", n)
		}
		// Clear the Tenant again: the reap case below must see only the rows of
		// this test's fixture.
		if _, err := pool.Exec(ctx, `DELETE FROM voice_session_intents WHERE tenant_id = $1`, onlyOffered.TenantID); err != nil {
			t.Fatalf("clear tenant: %v", err)
		}
	})

	t.Run("the old stop sets the flag on a claimed call and misses an offer", func(t *testing.T) {
		got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyRequestStop, fresh.ID))
		if err != nil || got.Status != "claimed" || !got.StopRequested || got.EndedAt != nil {
			t.Fatalf("old stop of a claimed call = (%+v, %v), want claimed with the flag", got, err)
		}
		if _, err := scanLegacyIntent(pool.QueryRow(ctx, legacyRequestStop, offered.ID)); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("old stop of an offer: err = %v, want no row", err)
		}
		// The hosting Voice Instance reads the flag on its next beat.
		if stop, err := st.BeatPlanningCallIntent(ctx, fresh.ID, "new-vi-1", "live", "idle"); err != nil || !stop {
			t.Fatalf("beat after the old stop = (%v, %v), want (true, nil)", stop, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE voice_session_intents SET stop_requested = false WHERE id = $1`, fresh.ID); err != nil {
			t.Fatalf("clear the flag: %v", err)
		}
	})

	t.Run("the old reconcile defers to a claimed call and to nothing else", func(t *testing.T) {
		running := func(campaignID uuid.UUID) uuid.UUID {
			t.Helper()
			id := uuid.New()
			if _, err := pool.Exec(ctx,
				`INSERT INTO voice_sessions (id, campaign_id, status) VALUES ($1, $2, 'running')`, id, campaignID); err != nil {
				t.Fatalf("insert running voice session: %v", err)
			}
			return id
		}
		underCall := running(fresh.CampaignID)
		underOffer := running(offered.CampaignID)
		if _, err := pool.Exec(ctx, legacyReconcile,
			storage.VoiceSessionEnded, storage.VoiceSessionReasonOrphaned, storage.VoiceSessionRunning); err != nil {
			t.Fatalf("old reconcile: %v", err)
		}
		status := func(id uuid.UUID) string {
			t.Helper()
			var s string
			if err := pool.QueryRow(ctx, `SELECT status FROM voice_sessions WHERE id = $1`, id).Scan(&s); err != nil {
				t.Fatalf("read voice session: %v", err)
			}
			return s
		}
		if got := status(underCall); got != string(storage.VoiceSessionRunning) {
			t.Errorf("orphan in a Campaign with a claimed call = %q, want it deferred", got)
		}
		if got := status(underOffer); got != string(storage.VoiceSessionEnded) {
			t.Errorf("orphan in a Campaign with only an offer = %q, want it closed", got)
		}
	})

	t.Run("the old reapers take a stale claimed call and nothing else", func(t *testing.T) {
		// Beat the two living calls, so only the stale one is past the expiry
		// however long the cases above took.
		if _, err := pool.Exec(ctx,
			`UPDATE voice_session_intents SET heartbeat_at = now() WHERE id = ANY($1)`,
			[]uuid.UUID{fresh.ID, admission.ID}); err != nil {
			t.Fatalf("beat the living calls: %v", err)
		}
		for name, row := range map[string]storage.VoiceSessionIntent{"claimed": fresh, "offered": offered, "claimed in admission": admission} {
			tag, err := pool.Exec(ctx, legacyReapOne, row.ID, expiry.Seconds())
			if err != nil || tag.RowsAffected() != 0 {
				t.Errorf("old single reap of the %s row = (%d, %v), want no row", name, tag.RowsAffected(), err)
			}
		}
		tag, err := pool.Exec(ctx, legacyReap, expiry.Seconds())
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("old reap = (%d, %v), want only the stale call", tag.RowsAffected(), err)
		}
		got := mustGetIntent(t, st, stale.ID)
		if got.Status != storage.VoiceIntentDead || got.EndedAt == nil || got.LastError == "" {
			t.Fatalf("stale call after the old reap = %+v, want dead", got)
		}
		if n := presenceRows(t, pool, stale.TenantID); n != 0 {
			t.Fatalf("presence rows of the reaped Tenant = %d, want 0", n)
		}
		// Its host, should it still live, learns it on the next beat.
		if _, err := st.BeatPlanningCallIntent(ctx, stale.ID, "new-vi-gone", "live", "idle"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat on the reaped call: err = %v, want ErrNotFound", err)
		}
		for name, row := range map[string]storage.VoiceSessionIntent{"claimed": fresh, "offered": offered, "claimed in admission": admission} {
			if got := mustGetIntent(t, st, row.ID); got.Status != row.Status {
				t.Errorf("the old reap moved the %s row to %q", name, got.Status)
			}
		}

		// The single reap, as an old web tier issues it for the row that blocks
		// a start.
		ageIntent(t, pool, admission.ID, "heartbeat_at", time.Minute)
		tag, err = pool.Exec(ctx, legacyReapOne, admission.ID, expiry.Seconds())
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("old single reap of a stale call = (%d, %v), want 1", tag.RowsAffected(), err)
		}
		// And the Tenant can start a Voice Session on the old binary again.
		if _, err := scanLegacyIntent(pool.QueryRow(ctx, legacyInsertIntent, admission.TenantID, admission.CampaignID, "")); err != nil {
			t.Fatalf("old insert after the reap: %v", err)
		}
	})
}

// TestLegacyClaimNeverTakesAnOfferUnderLoad runs the old claim in a tight loop
// while offers are written, claimed by a new Voice Instance and ended. The old
// claim must come back empty every time.
func TestLegacyClaimNeverTakesAnOfferUnderLoad(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	tenantID, campaignID, threadID := planningSeed(t, pool)

	stop := make(chan struct{})
	taken := make(chan uuid.UUID, 1)
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := scanLegacyIntent(pool.QueryRow(ctx, legacyClaimIntent, "old-vi-1"))
			if err == nil {
				select {
				case taken <- got.ID:
				default:
				}
				return
			}
		}
	}()

	for round := range 100 {
		if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); err != nil {
			t.Fatalf("round %d: offer: %v", round, err)
		}
		c, err := st.ClaimPlanningCallIntent(ctx, "new-vi-1")
		if err != nil {
			t.Fatalf("round %d: claim: %v", round, err)
		}
		if _, err := st.MarkPlanningCallStarted(ctx, c.ID, "new-vi-1", "c", "connecting"); err != nil {
			t.Fatalf("round %d: mark: %v", round, err)
		}
		if _, err := st.FinishVoiceSessionIntent(ctx, c.ID, "new-vi-1", storage.VoiceIntentDone, "stopped"); err != nil {
			t.Fatalf("round %d: finish: %v", round, err)
		}
	}
	close(stop)
	<-oldDone
	select {
	case id := <-taken:
		t.Fatalf("the old claim took planning row %s", id)
	default:
	}
}
