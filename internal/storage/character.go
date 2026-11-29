package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Player Character (PC) persistence (#276, E4). A Character is played by exactly
// one Discord User — discord_user_id is MANDATORY (ADR-0003: Players are not
// Tenant Members; they are scoped via the Characters they play, and Address
// Detection / transcript attribution need only the Discord User ID). LinkedUserID
// is the nullable dormant link set on first Discord OAuth (turning a Player into a
// Linked Player); it stays nil until then. Reads and writes are always
// Campaign-scoped, and the UNIQUE (campaign_id, discord_user_id) index makes
// rebinding a Character to a different Discord User an UPDATE, never a new row.
//
// ADR-0066 adds three things that hang off a Character: its wiki entry (the
// Character Node, kg_node.character_id — whose body is the Player Profile),
// Stand-in Consent, and the voice a Stand-in speaks with. The rails live HERE,
// in the SQL each path runs, not in the callers: the own-character path can
// write a name, aliases and the Profile and nothing else; every consent
// withdrawal deletes the live read-model rows in the same transaction.

// Who gave Stand-in Consent (character.standin_consent_by).
const (
	StandInConsentByPlayer = "player"
	StandInConsentByGM     = "gm"
)

// OwnCharacterMinInterval is the minimum gap between two own-character saves.
// Every save can re-embed the entry and re-seed the speaker cache, so a client
// in a loop must not be able to do that at request rate.
const OwnCharacterMinInterval = 5 * time.Second

var (
	// ErrCharacterNameTaken: the name or an alias a player asked for already
	// names an Agent, another Character or another wiki entry in the Campaign.
	ErrCharacterNameTaken = errors.New("storage: character name or alias is already used in this campaign")
	// ErrCharacterNoEntry: a Profile was written for a Character that has no
	// linked wiki entry to hold it.
	ErrCharacterNoEntry = errors.New("storage: character has no linked wiki entry")
	// ErrCharacterNodeUnlinkable: the Node is not a 'character' entry of this
	// Campaign, or already belongs to another Character.
	ErrCharacterNodeUnlinkable = errors.New("storage: node cannot be linked to this character")
	// ErrCharacterNodePrivateText: the Node is a GM-private entry that already
	// carries text. Linking it would make that text the Player Profile and hand
	// it to the player while the entry itself stays hidden from them.
	ErrCharacterNodePrivateText = errors.New("storage: a private entry with text cannot be linked to a character")
	// ErrStandInConsentPlayerOwned: Stand-in Consent was switched ON by someone
	// other than the player, for a player who has an account.
	ErrStandInConsentPlayerOwned = errors.New("storage: stand-in consent is the player's own to give")
	// ErrCharacterProfilePlayerOwned: a Player Profile was written by someone
	// other than the player, for a player who has an account.
	ErrCharacterProfilePlayerOwned = errors.New("storage: the player profile is the player's own to write")
	// ErrCharacterEntryNameTaken: no entry can be created for the Character
	// because another one already carries its name.
	ErrCharacterEntryNameTaken = errors.New("storage: another wiki entry already has this character's name")
	// ErrTooSoon: an own-character save inside [OwnCharacterMinInterval].
	ErrTooSoon = errors.New("storage: saved too recently")
)

// Character is one persisted Player Character in a Campaign.
type Character struct {
	ID            uuid.UUID
	CampaignID    uuid.UUID
	Name          string
	Aliases       []string
	DiscordUserID string
	// LinkedUserID is nil until the Player first signs in via Discord OAuth
	// (ADR-0003); it never becomes NULL-mandatory like discord_user_id.
	LinkedUserID *string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	// StandInConsent, StandInConsentBy and StandInConsentAt are Stand-in Consent
	// (ADR-0066) and its provenance. Read them through [Character.StandInAllowed]:
	// the flag alone does not say whether a Stand-in may be activated.
	StandInConsent   bool
	StandInConsentBy string
	StandInConsentAt *time.Time
	// StandInVoice is the voice JSONB a Stand-in speaks with ({} when unset),
	// in the shape [VoiceFromJSON] decodes.
	StandInVoice json.RawMessage
	// NodeID is the linked wiki entry (the Character Node), invalid when the
	// Character is unlinked.
	NodeID uuid.NullUUID
	// PlayerHasAccount reports whether a users row exists for DiscordUserID —
	// which includes a guest added by id who has never signed in.
	PlayerHasAccount bool
	// PlayerIsGuest reports whether that account has been added to THIS Campaign
	// under Sharing (a campaign_guest row) — the precondition for the player to
	// have a "My character" page at all. It does not say the guest can act right
	// now (an archived Campaign, a host without standing): it answers the GM's
	// question "have I shared this campaign with them".
	PlayerIsGuest bool
	// EntryReadable reports whether the Character has a linked entry a Stand-in
	// may read: linked and not GM-only — the rule the activation applies.
	EntryReadable bool
}

// StandInAllowed is THE consent rule (ADR-0066): on, and either the player's own
// or the GM's for a player with no account.
func (c Character) StandInAllowed() bool {
	return c.StandInConsent && (c.StandInConsentBy == StandInConsentByPlayer || !c.PlayerHasAccount)
}

// NewCharacter is the input to CreateCharacter. LinkedUserID is intentionally
// absent — a Character is created from its Discord identity and only gains a
// linked user later, via OAuth.
type NewCharacter struct {
	CampaignID    uuid.UUID
	Name          string
	Aliases       []string
	DiscordUserID string
	// NodeID, when valid, links exactly this Node instead of applying the adopt /
	// create / leave-unlinked rule (the Campaign Bundle v4 import).
	NodeID uuid.NullUUID
	// StandInVoice is the Stand-in voice JSONB; empty stores {}.
	StandInVoice json.RawMessage
}

// CharacterUpdate is the input to UpdateCharacter — a full-field save of the
// editor fields. DiscordUserID is included so an operator can rebind a Character
// to a different Discord User (it stays NOT NULL). CampaignID is the owning
// Campaign the write is scoped to (#342): the UPDATE matches (id, campaign_id),
// so a row in another Campaign is invisible and yields ErrNotFound — a Character
// never moves between Campaigns, and no operator can mutate one they do not own.
type CharacterUpdate struct {
	ID            uuid.UUID
	CampaignID    uuid.UUID
	Name          string
	Aliases       []string
	DiscordUserID string
}

// characterSelect is the one Character projection. node_id and
// player_has_account are subselects, which is why every mutating method reads
// the row back with it at the END of its transaction instead of using
// RETURNING: a subselect in RETURNING sees the pre-statement snapshot.
const characterSelect = `
	SELECT c.id, c.campaign_id, c.name, c.aliases, c.discord_user_id, c.linked_user_id,
	       c.created_at, c.updated_at,
	       c.standin_consent, c.standin_consent_by, c.standin_consent_at, c.standin_voice,
	       (SELECT n.id FROM kg_node n WHERE n.character_id = c.id),
	       EXISTS (SELECT 1 FROM users u WHERE u.discord_user_id = c.discord_user_id),
	       EXISTS (SELECT 1 FROM campaign_guest cg JOIN users u ON u.id = cg.user_id
	                WHERE cg.campaign_id = c.campaign_id AND u.discord_user_id = c.discord_user_id),
	       EXISTS (SELECT 1 FROM kg_node n WHERE n.character_id = c.id AND NOT n.gm_private)
	  FROM character c`

func scanCharacter(row pgx.Row) (Character, error) {
	var c Character
	err := row.Scan(
		&c.ID, &c.CampaignID, &c.Name, &c.Aliases, &c.DiscordUserID, &c.LinkedUserID,
		&c.CreatedAt, &c.UpdatedAt,
		&c.StandInConsent, &c.StandInConsentBy, &c.StandInConsentAt, &c.StandInVoice,
		&c.NodeID, &c.PlayerHasAccount, &c.PlayerIsGuest, &c.EntryReadable,
	)
	return c, err
}

// GetCharacter returns one Character of a Campaign, or ErrNotFound — also for a
// Character that exists in another Campaign.
func (s *Store) GetCharacter(ctx context.Context, campaignID, id uuid.UUID) (Character, error) {
	row := s.db.QueryRow(ctx, characterSelect+` WHERE c.id = $1 AND c.campaign_id = $2`, id, campaignID)
	c, err := scanCharacter(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Character{}, ErrNotFound
	}
	if err != nil {
		return Character{}, fmt.Errorf("storage: get character %s: %w", id, err)
	}
	return c, nil
}

// CreateCharacter inserts a Player Character into a Campaign and returns its id. A
// second Character for the same (campaign, discord_user_id) violates the unique
// index and yields ErrConflict (one Character per Discord User per Campaign).
//
// Its wiki entry is settled in the same transaction (ADR-0066). With n.NodeID
// set, exactly that Node is linked — it must be an unlinked 'character' entry of
// this Campaign, else ErrCharacterNodeUnlinkable and no Character is created.
// Otherwise [Store.EnsureCharacterNode] applies; a Character it leaves unlinked
// is still created.
func (s *Store) CreateCharacter(ctx context.Context, n NewCharacter) (uuid.UUID, error) {
	aliases := n.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	voice := n.StandInVoice
	if len(voice) == 0 {
		voice = json.RawMessage(`{}`)
	}
	var id uuid.UUID
	err := s.InTx(ctx, func(tx *Store) error {
		err := tx.db.QueryRow(ctx,
			`INSERT INTO character (campaign_id, name, aliases, discord_user_id, standin_voice)
			 VALUES ($1, $2, $3, $4, $5)
			 RETURNING id`,
			n.CampaignID, n.Name, aliases, n.DiscordUserID, voice).Scan(&id)
		if err != nil {
			if code, ok := pgErrCode(err); ok && code == pgUniqueViolation {
				return ErrConflict
			}
			return fmt.Errorf("storage: create character: %w", err)
		}
		if !n.NodeID.Valid {
			_, err := tx.EnsureCharacterNode(ctx, n.CampaignID, id)
			return err
		}
		tag, err := tx.db.Exec(ctx,
			`UPDATE kg_node SET character_id = $1, updated_at = now()
			  WHERE id = $2 AND campaign_id = $3
			    AND node_type = 'character' AND character_id IS NULL`,
			id, n.NodeID.UUID, n.CampaignID)
		if err != nil {
			return fmt.Errorf("storage: create character: link node %s: %w", n.NodeID.UUID, err)
		}
		if tag.RowsAffected() == 0 {
			return ErrCharacterNodeUnlinkable
		}
		return nil
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}

// EnsureCharacterNode makes sure the Character has a wiki entry where one can be
// given without guessing (ADR-0066), and returns the linked Node's id. Already
// linked: that id. Otherwise it looks at the Nodes carrying the Character's
// name (trimmed, case-insensitive) in the Campaign:
//
//   - none: a fresh, empty, public 'character' entry is created and linked;
//   - exactly one, an unlinked EMPTY 'character' entry: it is adopted;
//   - anything else — an entry with text, of another type, linked to another
//     Character, or several: the Character is LEFT UNLINKED and the result is
//     invalid. That is not an error. Minting a second entry of the same name
//     would make every by-name resolution of it ambiguous, and adopting one with
//     text would turn the GM's prose into a Player Profile.
//
// ErrNotFound when the Character is not in the Campaign.
func (s *Store) EnsureCharacterNode(ctx context.Context, campaignID, characterID uuid.UUID) (uuid.NullUUID, error) {
	var out uuid.NullUUID
	err := s.InTx(ctx, func(tx *Store) error {
		var name string
		err := tx.db.QueryRow(ctx,
			`SELECT c.name, (SELECT n.id FROM kg_node n WHERE n.character_id = c.id)
			   FROM character c WHERE c.id = $1 AND c.campaign_id = $2`,
			characterID, campaignID).Scan(&name, &out)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: ensure character node: load character %s: %w", characterID, err)
		}
		if out.Valid {
			return nil
		}

		rows, err := tx.db.Query(ctx,
			`SELECT id, node_type = 'character' AND character_id IS NULL AND body = ''
			   FROM kg_node
			  WHERE campaign_id = $1 AND lower(btrim(name)) = lower(btrim($2))
			  LIMIT 2`, campaignID, name)
		if err != nil {
			return fmt.Errorf("storage: ensure character node: same-named nodes: %w", err)
		}
		var (
			sameNamed int
			candidate uuid.UUID
			adoptable bool
		)
		for rows.Next() {
			if err := rows.Scan(&candidate, &adoptable); err != nil {
				rows.Close()
				return fmt.Errorf("storage: ensure character node: scan: %w", err)
			}
			sameNamed++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("storage: ensure character node: same-named nodes: %w", err)
		}

		switch {
		case sameNamed == 0:
			// ON CONFLICT: a concurrent call for the same Character linked one
			// first; the re-read below returns that one.
			if _, err := tx.db.Exec(ctx,
				`INSERT INTO kg_node (campaign_id, node_type, name, body, gm_private, character_id)
				 VALUES ($1, 'character', $2, '', false, $3)
				 ON CONFLICT (character_id) DO NOTHING`, campaignID, name, characterID); err != nil {
				return fmt.Errorf("storage: ensure character node: create: %w", err)
			}
		case sameNamed == 1 && adoptable:
			if _, err := tx.db.Exec(ctx,
				`UPDATE kg_node SET character_id = $1, updated_at = now()
				  WHERE id = $2 AND campaign_id = $3 AND character_id IS NULL`,
				characterID, candidate, campaignID); err != nil {
				return fmt.Errorf("storage: ensure character node: adopt %s: %w", candidate, err)
			}
		default:
			return nil
		}
		if err := tx.db.QueryRow(ctx,
			`SELECT (SELECT n.id FROM kg_node n WHERE n.character_id = $1)`, characterID).Scan(&out); err != nil {
			return fmt.Errorf("storage: ensure character node: re-read: %w", err)
		}
		return nil
	})
	if err != nil {
		return uuid.NullUUID{}, err
	}
	return out, nil
}

// deletePristineNode deletes a Node only if nobody has built on it: public, no
// body, no portrait, no Aspects, no Edges, no Pins, no tags, on no board, and
// never named in a session. It is the ONE definition of "pristine": an entry
// that was auto-created for a Character and never touched may go with the link,
// anything else is the GM's and stays — every one of those rows would otherwise
// cascade away with the Node.
func deletePristineNode(ctx context.Context, tx *Store, nodeID uuid.UUID) (deleted bool, err error) {
	tag, err := tx.db.Exec(ctx,
		`DELETE FROM kg_node n
		  WHERE n.id = $1 AND n.body = '' AND n.portrait_blob_key = '' AND NOT n.gm_private
		    AND NOT EXISTS (SELECT 1 FROM kg_node_aspect a WHERE a.node_id = n.id)
		    AND NOT EXISTS (SELECT 1 FROM kg_edge e WHERE e.from_node_id = n.id OR e.to_node_id = n.id)
		    AND NOT EXISTS (SELECT 1 FROM map_pin p WHERE p.node_id = n.id)
		    AND NOT EXISTS (SELECT 1 FROM kg_node_tag t WHERE t.node_id = n.id)
		    AND NOT EXISTS (SELECT 1 FROM kg_board_node b WHERE b.node_id = n.id)
		    AND NOT EXISTS (SELECT 1 FROM node_appearance ap WHERE ap.node_id = n.id)`, nodeID)
	if err != nil {
		return false, fmt.Errorf("storage: delete pristine node %s: %w", nodeID, err)
	}
	return tag.RowsAffected() > 0, nil
}

// lockCharacter takes the Character's row lock for the rest of the transaction
// and returns ErrNotFound when it is not in the Campaign. Every write below
// starts with this lock (or its own FOR UPDATE read), so two of them on one
// Character serialize — and so does [Store.ActivateSessionStandIn], which reads
// consent under a conflicting lock.
func (tx *Store) lockCharacter(ctx context.Context, campaignID, id uuid.UUID) error {
	var one int
	err := tx.db.QueryRow(ctx,
		`SELECT 1 FROM character WHERE id = $1 AND campaign_id = $2 FOR UPDATE`, id, campaignID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: lock character %s: %w", id, err)
	}
	return nil
}

// SetCharacterNode is the GM's relink (ADR-0066), mirroring [Store.SetNodeAgent].
//
// An invalid nodeID means "create an entry": [Store.EnsureCharacterNode] runs,
// and a Character it still leaves unlinked yields ErrCharacterEntryNameTaken.
//
// A valid nodeID means "link this entry": the target must be an unlinked
// 'character' Node of the Campaign (ErrCharacterNodeUnlinkable otherwise,
// ErrNotFound when it does not exist here), and not a GM-private entry that
// already has text (ErrCharacterNodePrivateText). The previous entry is
// unlinked, and deleted when it is still pristine.
func (s *Store) SetCharacterNode(ctx context.Context, campaignID, characterID uuid.UUID, nodeID uuid.NullUUID) (Character, error) {
	var out Character
	err := s.InTx(ctx, func(tx *Store) error {
		if err := tx.lockCharacter(ctx, campaignID, characterID); err != nil {
			return err
		}
		if !nodeID.Valid {
			linked, err := tx.EnsureCharacterNode(ctx, campaignID, characterID)
			if err != nil {
				return err
			}
			if !linked.Valid {
				return ErrCharacterEntryNameTaken
			}
		} else if err := tx.relinkCharacterNode(ctx, campaignID, characterID, nodeID.UUID); err != nil {
			return err
		}
		var err error
		out, err = tx.GetCharacter(ctx, campaignID, characterID)
		return err
	})
	if err != nil {
		return Character{}, err
	}
	return out, nil
}

// relinkCharacterNode moves the Character's link onto target, inside the
// caller's transaction.
func (tx *Store) relinkCharacterNode(ctx context.Context, campaignID, characterID, target uuid.UUID) error {
	var (
		isCharacter bool
		linkedTo    uuid.NullUUID
		privateText bool
	)
	err := tx.db.QueryRow(ctx,
		`SELECT node_type = 'character', character_id, gm_private AND body <> '' FROM kg_node
		  WHERE id = $1 AND campaign_id = $2 FOR UPDATE`, target, campaignID).Scan(&isCharacter, &linkedTo, &privateText)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: set character node: load node %s: %w", target, err)
	}
	if linkedTo.Valid && linkedTo.UUID == characterID {
		return nil // already this Character's entry
	}
	// An entry an Agent speaks as never gets here: agent_id is only allowed on
	// an 'npc' Node (kg_node_agent_npc_only), which is not a 'character' entry.
	if !isCharacter || linkedTo.Valid {
		return ErrCharacterNodeUnlinkable
	}
	// The body of a linked entry is served to the player as their Profile
	// ([Store.CharacterProfileBody]) whatever gm_private says. Text on a public
	// entry is the GM's to hand over (the link dialog says so); text on a private
	// one was written to be kept from the table, so the link is refused instead of
	// quietly turning a secret into the player's own page.
	if privateText {
		return ErrCharacterNodePrivateText
	}

	// Unlink first: kg_node.character_id is UNIQUE, so the target cannot take the
	// link while the previous entry still holds it.
	var previous uuid.UUID
	err = tx.db.QueryRow(ctx,
		`UPDATE kg_node SET character_id = NULL, updated_at = now()
		  WHERE character_id = $1 RETURNING id`, characterID).Scan(&previous)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("storage: set character node: unlink previous: %w", err)
	default:
		if _, err := deletePristineNode(ctx, tx, previous); err != nil {
			return err
		}
	}
	if _, err := tx.db.Exec(ctx,
		`UPDATE kg_node SET character_id = $1, updated_at = now() WHERE id = $2`, characterID, target); err != nil {
		return fmt.Errorf("storage: set character node: link %s: %w", target, err)
	}
	return nil
}

