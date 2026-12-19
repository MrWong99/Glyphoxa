//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// planningSeed adds a Tenant with one Campaign and one Planning Thread, so a
// test can give every case a Tenant of its own: the claim plane's indexes are
// per Tenant.
func planningSeed(t *testing.T, pool *pgxpool.Pool) (tenantID, campaignID, threadID uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	if err := pool.QueryRow(ctx,
		`INSERT INTO tenant (name) VALUES ($1) RETURNING id`, "Tenant "+uuid.NewString()).Scan(&tenantID); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO campaign (tenant_id, name, system, language)
		 VALUES ($1, 'Planned Camp', 'dnd5e', 'en') RETURNING id`, tenantID).Scan(&campaignID); err != nil {
		t.Fatalf("insert campaign: %v", err)
	}
	return tenantID, campaignID, planningThread(t, pool, campaignID)
}

// planningThread adds a Planning Thread to campaignID.
func planningThread(t *testing.T, pool *pgxpool.Pool, campaignID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO planning_thread (campaign_id, title) VALUES ($1, 'Prep') RETURNING id`, campaignID).Scan(&id); err != nil {
		t.Fatalf("insert planning thread: %v", err)
	}
	return id
}

// resetIntents empties the claim plane between the cases of one test: the
// planning claim takes the oldest offer of any Tenant.
func resetIntents(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `DELETE FROM voice_session_intents`); err != nil {
		t.Fatalf("reset intents: %v", err)
	}
}

// ageIntent moves one timestamp column of an intent into the past.
func ageIntent(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, column string, age time.Duration) {
	t.Helper()
	switch column {
	case "created_at", "heartbeat_at", "ended_at":
	default:
		t.Fatalf("ageIntent: unexpected column %q", column)
	}
	if _, err := pool.Exec(context.Background(),
		`UPDATE voice_session_intents SET `+column+` = now() - make_interval(secs => $2) WHERE id = $1`,
		id, age.Seconds()); err != nil {
		t.Fatalf("age %s of intent %s: %v", column, id, err)
	}
}

// offerCall writes a call start for a fresh Tenant and returns the offer.
func offerCall(t *testing.T, pool *pgxpool.Pool, st *storage.Store) storage.VoiceSessionIntent {
	t.Helper()
	tenantID, campaignID, threadID := planningSeed(t, pool)
	offer, err := st.CreatePlanningCallIntent(context.Background(), tenantID, campaignID, threadID, "", false)
	if err != nil {
		t.Fatalf("CreatePlanningCallIntent: %v", err)
	}
	return offer
}

// claimedCall writes a call start for a fresh Tenant and claims it for
// instanceID. The claim plane must hold no other claimable offer.
func claimedCall(t *testing.T, pool *pgxpool.Pool, st *storage.Store, instanceID string) storage.VoiceSessionIntent {
	t.Helper()
	offer := offerCall(t, pool, st)
	claimed, err := st.ClaimPlanningCallIntent(context.Background(), instanceID)
	if err != nil {
		t.Fatalf("ClaimPlanningCallIntent: %v", err)
	}
	if claimed.ID != offer.ID {
		t.Fatalf("claimed %s, want the offer just written %s", claimed.ID, offer.ID)
	}
	return claimed
}

// startedCall is claimedCall plus the mark that the call started.
func startedCall(t *testing.T, pool *pgxpool.Pool, st *storage.Store, instanceID string) storage.VoiceSessionIntent {
	t.Helper()
	claimed := claimedCall(t, pool, st, instanceID)
	started, err := st.MarkPlanningCallStarted(context.Background(), claimed.ID, instanceID, "555000111", "connecting")
	if err != nil {
		t.Fatalf("MarkPlanningCallStarted: %v", err)
	}
	return started
}

// sqlState is the SQLSTATE of a Postgres error, or "" for any other error.
func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// mustGetIntent loads one intent by id.
func mustGetIntent(t *testing.T, st *storage.Store, id uuid.UUID) storage.VoiceSessionIntent {
	t.Helper()
	got, err := st.GetVoiceSessionIntent(context.Background(), id)
	if err != nil {
		t.Fatalf("GetVoiceSessionIntent(%s): %v", id, err)
	}
	return got
}

