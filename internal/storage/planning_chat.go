package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Planning thread persistence (#592, ADR-0062): the Butler planning chat's
// per-Campaign threads and their prose messages. Threads are full data
// citizens from day one — they cascade with the campaign delete (the 00053
// FKs) and join the Campaign Bundle — so nothing here needs a sweep. Tool-call
// intermediates are deliberately not persisted: the thread is the prose
// conversation; world knowledge re-arrives through the tool belt.

// PlanningThread is one persisted Butler planning chat conversation.
type PlanningThread struct {
	ID         uuid.UUID
	CampaignID uuid.UUID
	// Title is the thread's display name; auto-filled from the first user
	// message when the GM did not name it.
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time
	// CreatedBy is the user who started the thread (ADR-0065). Unset for a
	// thread from before the column, or one a Campaign Bundle import created:
	// those belong to the GM and no Campaign Guest ever sees them.
	CreatedBy uuid.NullUUID
	// OpenCallSpeech is the open-call mark (ADR-0074): a Planning Call that was
	// open to everyone in the channel has written to this thread, so it may hold
	// what other people said. Set once by [Store.MarkPlanningThreadOpenCall] and
	// never cleared; a marked thread is exported in the Campaign Bundle only
	// together with the session history.
	OpenCallSpeech bool
}

// PlanningMessage is one prose turn of a planning thread. Role is the two-value
// chat vocabulary ('user' / 'assistant'); Seq is the thread-local order the
// exchange loop appends under.
type PlanningMessage struct {
	ID         uuid.UUID
	ThreadID   uuid.UUID
	CampaignID uuid.UUID
	Seq        int64
	Role       string
	Content    string
	CreatedAt  time.Time
}

// The two planning message roles. The CHECK constraint in 00053 mirrors them.
const (
	PlanningRoleUser      = "user"
	PlanningRoleAssistant = "assistant"
)

const planningThreadColumns = `
	id, campaign_id, title, created_at, updated_at, created_by, open_call_speech`

func scanPlanningThread(row pgx.Row) (PlanningThread, error) {
	var t PlanningThread
	err := row.Scan(&t.ID, &t.CampaignID, &t.Title, &t.CreatedAt, &t.UpdatedAt, &t.CreatedBy, &t.OpenCallSpeech)
	return t, err
}

// The four *By variants below are the creator-scoped twins of the thread
// reads and writes (ADR-0065): a Campaign Guest with planning.use works in
// threads of their own and must never see, rename or delete anyone else's —
// the GM's, or another guest's. A thread whose created_by is NULL matches no
// creator, so it stays the GM's. Like the campaign scope, a miss is ErrNotFound:
// the caller cannot tell "not yours" from "does not exist".

// CreatePlanningThreadBy is [Store.CreatePlanningThread] recording who started
// the thread.
func (s *Store) CreatePlanningThreadBy(ctx context.Context, campaignID uuid.UUID, title string, createdBy uuid.UUID) (PlanningThread, error) {
	row := s.db.QueryRow(ctx,
		`INSERT INTO planning_thread (campaign_id, title, created_by)
		 VALUES ($1, $2, $3)
		 RETURNING `+planningThreadColumns,
		campaignID, title, createdBy)
	t, err := scanPlanningThread(row)
	if err != nil {
		return PlanningThread{}, fmt.Errorf("storage: create planning thread: %w", err)
	}
	return t, nil
}

// GetPlanningThreadBy loads a thread only if createdBy started it.
func (s *Store) GetPlanningThreadBy(ctx context.Context, campaignID, id, createdBy uuid.UUID) (PlanningThread, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+planningThreadColumns+`
		   FROM planning_thread
		  WHERE id = $1 AND campaign_id = $2 AND created_by = $3`, id, campaignID, createdBy)
	t, err := scanPlanningThread(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanningThread{}, ErrNotFound
	}
	if err != nil {
		return PlanningThread{}, fmt.Errorf("storage: get planning thread %s: %w", id, err)
	}
	return t, nil
}

// ListPlanningThreadsBy lists the Campaign's threads createdBy started, most
// recently active first.
func (s *Store) ListPlanningThreadsBy(ctx context.Context, campaignID, createdBy uuid.UUID) ([]PlanningThread, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+planningThreadColumns+`
		   FROM planning_thread
		  WHERE campaign_id = $1 AND created_by = $2
		  ORDER BY updated_at DESC, id`, campaignID, createdBy)
	if err != nil {
		return nil, fmt.Errorf("storage: list planning threads for %s: %w", campaignID, err)
	}
	defer rows.Close()

	var out []PlanningThread
	for rows.Next() {
		t, err := scanPlanningThread(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan planning thread: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list planning threads for %s: %w", campaignID, err)
	}
	return out, nil
}

