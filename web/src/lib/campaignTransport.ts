import type { DescMethod } from "@bufbuild/protobuf";
import type { Transport } from "@connectrpc/connect";
import { addStaticKeyToTransport } from "@connectrpc/connect-query";

import { AuthService, CampaignService } from "@gen/glyphoxa/management/v1/management_pb";

// The Campaign Scope on the wire (#692). A tab under /c/<id>/ talks about ONE
// campaign, and every request it makes says which: this transport fills the
// request's campaign_id with the scope's campaign wherever the method has such
// a field and the caller left it empty. The server validates it on every call
// (Tenant, guest pin, archived) and only falls back to the ambient Active
// Campaign when it is empty — so screens need no edits, and none can forget.
//
// The static key puts the campaign into every query key this transport backs
// (`transport: "campaign:<id>"`): two campaigns' answers never share a cache
// entry, while a key built WITHOUT a transport still prefix-matches all of
// them (invalidation sweeps keep working).
//
// Two methods carry a campaign_id that is a TARGET rather than a scope, and
// are sent as the caller wrote them: SetActiveCampaign (the campaign to make
// the default) and SwitchWorkspace (the Workspace to act as; empty means the
// own Tenant, which an injected id would turn into a guest switch). Streams
// pass through untouched.

const TARGET_NOT_SCOPE = new Set([
  `${CampaignService.typeName}/${CampaignService.method.setActiveCampaign.name}`,
  `${AuthService.typeName}/${AuthService.method.switchWorkspace.name}`,
]);

function takesScope(method: DescMethod): boolean {
  return "campaignId" in method.input.field && !TARGET_NOT_SCOPE.has(`${method.parent.typeName}/${method.name}`);
}

export function campaignTransport(base: Transport, campaignId: string): Transport {
  const scoped: Transport = {
    unary(method, signal, timeoutMs, header, input, contextValues) {
      const named = (input as { campaignId?: unknown }).campaignId;
      const next =
        takesScope(method) && (named === undefined || named === "") ? { ...input, campaignId } : input;
      return base.unary(method, signal, timeoutMs, header, next, contextValues);
    },
    stream: (...args) => base.stream(...args),
  };
  return addStaticKeyToTransport(scoped, `campaign:${campaignId}`);
}