// presenceRows counts the rows that hold tenantID's voice presence.
func presenceRows(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM voice_session_intents
		  WHERE tenant_id = $1 AND status IN ('pending', 'claimed', 'live')`, tenantID).Scan(&n); err != nil {
		t.Fatalf("count presence rows: %v", err)
	}
	return n
}

// TestCreatePlanningCallIntent: a call start is an 'offered' row of kind
// planning that carries the thread, the channel pick and the open-to-all
// choice, holds no voice presence, and is the Tenant's only offer.
func TestCreatePlanningCallIntent(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	threadID := planningThread(t, pool, campaignID)

	offer, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "777888999", true)
	if err != nil {
		t.Fatalf("CreatePlanningCallIntent: %v", err)
	}
	if offer.Status != storage.VoiceIntentOffered || offer.Kind != storage.VoiceIntentKindPlanning {
		t.Fatalf("offer = (%q, %q), want (offered, planning)", offer.Status, offer.Kind)
	}
	if offer.TenantID != tenantID || offer.CampaignID != campaignID || offer.ThreadID != (uuid.NullUUID{UUID: threadID, Valid: true}) {
		t.Fatalf("offer ids = %+v", offer)
	}
	if offer.VoiceChannelID != "777888999" || !offer.OpenToAll {
		t.Fatalf("offer pick = (%q, %v), want (777888999, true)", offer.VoiceChannelID, offer.OpenToAll)
	}
	if offer.InstanceID != "" || offer.ClaimedAt != nil || offer.HeartbeatAt != nil || offer.EndedAt != nil ||
		offer.StopRequested || offer.VoiceSessionID.Valid || offer.CallState != "" || offer.CallActivity != "" {
		t.Fatalf("a fresh offer must be unclaimed and not started: %+v", offer)
	}

	// An offer holds nothing: it is outside the one-live index and every read
	// that asks for the Tenant's presence.
	if _, err := st.GetLiveVoiceSessionIntentForTenant(ctx, tenantID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("presence read with only an offer: err = %v, want ErrNotFound", err)
	}
	if live, err := st.AnyLiveVoiceSessionIntent(ctx); err != nil || live {
		t.Errorf("AnyLiveVoiceSessionIntent with only an offer = (%v, %v), want false", live, err)
	}

	// One call start in flight per Tenant.
	if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); !errors.Is(err, storage.ErrIntentActive) {
		t.Errorf("second offer: err = %v, want ErrIntentActive", err)
	}

	// The thread must exist in the Campaign.
	otherTenant, otherCampaign, otherThread := planningSeed(t, pool)
	if _, err := st.CreatePlanningCallIntent(ctx, otherTenant, otherCampaign, threadID, "", false); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("thread of another Campaign: err = %v, want ErrNotFound", err)
	}
	if _, err := st.CreatePlanningCallIntent(ctx, otherTenant, otherCampaign, uuid.New(), "", false); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("unknown thread: err = %v, want ErrNotFound", err)
	}
	if _, err := st.CreatePlanningCallIntent(ctx, otherTenant, otherCampaign, otherThread, "", false); err != nil {
		t.Errorf("offer of a second Tenant: %v", err)
	}
}

// TestClaimPlanningCallIntent covers which offer a Voice Instance may claim
// and what the claimed row looks like.
func TestClaimPlanningCallIntent(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	t.Run("nothing offered", func(t *testing.T) {
		resetIntents(t, pool)
		if _, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("oldest first, and the claimed shape", func(t *testing.T) {
		resetIntents(t, pool)
		younger := offerCall(t, pool, st)
		older := offerCall(t, pool, st)
		ageIntent(t, pool, older.ID, "created_at", 5*time.Second)

		first, err := st.ClaimPlanningCallIntent(ctx, "vi-1")
		if err != nil {
			t.Fatalf("first claim: %v", err)
		}
		if first.ID != older.ID {
			t.Fatalf("first claim took %s, want the older offer %s", first.ID, older.ID)
		}
		if first.Status != storage.VoiceIntentClaimed || first.InstanceID != "vi-1" || first.ClaimedAt == nil || first.HeartbeatAt == nil {
			t.Fatalf("claimed row not stamped: %+v", first)
		}
		if first.Kind != storage.VoiceIntentKindPlanning || first.ThreadID != older.ThreadID || first.CallState != "" || first.StopRequested {
			t.Fatalf("claimed row lost its planning shape: %+v", first)
		}
		// The claimed call is the Tenant's voice presence.
		presence, err := st.GetLiveVoiceSessionIntentForTenant(ctx, older.TenantID)
		if err != nil || presence.ID != older.ID {
			t.Fatalf("presence read = (%s, %v), want the claimed call", presence.ID, err)
		}

		second, err := st.ClaimPlanningCallIntent(ctx, "vi-2")
		if err != nil || second.ID != younger.ID {
			t.Fatalf("second claim = (%s, %v), want %s", second.ID, err, younger.ID)
		}
		// A claimed call is never claimed again.
		if _, err := st.ClaimPlanningCallIntent(ctx, "vi-3"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("third claim: err = %v, want ErrNotFound", err)
		}
	})

	t.Run("skips a Tenant whose presence is taken", func(t *testing.T) {
		for _, blocker := range []string{"pending", "claimed", "live"} {
			resetIntents(t, pool)
			offer := offerCall(t, pool, st)
			// The Voice Session Intent of an older web tier, which does not look
			// for offers, in each status that holds the presence.
			var sessionIntent uuid.UUID
			if err := pool.QueryRow(ctx,
				`INSERT INTO voice_session_intents (tenant_id, campaign_id, voice_channel_id)
				 VALUES ($1, $2, '') RETURNING id`, offer.TenantID, offer.CampaignID).Scan(&sessionIntent); err != nil {
				t.Fatalf("%s: insert session intent: %v", blocker, err)
			}
			if blocker != "pending" {
				if _, err := pool.Exec(ctx,
					`UPDATE voice_session_intents SET status = $2, instance_id = 'vi-old', heartbeat_at = now() WHERE id = $1`,
					sessionIntent, blocker); err != nil {
					t.Fatalf("%s: move session intent: %v", blocker, err)
				}
			}
			if _, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); !errors.Is(err, storage.ErrNotFound) {
				t.Errorf("claim with a %s Voice Session Intent: err = %v, want ErrNotFound", blocker, err)
			}
			if got := mustGetIntent(t, st, offer.ID); got.Status != storage.VoiceIntentOffered {
				t.Errorf("offer blocked by a %s intent is now %q, want offered", blocker, got.Status)
			}
		}
	})

	t.Run("a blocked Tenant does not hold up another Tenant's offer", func(t *testing.T) {
		resetIntents(t, pool)
		blocked := offerCall(t, pool, st)
		ageIntent(t, pool, blocked.ID, "created_at", 5*time.Second)
		if _, err := pool.Exec(ctx,
			`INSERT INTO voice_session_intents (tenant_id, campaign_id, voice_channel_id) VALUES ($1, $2, '')`,
			blocked.TenantID, blocked.CampaignID); err != nil {
			t.Fatalf("insert session intent: %v", err)
		}
		free := offerCall(t, pool, st)
		got, err := st.ClaimPlanningCallIntent(ctx, "vi-1")
		if err != nil || got.ID != free.ID {
			t.Fatalf("claim = (%s, %v), want the free Tenant's offer %s", got.ID, err, free.ID)
		}
	})

	t.Run("ignores an offer older than the claim window", func(t *testing.T) {
		resetIntents(t, pool)
		offer := offerCall(t, pool, st)
		ageIntent(t, pool, offer.ID, "created_at", storage.PlanningCallOfferClaimWindow+time.Second)
		if _, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("claim of a stale offer: err = %v, want ErrNotFound", err)
		}
		ageIntent(t, pool, offer.ID, "created_at", storage.PlanningCallOfferClaimWindow-5*time.Second)
		if got, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); err != nil || got.ID != offer.ID {
			t.Fatalf("claim inside the window = (%s, %v), want %s", got.ID, err, offer.ID)
		}
	})

	t.Run("skips an offer whose Campaign is archived", func(t *testing.T) {
		resetIntents(t, pool)
		offer := offerCall(t, pool, st)
		if _, err := pool.Exec(ctx, `UPDATE campaign SET archived_at = now() WHERE id = $1`, offer.CampaignID); err != nil {
			t.Fatalf("archive campaign: %v", err)
		}
		if _, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("claim on an archived Campaign: err = %v, want ErrNotFound", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE campaign SET archived_at = NULL WHERE id = $1`, offer.CampaignID); err != nil {
			t.Fatalf("restore campaign: %v", err)
		}
		if got, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); err != nil || got.ID != offer.ID {
			t.Fatalf("claim after the restore = (%s, %v), want %s", got.ID, err, offer.ID)
		}
	})

	t.Run("two claimers, two Tenants: one offer each", func(t *testing.T) {
		resetIntents(t, pool)
		a := offerCall(t, pool, st)
		b := offerCall(t, pool, st)
		var wg sync.WaitGroup
		claimed := make([]storage.VoiceSessionIntent, 2)
		errs := make([]error, 2)
		for i, inst := range []string{"vi-1", "vi-2"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				claimed[i], errs[i] = st.ClaimPlanningCallIntent(ctx, inst)
			}()
		}
		wg.Wait()
		// SKIP LOCKED lets a claimer come back empty when the other holds the
		// only row it looked at; it then claims on its next tick.
		for i, inst := range []string{"vi-1", "vi-2"} {
			if errors.Is(errs[i], storage.ErrNotFound) {
				claimed[i], errs[i] = st.ClaimPlanningCallIntent(ctx, inst)
			}
			if errs[i] != nil {
				t.Fatalf("claim %d: %v", i, errs[i])
			}
		}
		if claimed[0].ID == claimed[1].ID {
			t.Fatalf("both claimers hold %s", claimed[0].ID)
		}
		got := map[uuid.UUID]bool{claimed[0].ID: true, claimed[1].ID: true}
		if !got[a.ID] || !got[b.ID] {
			t.Fatalf("claimed %v, want both %s and %s", got, a.ID, b.ID)
		}
	})

	t.Run("many claimers, one offer: one claimant", func(t *testing.T) {
		resetIntents(t, pool)
		offer := offerCall(t, pool, st)
		const claimers = 8
		var wg sync.WaitGroup
		errs := make([]error, claimers)
		for i := range claimers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = st.ClaimPlanningCallIntent(ctx, fmt.Sprintf("vi-%d", i))
			}()
		}
		wg.Wait()
		won := 0
		for i, err := range errs {
			switch {
			case err == nil:
				won++
			case errors.Is(err, storage.ErrNotFound):
			default:
				t.Errorf("claimer %d: %v", i, err)
			}
		}
		if won != 1 {
			t.Fatalf("%d claimers won the one offer, want 1", won)
		}
		if n := presenceRows(t, pool, offer.TenantID); n != 1 {
			t.Fatalf("presence rows = %d, want 1", n)
		}
	})
}

