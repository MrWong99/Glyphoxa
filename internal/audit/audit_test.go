package audit_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/audit"
	"github.com/MrWong99/Glyphoxa/internal/storage"
)

// Targets copies identifiers only — never the payload around them.
func TestTargets_IdentifiersOnly(t *testing.T) {
	t.Parallel()
	got := audit.Targets(&managementv1.UpdateBoardRequest{
		Id:      "board-1",
		Name:    "Secret plot twists",
		NodeIds: []string{"n1", "n2"},
	})
	want := map[string]string{"id": "board-1", "node_ids": "n1,n2"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Targets = %v, want %v", got, want)
	}
}

// One level of nesting is followed, with a dotted key.
func TestTargets_Nested(t *testing.T) {
	t.Parallel()
	got := audit.Targets(&managementv1.CreateBoardResponse{Board: &managementv1.Board{Id: "b-9", Name: "Villains"}})
	if got["board.id"] != "b-9" || len(got) != 1 {
		t.Fatalf("Targets = %v, want only board.id", got)
	}
}

// Long id lists are cut, and a request with no identifiers yields nil.
func TestTargets_Bounds(t *testing.T) {
	t.Parallel()
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("id%d", i)
	}
	got := audit.Targets(&managementv1.UpdateBoardRequest{NodeIds: ids})
	if n := strings.Count(got["node_ids"], ","); n != 10 || !strings.HasSuffix(got["node_ids"], "…") {
		t.Errorf("node_ids = %q, want 10 ids and an ellipsis", got["node_ids"])
	}
	if got := audit.Targets(&managementv1.CreateBoardRequest{Name: "x"}); got != nil {
		t.Errorf("Targets without ids = %v, want nil", got)
	}
	if got := audit.Targets("not a proto"); got != nil {
		t.Errorf("Targets(non-proto) = %v, want nil", got)
	}
}

type fakeStore struct {
	got []storage.AuditEvent
	err error
}

func (f *fakeStore) AppendAuditEvent(ctx context.Context, e storage.AuditEvent) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f.got = append(f.got, e)
	return f.err
}

// Record writes the row even when the request's context is already gone —
// the handler has answered by then — and always emits the log line.
func TestRecorder_DetachedFromRequestCancellation(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	st := &fakeStore{}
	r := audit.NewRecorder(st, slog.New(slog.NewJSONHandler(&buf, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Record(ctx, storage.AuditEvent{Source: "web", Action: "/x/Delete", Outcome: "ok", ActorDiscordID: "42"})
	if len(st.got) != 1 {
		t.Fatalf("rows = %d, want 1 despite the cancelled request context", len(st.got))
	}
	if !strings.Contains(buf.String(), `"msg":"audit"`) || !strings.Contains(buf.String(), `"actor_discord_id":"42"`) {
		t.Errorf("log = %s, want an audit line naming the actor", buf.String())
	}
}

// A failed write is logged, not propagated.
func TestRecorder_WriteFailureIsLogged(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	r := audit.NewRecorder(&fakeStore{err: errors.New("db down")}, slog.New(slog.NewJSONHandler(&buf, nil)))
	r.Record(context.Background(), storage.AuditEvent{Source: "web", Action: "/x/Delete", Outcome: "ok"})
	if !strings.Contains(buf.String(), "audit: append failed") {
		t.Errorf("log = %s, want the append failure", buf.String())
	}
}

// A NUL (or other control character) in an id field must not reach the
// trail: Postgres refuses it in jsonb, which would let the caller make the
// insert fail and so opt out of being recorded.
func TestTargets_StripsControlCharacters(t *testing.T) {
	t.Parallel()
	got := audit.Targets(&managementv1.UpdateBoardRequest{Id: "b\x00-1\n", NodeIds: []string{"\x00", "n\x072"}})
	if got["id"] != "b-1" || got["node_ids"] != ",n2" {
		t.Fatalf("Targets = %q, want control characters stripped", got)
	}
}