// RenameCharacterNode makes the linked entry's name follow a Character rename —
// but only while the entry still carried the OLD name, and only when no other
// entry in the Campaign already has the new one. Matching no row is a
// successful no-op: once the names have diverged (the GM renamed the entry), or
// the new name is taken, the follow simply stops (#479 semantics) rather than
// overwrite a name someone chose or mint a duplicate.
func (s *Store) RenameCharacterNode(ctx context.Context, campaignID, characterID uuid.UUID, oldName, newName string) error {
	if oldName == newName {
		return nil
	}
	if _, err := s.db.Exec(ctx,
		`UPDATE kg_node SET name = $4, embedding = NULL, embedding_model = '', updated_at = now()
		  WHERE campaign_id = $1 AND character_id = $2 AND name = $3
		    AND NOT EXISTS (SELECT 1 FROM kg_node o
		                     WHERE o.campaign_id = $1 AND o.id <> kg_node.id
		                       AND lower(btrim(o.name)) = lower(btrim($4)))`,
		campaignID, characterID, oldName, newName); err != nil {
		return fmt.Errorf("storage: rename character node of %s: %w", characterID, err)
	}
	return nil
}

// withdrawStandIn deletes the Character's rows from the live read model. Every
// path that takes consent away calls it in the SAME transaction: the rows are
// authoritative for removal, and the hosting worker reconciles against them.
func (tx *Store) withdrawStandIn(ctx context.Context, characterID uuid.UUID) error {
	if _, err := tx.db.Exec(ctx,
		`DELETE FROM voice_session_standin WHERE character_id = $1`, characterID); err != nil {
		return fmt.Errorf("storage: withdraw stand-in of character %s: %w", characterID, err)
	}
	return nil
}

