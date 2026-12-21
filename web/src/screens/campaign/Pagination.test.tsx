import { describe, it, expect } from "vitest";
import { render, screen, fireEvent, waitFor } from "@testing-library/react";
import { createRouterTransport } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { timestampFromDate } from "@bufbuild/protobuf/wkt";

import {
  CampaignSchema,
  CampaignService,
  ChatService,
  EdgeType,
  GetCampaignRosterResponseSchema,
  GetCampaignTagsResponseSchema,
  GetKnowledgeGraphResponseSchema,
  GetPlanningCallResponseSchema,
  GetPlanningThreadResponseSchema,
  GraphEdgeSchema,
  GraphNodeSchema,
  GuestRight,
  GuestWorkspaceSchema,
  KnowledgeProposalSchema,
  ListKnowledgeProposalsResponseSchema,
  ListNodesResponseSchema,
  ListPlanningThreadsResponseSchema,
  ListSessionsResponseSchema,
  NodeSchema,
  NodeType,
  PlanningMessageSchema,
  PlanningThreadSchema,
  ProposedNodeSchema,
  SessionService,
  UserSchema,
  VoiceSessionSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { Providers } from "@/app/Providers";
import { MemoryScreenNav } from "@/app/screenNav";
import { CurrentUserProvider, type CurrentUser } from "@/app/currentUser";
import { makeQueryClient } from "@/lib/queryClient";
import { CampaignScreenProvider } from "./campaignContext";
import { KnowledgePanel } from "./KnowledgePanel";
import { PlanningPanel } from "./PlanningPanel";
import { ProposalsPanel } from "./ProposalsPanel";
import { SessionArchive } from "../session/SessionArchive";

const CAMP_ID = "11111111-1111-1111-1111-111111111111";

const GM_USER: CurrentUser = {
  ...create(UserSchema, { id: "u-gm", name: "GM Ada", avatar: "", role: "operator" }),
  tenantId: "t-1",
  hasOwnTenant: true,
  isPlatformAdmin: false,
  guest: undefined,
  guestWorkspaces: [],
};

const GUEST_USER: CurrentUser = {
  ...GM_USER,
  hasOwnTenant: false,
  guest: create(GuestWorkspaceSchema, {
    campaignId: CAMP_ID,
    campaignName: "Saltmarsh",
    tenantName: "Ada's Table",
    rights: [GuestRight.TRANSCRIPTS_READ],
  }),
};

function renderInCampaign(ui: React.ReactNode, transport: ReturnType<typeof createRouterTransport>, user = GM_USER) {
  return render(
    <CurrentUserProvider user={user}>
      <MemoryScreenNav>
        <Providers transport={transport} queryClient={makeQueryClient()}>
          <CampaignScreenProvider
            value={{
              campaign: create(CampaignSchema, { id: CAMP_ID, name: "Saltmarsh" }),
              roster: [],
              openNode: () => {},
              openAgent: () => {},
              openView: () => {},
            }}
          >
            {ui}
          </CampaignScreenProvider>
        </Providers>
      </MemoryScreenNav>
    </CurrentUserProvider>,
  );
}

describe("Web cursor pagination across all five RPCs (#831)", () => {
  it("KnowledgePanel loads additional pages for ListNodes and GetKnowledgeGraph", async () => {
    const nodeTokens: string[] = [];
    const graphTokens: string[] = [];
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        getCampaignRoster: () =>
          create(GetCampaignRosterResponseSchema, {
            campaign: create(CampaignSchema, { id: CAMP_ID, name: "Saltmarsh" }),
            roster: [],
          }),
        getCampaignTags: () => create(GetCampaignTagsResponseSchema, { entries: [] }),
        listKnowledgeProposals: () => create(ListKnowledgeProposalsResponseSchema, { proposals: [] }),
        listNodes: (req) => {
          nodeTokens.push(req.pageToken);
          if (req.pageToken === "nodes-p2") {
            return create(ListNodesResponseSchema, {
              nodes: [create(NodeSchema, { id: "n-2", nodeType: NodeType.LOCATION, name: "Harbor" })],
            });
          }
          return create(ListNodesResponseSchema, {
            nodes: [create(NodeSchema, { id: "n-1", nodeType: NodeType.NPC, name: "Bart" })],
            nextPageToken: "nodes-p2",
          });
        },
        getKnowledgeGraph: (req) => {
          graphTokens.push(req.pageToken);
          if (req.pageToken === "graph-p2") {
            return create(GetKnowledgeGraphResponseSchema, {
              nodes: [create(GraphNodeSchema, { id: "n-2", nodeType: NodeType.LOCATION, name: "Harbor" })],
              edges: [
                create(GraphEdgeSchema, {
                  id: "e-1",
                  fromNodeId: "n-1",
                  toNodeId: "n-2",
                  edgeType: EdgeType.RESIDES_IN,
                }),
              ],
            });
          }
          return create(GetKnowledgeGraphResponseSchema, {
            nodes: [create(GraphNodeSchema, { id: "n-1", nodeType: NodeType.NPC, name: "Bart" })],
            edges: [
              create(GraphEdgeSchema, {
                id: "e-1",
                fromNodeId: "n-1",
                toNodeId: "n-2",
                edgeType: EdgeType.RESIDES_IN,
              }),
            ],
            nextPageToken: "graph-p2",
          });
        },
      });
    });

    renderInCampaign(<KnowledgePanel />, transport);

    expect(await screen.findByText("Bart")).toBeInTheDocument();
    expect(screen.queryByText("Harbor")).toBeNull();

    // Load page 2 of ListNodes.
    fireEvent.click(screen.getByRole("button", { name: "Load more entries" }));
    expect(await screen.findByText("Harbor")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load more entries" })).toBeNull();
    expect(nodeTokens).toEqual(["", "nodes-p2"]);

    // Switch to Relationship map (GetKnowledgeGraph) and load page 2.
    fireEvent.click(screen.getByRole("button", { name: "Relationship map" }));
    const loadMoreGraph = await screen.findByRole("button", { name: "Load more entries" });
    fireEvent.click(loadMoreGraph);
    await waitFor(() => expect(graphTokens).toEqual(["", "graph-p2"]));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Load more entries" })).toBeNull());
  });

  it("ProposalsPanel loads additional pages via ListKnowledgeProposals", async () => {
    const tokens: string[] = [];
    const transport = createRouterTransport(({ service }) => {
      service(CampaignService, {
        getKnowledgeGraph: () => create(GetKnowledgeGraphResponseSchema, { nodes: [], edges: [] }),
        listKnowledgeProposals: (req) => {
          tokens.push(req.pageToken);
          if (req.pageToken === "prop-p2") {
            return create(ListKnowledgeProposalsResponseSchema, {
              proposals: [
                create(KnowledgeProposalSchema, {
                  id: "p-2",
                  authoringAgentName: "Butler",
                  write: {
                    case: "node",
                    value: create(ProposedNodeSchema, { nodeType: NodeType.NPC, name: "Second NPC" }),
                  },
                }),
              ],
            });
          }
          return create(ListKnowledgeProposalsResponseSchema, {
            proposals: [
              create(KnowledgeProposalSchema, {
                id: "p-1",
                authoringAgentName: "Butler",
                write: {
                  case: "node",
                  value: create(ProposedNodeSchema, { nodeType: NodeType.NPC, name: "First NPC" }),
                },
              }),
            ],
            nextPageToken: "prop-p2",
          });
        },
      });
    });

    renderInCampaign(<ProposalsPanel />, transport);

    expect(await screen.findByText("First NPC")).toBeInTheDocument();
    expect(screen.queryByText("Second NPC")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Load more suggestions" }));
    expect(await screen.findByText("Second NPC")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load more suggestions" })).toBeNull();
    expect(tokens).toEqual(["", "prop-p2"]);
  });

  it("PlanningPanel prepends older messages via GetPlanningThread cursor pagination", async () => {
    const tokens: string[] = [];
    const thread = create(PlanningThreadSchema, {
      id: "th-1",
      campaignId: CAMP_ID,
      title: "Prep",
      updatedAt: timestampFromDate(new Date("2026-12-20T12:00:00Z")),
    });
    const transport = createRouterTransport(({ service }) => {
      service(ChatService, {
        listPlanningThreads: () => create(ListPlanningThreadsResponseSchema, { threads: [thread] }),
        getPlanningCall: () => create(GetPlanningCallResponseSchema, {}),
        getPlanningThread: (req) => {
          tokens.push(req.pageToken);
          if (req.pageToken === "older-1") {
            return create(GetPlanningThreadResponseSchema, {
              thread,
              messages: [
                create(PlanningMessageSchema, { id: "m-1", role: "user", content: "Oldest opening question" }),
              ],
            });
          }
          return create(GetPlanningThreadResponseSchema, {
            thread,
            messages: [
              create(PlanningMessageSchema, { id: "m-2", role: "user", content: "Latest follow-up question" }),
            ],
            nextPageToken: "older-1",
          });
        },
      });
    });

    renderInCampaign(<PlanningPanel campaignId={CAMP_ID} />, transport);

    expect(await screen.findByText("Latest follow-up question")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Load older messages" }));
    expect(await screen.findByText("Oldest opening question")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Load older messages" })).toBeNull();
    expect(tokens).toEqual(["", "older-1"]);

    // Verify chronological ordering: older message appears before latest message in DOM.
    const oldest = screen.getByText("Oldest opening question");
    const latest = screen.getByText("Latest follow-up question");
    expect(oldest.compareDocumentPosition(latest) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("SessionArchive loads older sessions via SessionService.ListSessions cursor", async () => {
    const tokens: string[] = [];
    const transport = createRouterTransport(({ service }) => {
      service(SessionService, {
        listSessions: (req) => {
          tokens.push(req.pageToken);
          if (req.pageToken === "sess-p2") {
            return create(ListSessionsResponseSchema, {
              sessions: [
                create(VoiceSessionSchema, {
                  id: "s-older",
                  status: "ended",
                  startedAt: timestampFromDate(new Date("2026-12-01T18:00:00Z")),
                  endedAt: timestampFromDate(new Date("2026-12-01T20:00:00Z")),
                  lineCount: 42,
                }),
              ],
            });
          }
          return create(ListSessionsResponseSchema, {
            sessions: [
              create(VoiceSessionSchema, {
                id: "s-newest",
                status: "ended",
                startedAt: timestampFromDate(new Date("2026-12-15T18:00:00Z")),
                endedAt: timestampFromDate(new Date("2026-12-15T20:00:00Z")),
                lineCount: 15,
              }),
            ],
            nextPageToken: "sess-p2",
          });
        },
      });
    });

    renderInCampaign(<SessionArchive />, transport, GUEST_USER);

    const openHistory = await screen.findByTestId("session-history-open");
    fireEvent.click(openHistory);

    const loadOlder = await screen.findByRole("button", { name: "Load older sessions" });
    fireEvent.click(loadOlder);

    await waitFor(() => expect(tokens).toEqual(["", "sess-p2"]));
    await waitFor(() => expect(screen.queryByRole("button", { name: "Load older sessions" })).toBeNull());
    expect(await screen.findByText(/42/)).toBeInTheDocument();
  });
});
