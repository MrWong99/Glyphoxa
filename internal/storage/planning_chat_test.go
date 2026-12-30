//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestPlanningThreadLifecycle covers the #592 thread + message persistence:
// seq ordering, the updated_at-driven list order, rename, campaign scoping,
// and the thread-delete cascade taking its messages.
func TestPlanningThreadLifecycle(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	first, err := st.CreatePlanningThread(ctx, campaignID, "")
	if err != nil {
		t.Fatalf("CreatePlanningThread: %v", err)
	}
	second, err := st.CreatePlanningThread(ctx, campaignID, "Named thread")
	if err != nil {
		t.Fatalf("CreatePlanningThread (named): %v", err)
	}

	// Messages append at seq 1, 2, 3… and read back in order.
	for i, content := range []string{"first question", "first answer", "second question"} {
		role := storage.PlanningRoleUser
		if i == 1 {
			role = storage.PlanningRoleAssistant
		}
		if _, err := st.AppendPlanningMessage(ctx, campaignID, first.ID, role, content); err != nil {
			t.Fatalf("AppendPlanningMessage %d: %v", i, err)
		}
	}
	msgs, err := st.ListPlanningMessages(ctx, campaignID, first.ID)
	if err != nil {
		t.Fatalf("ListPlanningMessages: %v", err)
	}
	if len(msgs) != 3 || msgs[0].Seq != 1 || msgs[2].Seq != 3 || msgs[2].Content != "second question" {
		t.Fatalf("messages = %+v", msgs)
	}

	// The append bumped first's updated_at, so it now leads the list.
	threads, err := st.ListPlanningThreads(ctx, campaignID)
	if err != nil {
		t.Fatalf("ListPlanningThreads: %v", err)
	}
	if len(threads) != 2 || threads[0].ID != first.ID {
		t.Fatalf("thread order = %+v, want the appended-to thread first", threads)
	}

	// Rename round-trips.
	renamed, err := st.RenamePlanningThread(ctx, campaignID, first.ID, "Cult planning")
	if err != nil || renamed.Title != "Cult planning" {
		t.Fatalf("RenamePlanningThread: %v (%+v)", err, renamed)
	}

	// Cross-campaign scoping: everything answers ErrNotFound for a foreign
	// campaign id, and an append to a foreign (campaign, thread) pair is
	// structurally refused by the composite FK.
	otherCampaign := uuid.New()
	if _, err := st.GetPlanningThread(ctx, otherCampaign, first.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-campaign Get = %v, want ErrNotFound", err)
	}
	if _, err := st.AppendPlanningMessage(ctx, otherCampaign, first.ID, storage.PlanningRoleUser, "x"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-campaign Append = %v, want ErrNotFound", err)
	}
	if err := st.DeletePlanningThread(ctx, otherCampaign, first.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-campaign Delete = %v, want ErrNotFound", err)
	}

	// Deleting a thread cascades its messages.
	if err := st.DeletePlanningThread(ctx, campaignID, first.ID); err != nil {
		t.Fatalf("DeletePlanningThread: %v", err)
	}
	var orphans int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM planning_message WHERE thread_id = $1`, first.ID).Scan(&orphans); err != nil {
		t.Fatalf("count orphans: %v", err)
	}
	if orphans != 0 {
		t.Errorf("thread delete left %d orphaned messages", orphans)
	}
	_ = second
}

// TestButlerChatGrantsSeeded pins the 00053 trigger + backfill: a campaign's
// auto-created Butler carries the ADR-0062 chat tool belt as SEPARATE rows
// beside the voice defaults, with propose_knowledge's campaign-wide scope.
func TestButlerChatGrantsSeeded(t *testing.T) {
	dsn := startPostgres(t)
	pool, _, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	butler, err := st.GetButler(ctx, campaignID)
	if err != nil {
		t.Fatalf("GetButler: %v", err)
	}

	chat, err := st.ListToolGrantsFor(ctx, butler.ID, storage.GrantSurfaceChat)
	if err != nil {
		t.Fatalf("ListToolGrantsFor(chat): %v", err)
	}
	wantChat := []string{"appearances_of", "find_node", "list_scenes", "prepare_scene", "propose_knowledge", "recap", "search_transcripts"}
	if len(chat) != len(wantChat) {
		t.Fatalf("chat grants = %d rows (%+v), want %d", len(chat), chat, len(wantChat))
	}
	for i, g := range chat {
		if g.ToolName != wantChat[i] {
			t.Errorf("chat grant %d = %q, want %q", i, g.ToolName, wantChat[i])
		}
		if g.Surface != storage.GrantSurfaceChat {
			t.Errorf("chat grant %q surface = %q", g.ToolName, g.Surface)
		}
		if g.ToolName == "propose_knowledge" {
			var scope struct {
				Scope string `json:"scope"`
			}
			if err := json.Unmarshal(g.Config, &scope); err != nil || scope.Scope != "campaign" {
				t.Errorf("propose_knowledge config = %s (%v), want campaign scope", g.Config, err)
			}
		}
	}

	// The voice defaults are untouched, and the two surfaces are disjoint: the
	// shared 'recap' name exists once per surface.
	voice, err := st.ListToolGrants(ctx, butler.ID)
	if err != nil {
		t.Fatalf("ListToolGrants(voice): %v", err)
	}
	wantVoice := []string{
		"create_character", "create_node", "create_npc", "dice",
		"get_campaign", "get_session_state", "glyphoxa_help", "kg_query",
		"list_agents", "list_characters", "list_highlights", "list_proposals",
		"list_scenes", "list_voices", "manage_edge", "prepare_scene",
		"recap", "set_agent_mute", "set_party_marker", "set_recording",
		"set_standin", "set_tool_grant", "switch_scene", "transcript_search",
		"update_agent", "update_campaign", "update_character", "update_node",
		"web_search",
	}
	if len(voice) != len(wantVoice) {
		t.Fatalf("voice grants = %+v, want %v", voice, wantVoice)
	}
	for i, g := range voice {
		if g.ToolName != wantVoice[i] || g.Surface != storage.GrantSurfaceVoice {
			t.Errorf("voice grant %d = %q/%q, want %q/voice", i, g.ToolName, g.Surface, wantVoice[i])
		}
	}

	// Revoking the VOICE recap leaves the chat recap standing (the #592
	// separate-rows requirement, ADR-0029).
	if err := st.DeleteToolGrant(ctx, butler.ID, "recap"); err != nil {
		t.Fatalf("DeleteToolGrant(voice recap): %v", err)
	}
	chatAfter, err := st.ListToolGrantsFor(ctx, butler.ID, storage.GrantSurfaceChat)
	if err != nil {
		t.Fatalf("ListToolGrantsFor(chat) after revoke: %v", err)
	}
	if len(chatAfter) != len(wantChat) {
		t.Errorf("voice revoke also removed chat rows: %+v", chatAfter)
	}
}

// TestPlanningThreadsCampaignCascade pins the zero-code sweep: deleting the
// campaign row removes its planning threads and messages via the FK chain.
func TestPlanningThreadsCampaignCascade(t *testing.T) {
	dsn := startPostgres(t)
	pool, tenantID, campaignID := seedCampaign(t, dsn)
	ctx := context.Background()
	st := storage.New(pool)

	thread, err := st.CreatePlanningThread(ctx, campaignID, "doomed")
	if err != nil {
		t.Fatalf("CreatePlanningThread: %v", err)
	}
	if _, err := st.AppendPlanningMessage(ctx, campaignID, thread.ID, storage.PlanningRoleUser, "gone with the campaign"); err != nil {
		t.Fatalf("AppendPlanningMessage: %v", err)
	}

	if _, err := st.ArchiveCampaign(ctx, tenantID, campaignID); err != nil {
		t.Fatalf("ArchiveCampaign: %v", err)
	}
	if err := st.DeleteCampaign(ctx, tenantID, campaignID); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}

	var threads, messages int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM planning_thread WHERE campaign_id = $1`, campaignID).Scan(&threads); err != nil {
		t.Fatalf("count threads: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM planning_message WHERE campaign_id = $1`, campaignID).Scan(&messages); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if threads != 0 || messages != 0 {
		t.Errorf("campaign delete left %d threads / %d messages", threads, messages)
	}
}

