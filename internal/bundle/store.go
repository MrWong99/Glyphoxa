package bundle

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// This file is the bundle-owned store seam (#451): import and export depend on
// these consumer-defined slices of the persistence layer instead of the
// concrete *storage.Store, so the heart of ADR-0053 — fresh-ID minting,
// cross-reference remapping, duplicate detection, secrets exclusion — runs
// against an in-memory fake in unit tests, while the Postgres adapter keeps
// the genuinely SQL-shaped behavior (real rollback, constraints, the
// auto-Butler trigger) under the integration suite.

// ExportStore is the narrow read surface [Export] serializes a Campaign from;
// *storage.Store satisfies it structurally and tests fake it. It enumerates
// EXACTLY the allowlisted reads (ADR-0053 §2): campaign, agents, per-agent
// grants, KG nodes/edges, characters, and — only when history is requested —
// voice sessions, transcript lines, transcript chunks and Journal Entries. The
// secrets-exclusion property is visible ON this seam: there is no method that
// could read provider_config, deployment_config, users, or auth sessions, so
// no secret byte can reach a bundle through it. Never widen it with one.
//
// Read contracts Export relies on: bundle layout is list order, so a
// deterministic bundle needs every List method to return a stable order. The
// real store's orderings, which an adapter must reproduce, are: ListAgents
// (agent_role, name) — also the order the importer re-creates agents in,
// which assigns speaker-colour slots; ListToolGrants (tool_name); ListNodes
// (node_type, lower(name), id) — node_type is a Postgres ENUM ordered by
// declaration, npc before location; ListEdges and ListTranscriptChunks
// (created_at, id); ListCharacters (lower(name), id); ListVoiceSessions
// (started_at DESC, id DESC); ListTranscriptLines (seq — the ADR-0040 replay
// order). ListTranscriptChunks with includeVectors=false returns Embedding ""
// — Export always passes false (ADR-0053 §3, the destination re-embeds).
// ListCampaignJournal (session started_at, created_at, id), all-empty rows
// included. ListCharacters must project each Character's linked Node
// (Character.NodeID) — the entry reference a v4 bundle carries.
type ExportStore interface {
	GetCampaign(ctx context.Context, id uuid.UUID) (storage.Campaign, error)
	ListAgents(ctx context.Context, campaignID uuid.UUID) ([]storage.Agent, error)
	ListToolGrants(ctx context.Context, agentID uuid.UUID) ([]storage.ToolGrant, error)
	ListNodes(ctx context.Context, campaignID uuid.UUID) ([]storage.KGNode, error)
	ListEdges(ctx context.Context, campaignID uuid.UUID) ([]storage.KGEdge, error)
	ListCharacters(ctx context.Context, campaignID uuid.UUID) ([]storage.Character, error)
	ListVoiceSessions(ctx context.Context, campaignID uuid.UUID, limit int) ([]storage.VoiceSession, error)
	ListTranscriptLines(ctx context.Context, sessionID uuid.UUID) ([]storage.TranscriptLine, error)
	ListTranscriptChunks(ctx context.Context, campaignID uuid.UUID, includeVectors bool) ([]storage.ExportChunk, error)
	// The world this epic added (#547). Aspects need no method: ListNodes already
	// projects them GM-facing, private ones included, which is what a backup needs.
	ListMaps(ctx context.Context, campaignID uuid.UUID) ([]storage.CampaignMap, error)
	ListPins(ctx context.Context, campaignID, mapID uuid.UUID) ([]storage.MapPin, error)
	CampaignTags(ctx context.Context, campaignID uuid.UUID) ([]storage.TaggedNode, error)
	ListBoards(ctx context.Context, campaignID uuid.UUID) ([]storage.KGBoard, error)
	ListSessionAppearances(ctx context.Context, sessionID uuid.UUID) ([]storage.SessionAppearance, error)
	// The Butler planning chat (#592, ADR-0062). Stable orders an adapter must
	// reproduce: ListPlanningThreads (updated_at DESC, id); ListPlanningMessages
	// (seq — the append order the exchange loop wrote under). ListPlanningThreads
	// must project each thread's open-call mark (PlanningThread.OpenCallSpeech,
	// ADR-0074): the export gates on it.
	ListPlanningThreads(ctx context.Context, campaignID uuid.UUID) ([]storage.PlanningThread, error)
	ListPlanningMessages(ctx context.Context, campaignID, threadID uuid.UUID) ([]storage.PlanningMessage, error)
	// The Session Journal (ADR-0066), read only when history is requested.
	ListCampaignJournal(ctx context.Context, campaignID uuid.UUID) ([]storage.CharacterJournalEntry, error)
	// The Scenes (ADR-0072), in name order.
	ListScenes(ctx context.Context, campaignID uuid.UUID) ([]storage.Scene, error)
	// The Campaign's bound Theme (ADR-0076 §7, v8), scoped to the Campaign's Tenant.
	GetTheme(ctx context.Context, tenantID, themeID uuid.UUID) (storage.Theme, error)
	// ReadMapImage fetches a Map's image or Theme wallpaper asset bytes THROUGH
	// THE BLOB SEAM (ADR-0048) — the one read on this interface that is not SQL.
	// It is here rather than on a separate seam so the secrets-exclusion property
	// stays visible in one place: this interface is still the complete list of
	// what an export can reach.
	ReadMapImage(ctx context.Context, blobKey string) (data []byte, contentType string, err error)
}