// UpdateCharacter saves a Character's editor fields (name/aliases/discord_user_id)
// and returns the updated row, stamping updated_at = now(). The write is scoped to
// (id, campaign_id) (#342), so a Character in another Campaign matches no row and
// yields ErrNotFound — a cross-campaign mutation is refused server-side without a
// separate ownership SELECT. Rebinding discord_user_id is a normal field write; a
// collision with another Character's (campaign, discord_user_id) yields ErrConflict.
// A missing id yields ErrNotFound.
//
// This is the GM's path. A REBIND additionally resets Stand-in Consent and
// withdraws the Stand-in from every live session (ADR-0066): consent was the
// previous player's to give. A rename is followed by the linked entry
// ([Store.RenameCharacterNode]), and an unlinked Character gets another chance
// at an entry ([Store.EnsureCharacterNode]).
func (s *Store) UpdateCharacter(ctx context.Context, u CharacterUpdate) (Character, error) {
	aliases := u.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	var out Character
	err := s.InTx(ctx, func(tx *Store) error {
		var oldName, oldDiscordUserID string
		err := tx.db.QueryRow(ctx,
			`SELECT name, discord_user_id FROM character
			  WHERE id = $1 AND campaign_id = $2 FOR UPDATE`, u.ID, u.CampaignID).Scan(&oldName, &oldDiscordUserID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: update character %s: load: %w", u.ID, err)
		}
		rebound := oldDiscordUserID != u.DiscordUserID
		if _, err := tx.db.Exec(ctx,
			`UPDATE character SET
			    name = $2,
			    aliases = $3,
			    discord_user_id = $4,
			    standin_consent    = CASE WHEN $6 THEN false ELSE standin_consent END,
			    standin_consent_by = CASE WHEN $6 THEN '' ELSE standin_consent_by END,
			    standin_consent_at = CASE WHEN $6 THEN NULL ELSE standin_consent_at END,
			    updated_at = now()
			  WHERE id = $1 AND campaign_id = $5`,
			u.ID, u.Name, aliases, u.DiscordUserID, u.CampaignID, rebound); err != nil {
			if code, ok := pgErrCode(err); ok && code == pgUniqueViolation {
				return ErrConflict
			}
			return fmt.Errorf("storage: update character %s: %w", u.ID, err)
		}
		if rebound {
			if err := tx.withdrawStandIn(ctx, u.ID); err != nil {
				return err
			}
			// What the journal job proposed from the PREVIOUS player's speech and
			// the GM has not reviewed yet stays in the GM's queue, but no longer as
			// "this Character's journal": the next player's journal prompt echoes
			// its own Character's pending proposals, and these are not theirs.
			if _, err := tx.db.Exec(ctx,
				`UPDATE knowledge_proposal SET journal_character_id = NULL
				  WHERE journal_character_id = $1 AND status = 'pending'`, u.ID); err != nil {
				return fmt.Errorf("storage: update character %s: detach journal proposals: %w", u.ID, err)
			}
		}
		if err := tx.RenameCharacterNode(ctx, u.CampaignID, u.ID, oldName, u.Name); err != nil {
			return err
		}
		if _, err := tx.EnsureCharacterNode(ctx, u.CampaignID, u.ID); err != nil {
			return err
		}
		out, err = tx.GetCharacter(ctx, u.CampaignID, u.ID)
		return err
	})
	if err != nil {
		return Character{}, err
	}
	return out, nil
}

