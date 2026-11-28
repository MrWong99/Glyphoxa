-- +goose Up

-- Player Profiles, Stand-ins and the Session Journal (ADR-0066, #527).
--
-- Three things land together because they share one anchor — the link between a
-- Player Character and its wiki entry:
--
--   * kg_node.character_id: the Character Node. Its body is the Player Profile.
--   * character.standin_*: Stand-in Consent (with who gave it) and the voice a
--     Stand-in speaks with.
--   * character_journal / voice_session_standin: the per-session Journal Entry
--     and the read model of which Stand-ins are live in a Voice Session.
--
-- Both new tables are fenced to their Campaign by COMPOSITE foreign keys (the
-- ADR-0008 pattern), which is why voice_sessions and character first gain a
-- UNIQUE (id, campaign_id) to reference.
ALTER TABLE voice_sessions
    ADD CONSTRAINT voice_sessions_id_campaign_unique UNIQUE (id, campaign_id);

-- standin_consent_by records WHO turned consent on: 'player' (the player
-- themselves) or 'gm' (the GM, valid only for a player with no account — the
-- rule is evaluated at activation, storage.Character.StandInAllowed). '' = never
-- decided, or reset by a rebind / a guest removal.
ALTER TABLE character
    ADD COLUMN standin_consent    boolean     NOT NULL DEFAULT false,
    ADD COLUMN standin_consent_by text        NOT NULL DEFAULT '',
    ADD COLUMN standin_consent_at timestamptz,
    ADD COLUMN standin_voice      jsonb       NOT NULL DEFAULT '{}',
    ADD CONSTRAINT character_standin_consent_by_check CHECK (standin_consent_by IN ('', 'player', 'gm')),
    ADD CONSTRAINT character_id_campaign_unique UNIQUE (id, campaign_id);

-- The link is wiki-side, UNIQUE (one entry per Character), restricted to
-- 'character' Nodes, and same-Campaign by the composite FK.
--
-- ON DELETE SET NULL (character_id): the column list is MANDATORY (PG15+, the
-- 00043 precedent). A bare SET NULL on a composite FK would null campaign_id
-- too, a NOT NULL column, and fail every Character delete.
ALTER TABLE kg_node
    ADD COLUMN character_id uuid,
    ADD CONSTRAINT kg_node_character_unique  UNIQUE (character_id),
    ADD CONSTRAINT kg_node_character_pc_only CHECK (node_type = 'character' OR character_id IS NULL),
    ADD CONSTRAINT kg_node_character_fk FOREIGN KEY (character_id, campaign_id)
        REFERENCES character (id, campaign_id) ON DELETE SET NULL (character_id);

-- Backfill step 1 — ADOPT: the Character's name is held by exactly ONE Node in
-- the Campaign, that Node is an unlinked, EMPTY 'character' entry, and no other
-- Character shares the name.
UPDATE kg_node n
   SET character_id = c.id
  FROM character c
 WHERE n.campaign_id = c.campaign_id
   AND n.node_type = 'character' AND n.character_id IS NULL AND n.body = ''
   AND lower(btrim(n.name)) = lower(btrim(c.name))
   AND (SELECT count(*) FROM kg_node m
         WHERE m.campaign_id = c.campaign_id AND lower(btrim(m.name)) = lower(btrim(c.name))) = 1
   AND (SELECT count(*) FROM character c2
         WHERE c2.campaign_id = c.campaign_id AND lower(btrim(c2.name)) = lower(btrim(c.name))) = 1;

-- Backfill step 2 — CREATE: no Node of that name exists at all. DISTINCT ON keeps
-- two same-named Characters from minting two same-named Nodes; the later one
-- stays unlinked.
INSERT INTO kg_node (campaign_id, node_type, name, body, gm_private, character_id)
SELECT DISTINCT ON (c.campaign_id, lower(btrim(c.name)))
       c.campaign_id, 'character'::kg_node_type, c.name, '', false, c.id
  FROM character c
 WHERE NOT EXISTS (SELECT 1 FROM kg_node n WHERE n.character_id = c.id)
   AND NOT EXISTS (SELECT 1 FROM kg_node m
                    WHERE m.campaign_id = c.campaign_id AND lower(btrim(m.name)) = lower(btrim(c.name)))
 ORDER BY c.campaign_id, lower(btrim(c.name)), c.created_at, c.id;
-- Every other Character stays UNLINKED (a same-named entry with text, or of
-- another type, exists): the GM links it in the Players panel.

-- character_journal: one Journal Entry per (Character, Voice Session). Not
-- canon and not a Knowledge Graph row. discord_user_id is a SNAPSHOT of whose
-- speech the entry was written from, so a Character rebound to another player
-- does not hand the new player the previous one's entries.
CREATE TABLE character_journal (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id      uuid NOT NULL,
    character_id     uuid NOT NULL,
    voice_session_id uuid NOT NULL,
    discord_user_id  text NOT NULL,
    was_at           text NOT NULL DEFAULT '',
    wanted           text NOT NULL DEFAULT '',
    last_did         text NOT NULL DEFAULT '',
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT character_journal_unique UNIQUE (character_id, voice_session_id),
    CONSTRAINT character_journal_character_fk FOREIGN KEY (character_id, campaign_id)
        REFERENCES character (id, campaign_id) ON DELETE CASCADE,
    CONSTRAINT character_journal_session_fk FOREIGN KEY (voice_session_id, campaign_id)
        REFERENCES voice_sessions (id, campaign_id) ON DELETE CASCADE
);
CREATE INDEX character_journal_campaign_idx ON character_journal (campaign_id);

-- A Knowledge Proposal the journal job filed about a Character (the Butler is
-- still the authoring Agent). SET NULL keeps the audit row when the Character
-- goes; DeleteCharacter rejects the pending ones first.
ALTER TABLE knowledge_proposal
    ADD COLUMN journal_character_id uuid REFERENCES character (id) ON DELETE SET NULL;

-- voice_session_standin: which Stand-ins are live in a Voice Session. The rows
-- are AUTHORITATIVE FOR REMOVAL: every withdrawal (consent off, rebind, guest
-- removed, Character deleted) deletes here, and the hosting worker reconciles
-- its in-memory set against this table.
CREATE TABLE voice_session_standin (
    voice_session_id uuid NOT NULL,
    character_id     uuid NOT NULL,
    campaign_id      uuid NOT NULL,
    activated_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (voice_session_id, character_id),
    CONSTRAINT voice_session_standin_session_fk FOREIGN KEY (voice_session_id, campaign_id)
        REFERENCES voice_sessions (id, campaign_id) ON DELETE CASCADE,
    CONSTRAINT voice_session_standin_character_fk FOREIGN KEY (character_id, campaign_id)
        REFERENCES character (id, campaign_id) ON DELETE CASCADE
);

-- +goose Down

DROP TABLE IF EXISTS voice_session_standin;
ALTER TABLE knowledge_proposal DROP COLUMN IF EXISTS journal_character_id;
DROP TABLE IF EXISTS character_journal;
-- Remove linked Nodes that are still pristine, so Down+Up does not stack duplicates.
DELETE FROM kg_node n
 WHERE n.character_id IS NOT NULL AND n.body = '' AND n.portrait_blob_key = ''
   AND NOT EXISTS (SELECT 1 FROM kg_node_aspect a WHERE a.node_id = n.id)
   AND NOT EXISTS (SELECT 1 FROM kg_edge e WHERE e.from_node_id = n.id OR e.to_node_id = n.id)
   AND NOT EXISTS (SELECT 1 FROM map_pin p WHERE p.node_id = n.id);
ALTER TABLE kg_node
    DROP CONSTRAINT IF EXISTS kg_node_character_fk,
    DROP CONSTRAINT IF EXISTS kg_node_character_pc_only,
    DROP CONSTRAINT IF EXISTS kg_node_character_unique,
    DROP COLUMN IF EXISTS character_id;
ALTER TABLE character
    DROP CONSTRAINT IF EXISTS character_id_campaign_unique,
    DROP CONSTRAINT IF EXISTS character_standin_consent_by_check,
    DROP COLUMN IF EXISTS standin_voice,
    DROP COLUMN IF EXISTS standin_consent_at,
    DROP COLUMN IF EXISTS standin_consent_by,
    DROP COLUMN IF EXISTS standin_consent;
ALTER TABLE voice_sessions DROP CONSTRAINT IF EXISTS voice_sessions_id_campaign_unique;
