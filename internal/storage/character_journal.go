package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Session Journal persistence (ADR-0066): one Journal Entry per (Character,
// Voice Session) — where the Character was, what they wanted, what they last
// did — written by the off-session journal job from that player's own speech.
// A Journal Entry is NOT canon and not a Knowledge Graph row: nothing here
// touches kg_node. What the job thinks belongs in the wiki it files as a
// Knowledge Proposal for the GM, tagged with the Character it is about.
//
// Each row snapshots the discord_user_id whose speech it came from. Reads for a
// player filter on it, so a Character rebound to someone else does not show the
// new player what the previous one said and wanted.

// CharacterJournalEntry is one persisted Journal Entry.
type CharacterJournalEntry struct {
	ID, CampaignID, CharacterID, VoiceSessionID uuid.UUID
	// DiscordUserID is the player whose speech the entry was written from.
	DiscordUserID string
	// SessionStartedAt is the Voice Session's start, joined from voice_sessions.
	SessionStartedAt       time.Time
	WasAt, Wanted, LastDid string
	CreatedAt              time.Time
}

// Empty reports whether the entry carries no text at all. Such a row is still
// stored — it is the marker that the session was processed, so a retried job
// does not pay for it twice — but the lists a person reads leave it out.
func (e CharacterJournalEntry) Empty() bool {
	return e.WasAt == "" && e.Wanted == "" && e.LastDid == ""
}

// NewCharacterJournal is the input to RecordCharacterJournal.
type NewCharacterJournal struct {
	CampaignID, CharacterID, VoiceSessionID uuid.UUID
	DiscordUserID                           string
	WasAt, Wanted, LastDid                  string
	// CreatedAt is stored as given; zero means now() (the Campaign Bundle import
	// sets it to keep the original time).
	CreatedAt time.Time
}

// JournalProposal is one Knowledge Proposal the journal job files alongside an
// entry: the authoring Agent (the Butler) and the raw proposed-write jsonb.
type JournalProposal struct {
	AuthoringAgentID uuid.UUID
	ProposedWrite    []byte
}

const characterJournalSelect = `
	SELECT j.id, j.campaign_id, j.character_id, j.voice_session_id, j.discord_user_id,
	       vs.started_at, j.was_at, j.wanted, j.last_did, j.created_at
	  FROM character_journal j
	  JOIN voice_sessions vs ON vs.id = j.voice_session_id`

func scanCharacterJournal(row pgx.Row) (CharacterJournalEntry, error) {
	var e CharacterJournalEntry
	err := row.Scan(
		&e.ID, &e.CampaignID, &e.CharacterID, &e.VoiceSessionID, &e.DiscordUserID,
		&e.SessionStartedAt, &e.WasAt, &e.Wanted, &e.LastDid, &e.CreatedAt,
	)
	return e, err
}

// CharacterJournalExists reports whether the (Character, Voice Session) pair
// already has an entry — the job's cheap pre-check before it spends on a model
// call. [Store.RecordCharacterJournal] is the authoritative guard.
func (s *Store) CharacterJournalExists(ctx context.Context, campaignID, characterID, sessionID uuid.UUID) (bool, error) {
	var exists bool
	if err := s.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM character_journal
		                 WHERE campaign_id = $1 AND character_id = $2 AND voice_session_id = $3)`,
		campaignID, characterID, sessionID).Scan(&exists); err != nil {
		return false, fmt.Errorf("storage: character journal exists (%s, %s): %w", characterID, sessionID, err)
	}
	return exists, nil
}

// RecordCharacterJournal stores the entry for a (Character, Voice Session) and
// files its proposals, in ONE transaction. It is the job's idempotency point:
// when the pair already has an entry nothing is written — not the entry and not
// the proposals — and inserted is false. So a retried job never duplicates what
// the GM has to review. The composite foreign keys refuse a Character and a
// session of different Campaigns.
func (s *Store) RecordCharacterJournal(ctx context.Context, n NewCharacterJournal, proposals []JournalProposal) (inserted bool, err error) {
	var createdAt *time.Time
	if !n.CreatedAt.IsZero() {
		createdAt = &n.CreatedAt
	}
	err = s.InTx(ctx, func(tx *Store) error {
		var id uuid.UUID
		err := tx.db.QueryRow(ctx,
			`INSERT INTO character_journal
			     (campaign_id, character_id, voice_session_id, discord_user_id, was_at, wanted, last_did, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, COALESCE($8, now()))
			 ON CONFLICT (character_id, voice_session_id) DO NOTHING
			 RETURNING id`,
			n.CampaignID, n.CharacterID, n.VoiceSessionID, n.DiscordUserID,
			n.WasAt, n.Wanted, n.LastDid, createdAt).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: record character journal (%s, %s): %w", n.CharacterID, n.VoiceSessionID, err)
		}
		for _, p := range proposals {
			if _, err := tx.db.Exec(ctx,
				`INSERT INTO knowledge_proposal (campaign_id, authoring_agent_id, proposed_write, journal_character_id)
				 VALUES ($1, $2, $3, $4)`,
				n.CampaignID, p.AuthoringAgentID, p.ProposedWrite, n.CharacterID); err != nil {
				return fmt.Errorf("storage: record character journal: file proposal: %w", err)
			}
		}
		inserted = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}

// ListCharacterJournal returns a Character's Journal Entries, newest session
// first, at most limit of them. All-empty rows are left out. A non-empty
// discordUserID keeps only the entries written from THAT player's speech (the
// own-character read); "" returns every snapshot (the GM's read).
func (s *Store) ListCharacterJournal(ctx context.Context, campaignID, characterID uuid.UUID, discordUserID string, limit int) ([]CharacterJournalEntry, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("storage: list character journal: limit must be > 0, got %d", limit)
	}
	rows, err := s.db.Query(ctx,
		characterJournalSelect+`
		 WHERE j.campaign_id = $1 AND j.character_id = $2
		   AND ($3 = '' OR j.discord_user_id = $3)
		   AND (j.was_at <> '' OR j.wanted <> '' OR j.last_did <> '')
		 ORDER BY vs.started_at DESC, j.created_at DESC, j.id
		 LIMIT $4`, campaignID, characterID, discordUserID, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list journal of character %s: %w", characterID, err)
	}
	return collectCharacterJournal(rows)
}

// CharacterJournalFiledAt returns when the Journal Entries written from one
// player's speech for a Character were recorded, newest first, at most limit of
// them. Unlike [Store.ListCharacterJournal] it INCLUDES the all-empty rows: the
// journal job matches a pending proposal to the entry it was filed with by this
// time, and that entry may carry no text (the model gave facts only) or have
// been deleted, which blanks it. It returns times and nothing a person reads.
func (s *Store) CharacterJournalFiledAt(ctx context.Context, campaignID, characterID uuid.UUID, discordUserID string, limit int) ([]time.Time, error) {
	if limit <= 0 {
		return nil, fmt.Errorf("storage: character journal filed at: limit must be > 0, got %d", limit)
	}
	rows, err := s.db.Query(ctx,
		`SELECT created_at FROM character_journal
		  WHERE campaign_id = $1 AND character_id = $2 AND discord_user_id = $3
		  ORDER BY created_at DESC, id
		  LIMIT $4`, campaignID, characterID, discordUserID, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: journal filing times of character %s: %w", characterID, err)
	}
	at, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return nil, fmt.Errorf("storage: journal filing times of character %s: %w", characterID, err)
	}
	return at, nil
}

// ListCampaignJournal returns every Journal Entry of a Campaign, oldest session
// first, INCLUDING the all-empty rows — the deterministic read the Campaign
// Bundle exporter serialises.
func (s *Store) ListCampaignJournal(ctx context.Context, campaignID uuid.UUID) ([]CharacterJournalEntry, error) {
	rows, err := s.db.Query(ctx,
		characterJournalSelect+`
		 WHERE j.campaign_id = $1
		 ORDER BY vs.started_at, j.created_at, j.id`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list journal of campaign %s: %w", campaignID, err)
	}
	return collectCharacterJournal(rows)
}

func collectCharacterJournal(rows pgx.Rows) ([]CharacterJournalEntry, error) {
	defer rows.Close()
	var out []CharacterJournalEntry
	for rows.Next() {
		e, err := scanCharacterJournal(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan character journal: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list character journal: %w", err)
	}
	return out, nil
}

// A delete BLANKS the entry instead of removing its row. The row is the marker
// that the (Character, Voice Session) pair was processed
// ([Store.CharacterJournalExists]); with it gone, a retrying journal job would
// write the entry again, bill for it again and could file more proposals. An
// all-empty row is absent from every list a person reads
// ([CharacterJournalEntry.Empty]), so to them a blanked entry is a deleted one —
// including to a second delete, which is ErrNotFound.
const (
	journalBlank    = `was_at = '', wanted = '', last_did = ''`
	journalNotBlank = `(was_at <> '' OR wanted <> '' OR last_did <> '')`
)

// DeleteCharacterJournalEntry is the GM's delete of one Journal Entry, scoped to
// the Campaign. ErrNotFound when the entry is not in it.
func (s *Store) DeleteCharacterJournalEntry(ctx context.Context, campaignID, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE character_journal SET `+journalBlank+`
		  WHERE id = $1 AND campaign_id = $2 AND `+journalNotBlank, id, campaignID)
	if err != nil {
		return fmt.Errorf("storage: delete journal entry %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteOwnJournalEntry is a player's delete of one of THEIR entries. The entry
// must have been written from the caller's own speech AND belong to the
// Character the caller is bound to now; anything else — another player's entry
// on a rebound Character, an entry of a Character they no longer play — is
// ErrNotFound, indistinguishable from a missing id.
func (s *Store) DeleteOwnJournalEntry(ctx context.Context, campaignID uuid.UUID, discordUserID string, id uuid.UUID) error {
	tag, err := s.db.Exec(ctx,
		`UPDATE character_journal SET `+journalBlank+`
		  WHERE id = $3 AND campaign_id = $1 AND discord_user_id = $2
		    AND `+journalNotBlank+`
		    AND character_id = (SELECT c.id FROM character c
		                         WHERE c.campaign_id = $1 AND c.discord_user_id = $2)`,
		campaignID, discordUserID, id)
	if err != nil {
		return fmt.Errorf("storage: delete own journal entry %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// JournalLine is one Transcript Line as the journal job reads it.
type JournalLine struct {
	LineID string
	Seq    int64
	Who    string
	Kind   string
	Text   string
	// SpeakerDiscordUserID is the human who spoke the Line, "" for an Agent's.
	SpeakerDiscordUserID string
	At                   time.Time
}

// SessionLinesForJournal returns a Voice Session's Transcript Lines in spoken
// order for the journal job. The session must belong to campaignID (a session of
// another Campaign yields nothing). Empty Lines are skipped, and so is every
// Stand-in Line (kind 'standin'): a Journal Entry describes what the PLAYER did,
// and a Stand-in's words are not theirs.
func (s *Store) SessionLinesForJournal(ctx context.Context, campaignID, sessionID uuid.UUID) ([]JournalLine, error) {
	rows, err := s.db.Query(ctx,
		`SELECT l.line_id, l.seq, l.who, l.kind, l.text, COALESCE(l.speaker_discord_user_id, ''), l.ts
		   FROM transcript_line l
		   JOIN voice_sessions vs ON vs.id = l.voice_session_id
		  WHERE vs.id = $2 AND vs.campaign_id = $1
		    AND l.text <> '' AND l.kind <> 'standin'
		  ORDER BY l.seq`, campaignID, sessionID)
	if err != nil {
		return nil, fmt.Errorf("storage: journal lines of session %s: %w", sessionID, err)
	}
	defer rows.Close()
	var out []JournalLine
	for rows.Next() {
		var l JournalLine
		if err := rows.Scan(&l.LineID, &l.Seq, &l.Who, &l.Kind, &l.Text, &l.SpeakerDiscordUserID, &l.At); err != nil {
			return nil, fmt.Errorf("storage: scan journal line: %w", err)
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: journal lines of session %s: %w", sessionID, err)
	}
	return out, nil
}