// OwnCharacterUpdate is the input to UpdateOwnCharacter: what a player may
// write about the Character they play. The Character is addressed by WHO is
// asking (campaign, discord_user_id), never by an id from the wire.
type OwnCharacterUpdate struct {
	CampaignID    uuid.UUID
	DiscordUserID string
	Name          string
	Aliases       []string
	Profile       string
}

// UpdateOwnCharacter is the player's own save (ADR-0066): name, aliases and the
// Player Profile of the Character bound to (campaign, discord_user_id).
// ErrNotFound when none is.
//
// It NEVER writes discord_user_id, the stand-in fields, or anything of the
// linked entry but its body (and its name, by the rename-follow): not
// gm_private, not Aspects, not tags.
//
// Refusals, all of which roll the whole save back:
//   - ErrTooSoon: the Character was saved less than [OwnCharacterMinInterval] ago.
//   - ErrCharacterNameTaken: a name or alias the player is CHANGING TO equals
//     (trimmed, case-insensitive) an Agent's name or alias, another Character's
//     name or alias, or — for the name only — another wiki entry's name. Names
//     and aliases the Character already had are not re-judged, so a clash the GM
//     set up never locks the player out of their own save.
//   - ErrCharacterNoEntry: a non-empty Profile for a Character with no linked
//     entry to hold it.
func (s *Store) UpdateOwnCharacter(ctx context.Context, u OwnCharacterUpdate) (Character, error) {
	aliases := u.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	var out Character
	err := s.InTx(ctx, func(tx *Store) error {
		var (
			id         uuid.UUID
			oldName    string
			oldAliases []string
			tooSoon    bool
		)
		err := tx.db.QueryRow(ctx,
			`SELECT id, name, aliases, updated_at > now() - make_interval(secs => $3)
			   FROM character
			  WHERE campaign_id = $1 AND discord_user_id = $2 FOR UPDATE`,
			u.CampaignID, u.DiscordUserID, OwnCharacterMinInterval.Seconds()).
			Scan(&id, &oldName, &oldAliases, &tooSoon)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: update own character: load: %w", err)
		}
		if tooSoon {
			return ErrTooSoon
		}

		newName, newAliases := changedNames(oldName, oldAliases, u.Name, aliases)
		taken, err := tx.characterNamesTaken(ctx, u.CampaignID, id, newName, newAliases)
		if err != nil {
			return err
		}
		if taken {
			return ErrCharacterNameTaken
		}

		if _, err := tx.db.Exec(ctx,
			`UPDATE character SET name = $2, aliases = $3, updated_at = now() WHERE id = $1`,
			id, u.Name, aliases); err != nil {
			return fmt.Errorf("storage: update own character %s: %w", id, err)
		}
		if err := tx.RenameCharacterNode(ctx, u.CampaignID, id, oldName, u.Name); err != nil {
			return err
		}
		if err := tx.writeCharacterProfile(ctx, u.CampaignID, id, u.Profile); err != nil {
			return err
		}
		out, err = tx.GetCharacter(ctx, u.CampaignID, id)
		return err
	})
	if err != nil {
		return Character{}, err
	}
	return out, nil
}

