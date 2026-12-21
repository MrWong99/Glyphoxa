package rpc_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

func TestListSessions_Pagination(t *testing.T) {
	t.Parallel()
	campaignID := uuid.New()
	t1 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	// Two rows share t2 to verify tie-breaking on (started_at DESC, id DESC).
	idA := uuid.MustParse("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	idB := uuid.MustParse("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	idC := uuid.MustParse("cccccccc-cccc-cccc-cccc-cccccccccccc")
	idD := uuid.MustParse("dddddddd-dddd-dddd-dddd-dddddddddddd")
	seed := []storage.VoiceSession{
		{ID: idD, CampaignID: campaignID, Status: storage.VoiceSessionEnded, StartedAt: t1, EndReason: strPtr("gm stop")},
		{ID: idC, CampaignID: campaignID, Status: storage.VoiceSessionEnded, StartedAt: t2, EndReason: strPtr("cap")},
		{ID: idB, CampaignID: campaignID, Status: storage.VoiceSessionEnded, StartedAt: t2, EndReason: strPtr("idle")},
		{ID: idA, CampaignID: campaignID, Status: storage.VoiceSessionEnded, StartedAt: t2.Add(-time.Hour), EndReason: strPtr("err")},
	}

	store := &fakeSessionStore{
		campaign:     storage.Campaign{ID: campaignID, Name: "Saltmarsh"},
		latestErr:    storage.ErrNotFound,
		listSessions: seed,
	}
	client := newSessionClient(t, &fakeSessionManager{}, store)

	// Walk with page_size=2 (exact multiple of 4 -> page 2 must return empty next_page_token).
	var gotIDs []string
	var tok string
	for pages := 0; pages < 5; pages++ {
		resp, err := client.ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{
			PageSize:  2,
			PageToken: tok,
		}))
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		for _, s := range resp.Msg.GetSessions() {
			gotIDs = append(gotIDs, s.GetId())
		}
		tok = resp.Msg.GetNextPageToken()
		if pages == 0 && tok == "" {
			t.Fatal("page 0 missing next_page_token")
		}
		if tok == "" {
			break
		}
	}
	wantIDs := []string{idD.String(), idC.String(), idB.String(), idA.String()}
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("got %d ids (%v), want %v", len(gotIDs), gotIDs, wantIDs)
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Errorf("got[%d] = %s, want %s", i, gotIDs[i], wantIDs[i])
		}
	}

	// Oversized page_size is clamped to 200 (Limit = 201).
	if _, err := client.ListSessions(context.Background(), connect.NewRequest(&managementv1.ListSessionsRequest{PageSize: 9999})); err != nil {
		t.Fatalf("oversized page_size: %v", err)
	}
	if store.listLimit != 201 {
		t.Errorf("clamped limit = %d, want 201", store.listLimit)
	}

	// Negative page_size and corrupt/extreme cursors are rejected with InvalidArgument.
	extremeTok := base64.RawURLEncoding.EncodeToString([]byte("v1:9223372036854775807:" + idA.String()))
	for name, req := range map[string]*managementv1.ListSessionsRequest{
		"negative page_size": {PageSize: -1},
		"bad token":          {PageToken: "not-a-cursor"},
		"extreme timestamp":  {PageToken: extremeTok},
	} {
		_, err := client.ListSessions(context.Background(), connect.NewRequest(req))
		wantCode(t, name, err, connect.CodeInvalidArgument)
	}
}

