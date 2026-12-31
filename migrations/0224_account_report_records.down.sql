DROP TRIGGER IF EXISTS account_report_records_track ON reports;
DROP FUNCTION IF EXISTS account_report_records_track();
DROP FUNCTION IF EXISTS account_reported(UUID, UUID, UUID, UUID);
DROP TABLE IF EXISTS account_report_records;