// normName is the comparison form of a name or alias on the Go side, matching
// the SQL's lower(btrim(x)) for the ASCII space btrim strips.
func normName(s string) string { return strings.ToLower(strings.Trim(s, " ")) }

// changedNames returns what an own-character save is changing TO: the new name
// ("" when it is the stored one) and the aliases not already stored.
func changedNames(oldName string, oldAliases []string, name string, aliases []string) (string, []string) {
	had := map[string]bool{}
	for _, a := range oldAliases {
		had[normName(a)] = true
	}
	var added []string
	for _, a := range aliases {
		if !had[normName(a)] {
			added = append(added, a)
		}
	}
	if normName(name) == normName(oldName) {
		name = ""
	}
	return name, added
}

// characterNamesTaken reports whether name (skipped when "") or any of aliases
// is already used in the Campaign: by an Agent (name or alias), by a Character
// other than characterID (name or alias), or — name only — by a wiki entry other
// than characterID's own. An alias may equal an entry's name: aliases feed
// Address Detection, where only Agents and Characters are addressable.
func (tx *Store) characterNamesTaken(ctx context.Context, campaignID, characterID uuid.UUID, name string, aliases []string) (bool, error) {
	wanted := make([]string, 0, len(aliases)+1)
	if name != "" {
		wanted = append(wanted, name)
	}
	wanted = append(wanted, aliases...)
	if len(wanted) == 0 {
		return false, nil
	}
	var taken bool
	err := tx.db.QueryRow(ctx,
		`WITH wanted AS (SELECT lower(btrim(w)) AS w FROM unnest($3::text[]) AS w)
		 SELECT EXISTS (
		            SELECT 1 FROM agents a
		             WHERE a.campaign_id = $1
		               AND (lower(btrim(a.name)) IN (SELECT w FROM wanted)
		                    OR EXISTS (SELECT 1 FROM unnest(a.aliases) AS al
		                                WHERE lower(btrim(al)) IN (SELECT w FROM wanted))))
		     OR EXISTS (
		            SELECT 1 FROM character c
		             WHERE c.campaign_id = $1 AND c.id <> $2
		               AND (lower(btrim(c.name)) IN (SELECT w FROM wanted)
		                    OR EXISTS (SELECT 1 FROM unnest(c.aliases) AS al
		                                WHERE lower(btrim(al)) IN (SELECT w FROM wanted))))
		     OR ($4 <> '' AND EXISTS (
		            SELECT 1 FROM kg_node n
		             WHERE n.campaign_id = $1
		               AND n.character_id IS DISTINCT FROM $2
		               AND lower(btrim(n.name)) = lower(btrim($4))))`,
		campaignID, characterID, wanted, name).Scan(&taken)
	if err != nil {
		return false, fmt.Errorf("storage: character name collision check: %w", err)
	}
	return taken, nil
}

