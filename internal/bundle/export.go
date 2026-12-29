package bundle

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// ExportOptions controls what an [Export] writes. History (Voice Sessions +
// their Transcript Lines/Chunks) is flag-gated and default off (ADR-0053 §1):
// the default export shares/provisions a campaign SETUP; IncludeHistory serves
// the backup/migration path. The same flag gates the planning threads that
// carry the open-call mark (ADR-0074): like the History they are a record of
// what people said.
type ExportOptions struct {
	IncludeHistory bool
	// IncludeImages embeds map image bytes as base64 (#547). A flag, not a
	// default, for the same reason History is: the blob cap is 32 MiB PER IMAGE
	// and base64 inflates by a third, so a campaign with a handful of scans would
	// turn a setup export into something nobody can mail. Without it a Map still
	// round-trips — its name, nesting, anchor, privacy and every Pin — and the GM
	// re-uploads the picture.
	IncludeImages bool
}

// Export serializes one Campaign into a [Bundle] (ADR-0053). It reads EXCLUSIVELY
// through the [ExportStore] seam — GetCampaign, ListAgents, per-agent
// ListToolGrants, ListNodes, ListEdges, ListCharacters, and (only when
// opts.IncludeHistory) ListVoiceSessions + ListTranscriptLines +
// ListTranscriptChunks + ListCampaignJournal. It NEVER touches provider_config, deployment_config,
// users, or auth sessions: the secrets-exclusion property (ADR-0053 §2) holds by
// construction because the bundle types carry no field for a secret and the
// seam carries no method that reads a table storing one.
//
// Every entity reference in the produced bundle is the SOURCE row's UUID string
// (ADR-0053 §4): agent ids, node ids, edge endpoints, and history session/agent
// refs are all uuid.UUID.String(). The importer mints fresh ids and remaps these.
//
// Agent voice round-trips storage.VoiceFromJSON -> VoiceToJSON so the exported
// voice carries the canonical shape minus provider bindings (the FK
// voice_provider_config_id is an Agent column this never reads). A voice column
// that does not parse is a hard error, never a silently dropped voice (#224).
func Export(ctx context.Context, st ExportStore, campaignID uuid.UUID, opts ExportOptions) (*Bundle, error) {
	campaign, err := st.GetCampaign(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: get campaign %s: %w", campaignID, err)
	}

	agents, err := st.ListAgents(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list agents: %w", err)
	}
	bAgents := make([]Agent, 0, len(agents))
	for _, a := range agents {
		voice, err := exportVoice(a.Voice)
		if err != nil {
			return nil, fmt.Errorf("bundle: export: agent %s voice: %w", a.ID, err)
		}
		grants, err := exportGrants(ctx, st, a.ID)
		if err != nil {
			return nil, err
		}
		bAgents = append(bAgents, Agent{
			ID:          a.ID.String(),
			Role:        string(a.Role),
			Name:        a.Name,
			Title:       a.Title,
			Persona:     a.Persona,
			Voice:       voice,
			AddressOnly: a.AddressOnly,
			Aliases:     a.Aliases,
			Grants:      grants,
		})
	}

	nodes, err := st.ListNodes(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list nodes: %w", err)
	}
	// Tags come from ONE campaign-wide read rather than a per-node one: the
	// campaign has a handful of tags and hundreds of entries, and N reads for a
	// join that is already indexed would be the N+1 for no benefit.
	tagged, err := st.CampaignTags(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: campaign tags: %w", err)
	}
	tagsByNode := map[uuid.UUID][]string{}
	for _, t := range tagged {
		tagsByNode[t.NodeID] = append(tagsByNode[t.NodeID], t.Tag)
	}

	bNodes := make([]Node, 0, len(nodes))
	for _, n := range nodes {
		bn := Node{
			ID:             n.ID.String(),
			Type:           string(n.Type),
			Name:           n.Name,
			Body:           n.Body,
			GMPrivate:      n.GMPrivate,
			Tags:           tagsByNode[n.ID],
			ExternalSource: n.ExternalSource,
			ExternalID:     n.ExternalID,
		}
		if n.AgentID.Valid {
			bn.AgentID = n.AgentID.UUID.String()
		}
		// ListNodes projects Aspects GM-facing, private ones INCLUDED — which is
		// what a backup must carry. An export that dropped the private ones would
		// restore a campaign missing exactly its secrets.
		for _, a := range n.Aspects {
			bn.Aspects = append(bn.Aspects, Aspect{Key: a.Key, Value: a.Value, GMPrivate: a.GMPrivate})
		}
		bNodes = append(bNodes, bn)
	}

	edges, err := st.ListEdges(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list edges: %w", err)
	}
	bEdges := make([]Edge, 0, len(edges))
	for _, e := range edges {
		bEdges = append(bEdges, Edge{
			From:        e.FromNodeID.String(),
			To:          e.ToNodeID.String(),
			Type:        string(e.Type),
			Note:        e.Note,
			Disposition: e.Disposition,
		})
	}

	chars, err := st.ListCharacters(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list characters: %w", err)
	}
	bChars := make([]Character, 0, len(chars))
	// characterKeys is the bundle's key for each Character — its current Discord
	// User — which is how a Journal Entry names the Character it belongs to.
	characterKeys := make(map[uuid.UUID]string, len(chars))
	for _, c := range chars {
		characterKeys[c.ID] = c.DiscordUserID
		voice, err := exportVoice(c.StandInVoice)
		if err != nil {
			return nil, fmt.Errorf("bundle: export: character %s stand-in voice: %w", c.ID, err)
		}
		bc := Character{
			Name:          c.Name,
			Aliases:       c.Aliases,
			DiscordUserID: c.DiscordUserID,
			StandInVoice:  voice,
			// Informational only (ADR-0066): the importer never applies it. The
			// provenance columns (by, at) are not read at all.
			StandInConsent: c.StandInConsent,
		}
		// The Character's wiki entry travels as a ref to a Node this same bundle
		// carries (ListNodes is campaign-wide), so the import re-links the entry
		// holding the Player Profile instead of minting an empty one beside it.
		if c.NodeID.Valid {
			bc.NodeID = c.NodeID.UUID.String()
		}
		bChars = append(bChars, bc)
	}

	bMaps, err := exportMaps(ctx, st, campaignID, opts.IncludeImages)
	if err != nil {
		return nil, err
	}
	bBoards, err := exportBoards(ctx, st, campaignID)
	if err != nil {
		return nil, err
	}
	bThreads, err := exportPlanningThreads(ctx, st, campaignID, opts.IncludeHistory)
	if err != nil {
		return nil, err
	}
	bScenes, err := exportScenes(ctx, st, campaignID)
	if err != nil {
		return nil, err
	}
	bTheme, err := exportTheme(ctx, st, campaign, opts.IncludeImages)
	if err != nil {
		return nil, err
	}

	var history *History
	if opts.IncludeHistory {
		history, err = exportHistory(ctx, st, campaignID, characterKeys)
		if err != nil {
			return nil, err
		}
	}

	return &Bundle{
		FormatVersion: FormatVersion,
		ExportedAt:    time.Now().UTC(),
		Campaign: Campaign{
			Name:            campaign.Name,
			System:          campaign.System,
			Language:        campaign.Language,
			RecapStyle:      campaign.RecapStyle,
			Agents:          bAgents,
			Nodes:           bNodes,
			Edges:           bEdges,
			Characters:      bChars,
			Maps:            bMaps,
			Boards:          bBoards,
			PlanningThreads: bThreads,
			Scenes:          bScenes,
			Theme:           bTheme,
			History:         history,
		},
	}, nil
}

