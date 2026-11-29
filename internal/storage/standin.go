package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Stand-in read model (ADR-0066): voice_session_standin records which
// Characters have a live Stand-in in a Voice Session. The hosting worker owns
// the in-memory truth of who is speaking; these rows are what every other
// process reads (GetSession, the web panel) — and they are AUTHORITATIVE FOR
// REMOVAL. A withdrawal (consent off, rebind, guest removed, Character deleted)
// deletes the row in the transaction that takes consent away, and the worker
// reconciles its set against the table. Nothing is relayed on withdrawal.

// ActivateSessionStandIn records a Stand-in as live in a running Voice Session —
// IF consent still holds at this instant. allowed=false (no error) means
// [Character.StandInAllowed] is false and nothing was written. ErrNotFound when
// the Character is not in the Campaign, or the session is not a RUNNING session
// of that same Campaign. Idempotent: a second activation writes nothing and
// reports allowed again.
//
// The Character row is read FOR SHARE, which conflicts with the row lock every
// withdrawal takes. So a concurrent withdrawal either commits first — and this
// read sees consent=false — or waits for this transaction and then deletes the
// row it just inserted. There is no interleaving that leaves a row behind a
// withdrawn consent.
func (s *Store) ActivateSessionStandIn(ctx context.Context, campaignID, sessionID, characterID uuid.UUID) (allowed bool, err error) {
	err = s.InTx(ctx, func(tx *Store) error {
		row := tx.db.QueryRow(ctx,
			characterSelect+`
			  JOIN voice_sessions vs ON vs.campaign_id = c.campaign_id
			 WHERE c.id = $3 AND c.campaign_id = $1 AND vs.id = $2 AND vs.status = $4
			   FOR SHARE OF c`, campaignID, sessionID, characterID, VoiceSessionRunning)
		c, err := scanCharacter(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: activate stand-in %s: load: %w", characterID, err)
		}
		if !c.StandInAllowed() {
			return nil
		}
		if _, err := tx.db.Exec(ctx,
			`INSERT INTO voice_session_standin (voice_session_id, character_id, campaign_id)
			 VALUES ($1, $2, $3)
			 ON CONFLICT DO NOTHING`, sessionID, characterID, campaignID); err != nil {
			return fmt.Errorf("storage: activate stand-in %s: %w", characterID, err)
		}
		allowed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return allowed, nil
}

// DeactivateSessionStandIn removes one Stand-in from a session's read model. An
// idempotent delete: a row that is already gone is not an error.
func (s *Store) DeactivateSessionStandIn(ctx context.Context, sessionID, characterID uuid.UUID) error {
	if _, err := s.db.Exec(ctx,
		`DELETE FROM voice_session_standin WHERE voice_session_id = $1 AND character_id = $2`,
		sessionID, characterID); err != nil {
		return fmt.Errorf("storage: deactivate stand-in %s in session %s: %w", characterID, sessionID, err)
	}
	return nil
}

// ClearSessionStandIns removes every Stand-in of a session from the read model —
// the session-end cleanup.
func (s *Store) ClearSessionStandIns(ctx context.Context, sessionID uuid.UUID) error {
	if _, err := s.db.Exec(ctx,
		`DELETE FROM voice_session_standin WHERE voice_session_id = $1`, sessionID); err != nil {
		return fmt.Errorf("storage: clear stand-ins of session %s: %w", sessionID, err)
	}
	return nil
}

// SessionStandInIDs returns the Character ids with a live Stand-in in the
// session, sorted. An empty result is not an error.
func (s *Store) SessionStandInIDs(ctx context.Context, sessionID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.db.Query(ctx,
		`SELECT character_id FROM voice_session_standin
		  WHERE voice_session_id = $1
		  ORDER BY character_id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("storage: stand-ins of session %s: %w", sessionID, err)
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("storage: scan stand-in id: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: stand-ins of session %s: %w", sessionID, err)
	}
	return out, nil
}

// ActiveStandInCharacters returns the Characters with a live Stand-in in the
// Campaign's RUNNING Voice Session, in display order. A row left behind by a
// session that has since ended does not count, and neither does one whose
// consent no longer holds ([Character.StandInAllowed], restated in SQL): a
// GM-given consent lapses the moment the player gets an account, and the
// hosting worker needs up to one reconcile interval to withdraw the Stand-in
// and remove its row. Until then no reader offers it as a target.
func (s *Store) ActiveStandInCharacters(ctx context.Context, campaignID uuid.UUID) ([]Character, error) {
	rows, err := s.db.Query(ctx,
		characterSelect+`
		  JOIN voice_session_standin si ON si.character_id = c.id
		  JOIN voice_sessions vs ON vs.id = si.voice_session_id
		 WHERE vs.campaign_id = $1 AND vs.status = $2
		   AND c.standin_consent
		   AND (c.standin_consent_by = $3
		        OR NOT EXISTS (SELECT 1 FROM users u WHERE u.discord_user_id = c.discord_user_id))
		 ORDER BY lower(c.name), c.id`, campaignID, VoiceSessionRunning, StandInConsentByPlayer)
	if err != nil {
		return nil, fmt.Errorf("storage: active stand-ins of campaign %s: %w", campaignID, err)
	}
	defer rows.Close()
	var out []Character
	for rows.Next() {
		c, err := scanCharacter(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan stand-in character: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: active stand-ins of campaign %s: %w", campaignID, err)
	}
	return out, nil
}
