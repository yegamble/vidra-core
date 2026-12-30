-- 0221: a staff note may also be sent to the account holder, who reads it in
-- their messages as written by "the moderators".
--
-- sent_at is the ONLY thing that makes a note readable by its subject: a note is
-- private unless it was sent when it was written. acknowledged_at then records
-- when the holder first read it, as it already does for a warning.
ALTER TABLE account_sanctions
    ADD COLUMN sent_at TIMESTAMPTZ,
    ADD CONSTRAINT account_sanctions_sent_note_check CHECK (sent_at IS NULL OR kind = 'note');