// ImportStore is the tx-bound write surface one import runs against —
// the campaign-aggregate methods [Import]'s transaction body actually uses;
// *storage.Store satisfies it structurally and tests fake it. Callers only
// ever receive one through [TxRunner.InTx], so every write lands inside the
// single import transaction.
//
// Adapter contracts the importer leans on (an adapter that breaks one breaks
// the import, so the fake emulates them all):
//
//   - CreateCampaign creates the campaign's Butler as a side effect — the
//     ADR-0009 auto-Butler (name 'Glyphoxa', address_only true) with its
//     default grant set — so GetButler right after CreateCampaign returns a
//     row and a second Butler insert is impossible.
//   - CreateAgent refuses a second Butler in a Campaign (the partial unique
//     index behind ADR-0009).
//   - UpdateAgent force-keeps a Butler's address_only true (ADR-0024), never
//     changes agent_role, and yields storage.ErrNotFound for an (id,
//     campaign) miss.
//   - CreateToolGrant refuses a duplicate (agent, tool) — an Agent grants a
//     Tool at most once (ADR-0029); DeleteToolGrant yields storage.ErrNotFound
//     for a grant that was never there.
//   - ImportVoiceSession writes the given timestamps/status/line_count
//     VERBATIM (unlike the live CreateVoiceSession) and returns a minted id.
//   - UpsertTranscriptLine upserts on the (voice_session_id, line_id) replay
//     key (ADR-0040); on conflict seq is NOT updated — it is the replay
//     ordering key, fixed at first insert.
//   - InsertTranscriptChunk never writes an embedding or embedding_model
//     (ADR-0011): imported chunks are always the destination embedworker's
//     backlog.
//   - CreateCharacter settles the Character's wiki entry in the same call
//     (ADR-0066): with NewCharacter.NodeID set it links EXACTLY that Node or
//     fails with storage.ErrCharacterNodeUnlinkable; without one it creates a
//     fresh entry, adopts the one empty same-named 'character' entry, or
//     leaves the Character unlinked. It never writes Stand-in Consent.
//     GetCharacter reports the resulting link in Character.NodeID.
//   - RecordCharacterJournal stores CreatedAt verbatim when set and writes
//     nothing (inserted=false) for a (Character, Voice Session) that already
//     has an entry.
type ImportStore interface {
	CreateCampaign(ctx context.Context, c storage.NewCampaign) (uuid.UUID, error)
	GetButler(ctx context.Context, campaignID uuid.UUID) (storage.Agent, error)
	CreateAgent(ctx context.Context, a storage.NewAgent) (uuid.UUID, error)
	UpdateAgent(ctx context.Context, a storage.AgentUpdate) (storage.Agent, error)
	ListToolGrants(ctx context.Context, agentID uuid.UUID) ([]storage.ToolGrant, error)
	CreateToolGrant(ctx context.Context, g storage.NewToolGrant) (uuid.UUID, error)
	DeleteToolGrant(ctx context.Context, agentID uuid.UUID, toolName string) error
	CreateNode(ctx context.Context, n storage.NewKGNode) (storage.KGNode, error)
	SetNodeAgent(ctx context.Context, campaignID, nodeID uuid.UUID, agentID uuid.NullUUID) (storage.KGNode, error)
	CreateEdge(ctx context.Context, e storage.NewKGEdge) (storage.KGEdge, error)
	CreateCharacter(ctx context.Context, c storage.NewCharacter) (uuid.UUID, error)
	GetCharacter(ctx context.Context, campaignID, id uuid.UUID) (storage.Character, error)
	RecordCharacterJournal(ctx context.Context, n storage.NewCharacterJournal, proposals []storage.JournalProposal) (inserted bool, err error)
	ImportVoiceSession(ctx context.Context, v storage.VoiceSession) (uuid.UUID, error)
	UpsertTranscriptLine(ctx context.Context, l storage.TranscriptLine) error
	InsertTranscriptChunk(ctx context.Context, c storage.TranscriptChunk) (uuid.UUID, error)
	// The world this epic added (#547). Every one of these already flattens into
	// the ambient import transaction (the TxRunner contract above), so a failure
	// anywhere still rolls the whole bundle back.
	ReplaceNodeAspects(ctx context.Context, campaignID, nodeID uuid.UUID, w storage.KGNodeAspectWrite) error
	SetNodeTags(ctx context.Context, campaignID, nodeID uuid.UUID, tags []string) error
	UpdateEdgeDetails(ctx context.Context, campaignID, id uuid.UUID, note string, disposition int) (storage.KGEdge, error)
	CreateMap(ctx context.Context, m storage.NewCampaignMap) (storage.CampaignMap, error)
	UpdateMap(ctx context.Context, u storage.CampaignMapUpdate) (storage.CampaignMap, error)
	CreatePin(ctx context.Context, n storage.NewMapPin) (storage.MapPin, error)
	CreateBoard(ctx context.Context, campaignID uuid.UUID, name string) (storage.KGBoard, error)
	UpdateBoard(ctx context.Context, campaignID, id uuid.UUID, name string, nodeIDs []uuid.UUID) error
	RecordNodeAppearances(ctx context.Context, rows []storage.NodeAppearance) error
	// The Butler planning chat (#592, ADR-0062). AppendPlanningMessage derives
	// seq itself (max+1 under the thread's UNIQUE key), so the importer replays
	// messages IN ORDER and never carries a seq of its own; both calls flatten
	// into the ambient import transaction like every neighbor (AppendPlanningMessage
	// opens a nested InTx in storage — the flatten contract on [TxRunner] covers it).
	CreatePlanningThread(ctx context.Context, campaignID uuid.UUID, title string) (storage.PlanningThread, error)
	AppendPlanningMessage(ctx context.Context, campaignID, threadID uuid.UUID, role, content string) (storage.PlanningMessage, error)
	// MarkPlanningThreadOpenCall restores a thread's open-call mark (ADR-0074).
	MarkPlanningThreadOpenCall(ctx context.Context, campaignID, id uuid.UUID) error
	// The Scenes (ADR-0072). CreateScene refuses a member that is not a
	// Character NPC of the Campaign (storage.ErrSceneAgentInvalid) and flattens
	// into the ambient import transaction.
	CreateScene(ctx context.Context, campaignID uuid.UUID, in storage.SceneInput) (storage.Scene, error)
	// The Campaign Theme (ADR-0076 §7, v8). ListThemes reads the destination
	// Tenant's existing Theme names for collision disambiguation; CreateTheme and
	// SetCampaignTheme flatten into the ambient import transaction.
	ListThemes(ctx context.Context, tenantID uuid.UUID) ([]storage.Theme, error)
	CreateTheme(ctx context.Context, in storage.NewTheme) (storage.Theme, error)
	SetCampaignTheme(ctx context.Context, tenantID, campaignID uuid.UUID, themeID *uuid.UUID) (storage.Campaign, error)
}

