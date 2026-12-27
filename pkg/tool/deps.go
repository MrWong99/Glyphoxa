package tool

import (
	"context"
	"encoding/json"
	"time"
)

// Deps carries the injected read sources the built-in knowledge Tools need
// (S1, #296). It exists so pkg/tool stays free of an internal/storage import:
// storage already imports pkg/tool (the grant editor lists the Registry), so a
// reverse edge would be an import cycle. Instead the retrieval paths are handed
// in through these narrow, storage-free interfaces, satisfied by the adapter in
// internal/knowledge.
//
// Every field is optional. A nil source means the Tool is still REGISTERED (so
// the grant editor's catalog is identical in every mode; what it LISTS for one
// Agent is then filtered by role, see [IsButlerOnly]) but its Execute returns
// an "unavailable in this mode" error result rather than a nil-pointer panic —
// the standalone voice bench and the grant-editor RPC build a zero Deps and
// still surface the full Tool list. The live web boot fills the fields.
type Deps struct {
	// Transcripts backs transcript_search. nil ⇒ the Tool is registered but its
	// Execute reports it is unavailable.
	Transcripts TranscriptSearcher
	// KG backs kg_query. nil ⇒ the Tool is registered but its Execute reports it
	// is unavailable.
	KG KGReader
	// KGW backs remember_knowledge (#300, ADR-0052). nil ⇒ the Tool is registered
	// but its Execute reports it is unavailable in this mode (the grant-editor RPC
	// and voice bench build a zero Deps).
	KGW KGWriter
	// Recap backs the recap Tool (#372). nil ⇒ the Tool is registered but its
	// Execute reports it is unavailable in this mode (the grant-editor RPC and
	// voice bench build a zero Deps).
	Recap Recapper
	// Spatial backs locate_entity / whats_nearby (#539, ADR-0060). nil ⇒ the Tools
	// are registered but report unavailable.
	Spatial SpatialReader
	// WebSearch backs the web_search Tool (ADR-0071). nil ⇒ registered but
	// unavailable. Assign it only from a non-nil concrete value: a typed-nil
	// interface is not nil, and the Tool's "no source" check would miss it.
	WebSearch WebSearcher
	// GlyphoxaTools backs the 23 non-destructive Glyphoxa self-knowledge, read,
	// management, and live-session Tools (ADR-0028 amendment 2026-12-27). nil ⇒
	// all 23 remain registered (so the grant editor catalog is mode-independent)
	// but their Execute reports unavailable. Assign only from a non-nil concrete
	// value.
	GlyphoxaTools GlyphoxaToolRunner
}

// GlyphoxaSurface identifies the runtime invoking a [GlyphoxaToolRunner] tool.
type GlyphoxaSurface string

const (
	// GlyphoxaSurfaceVoice marks live Voice Session callers (Butler or opted-in
	// Character NPC). Destructive delete_* tools are always excluded here.
	GlyphoxaSurfaceVoice GlyphoxaSurface = "voice"
	// GlyphoxaSurfaceChat marks GM planning chat and planning call callers.
	GlyphoxaSurfaceChat GlyphoxaSurface = "chat"
	// GlyphoxaSurfaceMCP marks Streamable HTTP MCP server callers.
	GlyphoxaSurfaceMCP GlyphoxaSurface = "mcp"
)

// GlyphoxaCaller binds a [GlyphoxaToolRunner] call to its authenticated
// tenant, campaign, optional agent, authorization tier, and surface.
type GlyphoxaCaller struct {
	TenantID   string
	CampaignID string
	AgentID    string
	IsGM       bool
	Surface    GlyphoxaSurface
}

// GlyphoxaToolRunner is the narrow seam between pkg/tool's built-in Glyphoxa
// tool wrappers and internal/glyphoxatools.Service (avoiding a pkg→internal
// import cycle).
type GlyphoxaToolRunner interface {
	Execute(ctx context.Context, caller GlyphoxaCaller, name string, args json.RawMessage) (string, error)
}

// WebSearcher is the narrow seam the web_search Tool needs (ADR-0071): run one
// web search for a short query and hand back a digest. The implementation owns
// everything this package must not know about: which Search Backend runs, whose
// key pays, the session's spend gate and search budget, and the metering.
// *websearch.Service satisfies it; a nil WebSearch on [Deps] reports
// unavailable at Execute.
//
// A failure the table should hear about (a timeout, the session's spend cap,
// a backend that is not set up) comes back as a [WebSearchResult.Notice], not
// an error: the Butler then has a sentence to say and the loop's no-progress
// counter does not tick. An error is reserved for the caller's own cancelled
// ctx.
type WebSearcher interface {
	SearchWeb(ctx context.Context, query string) (WebSearchResult, error)
}