// RenamePlanningThreadBy renames a thread only if createdBy started it.
func (s *Store) RenamePlanningThreadBy(ctx context.Context, campaignID, id, createdBy uuid.UUID, title string) (PlanningThread, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE planning_thread SET title = $3, updated_at = now()
		  WHERE id = $1 AND campaign_id = $2 AND created_by = $4
		 RETURNING `+planningThreadColumns,
		id, campaignID, title, createdBy)
	t, err := scanPlanningThread(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanningThread{}, ErrNotFound
	}
	if err != nil {
		return PlanningThread{}, fmt.Errorf("storage: rename planning thread %s: %w", id, err)
	}
	return t, nil
}

// DeletePlanningThreadBy deletes a thread only if createdBy started it.
func (s *Store) DeletePlanningThreadBy(ctx context.Context, campaignID, id, createdBy uuid.UUID) error {
	tag, err := s.db.Exec(ctx,
		`DELETE FROM planning_thread WHERE id = $1 AND campaign_id = $2 AND created_by = $3`,
		id, campaignID, createdBy)
	if err != nil {
		return fmt.Errorf("storage: delete planning thread %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CreatePlanningThread inserts a thread for the campaign and returns it. title
// may be empty — the first exchange auto-fills it.
func (s *Store) CreatePlanningThread(ctx context.Context, campaignID uuid.UUID, title string) (PlanningThread, error) {
	row := s.db.QueryRow(ctx,
		`INSERT INTO planning_thread (campaign_id, title)
		 VALUES ($1, $2)
		 RETURNING `+planningThreadColumns,
		campaignID, title)
	t, err := scanPlanningThread(row)
	if err != nil {
		return PlanningThread{}, fmt.Errorf("storage: create planning thread: %w", err)
	}
	return t, nil
}

// GetPlanningThread loads one thread scoped to its campaign; a thread in
// another campaign yields ErrNotFound, never a permission error.
func (s *Store) GetPlanningThread(ctx context.Context, campaignID, id uuid.UUID) (PlanningThread, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+planningThreadColumns+`
		   FROM planning_thread
		  WHERE id = $1 AND campaign_id = $2`, id, campaignID)
	t, err := scanPlanningThread(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanningThread{}, ErrNotFound
	}
	if err != nil {
		return PlanningThread{}, fmt.Errorf("storage: get planning thread %s: %w", id, err)
	}
	return t, nil
}

// ListPlanningThreads returns the campaign's threads, most recently touched
// first (an exchange bumps updated_at), id tie-broken for a stable order.
func (s *Store) ListPlanningThreads(ctx context.Context, campaignID uuid.UUID) ([]PlanningThread, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+planningThreadColumns+`
		   FROM planning_thread
		  WHERE campaign_id = $1
		  ORDER BY updated_at DESC, id`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list planning threads for %s: %w", campaignID, err)
	}
	defer rows.Close()

	var out []PlanningThread
	for rows.Next() {
		t, err := scanPlanningThread(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan planning thread: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list planning threads for %s: %w", campaignID, err)
	}
	return out, nil
}

// RenamePlanningThread sets a thread's title and returns the updated row. A
// thread outside the campaign yields ErrNotFound.
func (s *Store) RenamePlanningThread(ctx context.Context, campaignID, id uuid.UUID, title string) (PlanningThread, error) {
	row := s.db.QueryRow(ctx,
		`UPDATE planning_thread SET title = $3, updated_at = now()
		  WHERE id = $1 AND campaign_id = $2
		 RETURNING `+planningThreadColumns,
		id, campaignID, title)
	t, err := scanPlanningThread(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return PlanningThread{}, ErrNotFound
	}
	if err != nil {
		return PlanningThread{}, fmt.Errorf("storage: rename planning thread %s: %w", id, err)
	}
	return t, nil
}

// DeletePlanningThread removes a thread and (via the composite FK cascade) its
// messages. A thread outside the campaign yields ErrNotFound.
func (s *Store) DeletePlanningThread(ctx context.Context, campaignID, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx,
		`DELETE FROM planning_thread WHERE id = $1 AND campaign_id = $2`, id, campaignID)
	if err != nil {
		return fmt.Errorf("storage: delete planning thread %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkPlanningThreadOpenCall sets the open-call mark of a thread (ADR-0074):
// from now on it counts as holding other people's speech. Idempotent, and a
// thread that is already marked is not written at all. updated_at is left
// alone, so the mark never moves a thread in the list. There is no way to
// clear the mark. A thread outside the campaign yields ErrNotFound.
func (s *Store) MarkPlanningThreadOpenCall(ctx context.Context, campaignID, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE planning_thread SET open_call_speech = true
		  WHERE id = $1 AND campaign_id = $2 AND NOT open_call_speech`, id, campaignID)
	if err != nil {
		return fmt.Errorf("storage: mark planning thread %s: %w", id, err)
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	// Nothing written: the thread is already marked, or it is not there.
	var one int
	err = s.db.QueryRow(ctx,
		`SELECT 1 FROM planning_thread WHERE id = $1 AND campaign_id = $2`, id, campaignID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: mark planning thread %s: %w", id, err)
	}
	return nil
}

