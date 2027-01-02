-- 0225 down: one account report per person ever again, which has no room for
-- repeats: keep each person's newest (an open one always is) and delete the rest,
-- with their words, staff notes, messages and notifications. The account's record
-- (0224) keeps them all, so the trigger that would remove them from it is off
-- meanwhile.
ALTER TABLE reports DISABLE TRIGGER account_report_records_track;
DELETE FROM reports r USING reports newer
WHERE r.reported_user_id IS NOT NULL
  AND newer.reporter_id = r.reporter_id AND newer.reported_user_id = r.reported_user_id
  AND (newer.created_at, newer.id) > (r.created_at, r.id);
ALTER TABLE reports ENABLE TRIGGER account_report_records_track;
CREATE UNIQUE INDEX reports_reporter_account_idx
    ON reports (reporter_id, reported_user_id) WHERE reported_user_id IS NOT NULL;
DROP INDEX reports_reporter_open_account_idx;
