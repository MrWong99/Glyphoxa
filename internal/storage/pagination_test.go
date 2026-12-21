//go:build integration

package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// TestCursorPagination_AllFiveStores verifies keyset pagination in real
// Postgres 17 for ListVoiceSessionsPage, ListNodesPage, ListGraphNodesPage +
// ListEdgesForNodes, ListPlanningMessagesPage, and
// ListPendingKnowledgeProposalsPage (#831).
func TestCursorPagination_AllFiveStores(t *testing.T) {
	dsn := startPostgres(t)
	if err := storage.MigrateUp(context.Background(), openSQL(t, dsn)); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	pool := openPool(t, dsn)
	st := storage.New(pool)
	ctx := context.Background()

	tenantID, err := st.CreateTenant(ctx, "Paging Table")
	if err != nil {
		t.Fatalf("CreateTenant: %v", err)
	}
	campID, err := st.CreateCampaign(ctx, storage.NewCampaign{
		TenantID: tenantID, Name: "Saltmarsh", System: "dnd5e", Language: "en",
	})
	if err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}

	// 1. Voice Sessions (started_at DESC, id DESC) with a timestamp tie.
	tBase := time.Date(2026, 12, 15, 18, 0, 0, 0, time.UTC)
	for _, ts := range []time.Time{tBase, tBase.Add(-time.Hour), tBase.Add(-time.Hour), tBase.Add(-2 * time.Hour), tBase.Add(-3 * time.Hour)} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO voice_sessions (id, campaign_id, status, started_at)
			 VALUES ($1, $2, 'ended', $3)`,
			uuid.New(), campID, ts); err != nil {
			t.Fatalf("insert voice_session: %v", err)
		}
	}
	allSessions, err := st.ListVoiceSessions(ctx, campID, 100)
	if err != nil || len(allSessions) != 5 {
		t.Fatalf("ListVoiceSessions = %d, %v; want 5", len(allSessions), err)
	}
	var walkedSessions []uuid.UUID
	var sPage storage.VoiceSessionPage
	sPage.Limit = 2
	for {
		rows, err := st.ListVoiceSessionsPage(ctx, campID, sPage)
		if err != nil {
			t.Fatalf("ListVoiceSessionsPage: %v", err)
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			walkedSessions = append(walkedSessions, r.ID)
		}
		last := rows[len(rows)-1]
		sPage.BeforeStartedAt, sPage.BeforeID = last.StartedAt, last.ID
	}
	if len(walkedSessions) != len(allSessions) {
		t.Fatalf("walked %d sessions, want %d", len(walkedSessions), len(allSessions))
	}
	for i := range allSessions {
		if walkedSessions[i] != allSessions[i].ID {
			t.Errorf("session[%d] = %s, want %s", i, walkedSessions[i], allSessions[i].ID)
		}
	}

	// 2. Knowledge Nodes & Graph Nodes + Edges (including case-insensitive tie and gm_private filtering).
	var nodeIDs []uuid.UUID
	for _, spec := range []struct {
		typ  storage.KGNodeType
		name string
		priv bool
	}{
		{storage.KGNodeCharacter, "Alden", false},
		{storage.KGNodeNPC, "bart", false},
		{storage.KGNodeNPC, "Bart", false}, // case-insensitive name tie
		{storage.KGNodeNPC, "Cult Leader", true},
		{storage.KGNodeLocation, "Docks", false},
	} {
		n, err := st.CreateNode(ctx, storage.NewKGNode{
			CampaignID: campID, Type: spec.typ, Name: spec.name, GMPrivate: spec.priv,
		})
		if err != nil {
			t.Fatalf("CreateNode %s: %v", spec.name, err)
		}
		nodeIDs = append(nodeIDs, n.ID)
	}
	// Edge from public Alden -> public Docks (cross-page), and public Alden -> private Cult Leader.
	ePublic, err := st.CreateEdge(ctx, storage.NewKGEdge{
		CampaignID: campID, FromNodeID: nodeIDs[0], ToNodeID: nodeIDs[4], Type: storage.KGEdgeResidesIn,
	})
	if err != nil {
		t.Fatalf("CreateEdge public: %v", err)
	}
	ePrivate, err := st.CreateEdge(ctx, storage.NewKGEdge{
		CampaignID: campID, FromNodeID: nodeIDs[0], ToNodeID: nodeIDs[3], Type: storage.KGEdgeKnows,
	})
	if err != nil {
		t.Fatalf("CreateEdge private: %v", err)
	}

	allNodes, err := st.ListNodes(ctx, campID)
	if err != nil || len(allNodes) != 5 {
		t.Fatalf("ListNodes = %d, %v; want 5", len(allNodes), err)
	}
	var walkedNodes []uuid.UUID
	nPage := storage.KGNodePage{IncludePrivate: true, Limit: 2}
	for {
		rows, err := st.ListNodesPage(ctx, campID, nPage)
		if err != nil {
			t.Fatalf("ListNodesPage: %v", err)
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			walkedNodes = append(walkedNodes, r.ID)
		}
		last := rows[len(rows)-1]
		nPage.AfterType, nPage.AfterName, nPage.AfterID = last.Type, last.Name, last.ID
	}
	if len(walkedNodes) != len(allNodes) {
		t.Fatalf("walked %d nodes, want %d", len(walkedNodes), len(allNodes))
	}
	for i := range allNodes {
		if walkedNodes[i] != allNodes[i].ID {
			t.Errorf("node[%d] = %s, want %s", i, walkedNodes[i], allNodes[i].ID)
		}
	}

	// Public-only graph pagination skips gm_private nodes and excludes edges touching private endpoints.
	var publicGraphIDs []uuid.UUID
	gPage := storage.KGNodePage{IncludePrivate: false, Limit: 2}
	seenPublicEdges := map[uuid.UUID]bool{}
	for {
		rows, err := st.ListGraphNodesPage(ctx, campID, gPage)
		if err != nil {
			t.Fatalf("ListGraphNodesPage: %v", err)
		}
		if len(rows) == 0 {
			break
		}
		ids := make([]uuid.UUID, 0, len(rows))
		for _, r := range rows {
			publicGraphIDs = append(publicGraphIDs, r.ID)
			ids = append(ids, r.ID)
		}
		edges, err := st.ListEdgesForNodes(ctx, campID, ids, false)
		if err != nil {
			t.Fatalf("ListEdgesForNodes: %v", err)
		}
		for _, e := range edges {
			seenPublicEdges[e.ID] = true
		}
		last := rows[len(rows)-1]
		gPage.AfterType, gPage.AfterName, gPage.AfterID = last.Type, last.Name, last.ID
	}
	if len(publicGraphIDs) != 4 {
		t.Fatalf("public graph nodes = %d, want 4", len(publicGraphIDs))
	}
	if !seenPublicEdges[ePublic.ID] || seenPublicEdges[ePrivate.ID] {
		t.Errorf("public edges = %v, want %s present and %s excluded", seenPublicEdges, ePublic.ID, ePrivate.ID)
	}

	// 3. Planning Messages (newest window first, seq ASC within each page, walking backwards).
	thread, err := st.CreatePlanningThread(ctx, campID, "Prep")
	if err != nil {
		t.Fatalf("CreatePlanningThread: %v", err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := st.AppendPlanningMessage(ctx, campID, thread.ID, "user", "msg"); err != nil {
			t.Fatalf("AppendPlanningMessage %d: %v", i, err)
		}
	}
	var walkedSeqs []int64
	mPage := storage.PlanningMessagePage{Limit: 2}
	for {
		rows, err := st.ListPlanningMessagesPage(ctx, campID, thread.ID, mPage)
		if err != nil {
			t.Fatalf("ListPlanningMessagesPage: %v", err)
		}
		if len(rows) == 0 {
			break
		}
		// Prepend each older chronological page so final list is [1, 2, 3, 4, 5].
		pageSeqs := make([]int64, len(rows))
		for i, r := range rows {
			pageSeqs[i] = r.Seq
		}
		walkedSeqs = append(pageSeqs, walkedSeqs...)
		if rows[0].Seq <= 1 {
			break
		}
		mPage.BeforeSeq = rows[0].Seq
	}
	if len(walkedSeqs) != 5 {
		t.Fatalf("walked seqs = %v, want [1 2 3 4 5]", walkedSeqs)
	}
	for i, s := range walkedSeqs {
		if s != int64(i+1) {
			t.Errorf("walkedSeqs[%d] = %d, want %d", i, s, i+1)
		}
	}

	// 4. Knowledge Proposals (created_at ASC, id ASC) with a timestamp tie.
	agentID, err := st.CreateAgent(ctx, storage.NewAgent{
		CampaignID: campID, Name: "Bart", Role: storage.AgentRoleCharacter, Persona: "Helpful",
	})
	if err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	for _, ts := range []time.Time{tBase, tBase, tBase.Add(time.Minute), tBase.Add(2 * time.Minute), tBase.Add(3 * time.Minute)} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO knowledge_proposal (id, campaign_id, authoring_agent_id, status, proposed_write, created_at)
			 VALUES ($1, $2, $3, 'pending', '{"kind":"node","node_type":"npc","name":"X"}'::jsonb, $4)`,
			uuid.New(), campID, agentID, ts); err != nil {
			t.Fatalf("insert proposal: %v", err)
		}
	}
	allProps, err := st.ListPendingKnowledgeProposals(ctx, campID)
	if err != nil || len(allProps) != 5 {
		t.Fatalf("ListPendingKnowledgeProposals = %d, %v; want 5", len(allProps), err)
	}
	var walkedProps []uuid.UUID
	pPage := storage.KnowledgeProposalPage{Limit: 2}
	for {
		rows, err := st.ListPendingKnowledgeProposalsPage(ctx, campID, pPage)
		if err != nil {
			t.Fatalf("ListPendingKnowledgeProposalsPage: %v", err)
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			walkedProps = append(walkedProps, r.ID)
		}
		last := rows[len(rows)-1]
		pPage.AfterCreatedAt, pPage.AfterID = last.CreatedAt, last.ID
	}
	if len(walkedProps) != len(allProps) {
		t.Fatalf("walked %d proposals, want %d", len(walkedProps), len(allProps))
	}
	for i := range allProps {
		if walkedProps[i] != allProps[i].ID {
			t.Errorf("proposal[%d] = %s, want %s", i, walkedProps[i], allProps[i].ID)
		}
	}
}
