package rpc

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/auth"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// maxDetachChunkIDs caps how many Transcript Chunk UUIDs one DetachAgentMemory
// request may name in chunk-list mode (#902). Matches the proto Field Cap
// max_items on DetachAgentMemoryRequest.chunk_ids.
const maxDetachChunkIDs = 500

// agentMemory is the Campaign-screen NPC Memory Detachment feature module
// (#902): inspect which Transcript Chunks are currently linked to an Agent
// (grouped by Voice Session) and detach the Agent from specific chunks, an
// entire Voice Session, or all chunks in the Campaign without deleting or
// altering the underlying transcripts.
//
// ListAgentMemory is a read (NO_SIDE_EFFECTS); DetachAgentMemory is
// state-changing (audited + CSRF-protected). Both are strictly GM-only via the
// guest gate.
type agentMemory struct {
	store  agentMemoryStore
	active *activeCampaignSource
}

// agentMemoryStore is the narrow storage slice agentMemory consumes (#902);
// *storage.Store satisfies it structurally.
type agentMemoryStore interface {
	GetAgent(ctx context.Context, id uuid.UUID) (storage.Agent, error)
	ListAgentMemoryChunks(ctx context.Context, campaignID, agentID uuid.UUID) ([]storage.AgentMemoryChunk, error)
	DetachAgentFromChunks(ctx context.Context, campaignID, agentID uuid.UUID, chunkIDs []uuid.UUID) (int64, error)
	DetachAgentFromSession(ctx context.Context, campaignID, agentID, voiceSessionID uuid.UUID) (int64, error)
	DetachAgentAllMemory(ctx context.Context, campaignID, agentID uuid.UUID) (int64, error)
}

// ListAgentMemory returns the Transcript Chunks currently linked to one Agent
// (Butler or Character NPC) in the resolved Campaign, grouped by Voice Session
// newest-first (#902). An unparsable or nil agent_id is CodeInvalidArgument; a
// missing or cross-campaign Agent is CodeNotFound.
func (s *agentMemory) ListAgentMemory(
	ctx context.Context,
	req *connect.Request[managementv1.ListAgentMemoryRequest],
) (*connect.Response[managementv1.ListAgentMemoryResponse], error) {
	agentID, err := uuid.Parse(req.Msg.GetAgentId())
	if err != nil || agentID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid agent id"))
	}

	c, err := s.active.campaignFor(ctx, "ListAgentMemory", "agent_id", agentID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireAgentInCampaign(ctx, c.ID, agentID); err != nil {
		return nil, err
	}

	rows, err := s.store.ListAgentMemoryChunks(ctx, c.ID, agentID)
	if err != nil {
		return nil, internalErr(s.active.logger(), "ListAgentMemory: list chunks failed", err, "campaign_id", c.ID, "agent_id", agentID)
	}

	type sessionGroup struct {
		id      uuid.UUID
		sortAt  time.Time
		session *managementv1.AgentMemorySession
	}
	bySession := make(map[uuid.UUID]*sessionGroup)
	groups := make([]*sessionGroup, 0)

	for _, r := range rows {
		g, ok := bySession[r.VoiceSessionID]
		if !ok {
			sess := &managementv1.AgentMemorySession{
				Status: string(r.SessionStatus),
			}
			if r.VoiceSessionID != uuid.Nil {
				sess.VoiceSessionId = r.VoiceSessionID.String()
			}
			sortAt := r.SessionStartedAt
			if !r.SessionStartedAt.IsZero() {
				sess.StartedAt = timestamppb.New(r.SessionStartedAt)
			} else {
				sortAt = r.StartedAt
			}
			if r.SessionEndedAt != nil {
				sess.EndedAt = timestamppb.New(*r.SessionEndedAt)
			}
			g = &sessionGroup{id: r.VoiceSessionID, sortAt: sortAt, session: sess}
			bySession[r.VoiceSessionID] = g
			groups = append(groups, g)
		} else if g.session.StartedAt == nil && r.StartedAt.After(g.sortAt) {
			g.sortAt = r.StartedAt
		}
		g.session.Chunks = append(g.session.Chunks, &managementv1.AgentMemoryChunk{
			Id:        r.ID.String(),
			StartedAt: timestamppb.New(r.StartedAt),
			Content:   r.Content,
		})
	}

	slices.SortFunc(groups, func(a, b *sessionGroup) int {
		if c := b.sortAt.Compare(a.sortAt); c != 0 {
			return c
		}
		return cmp.Compare(b.id.String(), a.id.String())
	})

	sessions := make([]*managementv1.AgentMemorySession, len(groups))
	for i, g := range groups {
		g.session.ChunkCount = int32(len(g.session.Chunks))
		sessions[i] = g.session
	}

	return connect.NewResponse(&managementv1.ListAgentMemoryResponse{
		TotalChunkCount: int32(len(rows)),
		SessionCount:    int32(len(sessions)),
		Sessions:        sessions,
	}), nil
}