// writeCharacterProfile writes the Player Profile — the body of the linked
// entry — inside the caller's transaction, first giving an unlinked Character
// the chance at an entry. An unchanged Profile writes nothing, so it does not
// send the entry back through the embedding queue. A Character still unlinked
// refuses a non-empty Profile with ErrCharacterNoEntry; clearing one that has
// nowhere to live is a no-op.
func (tx *Store) writeCharacterProfile(ctx context.Context, campaignID, characterID uuid.UUID, profile string) error {
	node, err := tx.EnsureCharacterNode(ctx, campaignID, characterID)
	if err != nil {
		return err
	}
	if !node.Valid {
		if profile != "" {
			return ErrCharacterNoEntry
		}
		return nil
	}
	if _, err := tx.db.Exec(ctx,
		`UPDATE kg_node SET body = $2, embedding = NULL, embedding_model = '', updated_at = now()
		  WHERE id = $1 AND body IS DISTINCT FROM $2`, node.UUID, profile); err != nil {
		return fmt.Errorf("storage: write profile of character %s: %w", characterID, err)
	}
	return nil
}

// SetOwnStandInConsent is the player's own consent switch for the Character
// bound to (campaign, discord_user_id); ErrNotFound when none is. The row is
// written only when something changes: the value, or — on a yes over a consent
// the GM gave on the player's behalf — its provenance, which becomes the
// player's now that they have decided themselves. A no also withdraws the
// Stand-in from every live session.
func (s *Store) SetOwnStandInConsent(ctx context.Context, campaignID uuid.UUID, discordUserID string, consent bool) (Character, error) {
	var out Character
	err := s.InTx(ctx, func(tx *Store) error {
		var (
			id  uuid.UUID
			was bool
			by  string
		)
		err := tx.db.QueryRow(ctx,
			`SELECT id, standin_consent, standin_consent_by FROM character
			  WHERE campaign_id = $1 AND discord_user_id = $2 FOR UPDATE`,
			campaignID, discordUserID).Scan(&id, &was, &by)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: set own stand-in consent: load: %w", err)
		}
		if was != consent || (consent && by != StandInConsentByPlayer) {
			if err := tx.stampStandInConsent(ctx, id, consent, StandInConsentByPlayer); err != nil {
				return err
			}
		}
		if !consent {
			if err := tx.withdrawStandIn(ctx, id); err != nil {
				return err
			}
		}
		out, err = tx.GetCharacter(ctx, campaignID, id)
		return err
	})
	if err != nil {
		return Character{}, err
	}
	return out, nil
}

