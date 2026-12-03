import type { Transport } from "@connectrpc/connect";
import { createConnectQueryKey } from "@connectrpc/connect-query";
import type { QueryClient } from "@tanstack/react-query";

import { CampaignService } from "@gen/glyphoxa/management/v1/management_pb";
import type { ListNodesResponse, Node } from "@gen/glyphoxa/management/v1/management_pb";
import { invalidateMethodQueries } from "@/lib/queryClient";

/**
 * writeNodeToList puts a Node the server just returned (from CreateNode or
 * UpdateNode) into every cached ListNodes result, replacing its row or
 * appending it.
 *
 * The wiki keeps the entry it just saved OPEN, and it selects an entry the
 * moment it is created. Both read the row from the list, and the list refetch
 * that invalidateKnowledgeReads starts takes a round trip to land. In that gap
 * the editor would be looking at the row from BEFORE the save (facts without
 * the ids the save assigned, so a second save would insert them again), and a
 * just-created entry would not be in the list at all and would read as
 * "not in this campaign". The mutation's own response closes the gap; the
 * refetch then confirms it.
 */
export function writeNodeToList(queryClient: QueryClient, node: Node, transport?: Transport): void {
  queryClient.setQueriesData<ListNodesResponse>(
    // The transport names the Campaign Scope the entry was saved in (#692):
    // every campaign's list has its own entry, and only that one gets the row.
    { queryKey: createConnectQueryKey({ schema: CampaignService.method.listNodes, cardinality: "finite", transport }) },
    (cached) => {
      if (!cached) return cached;
      const at = cached.nodes.findIndex((n) => n.id === node.id);
      const nodes = at >= 0 ? cached.nodes.map((n, i) => (i === at ? node : n)) : [...cached.nodes, node];
      return { ...cached, nodes };
    },
  );
}

// One invalidation for every read of the Knowledge Graph (#534).
//
// The same nodes and edges are now served by EIGHT queries (plus the Characters
// that point at them, see below) — the list, the wiki
// search, a node's relations, and the whole-graph payload the Graph view renders —
// and they are mutated from three different surfaces: the Knowledge panel, the
// relations editor inside it, and the proposal review queue. Each surface used to
// invalidate the subset it happened to know about, which is a bug waiting per
// surface × per read: adding the graph read immediately made two of the three
// stale, so an edge created in the relations editor kept drawing on the graph
// until the 30s staleTime expired.
//
// So there is one helper and it drops all eight — including the two derived reads
// (#535's fact preview and #544's roster readiness), which are pure functions of
// the same nodes and edges and go stale for exactly the same reasons. Over-invalidating costs a handful
// of small refetches on a single-operator tier; under-invalidating shows the GM a
// world that does not match their own last edit, which reads as a bug in the graph
// rather than a stale cache.
export function invalidateKnowledgeReads(queryClient: QueryClient): void {
  void invalidateMethodQueries(
    queryClient,
    CampaignService.method.listNodes,
    CampaignService.method.searchNodes,
    CampaignService.method.listNodeEdges,
    CampaignService.method.getKnowledgeGraph,
    // Tags and boards REFERENCE nodes, and a node delete cascades their rows away
    // server-side. Leaving these two out left a deleted entry's tag in the campaign
    // vocabulary (click the chip, get an empty list, which reads as a broken filter)
    // and "(deleted entry)" sitting on a board — the exact "a world that does not
    // match your own last edit" this helper exists to prevent.
    CampaignService.method.getCampaignTags,
    CampaignService.method.listBoards,
    // Derived from the same nodes and edges: an edit that changes what an NPC knows
    // must not leave the lens and the readiness marks describing the old world.
    CampaignService.method.getAgentFactPreview,
    CampaignService.method.getRosterReadiness,
    // A Character points at its wiki entry (ADR-0066), and deleting that entry
    // unlinks it server-side. Left out, the Players view kept the dead node id:
    // the row read "Stand-in ready" for a Character that no longer had an entry.
    CampaignService.method.listCharacters,
  );
}

/**
 * invalidateCharacterWrites drops what creating, renaming, rebinding or deleting
 * a Character changes.
 *
 * A Character and its wiki entry are written together (ADR-0066): creating a
 * Character creates the entry, renaming renames it, deleting deletes or unlinks
 * it. So the reads of the Knowledge Graph go with the Character list —
 * otherwise the Stand-in fieldset looks a new Character's entry up in a list
 * from before it existed and reports that the profile "couldn't be loaded", and
 * the wiki keeps the old name or a deleted entry. Two surfaces write Characters
 * (the Players view and the Session screen's bind affordance); both call this.
 */
export function invalidateCharacterWrites(queryClient: QueryClient): void {
  // listCharacters is one of the reads invalidateKnowledgeReads drops.
  invalidateKnowledgeReads(queryClient);
}

/**
 * invalidateProposalReview drops everything a reviewed Knowledge Proposal changes:
 * the pending queue itself, plus every read of the KG the approved write lands in.
 *
 * Two surfaces now review the same queue — the Proposals panel and the graph
 * overlay (#537) — which is exactly the shape that produced the stale-graph bug
 * this module exists to prevent, so both call this one helper.
 */
export function invalidateProposalReview(queryClient: QueryClient): void {
  void invalidateMethodQueries(queryClient, CampaignService.method.listKnowledgeProposals);
  invalidateKnowledgeReads(queryClient);
}