// exportGrants reads one Agent's persisted Tool Grants and maps them to bundle
// grains. Config is carried verbatim (nil when the grant narrows nothing).
func exportGrants(ctx context.Context, st ExportStore, agentID uuid.UUID) ([]Grant, error) {
	rows, err := st.ListToolGrants(ctx, agentID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list grants for agent %s: %w", agentID, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	grants := make([]Grant, 0, len(rows))
	for _, g := range rows {
		grants = append(grants, Grant{ToolName: g.ToolName, Config: g.Config})
	}
	return grants, nil
}

// exportVoice round-trips a persisted voice JSONB through the canonical mapper so
// the bundle carries the normalized shape and never provider bindings. A voice
// that decodes to the zero Voice — an empty column or the '{}' schema/trigger
// default — is exported as absent (nil) rather than a noisy all-empty object, so
// a voiceless Butler round-trips clean. An unparsable column is an error (#224).
func exportVoice(raw []byte) ([]byte, error) {
	v, err := storage.VoiceFromJSON(raw)
	if err != nil {
		return nil, err
	}
	if v.ProviderID == "" && v.VoiceID == "" && v.Name == "" && v.Language == "" &&
		len(v.Settings) == 0 && len(v.Metadata) == 0 {
		return nil, nil
	}
	out, err := storage.VoiceToJSON(v)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// exportHistory reads the flag-gated transcript payload (ADR-0053 §1): every
// Voice Session of the Campaign with its Transcript Lines (seq order), its
// Transcript Chunks and its Journal Entries (ADR-0066) grouped by Voice
// Session. Embeddings are never read
// (ListTranscriptChunks is called with includeVectors=false, ADR-0053 §3) — the
// destination re-embeds. ListVoiceSessions has no all-rows overload, so the cap
// is math.MaxInt32: a backup pulls every session, and no campaign approaches it.
func exportHistory(ctx context.Context, st ExportStore, campaignID uuid.UUID, characterKeys map[uuid.UUID]string) (*History, error) {
	sessions, err := st.ListVoiceSessions(ctx, campaignID, math.MaxInt32)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list voice sessions: %w", err)
	}

	chunks, err := st.ListTranscriptChunks(ctx, campaignID, false)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list transcript chunks: %w", err)
	}
	chunksBySession := make(map[uuid.UUID][]Chunk, len(sessions))
	for _, c := range chunks {
		// voice_session_id is a nullable column (ADR-0011 SEAM): a chunk not bound to
		// a Voice Session (uuid.Nil) has no Session to nest under, so it is skipped
		// from the history payload rather than orphaned under a nil map key. Every
		// chunk the live pipeline writes carries a session, so this is a defensive
		// guard, not the normal path.
		if c.VoiceSessionID == uuid.Nil {
			continue
		}
		participated := make([]string, 0, len(c.ParticipatedAgentIDs))
		for _, id := range c.ParticipatedAgentIDs {
			participated = append(participated, id.String())
		}
		excluded := make([]string, 0, len(c.ExcludedAgentIDs))
		for _, id := range c.ExcludedAgentIDs {
			excluded = append(excluded, id.String())
		}
		chunksBySession[c.VoiceSessionID] = append(chunksBySession[c.VoiceSessionID], Chunk{
			Content:               c.Content,
			SpeakerDiscordUserIDs: c.SpeakerDiscordUserIDs,
			ParticipatedAgentIDs:  participated,
			ExcludedAgentIDs:      excluded,
			RecallExcluded:        c.RecallExcluded,
			StartedAt:             c.StartedAt,
		})
	}

	// Journal Entries, all-empty rows INCLUDED: an empty row is the marker that
	// the journal job already processed that session for that Character, and a
	// restore that lost it would pay for the session a second time. An entry
	// names its Character AND the player it was written from — see
	// [JournalEntry]. Every row's Character is in characterKeys: the row cannot
	// outlive its Character (ON DELETE CASCADE).
	journal, err := st.ListCampaignJournal(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list journal: %w", err)
	}
	journalBySession := make(map[uuid.UUID][]JournalEntry, len(sessions))
	for _, j := range journal {
		journalBySession[j.VoiceSessionID] = append(journalBySession[j.VoiceSessionID], JournalEntry{
			CharacterDiscordUserID: characterKeys[j.CharacterID],
			DiscordUserID:          j.DiscordUserID,
			WasAt:                  j.WasAt,
			Wanted:                 j.Wanted,
			LastDid:                j.LastDid,
			CreatedAt:              j.CreatedAt,
		})
	}

	bSessions := make([]Session, 0, len(sessions))
	for _, s := range sessions {
		lines, err := st.ListTranscriptLines(ctx, s.ID)
		if err != nil {
			return nil, fmt.Errorf("bundle: export: list transcript lines for session %s: %w", s.ID, err)
		}
		bLines := make([]Line, 0, len(lines))
		for _, l := range lines {
			bLines = append(bLines, Line{
				LineID:               l.LineID,
				Seq:                  l.Seq,
				Who:                  l.Who,
				Tag:                  l.Tag,
				Kind:                 l.Kind,
				TS:                   l.TS,
				Text:                 l.Text,
				SpeakerDiscordUserID: l.SpeakerDiscordUserID,
			})
		}
		apps, err := st.ListSessionAppearances(ctx, s.ID)
		if err != nil {
			return nil, fmt.Errorf("bundle: export: session %s appearances: %w", s.ID, err)
		}
		var bAppearances []Appearance
		for _, a := range apps {
			bAppearances = append(bAppearances, Appearance{
				NodeID: a.NodeID.String(), LineID: a.LineID, At: a.At,
			})
		}
		bSessions = append(bSessions, Session{
			ID:        s.ID.String(),
			StartedAt: s.StartedAt,
			EndedAt:   s.EndedAt,
			Status:    string(s.Status),
			LineCount: s.LineCount,
			EndReason: s.EndReason,
			Lines:     bLines,
			Chunks:    chunksBySession[s.ID],
			// Appearances ride the history flag: they are a record of what was SAID,
			// not part of the campaign's setup (#545, #547).
			Appearances: bAppearances,
			Journal:     journalBySession[s.ID],
		})
	}

	return &History{Sessions: bSessions}, nil
}

