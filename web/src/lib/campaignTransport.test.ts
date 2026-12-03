import { describe, expect, it } from "vitest";
import { createRouterTransport, createClient } from "@connectrpc/connect";
import { create } from "@bufbuild/protobuf";
import { createConnectQueryKey } from "@connectrpc/connect-query";
import { QueryClient } from "@tanstack/react-query";

import {
  AuthService,
  CampaignService,
  ChatService,
  ListCampaignsResponseSchema,
  ListNodesResponseSchema,
  SetActiveCampaignResponseSchema,
  SwitchWorkspaceResponseSchema,
} from "@gen/glyphoxa/management/v1/management_pb";
import { campaignTransport } from "./campaignTransport";

// The Campaign Scope on the wire (#692): every request a scoped tree makes
// names the campaign of its URL, unless the caller already named one.

function recorder() {
  const seen: Record<string, unknown>[] = [];
  const base = createRouterTransport(({ service }) => {
    service(CampaignService, {
      listNodes: (req) => {
        seen.push({ method: "listNodes", campaignId: req.campaignId });
        return create(ListNodesResponseSchema, {});
      },
      listCampaigns: (req) => {
        seen.push({ method: "listCampaigns", ...req });
        return create(ListCampaignsResponseSchema, {});
      },
      setActiveCampaign: (req) => {
        seen.push({ method: "setActiveCampaign", campaignId: req.campaignId });
        return create(SetActiveCampaignResponseSchema, {});
      },
    });
    service(AuthService, {
      switchWorkspace: (req) => {
        seen.push({ method: "switchWorkspace", campaignId: req.campaignId });
        return create(SwitchWorkspaceResponseSchema, {});
      },
    });
  });
  return { base, seen };
}

describe("campaignTransport", () => {
  it("names the scope's campaign on a campaign-scoped request", async () => {
    const { base, seen } = recorder();
    await createClient(CampaignService, campaignTransport(base, "camp-a")).listNodes({});
    expect(seen).toEqual([{ method: "listNodes", campaignId: "camp-a" }]);
  });

  it("keeps a campaign the caller named itself", async () => {
    const { base, seen } = recorder();
    await createClient(CampaignService, campaignTransport(base, "camp-a")).listNodes({ campaignId: "camp-b" });
    expect(seen).toEqual([{ method: "listNodes", campaignId: "camp-b" }]);
  });

  it("leaves SetActiveCampaign and SwitchWorkspace alone: their campaign_id is the target, not a scope", async () => {
    const { base, seen } = recorder();
    const scoped = campaignTransport(base, "camp-a");
    await createClient(CampaignService, scoped).setActiveCampaign({ campaignId: "camp-b" });
    await createClient(AuthService, scoped).switchWorkspace({ campaignId: "" });
    expect(seen).toEqual([
      { method: "setActiveCampaign", campaignId: "camp-b" },
      { method: "switchWorkspace", campaignId: "" },
    ]);
  });

  it("sends a method without a campaign_id field as it is", async () => {
    const { base, seen } = recorder();
    await createClient(CampaignService, campaignTransport(base, "camp-a")).listCampaigns({});
    expect(seen).toHaveLength(1);
    expect(seen[0]).not.toHaveProperty("campaignId");
  });

  it("passes streams through untouched", () => {
    const calls: unknown[] = [];
    const base = createRouterTransport(() => {});
    const spy = { ...base, stream: (...args: unknown[]) => (calls.push(args), Promise.reject(new Error("x"))) };
    const scoped = campaignTransport(spy as typeof base, "camp-a");
    const input = (async function* () {})();
    void scoped.stream(ChatService.method.planningExchange as never, undefined, undefined, undefined, input as never).catch(() => {});
    expect(calls).toHaveLength(1);
    expect((calls[0] as unknown[])[4]).toBe(input);
  });

  it("keys the cache per campaign, and a key without a transport matches every campaign", () => {
    const { base } = recorder();
    const keyA = createConnectQueryKey({
      schema: CampaignService.method.listNodes,
      input: {},
      transport: campaignTransport(base, "camp-a"),
      cardinality: "finite",
    });
    const keyB = createConnectQueryKey({
      schema: CampaignService.method.listNodes,
      input: {},
      transport: campaignTransport(base, "camp-b"),
      cardinality: "finite",
    });
    expect(keyA[1]).toMatchObject({ transport: "campaign:camp-a" });
    expect(keyA).not.toEqual(keyB);

    const qc = new QueryClient();
    qc.setQueryData(keyA, create(ListNodesResponseSchema, {}));
    qc.setQueryData(keyB, create(ListNodesResponseSchema, {}));
    const prefix = createConnectQueryKey({ schema: CampaignService.method.listNodes, cardinality: undefined });
    expect(qc.getQueryCache().findAll({ queryKey: prefix })).toHaveLength(2);
  });
});
