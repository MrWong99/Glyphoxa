package rpc_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1/managementv1connect"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// scopeWorld is one Tenant with campaign A (the durable selection, the most
// recent and the live one) and campaign B, which the request names.
type scopeWorld struct {
	tenant uuid.UUID
	a, b   storage.Campaign
}

func newScopeWorld() scopeWorld {
	tenant := uuid.New()
	return scopeWorld{
		tenant: tenant,
		a:      storage.Campaign{ID: uuid.New(), TenantID: tenant, Name: "A"},
		b:      storage.Campaign{ID: uuid.New(), TenantID: tenant, Name: "B"},
	}
}

// seed makes every ambient step of the walk answer A and lets B be loaded.
func (w scopeWorld) seed(fa *fakeActive) {
	fa.campaign, fa.forUser = w.a, w.a
	fa.campaignsByID[w.a.ID] = w.a
	fa.campaignsByID[w.b.ID] = w.b
}

// serve mounts srv for a GM of the world's Tenant with campaign A live, and
// stands in for the policy interceptor's Campaign Scope extraction.
func (w scopeWorld) serve(t *testing.T, srv *rpc.CampaignServer) managementv1connect.CampaignServiceClient {
	t.Helper()
	srv.SetSessions(liveMgr(w.a.ID))
	inject := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			ctx = auth.WithUser(ctx, storage.User{DiscordUserID: "999"})
			ctx = auth.WithTenant(ctx, w.tenant)
			if g, ok := req.Any().(interface{ GetCampaignId() string }); ok {
				id, _ := uuid.Parse(g.GetCampaignId())
				ctx = auth.WithCampaignScope(ctx, auth.NewCampaignScope(id))
			}
			return next(ctx, req)
		}
	})
	return campaignClientServe(t, srv, connect.WithInterceptors(inject))
}

// TestCreate_LandsInRequestedCampaignNotAmbient is #692's four named
// regressions: with A durable AND live, a create that names B lands in B.
func TestCreate_LandsInRequestedCampaignNotAmbient(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// run performs the create naming campaign b and returns the campaign
		// id the row was written under.
		run func(t *testing.T, w scopeWorld) uuid.UUID
	}{
		{"CreateNode", func(t *testing.T, w scopeWorld) uuid.UUID {
			store := newFakeKGNodeStore()
			w.seed(store.fakeActive)
			client := w.serve(t, rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, KGNodes: store}))
			if _, err := client.CreateNode(context.Background(), connect.NewRequest(&managementv1.CreateNodeRequest{
				NodeType: managementv1.NodeType_NODE_TYPE_NOTE, Name: "Vault", CampaignId: w.b.ID.String(),
			})); err != nil {
				t.Fatalf("CreateNode: %v", err)
			}
			if len(store.nodesCreated) != 1 {
				t.Fatalf("created %d nodes, want 1", len(store.nodesCreated))
			}
			return store.nodesCreated[0].CampaignID
		}},
		{"CreateAgent", func(t *testing.T, w scopeWorld) uuid.UUID {
			store := newFakeAgentStore()
			w.seed(store.fakeActive)
			client := w.serve(t, rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Agents: store}))
			if _, err := client.CreateAgent(context.Background(), connect.NewRequest(&managementv1.CreateAgentRequest{
				Name: "New NPC", CampaignId: w.b.ID.String(),
			})); err != nil {
				t.Fatalf("CreateAgent: %v", err)
			}
			if len(store.created) != 1 {
				t.Fatalf("created %d agents, want 1", len(store.created))
			}
			return store.created[0].CampaignID
		}},
		{"CreateMap", func(t *testing.T, w scopeWorld) uuid.UUID {
			active, store := newFakeActive(), newFakeMapStore()
			w.seed(active)
			srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: active, Maps: store})
			srv.SetBlobs(newMemBlobs())
			req := createReq("Saltmarsh")
			req.CampaignId = w.b.ID.String()
			if _, err := w.serve(t, srv).CreateMap(context.Background(), connect.NewRequest(req)); err != nil {
				t.Fatalf("CreateMap: %v", err)
			}
			if len(store.created) != 1 {
				t.Fatalf("created %d maps, want 1", len(store.created))
			}
			return store.created[0].CampaignID
		}},
		{"ApplyGeneratedKnowledge", func(t *testing.T, w scopeWorld) uuid.UUID {
			store := newFakeAssistStore()
			w.seed(store.fakeActive)
			client := w.serve(t, rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Assist: store}))
			if _, err := client.ApplyGeneratedKnowledge(context.Background(), connect.NewRequest(&managementv1.ApplyGeneratedKnowledgeRequest{
				Nodes:      []*managementv1.DraftNode{{NodeType: managementv1.NodeType_NODE_TYPE_NPC, Name: "Wilhelmine"}},
				CampaignId: w.b.ID.String(),
			})); err != nil {
				t.Fatalf("ApplyGeneratedKnowledge: %v", err)
			}
			return store.appliedCampaign
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newScopeWorld()
			if got := tc.run(t, w); got != w.b.ID {
				t.Fatalf("row landed in %s, want the requested campaign B %s (ambient A is %s)", got, w.b.ID, w.a.ID)
			}
		})
	}
}