// TestPlanningClaimRacesSessionInsert races the planning claim against the
// session insert of an older web tier, which does not look for offers. The
// one-live index decides: every round ends with exactly one row holding the
// Tenant's voice presence, and the loser is told so.
func TestPlanningClaimRacesSessionInsert(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	tenantID, campaignID, threadID := planningSeed(t, pool)

	var callWon, sessionWon int
	for round := range 50 {
		resetIntents(t, pool)
		if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); err != nil {
			t.Fatalf("round %d: offer: %v", round, err)
		}
		var wg sync.WaitGroup
		var claimErr, insertErr error
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, claimErr = st.ClaimPlanningCallIntent(ctx, "vi-1")
		}()
		go func() {
			defer wg.Done()
			<-start
			_, insertErr = pool.Exec(ctx, legacyInsertIntent, tenantID, campaignID, "")
		}()
		close(start)
		wg.Wait()

		if n := presenceRows(t, pool, tenantID); n != 1 {
			t.Fatalf("round %d: %d rows hold the presence, want 1 (claim err %v, insert err %v)", round, n, claimErr, insertErr)
		}
		switch {
		case claimErr == nil:
			callWon++
			if sqlState(insertErr) != "23505" {
				t.Fatalf("round %d: the call won, the session insert answered %v, want 23505", round, insertErr)
			}
		case insertErr == nil:
			sessionWon++
			if !errors.Is(claimErr, storage.ErrIntentActive) && !errors.Is(claimErr, storage.ErrNotFound) {
				t.Fatalf("round %d: the session won, the claim answered %v, want ErrIntentActive or ErrNotFound", round, claimErr)
			}
		default:
			t.Fatalf("round %d: both lost (claim %v, insert %v)", round, claimErr, insertErr)
		}
	}
	t.Logf("call won %d rounds, session won %d", callWon, sessionWon)
}

