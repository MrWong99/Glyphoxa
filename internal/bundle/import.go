package bundle

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/MrWong99/Glyphoxa/internal/blob"
	"github.com/MrWong99/Glyphoxa/internal/observe"
	"github.com/MrWong99/Glyphoxa/internal/storage"
	"github.com/MrWong99/Glyphoxa/pkg/tool"
	ttseleven "github.com/MrWong99/Glyphoxa/pkg/voice/tts/elevenlabs"
)

// ImportResult reports what an [Import] persisted. AgentIDs maps each bundle
// agent ref key to the minted (or, for the Butler, the trigger-created) Agent id;
// part 1 fills it and part 2 (#292) consumes it IN-FUNCTION to remap a Chunk's
// participated_agent_ids. Every int count — including DroppedParticipantRefs —
// feeds the ServeImport JSON response, always present so the response shape is
// stable for clients.
// DroppedParticipantRefs counts chunk participant refs that mapped to no imported
// Agent and were dropped (not fatal); a nonzero value also makes [Import] emit a
// single slog.Warn after the commit succeeds (#381), so a lossy import is never
// silent.
type ImportResult struct {
	CampaignID uuid.UUID
	Name       string
	// AgentIDs remaps bundle agent ref -> minted id (Butler ref -> the merged row).
	AgentIDs   map[string]uuid.UUID
	Agents     int
	Nodes      int
	Edges      int
	Characters int
	Aspects    int
	Tags       int
	Maps       int
	Pins       int
	Boards     int
	// Scenes counts the imported Scenes (ADR-0072, v5).
	Scenes int
	// PlanningThreads and PlanningMessages count the Butler planning chat's
	// imported conversations and their prose turns (#592, ADR-0062).
	PlanningThreads        int
	PlanningMessages       int
	Sessions               int
	Lines                  int
	Chunks                 int
	Appearances            int
	DroppedParticipantRefs int
	// The v4 additions (ADR-0066). CharacterNodes counts the wiki entries the
	// import CREATED for Characters that named none — kept out of Nodes so Nodes
	// still equals the bundle's own node count. StandInConsentsReset counts the
	// Characters whose bundled Stand-in Consent was on and was NOT applied.
	// DroppedJournalEntries counts Journal Entries that found no imported
	// Character to belong to (or a second one for the same Character and session).
	CharacterNodes        int
	StandInConsentsReset  int
	JournalEntries        int
	DroppedJournalEntries int
	// The v8 Theme section (ADR-0076 §7, #875). ThemeID is the freshly minted
	// Tenant Theme UUID (uuid.Nil when no custom Theme was imported).
	// ThemeBuiltinID is set when the bundle carried a built-in Theme reference
	// ("arcane-dark" / "arcane-light"). ThemeName is the resolved (possibly
	// collision-disambiguated) Theme name. ThemeAssets counts imported
	// wallpaper assets; ThemeWallpapersOmitted counts wallpaper surfaces whose
	// bytes were omitted from the export and stripped cleanly on import.
	ThemeID                uuid.UUID
	ThemeBuiltinID         string
	ThemeName              string
	ThemeAssets            int
	ThemeWallpapersOmitted int
}

// Import ingests a [Bundle] into a fresh Campaign under tenantID, in ONE
// transaction (ADR-0049 synchronous; ADR-0053 §4/§5/§7): st is the seam whose
// [TxRunner.InTx] carries the all-or-nothing contract — production passes
// [PGStore], unit tests an in-memory fake (#451). It mints fresh UUIDs for
// every entity and remaps intra-bundle references, so the same bundle imported
// twice yields two independent Campaigns (ADR-0053 §4: idempotent re-import is a
// non-goal). Any unknown cross-reference (a node's agent link, an edge endpoint)
// is a hard error that rolls the whole import back — a bundle is all-or-nothing.
//
// The compatibility gate runs FIRST (ADR-0053 §7): a newer or unsupported
// format_version is refused with a message naming both versions, before any DB
// work. Provider bindings are never imported — the exporter stripped them
// (ADR-0053 §2), and every Agent lands with NULL provider FKs (the tenant-level
// fallback in wirenpc tolerates that, resolving providers per tenant). Voice is
// validated through the canonical [storage.VoiceFromJSON] before insert so a
// malformed voice fails loudly, never becomes a silent NPC (#224).
//
// Butler merge (ADR-0009): CreateCampaign fires the auto-Butler trigger, which
// inserts the campaign's Butler plus its default dice grant; a partial unique
// index forbids a second Butler. So when the bundle carries a Butler this UPDATEs
// the trigger-created row (name/title/persona/voice/aliases) and REPLACES its
// grants exactly — deleting every trigger grant (including dice) then creating one
// per bundle grant. With no Butler in the bundle the trigger defaults stand. The
// Butler's address_only stays pinned true by the storage layer (ADR-0024).
//
// History (Voice Sessions + Transcript Lines/Chunks) is imported in the SAME
// Characters (ADR-0066) are created AFTER the Nodes, because a v4 Character
// names its wiki entry by Node ref: that entry is linked, and a ref that is
// unknown or cannot be linked (not a 'character' entry, or already another
// Character's) is ErrInvalidBundle — never a fall-through to a fresh entry. A
// Character naming no entry (every pre-v4 bundle) gets one by the create rule:
// a fresh entry when its name is free, the one empty same-named 'character'
// entry adopted, otherwise left unlinked for the GM. Stand-in Consent is NEVER
// applied — every Character lands with consent off and the bundled "on"s are
// counted in StandInConsentsReset. A Journal Entry is attached to the imported
// Character played by its discord_user_id; one with no such Character is
// dropped and counted.
//
// transaction (#292): each Voice Session's status is coerced terminal, its Lines
// keep their line_id/seq replay keys verbatim (ADR-0040), and its Chunks land
// with embedding NULL so the destination's embedworker regenerates them
// (ADR-0011) — a chunk's participated refs are remapped through AgentIDs and an
// unmappable one is dropped and counted. A bundle with no History section imports
// exactly as part 1 did (zero history counts).
func Import(ctx context.Context, st TxRunner, tenantID uuid.UUID, b *Bundle) (ImportResult, error) {
	if err := CheckVersion(b.FormatVersion); err != nil {
		return ImportResult{}, fmt.Errorf("bundle has format_version %d; this build supports %d: %w",
			b.FormatVersion, FormatVersion, err)
	}

	res := ImportResult{
		Name:     b.Campaign.Name,
		AgentIDs: make(map[string]uuid.UUID),
	}

	// Map image and Theme wallpaper bytes ride the blob seam, which is OUTSIDE
	// the import transaction — blob.NewPostgres runs on its own pool, so a Put
	// is not rolled back when the transaction is. Every key this import writes
	// is tracked, and a failure drops them by hand. Without this a failed import
	// would leave orphaned bytes with no row that names them and no sweep that
	// would ever find them.
	var written []string
	imgs, _ := st.(MapImageWriter)
	if bs, ok := imgs.(interface{ hasBlobStore() bool }); ok && !bs.hasBlobStore() {
		// A PGStore always implements MapImageWriter, blob backend or not; one
		// without a backend can write no bytes, so it gets the no-writer path — an
		// image-carrying bundle is a 400 naming why, not a 500 from WriteMapImage.
		imgs = nil
	}

	// Validate any bundled Theme (manifest, WCAG contrast, SVG sanitizer,
	// raster MIME sniffing) BEFORE opening the transaction or writing any blobs.
	preparedTheme, err := prepareTheme(b.Campaign.Theme, imgs != nil)
	if err != nil {
		return ImportResult{}, err
	}

	err = st.InTx(ctx, func(tx ImportStore) error {
		return importInTx(ctx, tx, tenantID, b, preparedTheme, imgs, &written, &res)
	})
	if err != nil {
		err = classifyContentError(err)
		// The sweep runs on a DETACHED context. The most likely way an
		// images-included import fails is the client disconnecting or timing out
		// mid-transaction — which cancels this very ctx, so a sweep that inherited
		// it would refuse every Delete and strand exactly the bytes it exists to
		// clean up. That is the failure this code claims to prevent, arriving
		// through the door it left open.
		sweepCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), blobSweepTimeout)
		for _, key := range written {
			if derr := imgs.DeleteMapImage(sweepCtx, key); derr != nil {
				observe.CtxLogger(ctx).Warn("bundle: could not drop an orphaned blob after a failed import",
					"key", key, "err", derr)
			}
		}
		cancel()
		return ImportResult{}, err
	}
	// Surface a lossy import (a foreign/deleted participant carried no local NPC):
	// gated on count>0, one WARN on the request-scoped logger with campaign_id +
	// count (ADR-0032), so the count is visible in logs, not just the response JSON.
	// Emitted AFTER commit succeeds, so a rolled-back import never logs a
	// campaign_id that did not persist.
	if res.DroppedParticipantRefs > 0 {
		observe.CtxLogger(ctx).Warn("bundle: import dropped participant refs",
			"campaign_id", res.CampaignID, "count", res.DroppedParticipantRefs)
	}
	return res, nil
}