// TestMarkPlanningThreadOpenCall pins the open-call mark of a Planning Thread
// (ADR-0074): a thread starts unmarked, the mark is one idempotent write that
// never moves the thread in the list (it does not touch updated_at), every
// read of a thread returns it, and a thread outside the campaign is
// ErrNotFound like its neighbours.
func TestMarkPlanningThreadOpenCall(t *testing.T) {
	w := newGuestWorld(t)
	ctx := context.Background()
	st, campaignID := w.st, w.alpha

	plain, err := st.CreatePlanningThread(ctx, campaignID, "typed prep")
	if err != nil || plain.OpenCallSpeech {
		t.Fatalf("CreatePlanningThread = %+v, %v; want a new thread unmarked", plain, err)
	}
	spoken, err := st.CreatePlanningThreadBy(ctx, campaignID, "table talk", w.host.ID)
	if err != nil || spoken.OpenCallSpeech {
		t.Fatalf("CreatePlanningThreadBy = %+v, %v; want a new thread unmarked", spoken, err)
	}

	if err := st.MarkPlanningThreadOpenCall(ctx, campaignID, spoken.ID); err != nil {
		t.Fatalf("MarkPlanningThreadOpenCall: %v", err)
	}
	marked, err := st.GetPlanningThread(ctx, campaignID, spoken.ID)
	if err != nil || !marked.OpenCallSpeech {
		t.Fatalf("GetPlanningThread after the mark = %+v, %v; want marked", marked, err)
	}
	if !marked.UpdatedAt.Equal(spoken.UpdatedAt) {
		t.Errorf("the mark moved updated_at from %v to %v; it must not reorder the thread list", spoken.UpdatedAt, marked.UpdatedAt)
	}

	// Idempotent: a second mark is a no-op, not an error and not a new write.
	xminOf := func() string {
		t.Helper()
		var xmin string
		if err := w.pool.QueryRow(ctx, `SELECT xmin::text FROM planning_thread WHERE id = $1`, spoken.ID).Scan(&xmin); err != nil {
			t.Fatalf("read xmin: %v", err)
		}
		return xmin
	}
	rowVersion := xminOf()
	if err := st.MarkPlanningThreadOpenCall(ctx, campaignID, spoken.ID); err != nil {
		t.Fatalf("second MarkPlanningThreadOpenCall: %v", err)
	}
	if got := xminOf(); got != rowVersion {
		t.Errorf("marking a marked thread rewrote the row (xmin %s -> %s), want a no-op", rowVersion, got)
	}

	// Every read of a thread carries the mark.
	if got, err := st.GetPlanningThreadBy(ctx, campaignID, spoken.ID, w.host.ID); err != nil || !got.OpenCallSpeech {
		t.Errorf("GetPlanningThreadBy = %+v, %v; want marked", got, err)
	}
	byID := func(list []storage.PlanningThread) map[uuid.UUID]bool {
		out := map[uuid.UUID]bool{}
		for _, th := range list {
			out[th.ID] = th.OpenCallSpeech
		}
		return out
	}
	all, err := st.ListPlanningThreads(ctx, campaignID)
	if err != nil {
		t.Fatalf("ListPlanningThreads: %v", err)
	}
	if got := byID(all); len(got) != 2 || !got[spoken.ID] || got[plain.ID] {
		t.Errorf("ListPlanningThreads marks = %v, want only the spoken thread marked", got)
	}
	own, err := st.ListPlanningThreadsBy(ctx, campaignID, w.host.ID)
	if err != nil {
		t.Fatalf("ListPlanningThreadsBy: %v", err)
	}
	if got := byID(own); len(got) != 1 || !got[spoken.ID] {
		t.Errorf("ListPlanningThreadsBy marks = %v, want the spoken thread marked", got)
	}
	// A rename keeps it: the mark is permanent until the thread is deleted.
	if got, err := st.RenamePlanningThread(ctx, campaignID, spoken.ID, "renamed"); err != nil || !got.OpenCallSpeech {
		t.Errorf("RenamePlanningThread = %+v, %v; want still marked", got, err)
	}
	if got, err := st.RenamePlanningThreadBy(ctx, campaignID, spoken.ID, w.host.ID, "renamed again"); err != nil || !got.OpenCallSpeech {
		t.Errorf("RenamePlanningThreadBy = %+v, %v; want still marked", got, err)
	}
	// An exchange after the mark keeps it too.
	if _, err := st.AppendPlanningMessage(ctx, campaignID, spoken.ID, storage.PlanningRoleUser, "typed later"); err != nil {
		t.Fatalf("AppendPlanningMessage: %v", err)
	}
	if got, err := st.GetPlanningThread(ctx, campaignID, spoken.ID); err != nil || !got.OpenCallSpeech {
		t.Errorf("thread after a later message = %+v, %v; want still marked", got, err)
	}

	// Campaign scope: another campaign's id, or an unknown thread, is
	// ErrNotFound and marks nothing.
	if err := st.MarkPlanningThreadOpenCall(ctx, w.beta, plain.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("cross-campaign mark = %v, want ErrNotFound", err)
	}
	if err := st.MarkPlanningThreadOpenCall(ctx, campaignID, uuid.New()); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("mark of an unknown thread = %v, want ErrNotFound", err)
	}
	if got, err := st.GetPlanningThread(ctx, campaignID, plain.ID); err != nil || got.OpenCallSpeech {
		t.Errorf("the typed thread after the refused marks = %+v, %v; want unmarked", got, err)
	}
}