// TestMarkPlanningCallStartedAndBeat covers the two writes of the hosting
// Voice Instance: both are fenced by instance and status, the mark is refused
// once a stop was requested, and the beat mirrors the call and reports the
// stop flag.
func TestMarkPlanningCallStartedAndBeat(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	t.Run("mark-started", func(t *testing.T) {
		resetIntents(t, pool)
		offer := offerCall(t, pool, st)
		if _, err := st.MarkPlanningCallStarted(ctx, offer.ID, "vi-1", "c", "connecting"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("mark an offered row: err = %v, want ErrNotFound", err)
		}
		claimed, err := st.ClaimPlanningCallIntent(ctx, "vi-1")
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if _, err := st.MarkPlanningCallStarted(ctx, claimed.ID, "vi-2", "c", "connecting"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("mark by another instance: err = %v, want ErrNotFound", err)
		}
		// An empty state would leave the row reading as not started.
		if _, err := st.MarkPlanningCallStarted(ctx, claimed.ID, "vi-1", "c", ""); err == nil || errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("mark with an empty state: err = %v, want a refusal", err)
		}
		ageIntent(t, pool, claimed.ID, "heartbeat_at", 10*time.Second)
		started, err := st.MarkPlanningCallStarted(ctx, claimed.ID, "vi-1", "555000111", "connecting")
		if err != nil {
			t.Fatalf("mark: %v", err)
		}
		if started.Status != storage.VoiceIntentClaimed || started.CallState != "connecting" || started.CallActivity != "idle" || started.VoiceChannelID != "555000111" {
			t.Fatalf("started row = %+v", started)
		}
		if started.HeartbeatAt == nil || time.Since(*started.HeartbeatAt) > 5*time.Second {
			t.Fatalf("mark-started did not stamp the heartbeat: %v", started.HeartbeatAt)
		}
	})

	t.Run("mark-started is refused once a stop was requested", func(t *testing.T) {
		resetIntents(t, pool)
		claimed := claimedCall(t, pool, st, "vi-1")
		flagged, err := st.RequestVoiceSessionStop(ctx, claimed.ID)
		if err != nil || flagged.Status != storage.VoiceIntentClaimed || !flagged.StopRequested {
			t.Fatalf("request stop = (%+v, %v), want claimed with the flag", flagged, err)
		}
		if _, err := st.MarkPlanningCallStarted(ctx, claimed.ID, "vi-1", "c", "connecting"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("mark after a stop request: err = %v, want ErrNotFound", err)
		}
		if got := mustGetIntent(t, st, claimed.ID); got.CallState != "" {
			t.Fatalf("call_state = %q after a refused mark, want empty", got.CallState)
		}
	})

	t.Run("beat", func(t *testing.T) {
		resetIntents(t, pool)
		started := startedCall(t, pool, st, "vi-1")
		if _, err := st.BeatPlanningCallIntent(ctx, started.ID, "vi-2", "live", "thinking"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat by another instance: err = %v, want ErrNotFound", err)
		}
		ageIntent(t, pool, started.ID, "heartbeat_at", 10*time.Second)
		stop, err := st.BeatPlanningCallIntent(ctx, started.ID, "vi-1", "live", "thinking")
		if err != nil || stop {
			t.Fatalf("beat = (%v, %v), want (false, nil)", stop, err)
		}
		got := mustGetIntent(t, st, started.ID)
		if got.CallState != "live" || got.CallActivity != "thinking" || got.Status != storage.VoiceIntentClaimed {
			t.Fatalf("row after the beat = %+v", got)
		}
		if got.HeartbeatAt == nil || time.Since(*got.HeartbeatAt) > 5*time.Second {
			t.Fatalf("beat did not stamp the heartbeat: %v", got.HeartbeatAt)
		}
		// An empty state would turn a started call back into one that never
		// started.
		if _, err := st.BeatPlanningCallIntent(ctx, started.ID, "vi-1", "", "idle"); err == nil || errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat with an empty state: err = %v, want a refusal", err)
		}
		if got := mustGetIntent(t, st, started.ID); got.CallState != "live" {
			t.Fatalf("call_state = %q after a refused beat, want live", got.CallState)
		}

		if _, err := st.RequestVoiceSessionStop(ctx, started.ID); err != nil {
			t.Fatalf("request stop: %v", err)
		}
		stop, err = st.BeatPlanningCallIntent(ctx, started.ID, "vi-1", "live", "idle")
		if err != nil || !stop {
			t.Fatalf("beat after a stop request = (%v, %v), want (true, nil)", stop, err)
		}
	})

	t.Run("a beat cannot start a call", func(t *testing.T) {
		resetIntents(t, pool)
		claimed := claimedCall(t, pool, st, "vi-1")
		if _, err := st.BeatPlanningCallIntent(ctx, claimed.ID, "vi-1", "live", "idle"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat before mark-started: err = %v, want ErrNotFound", err)
		}
		if got := mustGetIntent(t, st, claimed.ID); got.CallState != "" {
			t.Fatalf("call_state = %q, want empty: only mark-started starts a call", got.CallState)
		}
	})

	t.Run("beat on a row that was taken away", func(t *testing.T) {
		resetIntents(t, pool)
		reaped := startedCall(t, pool, st, "vi-1")
		ageIntent(t, pool, reaped.ID, "heartbeat_at", time.Minute)
		if n, err := st.ReapDeadVoiceSessionIntents(ctx, 30*time.Second); err != nil || n != 1 {
			t.Fatalf("reap = (%d, %v), want 1", n, err)
		}
		if _, err := st.BeatPlanningCallIntent(ctx, reaped.ID, "vi-1", "live", "idle"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat on a reaped row: err = %v, want ErrNotFound", err)
		}

		// Deleting the thread removes the call's row under its host.
		cascaded := startedCall(t, pool, st, "vi-1")
		if err := st.DeletePlanningThread(ctx, cascaded.CampaignID, cascaded.ThreadID.UUID); err != nil {
			t.Fatalf("delete thread: %v", err)
		}
		if _, err := st.BeatPlanningCallIntent(ctx, cascaded.ID, "vi-1", "live", "idle"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat after the thread was deleted: err = %v, want ErrNotFound", err)
		}
		if n := presenceRows(t, pool, cascaded.TenantID); n != 0 {
			t.Fatalf("presence rows after the cascade = %d, want 0", n)
		}
	})

	t.Run("the shared heartbeat and finish serve a call", func(t *testing.T) {
		resetIntents(t, pool)
		started := startedCall(t, pool, st, "vi-1")
		if _, err := st.HeartbeatVoiceSessionIntent(ctx, started.ID, "vi-1"); err != nil {
			t.Fatalf("drain beat on a call: %v", err)
		}
		done, err := st.FinishVoiceSessionIntent(ctx, started.ID, "vi-1", storage.VoiceIntentDone, "stopped")
		if err != nil {
			t.Fatalf("finish: %v", err)
		}
		if done.Status != storage.VoiceIntentDone || done.LastError != "stopped" || done.EndedAt == nil || done.CallState != "connecting" {
			t.Fatalf("finished row = %+v", done)
		}
		if _, err := st.BeatPlanningCallIntent(ctx, started.ID, "vi-1", "live", "idle"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat on a finished row: err = %v, want ErrNotFound", err)
		}
	})
}

// TestBeatPlanningCallIntentAfterDown: a schema migrated down under a running
// Voice Instance (an operator error) answers the beat as superseded, so the
// host stops its call at once instead of retrying until the fence. The beat
// runs on one connection before and after, so the second one goes through the
// statement that connection already prepared, as on a running host.
func TestBeatPlanningCallIntentAfterDown(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	started := startedCall(t, pool, storage.New(pool), "vi-1")

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.MaxConns = 1
	single, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer single.Close()
	host := storage.New(single)
	if _, err := host.BeatPlanningCallIntent(ctx, started.ID, "vi-1", "live", "idle"); err != nil {
		t.Fatalf("beat before the Down: %v", err)
	}

	provider, err := storage.NewMigrationProvider(openSQL(t, dsn))
	if err != nil {
		t.Fatalf("NewMigrationProvider: %v", err)
	}
	if _, err := provider.DownTo(ctx, 70); err != nil {
		t.Fatalf("roll 00071 back: %v", err)
	}
	for i := range 2 {
		if _, err := host.BeatPlanningCallIntent(ctx, started.ID, "vi-1", "live", "idle"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("beat %d on the rolled-back schema: err = %v, want ErrNotFound", i, err)
		}
	}
}