// blobSweepTimeout bounds the post-failure orphan sweep. Short: it is a handful
// of Deletes against a store that is either responding or is not, and the caller
// is already returning an error.
const blobSweepTimeout = 15 * time.Second

// contentSentinels are the storage validation errors a write can only hit
// because of a value the bundle carried: the import writes into a campaign it
// just minted, so there is no other row for a write to collide with.
var contentSentinels = []error{
	storage.ErrInvalidEdge,
	storage.ErrConflict,
	storage.ErrInvalidDisposition,
	storage.ErrNoteTooLong,
	storage.ErrInvalidPin,
	storage.ErrInvalidTag,
	storage.ErrAspectsFull,
	storage.ErrInvalidMapParent,
}

// classifyContentError marks a failed import's error as the bundle's fault
// (ErrInvalidBundle, a 400) when the bundle's own content caused it: a storage
// validation sentinel, or Postgres refusing a value — SQLSTATE class 22 (data
// exception: a bad enum value, an over-long string, a NUL byte) or 23
// (integrity constraint: a CHECK, a duplicate). Anything else — a lost
// connection, a cancelled context — stays the server's error.
func classifyContentError(err error) error {
	if errors.Is(err, ErrInvalidBundle) {
		return err
	}
	for _, s := range contentSentinels {
		if errors.Is(err, s) {
			return fmt.Errorf("%w: %w", ErrInvalidBundle, err)
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (strings.HasPrefix(pgErr.Code, "22") || strings.HasPrefix(pgErr.Code, "23")) {
		return &dbRefusedError{err: err, pgErr: pgErr}
	}
	return err
}

// dbRefusedError is a bundle value Postgres refused. Its message is surfaced to
// the client verbatim (importErrorMessage), so it keeps the importer's own
// context — which names the bundle entry — but drops the database's text, which
// names schema objects.
type dbRefusedError struct {
	err   error
	pgErr *pgconn.PgError
}

func (e *dbRefusedError) Error() string {
	ctx := strings.TrimSuffix(e.err.Error(), e.pgErr.Error())
	ctx = strings.TrimRight(ctx, ": ")
	if ctx == e.err.Error() || ctx == "" {
		// The pg text is not a clean suffix; say nothing rather than leak it.
		return fmt.Sprintf("%s: a value was refused by the database (SQLSTATE %s)", ErrInvalidBundle, e.pgErr.Code)
	}
	return fmt.Sprintf("%s: %s: a value was refused by the database (SQLSTATE %s)", ErrInvalidBundle, ctx, e.pgErr.Code)
}

func (e *dbRefusedError) Unwrap() []error { return []error{ErrInvalidBundle, e.err} }

// importInTx runs the whole ingest against the tx-bound seam (see [Import]). It is
// split out so the transaction body reads top-to-bottom: campaign → Butler merge
// → character Agents → Nodes → node↔Agent links → Edges → Characters → Maps →
// Boards → planning threads → history. Every step
// records or consumes the ref→id remaps in res.AgentIDs and a local node map.
func importInTx(
	ctx context.Context,
	tx ImportStore,
	tenantID uuid.UUID,
	b *Bundle,
	pt *preparedTheme,
	imgs MapImageWriter,
	written *[]string,
	res *ImportResult,
) error {
	campaignID, err := tx.CreateCampaign(ctx, storage.NewCampaign{
		TenantID:   tenantID,
		Name:       b.Campaign.Name,
		System:     b.Campaign.System,
		Language:   b.Campaign.Language,
		RecapStyle: strings.TrimSpace(b.Campaign.RecapStyle),
	})
	if err != nil {
		return fmt.Errorf("bundle: import: create campaign: %w", err)
	}
	res.CampaignID = campaignID

	if err := importTheme(ctx, tx, campaignID, tenantID, pt, imgs, written, res); err != nil {
		return err
	}

	butlerSeen := false
	for i := range b.Campaign.Agents {
		a := &b.Campaign.Agents[i]
		if _, dup := res.AgentIDs[a.ID]; dup {
			return fmt.Errorf("%w: duplicate agent ref %q", ErrInvalidBundle, a.ID)
		}
		if a.Role == string(storage.AgentRoleButler) {
			if butlerSeen {
				// A Campaign has exactly one Butler (ADR-0009, types.go): a second in
				// the bundle would last-wins-overwrite the first and lie in the counts,
				// so it is a hard error that rolls the import back.
				return fmt.Errorf("%w: more than one butler in bundle", ErrInvalidBundle)
			}
			butlerSeen = true
			if err := mergeButler(ctx, tx, campaignID, a, res); err != nil {
				return err
			}
			continue
		}
		if err := createCharacterAgent(ctx, tx, campaignID, a, res); err != nil {
			return err
		}
	}

	nodeIDs := make(map[string]uuid.UUID, len(b.Campaign.Nodes))
	for i := range b.Campaign.Nodes {
		n := &b.Campaign.Nodes[i]
		if _, dup := nodeIDs[n.ID]; dup {
			// Two nodes sharing a ref key would clobber the remap, binding edges/links
			// to the wrong node — same all-or-nothing discipline as an unknown ref.
			return fmt.Errorf("%w: duplicate node ref %q", ErrInvalidBundle, n.ID)
		}
		created, err := tx.CreateNode(ctx, storage.NewKGNode{
			CampaignID:     campaignID,
			Type:           storage.KGNodeType(n.Type),
			Name:           n.Name,
			Body:           n.Body,
			GMPrivate:      n.GMPrivate,
			ExternalSource: n.ExternalSource,
			ExternalID:     n.ExternalID,
		})
		if err != nil {
			return fmt.Errorf("bundle: import: create node %q: %w", n.Name, err)
		}
		nodeIDs[n.ID] = created.ID
		res.Nodes++

		// Aspects and tags belong to the entry, not to history: an import that
		// restored an NPC's prose without its facts would look like a successful
		// restore of a hollowed-out campaign.
		if len(n.Aspects) > 0 {
			rows := make([]storage.NewKGNodeAspect, 0, len(n.Aspects))
			for _, a := range n.Aspects {
				rows = append(rows, storage.NewKGNodeAspect{Key: a.Key, Value: a.Value, GMPrivate: a.GMPrivate})
			}
			if err := tx.ReplaceNodeAspects(ctx, campaignID, created.ID,
				storage.KGNodeAspectWrite{Rows: rows}); err != nil {
				return fmt.Errorf("bundle: import: aspects for node %q: %w", n.Name, err)
			}
			res.Aspects += len(rows)
		}
		if len(n.Tags) > 0 {
			if err := tx.SetNodeTags(ctx, campaignID, created.ID, n.Tags); err != nil {
				return fmt.Errorf("bundle: import: tags for node %q: %w", n.Name, err)
			}
			res.Tags += len(n.Tags)
		}

		if n.AgentID != "" {
			agentID, ok := res.AgentIDs[n.AgentID]
			if !ok {
				return fmt.Errorf("%w: node %q references unknown agent %q", ErrInvalidBundle, n.Name, n.AgentID)
			}
			if _, err := tx.SetNodeAgent(ctx, campaignID, created.ID,
				uuid.NullUUID{UUID: agentID, Valid: true}); err != nil {
				return fmt.Errorf("bundle: import: link node %q to agent: %w", n.Name, err)
			}
		}
	}

	for i := range b.Campaign.Edges {
		e := &b.Campaign.Edges[i]
		from, ok := nodeIDs[e.From]
		if !ok {
			return fmt.Errorf("%w: edge references unknown from-node %q", ErrInvalidBundle, e.From)
		}
		to, ok := nodeIDs[e.To]
		if !ok {
			return fmt.Errorf("%w: edge references unknown to-node %q", ErrInvalidBundle, e.To)
		}
		created, err := tx.CreateEdge(ctx, storage.NewKGEdge{
			CampaignID: campaignID,
			FromNodeID: from,
			ToNodeID:   to,
			Type:       storage.KGEdgeType(e.Type),
		})
		if err != nil {
			return fmt.Errorf("bundle: import: create edge %s->%s: %w", e.From, e.To, err)
		}
		// The relation's texture (#546). CreateEdge takes only the type, so the note
		// and disposition land in a second write — a relation restored as bare
		// "knows" would reach every NPC prompt flatter than it left.
		if e.Note != "" || e.Disposition != 0 {
			if _, err := tx.UpdateEdgeDetails(ctx, campaignID, created.ID, e.Note, e.Disposition); err != nil {
				return fmt.Errorf("bundle: import: edge details %s->%s: %w", e.From, e.To, err)
			}
		}
		res.Edges++
	}

	characterIDs, err := importCharacters(ctx, tx, campaignID, b, nodeIDs, res)
	if err != nil {
		return err
	}

	mapIDs, err := importMaps(ctx, tx, campaignID, tenantID, b, nodeIDs, imgs, written, res)
	if err != nil {
		return err
	}

	if err := importBoards(ctx, tx, campaignID, b, nodeIDs, res); err != nil {
		return err
	}

	if err := importPlanningThreads(ctx, tx, campaignID, b, res); err != nil {
		return err
	}

	if err := importScenes(ctx, tx, campaignID, b, mapIDs, nodeIDs, res); err != nil {
		return err
	}

	if err := importHistory(ctx, tx, campaignID, b, nodeIDs, characterIDs, res); err != nil {
		return err
	}

	return nil
}

// importCharacters creates the Player Characters and settles each one's wiki
// entry (ADR-0066). It returns the imported Characters keyed by Discord User —
// the remap [importHistory] attaches Journal Entries through.
//
// It is TWO passes, and the order is the point: first every Character that
// NAMES its entry, then the ones that name none. The create rule the second
// kind runs adopts an empty same-named 'character' entry — and before the
// first pass every bundle Node is still unlinked, so in bundle order (the
// source's: by name, then by a random id) a refless Character would adopt the
// very entry a later same-named Character names, and that one's link would
// then be refused. Linking the named entries first leaves the create rule
// looking at the state the source was in.
//
// It runs after the Nodes exist. A Character that NAMES an entry (v4) gets
// exactly that Node: an unknown ref, or one storage refuses to link, is
// ErrInvalidBundle. It must not fall through to the create rule — that would
// mint an empty second entry beside the one holding the Player Profile, and
// two entries of one name block every later by-name proposal about it
// (ADR-0052). A Character that names none is settled by storage's create rule;
// an entry that rule CREATED is counted in CharacterNodes, an adopted one is
// already in Nodes.
//
// Consent is forced off by construction: CreateCharacter has no way to write
// it. A bundled "on" is only counted.
func importCharacters(
	ctx context.Context,
	tx ImportStore,
	campaignID uuid.UUID,
	b *Bundle,
	nodeIDs map[string]uuid.UUID,
	res *ImportResult,
) (map[string]uuid.UUID, error) {
	bundled := make(map[uuid.UUID]bool, len(nodeIDs))
	for _, id := range nodeIDs {
		bundled[id] = true
	}
	characterIDs := make(map[string]uuid.UUID, len(b.Campaign.Characters))
	for _, named := range []bool{true, false} {
		for i := range b.Campaign.Characters {
			c := &b.Campaign.Characters[i]
			if (c.NodeID != "") != named {
				continue
			}
			id, err := importCharacter(ctx, tx, campaignID, c, nodeIDs, bundled, res)
			if err != nil {
				return nil, err
			}
			characterIDs[c.DiscordUserID] = id
		}
	}
	return characterIDs, nil
}

// importCharacter creates one Character of the bundle and counts it. bundled is
// the set of Node ids the bundle itself carried.
func importCharacter(
	ctx context.Context,
	tx ImportStore,
	campaignID uuid.UUID,
	c *Character,
	nodeIDs map[string]uuid.UUID,
	bundled map[uuid.UUID]bool,
	res *ImportResult,
) (uuid.UUID, error) {
	// A Character is bound to a Discord User by definition; every editor path
	// requires one. A bundle that names none would make a Character nobody can
	// consent for and no speaker guard can recognise (ADR-0066).
	if strings.TrimSpace(c.DiscordUserID) == "" {
		return uuid.Nil, fmt.Errorf("%w: character %q has no discord_user_id", ErrInvalidBundle, c.Name)
	}
	nc := storage.NewCharacter{
		CampaignID:    campaignID,
		Name:          c.Name,
		Aliases:       c.Aliases,
		DiscordUserID: c.DiscordUserID,
	}
	if c.NodeID != "" {
		nodeID, ok := nodeIDs[c.NodeID]
		if !ok {
			return uuid.Nil, fmt.Errorf("%w: character %q references unknown entry %q", ErrInvalidBundle, c.Name, c.NodeID)
		}
		nc.NodeID = uuid.NullUUID{UUID: nodeID, Valid: true}
	}
	if len(c.StandInVoice) > 0 {
		if _, err := storage.VoiceFromJSON(c.StandInVoice); err != nil {
			return uuid.Nil, fmt.Errorf("%w: character %q stand-in voice: %w", ErrInvalidBundle, c.Name, err)
		}
		nc.StandInVoice = upgradeLegacyVoiceModel(c.StandInVoice)
	}
	id, err := tx.CreateCharacter(ctx, nc)
	if errors.Is(err, storage.ErrCharacterNodeUnlinkable) {
		return uuid.Nil, fmt.Errorf("%w: character %q: entry %q is not a character entry or already belongs to another character",
			ErrInvalidBundle, c.Name, c.NodeID)
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("bundle: import: create character %q: %w", c.Name, err)
	}
	res.Characters++
	if c.StandInConsent {
		res.StandInConsentsReset++
	}
	if c.NodeID == "" {
		created, err := tx.GetCharacter(ctx, campaignID, id)
		if err != nil {
			return uuid.Nil, fmt.Errorf("bundle: import: read character %q: %w", c.Name, err)
		}
		if created.NodeID.Valid && !bundled[created.NodeID.UUID] {
			res.CharacterNodes++
		}
	}
	return id, nil
}

// importMaps recreates the campaign's Maps and their Pins, remapping every
// cross-reference onto the freshly minted ids.
//
// It is TWO passes over the maps, and that is mandatory rather than tidy.
// parent_map_id is self-referential with a composite FK, so a single pass in
// bundle order would be refused outright the first time a child sorted before its
// parent — and bundle order is the source's ListMaps order, which is alphabetical
// by name. "The Vault inside Saltmarsh" would import as two top-level maps, or
// not at all, depending on their names.
func importMaps(
	ctx context.Context,
	tx ImportStore,
	campaignID, tenantID uuid.UUID,
	b *Bundle,
	nodeIDs map[string]uuid.UUID,
	imgs MapImageWriter,
	written *[]string,
	res *ImportResult,
) (map[string]uuid.UUID, error) {
	if len(b.Campaign.Maps) == 0 {
		return nil, nil
	}
	mapIDs := make(map[string]uuid.UUID, len(b.Campaign.Maps))

	// Pass 1: every map, flat — no parent yet.
	for i := range b.Campaign.Maps {
		m := &b.Campaign.Maps[i]
		if _, dup := mapIDs[m.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate map ref %q", ErrInvalidBundle, m.ID)
		}
		anchor := uuid.NullUUID{}
		if m.AnchorNodeID != "" {
			id, ok := nodeIDs[m.AnchorNodeID]
			if !ok {
				return nil, fmt.Errorf("%w: map %q references unknown anchor entry %q", ErrInvalidBundle, m.Name, m.AnchorNodeID)
			}
			anchor = uuid.NullUUID{UUID: id, Valid: true}
		}
		// The blob key names bytes, so it is minted ONLY when there are bytes. An
		// imageless bundle imports maps with an EMPTY blob_key.
		//
		// Minting one anyway would make the row claim a picture that was never
		// written: every image request 404s and the Maps tab renders a broken image
		// with no way for the GM to tell a lost picture from one that was simply not
		// in the backup. Nothing recovers it either — a re-upload mints its OWN key
		// (ReplaceMapImage) rather than filling the one the row already holds. Empty
		// is the state the rest of the system already expects from a keyless map:
		// ListCampaignMapBlobKeys skips blob_key = '', and the image mount serves 404
		// for it deliberately.
		//
		// Bytes BEFORE the row, the same ordering CreateMap's RPC uses: a row that
		// references missing bytes is a broken map forever, while bytes with no row
		// are invisible and get dropped by the rollback path above.
		var key string
		if m.ImageBase64 != "" {
			if imgs == nil {
				return nil, fmt.Errorf("%w: map %q carries an image but this deployment has no blob store", ErrInvalidBundle, m.Name)
			}
			k, kerr := blob.Key(tenantID, "map", uuid.New(), "image")
			if kerr != nil {
				return nil, fmt.Errorf("bundle: import: map %q blob key: %w", m.Name, kerr)
			}
			key = k
			data, derr := base64.StdEncoding.DecodeString(m.ImageBase64)
			if derr != nil {
				return nil, fmt.Errorf("%w: map %q image is not valid base64: %w", ErrInvalidBundle, m.Name, derr)
			}
			contentType := m.ContentType
			if contentType == "" {
				contentType = "image/png"
			}
			// A bundle is a SHARE format (ADR-0053): its declared content type
			// is untrusted input and gets the upload RPC's allowlist.
			if !blob.IsRasterImageType(contentType) {
				return nil, fmt.Errorf("%w: map %q: image content type %q is not allowed (PNG, JPEG, WebP or GIF only)", ErrInvalidBundle, m.Name, contentType)
			}
			if err := imgs.WriteMapImage(ctx, key, contentType, data); err != nil {
				return nil, fmt.Errorf("bundle: import: map %q image: %w", m.Name, err)
			}
			*written = append(*written, key)
		}

		created, err := tx.CreateMap(ctx, storage.NewCampaignMap{
			CampaignID:     campaignID,
			Name:           m.Name,
			BlobKey:        key,
			WidthPx:        m.WidthPx,
			HeightPx:       m.HeightPx,
			AnchorNodeID:   anchor,
			GMPrivate:      m.GMPrivate,
			ExternalSource: m.ExternalSource,
			ExternalID:     m.ExternalID,
		})
		if err != nil {
			return nil, fmt.Errorf("bundle: import: create map %q: %w", m.Name, err)
		}
		mapIDs[m.ID] = created.ID
		res.Maps++
	}

	// Pass 2: the nesting, now that every id exists.
	for i := range b.Campaign.Maps {
		m := &b.Campaign.Maps[i]
		if m.ParentMapID == "" {
			continue
		}
		parent, ok := mapIDs[m.ParentMapID]
		if !ok {
			return nil, fmt.Errorf("%w: map %q references unknown parent %q", ErrInvalidBundle, m.Name, m.ParentMapID)
		}
		anchor := uuid.NullUUID{}
		if m.AnchorNodeID != "" {
			anchor = uuid.NullUUID{UUID: nodeIDs[m.AnchorNodeID], Valid: true}
		}
		// UpdateMap replaces the whole editor field set, so the fields set in pass 1
		// are passed again rather than lost.
		if _, err := tx.UpdateMap(ctx, storage.CampaignMapUpdate{
			ID:           mapIDs[m.ID],
			CampaignID:   campaignID,
			Name:         m.Name,
			ParentMapID:  uuid.NullUUID{UUID: parent, Valid: true},
			AnchorNodeID: anchor,
			GMPrivate:    m.GMPrivate,
		}); err != nil {
			return nil, fmt.Errorf("bundle: import: nest map %q: %w", m.Name, err)
		}
	}

	// Pins last: they need both a map and a node.
	for i := range b.Campaign.Maps {
		m := &b.Campaign.Maps[i]
		for _, p := range m.Pins {
			nodeID, ok := nodeIDs[p.NodeID]
			if !ok {
				return nil, fmt.Errorf("%w: pin on map %q references unknown entry %q", ErrInvalidBundle, m.Name, p.NodeID)
			}
			if _, err := tx.CreatePin(ctx, storage.NewMapPin{
				MapID:          mapIDs[m.ID],
				CampaignID:     campaignID,
				NodeID:         nodeID,
				X:              p.X,
				Y:              p.Y,
				LabelOverride:  p.LabelOverride,
				GMPrivate:      p.GMPrivate,
				ExternalSource: p.ExternalSource,
				ExternalID:     p.ExternalID,
			}); err != nil {
				return nil, fmt.Errorf("bundle: import: pin on map %q: %w", m.Name, err)
			}
			res.Pins++
		}
	}
	return mapIDs, nil
}

// importScenes recreates the GM's prepared Scenes (ADR-0072, v5; backdrop refs
// v9), remapping each member from its Agent ref and any optional backdrop from
// its Map or Node ref. An unknown ref, a non-Character member, or both backdrop
// refs set makes the bundle invalid.
func importScenes(
	ctx context.Context,
	tx ImportStore,
	campaignID uuid.UUID,
	b *Bundle,
	mapIDs map[string]uuid.UUID,
	nodeIDs map[string]uuid.UUID,
	res *ImportResult,
) error {
	for i := range b.Campaign.Scenes {
		sc := &b.Campaign.Scenes[i]
		ids := make([]uuid.UUID, 0, len(sc.AgentIDs))
		for _, ref := range sc.AgentIDs {
			id, ok := res.AgentIDs[ref]
			if !ok {
				return fmt.Errorf("%w: scene %q references unknown agent %q", ErrInvalidBundle, sc.Name, ref)
			}
			ids = append(ids, id)
		}
		if sc.BackdropMapID != "" && sc.BackdropNodeID != "" {
			return fmt.Errorf("%w: scene %q sets both backdrop_map_id and backdrop_node_id", ErrInvalidBundle, sc.Name)
		}
		var backdropMapID, backdropNodeID uuid.NullUUID
		if sc.BackdropMapID != "" {
			id, ok := mapIDs[sc.BackdropMapID]
			if !ok {
				return fmt.Errorf("%w: scene %q references unknown backdrop map %q", ErrInvalidBundle, sc.Name, sc.BackdropMapID)
			}
			backdropMapID = uuid.NullUUID{UUID: id, Valid: true}
		}
		if sc.BackdropNodeID != "" {
			id, ok := nodeIDs[sc.BackdropNodeID]
			if !ok {
				return fmt.Errorf("%w: scene %q references unknown backdrop node %q", ErrInvalidBundle, sc.Name, sc.BackdropNodeID)
			}
			backdropNodeID = uuid.NullUUID{UUID: id, Valid: true}
		}
		_, err := tx.CreateScene(ctx, campaignID, storage.SceneInput{
			Name:           sc.Name,
			Note:           sc.Note,
			AgentIDs:       ids,
			BackdropMapID:  backdropMapID,
			BackdropNodeID: backdropNodeID,
		})
		switch {
		case errors.Is(err, storage.ErrInvalidScene), errors.Is(err, storage.ErrConflict), errors.Is(err, storage.ErrSceneLimit):
			return fmt.Errorf("%w: scene %q: %w", ErrInvalidBundle, sc.Name, err)
		case err != nil:
			return fmt.Errorf("bundle: import: create scene %q: %w", sc.Name, err)
		}
		res.Scenes++
	}
	return nil
}

// importBoards recreates the GM's session prep boards, remapping their entries.
func importBoards(
	ctx context.Context,
	tx ImportStore,
	campaignID uuid.UUID,
	b *Bundle,
	nodeIDs map[string]uuid.UUID,
	res *ImportResult,
) error {
	for i := range b.Campaign.Boards {
		bd := &b.Campaign.Boards[i]
		created, err := tx.CreateBoard(ctx, campaignID, bd.Name)
		if err != nil {
			return fmt.Errorf("bundle: import: create board %q: %w", bd.Name, err)
		}
		ids := make([]uuid.UUID, 0, len(bd.NodeIDs))
		for _, ref := range bd.NodeIDs {
			id, ok := nodeIDs[ref]
			if !ok {
				return fmt.Errorf("%w: board %q references unknown entry %q", ErrInvalidBundle, bd.Name, ref)
			}
			ids = append(ids, id)
		}
		// Rename-and-set in ONE call: the storage layer fused them deliberately, so
		// a failed entry write cannot leave a renamed board with the wrong contents.
		if err := tx.UpdateBoard(ctx, campaignID, created.ID, bd.Name, ids); err != nil {
			return fmt.Errorf("bundle: import: board %q entries: %w", bd.Name, err)
		}
		res.Boards++
	}
	return nil
}

// importPlanningThreads recreates the Butler planning chat's conversations
// (#592, ADR-0062): each thread is created with its title, then its messages
// are appended IN ORDER — AppendPlanningMessage derives seq itself (max+1), so
// replaying bundle order reproduces the thread's seq order exactly and the
// bundle never carries a seq to get wrong. No remap is involved: nothing
// cross-references a thread.
//
// A thread's open-call mark (ADR-0074, v6) is restored before its messages
// are replayed, so the destination exports the thread under the same gate as
// the source; a mark that cannot be written fails the import. A bundle of an
// older format carries no mark and its threads arrive unmarked.
//
// A role outside the two-value chat vocabulary ('user' / 'assistant') is a
// hard error that rolls the whole import back — the same all-or-nothing
// discipline as an unknown ref. Letting it through would only defer the
// failure to the role CHECK constraint (migration 00053) with a worse message,
// and a hand-edited bundle inventing a third role is not a conversation this
// build can honestly restore.
func importPlanningThreads(ctx context.Context, tx ImportStore, campaignID uuid.UUID, b *Bundle, res *ImportResult) error {
	for i := range b.Campaign.PlanningThreads {
		pt := &b.Campaign.PlanningThreads[i]
		created, err := tx.CreatePlanningThread(ctx, campaignID, pt.Title)
		if err != nil {
			return fmt.Errorf("bundle: import: create planning thread %q: %w", pt.Title, err)
		}
		res.PlanningThreads++
		if pt.OpenCallSpeech {
			if err := tx.MarkPlanningThreadOpenCall(ctx, campaignID, created.ID); err != nil {
				return fmt.Errorf("bundle: import: mark planning thread %q: %w", pt.Title, err)
			}
		}
		for j := range pt.Messages {
			m := &pt.Messages[j]
			if m.Role != storage.PlanningRoleUser && m.Role != storage.PlanningRoleAssistant {
				return fmt.Errorf("%w: planning thread %q message %d has invalid role %q (want %q or %q)",
					ErrInvalidBundle, pt.Title, j, m.Role, storage.PlanningRoleUser, storage.PlanningRoleAssistant)
			}
			if _, err := tx.AppendPlanningMessage(ctx, campaignID, created.ID, m.Role, m.Content); err != nil {
				return fmt.Errorf("bundle: import: planning thread %q message %d: %w", pt.Title, j, err)
			}
			res.PlanningMessages++
		}
	}
	return nil
}

// importHistory ingests the flag-gated transcript payload (#292, ADR-0053 §1/§3)
// in the SAME transaction as the domain grains (ADR-0049): per Voice Session an
// [storage.ImportVoiceSession] (status coerced terminal, ended_at defaulted to
// started_at), then each Transcript Line UPSERTed with its line_id/seq VERBATIM
// (ADR-0040 replay keys — never re-derived), then each Transcript Chunk INSERTed
// with embedding NULL by construction so the destination's embedworker
// regenerates it (ADR-0011 — this NEVER writes a vector or model). A chunk's
// participated_agent_ids are remapped through res.AgentIDs; an unmappable ref is
// DROPPED and counted in DroppedParticipantRefs (not fatal — a foreign agent
// simply carries no local knowledge), while speaker snowflakes travel verbatim
// (ADR-0053 §6). A nil History section is a no-op: counts stay zero (part-1 parity).
//
// A session's Journal Entries (ADR-0066) are attached through characterIDs, the
// imported Characters by Discord User. An entry whose player has no Character
// in the bundle is DROPPED and counted in DroppedJournalEntries, like an
// unmappable participant: the Character it was written about was rebound or
// deleted in the source, and there is nobody here it could belong to.
func importHistory(
	ctx context.Context,
	tx ImportStore,
	campaignID uuid.UUID,
	b *Bundle,
	nodeIDs map[string]uuid.UUID,
	characterIDs map[string]uuid.UUID,
	res *ImportResult,
) error {
	if b.Campaign.History == nil {
		return nil
	}
	for i := range b.Campaign.History.Sessions {
		s := &b.Campaign.History.Sessions[i]
		endedAt := s.EndedAt
		if endedAt == nil {
			// A terminal session always has an ended_at; a bundle missing one (a
			// coerced non-terminal row) defaults it to started_at so no imported row
			// looks live to GetLatestVoiceSession or the reconciler.
			started := s.StartedAt
			endedAt = &started
		}
		sessionID, err := tx.ImportVoiceSession(ctx, storage.VoiceSession{
			CampaignID: campaignID,
			StartedAt:  s.StartedAt,
			EndedAt:    endedAt,
			Status:     coerceTerminalStatus(s.Status),
			LineCount:  s.LineCount,
			EndReason:  s.EndReason,
		})
		if err != nil {
			return fmt.Errorf("bundle: import: session %q: %w", s.ID, err)
		}
		res.Sessions++

		for j := range s.Lines {
			l := &s.Lines[j]
			// Edge (documented, no behavior change): two bundle Lines sharing a line_id
			// COALESCE at the DB upsert (ADR-0040 replay key = (voice_session_id,
			// line_id)) — the last write wins on text/who while an earlier seq can
			// linger, and res.Lines still counts BOTH inputs, so the reported Lines can
			// exceed the persisted row count. A well-formed exported bundle never
			// carries dup line_ids; this only bites a hand-edited/foreign bundle, and
			// the import stays correct-by-replay. Left as-is per #381 review.
			if err := tx.UpsertTranscriptLine(ctx, storage.TranscriptLine{
				VoiceSessionID:       sessionID,
				CampaignID:           campaignID,
				LineID:               l.LineID,
				Seq:                  l.Seq,
				Who:                  l.Who,
				Tag:                  l.Tag,
				Kind:                 l.Kind,
				TS:                   l.TS,
				Text:                 l.Text,
				SpeakerDiscordUserID: l.SpeakerDiscordUserID,
			}); err != nil {
				return fmt.Errorf("bundle: import: session %q line %q: %w", s.ID, l.LineID, err)
			}
			res.Lines++
		}

		// Appearances AFTER the lines, because the composite FK points at them.
		//
		// A row whose Node ref OR line ref is unknown is DROPPED rather than fatal:
		// an appearance is a derived convenience, and refusing an entire restore
		// because one mention pointed at a since-deleted entry would be the wrong
		// trade for something the destination can regenerate by re-indexing.
		//
		// The LINE check is not belt-and-braces. node_appearance's composite FK
		// points at transcript_line, so an appearance naming a line this bundle
		// does not carry — a hand-edited bundle, or an export whose line was
		// retracted between reads — would fail the FK and roll back the WHOLE
		// import. The in-memory fake does not model that FK, so nothing in the unit
		// suite would have shown it.
		if len(s.Appearances) > 0 {
			imported := make(map[string]bool, len(s.Lines))
			for j := range s.Lines {
				imported[s.Lines[j].LineID] = true
			}
			rows := make([]storage.NodeAppearance, 0, len(s.Appearances))
			for _, a := range s.Appearances {
				nodeID, ok := nodeIDs[a.NodeID]
				if !ok || !imported[a.LineID] {
					continue
				}
				rows = append(rows, storage.NodeAppearance{
					NodeID:         nodeID,
					CampaignID:     campaignID,
					VoiceSessionID: sessionID,
					LineID:         a.LineID,
					At:             a.At,
				})
			}
			if len(rows) > 0 {
				if err := tx.RecordNodeAppearances(ctx, rows); err != nil {
					return fmt.Errorf("bundle: import: session %q appearances: %w", s.ID, err)
				}
				res.Appearances += len(rows)
			}
		}

		for j := range s.Chunks {
			c := &s.Chunks[j]
			participated := make([]uuid.UUID, 0, len(c.ParticipatedAgentIDs))
			for _, ref := range c.ParticipatedAgentIDs {
				agentID, ok := res.AgentIDs[ref]
				if !ok {
					// A participant that maps to no imported Agent (e.g. an Agent deleted
					// before export, or a cross-campaign artifact) is dropped, not fatal —
					// it just means no local NPC claims that chunk's knowledge.
					res.DroppedParticipantRefs++
					continue
				}
				participated = append(participated, agentID)
			}
			excluded := make([]uuid.UUID, 0, len(c.ExcludedAgentIDs))
			seenExcluded := make(map[uuid.UUID]struct{}, len(c.ExcludedAgentIDs))
			for _, ref := range c.ExcludedAgentIDs {
				agentID, ok := res.AgentIDs[ref]
				if !ok {
					// Mirror participated_agent_ids: an excluded ref that maps to no
					// imported Agent is dropped rather than failing the import.
					continue
				}
				if _, dup := seenExcluded[agentID]; dup {
					continue
				}
				seenExcluded[agentID] = struct{}{}
				excluded = append(excluded, agentID)
			}
			// embedding stays NULL and embedding_model '' by construction (ADR-0011):
			// InsertTranscriptChunk never writes a vector, so the destination
			// embedworker regenerates them. The backlog gauge is not refreshed here —
			// the worker polls the DB on its own schedule.
			if _, err := tx.InsertTranscriptChunk(ctx, storage.TranscriptChunk{
				CampaignID:            campaignID,
				VoiceSessionID:        sessionID,
				Content:               c.Content,
				SpeakerDiscordUserIDs: c.SpeakerDiscordUserIDs,
				ParticipatedAgentIDs:  participated,
				ExcludedAgentIDs:      excluded,
				RecallExcluded:        c.RecallExcluded,
				StartedAt:             c.StartedAt,
			}); err != nil {
				return fmt.Errorf("bundle: import: session %q chunk: %w", s.ID, err)
			}
			res.Chunks++
		}

		for j := range s.Journal {
			e := &s.Journal[j]
			// The entry goes to the Character it NAMES; the speaker snapshot
			// (DiscordUserID) travels verbatim beside it, so a rebound Character
			// keeps its earlier entries without showing them to its new player.
			// Only an entry that names no Character follows the speaker. One
			// whose Character the bundle does not carry belongs to nobody here.
			key := e.CharacterDiscordUserID
			if key == "" {
				key = e.DiscordUserID
			}
			characterID, ok := characterIDs[key]
			if !ok {
				res.DroppedJournalEntries++
				continue
			}
			// No proposals: a pending Knowledge Proposal is not part of a bundle,
			// so there is nothing to file with the entry. created_at travels
			// verbatim — a zero one (a hand-written bundle) becomes now().
			inserted, err := tx.RecordCharacterJournal(ctx, storage.NewCharacterJournal{
				CampaignID:     campaignID,
				CharacterID:    characterID,
				VoiceSessionID: sessionID,
				DiscordUserID:  e.DiscordUserID,
				WasAt:          e.WasAt,
				Wanted:         e.Wanted,
				LastDid:        e.LastDid,
				CreatedAt:      e.CreatedAt,
			}, nil)
			if err != nil {
				return fmt.Errorf("bundle: import: session %q journal entry for %q: %w", s.ID, e.DiscordUserID, err)
			}
			if !inserted {
				// A (Character, session) pair holds one entry; a second in the same
				// bundle is only possible by hand-editing. First wins.
				res.DroppedJournalEntries++
				continue
			}
			res.JournalEntries++
		}
	}
	return nil
}

// upgradeLegacyVoiceModel moves an ElevenLabs voice pinned to eleven_v3 onto the
// adapter's current default model (#702), exactly as migration 00059 moved the
// stored voices: a bundle exported before the switch carries the old default on
// every voice (no UI ever picked a model), and importing it verbatim would bring
// the ~4x slower first audio back. Only Settings.model_id changes; any other
// voice — another model, another provider, {} — is returned byte-identical. raw
// has already passed [storage.VoiceFromJSON].
func upgradeLegacyVoiceModel(raw json.RawMessage) json.RawMessage {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return raw
	}
	var provider string
	if err := json.Unmarshal(envelope["ProviderID"], &provider); err != nil || provider != ttseleven.ProviderID {
		return raw
	}
	settings, changed := ttseleven.UpgradeLegacyModel(envelope["Settings"])
	if !changed {
		return raw
	}
	envelope["Settings"] = settings
	out, err := json.Marshal(envelope)
	if err != nil {
		return raw
	}
	return out
}

// coerceTerminalStatus maps an imported Voice Session status to a terminal one: a
// 'failed' row keeps its status (a distinct terminal state, ADR-0053 §6 verbatim
// spirit), anything else — including a stale 'running' from a crashed source —
// becomes 'ended', so no imported row is ever revivable or owned by a live loop.
func coerceTerminalStatus(status string) storage.VoiceSessionStatus {
	if storage.VoiceSessionStatus(status) == storage.VoiceSessionFailed {
		return storage.VoiceSessionFailed
	}
	return storage.VoiceSessionEnded
}

// mergeButler UPDATEs the trigger-created Butler from the bundle's Butler and
// replaces its Tool Grants exactly (ADR-0009 §5): the trigger already inserted the
// Butler + its default dice grant, so a second insert is impossible. Provider FKs
// are nulled (secrets never travel in a bundle, ADR-0053 §2); address_only is left
// to the storage layer, which force-keeps a Butler's true (ADR-0024). The Butler
// ref is recorded in AgentIDs so a node could link to it if the bundle so wires.
func mergeButler(ctx context.Context, tx ImportStore, campaignID uuid.UUID, a *Agent, res *ImportResult) error {
	butler, err := tx.GetButler(ctx, campaignID)
	if err != nil {
		return fmt.Errorf("bundle: import: get trigger-created butler: %w", err)
	}
	if _, err := storage.VoiceFromJSON(a.Voice); err != nil {
		return fmt.Errorf("%w: butler voice: %w", ErrInvalidBundle, err)
	}
	voice := upgradeLegacyVoiceModel(a.Voice)
	if _, err := tx.UpdateAgent(ctx, storage.AgentUpdate{
		ID:                    butler.ID,
		CampaignID:            campaignID,
		Name:                  a.Name,
		Title:                 a.Title,
		Persona:               a.Persona,
		Voice:                 voice,
		VoiceProviderConfigID: uuid.NullUUID{},
		LLMProviderConfigID:   uuid.NullUUID{},
		AddressOnly:           a.AddressOnly,
		Aliases:               a.Aliases,
	}); err != nil {
		return fmt.Errorf("bundle: import: merge butler: %w", err)
	}

	// Replace grants exactly: delete every existing grant (incl. the trigger's
	// dice) then create one per bundle grant. This is how a Butler that was
	// re-scoped in the source (dice removed, another tool added) round-trips
	// without the trigger default lingering or duplicating.
	existing, err := tx.ListToolGrants(ctx, butler.ID)
	if err != nil {
		return fmt.Errorf("bundle: import: list butler grants: %w", err)
	}
	for _, g := range existing {
		if err := tx.DeleteToolGrant(ctx, butler.ID, g.ToolName); err != nil {
			return fmt.Errorf("bundle: import: delete butler grant %q: %w", g.ToolName, err)
		}
	}
	if err := createGrants(ctx, tx, butler.ID, true, a.Grants); err != nil {
		return err
	}

	res.AgentIDs[a.ID] = butler.ID
	res.Agents++
	return nil
}

// createCharacterAgent inserts one Character NPC Agent with NULL provider FKs and
// its Tool Grants, recording the ref→id remap. Speaker-colour slot assignment is
// server-side and depends on bundle order (deterministic).
func createCharacterAgent(ctx context.Context, tx ImportStore, campaignID uuid.UUID, a *Agent, res *ImportResult) error {
	if _, err := storage.VoiceFromJSON(a.Voice); err != nil {
		return fmt.Errorf("%w: agent %q voice: %w", ErrInvalidBundle, a.Name, err)
	}
	voice := upgradeLegacyVoiceModel(a.Voice)
	agentID, err := tx.CreateAgent(ctx, storage.NewAgent{
		CampaignID:            campaignID,
		Role:                  storage.AgentRoleCharacter,
		Name:                  a.Name,
		Title:                 a.Title,
		Persona:               a.Persona,
		Voice:                 voice,
		VoiceProviderConfigID: uuid.NullUUID{},
		LLMProviderConfigID:   uuid.NullUUID{},
		AddressOnly:           a.AddressOnly,
		Aliases:               a.Aliases,
	})
	if err != nil {
		return fmt.Errorf("bundle: import: create agent %q: %w", a.Name, err)
	}
	if err := createGrants(ctx, tx, agentID, false, a.Grants); err != nil {
		return err
	}
	res.AgentIDs[a.ID] = agentID
	res.Agents++
	return nil
}

// createGrants creates one Tool Grant per bundle grant for an Agent, carrying the
// scope Config verbatim (nil when the grant narrows nothing, e.g. dice).
//
// A Butler-only Tool ([tool.IsButlerOnly], ADR-0071) granted to an Agent that is
// not the Butler is SKIPPED, not refused: a bundle is untrusted input (ADR-0053)
// and one stray grant must not fail a whole import. The Foundry import rides
// this path too. isButler is true only for the merged, trigger-created Butler.
func createGrants(ctx context.Context, tx ImportStore, agentID uuid.UUID, isButler bool, grants []Grant) error {
	for _, g := range grants {
		if !isButler && tool.IsButlerOnly(g.ToolName) {
			observe.CtxLogger(ctx).Warn("bundle: import skipped a Butler-only tool grant on a non-Butler agent",
				"agent_id", agentID, "tool", tool.WebSearchName)
			continue
		}
		if _, err := tx.CreateToolGrant(ctx, storage.NewToolGrant{
			AgentID:  agentID,
			ToolName: g.ToolName,
			Config:   g.Config,
		}); err != nil {
			return fmt.Errorf("bundle: import: create grant %q: %w", g.ToolName, err)
		}
	}
	return nil
}