const planningMessageColumns = `
	id, thread_id, campaign_id, seq, role, content, created_at`

func scanPlanningMessage(row pgx.Row) (PlanningMessage, error) {
	var m PlanningMessage
	err := row.Scan(&m.ID, &m.ThreadID, &m.CampaignID, &m.Seq, &m.Role, &m.Content, &m.CreatedAt)
	return m, err
}

// ListPlanningMessages returns a thread's messages in seq order. The thread's
// existence is not checked here — an unknown thread yields an empty slice; the
// caller resolves the thread first (GetPlanningThread) when it matters.
func (s *Store) ListPlanningMessages(ctx context.Context, campaignID, threadID uuid.UUID) ([]PlanningMessage, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+planningMessageColumns+`
		   FROM planning_message
		  WHERE thread_id = $1 AND campaign_id = $2
		  ORDER BY seq`, threadID, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list planning messages for %s: %w", threadID, err)
	}
	defer rows.Close()

	var out []PlanningMessage
	for rows.Next() {
		m, err := scanPlanningMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan planning message: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list planning messages for %s: %w", threadID, err)
	}
	return out, nil
}

// MaxPlanningMessagePageLimit is the defensive upper bound on rows returned by
// [Store.ListPlanningMessagesPage] (covers RPC max page_size 500 + 1 lookahead).
const MaxPlanningMessagePageLimit = 501

// PlanningMessagePage narrows [Store.ListPlanningMessagesPage]: when BeforeSeq
// is <= 0 it loads the latest Limit messages; when BeforeSeq > 0 it loads up
// to Limit messages strictly older than BeforeSeq. Results are always returned
// in chronological seq ASC order.
type PlanningMessagePage struct {
	BeforeSeq int64
	Limit     int
}

// ListPlanningMessagesPage returns one keyset window of a thread's messages in
// seq ASC order. Page 1 (BeforeSeq <= 0) returns the latest messages; setting
// BeforeSeq to the earliest seen seq walks backwards through older history.
func (s *Store) ListPlanningMessagesPage(ctx context.Context, campaignID, threadID uuid.UUID, p PlanningMessagePage) ([]PlanningMessage, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > MaxPlanningMessagePageLimit {
		limit = MaxPlanningMessagePageLimit
	}
	rows, err := s.db.Query(ctx,
		`SELECT `+planningMessageColumns+`
		   FROM planning_message
		  WHERE thread_id = $1 AND campaign_id = $2
		    AND ($3 <= 0 OR seq < $3)
		  ORDER BY seq DESC
		  LIMIT $4`, threadID, campaignID, p.BeforeSeq, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list planning messages page for %s: %w", threadID, err)
	}
	defer rows.Close()

	var out []PlanningMessage
	for rows.Next() {
		m, err := scanPlanningMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan planning message: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list planning messages page for %s: %w", threadID, err)
	}
	slices.Reverse(out)
	return out, nil
}

// AppendPlanningMessage appends one prose turn at the thread's next seq and
// bumps the thread's updated_at (the thread list orders by it). The thread row
// is locked (FOR UPDATE) inside the transaction first, which both yields a
// clean ErrNotFound for an unknown/foreign thread — BEFORE the seq computation
// can trip the UNIQUE (thread_id, seq) index on a cross-campaign probe — and
// serializes concurrent appends to the same thread so max+1 never collides.
func (s *Store) AppendPlanningMessage(ctx context.Context, campaignID, threadID uuid.UUID, role, content string) (PlanningMessage, error) {
	var m PlanningMessage
	err := s.InTx(ctx, func(tx *Store) error {
		var one int
		err := tx.db.QueryRow(ctx,
			`SELECT 1 FROM planning_thread WHERE id = $1 AND campaign_id = $2 FOR UPDATE`,
			threadID, campaignID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		row := tx.db.QueryRow(ctx,
			`INSERT INTO planning_message (thread_id, campaign_id, seq, role, content)
			 VALUES ($1, $2,
			         (SELECT COALESCE(MAX(seq), 0) + 1 FROM planning_message
			           WHERE thread_id = $1),
			         $3, $4)
			 RETURNING `+planningMessageColumns,
			threadID, campaignID, role, content)
		if m, err = scanPlanningMessage(row); err != nil {
			return err
		}
		_, err = tx.db.Exec(ctx,
			`UPDATE planning_thread SET updated_at = now()
			  WHERE id = $1 AND campaign_id = $2`, threadID, campaignID)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return PlanningMessage{}, ErrNotFound
	}
	if err != nil {
		return PlanningMessage{}, fmt.Errorf("storage: append planning message: %w", err)
	}
	return m, nil
}
