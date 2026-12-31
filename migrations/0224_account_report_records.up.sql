-- 0224: which account each report was about, kept when the report is not.
--
-- Deleting a video or a comment deletes its reports (0020), so an account's record
-- vanished with whatever it was reported for: by its owner deleting it, or by staff
-- removing it before resolving the report. The account is fixed when the report is
-- filed, so a video that moves to another owner does not take its reports along.
--
-- Never the reporter's words nor what was reported. report_id is no foreign key,
-- because the row outlives the report. An admin deleting the report deletes the row
-- too, also when the report itself is already gone (DeleteReport). After 90 days
-- (DeleteTracesOfDeletedAccounts) an upheld row says no more who reported, and one
-- that was not upheld goes once its report is gone. All of them go with the account.
CREATE TABLE account_report_records (
    report_id       UUID        PRIMARY KEY,
    user_id         UUID        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- Who reported, only to count different people while the report is recent: a
    -- local account or a remote server, as on the report (0153).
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

-- Which account a report is about: nobody for remote content, whose author has no
-- account here, or once that account is deleted.
CREATE FUNCTION account_reported(reported UUID, video UUID, comment UUID, message UUID) RETURNS UUID
LANGUAGE sql STABLE AS $$
    SELECT u.id FROM users u
    WHERE u.deleted_at IS NULL
      AND u.id = COALESCE(reported,
                          (SELECT ch.owner_id FROM videos v JOIN channels ch ON ch.id = v.channel_id WHERE v.id = video),
                          (SELECT cm.user_id FROM comments cm WHERE cm.id = comment),
                          (SELECT m.sender_id FROM messages m WHERE m.id = message))
$$;

-- Trigger-owned, so that every way of filing, resolving or deleting a report is
-- covered, a pre-0224 binary after an app-only rollback included. Resolving never
-- works the account out again: by then the video may be somebody else's.
CREATE FUNCTION account_report_records_track() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO account_report_records (report_id, user_id, reporter_id, reporter_domain,
                                            target_type, reasons, status, reported_at, resolved_at)
        SELECT NEW.id, a.id, NEW.reporter_id, NEW.remote_reporter_domain,
               NEW.target_type, NEW.predefined_reasons, NEW.status, NEW.created_at, NEW.resolved_at
        FROM account_reported(NEW.reported_user_id, NEW.video_id, NEW.comment_id, NEW.message_id) AS a(id)
        WHERE a.id IS NOT NULL;
    ELSIF TG_OP = 'UPDATE' THEN
        UPDATE account_report_records SET status = NEW.status, resolved_at = NEW.resolved_at
        WHERE report_id = NEW.id;
    ELSIF account_reported(OLD.reported_user_id, OLD.video_id, OLD.comment_id, OLD.message_id) IS NOT NULL THEN
        -- What was reported is still there, so the report was deleted by itself. In a
        -- cascade that is already gone, and the record stays. (pg_trigger_depth()
        -- cannot tell: a cascade's row triggers run at depth 1 too.)
        DELETE FROM account_report_records WHERE report_id = OLD.id; -- migrate-lint:allow trigger body, deletes no data at migration time
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER account_report_records_track
    AFTER INSERT OR DELETE OR UPDATE OF status, resolved_at ON reports
    FOR EACH ROW EXECUTE FUNCTION account_report_records_track();

-- Existing reports. Creating the trigger holds the lock that keeps other writers
-- out until this commits. Reports already lost cannot be recovered, and one on a
-- video that moved before now is noted against its present owner.
INSERT INTO account_report_records (report_id, user_id, reporter_id, reporter_domain,
                                    target_type, reasons, status, reported_at, resolved_at)
SELECT r.id, a.id, r.reporter_id, r.remote_reporter_domain,
       r.target_type, r.predefined_reasons, r.status, r.created_at, r.resolved_at
FROM reports r
CROSS JOIN LATERAL account_reported(r.reported_user_id, r.video_id, r.comment_id, r.message_id) AS a(id)
WHERE a.id IS NOT NULL;