// WebSearchResult is one search's outcome, already reduced to what the Butler
// may relay. Every field except Notice is UNTRUSTED text that came off the
// public web; the Tool sanitises and frames it before the model sees it.
type WebSearchResult struct {
	// Answer is a short plain-prose digest. "" for a backend that returns
	// snippets only; the Tool then renders each source's Snippet instead.
	Answer string
	// Sources are the pages behind the answer. At most [MaxWebSearchSources]
	// are rendered, by title and host only.
	Sources []WebSearchSource
	// Unverified reports that no web search actually ran: Answer is the search
	// model's own recollection. The Tool says so instead of naming a source.
	Unverified bool
	// Notice, when non-empty, is relayed alone in place of a result. It is
	// platform-written text, not web content.
	Notice string
}

// WebSearchSource is one page a search returned.
type WebSearchSource struct {
	Title string
	// URL is used for its host only; it is never rendered in full.
	URL string
	// Snippet is a short excerpt. "" on Anthropic, whose page content comes
	// back encrypted.
	Snippet string
}

// Recapper is the narrow read seam the recap Tool needs (#372, #297 decision 5):
// it summarizes the active Campaign's `sessions` most recent ended, non-empty Voice
// Sessions and returns the recap prose. Session selection lives ENTIRELY in the
// adapter — the active Campaign comes from the live session and the rows are the
// newest ENDED non-empty ones — so the LLM never names a session id (ADR-0029) and
// can never recap another Campaign. *knowledge.RecapAdapter satisfies it; a nil
// Recapper on [Deps] reports unavailable at Execute.
type Recapper interface {
	RecapLastSessions(ctx context.Context, sessions int) (string, error)
}

// ProposedWrite is the versioned, storage-free payload one remember_knowledge
// call proposes to the Knowledge Graph (#300, ADR-0052). It is a tagged union
// over Kind ("fact", "edge", "node"); the adapter marshals it to the
// knowledge_proposal.proposed_write jsonb verbatim, so the field set and json
// tags ARE the on-disk contract. V is the schema version — always
// [kgvocab.ProposalWriteVersion], currently 2 (#542) — so a shape change is
// detectable and an older stored row is refused rather than misread. Fields not
// part of a Kind stay zero and omitempty keeps them out of the jsonb.
//
// Per ADR-0052 a proposal is the ONLY effect of the Tool — nothing touches
// kg_node/kg_edge until the GM approves in PR-b's review surface. A reply that
// is later cut (a barge, ADR-0027) may still leave a proposal row; that is
// ADR-0052-consistent (the NPC heard the fact) and the GM review is the safety
// net.
type ProposedWrite struct {
	V       int    `json:"v"`
	Kind    string `json:"kind"`
	NodeID  string `json:"node_id,omitempty"`
	Subject string `json:"subject,omitempty"`
	// AspectKey is the LABEL a kind=fact proposal lands under (#542): approving
	// appends the Aspect row (AspectKey, Fact) to the target Node rather than
	// rewriting its prose. Always non-empty on a v2 fact — the handler substitutes
	// [kgvocab.DefaultAspectKey] when the model names none.
	AspectKey string `json:"aspect_key,omitempty"`
	Fact      string `json:"fact,omitempty"`
	Relation  string `json:"relation,omitempty"`
	Target    string `json:"target,omitempty"`
	// Note and Disposition are an edge proposal's texture (#546): "I now distrust
	// her" after a scene. Optional — an edge with neither is exactly what it was
	// before, so no stored payload changes meaning.
	Note        string `json:"note,omitempty"`
	Disposition int    `json:"disposition,omitempty"`
	NodeType    string `json:"node_type,omitempty"`
	Name        string `json:"name,omitempty"`
	Body        string `json:"body,omitempty"`
}

// Spatial is the read seam the locate_entity / whats_nearby Tools consult
// (#539, ADR-0060). *worldmap.SpatialAdapter satisfies it; a nil Spatial on
// [Deps] registers the Tools (the grant editor's catalog is mode-independent) but
// reports them unavailable at Execute.
//
// It is deliberately a READ-ONLY seam with no write method anywhere on it: these
// Tools are structurally incapable of changing the world, which is why they run
// inline rather than deferring to turn commit (ADR-0030).

// KGNodeRef is a storage-free handle to an Agent's own linked Node (ADR-0008
// NPC-Node↔Agent link): its id (the anchor a Character NPC's own_node proposals
// attach to) and its display Name (the subject the handler stamps over whatever
// the LLM supplied). Kept storage-free so pkg/tool never sees a storage type.
type KGNodeRef struct {
	ID   string
	Name string
}

