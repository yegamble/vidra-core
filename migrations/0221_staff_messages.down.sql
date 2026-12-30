ALTER TABLE account_sanctions
    DROP CONSTRAINT account_sanctions_sent_note_check,
    DROP COLUMN sent_at;
DELETE FROM notifications WHERE type = 'staff_message';