// TestMarkStartedVersusAbandon races the hosting Voice Instance's mark against
// the web tier giving up on the start. Exactly one of the two applies, and a
// row is never both started and abandoned: a call nobody was told about.
func TestMarkStartedVersusAbandon(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	tenantID, campaignID, threadID := planningSeed(t, pool)

	var marked, abandoned int
	for round := range 50 {
		resetIntents(t, pool)
		if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); err != nil {
			t.Fatalf("round %d: offer: %v", round, err)
		}
		claimed, err := st.ClaimPlanningCallIntent(ctx, "vi-1")
		if err != nil {
			t.Fatalf("round %d: claim: %v", round, err)
		}
		var wg sync.WaitGroup
		var markErr, abandonErr error
		var abandonApplied bool
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, markErr = st.MarkPlanningCallStarted(ctx, claimed.ID, "vi-1", "c", "connecting")
		}()
		go func() {
			defer wg.Done()
			<-start
			abandonApplied, abandonErr = st.AbandonPlanningCallStart(ctx, claimed.ID)
		}()
		close(start)
		wg.Wait()
		if abandonErr != nil {
			t.Fatalf("round %d: abandon: %v", round, abandonErr)
		}
		if markErr != nil && !errors.Is(markErr, storage.ErrNotFound) {
			t.Fatalf("round %d: mark: %v", round, markErr)
		}
		markApplied := markErr == nil
		if markApplied == abandonApplied {
			t.Fatalf("round %d: mark applied = %v and abandon applied = %v, want exactly one", round, markApplied, abandonApplied)
		}
		got := mustGetIntent(t, st, claimed.ID)
		if (got.CallState != "") != markApplied || got.StopRequested != abandonApplied {
			t.Fatalf("round %d: row (call_state %q, stop_requested %v) does not match (mark %v, abandon %v)",
				round, got.CallState, got.StopRequested, markApplied, abandonApplied)
		}
		if markApplied {
			marked++
		} else {
			abandoned++
		}
	}
	t.Logf("mark won %d rounds, abandon won %d", marked, abandoned)
}

// TestAbandonCancelAndExpire covers the web tier's writes on a start it gives
// up on, and the expiry of offers nobody claimed.
func TestAbandonCancelAndExpire(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	t.Run("abandon applies to a claimed, not yet started row only", func(t *testing.T) {
		resetIntents(t, pool)
		offer := offerCall(t, pool, st)
		if ok, err := st.AbandonPlanningCallStart(ctx, offer.ID); err != nil || ok {
			t.Fatalf("abandon an offer = (%v, %v), want false", ok, err)
		}
		claimed, err := st.ClaimPlanningCallIntent(ctx, "vi-1")
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if ok, err := st.AbandonPlanningCallStart(ctx, claimed.ID); err != nil || !ok {
			t.Fatalf("abandon a claimed row = (%v, %v), want true", ok, err)
		}
		if got := mustGetIntent(t, st, claimed.ID); got.Status != storage.VoiceIntentClaimed || !got.StopRequested {
			t.Fatalf("abandoned row = %+v, want claimed with the stop flag", got)
		}
		if ok, err := st.AbandonPlanningCallStart(ctx, claimed.ID); err != nil || ok {
			t.Fatalf("second abandon = (%v, %v), want false", ok, err)
		}
		if _, err := st.MarkPlanningCallStarted(ctx, claimed.ID, "vi-1", "c", "connecting"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("mark after the abandon: err = %v, want ErrNotFound", err)
		}

		resetIntents(t, pool)
		started := startedCall(t, pool, st, "vi-1")
		if ok, err := st.AbandonPlanningCallStart(ctx, started.ID); err != nil || ok {
			t.Fatalf("abandon a started call = (%v, %v), want false", ok, err)
		}
		if got := mustGetIntent(t, st, started.ID); got.StopRequested {
			t.Fatal("abandon set the stop flag of a started call")
		}
		if _, err := st.FinishVoiceSessionIntent(ctx, started.ID, "vi-1", storage.VoiceIntentDone, "stopped"); err != nil {
			t.Fatalf("finish: %v", err)
		}
		if ok, err := st.AbandonPlanningCallStart(ctx, started.ID); err != nil || ok {
			t.Fatalf("abandon a terminal row = (%v, %v), want false", ok, err)
		}
		if ok, err := st.AbandonPlanningCallStart(ctx, uuid.New()); err != nil || ok {
			t.Fatalf("abandon an unknown id = (%v, %v), want false", ok, err)
		}

		// A Voice Session Intent is not a call start.
		tenantID, campaignID, _ := planningSeed(t, pool)
		if _, err := st.CreateVoiceSessionIntent(ctx, tenantID, campaignID, ""); err != nil {
			t.Fatalf("create session intent: %v", err)
		}
		sessionIntent, err := st.ClaimVoiceSessionIntent(ctx, "vi-1")
		if err != nil {
			t.Fatalf("claim session intent: %v", err)
		}
		if ok, err := st.AbandonPlanningCallStart(ctx, sessionIntent.ID); err != nil || ok {
			t.Fatalf("abandon a Voice Session Intent = (%v, %v), want false", ok, err)
		}
	})

	t.Run("cancel applies while offered only", func(t *testing.T) {
		resetIntents(t, pool)
		offer := offerCall(t, pool, st)
		// Only a terminal status ends an offer; 'claimed' here would take the
		// presence with no host and no heartbeat to reap it by.
		for _, status := range []storage.VoiceSessionIntentStatus{
			storage.VoiceIntentClaimed, storage.VoiceIntentPending, storage.VoiceIntentLive, storage.VoiceIntentOffered, storage.VoiceIntentDead,
		} {
			if ok, err := st.CancelPlanningCallOffer(ctx, offer.ID, status, "x"); err == nil || ok {
				t.Fatalf("cancel to %q = (%v, %v), want a refusal", status, ok, err)
			}
		}
		if ok, err := st.CancelPlanningCallOffer(ctx, offer.ID, storage.VoiceIntentFailed, "code=worker_pending: no voice instance"); err != nil || !ok {
			t.Fatalf("cancel = (%v, %v), want true", ok, err)
		}
		got := mustGetIntent(t, st, offer.ID)
		if got.Status != storage.VoiceIntentFailed || got.LastError != "code=worker_pending: no voice instance" || got.EndedAt == nil || got.CallState != "" {
			t.Fatalf("cancelled row = %+v", got)
		}
		if ok, err := st.CancelPlanningCallOffer(ctx, offer.ID, storage.VoiceIntentFailed, "again"); err != nil || ok {
			t.Fatalf("cancel a terminal row = (%v, %v), want false", ok, err)
		}

		resetIntents(t, pool)
		stopped := offerCall(t, pool, st)
		if ok, err := st.CancelPlanningCallOffer(ctx, stopped.ID, storage.VoiceIntentDone, "stopped"); err != nil || !ok {
			t.Fatalf("cancel as done = (%v, %v), want true", ok, err)
		}
		if got := mustGetIntent(t, st, stopped.ID); got.Status != storage.VoiceIntentDone || got.LastError != "stopped" {
			t.Fatalf("stopped offer = %+v", got)
		}

		resetIntents(t, pool)
		claimed := claimedCall(t, pool, st, "vi-1")
		if ok, err := st.CancelPlanningCallOffer(ctx, claimed.ID, storage.VoiceIntentFailed, "late"); err != nil || ok {
			t.Fatalf("cancel a claimed row = (%v, %v), want false", ok, err)
		}
		if got := mustGetIntent(t, st, claimed.ID); got.Status != storage.VoiceIntentClaimed {
			t.Fatalf("a late cancel moved a claimed row to %q", got.Status)
		}
	})

	t.Run("expire by age and by Tenant", func(t *testing.T) {
		resetIntents(t, pool)
		// Claimed first: the claim takes the oldest offer on the plane.
		claimed := claimedCall(t, pool, st, "vi-1")
		fresh := offerCall(t, pool, st)
		oldA := offerCall(t, pool, st)
		oldB := offerCall(t, pool, st)
		for _, id := range []uuid.UUID{oldA.ID, oldB.ID, claimed.ID} {
			ageIntent(t, pool, id, "created_at", storage.PlanningCallOfferTTL+time.Second)
		}

		n, err := st.ExpirePlanningCallOffers(ctx, uuid.NullUUID{UUID: oldA.TenantID, Valid: true}, "code=worker_pending: expired")
		if err != nil || n != 1 {
			t.Fatalf("expire for one Tenant = (%d, %v), want 1", n, err)
		}
		gotA := mustGetIntent(t, st, oldA.ID)
		if gotA.Status != storage.VoiceIntentFailed || gotA.LastError != "code=worker_pending: expired" || gotA.EndedAt == nil {
			t.Fatalf("expired offer = %+v", gotA)
		}
		if got := mustGetIntent(t, st, oldB.ID); got.Status != storage.VoiceIntentOffered {
			t.Fatalf("another Tenant's offer is %q after a Tenant-scoped expiry", got.Status)
		}

		n, err = st.ExpirePlanningCallOffers(ctx, uuid.NullUUID{}, "code=worker_pending: expired")
		if err != nil || n != 1 {
			t.Fatalf("expire for all = (%d, %v), want 1", n, err)
		}
		if got := mustGetIntent(t, st, oldB.ID); got.Status != storage.VoiceIntentFailed {
			t.Fatalf("old offer = %q after the expiry, want failed", got.Status)
		}
		if got := mustGetIntent(t, st, fresh.ID); got.Status != storage.VoiceIntentOffered {
			t.Fatalf("fresh offer = %q after the expiry, want offered", got.Status)
		}
		if got := mustGetIntent(t, st, claimed.ID); got.Status != storage.VoiceIntentClaimed {
			t.Fatalf("claimed call = %q after the expiry, want claimed", got.Status)
		}
		// An expired offer no longer keeps the Tenant from starting again.
		if _, err := st.CreatePlanningCallIntent(ctx, oldA.TenantID, oldA.CampaignID, oldA.ThreadID.UUID, "", false); err != nil {
			t.Fatalf("new offer after the expiry: %v", err)
		}
	})
}