// KGWriter is the narrow write seam remember_knowledge needs (#300, ADR-0052).
// It is deliberately not part of [KGReader]: writing is a distinct authority.
// *knowledge.Adapter satisfies it; a nil KGW on [Deps] reports unavailable at
// Execute.
//
//   - OwnNode resolves the caller's own linked Node for own_node-scoped
//     proposals. The agentID is the turn ctx caller ([CallerID]), never the LLM
//     args. ok=false means the Agent has no linked wiki entry — the handler
//     refuses rather than proposing against a wrong or absent Node.
//   - CreateProposal records the proposal row (status pending). It is the ONLY
//     side effect; per ADR-0052 barge semantics the adapter writes it under a
//     cancel-immune context so a barged turn's proposal is never rolled back.
//   - ExistingKnowledge reports what the KG already holds for a proposal's target
//     (#411): the salient text of the target's pending proposals plus its
//     established facts, so the handler can suppress an exact/normalized
//     re-proposal and echo the target's pending proposals back to the model. It is
//     a READ; a nil/empty result simply means nothing is known yet.
type KGWriter interface {
	OwnNode(ctx context.Context, agentID string) (KGNodeRef, bool, error)
	CreateProposal(ctx context.Context, agentID string, w ProposedWrite) error
	ExistingKnowledge(ctx context.Context, agentID string, w ProposedWrite) (KnownForTarget, error)
}

// KnownForTarget is what the Knowledge Graph already holds for one proposal's
// target (#411), gathered by the [KGWriter] adapter and judged by the handler:
//
//   - Pending is the salient text of every pending Knowledge Proposal addressing
//     the SAME target (as the adapter resolves it: anchor node id, else the
//     subject, resolved onto a Node where one is named). It is both a dedup
//     candidate set and the echo list fed back to the model so it can see what
//     it has already proposed this session and stop repeating itself (ADR-0052
//     mechanism c).
//   - Established is the target Node's already-canon facts (its body, split into
//     lines). A re-proposal that matches one creates no row.
//
// Both are RAW text (unnormalized): the handler normalizes at compare time via the
// shared [textnorm.Normalize], and echoes the raw pending wording verbatim.
type KnownForTarget struct {
	// Pending is the salient text of EVERY pending proposal addressing the
	// target, whoever authored it. It feeds the silent duplicate check only and
	// is never echoed: another Agent's pending proposal — a GM secret the Butler
	// filed from the planning chat, say — must not reach a player-facing prompt
	// through the echo (ADR-0062).
	Pending []string
	// OwnPending is the subset of Pending the calling Agent authored itself; it
	// is what the tool result echoes so the model stops repeating itself.
	OwnPending  []string
	Established []string
}

// TranscriptHit is one persisted transcript Line the knowledge adapter surfaces
// to transcript_search — a storage-free projection so pkg/tool never sees a
// storage type. Who is the speaker's display name, Kind the line kind (human
// utterance vs Agent reply), Text the spoken words, At the wall-clock time.
type TranscriptHit struct {
	Who  string
	Kind string
	Text string
	At   time.Time
}

// TranscriptSearcher is the narrow read transcript_search needs: a relevance
// search over the active Campaign's persisted transcript. The Campaign is
// resolved INSIDE the adapter from the active Voice Session (never passed by the
// LLM), so the model cannot search another Campaign's transcript. A limit ≤ 0 is
// the adapter's default. *knowledge.Store satisfies it.
type TranscriptSearcher interface {
	SearchTranscript(ctx context.Context, query string, limit int) ([]TranscriptHit, error)
}

// KGFact is one Knowledge Graph fact the adapter surfaces to kg_query — a
// storage-free projection. Type is the GM-facing label ("Character", "Location",
// …), already mapped by the adapter so pkg/tool needs no storage enum. Body is
// the Node's prose.
type KGFact struct {
	Name string
	Type string
	Body string
}

// KGReader is the narrow read kg_query needs, in two scopes (S1/S3, ADR-0029):
//
//   - OwnNodeFacts returns one Agent's own linked Node plus its single-hop
//     neighbourhood, already gm_private-filtered and edge-aware (it wraps
//     storage.AgentNodeFacts). It is the least-privilege scope an NPC's grant
//     narrows to — the handler resolves the agentID from the caller identity, not
//     the LLM's args.
//   - SearchFacts is the campaign-wide relevance search the Butler's grant uses.
//     The adapter MUST drop gm_private rows: storage.SearchNodes is GM-facing and
//     does NOT filter them, so an unfiltered pass would leak GM secrets into an
//     NPC prompt (ADR-0008, the load-bearing filter).
//
// *knowledge.Store satisfies it.
type KGReader interface {
	OwnNodeFacts(ctx context.Context, agentID string) ([]KGFact, error)
	SearchFacts(ctx context.Context, query string, limit int) ([]KGFact, error)
}
