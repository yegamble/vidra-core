-- 0224: which account each report was about, kept when the report is not.
--
-- Deleting a video or a comment deletes its reports (0020), so an account's record
-- vanished with whatever it was reported for: by its owner deleting it, or by staff
-- removing it before resolving the report. The account is fixed when the report is
-- filed, so a video that moves to another owner does not take its reports along.
--
-- Never the reporter's words nor what was reported. report_id is no foreign key,
-- because the row outlives the report. An admin deleting the report itself deletes
-- the row too (DeleteReport), one that was not upheld goes 90 days after it was
-- filed once its report is gone (DeleteTracesOfDeletedAccounts), and all of them go
-- with the account.
CREATE TABLE account_report_records (
    report_id       UUID        PRIMARY KEY,
    user_id         UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- Who reported, only to count different people: a local account or a remote
    -- server, as on the report (0153).
    reporter_id     UUID        REFERENCES users (id) ON DELETE SET NULL,
    reporter_domain TEXT,
    target_type     TEXT        NOT NULL,
    reasons         TEXT[]      NOT NULL DEFAULT '{}',
    status          TEXT        NOT NULL CHECK (status IN ('open', 'accepted', 'rejected')),
    reported_at     TIMESTAMPTZ NOT NULL,
    resolved_at     TIMESTAMPTZ
);
CREATE INDEX account_report_records_user_idx ON account_report_records (user_id, reported_at DESC);
CREATE INDEX account_report_records_reporter_idx ON account_report_records (reporter_id) WHERE reporter_id IS NOT NULL;

-- Trigger-owned, so that every way of filing or resolving a report is covered,
-- a pre-0224 binary after an app-only rollback included.
CREATE FUNCTION account_report_records_track() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO account_report_records (report_id, user_id, reporter_id, reporter_domain,
                                        target_type, reasons, status, reported_at, resolved_at)
    SELECT NEW.id, u.id, NEW.reporter_id, NEW.remote_reporter_domain,
           NEW.target_type, NEW.predefined_reasons, NEW.status, NEW.created_at, NEW.resolved_at
    FROM users u
    -- Nobody for remote content: its author has no account here.
    WHERE u.id = COALESCE(NEW.reported_user_id,
                          (SELECT ch.owner_id FROM videos v JOIN channels ch ON ch.id = v.channel_id WHERE v.id = NEW.video_id),
                          (SELECT cm.user_id FROM comments cm WHERE cm.id = NEW.comment_id),
                          (SELECT m.sender_id FROM messages m WHERE m.id = NEW.message_id))
      AND u.deleted_at IS NULL
    ON CONFLICT (report_id) DO UPDATE
    SET status = EXCLUDED.status, resolved_at = EXCLUDED.resolved_at;
    RETURN NULL;
END;
$$;

CREATE TRIGGER account_report_records_track
    AFTER INSERT OR UPDATE OF status, resolved_at ON reports
    FOR EACH ROW EXECUTE FUNCTION account_report_records_track();

-- Backfill through the trigger. Creating it holds the lock that keeps other
-- writers out until this commits. Reports already lost cannot be recovered.
UPDATE reports SET status = status;