// exportMaps serializes the campaign's Maps with their Pins nested, optionally
// embedding the image bytes.
//
// The per-map Pin read is an N+1 by construction and that is deliberate: a
// campaign has a handful of Maps, the alternative is a campaign-wide pin read
// plus a client-side group-by, and this way the nesting and the ordering come
// straight from the store's own stable orders.
func exportMaps(ctx context.Context, st ExportStore, campaignID uuid.UUID, withImages bool) ([]Map, error) {
	maps, err := st.ListMaps(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list maps: %w", err)
	}
	if len(maps) == 0 {
		return nil, nil
	}
	out := make([]Map, 0, len(maps))
	for _, m := range maps {
		bm := Map{
			ID:             m.ID.String(),
			Name:           m.Name,
			WidthPx:        m.WidthPx,
			HeightPx:       m.HeightPx,
			GMPrivate:      m.GMPrivate,
			ExternalSource: m.ExternalSource,
			ExternalID:     m.ExternalID,
		}
		if m.ParentMapID.Valid {
			bm.ParentMapID = m.ParentMapID.UUID.String()
		}
		if m.AnchorNodeID.Valid {
			bm.AnchorNodeID = m.AnchorNodeID.UUID.String()
		}
		if withImages {
			data, contentType, err := st.ReadMapImage(ctx, m.BlobKey)
			switch {
			case errors.Is(err, storage.ErrNotFound):
				// A row whose bytes are gone still exports as a Map. Refusing the whole
				// backup because one image went missing would be the worst possible
				// trade: the metadata and every Pin are still recoverable.
			case err != nil:
				return nil, fmt.Errorf("bundle: export: map image %s: %w", m.ID, err)
			default:
				bm.ContentType = contentType
				bm.ImageBase64 = base64.StdEncoding.EncodeToString(data)
			}
		}
		pins, err := st.ListPins(ctx, campaignID, m.ID)
		if err != nil {
			return nil, fmt.Errorf("bundle: export: list pins for map %s: %w", m.ID, err)
		}
		for _, p := range pins {
			bm.Pins = append(bm.Pins, Pin{
				NodeID:         p.NodeID.String(),
				X:              p.X,
				Y:              p.Y,
				LabelOverride:  p.LabelOverride,
				GMPrivate:      p.GMPrivate,
				ExternalSource: p.ExternalSource,
				ExternalID:     p.ExternalID,
			})
		}
		out = append(out, bm)
	}
	return out, nil
}