// TestGetPlanningCallIntentForTenant covers the one read behind the web tier's
// status poll and guards: which row is the Tenant's call, which rows are never
// reported, and that the read writes nothing.
func TestGetPlanningCallIntentForTenant(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	const tombstone = 10 * time.Minute

	read := func(t *testing.T, tenantID uuid.UUID) (storage.VoiceSessionIntent, time.Duration, error) {
		t.Helper()
		return st.GetPlanningCallIntentForTenant(ctx, tenantID, tombstone)
	}
	wantNone := func(t *testing.T, tenantID uuid.UUID, what string) {
		t.Helper()
		if got, _, err := read(t, tenantID); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("%s: read = (%s %q, %v), want ErrNotFound", what, got.ID, got.Status, err)
		}
	}

	t.Run("no row, and rows that are not a call", func(t *testing.T) {
		resetIntents(t, pool)
		tenantID, campaignID, _ := planningSeed(t, pool)
		wantNone(t, tenantID, "idle Tenant")
		if _, err := st.CreateVoiceSessionIntent(ctx, tenantID, campaignID, ""); err != nil {
			t.Fatalf("create session intent: %v", err)
		}
		wantNone(t, tenantID, "Tenant with a Voice Session Intent")
	})

	t.Run("offered", func(t *testing.T) {
		resetIntents(t, pool)
		offer := offerCall(t, pool, st)
		got, beatAge, err := read(t, offer.TenantID)
		if err != nil || got.ID != offer.ID || got.Status != storage.VoiceIntentOffered {
			t.Fatalf("read = (%s %q, %v), want the offer", got.ID, got.Status, err)
		}
		if beatAge != 0 {
			t.Fatalf("beat age of an offer = %v, want 0", beatAge)
		}
		// Another Tenant does not see it.
		otherTenant, _, _ := planningSeed(t, pool)
		wantNone(t, otherTenant, "another Tenant")

		ageIntent(t, pool, offer.ID, "created_at", storage.PlanningCallOfferTTL+time.Second)
		wantNone(t, offer.TenantID, "an offer past its TTL")
	})

	t.Run("claimed", func(t *testing.T) {
		resetIntents(t, pool)
		claimed := claimedCall(t, pool, st, "vi-1")
		got, _, err := read(t, claimed.TenantID)
		if err != nil || got.ID != claimed.ID || got.CallState != "" {
			t.Fatalf("read in admission = (%s, state %q, %v), want the claimed row", got.ID, got.CallState, err)
		}

		// An abandoned or stopped start that mark-started can no longer turn
		// into a call is not a call.
		if ok, err := st.AbandonPlanningCallStart(ctx, claimed.ID); err != nil || !ok {
			t.Fatalf("abandon = (%v, %v)", ok, err)
		}
		wantNone(t, claimed.TenantID, "an abandoned start")

		resetIntents(t, pool)
		started := startedCall(t, pool, st, "vi-1")
		if _, err := st.BeatPlanningCallIntent(ctx, started.ID, "vi-1", "live", "answering"); err != nil {
			t.Fatalf("beat: %v", err)
		}
		ageIntent(t, pool, started.ID, "heartbeat_at", 3*time.Second)
		got, beatAge, err := read(t, started.TenantID)
		if err != nil || got.ID != started.ID || got.CallState != "live" || got.CallActivity != "answering" {
			t.Fatalf("read of a running call = (%+v, %v)", got, err)
		}
		if beatAge < 3*time.Second || beatAge > 8*time.Second {
			t.Fatalf("beat age = %v, want about 3s", beatAge)
		}
		// A started call with a stop requested is still the call.
		if _, err := st.RequestVoiceSessionStop(ctx, started.ID); err != nil {
			t.Fatalf("request stop: %v", err)
		}
		if got, _, err := read(t, started.TenantID); err != nil || got.ID != started.ID || !got.StopRequested {
			t.Fatalf("read of a stopping call = (%s, %v), want it reported", got.ID, err)
		}
	})

	t.Run("the read never writes: a stale claimed row stays claimed", func(t *testing.T) {
		resetIntents(t, pool)
		started := startedCall(t, pool, st, "vi-gone")
		ageIntent(t, pool, started.ID, "heartbeat_at", 5*time.Minute)
		before := mustGetIntent(t, st, started.ID)
		got, beatAge, err := read(t, started.TenantID)
		if err != nil || got.ID != started.ID || got.Status != storage.VoiceIntentClaimed {
			t.Fatalf("read of a stale call = (%s %q, %v), want it reported as claimed", got.ID, got.Status, err)
		}
		if beatAge < 5*time.Minute || beatAge > 6*time.Minute {
			t.Fatalf("beat age = %v, want about 5m", beatAge)
		}
		after := mustGetIntent(t, st, started.ID)
		if after.Status != before.Status || after.EndedAt != nil || after.LastError != before.LastError ||
			!after.HeartbeatAt.Equal(*before.HeartbeatAt) || after.StopRequested != before.StopRequested {
			t.Fatalf("the status read changed the row: before %+v, after %+v", before, after)
		}
		if n := presenceRows(t, pool, started.TenantID); n != 1 {
			t.Fatalf("presence rows = %d, want the stale row still holding it", n)
		}
	})

	t.Run("terminal: a call that started, inside the tombstone window", func(t *testing.T) {
		for _, status := range []storage.VoiceSessionIntentStatus{storage.VoiceIntentDone, storage.VoiceIntentFailed} {
			resetIntents(t, pool)
			started := startedCall(t, pool, st, "vi-1")
			if _, err := st.FinishVoiceSessionIntent(ctx, started.ID, "vi-1", status, "idle_no_audio"); err != nil {
				t.Fatalf("finish %s: %v", status, err)
			}
			got, _, err := read(t, started.TenantID)
			if err != nil || got.ID != started.ID || got.Status != status || got.LastError != "idle_no_audio" || got.EndedAt == nil {
				t.Fatalf("read of an ended call = (%+v, %v)", got, err)
			}
			ageIntent(t, pool, started.ID, "ended_at", tombstone+time.Second)
			wantNone(t, started.TenantID, "an ended call past the tombstone window")
		}

		resetIntents(t, pool)
		dead := startedCall(t, pool, st, "vi-gone")
		ageIntent(t, pool, dead.ID, "heartbeat_at", time.Minute)
		if n, err := st.ReapDeadVoiceSessionIntents(ctx, 30*time.Second); err != nil || n != 1 {
			t.Fatalf("reap = (%d, %v), want 1", n, err)
		}
		if got, _, err := read(t, dead.TenantID); err != nil || got.ID != dead.ID || got.Status != storage.VoiceIntentDead {
			t.Fatalf("read of a reaped call = (%s %q, %v), want it reported dead", got.ID, got.Status, err)
		}
	})

	t.Run("terminal: a start that never became a call is never reported", func(t *testing.T) {
		resetIntents(t, pool)
		cancelled := offerCall(t, pool, st)
		if ok, err := st.CancelPlanningCallOffer(ctx, cancelled.ID, storage.VoiceIntentFailed, "code=worker_pending: x"); err != nil || !ok {
			t.Fatalf("cancel = (%v, %v)", ok, err)
		}
		wantNone(t, cancelled.TenantID, "a cancelled offer")

		resetIntents(t, pool)
		refused := claimedCall(t, pool, st, "vi-1")
		if _, err := st.FinishVoiceSessionIntent(ctx, refused.ID, "vi-1", storage.VoiceIntentFailed, "code=allowance_exhausted: x"); err != nil {
			t.Fatalf("finish: %v", err)
		}
		wantNone(t, refused.TenantID, "a refused start")

		resetIntents(t, pool)
		lost := claimedCall(t, pool, st, "vi-gone")
		ageIntent(t, pool, lost.ID, "heartbeat_at", time.Minute)
		if n, err := st.ReapDeadVoiceSessionIntents(ctx, 30*time.Second); err != nil || n != 1 {
			t.Fatalf("reap = (%d, %v), want 1", n, err)
		}
		wantNone(t, lost.TenantID, "a start whose host died in admission")
	})

	t.Run("claimed before offered before terminal, newest terminal first", func(t *testing.T) {
		resetIntents(t, pool)
		tenantID, campaignID, threadID := planningSeed(t, pool)
		// Two ended calls, the first one older.
		var ended [2]uuid.UUID
		for i := range ended {
			if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); err != nil {
				t.Fatalf("offer %d: %v", i, err)
			}
			c, err := st.ClaimPlanningCallIntent(ctx, "vi-1")
			if err != nil {
				t.Fatalf("claim %d: %v", i, err)
			}
			if _, err := st.MarkPlanningCallStarted(ctx, c.ID, "vi-1", "c", "connecting"); err != nil {
				t.Fatalf("mark %d: %v", i, err)
			}
			if _, err := st.FinishVoiceSessionIntent(ctx, c.ID, "vi-1", storage.VoiceIntentDone, "stopped"); err != nil {
				t.Fatalf("finish %d: %v", i, err)
			}
			ended[i] = c.ID
		}
		ageIntent(t, pool, ended[0], "created_at", time.Minute)
		if got, _, err := read(t, tenantID); err != nil || got.ID != ended[1] {
			t.Fatalf("read with two ended calls = (%s, %v), want the newer %s", got.ID, err, ended[1])
		}

		// A running call, then a second start on top of it: the one-offer index
		// allows the offer, and the read still answers the running call.
		if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); err != nil {
			t.Fatalf("offer: %v", err)
		}
		if got, _, err := read(t, tenantID); err != nil || got.Status != storage.VoiceIntentOffered {
			t.Fatalf("read with an offer and ended calls = (%q, %v), want the offer", got.Status, err)
		}
		running, err := st.ClaimPlanningCallIntent(ctx, "vi-1")
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		if _, err := st.CreatePlanningCallIntent(ctx, tenantID, campaignID, threadID, "", false); err != nil {
			t.Fatalf("offer on top of a running call: %v", err)
		}
		if got, _, err := read(t, tenantID); err != nil || got.ID != running.ID {
			t.Fatalf("read with a claimed call, an offer and ended calls = (%s %q, %v), want the claimed %s", got.ID, got.Status, err, running.ID)
		}
	})

	t.Run("served by the planning index", func(t *testing.T) {
		resetIntents(t, pool)
		started := startedCall(t, pool, st, "vi-1")
		// Enough settled Voice Session Intents that a sequential scan is not
		// the cheapest plan, as on a deployment that has run for a while.
		if _, err := pool.Exec(ctx,
			`INSERT INTO voice_session_intents (tenant_id, campaign_id, status, ended_at)
			 SELECT $1, $2, 'done', now() FROM generate_series(1, 5000)`,
			started.TenantID, started.CampaignID); err != nil {
			t.Fatalf("fill the table: %v", err)
		}
		if _, err := pool.Exec(ctx, `ANALYZE voice_session_intents`); err != nil {
			t.Fatalf("analyze: %v", err)
		}

		// Take the statement the Store issues from a tracing pool, so the plan
		// checked is the plan of the real query.
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatalf("parse dsn: %v", err)
		}
		rec := &sqlRecorder{}
		cfg.ConnConfig.Tracer = rec
		traced, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatalf("open traced pool: %v", err)
		}
		defer traced.Close()
		if got, _, err := storage.New(traced).GetPlanningCallIntentForTenant(ctx, started.TenantID, tombstone); err != nil || got.ID != started.ID {
			t.Fatalf("read through the traced pool = (%s, %v)", got.ID, err)
		}
		sql, args := rec.last()
		if !strings.Contains(sql, "voice_session_intents") {
			t.Fatalf("recorded statement is not the status read: %q", sql)
		}
		rows, err := pool.Query(ctx, "EXPLAIN "+sql, args...)
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			plan.WriteString(line + "\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read plan: %v", err)
		}
		if !strings.Contains(plan.String(), "voice_session_intents_planning_tenant_idx") {
			t.Fatalf("the status read does not use the planning index:\n%s", plan.String())
		}
	})
}