// MapImageWriter is the OPTIONAL blob half of an import (#547, #875, ADR-0048):
// a [TxRunner] that also implements it can restore Map images and Theme
// wallpaper assets, while one that does not imports Campaigns without binary
// media.
//
// It is deliberately not folded into [ImportStore]. ImportStore is the tx-bound
// SQL seam and every method on it rolls back together; these two do NOT — the
// blob store runs on its own pool — and hiding that difference behind one
// interface is how orphaned bytes happen. [Import] tracks what it writes here and
// drops it by hand when the transaction fails.
type MapImageWriter interface {
	WriteMapImage(ctx context.Context, key, contentType string, data []byte) error
	DeleteMapImage(ctx context.Context, key string) error
}

// TxRunner is [Import]'s transaction entry point: InTx runs fn against a
// tx-bound [ImportStore], committing when fn returns nil and rolling back when
// it doesn't. The bundle atomicity requirement (#291/#292 — one transaction
// for the whole ingest, domain grains and history alike; import stays a
// synchronous RPC per ADR-0049) lives HERE: fn runs as ONE unit, so every row
// an import writes lands together or not at all — a mid-bundle failure leaves
// no partial Campaign.
//
// The flatten expectation — previously an implicit property of
// *storage.Store.InTx this package silently relied on — is part of the seam
// contract: an ImportStore method that internally opens its own transaction
// (storage's CreateEdge does, via a nested InTx) must FLATTEN into the ambient
// import transaction. It joins the outer transaction and gains NO independent
// rollback boundary (#291): a later error still rolls back the whole import,
// including such an inner "committed" call. An adapter giving nested calls
// real savepoint semantics would not break the importer, but one giving them
// independent COMMITs would — that is the contract violation this note
// exists to forbid.
type TxRunner interface {
	InTx(ctx context.Context, fn func(tx ImportStore) error) error
}

