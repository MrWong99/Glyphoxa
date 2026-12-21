// Package knowledge is the storage-backed adapter behind the read-only knowledge
// Tools (#296, S1): it wraps internal/storage's retrieval paths in the neutral,
// storage-free interfaces pkg/tool declares (tool.TranscriptSearcher,
// tool.KGReader), so pkg/tool never imports internal/storage. That import edge
// would be a cycle — storage already imports pkg/tool (the grant editor lists the
// Registry) — which is exactly why the seam is inverted here: the sources are
// injected as narrow interfaces and this package is the production wiring.
//
// It mirrors the kgfacts pattern (internal/kgfacts): a Store for the reads plus the
// run context's [session.Identity] for the active Campaign (#488 — no session seam,
// so N concurrent sessions each scope to their OWN Campaign from the ambient run
// context rather than a single-active global read), with "no session Identity →
// error" so a Tool called outside a live turn reports it cleanly rather than
// reading nothing.
// The prompt-facing KG fact reads run exclusively through the [PromptKG] seam,
// which has no method that can return a gm_private row (#450) — filtering is
// enforced by that interface, see the gm_private seam test in internal/storage.
package knowledge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/session"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/internal/textnorm"
	"github.com/MrWong99/Glyphoxa/pkg/kgvocab"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// ErrNoActiveSession is returned by the campaign-scoped reads when no Voice
// Session is live: the active session is what resolves the Campaign to scope to,
// so without one there is nothing to search. The Tool handler surfaces it as an
// error result the LLM can read ("knowledge is unavailable right now"), never a
// panic or a silent empty read against the wrong Campaign.
var ErrNoActiveSession = errors.New("knowledge: no active voice session")

// PromptKG is the prompt-facing KG read seam (#450): the ONLY surface the
// adapter's fact reads (OwnNodeFacts, SearchFacts — both of which land in an
// Agent's prompt) may touch. Every method is gm_private-filtered in storage and
// the interface deliberately declares NO unfiltered read, so wiring a GM-facing
// read into prompt assembly is unrepresentable here — the guard is the type, not
// a per-call-site comment. storage.PromptKGView satisfies it.
type PromptKG interface {
	// SearchPublicNodes is the prompt-facing KG search: gm_private Nodes are
	// EXCLUDED in the query (before the LIMIT), so a GM-only Node never reaches a
	// prompt and a public match is not starved by top-ranked private hits (ADR-0008).
	SearchPublicNodes(ctx context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.KGNode, error)
	// AgentNodeFacts is the Agent's own edge-aware neighbourhood, already
	// gm_private-filtered (#133).
	AgentNodeFacts(ctx context.Context, agentID uuid.UUID) ([]storage.KGNode, error)
}

// Compile-time assertion: the storage prompt view satisfies the seam.
var _ PromptKG = storage.PromptKGView{}

// Store is the narrow set of NON-prompt storage reads/writes the adapter needs —
// the transcript search plus the Knowledge Proposal write path (ADR-0052, already
// GM-gated). *storage.Store satisfies it. Kept local (not the whole
// *storage.Store) so the adapter's contract is explicit and unit-fakeable. The
// prompt-facing KG fact reads live on [PromptKG] instead (#450).
type Store interface {
	// SearchTranscriptLines is the campaign-scoped transcript search (#120).
	SearchTranscriptLines(ctx context.Context, campaignID uuid.UUID, query string, limit int) ([]storage.TranscriptLine, error)
	// AgentLinkedNode is the Agent's own linked Node (the NPC-Node↔Agent link),
	// the anchor an own_node-scoped remember_knowledge proposal attaches to (#300,
	// ADR-0052). ok=false means the Agent has no linked entry.
	AgentLinkedNode(ctx context.Context, agentID uuid.UUID) (storage.KGNode, bool, error)
	// CreateKnowledgeProposal records a pending Knowledge Proposal (#300,
	// ADR-0052) — the sole effect of remember_knowledge. proposedWrite is the raw
	// jsonb payload; surface names the filing surface (ADR-0052/0062/0074, #646);
	// nothing touches kg_node/kg_edge until the GM approves.
	CreateKnowledgeProposal(ctx context.Context, campaignID, agentID uuid.UUID, proposedWrite []byte, surface storage.ProposalSurface) error
	// ListPendingKnowledgeProposals backs the #411 write-time dedup: the pending
	// queue a re-proposal is checked against.
	ListPendingKnowledgeProposals(ctx context.Context, campaignID uuid.UUID) ([]storage.KnowledgeProposal, error)
	// ListNodes resolves a campaign-scoped proposal's subject Node by name so its
	// established body facts can be dedup candidates (#411, write path — its output
	// is Go-filtered for gm_private before any echo, see ExistingKnowledge).
	ListNodes(ctx context.Context, campaignID uuid.UUID) ([]storage.KGNode, error)
}