// exportPlanningThreads serializes the Butler planning chat's threads (#592,
// ADR-0062) with their prose messages nested, in ListPlanningThreads' order and
// seq order respectively. A message carries role+content ONLY — no ids, no
// timestamps: nothing cross-references a thread, and seq is re-derived on
// import by replaying the messages in order.
//
// A planning thread is the GM's prep content, not a record of play, so it
// exports like Boards and does not ride the History flag. Prose only by
// construction — tool-call intermediates are never persisted (ADR-0062), so
// there is nothing secret-shaped here to gate.
//
// The exception is a thread with the open-call mark (ADR-0074): a Planning
// Call open to everyone wrote to it, so it holds what other people said. Such
// a thread is exported only when includeHistory is set, whole and with its
// mark; without the flag it is left out entirely, title included. The gate is
// the thread, not the turn: the GM's own typed turns in a marked thread stay
// behind with it.
//
// The mark that gates a thread, and that is written into the bundle, is read
// AFTER the thread's messages. The reads share no snapshot, and an open call
// can speak in a thread for the first time while the export runs: a mark read
// before the messages would let that thread into a setup export, or let it
// travel unmarked. The call marks the thread before it stores what it heard,
// so every message the export read was preceded by a mark the second listing
// sees. A thread missing from that listing was deleted meanwhile and is left
// out: nothing is left to say whether what was read of it may be exported.
func exportPlanningThreads(ctx context.Context, st ExportStore, campaignID uuid.UUID, includeHistory bool) ([]PlanningThread, error) {
	threads, err := st.ListPlanningThreads(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list planning threads: %w", err)
	}
	type readThread struct {
		id       uuid.UUID
		messages []PlanningMessage
	}
	var read []readThread
	for _, th := range threads {
		// The mark is permanent: a thread that carries it now is not worth
		// reading for an export that leaves it out.
		if th.OpenCallSpeech && !includeHistory {
			continue
		}
		msgs, err := st.ListPlanningMessages(ctx, campaignID, th.ID)
		if err != nil {
			return nil, fmt.Errorf("bundle: export: list planning messages for thread %s: %w", th.ID, err)
		}
		rt := readThread{id: th.ID}
		for _, m := range msgs {
			rt.messages = append(rt.messages, PlanningMessage{Role: m.Role, Content: m.Content})
		}
		read = append(read, rt)
	}
	if len(read) == 0 {
		return nil, nil
	}

	again, err := st.ListPlanningThreads(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: read planning thread marks: %w", err)
	}
	now := make(map[uuid.UUID]storage.PlanningThread, len(again))
	for _, th := range again {
		now[th.ID] = th
	}
	var out []PlanningThread
	for _, rt := range read {
		th, ok := now[rt.id]
		if !ok || (th.OpenCallSpeech && !includeHistory) {
			continue
		}
		out = append(out, PlanningThread{Title: th.Title, OpenCallSpeech: th.OpenCallSpeech, Messages: rt.messages})
	}
	return out, nil
}