func (tx *Store) stampStandInConsent(ctx context.Context, characterID uuid.UUID, consent bool, by string) error {
	if _, err := tx.db.Exec(ctx,
		`UPDATE character SET standin_consent = $2, standin_consent_by = $3, standin_consent_at = now()
		  WHERE id = $1`, characterID, consent, by); err != nil {
		return fmt.Errorf("storage: stamp stand-in consent of character %s: %w", characterID, err)
	}
	return nil
}

// CharacterStandInUpdate is the GM's stand-in save. Voice and Consent are
// independent and optional: nil leaves that field exactly as it is.
type CharacterStandInUpdate struct {
	CampaignID, ID uuid.UUID
	// Voice is the voice JSONB to store; nil leaves it.
	Voice *json.RawMessage
	// Consent is the new consent value; nil leaves it.
	Consent *bool
	// CallerDiscordUserID is the Discord account of the GM making the save ("" when
	// unknown). It is the ONLY input to the consent rule the caller supplies: who
	// the Character is bound to and whether that player has an account are read
	// under the row lock, never taken from a snapshot the caller judged earlier.
	CallerDiscordUserID string
}

// proxyWriter decides, for a GM write of something that is the player's own
// (Stand-in Consent, the Player Profile), in whose name it is made. boundTo and
// hasAccount must have been read under the Character's row lock. A GM writing
// for the Character they play themselves is the player; otherwise the GM may
// act only for a player with no account (allowed=false when there is one).
func proxyWriter(callerDiscordUserID, boundTo string, hasAccount bool) (by string, allowed bool) {
	switch {
	case callerDiscordUserID != "" && callerDiscordUserID == boundTo:
		return StandInConsentByPlayer, true
	case !hasAccount:
		return StandInConsentByGM, true
	default:
		return StandInConsentByGM, false
	}
}

// lockCharacterBinding takes the Character's row lock like [Store.lockCharacter]
// and returns what the proxy rule is judged on: who the Character is bound to
// and whether that player has an account.
func (tx *Store) lockCharacterBinding(ctx context.Context, campaignID, id uuid.UUID) (boundTo string, hasAccount bool, err error) {
	err = tx.db.QueryRow(ctx,
		`SELECT c.discord_user_id,
		        EXISTS (SELECT 1 FROM users u WHERE u.discord_user_id = c.discord_user_id)
		   FROM character c
		  WHERE c.id = $1 AND c.campaign_id = $2 FOR UPDATE OF c`, id, campaignID).Scan(&boundTo, &hasAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, ErrNotFound
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: lock character %s: %w", id, err)
	}
	return boundTo, hasAccount, nil
}

// SetCharacterStandIn applies the GM's stand-in save and returns the Character;
// ErrNotFound when it is not in the Campaign. A Consent equal to the stored
// value leaves its provenance (by, at) untouched. Consent set to false also
// withdraws the Stand-in from every live session.
//
// THE consent-giving rule lives here, under the Character's row lock, so it is
// judged on the binding the write lands on — a rebind that commits between a
// caller's read and this write cannot inherit a decision made about the previous
// player. Consent ON is recorded as the player's when the Character is bound to
// u.CallerDiscordUserID, as the GM's when its player has no account, and is
// otherwise refused with ErrStandInConsentPlayerOwned (nothing is written, the
// voice included). Consent OFF is always allowed.
func (s *Store) SetCharacterStandIn(ctx context.Context, u CharacterStandInUpdate) (Character, error) {
	var out Character
	err := s.InTx(ctx, func(tx *Store) error {
		boundTo, hasAccount, err := tx.lockCharacterBinding(ctx, u.CampaignID, u.ID)
		if err != nil {
			return err
		}
		by, allowed := proxyWriter(u.CallerDiscordUserID, boundTo, hasAccount)
		if u.Consent != nil && *u.Consent && !allowed {
			return ErrStandInConsentPlayerOwned
		}
		var was bool
		if err := tx.db.QueryRow(ctx,
			`SELECT standin_consent FROM character WHERE id = $1`, u.ID).Scan(&was); err != nil {
			return fmt.Errorf("storage: set character stand-in %s: load: %w", u.ID, err)
		}
		if u.Voice != nil {
			voice := *u.Voice
			if len(voice) == 0 {
				voice = json.RawMessage(`{}`)
			}
			if _, err := tx.db.Exec(ctx,
				`UPDATE character SET standin_voice = $2 WHERE id = $1`, u.ID, voice); err != nil {
				return fmt.Errorf("storage: set character stand-in %s: voice: %w", u.ID, err)
			}
		}
		if u.Consent != nil {
			if *u.Consent != was {
				if err := tx.stampStandInConsent(ctx, u.ID, *u.Consent, by); err != nil {
					return err
				}
			}
			if !*u.Consent {
				if err := tx.withdrawStandIn(ctx, u.ID); err != nil {
					return err
				}
			}
		}
		out, err = tx.GetCharacter(ctx, u.CampaignID, u.ID)
		return err
	})
	if err != nil {
		return Character{}, err
	}
	return out, nil
}

