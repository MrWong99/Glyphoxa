package rpc

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Server-side page-size defaults and upper bounds for paginated read RPCs (#831).
const (
	defaultSessionsPageSize         = 50
	maxSessionsPageSize             = 200
	defaultNodesPageSize            = 100
	maxNodesPageSize                = 500
	defaultPlanningMessagesPageSize = 100
	maxPlanningMessagesPageSize     = 500
	defaultProposalsPageSize        = 100
	maxProposalsPageSize            = 500
	defaultGraphPageSize            = 500
	maxGraphPageSize                = 1000

	// Valid Postgres timestamptz bounds for cursor timestamps (1970-01-01 to 9999-12-31 UTC).
	minCursorUnixMicro int64 = 0
	maxCursorUnixMicro int64 = 253402300799999999
)

// clampPageSize validates a request's page_size and returns the effective
// server-side page size in [1, maxSize]. Negative values are InvalidArgument.
func clampPageSize(raw int32, defaultSize, maxSize int) (int, error) {
	if raw < 0 {
		return 0, connect.NewError(connect.CodeInvalidArgument, errors.New("page_size must not be negative"))
	}
	if raw == 0 {
		return defaultSize, nil
	}
	if int(raw) > maxSize {
		return maxSize, nil
	}
	return int(raw), nil
}

// encodeTimeIDCursor encodes a (timestamp, uuid) keyset cursor in base64url
// with microsecond precision matching Postgres timestamptz.
func encodeTimeIDCursor(at time.Time, id uuid.UUID) string {
	raw := fmt.Sprintf("v1:%d:%s", at.UTC().UnixMicro(), id.String())
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeTimeIDCursor(tok string) (time.Time, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(tok))
	if err != nil {
		return time.Time{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	parts := strings.Split(string(b), ":")
	if len(parts) != 3 || parts[0] != "v1" {
		return time.Time{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	us, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || us < minCursorUnixMicro || us > maxCursorUnixMicro {
		return time.Time{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	id, err := uuid.Parse(parts[2])
	if err != nil || id == uuid.Nil {
		return time.Time{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	return time.UnixMicro(us).UTC(), id, nil
}

type nodeCursorPayload struct {
	V    int    `json:"v"`
	Type string `json:"t"`
	Name string `json:"n"`
	ID   string `json:"i"`
}

func validKGNodeType(t storage.KGNodeType) bool {
	switch t {
	case storage.KGNodeCharacter,
		storage.KGNodeNPC,
		storage.KGNodeLocation,
		storage.KGNodeFaction,
		storage.KGNodeItem,
		storage.KGNodePlotThread,
		storage.KGNodeNote:
		return true
	default:
		return false
	}
}

// encodeNodeCursor encodes a (node_type, name, id) keyset cursor for
// (node_type, lower(name), id) display order.
func encodeNodeCursor(t storage.KGNodeType, name string, id uuid.UUID) string {
	b, err := json.Marshal(nodeCursorPayload{V: 1, Type: string(t), Name: name, ID: id.String()})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeNodeCursor(tok string) (storage.KGNodeType, string, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(tok))
	if err != nil {
		return "", "", uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	var p nodeCursorPayload
	if err := json.Unmarshal(b, &p); err != nil || p.V != 1 {
		return "", "", uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	nt := storage.KGNodeType(p.Type)
	if !validKGNodeType(nt) {
		return "", "", uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	id, err := uuid.Parse(p.ID)
	if err != nil || id == uuid.Nil {
		return "", "", uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	return nt, p.Name, id, nil
}

// encodeSeqCursor encodes a PlanningMessage seq cursor (load messages strictly older than beforeSeq).
func encodeSeqCursor(beforeSeq int64) string {
	raw := fmt.Sprintf("v1:%d", beforeSeq)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeSeqCursor(tok string) (int64, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(tok))
	if err != nil {
		return 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	parts := strings.Split(string(b), ":")
	if len(parts) != 2 || parts[0] != "v1" {
		return 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	seq, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || seq <= 0 {
		return 0, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
	}
	return seq, nil
}