func TestListNodes_PaginationAndGuestPrivateFiltering(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	campID := uuid.New()
	store := newFakeKGNodeStore()
	store.campaign = storage.Campaign{ID: campID, TenantID: tenantID, Name: "Saltmarsh"}
	store.campaignsByID[campID] = store.campaign
	n1 := storage.KGNode{ID: uuid.MustParse("10000000-0000-0000-0000-000000000001"), CampaignID: campID, Type: storage.KGNodeCharacter, Name: "Alden"}
	n2 := storage.KGNode{ID: uuid.MustParse("10000000-0000-0000-0000-000000000002"), CampaignID: campID, Type: storage.KGNodeNPC, Name: "Bart", GMPrivate: true}
	n3 := storage.KGNode{ID: uuid.MustParse("10000000-0000-0000-0000-000000000003"), CampaignID: campID, Type: storage.KGNodeNPC, Name: "Cora"}
	n4 := storage.KGNode{ID: uuid.MustParse("10000000-0000-0000-0000-000000000004"), CampaignID: campID, Type: storage.KGNodeLocation, Name: "Docks"}
	store.nodes = []storage.KGNode{n1, n2, n3, n4}

	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, KGNodes: store})
	gmCtx := auth.WithTenant(context.Background(), tenantID)

	// GM walks all 4 nodes with page_size=2.
	var gmIDs []string
	var tok string
	for {
		resp, err := srv.ListNodes(gmCtx, connect.NewRequest(&managementv1.ListNodesRequest{PageSize: 2, PageToken: tok}))
		if err != nil {
			t.Fatalf("GM ListNodes: %v", err)
		}
		for _, n := range resp.Msg.GetNodes() {
			gmIDs = append(gmIDs, n.GetId())
		}
		tok = resp.Msg.GetNextPageToken()
		if tok == "" {
			break
		}
	}
	if len(gmIDs) != 4 {
		t.Fatalf("GM got %d nodes (%v), want 4", len(gmIDs), gmIDs)
	}

	// Guest without wiki.secrets sees only public nodes (3 total), getting a FULL page of 2 on page 1.
	guestCtx := auth.WithGuest(gmCtx, auth.GuestScope{
		CampaignID: campID,
		Rights:     auth.NewRightSet(auth.RightWikiRead),
	})
	p1, err := srv.ListNodes(guestCtx, connect.NewRequest(&managementv1.ListNodesRequest{PageSize: 2}))
	if err != nil {
		t.Fatalf("guest page 1: %v", err)
	}
	if len(p1.Msg.GetNodes()) != 2 || p1.Msg.GetNextPageToken() == "" {
		t.Fatalf("guest page 1 = %d nodes, token=%q; want 2 nodes + token", len(p1.Msg.GetNodes()), p1.Msg.GetNextPageToken())
	}
	p2, err := srv.ListNodes(guestCtx, connect.NewRequest(&managementv1.ListNodesRequest{PageSize: 2, PageToken: p1.Msg.GetNextPageToken()}))
	if err != nil {
		t.Fatalf("guest page 2: %v", err)
	}
	if len(p2.Msg.GetNodes()) != 1 || p2.Msg.GetNextPageToken() != "" {
		t.Fatalf("guest page 2 = %d nodes, token=%q; want 1 node + empty token", len(p2.Msg.GetNodes()), p2.Msg.GetNextPageToken())
	}
	for _, n := range append(p1.Msg.GetNodes(), p2.Msg.GetNodes()...) {
		if n.GetId() == n2.ID.String() {
			t.Errorf("guest received gm_private node %s", n.GetId())
		}
	}

	// Invalid page_size / invalid node_type cursor -> InvalidArgument.
	badTypeTok := base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"t":"bogus","n":"x","i":"` + n1.ID.String() + `"}`))
	for name, req := range map[string]*managementv1.ListNodesRequest{
		"negative":     {PageSize: -1},
		"bad cursor":   {PageToken: "%%%"},
		"invalid type": {PageToken: badTypeTok},
	} {
		_, err := srv.ListNodes(gmCtx, connect.NewRequest(req))
		wantCode(t, name, err, connect.CodeInvalidArgument)
	}
}

func TestGetPlanningThread_Pagination(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	store := newFakeChatStore(tenantID)
	camp := store.addCampaign()
	threadID := uuid.New()
	store.threads[threadID] = storage.PlanningThread{ID: threadID, CampaignID: camp.ID, Title: "Session prep"}
	for seq := int64(1); seq <= 5; seq++ {
		store.messages[threadID] = append(store.messages[threadID], storage.PlanningMessage{
			ID: uuid.New(), ThreadID: threadID, CampaignID: camp.ID, Seq: seq, Role: "user", Content: fmt.Sprintf("m%d", seq),
		})
	}
	srv := rpc.NewChatServer(store, nil)
	ctx := auth.WithTenant(context.Background(), tenantID)

	// Page 1 returns the latest 2 messages in seq ASC order: [m4, m5].
	p1, err := srv.GetPlanningThread(ctx, connect.NewRequest(&managementv1.GetPlanningThreadRequest{
		CampaignId: camp.ID.String(), ThreadId: threadID.String(), PageSize: 2,
	}))
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if got := msgContents(p1.Msg.GetMessages()); len(got) != 2 || got[0] != "m4" || got[1] != "m5" || p1.Msg.GetNextPageToken() == "" {
		t.Fatalf("page 1 contents = %v, token=%q; want [m4 m5] + token", got, p1.Msg.GetNextPageToken())
	}

	// Page 2 returns [m2, m3].
	p2, err := srv.GetPlanningThread(ctx, connect.NewRequest(&managementv1.GetPlanningThreadRequest{
		CampaignId: camp.ID.String(), ThreadId: threadID.String(), PageSize: 2, PageToken: p1.Msg.GetNextPageToken(),
	}))
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if got := msgContents(p2.Msg.GetMessages()); len(got) != 2 || got[0] != "m2" || got[1] != "m3" || p2.Msg.GetNextPageToken() == "" {
		t.Fatalf("page 2 contents = %v, token=%q; want [m2 m3] + token", got, p2.Msg.GetNextPageToken())
	}

	// Page 3 returns [m1] with empty next_page_token.
	p3, err := srv.GetPlanningThread(ctx, connect.NewRequest(&managementv1.GetPlanningThreadRequest{
		CampaignId: camp.ID.String(), ThreadId: threadID.String(), PageSize: 2, PageToken: p2.Msg.GetNextPageToken(),
	}))
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	if got := msgContents(p3.Msg.GetMessages()); len(got) != 1 || got[0] != "m1" || p3.Msg.GetNextPageToken() != "" {
		t.Fatalf("page 3 contents = %v, token=%q; want [m1] + empty token", got, p3.Msg.GetNextPageToken())
	}

	// Invalid page_size / page_token -> InvalidArgument.
	for name, req := range map[string]*managementv1.GetPlanningThreadRequest{
		"negative":   {CampaignId: camp.ID.String(), ThreadId: threadID.String(), PageSize: -1},
		"bad cursor": {CampaignId: camp.ID.String(), ThreadId: threadID.String(), PageToken: "bad"},
		"zero seq":   {CampaignId: camp.ID.String(), ThreadId: threadID.String(), PageToken: base64.RawURLEncoding.EncodeToString([]byte("v1:0"))},
	} {
		_, err := srv.GetPlanningThread(ctx, connect.NewRequest(req))
		wantCode(t, name, err, connect.CodeInvalidArgument)
	}
}

func msgContents(ms []*managementv1.PlanningMessage) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.GetContent()
	}
	return out
}

func TestListKnowledgeProposals_Pagination(t *testing.T) {
	t.Parallel()
	store := newFakeProposalStore()
	campID := store.campaign.ID
	t0 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	ids := []uuid.UUID{
		uuid.MustParse("00000000-0000-0000-0000-000000000001"),
		uuid.MustParse("00000000-0000-0000-0000-000000000002"),
		uuid.MustParse("00000000-0000-0000-0000-000000000003"),
	}
	store.pendingProposals = []storage.KnowledgeProposal{
		{ID: ids[0], CampaignID: campID, CreatedAt: t0},
		{ID: ids[1], CampaignID: campID, CreatedAt: t0}, // timestamp tie
		{ID: ids[2], CampaignID: campID, CreatedAt: t0.Add(time.Minute)},
	}
	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Proposals: store})
	ctx := auth.WithTenant(context.Background(), uuid.New())

	var walked []string
	var tok string
	for {
		resp, err := srv.ListKnowledgeProposals(ctx, connect.NewRequest(&managementv1.ListKnowledgeProposalsRequest{
			PageSize: 2, PageToken: tok,
		}))
		if err != nil {
			t.Fatalf("ListKnowledgeProposals: %v", err)
		}
		for _, p := range resp.Msg.GetProposals() {
			walked = append(walked, p.GetId())
		}
		tok = resp.Msg.GetNextPageToken()
		if tok == "" {
			break
		}
	}
	if len(walked) != 3 || walked[0] != ids[0].String() || walked[1] != ids[1].String() || walked[2] != ids[2].String() {
		t.Fatalf("walked = %v, want %v", walked, ids)
	}

	_, err := srv.ListKnowledgeProposals(ctx, connect.NewRequest(&managementv1.ListKnowledgeProposalsRequest{PageToken: "bad"}))
	wantCode(t, "bad proposal token", err, connect.CodeInvalidArgument)
}

func TestGetKnowledgeGraph_PaginationAndCrossPageEdges(t *testing.T) {
	t.Parallel()
	tenantID := uuid.New()
	campID := uuid.New()
	store := newFakeKGGraphStore()
	store.campaign = storage.Campaign{ID: campID, TenantID: tenantID, Name: "Saltmarsh"}
	store.campaignsByID[campID] = store.campaign
	n1 := storage.KGGraphNode{ID: uuid.MustParse("20000000-0000-0000-0000-000000000001"), Type: storage.KGNodeNPC, Name: "Alice"}
	n2 := storage.KGGraphNode{ID: uuid.MustParse("20000000-0000-0000-0000-000000000002"), Type: storage.KGNodeNPC, Name: "Bob", GMPrivate: true}
	n3 := storage.KGGraphNode{ID: uuid.MustParse("20000000-0000-0000-0000-000000000003"), Type: storage.KGNodeLocation, Name: "Harbor"}
	eCross := storage.KGEdge{ID: uuid.New(), CampaignID: campID, FromNodeID: n1.ID, ToNodeID: n3.ID, Type: storage.KGEdgeResidesIn}
	eSecret := storage.KGEdge{ID: uuid.New(), CampaignID: campID, FromNodeID: n1.ID, ToNodeID: n2.ID, Type: storage.KGEdgeKnows}
	store.graphNodes = []storage.KGGraphNode{n1, n2, n3}
	store.edges = []storage.KGEdge{eCross, eSecret}

	srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, KGGraph: store})
	gmCtx := auth.WithTenant(context.Background(), tenantID)

	// GM walks 2 pages with page_size=2; both pages include eCross (deduped by client).
	seenNodes := map[string]bool{}
	seenEdges := map[string]bool{}
	var tok string
	for {
		resp, err := srv.GetKnowledgeGraph(gmCtx, connect.NewRequest(&managementv1.GetKnowledgeGraphRequest{
			PageSize: 2, PageToken: tok,
		}))
		if err != nil {
			t.Fatalf("GM GetKnowledgeGraph: %v", err)
		}
		for _, n := range resp.Msg.GetNodes() {
			seenNodes[n.GetId()] = true
		}
		for _, e := range resp.Msg.GetEdges() {
			seenEdges[e.GetId()] = true
		}
		tok = resp.Msg.GetNextPageToken()
		if tok == "" {
			break
		}
	}
	if len(seenNodes) != 3 || !seenEdges[eCross.ID.String()] || !seenEdges[eSecret.ID.String()] {
		t.Fatalf("GM graph = %d nodes, edges=%v; want 3 nodes and both edges", len(seenNodes), seenEdges)
	}

	// Guest without wiki.secrets paginates public nodes and NEVER receives eSecret even across pages.
	guestCtx := auth.WithGuest(gmCtx, auth.GuestScope{
		CampaignID: campID,
		Rights:     auth.NewRightSet(auth.RightWikiRead),
	})
	gp1, err := srv.GetKnowledgeGraph(guestCtx, connect.NewRequest(&managementv1.GetKnowledgeGraphRequest{PageSize: 1}))
	if err != nil {
		t.Fatalf("guest graph p1: %v", err)
	}
	if len(gp1.Msg.GetNodes()) != 1 || gp1.Msg.GetNextPageToken() == "" {
		t.Fatalf("guest graph p1 = %d nodes, token=%q", len(gp1.Msg.GetNodes()), gp1.Msg.GetNextPageToken())
	}
	for _, e := range gp1.Msg.GetEdges() {
		if e.GetId() == eSecret.ID.String() {
			t.Errorf("guest graph leaked private edge %s", e.GetId())
		}
	}
	gp2, err := srv.GetKnowledgeGraph(guestCtx, connect.NewRequest(&managementv1.GetKnowledgeGraphRequest{
		PageSize: 1, PageToken: gp1.Msg.GetNextPageToken(),
	}))
	if err != nil {
		t.Fatalf("guest graph p2: %v", err)
	}
	if len(gp2.Msg.GetNodes()) != 1 || gp2.Msg.GetNodes()[0].GetId() != n3.ID.String() || gp2.Msg.GetNextPageToken() != "" {
		t.Fatalf("guest graph p2 = %+v", gp2.Msg)
	}

	_, err = srv.GetKnowledgeGraph(gmCtx, connect.NewRequest(&managementv1.GetKnowledgeGraphRequest{PageSize: -1}))
	wantCode(t, "negative graph page_size", err, connect.CodeInvalidArgument)
}
