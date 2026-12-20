package rpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/limits"
	"github.com/MrWong99/Glyphoxa/internal/rpc"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// planQuotaStore is a fixed limits.QuotaStore: one Plan, one usage.
type planQuotaStore struct {
	limits   string
	usage    limits.Usage
	usageErr error
}

func (s planQuotaStore) TenantPlanLimits(context.Context, uuid.UUID) (json.RawMessage, bool, error) {
	return json.RawMessage(s.limits), true, nil
}

func (s planQuotaStore) TenantResourceUsage(context.Context, uuid.UUID, bool) (limits.Usage, error) {
	if s.usageErr != nil {
		return limits.Usage{}, s.usageErr
	}
	return s.usage, nil
}

// TestApproveKnowledgeProposal_CountsWhatTheKindAdds pins the Plan Limit check
// of an approval to what it writes: a fact adds no Node, an edge adds an edge,
// only a node proposal adds a Node (ADR-0069 S3).
func TestApproveKnowledgeProposal_CountsWhatTheKindAdds(t *testing.T) {
	t.Parallel()
	full := planQuotaStore{
		limits: `{"max_nodes": 10, "max_edges": 5, "max_text_bytes": 1000}`,
		usage:  limits.Usage{Nodes: 10, Edges: 5, TextBytes: 10},
	}
	for name, tc := range map[string]struct {
		write     tool.ProposedWrite
		usage     limits.Usage
		wantLimit string // "" = approved
	}{
		"fact at node and edge cap is approved": {
			write: tool.ProposedWrite{Kind: kgvocab.KindFact, Subject: "Mira", AspectKey: "k", Fact: "likes tea"},
			usage: full.usage,
		},
		"node at node cap is refused": {
			write:     tool.ProposedWrite{Kind: kgvocab.KindNode, Name: "Mira", NodeType: "npc", Body: "b"},
			usage:     full.usage,
			wantLimit: string(limits.MaxNodes),
		},
		"edge at edge cap is refused": {
			write:     tool.ProposedWrite{Kind: kgvocab.KindEdge, Subject: "Mira", Relation: "knows", Target: "Bo"},
			usage:     limits.Usage{Nodes: 1, Edges: 5},
			wantLimit: string(limits.MaxEdges),
		},
		"edge at node cap is approved": {
			write: tool.ProposedWrite{Kind: kgvocab.KindEdge, Subject: "Mira", Relation: "knows", Target: "Bo"},
			usage: limits.Usage{Nodes: 10, Edges: 1},
		},
		"fact over the text cap is refused": {
			write:     tool.ProposedWrite{Kind: kgvocab.KindFact, Subject: "Mira", AspectKey: "k", Fact: "likes tea"},
			usage:     limits.Usage{TextBytes: 995},
			wantLimit: string(limits.MaxTextBytes),
		},
		"node over the text cap is refused": {
			write:     tool.ProposedWrite{Kind: kgvocab.KindNode, Name: "Mira", NodeType: "npc", Body: "123456"},
			usage:     limits.Usage{Nodes: 1, TextBytes: 995},
			wantLimit: string(limits.MaxTextBytes),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newFakeProposalStore()
			store.campaign = storage.Campaign{ID: uuid.New(), TenantID: uuid.New()}
			tc.write.V = kgvocab.ProposalWriteVersion
			store.getProposal = storage.KnowledgeProposal{ProposedWrite: proposalRaw(t, tc.write)}
			srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Proposals: store})
			srv.SetQuota(limits.NewQuota(planQuotaStore{limits: full.limits, usage: tc.usage}, limits.Limits{}, limits.Limits{}))
			client := campaignClientServe(t, srv)

			_, err := client.ApproveKnowledgeProposal(context.Background(),
				connect.NewRequest(&managementv1.ApproveKnowledgeProposalRequest{Id: uuid.New().String()}))
			if tc.wantLimit == "" {
				if err != nil {
					t.Fatalf("approve: %v", err)
				}
				if len(store.approveCalls) != 1 {
					t.Fatalf("approve calls = %d, want 1", len(store.approveCalls))
				}
				return
			}
			if got := connect.CodeOf(err); got != connect.CodeResourceExhausted {
				t.Fatalf("code = %v (%v), want ResourceExhausted", got, err)
			}
			var ce *connect.Error
			if !errors.As(err, &ce) || ce.Meta().Get(limits.LimitHeader) != tc.wantLimit {
				t.Errorf("limit header = %q, want %q", ce.Meta().Get(limits.LimitHeader), tc.wantLimit)
			}
			if len(store.approveCalls) != 0 {
				t.Errorf("approve ran %d times on a refusal", len(store.approveCalls))
			}
		})
	}
}

func TestApproveKnowledgeProposal_QuotaReadErrorMappings(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err  error
		want connect.Code
	}{
		"store error": {err: errors.New("db blip"), want: connect.CodeUnavailable},
		"canceled":    {err: context.Canceled, want: connect.CodeCanceled},
		"deadline":    {err: context.DeadlineExceeded, want: connect.CodeDeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := newFakeProposalStore()
			store.campaign = storage.Campaign{ID: uuid.New(), TenantID: uuid.New()}
			w := tool.ProposedWrite{V: kgvocab.ProposalWriteVersion, Kind: kgvocab.KindNode, Name: "Mira", NodeType: "npc", Body: "b"}
			store.getProposal = storage.KnowledgeProposal{ProposedWrite: proposalRaw(t, w)}
			srv := rpc.NewCampaignServerWith(rpc.CampaignStores{Active: store, Proposals: store})
			srv.SetQuota(limits.NewQuota(planQuotaStore{limits: `{"max_nodes": 10}`, usageErr: tc.err}, limits.Limits{}, limits.Limits{}))
			client := campaignClientServe(t, srv)

			_, err := client.ApproveKnowledgeProposal(context.Background(),
				connect.NewRequest(&managementv1.ApproveKnowledgeProposalRequest{Id: uuid.New().String()}))
			if got := connect.CodeOf(err); got != tc.want {
				t.Fatalf("code = %v (%v), want %v", got, err, tc.want)
			}
			if len(store.approveCalls) != 0 {
				t.Errorf("approve ran %d times on quota read error", len(store.approveCalls))
			}
		})
	}
}