// Adapter implements both tool.TranscriptSearcher and tool.KGReader over a
// storage Store and the prompt-facing [PromptKG] read seam. Safe for concurrent use
// (its deps are). Build it once at web boot and set it on the session Manager's
// base config; each Tool call resolves its Campaign from the run context's
// [session.Identity], so N concurrent sessions each read their own Campaign (#488).
type Adapter struct {
	store Store
	kg    PromptKG // prompt-facing KG fact reads ONLY (#450)
}

// New builds the adapter over the non-prompt store reads and the prompt-facing KG
// read seam (pass storage's PromptKG() view). Both deps must be non-nil — they are
// wiring requirements, so a nil is a boot bug, not a runtime condition. The active
// Campaign is no longer a construction dep (#488): it comes from the per-call run
// context's [session.Identity].
func New(store Store, kg PromptKG) *Adapter {
	if store == nil || kg == nil {
		panic("knowledge: New: nil store or prompt KG")
	}
	return &Adapter{store: store, kg: kg}
}

// campaignKey is the unexported ctx key [WithCampaign]'s explicit override
// travels under, so no other package can collide with or forge it.
type campaignKey struct{}

// proposalSurfaceKey is the unexported ctx key [WithProposalSurface]'s explicit
// surface stamp travels under, so no other package can collide with or forge it.
type proposalSurfaceKey struct{}

// WithCampaign stamps an EXPLICIT Campaign scope onto ctx for the knowledge
// adapters — the off-session path (#592, ADR-0062): the Butler planning chat
// runs the same proposal-mediated write and recap tools with no Voice Session
// to resolve a Campaign from, so its exchange stamps the campaign it already
// authorized. It is set by the chat engine from server state, never from LLM
// arguments (ADR-0029), and it takes precedence over a [session.Identity] —
// though the two never coexist in practice (an exchange ctx is not a turn ctx).
func WithCampaign(ctx context.Context, campaignID uuid.UUID) context.Context {
	return context.WithValue(ctx, campaignKey{}, campaignID)
}

// WithProposalSurface stamps the Knowledge Proposal surface onto ctx for the
// knowledge adapter (ADR-0052, ADR-0062, ADR-0074, #646). Set by
// planchat.Engine from server state (never from LLM arguments) so Open
// Planning Calls stamp [storage.ProposalSurfaceOpenPlanningCall] while typed
// planning chat and GM-only Planning Calls stamp [storage.ProposalSurfaceChat].
func WithProposalSurface(ctx context.Context, surface storage.ProposalSurface) context.Context {
	return context.WithValue(ctx, proposalSurfaceKey{}, surface)
}

// callerSurfaceFromContext resolves the caller's proposal surface from ctx, or
// ok=false when an explicit [WithProposalSurface] stamp is empty/invalid or
// when ctx carries neither [WithCampaign] nor [session.Identity].
//
// Callers use ok=false to fail closed in opposite directions:
//   - CreateProposal stores [storage.ProposalSurfaceChat] (GM-private, never
//     echoed into player-audible voice surfaces).
//   - ExistingKnowledge echoes nothing into OwnPending (never leaks GM-private
//     chat proposals to an unrecognized caller).
func callerSurfaceFromContext(ctx context.Context) (storage.ProposalSurface, bool) {
	if s, ok := ctx.Value(proposalSurfaceKey{}).(storage.ProposalSurface); ok {
		if s.Valid() {
			return s, true
		}
		return "", false
	}
	if id, ok := ctx.Value(campaignKey{}).(uuid.UUID); ok && id != uuid.Nil {
		return storage.ProposalSurfaceChat, true
	}
	if _, ok := session.FromContext(ctx); ok {
		return storage.ProposalSurfaceVoice, true
	}
	return "", false
}

// campaignFromContext resolves the Campaign a knowledge read/write scopes to:
// the [WithCampaign] explicit override first (the off-session chat path), else
// the run context's [session.Identity] (#488 — the live voice path). ok=false
// means neither is present (a Tool called outside both surfaces).
func campaignFromContext(ctx context.Context) (uuid.UUID, bool) {
	if id, ok := ctx.Value(campaignKey{}).(uuid.UUID); ok && id != uuid.Nil {
		return id, true
	}
	if id, ok := session.FromContext(ctx); ok {
		return id.CampaignID, true
	}
	return uuid.Nil, false
}

