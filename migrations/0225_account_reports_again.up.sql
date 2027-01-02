-- 0225: a person can report an account again once staff resolved their earlier
-- report. One open report per person and account, where 0027 allowed one ever, so
-- the same people can report somebody who comes back to it after a suspension.
--
-- The release before this names no index when it files a report, so an app-only
-- rollback to it keeps working; earlier ones would fail every account report.
CREATE UNIQUE INDEX reports_reporter_open_account_idx
    ON reports (reporter_id, reported_user_id)
    WHERE reported_user_id IS NOT NULL AND status = 'open';
DROP INDEX reports_reporter_account_idx;