// PGStore adapts *storage.Store to the bundle seam — the Postgres adapter the
// production handler and the seed path pass to [Import]. The read/write
// slices need no adapting (the embedded Store satisfies [ExportStore] and
// [ImportStore] structurally, per the assertions below); this wrapper exists
// only because the concrete InTx types its closure over *storage.Store, so
// [TxRunner] needs the tx-bound store re-typed as the [ImportStore] slice.
// Behavior is the embedded Store's exactly: one BEGIN/COMMIT with rollback on
// error, and nested InTx calls flattening into the ambient transaction (#291).
type PGStore struct {
	*storage.Store
	// Blobs is the ADR-0048 seam a Map's image bytes ride (#547). Nil is
	// legitimate — a composition with no blob backend — and makes ReadMapImage
	// report "not found", which the exporter treats as "this map has no picture"
	// rather than failing the whole backup.
	Blobs blob.Store
}

// ReadMapImage implements the export seam's one non-SQL read: a Map's bytes,
// through the blob seam. It lives on the ADAPTER rather than on *storage.Store
// because storage deliberately knows nothing about blobs — the row carries a key,
// and resolving that key is the seam's job (ADR-0048).
func (p PGStore) ReadMapImage(ctx context.Context, key string) ([]byte, string, error) {
	if p.Blobs == nil || key == "" {
		return nil, "", storage.ErrNotFound
	}
	rc, meta, err := p.Blobs.Get(ctx, key)
	if errors.Is(err, blob.ErrNotFound) {
		// The seam's contract is storage.ErrNotFound (the keyless branch above):
		// a row whose bytes are gone exports as a Map without a picture, exactly
		// like a keyless row, instead of failing the whole backup for one image.
		return nil, "", storage.ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, "", err
	}
	return data, meta.ContentType, nil
}

// InTx implements [TxRunner] over the embedded Store's single-transaction
// runner.
func (p PGStore) InTx(ctx context.Context, fn func(tx ImportStore) error) error {
	return p.Store.InTx(ctx, func(tx *storage.Store) error { return fn(tx) })
}

// hasBlobStore tells [Import] whether this adapter can write image bytes at
// all: a PGStore implements [MapImageWriter] either way, and one with a nil
// Blobs must take the importer's no-writer path, not fail inside WriteMapImage.
func (p PGStore) hasBlobStore() bool { return p.Blobs != nil }

// WriteMapImage implements [MapImageWriter].
func (p PGStore) WriteMapImage(ctx context.Context, key, contentType string, data []byte) error {
	if p.Blobs == nil {
		return fmt.Errorf("bundle: no blob store configured")
	}
	return p.Blobs.Put(ctx, key, contentType, bytes.NewReader(data), int64(len(data)))
}

// DeleteMapImage implements [MapImageWriter].
func (p PGStore) DeleteMapImage(ctx context.Context, key string) error {
	if p.Blobs == nil {
		return nil
	}
	return p.Blobs.Delete(ctx, key)
}

// Compile-time proofs the Postgres adapter satisfies the whole seam: the
// concrete store IS the read and write slices, and PGStore adds the
// transaction entry point on top.
var (
	_ ImportStore = (*storage.Store)(nil)
	_ TxRunner    = PGStore{}
	// ExportStore is satisfied by the ADAPTER, not the bare store: one of its reads
	// crosses the blob seam, which storage deliberately knows nothing about.
	_ ExportStore    = PGStore{}
	_ MapImageWriter = PGStore{}
)