// DetachAgentMemory detaches an Agent from selected Transcript Chunks, all
// chunks of one Voice Session, or every linked chunk in the Campaign without
// deleting transcripts (#902). Exactly one mode must be set: non-empty
// chunk_ids, non-empty voice_session_id, or detach_all=true.
func (s *agentMemory) DetachAgentMemory(
	ctx context.Context,
	req *connect.Request[managementv1.DetachAgentMemoryRequest],
) (*connect.Response[managementv1.DetachAgentMemoryResponse], error) {
	m := req.Msg
	agentID, err := uuid.Parse(m.GetAgentId())
	if err != nil || agentID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid agent id"))
	}

	rawChunks := m.GetChunkIds()
	rawSession := m.GetVoiceSessionId()
	detachAll := m.GetDetachAll()

	hasChunks := len(rawChunks) > 0
	hasSession := rawSession != ""
	modeCount := 0
	if hasChunks {
		modeCount++
	}
	if hasSession {
		modeCount++
	}
	if detachAll {
		modeCount++
	}
	if modeCount == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("one detach mode is required: chunk_ids, voice_session_id, or detach_all"))
	}
	if modeCount > 1 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("only one detach mode may be specified at a time"))
	}

	var (
		chunkIDs       []uuid.UUID
		voiceSessionID uuid.UUID
	)
	if hasChunks {
		if len(rawChunks) > maxDetachChunkIDs {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("too many chunk ids"))
		}
		seen := make(map[uuid.UUID]struct{}, len(rawChunks))
		chunkIDs = make([]uuid.UUID, 0, len(rawChunks))
		for _, raw := range rawChunks {
			id, perr := uuid.Parse(raw)
			if perr != nil || id == uuid.Nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid chunk id"))
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			chunkIDs = append(chunkIDs, id)
		}
	}
	if hasSession {
		id, perr := uuid.Parse(rawSession)
		if perr != nil || id == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid voice session id"))
		}
		voiceSessionID = id
	}

	c, err := s.active.campaignFor(ctx, "DetachAgentMemory", "agent_id", agentID)
	if err != nil {
		return nil, err
	}
	if _, err := s.requireAgentInCampaign(ctx, c.ID, agentID); err != nil {
		return nil, err
	}

	var (
		detached int64
		mode     string
	)
	switch {
	case hasChunks:
		mode = "chunks"
		detached, err = s.store.DetachAgentFromChunks(ctx, c.ID, agentID, chunkIDs)
	case hasSession:
		mode = "session"
		detached, err = s.store.DetachAgentFromSession(ctx, c.ID, agentID, voiceSessionID)
	case detachAll:
		mode = "all"
		detached, err = s.store.DetachAgentAllMemory(ctx, c.ID, agentID)
	}
	if err != nil {
		return nil, internalErr(s.active.logger(), "DetachAgentMemory: detach failed", err, "campaign_id", c.ID, "agent_id", agentID, "mode", mode)
	}

	auth.NoteAuditTarget(ctx, "detach_mode", mode)
	auth.NoteAuditTarget(ctx, "detached_count", strconv.FormatInt(detached, 10))
	return connect.NewResponse(&managementv1.DetachAgentMemoryResponse{
		DetachedCount: int32(detached),
	}), nil
}

// requireAgentInCampaign returns an Agent only if it exists AND belongs to
// campaignID, otherwise CodeNotFound (never leaking cross-campaign existence).
func (s *agentMemory) requireAgentInCampaign(ctx context.Context, campaignID, agentID uuid.UUID) (storage.Agent, error) {
	a, err := s.store.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return storage.Agent{}, connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
		}
		return storage.Agent{}, internalErr(s.active.logger(), "agent memory: agent lookup failed", err, "agent_id", agentID)
	}
	if a.CampaignID != campaignID {
		return storage.Agent{}, connect.NewError(connect.CodeNotFound, errors.New("agent not found"))
	}
	return a, nil
}