// SetCharacterProfile is the GM's proxy write of a Player Profile.
// callerDiscordUserID is the Discord account of the GM making the save ("" when
// unknown). ErrNotFound when the Character is not in the Campaign;
// ErrCharacterNoEntry for a non-empty Profile when no entry can be linked.
//
// A non-empty Profile may be written only for a player with no account or for
// the Character the caller plays themselves — ErrCharacterProfilePlayerOwned
// otherwise. Like the consent rule ([Store.SetCharacterStandIn]) it is judged
// under the row lock, on the binding the write lands on. Clearing is always
// allowed.
func (s *Store) SetCharacterProfile(ctx context.Context, campaignID, characterID uuid.UUID, profile, callerDiscordUserID string) (Character, error) {
	var out Character
	err := s.InTx(ctx, func(tx *Store) error {
		boundTo, hasAccount, err := tx.lockCharacterBinding(ctx, campaignID, characterID)
		if err != nil {
			return err
		}
		if _, allowed := proxyWriter(callerDiscordUserID, boundTo, hasAccount); profile != "" && !allowed {
			return ErrCharacterProfilePlayerOwned
		}
		if err := tx.writeCharacterProfile(ctx, campaignID, characterID, profile); err != nil {
			return err
		}
		out, err = tx.GetCharacter(ctx, campaignID, characterID)
		return err
	})
	if err != nil {
		return Character{}, err
	}
	return out, nil
}

// CharacterProfileBody returns the Player Profile — the linked entry's body and
// NOTHING else of it — and whether the Character has an entry at all. It
// deliberately ignores gm_private, so the GM making the entry private does not
// take the player's own page away from them. That is safe because of what a
// linked body can be: text the player (or their proxy) wrote — [Store.UpdateNode]
// lets nobody else write it — or text that stood on a PUBLIC entry when the GM
// linked it. A private entry with text cannot be linked by the GM's relink
// (ErrCharacterNodePrivateText). (The Stand-in's prompt read,
// [PromptKGView.CharacterNode], does honour gm_private.)
func (s *Store) CharacterProfileBody(ctx context.Context, campaignID, characterID uuid.UUID) (body string, linked bool, err error) {
	err = s.db.QueryRow(ctx,
		`SELECT body FROM kg_node WHERE character_id = $2 AND campaign_id = $1`,
		campaignID, characterID).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: profile body of character %s: %w", characterID, err)
	}
	return body, true, nil
}

// DeleteCharacter removes a Character by id, scoped to its owning Campaign (#342):
// the DELETE matches (id, campaign_id), so a Character in another Campaign is not
// deleted and yields ErrNotFound — a cross-campaign delete is refused server-side.
// A missing id likewise yields ErrNotFound so the RPC can distinguish "gone" from
// "never existed".
//
// What the player wrote goes with it (ADR-0066): pending Knowledge Proposals the
// journal filed about the Character are rejected, and the linked entry is deleted
// when pristine — otherwise it is kept for the GM with the Profile blanked. The
// Journal Entries and live read-model rows cascade; the FK unlinks a kept entry.
func (s *Store) DeleteCharacter(ctx context.Context, campaignID, id uuid.UUID) error {
	return s.InTx(ctx, func(tx *Store) error {
		if err := tx.lockCharacter(ctx, campaignID, id); err != nil {
			return err
		}
		if _, err := tx.db.Exec(ctx,
			`UPDATE knowledge_proposal SET status = 'rejected', reviewed_at = now()
			  WHERE journal_character_id = $1 AND status = 'pending'`, id); err != nil {
			return fmt.Errorf("storage: delete character %s: reject journal proposals: %w", id, err)
		}
		var node uuid.NullUUID
		if err := tx.db.QueryRow(ctx,
			`SELECT (SELECT n.id FROM kg_node n WHERE n.character_id = $1)`, id).Scan(&node); err != nil {
			return fmt.Errorf("storage: delete character %s: linked node: %w", id, err)
		}
		if node.Valid {
			deleted, err := deletePristineNode(ctx, tx, node.UUID)
			if err != nil {
				return err
			}
			if !deleted {
				if _, err := tx.db.Exec(ctx,
					`UPDATE kg_node SET body = '', embedding = NULL, embedding_model = '', updated_at = now()
					  WHERE id = $1`, node.UUID); err != nil {
					return fmt.Errorf("storage: delete character %s: blank profile: %w", id, err)
				}
			}
		}
		if _, err := tx.db.Exec(ctx,
			`DELETE FROM character WHERE id = $1 AND campaign_id = $2`, id, campaignID); err != nil {
			return fmt.Errorf("storage: delete character %s: %w", id, err)
		}
		return nil
	})
}

// ListCharacters returns every Player Character in a Campaign in a stable display
// order (case-insensitive name, then id). An empty result is not an error.
func (s *Store) ListCharacters(ctx context.Context, campaignID uuid.UUID) ([]Character, error) {
	rows, err := s.db.Query(ctx,
		characterSelect+`
		  WHERE c.campaign_id = $1
		  ORDER BY lower(c.name), c.id`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("storage: list characters for campaign %s: %w", campaignID, err)
	}
	defer rows.Close()

	var out []Character
	for rows.Next() {
		c, err := scanCharacter(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan character: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list characters for campaign %s: %w", campaignID, err)
	}
	return out, nil
}

// GetCharacterByDiscordUser resolves the Character a Discord User plays in a
// Campaign, or ErrNotFound. It is the speaker → Character lookup Address Detection
// / transcript attribution consume (#281). The (campaign_id, discord_user_id)
// unique index guarantees at most one row, so a cross-campaign lookup for the same
// Discord User simply misses.
func (s *Store) GetCharacterByDiscordUser(ctx context.Context, campaignID uuid.UUID, discordUserID string) (Character, error) {
	row := s.db.QueryRow(ctx,
		characterSelect+`
		  WHERE c.campaign_id = $1 AND c.discord_user_id = $2`, campaignID, discordUserID)
	c, err := scanCharacter(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Character{}, ErrNotFound
	}
	if err != nil {
		return Character{}, fmt.Errorf("storage: get character (campaign %s, discord_user %s): %w", campaignID, discordUserID, err)
	}
	return c, nil
}