// activeCampaign resolves the Campaign the current call scopes to — the
// [WithCampaign] override or the live Voice Session ([campaignFromContext]) —
// or ErrNoActiveSession when the ctx carries neither (a Tool called outside a
// live turn or a chat exchange).
func (a *Adapter) activeCampaign(ctx context.Context) (uuid.UUID, error) {
	id, ok := campaignFromContext(ctx)
	if !ok {
		return uuid.Nil, ErrNoActiveSession
	}
	return id, nil
}

// SearchTranscript implements [tool.TranscriptSearcher]. It searches the active
// Campaign's persisted transcript (#120) and projects each Line into a
// storage-free [tool.TranscriptHit]. The Campaign comes from the active session,
// never the caller, so the search can never cross Campaigns. No session yields
// ErrNoActiveSession.
func (a *Adapter) SearchTranscript(ctx context.Context, query string, limit int) ([]tool.TranscriptHit, error) {
	campaignID, err := a.activeCampaign(ctx)
	if err != nil {
		return nil, err
	}
	lines, err := a.store.SearchTranscriptLines(ctx, campaignID, query, limit)
	if err != nil {
		return nil, fmt.Errorf("knowledge: search transcript: %w", err)
	}
	hits := make([]tool.TranscriptHit, 0, len(lines))
	for _, l := range lines {
		hits = append(hits, tool.TranscriptHit{
			Who:  l.Who,
			Kind: l.Kind,
			Text: l.Text,
			At:   l.TS,
		})
	}
	return hits, nil
}

// OwnNodeFacts implements [tool.KGReader]. It returns the Agent's own linked Node
// plus its single-hop neighbourhood (#133), read through the [PromptKG] seam
// (gm_private filtering enforced by that interface, #450). The agentID is the
// caller identity threaded from the turn ctx (never the LLM args); an empty or
// unparseable id has no neighbourhood to scope to and yields no facts (never a
// wider fallback).
func (a *Adapter) OwnNodeFacts(ctx context.Context, agentID string) ([]tool.KGFact, error) {
	aid, err := uuid.Parse(agentID)
	if err != nil || aid == uuid.Nil {
		return nil, nil
	}
	nodes, err := a.kg.AgentNodeFacts(ctx, aid)
	if err != nil {
		return nil, fmt.Errorf("knowledge: own node facts: %w", err)
	}
	return toFacts(nodes), nil
}