// exportScenes serializes the GM's prepared Scenes (ADR-0072). The members
// are Agent ids, which are the bundle's Agent refs.
func exportScenes(ctx context.Context, st ExportStore, campaignID uuid.UUID) ([]Scene, error) {
	scenes, err := st.ListScenes(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list scenes: %w", err)
	}
	if len(scenes) == 0 {
		return nil, nil
	}
	out := make([]Scene, 0, len(scenes))
	for _, s := range scenes {
		bs := Scene{Name: s.Name, Note: s.Note}
		for _, id := range s.AgentIDs {
			bs.AgentIDs = append(bs.AgentIDs, id.String())
		}
		if s.BackdropMapID.Valid {
			bs.BackdropMapID = s.BackdropMapID.UUID.String()
		}
		if s.BackdropNodeID.Valid {
			bs.BackdropNodeID = s.BackdropNodeID.UUID.String()
		}
		out = append(out, bs)
	}
	return out, nil
}

// exportBoards serializes the GM's session prep boards (#543).
func exportBoards(ctx context.Context, st ExportStore, campaignID uuid.UUID) ([]Board, error) {
	boards, err := st.ListBoards(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("bundle: export: list boards: %w", err)
	}
	if len(boards) == 0 {
		return nil, nil
	}
	out := make([]Board, 0, len(boards))
	for _, b := range boards {
		bb := Board{Name: b.Name}
		for _, id := range b.NodeIDs {
			bb.NodeIDs = append(bb.NodeIDs, id.String())
		}
		out = append(out, bb)
	}
	return out, nil
}