// sqlRecorder is a pgx tracer that keeps the last statement and its arguments.
type sqlRecorder struct {
	mu   sync.Mutex
	sql  string
	args []any
}

func (r *sqlRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sql, r.args = data.SQL, data.Args
	return ctx
}

func (r *sqlRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *sqlRecorder) last() (string, []any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sql, r.args
}

// TestPurgeSettledPlanningCallIntents: the purge deletes terminal planning
// rows past the horizon, for every Tenant or for one, and nothing else.
func TestPurgeSettledPlanningCallIntents(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)
	const horizon = 24 * time.Hour

	// Per Tenant: one ended call past the horizon, in each terminal status.
	settle := func(status storage.VoiceSessionIntentStatus) storage.VoiceSessionIntent {
		t.Helper()
		c := startedCall(t, pool, st, "vi-1")
		if status == storage.VoiceIntentDead {
			ageIntent(t, pool, c.ID, "heartbeat_at", time.Minute)
			if ok, err := st.ReapVoiceSessionIntentIfExpired(ctx, c.ID, 30*time.Second); err != nil || !ok {
				t.Fatalf("reap = (%v, %v)", ok, err)
			}
		} else if _, err := st.FinishVoiceSessionIntent(ctx, c.ID, "vi-1", status, "stopped"); err != nil {
			t.Fatalf("finish %s: %v", status, err)
		}
		ageIntent(t, pool, c.ID, "ended_at", horizon+time.Minute)
		return c
	}
	oldDone := settle(storage.VoiceIntentDone)
	oldFailed := settle(storage.VoiceIntentFailed)
	oldDead := settle(storage.VoiceIntentDead)

	// Rows the purge must leave: a call that ended inside the horizon, a
	// running call and an offer whose rows are old, and an old settled Voice
	// Session Intent.
	recent := startedCall(t, pool, st, "vi-1")
	if _, err := st.FinishVoiceSessionIntent(ctx, recent.ID, "vi-1", storage.VoiceIntentDone, "stopped"); err != nil {
		t.Fatalf("finish recent: %v", err)
	}
	running := startedCall(t, pool, st, "vi-1")
	ageIntent(t, pool, running.ID, "created_at", 48*time.Hour)
	offered := offerCall(t, pool, st)
	ageIntent(t, pool, offered.ID, "created_at", 48*time.Hour)
	var sessionIntent uuid.UUID
	if err := pool.QueryRow(ctx,
		`INSERT INTO voice_session_intents (tenant_id, campaign_id, status, ended_at)
		 VALUES ($1, $2, 'done', now() - interval '30 days') RETURNING id`,
		oldDone.TenantID, oldDone.CampaignID).Scan(&sessionIntent); err != nil {
		t.Fatalf("insert settled session intent: %v", err)
	}
	exists := func(id uuid.UUID) bool {
		t.Helper()
		_, err := st.GetVoiceSessionIntent(ctx, id)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("get %s: %v", id, err)
		}
		return err == nil
	}

	n, err := st.PurgeSettledPlanningCallIntents(ctx, uuid.NullUUID{UUID: oldDone.TenantID, Valid: true}, horizon)
	if err != nil || n != 1 {
		t.Fatalf("purge for one Tenant = (%d, %v), want 1", n, err)
	}
	if exists(oldDone.ID) || !exists(oldFailed.ID) || !exists(oldDead.ID) {
		t.Fatal("a Tenant-scoped purge must delete that Tenant's settled calls and nobody else's")
	}

	n, err = st.PurgeSettledPlanningCallIntents(ctx, uuid.NullUUID{}, horizon)
	if err != nil || n != 2 {
		t.Fatalf("purge for all = (%d, %v), want 2", n, err)
	}
	if exists(oldFailed.ID) || exists(oldDead.ID) {
		t.Fatal("the purge left a settled call past the horizon")
	}
	for name, id := range map[string]uuid.UUID{
		"a call that ended inside the horizon": recent.ID,
		"a running call":                       running.ID,
		"an offer":                             offered.ID,
		"a settled Voice Session Intent":       sessionIntent,
	} {
		if !exists(id) {
			t.Errorf("the purge deleted %s", name)
		}
	}
}

// TestPlanningIntentQueryFamilies: the two planning queries that run without
// pause, the claim of every tick and the status read of every poll, record
// under their own families of the query-latency histogram and not as "other".
func TestPlanningIntentQueryFamilies(t *testing.T) {
	dsn := startPostgres(t)
	_, tenantID, _ := seedCampaign(t, dsn)
	ctx := context.Background()
	rec := &recordingQueryMetrics{}
	st := storage.New(openTracedPool(t, dsn, rec))

	rec.reset()
	if _, err := st.ClaimPlanningCallIntent(ctx, "vi-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("ClaimPlanningCallIntent: %v", err)
	}
	if got := rec.count("claim_planning_intent"); got != 1 {
		t.Errorf("claim_planning_intent records = %d, want 1 (all: %v)", got, rec.records)
	}

	rec.reset()
	if _, _, err := st.GetPlanningCallIntentForTenant(ctx, tenantID, 10*time.Minute); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetPlanningCallIntentForTenant: %v", err)
	}
	if got := rec.count("planning_call_status"); got != 1 {
		t.Errorf("planning_call_status records = %d, want 1 (all: %v)", got, rec.records)
	}
}