// SearchFacts implements [tool.KGReader]. It runs the campaign-wide KG search for
// the Butler's grant through the [PromptKG] seam, whose SearchPublicNodes
// EXCLUDES gm_private Nodes in the query itself, before the LIMIT (gm_private
// filtering enforced by that interface, #450 — see the seam test in
// internal/storage). No session yields ErrNoActiveSession.
func (a *Adapter) SearchFacts(ctx context.Context, query string, limit int) ([]tool.KGFact, error) {
	campaignID, err := a.activeCampaign(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := a.kg.SearchPublicNodes(ctx, campaignID, query, limit)
	if err != nil {
		return nil, fmt.Errorf("knowledge: search facts: %w", err)
	}
	return toFacts(nodes), nil
}

// toFacts projects storage Nodes into storage-free [tool.KGFact]s, mapping the
// Node type onto its GM-facing label here (so pkg/tool needs no storage enum).
//
// The Body carries the Node's public Aspects ahead of its free-form remainder
// (#542). A GM-approved fact now lands as an Aspect row, so reading `body` alone
// would make the Butler's kg_query blind to everything approved since this slice —
// the facts it is most likely to be asked about. The Aspects reaching here are
// already public-only: they came through the [PromptKG] seam.
func toFacts(nodes []storage.KGNode) []tool.KGFact {
	out := make([]tool.KGFact, 0, len(nodes))
	for _, n := range nodes {
		body := strings.TrimSpace(n.Body)
		if lines := n.AspectLines(true); len(lines) > 0 {
			body = strings.TrimSpace(strings.Join(lines, "\n") + "\n\n" + body)
		}
		out = append(out, tool.KGFact{
			Name: n.Name,
			Type: typeLabel(n.Type),
			Body: body,
		})
	}
	return out
}

// typeLabel maps a Node type onto its GM-facing label via the single label map
// in pkg/kgvocab (#449); an unknown type falls back to "Note" there.
func typeLabel(t storage.KGNodeType) string {
	return kgvocab.NodeTypeLabel(string(t))
}

// proposalWriteTimeout bounds the cancel-immune proposal INSERT: ADR-0052 barge
// semantics require the write to SURVIVE the turn's cancellation (a barged reply
// still yields its proposal), so it runs under context.WithoutCancel; the timeout
// then prevents a goroutine leak if the DB is wedged.
const proposalWriteTimeout = 5 * time.Second

// OwnNode implements [tool.KGWriter]. It resolves the caller's own linked Node
// (ADR-0008) for own_node-scoped proposals. The agentID is the turn ctx caller,
// never the LLM args; an empty or unparseable id has no linked Node (ok=false),
// so the handler refuses rather than proposing against a wrong Node.
func (a *Adapter) OwnNode(ctx context.Context, agentID string) (tool.KGNodeRef, bool, error) {
	aid, err := uuid.Parse(agentID)
	if err != nil || aid == uuid.Nil {
		return tool.KGNodeRef{}, false, nil
	}
	node, ok, err := a.store.AgentLinkedNode(ctx, aid)
	if err != nil {
		return tool.KGNodeRef{}, false, fmt.Errorf("knowledge: own node: %w", err)
	}
	if !ok {
		return tool.KGNodeRef{}, false, nil
	}
	return tool.KGNodeRef{ID: node.ID.String(), Name: node.Name}, true, nil
}

// CreateProposal implements [tool.KGWriter]. It resolves the Campaign from the
// active session (no session ⇒ ErrNoActiveSession), marshals the storage-free
// [tool.ProposedWrite] to jsonb HERE, and INSERTs the pending proposal. The
// insert runs under context.WithoutCancel(ctx) with a bounded timeout so a
// barge-in (turn ctx cancel) does not roll back a proposal the NPC already made
// (ADR-0052), while a wedged DB still cannot leak the goroutine.
func (a *Adapter) CreateProposal(ctx context.Context, agentID string, w tool.ProposedWrite) error {
	campaignID, err := a.activeCampaign(ctx)
	if err != nil {
		return err
	}
	aid, err := uuid.Parse(agentID)
	if err != nil || aid == uuid.Nil {
		return fmt.Errorf("knowledge: create proposal: invalid authoring agent id %q", agentID)
	}
	payload, err := json.Marshal(w)
	if err != nil {
		return fmt.Errorf("knowledge: create proposal: marshal proposed write: %w", err)
	}
	surface, ok := callerSurfaceFromContext(ctx)
	if !ok {
		surface = storage.ProposalSurfaceChat // fail closed: never expose unknown-surface writes to voice surfaces
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), proposalWriteTimeout)
	defer cancel()
	if err := a.store.CreateKnowledgeProposal(writeCtx, campaignID, aid, payload, surface); err != nil {
		return fmt.Errorf("knowledge: create proposal: %w", err)
	}
	return nil
}

