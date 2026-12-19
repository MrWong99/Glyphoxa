-- +goose Up

-- Planning Call (ADR-0074): the open-call mark of a Planning Thread. A call
-- that is open to everyone in the channel stores what other people said, as
-- transcribed and with no speaker recorded, in the thread it was started from.
-- The mark says that this has happened to a thread: it is set at the first
-- write of such a call and never cleared, so it lasts until the thread is
-- deleted. The Campaign Bundle reads it (a marked thread is exported only with
-- the session history), the thread list shows it, and an operator answering a
-- data-subject request finds the threads by it.
--
-- A boolean, not a timestamp: the bundle carries the mark and carries no
-- timestamps. No backfill: nothing recorded which earlier call was open, so a
-- thread from before this migration stays unmarked.
--
-- An older binary on this schema keeps working: its thread insert names its
-- columns and takes the default, and its reads list their columns. It never
-- sets the mark, so a thread an open call writes to under that binary stays
-- unmarked.
ALTER TABLE planning_thread
    ADD COLUMN open_call_speech boolean NOT NULL DEFAULT false;

-- +goose Down

-- The marks are lost with the column: after a second Up every thread is
-- unmarked again.
ALTER TABLE planning_thread DROP COLUMN open_call_speech;
