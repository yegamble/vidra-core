-- What an account was reported for (migration 0224); written by a trigger.

-- name: ListUpheldReports :many
-- The reports about an account that staff accepted, newest first. report_exists is
-- false once the report went with what was reported. total ignores the limit.
SELECT a.report_id, (r.id IS NOT NULL)::bool AS report_exists, a.target_type, a.reasons, a.reported_at,
       COALESCE(a.resolved_at, a.reported_at)::timestamptz AS upheld_at, count(*) OVER () AS total
FROM account_report_records a
LEFT JOIN reports r ON r.id = a.report_id
WHERE a.user_id = sqlc.arg('user_id') AND a.status = 'accepted'
ORDER BY upheld_at DESC, a.report_id
LIMIT sqlc.arg('max_reports');

-- name: CountRecentReporters :one
-- How many different people or remote servers reported the account lately, leaving
-- out itself and reports staff rejected: what PreviewRestrictions counts.
SELECT count(DISTINCT COALESCE(a.reporter_id::text, a.reporter_domain))
FROM account_report_records a
WHERE a.user_id = sqlc.arg('user_id') AND a.status <> 'rejected' AND a.reporter_id IS DISTINCT FROM a.user_id
  AND a.reported_at > now() - make_interval(days => sqlc.arg('window_days')::int);