// ExistingKnowledge implements [tool.KGWriter] (#411, ADR-0052 mechanism a): it
// reports what the KG already holds for a proposal's target so the handler can
// suppress an exact/normalized re-proposal and echo the target's pending proposals
// back to the model. It gathers two candidate sets, both scoped to the target
// entity (never global): the target Node's established body facts (its body split
// into non-empty lines) and the salient text of every PENDING proposal addressing
// the same target. Every same-target pending row feeds the dedup check, but only
// the rows the calling Agent (agentID) authored are marked for the echo.
//
// The target key is UNIFIED across the two write paths: an own_node proposal keys
// on its anchor node id, and a campaign proposal keys on its subject NAME — but the
// same real entity would then carry two keys, so a Butler and its linked NPC would
// double-propose the same fact invisibly to each other. Here the subject name is
// resolved to the node id via the campaign's Node list, so both paths collapse onto
// "id:<node>" whenever the subject names a real Node; only an unresolvable name
// keeps a "subj:" key. Established body facts skip gm_private Nodes — a GM secret
// must never surface into a prompt via the echo (ADR-0008). No session ⇒
// ErrNoActiveSession; the comparison itself is the handler's.
func (a *Adapter) ExistingKnowledge(ctx context.Context, agentID string, w tool.ProposedWrite) (tool.KnownForTarget, error) {
	campaignID, err := a.activeCampaign(ctx)
	if err != nil {
		return tool.KnownForTarget{}, err
	}

	nodes, err := a.store.ListNodes(ctx, campaignID)
	if err != nil {
		return tool.KnownForTarget{}, fmt.Errorf("knowledge: existing knowledge: list nodes: %w", err)
	}
	nameToID := make(map[string]string, len(nodes))
	idToNode := make(map[string]storage.KGNode, len(nodes))
	for _, n := range nodes {
		idToNode[n.ID.String()] = n
		if k := textnorm.Normalize(n.Name); k != "" {
			nameToID[k] = n.ID.String()
		}
	}

	wantKey := canonicalTargetKey(w, nameToID)
	if wantKey == "" {
		return tool.KnownForTarget{}, nil // no identifiable target ⇒ nothing to compare
	}

	var known tool.KnownForTarget
	if id, ok := strings.CutPrefix(wantKey, "id:"); ok {
		if n, ok := idToNode[id]; ok && !n.GMPrivate {
			// A GM-approved fact now lands as an Aspect row (#542), so established facts
			// live in BOTH places: the Aspect values and the free-form body remainder.
			// publicOnly=true is mandatory here — a matched established fact is quoted
			// back to the model in the Tool result, so a private Aspect matched here would
			// leak a GM secret through the dedup echo.
			known.Established = n.AspectValues(true)
			// A Character Node's body is the Player Profile (ADR-0066): written by
			// the player, not canon, and never to be quoted to a model through this
			// echo. Only its Aspects are established facts.
			if !n.CharacterID.Valid {
				known.Established = append(known.Established, bodyLines(n.Body)...)
			}
		}
	}

	callerSurface, surfaceOK := callerSurfaceFromContext(ctx)

	pending, err := a.store.ListPendingKnowledgeProposals(ctx, campaignID)
	if err != nil {
		return tool.KnownForTarget{}, fmt.Errorf("knowledge: existing knowledge: %w", err)
	}
	for _, p := range pending {
		var pw tool.ProposedWrite
		if err := json.Unmarshal(p.ProposedWrite, &pw); err != nil {
			continue // a malformed legacy row is not a comparable duplicate
		}
		// A row stamped with an unrecognised write version is UNREADABLE, exactly as
		// the approve and review paths treat it (ADR-0052, #542). Comparing against it
		// would let a doomed proposal — one the GM can only reject — suppress a fresh,
		// approvable one.
		if pw.V != kgvocab.ProposalWriteVersion {
			continue
		}
		if canonicalTargetKey(pw, nameToID) == wantKey {
			if s := tool.ProposalSalient(pw); s != "" {
				known.Pending = append(known.Pending, s)
				// Only the caller's own rows from the SAME surface are echoed back
				// into its prompt (#646, ADR-0052/0062/0074): a pending proposal
				// another Agent filed — or the Butler itself filed from the GM-only
				// planning chat / GM-only Planning Call — is a secret until the GM
				// approves it and must never be echoed into a live Voice Session or
				// an Open Planning Call. A Session Journal proposal (ADR-0066) names
				// the Butler as its author only because the column needs one; the
				// Butler never said it, so it is not echoed to the Butler either.
				// An unrecognized caller or row surface fails closed (no echo).
				if surfaceOK && p.Surface.Valid() && p.Surface == callerSurface &&
					p.AuthoringAgentID.String() == agentID && !p.JournalCharacterID.Valid {
					known.OwnPending = append(known.OwnPending, s)
				}
			}
		}
	}
	return known, nil
}

// canonicalTargetKey identifies the entity a proposal is ABOUT (anchor node id,
// else normalized subject, else a new entry's name) with subject-name → node-id
// resolution layered on: a subject that names a real Node collapses onto the
// node-id key so own_node and campaign proposals about the same entity unify. An
// unresolvable name keeps the pure "subj:" key; an empty target yields "".
func canonicalTargetKey(w tool.ProposedWrite, nameToID map[string]string) string {
	if w.NodeID != "" {
		return "id:" + w.NodeID
	}
	name := w.Subject
	if name == "" && w.Kind == "node" {
		name = w.Name
	}
	n := textnorm.Normalize(name)
	if n == "" {
		return ""
	}
	if id, ok := nameToID[n]; ok {
		return "id:" + id
	}
	return "subj:" + n
}

// bodyLines splits a Node's body prose into its individual established facts —
// one per non-empty, trimmed line — the granularity the GM-approved writes append
// at, so a re-proposal of a single line is caught.
func bodyLines(body string) []string {
	var out []string
	for _, ln := range strings.Split(body, "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// Compile-time assertions that the adapter satisfies the tool seams.
var (
	_ tool.TranscriptSearcher = (*Adapter)(nil)
	_ tool.KGReader           = (*Adapter)(nil)
	_ tool.KGWriter           = (*Adapter)(nil)
)
